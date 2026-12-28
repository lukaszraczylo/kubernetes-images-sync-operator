package raczylocom

import (
	"context"
	"crypto/md5" // #nosec G501
	"fmt"
	"strings"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	raczylocomv1 "github.com/lukaszraczylo/kubernetes-images-sync-operator/api/raczylo.com/v1"
	"github.com/lukaszraczylo/kubernetes-images-sync-operator/internal/shared"
)

const (
	testAccessKey = "AKIAEXAMPLE"
	testSecretKey = "s3cr3t-value"
)

func (s *ControllerTestSuite) newExport(name string, mutate ...func(*raczylocomv1.ClusterImageExport)) *raczylocomv1.ClusterImageExport {
	return s.upgradeExport(name, "", mutate...)
}

func (s *ControllerTestSuite) getExport(c client.Client, export *raczylocomv1.ClusterImageExport) *raczylocomv1.ClusterImageExport {
	got := &raczylocomv1.ClusterImageExport{}
	require.NoError(s.T(), c.Get(s.ctx, client.ObjectKeyFromObject(export), got))
	return got
}

func (s *ControllerTestSuite) listChildren(c client.Client) []raczylocomv1.ClusterImage {
	children := &raczylocomv1.ClusterImageList{}
	require.NoError(s.T(), c.List(s.ctx, children))
	return children.Items
}

func (s *ControllerTestSuite) listSecrets(c client.Client) []corev1.Secret {
	secrets := &corev1.SecretList{}
	require.NoError(s.T(), c.List(s.ctx, secrets))
	return secrets.Items
}

// backupJob reconciles a PENDING child and returns its Job.
func (s *ControllerTestSuite) backupJob(c client.Client, child *raczylocomv1.ClusterImage) *batchv1.Job {
	r := &ClusterImageReconciler{Client: c, Scheme: s.scheme}
	_, err := r.Reconcile(s.ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(child)})
	require.NoError(s.T(), err)
	job := &batchv1.Job{}
	require.NoError(s.T(), c.Get(s.ctx, types.NamespacedName{Namespace: child.Namespace, Name: "img-export-" + child.Name}, job))
	return job
}

func script(job *batchv1.Job) string { return job.Spec.Template.Spec.Containers[0].Args[2] }

func claimOf(job *batchv1.Job) (claim, mount string) {
	for _, volume := range job.Spec.Template.Spec.Volumes {
		if volume.PersistentVolumeClaim == nil {
			continue
		}
		for _, m := range job.Spec.Template.Spec.Containers[0].VolumeMounts {
			if m.Name == volume.Name {
				return volume.PersistentVolumeClaim.ClaimName, m.MountPath
			}
		}
	}
	return "", ""
}

func fileStorage(claim, basePath string) func(*raczylocomv1.ClusterImageExport) {
	return func(e *raczylocomv1.ClusterImageExport) {
		e.Spec.BasePath = basePath
		e.Spec.Storage = raczylocomv1.ClusterImageStorageSpec{StorageTarget: shared.STORAGE_FILE}
		if claim != "" {
			e.Spec.Storage.File = &raczylocomv1.ClusterImageStorageFile{ClaimName: claim}
		}
		e.Spec.AdditionalImages = []string{"nginx:1"}
		e.Spec.MaxConcurrentJobs = 5
	}
}

func (s *ControllerTestSuite) startChild(c client.Client, export *raczylocomv1.ClusterImageExport) *raczylocomv1.ClusterImage {
	s.reconcileExport(c, export)
	children := s.listChildren(c)
	require.Len(s.T(), children, 1)
	child := &children[0]
	child.Status.Progress = shared.STATUS_PENDING
	require.NoError(s.T(), c.Status().Update(s.ctx, child))
	return child
}

func (s *ControllerTestSuite) TestFileExport_UsesTheClaim() {
	export := s.newExport("vol", fileStorage("backups", "../images"))
	c := s.newFakeClient(export)
	job := s.backupJob(c, s.startChild(c, export))

	claim, mount := claimOf(job)
	assert.Equal(s.T(), "backups", claim)
	assert.Equal(s.T(), "/backup", mount)
	assert.Contains(s.T(), script(job), "'/backup/images/vol/nginx-1.tar'")
	assert.Equal(s.T(), int64(1001), *job.Spec.Template.Spec.SecurityContext.FSGroup)
	assert.Empty(s.T(), s.getExport(c, export).Status.Warning)

	require.NoError(s.T(), c.Delete(s.ctx, s.getExport(c, export)))
	s.reconcileExport(c, export)

	cleanup := &batchv1.Job{}
	require.NoError(s.T(), c.Get(s.ctx, types.NamespacedName{Namespace: export.Namespace, Name: cleanupJobName(export)}, cleanup))
	claim, mount = claimOf(cleanup)
	assert.Equal(s.T(), "backups", claim)
	assert.Contains(s.T(), script(cleanup), "'"+mount+"/images/vol/'")
}

