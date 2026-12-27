package raczylocom

import (
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	raczylocomv1 "github.com/lukaszraczylo/kubernetes-images-sync-operator/api/raczylo.com/v1"
)

func (s *ControllerTestSuite) TestClusterImage_JobServiceAccount() {
	s.T().Setenv("POD_SERVICE_ACCOUNT", "operator")
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "operator", Namespace: testNamespace}}
	cases := map[string]struct {
		objects []client.Object
		want    string
	}{
		"namespace has the account":   {[]client.Object{account}, "operator"},
		"namespace lacks the account": {nil, "default"},
	}
	for name, tc := range cases {
		s.Run(name, func() {
			export := s.createClusterImageExport("exp")
			image := s.createClusterImage("img", "exp")
			c := s.newFakeClient(append(tc.objects, export, image)...)
			r := &ClusterImageReconciler{Client: c, Scheme: s.scheme}
			require.NoError(s.T(), c.Get(s.ctx, client.ObjectKeyFromObject(image), image))

			require.NoError(s.T(), r.createBackupJob(s.ctx, image, &raczylocomv1.ClusterImageExport{Spec: export.Spec}))

			jobs := s.jobs(c)
			require.Len(s.T(), jobs, 1)
			assert.Equal(s.T(), tc.want, jobs[0].Spec.Template.Spec.ServiceAccountName)
		})
	}
}
