package raczylocom

import (
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	raczylocomv1 "github.com/lukaszraczylo/kubernetes-images-sync-operator/api/raczylo.com/v1"
	"github.com/lukaszraczylo/kubernetes-images-sync-operator/internal/shared"
)

// upgradeExport is an export as an older release left it: no location records.
func (s *ControllerTestSuite) upgradeExport(name, progress string, mutate ...func(*raczylocomv1.ClusterImageExport)) *raczylocomv1.ClusterImageExport {
	export := s.createClusterImageExport(name, func(e *raczylocomv1.ClusterImageExport) {
		e.UID = types.UID(name + "-uid")
		e.Finalizers = []string{clusterImageExportFinalizer}
		e.Status.Progress = progress
	})
	for _, m := range mutate {
		m(export)
	}
	return export
}

func (s *ControllerTestSuite) ownedChild(name, status, fullName string, export *raczylocomv1.ClusterImageExport) *raczylocomv1.ClusterImage {
	child := s.createClusterImage(name, export.Name, func(ci *raczylocomv1.ClusterImage) {
		ci.OwnerReferences = []metav1.OwnerReference{{Kind: "ClusterImageExport", Name: export.Name, UID: export.UID, Controller: ptr.To(true)}}
		ci.Spec.FullName = fullName
		ci.Spec.Storage = export.Spec.Storage.StorageTarget
		ci.Spec.ExportPath = export.Spec.BasePath
	})
	child.Status.Progress = status
	return child
}

func (s *ControllerTestSuite) reconcileExport(c client.Client, export *raczylocomv1.ClusterImageExport) {
	r := &ClusterImageExportReconciler{Client: c, Scheme: s.scheme}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(export)}
	_, err := r.Reconcile(s.ctx, req)
	require.NoError(s.T(), err)
}

func (s *ControllerTestSuite) TestUpgrade_FinishedExportNeverExpires() {
	for _, progress := range []string{shared.STATUS_SUCCESS, shared.STATUS_RUNNING} {
		s.Run(progress, func() {
			export := s.upgradeExport("old", progress, func(e *raczylocomv1.ClusterImageExport) {
				e.Spec.TTLDaysAfterFinished = ptr.To(int32(1))
				e.Spec.AdditionalImages = []string{"nginx:1"}
			})
			c := s.newFakeClient(export)
			s.reconcileExport(c, export)
			s.succeedChildren(c, 1)
			s.reconcileExport(c, export)

			got := &raczylocomv1.ClusterImageExport{}
			require.NoError(s.T(), c.Get(s.ctx, client.ObjectKeyFromObject(export), got))
			assert.Equal(s.T(), shared.STATUS_SUCCESS, got.Status.Progress)
			assert.Nil(s.T(), got.Status.CompletedAt)
		})
	}
}

func (s *ControllerTestSuite) succeedChildren(c client.Client, want int) {
	children := &raczylocomv1.ClusterImageList{}
	require.NoError(s.T(), c.List(s.ctx, children))
	require.Len(s.T(), children.Items, want)
	for _, child := range children.Items {
		child.Status.Progress = shared.STATUS_SUCCESS
		require.NoError(s.T(), c.Status().Update(s.ctx, &child))
	}
}

func (s *ControllerTestSuite) TestUpgrade_NewExportExpires() {
	export := s.upgradeExport("new", "", func(e *raczylocomv1.ClusterImageExport) {
		e.Spec.AdditionalImages = []string{"nginx:1"}
	})
	c := s.newFakeClient(export)
	s.reconcileExport(c, export)

	s.succeedChildren(c, 1)
	s.reconcileExport(c, export)

	got := &raczylocomv1.ClusterImageExport{}
	require.NoError(s.T(), c.Get(s.ctx, client.ObjectKeyFromObject(export), got))
	assert.NotNil(s.T(), got.Status.CompletedAt)
}

