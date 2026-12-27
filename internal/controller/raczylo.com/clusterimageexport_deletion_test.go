package raczylocom

import (
	"context"
	"errors"
	"strings"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	raczylocomv1 "github.com/lukaszraczylo/kubernetes-images-sync-operator/api/raczylo.com/v1"
)

func (s *ControllerTestSuite) deletingExport(name string) *raczylocomv1.ClusterImageExport {
	return s.createClusterImageExport(name, func(export *raczylocomv1.ClusterImageExport) {
		now := metav1.Now()
		export.DeletionTimestamp = &now
		export.Finalizers = []string{clusterImageExportFinalizer}
	})
}

func (s *ControllerTestSuite) jobs(c client.Client) []batchv1.Job {
	list := &batchv1.JobList{}
	require.NoError(s.T(), c.List(s.ctx, list))
	return list.Items
}

func (s *ControllerTestSuite) assertExportGone(c client.Client, export *raczylocomv1.ClusterImageExport) {
	err := c.Get(s.ctx, client.ObjectKeyFromObject(export), &raczylocomv1.ClusterImageExport{})
	assert.True(s.T(), apierrors.IsNotFound(err), "export must be gone, got %v", err)
}

// A cached read can return the export as it was before the finalizer removal.
func (s *ControllerTestSuite) TestClusterImageExport_StaleDeletionKeepsCleanupJob() {
	c := s.newFakeClient(s.deletingExport("stale"))
	r := &ClusterImageExportReconciler{Client: c, Scheme: s.scheme}
	cached := &raczylocomv1.ClusterImageExport{}
	require.NoError(s.T(), c.Get(s.ctx, client.ObjectKey{Namespace: testNamespace, Name: "stale"}, cached))

	_, err := r.handleDeletion(s.ctx, cached.DeepCopy())
	require.NoError(s.T(), err)
	require.Len(s.T(), s.jobs(c), 1)

	_, err = r.handleDeletion(s.ctx, cached.DeepCopy())
	require.NoError(s.T(), err)
	jobs := s.jobs(c)
	require.Len(s.T(), jobs, 1, "cleanup job must survive")
	assert.Empty(s.T(), jobs[0].OwnerReferences, "garbage collection must not reach the cleanup job")
}

func (s *ControllerTestSuite) TestClusterImageExport_FinalizerConflictKeepsCleanupJob() {
	export := s.deletingExport("conflict")
	conflicts := 1
	c := interceptor.NewClient(s.newFakeClient(export).(client.WithWatch), interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if conflicts > 0 {
				conflicts--
				return apierrors.NewConflict(schema.GroupResource{}, obj.GetName(), nil)
			}
			return c.Update(ctx, obj, opts...)
		},
	})
	r := &ClusterImageExportReconciler{Client: c, Scheme: s.scheme}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(export)}

	_, err := r.Reconcile(s.ctx, req)
	require.True(s.T(), apierrors.IsConflict(err))
	_, err = r.Reconcile(s.ctx, req)
	require.NoError(s.T(), err)

	assert.Len(s.T(), s.jobs(c), 1)
	s.assertExportGone(c, export)
}

func (s *ControllerTestSuite) TestClusterImageExport_CleanupJobName() {
	cases := map[string]string{
		"short":            "nightly",
		"long":             strings.Repeat("a", 200),
		"cut at separator": strings.Repeat("a", 45) + "." + strings.Repeat("b", 30),
	}
	for name, exportName := range cases {
		s.Run(name, func() {
			export := s.deletingExport(exportName)
			c := s.newFakeClient(export)
			r := &ClusterImageExportReconciler{Client: c, Scheme: s.scheme}

			_, err := r.Reconcile(s.ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(export)})
			require.NoError(s.T(), err)

			jobs := s.jobs(c)
			require.Len(s.T(), jobs, 1)
			assert.True(s.T(), strings.HasPrefix(jobs[0].Name, "cleanup-"), jobs[0].Name)
			assert.Empty(s.T(), validation.IsDNS1123Label(strings.ReplaceAll(jobs[0].Name, ".", "-")), jobs[0].Name)
			assert.Empty(s.T(), validation.IsDNS1123Subdomain(jobs[0].Name), jobs[0].Name)
		})
	}
}