func (s *ControllerTestSuite) TestFileExport_WithoutClaimKeepsTheJobAndWarns() {
	export := s.newExport("novol", fileStorage("", "/images"))
	c := s.newFakeClient(export)
	job := s.backupJob(c, s.startChild(c, export))

	assert.Empty(s.T(), job.Spec.Template.Spec.Volumes)
	assert.Nil(s.T(), job.Spec.Template.Spec.SecurityContext)
	assert.Contains(s.T(), script(job), "'/images/novol/nginx-1.tar'")
	assert.Contains(s.T(), s.getExport(c, export).Status.Warning, "claimName")
}

func s3Storage(secretName string, inline bool) func(*raczylocomv1.ClusterImageExport) {
	return func(e *raczylocomv1.ClusterImageExport) {
		e.Spec.BasePath = "/images"
		e.Spec.Storage = raczylocomv1.ClusterImageStorageSpec{
			StorageTarget: shared.STORAGE_S3,
			S3:            raczylocomv1.ClusterImageStorageS3{Bucket: "b", Region: "r", SecretName: secretName},
		}
		if inline {
			e.Spec.Storage.S3.AccessKey = testAccessKey
			e.Spec.Storage.S3.SecretKey = testSecretKey
		}
		e.Spec.AdditionalImages = []string{"nginx:1"}
		e.Spec.MaxConcurrentJobs = 5
		e.Annotations = map[string]string{corev1.LastAppliedConfigAnnotation: `{"secretKey":"` + testSecretKey + `"}`}
	}
}

func secretEnv(job *batchv1.Job) map[string]string {
	refs := map[string]string{}
	for _, env := range job.Spec.Template.Spec.Containers[0].Env {
		if env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil {
			refs[env.Name] = env.ValueFrom.SecretKeyRef.Name + "/" + env.ValueFrom.SecretKeyRef.Key
		}
	}
	return refs
}

func (s *ControllerTestSuite) assertKeysHidden(job *batchv1.Job) {
	data, err := job.Marshal()
	require.NoError(s.T(), err)
	assert.NotContains(s.T(), string(data), testAccessKey)
	assert.NotContains(s.T(), string(data), testSecretKey)
}

func (s *ControllerTestSuite) TestS3Export_KeysAreNotInJobs() {
	export := s.newExport("keys", s3Storage("", true))
	c := s.newFakeClient(export)
	job := s.backupJob(c, s.startChild(c, export))
	s.assertKeysHidden(job)

	secrets := s.listSecrets(c)
	require.Len(s.T(), secrets, 1)
	assert.Equal(s.T(), testSecretKey, secrets[0].StringData["AWS_SECRET_ACCESS_KEY"])
	assert.Equal(s.T(), job.Name, secrets[0].OwnerReferences[0].Name)
	assert.Equal(s.T(), secrets[0].Name+"/AWS_ACCESS_KEY_ID", secretEnv(job)["AWS_ACCESS_KEY_ID"])

	require.NoError(s.T(), c.Delete(s.ctx, s.getExport(c, export)))
	s.reconcileExport(c, export)
	cleanup := &batchv1.Job{}
	require.NoError(s.T(), c.Get(s.ctx, types.NamespacedName{Namespace: export.Namespace, Name: cleanupJobName(export)}, cleanup))
	s.assertKeysHidden(cleanup)
	assert.Len(s.T(), s.listSecrets(c), 2)
	assert.NotEmpty(s.T(), secretEnv(cleanup))
}

func (s *ControllerTestSuite) TestS3Export_SecretName() {
	export := s.newExport("named", s3Storage("creds", false))
	c := s.newFakeClient(export)
	job := s.backupJob(c, s.startChild(c, export))

	assert.Equal(s.T(), "creds/AWS_SECRET_ACCESS_KEY", secretEnv(job)["AWS_SECRET_ACCESS_KEY"])
	assert.Empty(s.T(), s.listSecrets(c))
}

