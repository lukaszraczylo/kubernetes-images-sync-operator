package raczylocom

import (
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	raczylocomv1 "github.com/lukaszraczylo/kubernetes-images-sync-operator/api/raczylo.com/v1"
	"github.com/lukaszraczylo/kubernetes-images-sync-operator/internal/shared"
)

func (s *ControllerTestSuite) imageInState(progress string, retries int, opts ...func(*raczylocomv1.ClusterImage)) *raczylocomv1.ClusterImage {
	return s.createClusterImage("img", "export", append([]func(*raczylocomv1.ClusterImage){func(ci *raczylocomv1.ClusterImage) {
		ci.Status.Progress = progress
		ci.Status.RetryCount = retries
		ownedByExport(ci)
	}}, opts...)...)
}

func ownedByExport(ci *raczylocomv1.ClusterImage) {
	ci.OwnerReferences = []metav1.OwnerReference{{Kind: "ClusterImageExport", Name: "export", UID: "test-uid-export", Controller: ptr.To(true)}}
}

func imageJob(status batchv1.JobStatus) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "img-export-img", Namespace: testNamespace},
		Spec:       batchv1.JobSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"job-name": "img-export-img"}}},
		Status:     status,
	}
}

func (s *ControllerTestSuite) reconcileImage(c client.Client) (*raczylocomv1.ClusterImage, error) {
	r := &ClusterImageReconciler{Client: c, Scheme: s.scheme, KubeClient: k8sfake.NewSimpleClientset()}
	key := client.ObjectKey{Namespace: testNamespace, Name: "img"}
	_, err := r.Reconcile(s.ctx, ctrl.Request{NamespacedName: key})
	image := &raczylocomv1.ClusterImage{}
	require.NoError(s.T(), c.Get(s.ctx, key, image))
	return image, err
}

func (s *ControllerTestSuite) TestClusterImage_BackupJobRegion() {
	cases := map[string]struct {
		recorded *raczylocomv1.S3Location
		want     string
	}{
		"recorded store":           {&raczylocomv1.S3Location{Bucket: "test-bucket", Region: "us-east-1"}, "us-east-1"},
		"child without a location": {nil, "us-east-1"},
	}
	for name, tc := range cases {
		s.Run(name, func() {
			export := s.createClusterImageExport("export")
			export.Spec.Storage.S3.Region = "us-east-1"
			image := s.imageInState(shared.STATUS_PENDING, 0, func(ci *raczylocomv1.ClusterImage) { ci.Spec.S3 = tc.recorded })
			c := s.newFakeClient(export, image)

			_, err := s.reconcileImage(c)
			require.NoError(s.T(), err)

			jobs := s.jobs(c)
			require.Len(s.T(), jobs, 1)
			env := jobs[0].Spec.Template.Spec.Containers[0].Env
			assert.Contains(s.T(), env, corev1.EnvVar{Name: "AWS_REGION", Value: tc.want})
			assert.Contains(s.T(), env, corev1.EnvVar{Name: "AWS_DEFAULT_REGION", Value: tc.want})
		})
	}
}

func (s *ControllerTestSuite) TestClusterImage_RetryingGetsNewJob() {
	for name, retries := range map[string]int{"first retry": 1, "last retry": 3} {
		s.Run(name, func() {
			c := s.newFakeClient(s.createClusterImageExport("export"), s.imageInState(shared.STATUS_RETRYING, retries))

			image, err := s.reconcileImage(c)
			require.NoError(s.T(), err)

			assert.Len(s.T(), s.jobs(c), 1)
			assert.Equal(s.T(), shared.STATUS_RUNNING, image.Status.Progress)
			assert.Equal(s.T(), retries, image.Status.RetryCount)
		})
	}
}

func (s *ControllerTestSuite) TestClusterImage_RetryWaitsForFreeSlot() {
	export := s.createClusterImageExport("export", func(e *raczylocomv1.ClusterImageExport) { e.Spec.MaxConcurrentJobs = 1 })
	other := imageJob(batchv1.JobStatus{Active: 1})
	other.Name = "img-export-other"
	other.Labels = map[string]string{shared.LABEL_APP: "image-export"}
	other.OwnerReferences = []metav1.OwnerReference{{Kind: "ClusterImage", Name: "other", UID: "other", Controller: ptr.To(true)}}
	c := s.newFakeClient(export, s.imageInState(shared.STATUS_RETRYING, 1), other)

	image, err := s.reconcileImage(c)
	require.NoError(s.T(), err)

	assert.Len(s.T(), s.jobs(c), 1)
	assert.Equal(s.T(), shared.STATUS_RETRYING, image.Status.Progress)
}

func (s *ControllerTestSuite) TestClusterImage_JobResultWritesWithoutConflict() {
	cases := map[string]struct {
		job     batchv1.JobStatus
		retries int
		want    string
	}{
		"succeeded":       {batchv1.JobStatus{Succeeded: 1}, 0, shared.STATUS_SUCCESS},
		"failed for good": {batchv1.JobStatus{Failed: 1}, 3, shared.STATUS_FAILED},
		"failed, retry":   {batchv1.JobStatus{Failed: 1}, 0, shared.STATUS_RETRYING},
		"still running":   {batchv1.JobStatus{Active: 1}, 0, shared.STATUS_RUNNING},
	}
	for name, tc := range cases {
		s.Run(name, func() {
			c := s.newFakeClient(s.createClusterImageExport("export"), s.imageInState(shared.STATUS_RUNNING, tc.retries), imageJob(tc.job))

			image, err := s.reconcileImage(c)
			require.NoError(s.T(), err)

			assert.Equal(s.T(), tc.want, image.Status.Progress)
		})
	}
}