// A job left by an earlier export of the same name may still be cleaning.
func (s *ControllerTestSuite) TestClusterImageExport_CleanupJobPerExportInstance() {
	first := s.deletingExport("reused")
	c := s.newFakeClient(first)
	r := &ClusterImageExportReconciler{Client: c, Scheme: s.scheme}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(first)}
	_, err := r.Reconcile(s.ctx, req)
	require.NoError(s.T(), err)

	second := s.deletingExport("reused")
	second.UID = "test-uid-second"
	// The API server drops deletionTimestamp on create, so delete it again.
	require.NoError(s.T(), c.Create(s.ctx, second))
	require.NoError(s.T(), c.Delete(s.ctx, second))
	_, err = r.Reconcile(s.ctx, req)
	require.NoError(s.T(), err)

	assert.Len(s.T(), s.jobs(c), 2)
	s.assertExportGone(c, second)
}

func (s *ControllerTestSuite) TestClusterImageExport_ForeignCleanupJobDoesNotSkipCleanup() {
	export := s.deletingExport("victim")
	planted := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: cleanupJobName(export), Namespace: testNamespace}}
	c := s.newFakeClient(export, planted)
	r := &ClusterImageExportReconciler{Client: c, Scheme: s.scheme}

	_, err := r.Reconcile(s.ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(export)})
	require.NoError(s.T(), err)

	jobs := s.jobs(c)
	require.Len(s.T(), jobs, 2)
	for _, job := range jobs {
		assert.LessOrEqual(s.T(), len(job.Name), 63)
		if job.Name != planted.Name {
			assert.Equal(s.T(), string(export.UID), job.Annotations[exportUIDAnnotation])
		}
	}
	s.assertExportGone(c, export)
}

// Spec edits and upgrades change the args, so ownership must not depend on them.
func (s *ControllerTestSuite) TestClusterImageExport_OwnCleanupJobWithOtherArgsIsKept() {
	export := s.deletingExport("upgraded")
	earlier := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: cleanupJobName(export), Namespace: testNamespace,
		Annotations: map[string]string{exportUIDAnnotation: string(export.UID)},
	}}
	c := s.newFakeClient(export, earlier)
	r := &ClusterImageExportReconciler{Client: c, Scheme: s.scheme}

	_, err := r.Reconcile(s.ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(export)})
	require.NoError(s.T(), err)

	assert.Len(s.T(), s.jobs(c), 1)
	s.assertExportGone(c, export)
}

func (s *ControllerTestSuite) TestClusterImageExport_DeletionWhenCleanupJobIsForbidden() {
	terminating := apierrors.NewForbidden(schema.GroupResource{Group: "batch", Resource: "jobs"}, "cleanup", errors.New("namespace is being terminated"))
	terminating.ErrStatus.Details.Causes = []metav1.StatusCause{{Type: corev1.NamespaceTerminatingCause}}
	cases := map[string]struct {
		err  error
		gone bool
	}{
		"terminating namespace": {terminating, true},
		"other refusal":         {apierrors.NewForbidden(schema.GroupResource{}, "cleanup", errors.New("quota")), false},
	}
	for name, tc := range cases {
		s.Run(name, func() {
			export := s.deletingExport("export")
			c := interceptor.NewClient(s.newFakeClient(export).(client.WithWatch), interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*batchv1.Job); ok {
						return tc.err
					}
					return c.Create(ctx, obj, opts...)
				},
			})
			r := &ClusterImageExportReconciler{Client: c, Scheme: s.scheme}

			_, err := r.Reconcile(s.ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(export)})
			require.NoError(s.T(), err)

			err = c.Get(s.ctx, client.ObjectKeyFromObject(export), &raczylocomv1.ClusterImageExport{})
			assert.Equal(s.T(), tc.gone, apierrors.IsNotFound(err), "got %v", err)
		})
	}
}