// An image-only upgrade keeps the old ClusterRole, which cannot create Secrets.
func (s *ControllerTestSuite) TestS3Export_OldRoleKeepsBackupsRunning() {
	export := s.newExport("oldrole", s3Storage("", true))
	c := interceptor.NewClient(s.newFakeClient(export).(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				return errors.NewForbidden(corev1.Resource("secrets"), obj.GetName(), fmt.Errorf(`User "x" cannot create resource "secrets"`))
			}
			return w.Create(ctx, obj, opts...)
		},
	})
	job := s.backupJob(c, s.startChild(c, export))

	assert.Contains(s.T(), script(job), testSecretKey)
}

func (s *ControllerTestSuite) TestArchiveNames_DoNotCollide() {
	export := s.newExport("names", func(e *raczylocomv1.ClusterImageExport) {
		e.Spec.AdditionalImages = []string{"a/b:c", "a-b:c"}
	})
	c := s.newFakeClient(export)
	s.reconcileExport(c, export)

	archives := map[string]string{}
	for _, child := range s.listChildren(c) {
		archives[archiveName(&child)] = child.Spec.FullName
	}
	assert.Len(s.T(), archives, 2)
	assert.Equal(s.T(), "a-b:c", archives["a-b-c"], "one image keeps the plain name")
}

func (s *ControllerTestSuite) TestArchiveNames_ExistingCollisionIsReported() {
	export := s.upgradeExport("clash", shared.STATUS_SUCCESS)
	first := s.ownedChild("one", shared.STATUS_SUCCESS, "a/b:c", export)
	second := s.ownedChild("two", shared.STATUS_SUCCESS, "a-b:c", export)
	c := s.newFakeClient(export, first, second)
	s.reconcileExport(c, export)

	assert.Contains(s.T(), s.getExport(c, export).Status.Warning, "a-b-c")
	assert.Len(s.T(), s.listChildren(c), 2)
}

func (s *ControllerTestSuite) TestExport_UnparseableImageIsSkipped() {
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "d", Namespace: "default"}}
	deployment.Spec.Template.Spec.Containers = []corev1.Container{{Name: "bad", Image: "a@md5:1"}, {Name: "good", Image: "nginx:1"}}
	export := s.newExport("skip")
	c := s.newFakeClient(export, deployment)
	s.reconcileExport(c, export)

	require.Len(s.T(), s.listChildren(c), 1)
	assert.Contains(s.T(), s.getExport(c, export).Status.Warning, "a@md5:1")
}

func (s *ControllerTestSuite) TestExport_NoMatchingImageEnds() {
	export := s.newExport("empty", func(e *raczylocomv1.ClusterImageExport) {
		e.Spec.TTLDaysAfterFinished = ptr.To(int32(1))
	})
	c := s.newFakeClient(export)
	s.reconcileExport(c, export)

	got := s.getExport(c, export)
	assert.Equal(s.T(), shared.STATUS_FAILED, got.Status.Progress)
	assert.Nil(s.T(), got.Status.CompletedAt, "an empty export must not count for retention")
	assert.Contains(s.T(), got.Status.Warning, "no image")

	got.Spec.AdditionalImages = []string{"nginx:1"}
	require.NoError(s.T(), c.Update(s.ctx, got))
	s.reconcileExport(c, got)
	assert.Equal(s.T(), shared.STATUS_RUNNING, s.getExport(c, export).Status.Progress)
}

func (s *ControllerTestSuite) TestExport_StatefulSetsAndBarePods() {
	statefulSet := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "default"}}
	statefulSet.Spec.Template.Spec.Containers = []corev1.Container{{Name: "db", Image: "postgres:1"}}
	pod := func(name, image string, phase corev1.PodPhase, owners ...metav1.OwnerReference) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", OwnerReferences: owners},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: image}}},
			Status:     corev1.PodStatus{Phase: phase},
		}
	}
	objects := []client.Object{
		statefulSet,
		pod("bare", "redis:1", corev1.PodRunning),
		pod("pulling", "typo:1", corev1.PodPending),
		pod("owned", "owned:1", corev1.PodRunning, metav1.OwnerReference{Kind: "ReplicaSet", Name: "r", UID: "r", Controller: ptr.To(true)}),
	}

	images := func(export *raczylocomv1.ClusterImageExport) string {
		c := s.newFakeClient(append([]client.Object{export}, objects...)...)
		s.reconcileExport(c, export)
		names := make([]string, 0, len(objects))
		for _, child := range s.listChildren(c) {
			names = append(names, child.Spec.FullName)
		}
		return strings.Join(names, " ")
	}

	got := images(s.newExport("all"))
	assert.ElementsMatch(s.T(), []string{"postgres:1", "redis:1"}, strings.Fields(got))
	assert.Empty(s.T(), images(s.upgradeExport("old", shared.STATUS_SUCCESS)), "older exports keep their image set")
}