func (s *ControllerTestSuite) TestUpgrade_Retention() {
	completed := func(age time.Duration) *metav1.Time { return ptr.To(metav1.NewTime(time.Now().Add(-age))) }
	cases := map[string]struct {
		current, other func(*raczylocomv1.ClusterImageExport)
		deleted        bool
	}{
		"older export of the same set": {other: func(*raczylocomv1.ClusterImageExport) {}, deleted: true},
		"older release opted in": {
			other: func(e *raczylocomv1.ClusterImageExport) {
				e.Status.CleanupEligible = false
				e.Annotations = map[string]string{autoCleanupAnnotation: "true"}
			},
			deleted: true,
		},
		"export without completedAt": {other: func(e *raczylocomv1.ClusterImageExport) { e.Status.CompletedAt = nil }},
		"other bucket":               {other: func(e *raczylocomv1.ClusterImageExport) { e.Spec.Storage.S3.Bucket = "other" }},
		"other target":               {other: func(e *raczylocomv1.ClusterImageExport) { e.Spec.Storage.StorageTarget = shared.STORAGE_FILE }},
		"current has no completedAt": {
			current: func(e *raczylocomv1.ClusterImageExport) { e.Status.CompletedAt = nil },
			other:   func(*raczylocomv1.ClusterImageExport) {},
		},
	}
	for name, tc := range cases {
		s.Run(name, func() {
			current := s.upgradeExport("current", shared.STATUS_SUCCESS, func(e *raczylocomv1.ClusterImageExport) {
				e.Status.CompletedAt = completed(time.Hour)
				e.Status.CleanupEligible = true
				e.Spec.Retention = &raczylocomv1.RetentionPolicy{MaxSuccessful: ptr.To(int32(1))}
			})
			if tc.current != nil {
				tc.current(current)
			}
			other := s.upgradeExport("other", shared.STATUS_SUCCESS, func(e *raczylocomv1.ClusterImageExport) {
				e.Status.CompletedAt = completed(48 * time.Hour)
				e.Status.CleanupEligible = true
			})
			tc.other(other)
			c := s.newFakeClient(current, other)
			r := &ClusterImageExportReconciler{Client: c, Scheme: s.scheme}

			require.NoError(s.T(), r.cleanupByRetention(s.ctx, current))

			got := &raczylocomv1.ClusterImageExport{}
			require.NoError(s.T(), c.Get(s.ctx, client.ObjectKeyFromObject(other), got))
			assert.Equal(s.T(), tc.deleted, !got.DeletionTimestamp.IsZero())
		})
	}
}

func (s *ControllerTestSuite) TestUpgrade_CleanupKeepsArchivesOthersDependOn() {
	cases := map[string]struct {
		status, fullName string
		wantJobs         int
	}{
		"another export skipped the image": {shared.STATUS_PRESENT, "nginx:1", 0},
		"another export has its own copy":  {shared.STATUS_SUCCESS, "nginx:1", 1},
		"another image":                    {shared.STATUS_PRESENT, "redis:1", 1},
	}
	for name, tc := range cases {
		s.Run(name, func() {
			holder := s.upgradeExport("holder", shared.STATUS_SUCCESS)
			dependent := s.upgradeExport("dependent", shared.STATUS_SUCCESS)
			c := s.newFakeClient(holder, dependent,
				s.ownedChild("holder-child", shared.STATUS_SUCCESS, "nginx:1", holder),
				s.ownedChild("dependent-child", tc.status, tc.fullName, dependent))
			require.NoError(s.T(), c.Delete(s.ctx, holder))

			s.reconcileExport(c, holder)

			assert.Len(s.T(), s.jobs(c), tc.wantJobs)
			s.assertExportGone(c, holder)
		})
	}
}

func (s *ControllerTestSuite) TestUpgrade_ChildAddsNoCleanupPath() {
	export := s.upgradeExport("exp", shared.STATUS_SUCCESS)
	child := s.ownedChild("child", shared.STATUS_SUCCESS, "nginx:1", export)
	child.Spec.ExportPath = "/elsewhere"
	c := s.newFakeClient(export, child)
	r := &ClusterImageExportReconciler{Client: c, Scheme: s.scheme}

	require.NoError(s.T(), r.rememberLocations(s.ctx, export, []raczylocomv1.ClusterImage{*child}))

	assert.Empty(s.T(), export.Status.PreviousLocations)
}

func (s *ControllerTestSuite) TestUpgrade_OptInStillChecksDependents() {
	holder := s.upgradeExport("holder", shared.STATUS_SUCCESS, func(e *raczylocomv1.ClusterImageExport) {
		e.Annotations = map[string]string{autoCleanupAnnotation: "true"}
	})
	dependent := s.upgradeExport("dependent", shared.STATUS_SUCCESS)
	c := s.newFakeClient(holder, dependent,
		s.ownedChild("holder-child", shared.STATUS_SUCCESS, "nginx:1", holder),
		s.ownedChild("dependent-child", shared.STATUS_PRESENT, "nginx:1", dependent))

	s.reconcileExport(c, holder)

	got := &raczylocomv1.ClusterImageExport{}
	require.NoError(s.T(), c.Get(s.ctx, client.ObjectKeyFromObject(holder), got))
	assert.True(s.T(), got.Status.KeepImages)
}

