package raczylocom

import (
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	raczylocomv1 "github.com/lukaszraczylo/kubernetes-images-sync-operator/api/raczylo.com/v1"
	"github.com/lukaszraczylo/kubernetes-images-sync-operator/internal/shared"
)

func backupJob(imageName, ownerUID string, status batchv1.JobStatus) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name: "img-export-" + imageName, Namespace: testNamespace,
			Labels: map[string]string{shared.LABEL_APP: "image-export"},
			OwnerReferences: []metav1.OwnerReference{
				{APIVersion: "raczylo.com/v1", Kind: "ClusterImage", Name: imageName, UID: types.UID(ownerUID), Controller: ptr.To(true)},
			},
		},
		Spec:   batchv1.JobSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"job-name": imageName}}},
		Status: status,
	}
}

func (s *ControllerTestSuite) pendingImage() *raczylocomv1.ClusterImage {
	return s.createClusterImage("next", "exp", func(ci *raczylocomv1.ClusterImage) {
		ci.UID, ci.Status.Progress = "next-uid", shared.STATUS_PENDING
	})
}

// reconcilePending returns the pending image's status after one pass with a limit of one job.
func (s *ControllerTestSuite) reconcilePending(objs ...client.Object) string {
	export := s.createClusterImageExport("exp", func(e *raczylocomv1.ClusterImageExport) { e.Spec.MaxConcurrentJobs = 1 })
	next := s.pendingImage()
	next.OwnerReferences = []metav1.OwnerReference{{Kind: export.Kind, Name: export.Name, UID: export.UID, Controller: ptr.To(true)}}
	c := s.newFakeClient(append(objs, export, next)...)
	r := &ClusterImageReconciler{Client: c, Scheme: s.scheme}
	_, err := r.Reconcile(s.ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(next)})
	require.NoError(s.T(), err)
	require.NoError(s.T(), c.Get(s.ctx, client.ObjectKeyFromObject(next), next))
	return next.Status.Progress
}

func (s *ControllerTestSuite) TestClusterImage_JobLimitFollowsClusterJobs() {
	cleanup := backupJob("x", "x", batchv1.JobStatus{})
	cleanup.Name, cleanup.OwnerReferences = "cleanup-x", nil
	cases := map[string]struct {
		job  *batchv1.Job
		want string
	}{
		"running job holds the slot":  {backupJob("other", "o", batchv1.JobStatus{Active: 1}), shared.STATUS_PENDING},
		"succeeded job frees it":      {backupJob("other", "o", batchv1.JobStatus{Succeeded: 1}), shared.STATUS_RUNNING},
		"failed job frees it":         {backupJob("other", "o", batchv1.JobStatus{Failed: 1}), shared.STATUS_RUNNING},
		"cleanup job takes no slot":   {cleanup, shared.STATUS_RUNNING},
		"own job does not block self": {backupJob("next", "next-uid", batchv1.JobStatus{Active: 1}), shared.STATUS_RUNNING},
	}
	for name, tc := range cases {
		s.Run(name, func() { assert.Equal(s.T(), tc.want, s.reconcilePending(tc.job)) })
	}
}

// Deleting a running ClusterImage removes its Job, so no slot stays taken.
func (s *ControllerTestSuite) TestClusterImage_DeletedImageFreesSlot() {
	assert.Equal(s.T(), shared.STATUS_RUNNING, s.reconcilePending())
}

func (s *ControllerTestSuite) TestClusterImage_RestartCapRemovesOnlyItsJob() {
	image := s.createClusterImage("bad", "exp", func(ci *raczylocomv1.ClusterImage) { ci.Status.Progress = shared.STATUS_RUNNING })
	own := backupJob("bad", "bad-uid", batchv1.JobStatus{Active: 1})
	other := backupJob("good", "good-uid", batchv1.JobStatus{Active: 1})
	cleanup := backupJob("x", "x", batchv1.JobStatus{})
	cleanup.Name, cleanup.OwnerReferences = "cleanup-x", nil
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "bad-pod", Namespace: testNamespace, Labels: map[string]string{"job-name": "bad"}},
		Status:     corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{RestartCount: 3}}},
	}
	c := s.newFakeClient(image, own, other, cleanup, pod)
	r := &ClusterImageReconciler{Client: c, Scheme: s.scheme}

	require.NoError(s.T(), r.handleJobRestarts(s.ctx, own, image))

	jobs := s.jobs(c)
	left := make([]string, 0, len(jobs))
	for _, job := range jobs {
		left = append(left, job.Name)
	}
	assert.ElementsMatch(s.T(), []string{"img-export-good", "cleanup-x"}, left)
}
