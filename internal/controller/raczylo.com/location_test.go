package raczylocom

import (
	"os/exec"
	"strings"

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

var testStore = raczylocomv1.S3Location{Bucket: "test-bucket", Region: "us-east-1"}

func (s *ControllerTestSuite) TestClusterImage_PresentOnlyAtSameDestination() {
	type mutate = func(*raczylocomv1.ClusterImage)
	owned := func(uid string) mutate {
		return func(ci *raczylocomv1.ClusterImage) {
			ci.OwnerReferences = []metav1.OwnerReference{{UID: types.UID(uid), Controller: ptr.To(true)}}
		}
	}
	cases := map[string]struct {
		change mutate
		status string
		want   bool
	}{
		"same destination": {func(*raczylocomv1.ClusterImage) {}, shared.STATUS_SUCCESS, true},
		"present":          {func(*raczylocomv1.ClusterImage) {}, shared.STATUS_PRESENT, true},
		"still uploading":  {func(*raczylocomv1.ClusterImage) {}, shared.STATUS_RUNNING, false},
		"other namespace":  {func(ci *raczylocomv1.ClusterImage) { ci.Namespace = "other" }, shared.STATUS_SUCCESS, false},
		"other export":     {func(ci *raczylocomv1.ClusterImage) { ci.Spec.ExportName = "other" }, shared.STATUS_SUCCESS, false},
		"other instance":   {owned("old"), shared.STATUS_SUCCESS, false},
		"other storage":    {func(ci *raczylocomv1.ClusterImage) { ci.Spec.Storage = shared.STORAGE_FILE }, shared.STATUS_SUCCESS, false},
		"other path":       {func(ci *raczylocomv1.ClusterImage) { ci.Spec.ExportPath = "/moved" }, shared.STATUS_SUCCESS, false},
		"other bucket":     {func(ci *raczylocomv1.ClusterImage) { ci.Spec.S3.Bucket = "other" }, shared.STATUS_SUCCESS, false},
		"other endpoint":   {func(ci *raczylocomv1.ClusterImage) { ci.Spec.S3.Endpoint = "http://minio" }, shared.STATUS_SUCCESS, false},
		"unknown store":    {func(ci *raczylocomv1.ClusterImage) { ci.Spec.S3 = nil }, shared.STATUS_SUCCESS, false},
	}
	for name, tc := range cases {
		s.Run(name, func() {
			child := func(childName string) *raczylocomv1.ClusterImage {
				return s.createClusterImage(childName, "exp", func(ci *raczylocomv1.ClusterImage) {
					ci.Spec.S3 = testStore.DeepCopy()
					owned("current")(ci)
				})
			}
			done, next := child("done"), child("next")
			done.Status.Progress = tc.status
			tc.change(done)
			r := &ClusterImageReconciler{Client: s.newFakeClient(done, next), Scheme: s.scheme}

			got, err := r.checkImageExists(s.ctx, next)
			require.NoError(s.T(), err)
			assert.Equal(s.T(), tc.want, got)
		})
	}
}

func (s *ControllerTestSuite) TestClusterImageExport_ReexportsChildOnStoreChange() {
	cases := map[string]func(*raczylocomv1.ClusterImageExportSpec){
		"bucket":   func(spec *raczylocomv1.ClusterImageExportSpec) { spec.Storage.S3.Bucket = "other" },
		"region":   func(spec *raczylocomv1.ClusterImageExportSpec) { spec.Storage.S3.Region = "eu-west-1" },
		"endpoint": func(spec *raczylocomv1.ClusterImageExportSpec) { spec.Storage.S3.Endpoint = "http://minio" },
	}
	for name, mutate := range cases {
		s.Run(name, func() {
			c, r, req, childName := s.exportWithChild(shared.STATUS_SUCCESS)
			s.updateExportSpec(c, req, mutate)
			for range 2 {
				_, err := r.Reconcile(s.ctx, req)
				require.NoError(s.T(), err)
			}

			export := &raczylocomv1.ClusterImageExport{}
			require.NoError(s.T(), c.Get(s.ctx, req.NamespacedName, export))
			child := &raczylocomv1.ClusterImage{}
			require.NoError(s.T(), c.Get(s.ctx, client.ObjectKey{Namespace: testNamespace, Name: childName}, child))
			assert.Equal(s.T(), exportLocation(export).S3, child.Spec.S3)
			assert.Empty(s.T(), child.Status.Progress)
			assert.Equal(s.T(), []raczylocomv1.StorageLocation{{Target: shared.STORAGE_S3, BasePath: "/backup", S3: &testStore}},
				export.Status.PreviousLocations)
		})
	}
}

// An upgrade finds children without spec.s3 and must not export them again.
func (s *ControllerTestSuite) TestClusterImageExport_AdoptsChildWithoutStore() {
	c, r, req, childName := s.exportWithChild(shared.STATUS_SUCCESS)
	key := client.ObjectKey{Namespace: testNamespace, Name: childName}
	child := &raczylocomv1.ClusterImage{}
	require.NoError(s.T(), c.Get(s.ctx, key, child))
	child.Spec.S3 = nil
	require.NoError(s.T(), c.Update(s.ctx, child))

	_, err := r.Reconcile(s.ctx, req)
	require.NoError(s.T(), err)

	require.NoError(s.T(), c.Get(s.ctx, key, child))
	assert.Equal(s.T(), &testStore, child.Spec.S3)
	assert.Equal(s.T(), shared.STATUS_SUCCESS, child.Status.Progress)
}

// cleanupScript deletes the export and returns its cleanup script, empty without a Job.
func (s *ControllerTestSuite) cleanupScript(export *raczylocomv1.ClusterImageExport, others ...client.Object) string {
	c := s.newFakeClient(append(others, export)...)
	r := &ClusterImageExportReconciler{Client: c, Scheme: s.scheme}
	_, err := r.Reconcile(s.ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(export)})
	require.NoError(s.T(), err)
	s.assertExportGone(c, export)
	jobs := s.jobs(c)
	if len(jobs) == 0 {
		return ""
	}
	return jobs[0].Spec.Template.Spec.Containers[0].Args[2]
}