func (s *ControllerTestSuite) TestUpgrade_KeepsArchivesWhenChildrenAreGone() {
	holder := s.upgradeExport("holder", shared.STATUS_SUCCESS, func(e *raczylocomv1.ClusterImageExport) {
		e.Status.TotalImages = 1
	})
	dependent := s.upgradeExport("dependent", shared.STATUS_SUCCESS)
	c := s.newFakeClient(holder, dependent, s.ownedChild("dependent-child", shared.STATUS_PRESENT, "nginx:1", dependent))
	require.NoError(s.T(), c.Delete(s.ctx, holder))

	s.reconcileExport(c, holder)

	assert.Empty(s.T(), s.jobs(c))
	s.assertExportGone(c, holder)
}

func (s *ControllerTestSuite) TestClusterImageExport_TotalCountsChildren() {
	cases := map[string]struct {
		images []string
		gone   bool
		total  int
	}{
		"image listed twice":    {[]string{"nginx:1", "nginx:1"}, false, 1},
		"workload left mid-run": {[]string{"nginx:1"}, true, 2},
	}
	for name, tc := range cases {
		s.Run(name, func() {
			export := s.upgradeExport("exp", "", func(e *raczylocomv1.ClusterImageExport) {
				e.Spec.AdditionalImages = tc.images
			})
			objects := []client.Object{export}
			if tc.gone {
				objects = append(objects, s.ownedChild("gone", shared.STATUS_SUCCESS, "redis:1", export))
			}
			c := s.newFakeClient(objects...)
			s.reconcileExport(c, export)
			s.succeedChildren(c, tc.total)
			s.reconcileExport(c, export)

			got := &raczylocomv1.ClusterImageExport{}
			require.NoError(s.T(), c.Get(s.ctx, client.ObjectKeyFromObject(export), got))
			assert.Equal(s.T(), tc.total, got.Status.TotalImages)
			assert.Equal(s.T(), shared.STATUS_SUCCESS, got.Status.Progress)
		})
	}
}

func (s *ControllerTestSuite) TestClusterImageExport_FailedImageDoesNotStopOthers() {
	export := s.upgradeExport("exp", "", func(e *raczylocomv1.ClusterImageExport) {
		e.Spec.AdditionalImages = []string{"nginx:1"}
	})
	c := s.newFakeClient(export)
	s.reconcileExport(c, export)
	children := &raczylocomv1.ClusterImageList{}
	require.NoError(s.T(), c.List(s.ctx, children))
	require.Len(s.T(), children.Items, 1)
	failed := children.Items[0]
	failed.Status.Progress = shared.STATUS_FAILED
	require.NoError(s.T(), c.Status().Update(s.ctx, &failed))

	require.NoError(s.T(), c.Get(s.ctx, client.ObjectKeyFromObject(export), export))
	export.Spec.AdditionalImages = append(export.Spec.AdditionalImages, "redis:1")
	require.NoError(s.T(), c.Update(s.ctx, export))
	s.reconcileExport(c, export)

	require.NoError(s.T(), c.List(s.ctx, children))
	assert.Len(s.T(), children.Items, 2)
}

func (s *ControllerTestSuite) TestClusterImageExport_RelativeBasePathStaysInBucket() {
	for progress, want := range map[string]string{"": "/backups", shared.STATUS_RUNNING: "backups"} {
		s.Run("progress "+progress, func() {
			export := s.upgradeExport("exp", progress, func(e *raczylocomv1.ClusterImageExport) {
				e.Spec.BasePath = "backups"
				e.Spec.AdditionalImages = []string{"nginx:1"}
			})
			c := s.newFakeClient(export)
			s.reconcileExport(c, export)
			s.reconcileExport(c, export)

			children := &raczylocomv1.ClusterImageList{}
			require.NoError(s.T(), c.List(s.ctx, children))
			require.Len(s.T(), children.Items, 1)
			assert.Equal(s.T(), want, children.Items[0].Spec.ExportPath)

			got := &raczylocomv1.ClusterImageExport{}
			require.NoError(s.T(), c.Get(s.ctx, client.ObjectKeyFromObject(export), got))
			assert.Empty(s.T(), got.Status.PreviousLocations)
		})
	}
}