// A Job writes to the current store, so an image for an earlier path is replaced.
func (s *ControllerTestSuite) TestClusterImage_RetryForEarlierPathDeletesImage() {
	image := s.imageInState(shared.STATUS_RETRYING, 1, func(ci *raczylocomv1.ClusterImage) { ci.Spec.ExportPath = "/earlier" })
	c := s.newFakeClient(s.createClusterImageExport("export"), image)
	r := &ClusterImageReconciler{Client: c, Scheme: s.scheme}

	_, err := r.Reconcile(s.ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(image)})
	require.NoError(s.T(), err)

	assert.Empty(s.T(), s.jobs(c))
	err = c.Get(s.ctx, client.ObjectKeyFromObject(image), &raczylocomv1.ClusterImage{})
	assert.True(s.T(), apierrors.IsNotFound(err), "got %v", err)
}

func (s *ControllerTestSuite) TestClusterImage_PendingForEarlierPathGetsNoJob() {
	c := s.newFakeClient(s.createClusterImageExport("export"), s.imageInState(shared.STATUS_PENDING, 0, func(ci *raczylocomv1.ClusterImage) { ci.Spec.ExportPath = "/earlier" }))
	r := &ClusterImageReconciler{Client: c, Scheme: s.scheme}

	_, err := r.Reconcile(s.ctx, ctrl.Request{NamespacedName: client.ObjectKey{Namespace: testNamespace, Name: "img"}})
	require.NoError(s.T(), err)

	assert.Empty(s.T(), s.jobs(c))
}

func (s *ControllerTestSuite) TestClusterImage_UnownedImageGetsNoJob() {
	c := s.newFakeClient(s.createClusterImageExport("export"), s.imageInState(shared.STATUS_PENDING, 0, func(ci *raczylocomv1.ClusterImage) { ci.OwnerReferences = nil }))

	image, err := s.reconcileImage(c)
	require.NoError(s.T(), err)

	assert.Empty(s.T(), s.jobs(c))
	assert.Equal(s.T(), shared.STATUS_PENDING, image.Status.Progress)
}

// A planted failure must not fail the export, or retention could delete good backups.
func (s *ControllerTestSuite) TestExportStatusIgnoresUnownedImages() {
	export := s.createClusterImageExport("export")
	planted := s.createClusterImage("planted", "export", func(ci *raczylocomv1.ClusterImage) {
		ci.Status.Progress = shared.STATUS_FAILED
		ci.Status.RetryCount = 3
	})
	running := s.imageInState(shared.STATUS_RUNNING, 0)
	c := s.newFakeClient(export, planted, running, imageJob(batchv1.JobStatus{Active: 1}))

	_, err := s.reconcileImage(c)
	require.NoError(s.T(), err)

	got := &raczylocomv1.ClusterImageExport{}
	require.NoError(s.T(), c.Get(s.ctx, client.ObjectKeyFromObject(export), got))
	assert.Equal(s.T(), shared.STATUS_RUNNING, got.Status.Progress)
}

func (s *ControllerTestSuite) TestClusterImageExport_CountsOnlyOwnedImages() {
	export := s.createClusterImageExport("export", func(e *raczylocomv1.ClusterImageExport) { e.Spec.Includes = []string{"none"} })
	planted := s.createClusterImage("planted", "export", func(ci *raczylocomv1.ClusterImage) { ci.Status.Progress = shared.STATUS_FAILED })
	c := s.newFakeClient(export, planted)
	r := &ClusterImageExportReconciler{Client: c, Scheme: s.scheme}

	_, err := r.Reconcile(s.ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(export)})
	require.NoError(s.T(), err)

	got := &raczylocomv1.ClusterImageExport{}
	require.NoError(s.T(), c.Get(s.ctx, client.ObjectKeyFromObject(export), got))
	assert.Zero(s.T(), got.Status.CompletedImages)
}

func (s *ControllerTestSuite) TestClusterImageExport_CleansEarlierBucketWithPrefix() {
	export := s.deletingExport("export")
	export.Status.CurrentLocation = &raczylocomv1.StorageLocation{Target: shared.STORAGE_S3, BasePath: "/old", S3: &raczylocomv1.S3Location{Bucket: "b/tenant", Region: "eu-west-1"}}
	r := &ClusterImageExportReconciler{Client: s.newFakeClient(export), Scheme: s.scheme}

	locations, err := r.removableLocations(s.ctx, export)
	require.NoError(s.T(), err)

	assert.Contains(s.T(), locations, *export.Status.CurrentLocation)
}

// The worker resolves a relative path below its home directory.
func (s *ControllerTestSuite) TestOverlapsRelativeFilePath() {
	at := func(base string) raczylocomv1.StorageLocation {
		return raczylocomv1.StorageLocation{Target: shared.STORAGE_FILE, BasePath: base}
	}
	assert.True(s.T(), overlaps(at("backups"), at("/home/runner/backups"), "x", "x"))
	assert.False(s.T(), overlaps(at("backups"), at("/backups"), "x", "x"))
}