func (s *ControllerTestSuite) TestClusterImageExport_CleansPreviousLocations() {
	export := s.deletingExport("moved")
	export.Status.PreviousLocations = []raczylocomv1.StorageLocation{
		{Target: shared.STORAGE_S3, BasePath: "/old", S3: &raczylocomv1.S3Location{Bucket: "old-bucket", Region: "eu-west-1"}},
	}

	script := s.cleanupScript(export)
	assert.Contains(s.T(), script, "'s3://test-bucket/backup/moved/'")
	assert.Contains(s.T(), script, "--region='eu-west-1' -- 's3://old-bucket/old/moved/'")
}

func (s *ControllerTestSuite) TestClusterImageExport_CleansLocationOfUnsyncedChild() {
	export := s.deletingExport("unsynced")
	child := s.createClusterImage("child", "unsynced", func(ci *raczylocomv1.ClusterImage) {
		ci.Spec.ExportPath = "/old"
		ci.OwnerReferences = []metav1.OwnerReference{{UID: "test-uid-export", Controller: ptr.To(true)}}
	})

	assert.Contains(s.T(), s.cleanupScript(export, child), "'s3://test-bucket/old/unsynced/'")
}

func (s *ControllerTestSuite) TestClusterImageExport_KeepsImagesAnotherExportCanOwn() {
	other := func(name, namespace, basePath string) *raczylocomv1.ClusterImageExport {
		return s.createClusterImageExport(name, func(e *raczylocomv1.ClusterImageExport) {
			e.Namespace, e.Spec.BasePath = namespace, basePath
		})
	}
	cases := map[string]struct {
		other *raczylocomv1.ClusterImageExport
		kept  bool
	}{
		"same name elsewhere": {other("shared", "team-b", "/backup"), true},
		"nested inside":       {other("inner", testNamespace, "/backup/shared"), true},
		"unrelated":           {other("shared-2", testNamespace, "/backup"), false},
	}
	for name, tc := range cases {
		s.Run(name, func() {
			script := s.cleanupScript(s.deletingExport("shared"), tc.other)
			assert.Equal(s.T(), !tc.kept, strings.Contains(script, "/backup/shared/"), script)
		})
	}
}