func (s *ControllerTestSuite) TestExport_RegistryPortKeepsTheName() {
	export := s.newExport("port", func(e *raczylocomv1.ClusterImageExport) {
		e.Spec.AdditionalImages = []string{"reg:5000/app:2"}
	})
	c := s.newFakeClient(export)
	s.reconcileExport(c, export)

	children := s.listChildren(c)
	require.Len(s.T(), children, 1)
	assert.Equal(s.T(), "reg:5000/app", children[0].Spec.Image)
	assert.Equal(s.T(), "2", children[0].Spec.Tag)
	// The name an earlier release computed, from Image "reg" and Tag "5000/app:2".
	stamp := s.getExport(c, export).Annotations["export.raczylo.com/creation-timestamp"]
	assert.Equal(s.T(), md5Name("port"+"reg"+"5000/app:2"+stamp), children[0].Name)
}

func md5Name(value string) string {
	return fmt.Sprintf("%x", md5.Sum([]byte(value)))[:14] // #nosec G401 - names only
}

// Jobs that someone else made must not take the slots of all exports.
func (s *ControllerTestSuite) TestActiveJobs_IgnoreForgedJobs() {
	owner := s.createClusterImage("real", "x")
	owner.UID = "real-uid"
	job := func(name, image string, uid types.UID, suspend bool) *batchv1.Job {
		return &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: testNamespace, Labels: map[string]string{shared.LABEL_APP: "image-export"},
				OwnerReferences: []metav1.OwnerReference{{Kind: "ClusterImage", Name: image, UID: uid, Controller: ptr.To(true)}},
			},
			Spec: batchv1.JobSpec{Suspend: ptr.To(suspend)},
		}
	}
	c := s.newFakeClient(owner,
		job("img-export-real", "real", "real-uid", false),
		job("other-name", "real", "real-uid", false),
		job("img-export-real2", "real", "real-uid", true),
	)
	r := &ClusterImageReconciler{Client: c, Scheme: s.scheme}
	active, err := r.activeBackupJobs(s.ctx, s.createClusterImage("self", "x"))
	require.NoError(s.T(), err)
	assert.Equal(s.T(), 1, active)
}

func (s *ControllerTestSuite) TestS3Export_QuotaDoesNotExposeKeys() {
	export := s.newExport("quota", s3Storage("", true))
	c := interceptor.NewClient(s.newFakeClient(export).(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				return errors.NewForbidden(corev1.Resource("secrets"), obj.GetName(), fmt.Errorf("exceeded quota: q"))
			}
			return w.Create(ctx, obj, opts...)
		},
	})
	child := s.startChild(c, export)
	r := &ClusterImageReconciler{Client: c, Scheme: s.scheme}
	_, err := r.Reconcile(s.ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(child)})
	require.Error(s.T(), err)
	jobs := &batchv1.JobList{}
	require.NoError(s.T(), c.List(s.ctx, jobs))
	assert.Empty(s.T(), jobs.Items)
}

// Other tools keep the whole spec in an annotation of their own.
func (s *ControllerTestSuite) TestS3Export_AnnotationsWithKeysAreDropped() {
	export := s.newExport("kapp", s3Storage("", true), func(e *raczylocomv1.ClusterImageExport) {
		e.Annotations = map[string]string{"kapp.k14s.io/original": testSecretKey, "keep": "me"}
	})
	c := s.newFakeClient(export)
	job := s.backupJob(c, s.startChild(c, export))
	s.assertKeysHidden(job)
	assert.Equal(s.T(), "me", job.Annotations["keep"])
}

func (s *ControllerTestSuite) TestExportWarning_IsBounded() {
	long := "a@b@" + strings.Repeat("x", 1<<20)
	warning := exportWarning(s.newExport("long"), 1, []string{long, long + "1", long + "2"}, nil)
	assert.Less(s.T(), len(warning), 2048)
}

