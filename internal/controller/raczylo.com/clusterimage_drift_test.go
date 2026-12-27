package raczylocom

import (
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	raczylocomv1 "github.com/lukaszraczylo/kubernetes-images-sync-operator/api/raczylo.com/v1"
	"github.com/lukaszraczylo/kubernetes-images-sync-operator/internal/shared"
)

// exportWithChild reconciles a new export once, then puts its only child into childStatus.
func (s *ControllerTestSuite) exportWithChild(childStatus string) (client.Client, *ClusterImageExportReconciler, reconcile.Request, string) {
	export := s.createClusterImageExport("drift")
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: testNamespace},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "web", Image: "nginx:1.27"}},
		}}},
	}
	c := s.newFakeClient(export, deployment)
	r := &ClusterImageExportReconciler{Client: c, Scheme: s.scheme}
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(export)}

	_, err := r.Reconcile(s.ctx, req)
	require.NoError(s.T(), err)

	children := &raczylocomv1.ClusterImageList{}
	require.NoError(s.T(), c.List(s.ctx, children))
	require.Len(s.T(), children.Items, 1)
	child := &children.Items[0]
	child.Status.Progress = childStatus
	require.NoError(s.T(), c.Status().Update(s.ctx, child))

	_, err = r.Reconcile(s.ctx, req)
	require.NoError(s.T(), err)
	return c, r, req, child.Name
}

func (s *ControllerTestSuite) updateExportSpec(c client.Client, req reconcile.Request, mutate func(*raczylocomv1.ClusterImageExportSpec)) {
	export := &raczylocomv1.ClusterImageExport{}
	require.NoError(s.T(), c.Get(s.ctx, req.NamespacedName, export))
	mutate(&export.Spec)
	require.NoError(s.T(), c.Update(s.ctx, export))
}

func (s *ControllerTestSuite) TestClusterImageExport_ReexportsChildOnLocationChange() {
	cases := map[string]func(*raczylocomv1.ClusterImageExportSpec){
		"storage target": func(spec *raczylocomv1.ClusterImageExportSpec) { spec.Storage.StorageTarget = shared.STORAGE_FILE },
		"base path":      func(spec *raczylocomv1.ClusterImageExportSpec) { spec.BasePath = "/moved" },
	}
	for name, mutate := range cases {
		for _, childStatus := range []string{shared.STATUS_PENDING, shared.STATUS_SUCCESS, shared.STATUS_PRESENT, shared.STATUS_FAILED} {
			s.Run(name+"/"+childStatus, func() {
				c, r, req, childName := s.exportWithChild(childStatus)
				s.updateExportSpec(c, req, mutate)

				for range 2 {
					_, err := r.Reconcile(s.ctx, req)
					require.NoError(s.T(), err)
				}

				export := &raczylocomv1.ClusterImageExport{}
				require.NoError(s.T(), c.Get(s.ctx, req.NamespacedName, export))
				child := &raczylocomv1.ClusterImage{}
				require.NoError(s.T(), c.Get(s.ctx, client.ObjectKey{Namespace: testNamespace, Name: childName}, child))
				assert.Equal(s.T(), export.Spec.Storage.StorageTarget, child.Spec.Storage)
				assert.Equal(s.T(), export.Spec.BasePath, child.Spec.ExportPath)
				assert.Empty(s.T(), child.Status.Progress, "child must be exported again")
				assert.Equal(s.T(), shared.STATUS_RUNNING, export.Status.Progress)
				assert.Nil(s.T(), export.Status.CompletedAt)
				assert.Zero(s.T(), export.Status.CompletedImages)
			})
		}
	}
}

// A running job holds a parallelism slot that only its own completion releases.
func (s *ControllerTestSuite) TestClusterImageExport_KeepsActiveChildOnLocationChange() {
	for _, childStatus := range []string{shared.STATUS_RUNNING, shared.STATUS_RETRYING} {
		s.Run(childStatus, func() {
			c, r, req, childName := s.exportWithChild(childStatus)
			s.updateExportSpec(c, req, func(spec *raczylocomv1.ClusterImageExportSpec) { spec.Storage.StorageTarget = shared.STORAGE_FILE })

			_, err := r.Reconcile(s.ctx, req)
			require.NoError(s.T(), err)

			child := &raczylocomv1.ClusterImage{}
			require.NoError(s.T(), c.Get(s.ctx, client.ObjectKey{Namespace: testNamespace, Name: childName}, child))
			assert.Equal(s.T(), shared.STORAGE_S3, child.Spec.Storage)
			assert.Equal(s.T(), childStatus, child.Status.Progress)
		})
	}
}

func (s *ControllerTestSuite) TestClusterImageExport_SyncsJobSettingsInPlace() {
	c, r, req, childName := s.exportWithChild(shared.STATUS_SUCCESS)
	annotations := map[string]string{"team": "a"}
	secrets := []corev1.LocalObjectReference{{Name: "regcreds"}}
	s.updateExportSpec(c, req, func(spec *raczylocomv1.ClusterImageExportSpec) {
		spec.JobAnnotations = annotations
		spec.ImagePullSecrets = secrets
	})

	_, err := r.Reconcile(s.ctx, req)
	require.NoError(s.T(), err)

	child := &raczylocomv1.ClusterImage{}
	require.NoError(s.T(), c.Get(s.ctx, client.ObjectKey{Namespace: testNamespace, Name: childName}, child))
	assert.Equal(s.T(), annotations, child.Spec.JobAnnotations)
	assert.Equal(s.T(), secrets, child.Spec.ImagePullSecrets)
	assert.Equal(s.T(), shared.STATUS_SUCCESS, child.Status.Progress, "no re-export")
}