func (s *ControllerTestSuite) TestClusterImageExport_FileLocationNeverReachesS3() {
	export := s.deletingExport("tricky")
	export.Spec.Storage.StorageTarget = shared.STORAGE_FILE
	export.Spec.BasePath = "s3://victim/backups"

	assert.Contains(s.T(), s.cleanupScript(export), "-- './s3://victim/backups/tricky/'")
}

// A ClusterImage is weaker evidence than the status the operator wrote.
func (s *ControllerTestSuite) TestClusterImageExport_IgnoresStoreNamedByChild() {
	planted := func(name string, owned bool) *raczylocomv1.ClusterImage {
		return s.createClusterImage(name, "target", func(ci *raczylocomv1.ClusterImage) {
			ci.Spec.ExportPath = "/" + name
			ci.Spec.S3 = &raczylocomv1.S3Location{Bucket: "attacker", Endpoint: "http://attacker"}
			if owned {
				ci.OwnerReferences = []metav1.OwnerReference{{UID: "test-uid-export", Controller: ptr.To(true)}}
			}
		})
	}
	export := s.deletingExport("target")
	location := exportLocation(export)
	export.Status.CurrentLocation = &location

	script := s.cleanupScript(export, planted("stranger", false), planted("owned", true))
	assert.NotContains(s.T(), script, "attacker")
	assert.NotContains(s.T(), script, "/stranger/")
	assert.NotContains(s.T(), script, "/owned/")
}

func (s *ControllerTestSuite) TestClusterImageExport_SkipsStoredBucketWithSlash() {
	export := s.deletingExport("slash")
	export.Status.PreviousLocations = []raczylocomv1.StorageLocation{
		{Target: shared.STORAGE_S3, BasePath: "/x", S3: &raczylocomv1.S3Location{Bucket: "victim/dir"}},
	}

	assert.NotContains(s.T(), s.cleanupScript(export), "victim")
}

func (s *ControllerTestSuite) TestClusterImageExport_CleanupKeepsRegionAfterTargetChange() {
	export := s.deletingExport("regional")
	export.Spec.Storage.StorageTarget = shared.STORAGE_FILE
	old := testStore
	export.Status.PreviousLocations = []raczylocomv1.StorageLocation{{Target: shared.STORAGE_S3, BasePath: "/backup", S3: &old}}

	assert.Contains(s.T(), s.cleanupScript(export), "--region='us-east-1'")
}

func (s *ControllerTestSuite) TestClusterImageExport_FailedCleanupDoesNotSkipOthers() {
	export := s.deletingExport("partial")
	export.Status.PreviousLocations = []raczylocomv1.StorageLocation{{Target: shared.STORAGE_FILE, BasePath: "/old"}}
	script := strings.ReplaceAll(s.cleanupScript(export), "$$", "$")

	out, err := exec.Command("/bin/bash", "-c", `n=0; worker(){ n=$((n+1)); echo "$n"; false; }; `+
		strings.ReplaceAll(script, "./worker", "worker")).Output()
	assert.Error(s.T(), err)
	assert.Equal(s.T(), "1\n2\n", string(out))
}

// S3 keys are literal, so ".." does not leave a directory there.
func (s *ControllerTestSuite) TestOverlaps() {
	at := func(target, basePath string) raczylocomv1.StorageLocation {
		location := raczylocomv1.StorageLocation{Target: target, BasePath: basePath}
		if target == shared.STORAGE_S3 {
			location.S3 = &testStore
		}
		return location
	}
	assert.True(s.T(), overlaps(at(shared.STORAGE_S3, "/a"), at(shared.STORAGE_S3, "/a/x/../z"), "x", "b"))
	assert.False(s.T(), overlaps(at(shared.STORAGE_S3, "/z"), at(shared.STORAGE_S3, "/a/../z"), "x", "x"))
	assert.True(s.T(), overlaps(at(shared.STORAGE_FILE, "/z"), at(shared.STORAGE_FILE, "/a/../z"), "x", "x"))
}