// "ngin" + "xlatest" and "nginx" + "latest" give one hash.
func (s *ControllerTestSuite) TestExport_ChildNameCollision() {
	export := s.newExport("hash", func(e *raczylocomv1.ClusterImageExport) {
		e.Spec.AdditionalImages = []string{"ngin:xlatest", "nginx:latest"}
	})
	c := s.newFakeClient(export)
	s.reconcileExport(c, export)
	s.reconcileExport(c, export)

	assert.Len(s.T(), s.listChildren(c), 2)
	assert.Equal(s.T(), 2, s.getExport(c, export).Status.TotalImages)
}

func (s *ControllerTestSuite) TestUpgrade_OptedInFailedExportCompletes() {
	export := s.upgradeExport("optin", shared.STATUS_RUNNING, func(e *raczylocomv1.ClusterImageExport) {
		e.Annotations = map[string]string{autoCleanupAnnotation: "true"}
		e.Spec.AdditionalImages = []string{"nginx:1"}
	})
	c := s.newFakeClient(export)
	s.reconcileExport(c, export)
	child := s.listChildren(c)[0]
	child.Status.Progress = shared.STATUS_FAILED
	require.NoError(s.T(), c.Status().Update(s.ctx, &child))
	s.reconcileExport(c, export)

	assert.NotNil(s.T(), s.getExport(c, export).Status.CompletedAt)
}

// On a claim, "team" and "/team/a" are nested directories.
func (s *ControllerTestSuite) TestCleanup_RelativeClaimPathsOverlap() {
	outer := raczylocomv1.StorageLocation{Target: shared.STORAGE_FILE, BasePath: "team", ClaimName: "c"}
	inner := raczylocomv1.StorageLocation{Target: shared.STORAGE_FILE, BasePath: "/team/a", ClaimName: "c"}
	assert.True(s.T(), overlaps(outer, inner, "a", "b"))
}

// A late image that fails must not move a good backup under maxFailed.
func (s *ControllerTestSuite) TestRetention_SucceededExportIsNotAFailedOne() {
	export := func(name string, age int, succeeded bool) *raczylocomv1.ClusterImageExport {
		return s.upgradeExport(name, shared.STATUS_FAILED, func(e *raczylocomv1.ClusterImageExport) {
			e.Spec.Retention = &raczylocomv1.RetentionPolicy{MaxSuccessful: ptr.To(int32(3)), MaxFailed: ptr.To(int32(0))}
			e.Status.CleanupEligible = true
			e.Status.Succeeded = succeeded
			e.Status.CompletedAt = ptr.To(metav1.NewTime(time.Now().Add(-time.Duration(age) * time.Hour)))
		})
	}
	good, bad := export("good", 2, true), export("bad", 1, false)
	c := s.newFakeClient(good, bad)
	r := &ClusterImageExportReconciler{Client: c, Scheme: s.scheme}
	require.NoError(s.T(), r.cleanupByRetention(s.ctx, bad))

	assert.True(s.T(), s.getExport(c, good).DeletionTimestamp.IsZero())
	assert.False(s.T(), s.getExport(c, bad).DeletionTimestamp.IsZero())
}

// An earlier release ignored a basePath edit, so the upgrade must not act on it.
func (s *ControllerTestSuite) TestUpgrade_EarlierEditDoesNotExportAgain() {
	export := s.upgradeExport("edited", shared.STATUS_SUCCESS, func(e *raczylocomv1.ClusterImageExport) {
		e.Spec.AdditionalImages = []string{"nginx:1"}
	})
	child := s.ownedChild("kept", shared.STATUS_SUCCESS, "nginx:1", export)
	child.Spec.ExportPath = "/before-the-edit"
	c := s.newFakeClient(export, child)
	s.reconcileExport(c, export)
	s.reconcileExport(c, export)
	require.NoError(s.T(), c.Get(s.ctx, client.ObjectKeyFromObject(child), &raczylocomv1.ClusterImage{}))

	// An edit after the upgrade still moves the images that are at the recorded location.
	got := s.getExport(c, export)
	current := s.ownedChild("moved", shared.STATUS_SUCCESS, "busybox:1", got)
	require.NoError(s.T(), c.Create(s.ctx, current))
	got.Spec.BasePath = "/after"
	require.NoError(s.T(), c.Update(s.ctx, got))
	s.reconcileExport(c, got)
	assert.True(s.T(), errors.IsNotFound(c.Get(s.ctx, client.ObjectKeyFromObject(current), &raczylocomv1.ClusterImage{})))
}
