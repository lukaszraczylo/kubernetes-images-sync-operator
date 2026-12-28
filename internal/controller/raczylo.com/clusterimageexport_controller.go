package raczylocom

import (
	"context"
	"crypto/md5" // #nosec G501 - MD5 used for non-cryptographic unique identifiers only
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	raczylocomv1 "github.com/lukaszraczylo/kubernetes-images-sync-operator/api/raczylo.com/v1"
	shared "github.com/lukaszraczylo/kubernetes-images-sync-operator/internal/shared"
)

// ClusterImageExportReconciler reconciles a ClusterImageExport object
type ClusterImageExportReconciler struct {
	client.Client
	Scheme         *runtime.Scheme
	podAnnotations map[string]string
	apiReader      client.Reader // uncached, so ServiceAccounts need only get
}

func (r *ClusterImageExportReconciler) InjectPodAnnotations(annotations map[string]string) {
	r.podAnnotations = annotations
}

// +kubebuilder:rbac:groups=raczylo.com,resources=*,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=raczylo.com,resources=*/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=raczylo.com,resources=*/finalizers,verbs=update
// additional RBAC rules
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=daemonsets,verbs=get;list;watch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=batch,resources=cronjobs,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=create

const clusterImageExportFinalizer = "raczylo.com/clusterimageexport-finalizer"

// autoCleanupAnnotation opts an export from an earlier release in to TTL and retention.
const autoCleanupAnnotation = "raczylo.com/auto-cleanup"

// exportUIDAnnotation marks the cleanup Job that belongs to one export object.
const exportUIDAnnotation = "raczylo.com/export-uid"

const cleanupJobSuffixLen = 9 // "-" and 8 hex characters

//nolint:gocyclo // single reconcile state machine; splitting is out of scope
func (r *ClusterImageExportReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	l := log.FromContext(ctx)
	// l.Info("Reconciling ClusterImageExport")

	// Fetch the ClusterImageExport instance
	clusterImageExport := &raczylocomv1.ClusterImageExport{}
	if err := r.Get(ctx, req.NamespacedName, clusterImageExport); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !clusterImageExport.DeletionTimestamp.IsZero() {
		return r.handleDeletion(ctx, clusterImageExport)
	}

	// Set before any location is recorded, because the location depends on it.
	if clusterImageExport.Status.Progress == "" && !clusterImageExport.Status.CleanupEligible {
		if err := r.recordStatus(ctx, clusterImageExport, func(status *raczylocomv1.ClusterImageExportStatus) {
			status.CleanupEligible = true
		}); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Runs before TTL and before any child is replaced.
	children, err := r.exportChildren(ctx, clusterImageExport)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.recordDependents(ctx, clusterImageExport, children); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to record dependent exports: %w", err)
	}

	// Check if this export should be deleted by TTL
	if r.shouldDeleteByTTL(clusterImageExport) {
		l.Info("Deleting export due to TTL expiration",
			"export", clusterImageExport.Name,
			"ttlDays", *clusterImageExport.Spec.TTLDaysAfterFinished,
			"completedAt", clusterImageExport.Status.CompletedAt)
		if err := r.Delete(ctx, clusterImageExport); err != nil && !errors.IsNotFound(err) {
			l.Error(err, "Failed to delete export by TTL")
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	// Add finalizer and creation timestamp annotation if they don't exist
	needsUpdate := false
	if !controllerutil.ContainsFinalizer(clusterImageExport, clusterImageExportFinalizer) {
		controllerutil.AddFinalizer(clusterImageExport, clusterImageExportFinalizer)
		needsUpdate = true
	}

	// Add creation timestamp annotation if it doesn't exist
	if clusterImageExport.Annotations == nil {
		clusterImageExport.Annotations = make(map[string]string)
	}
	if _, exists := clusterImageExport.Annotations["export.raczylo.com/creation-timestamp"]; !exists {
		clusterImageExport.Annotations["export.raczylo.com/creation-timestamp"] = clusterImageExport.CreationTimestamp.String()
		needsUpdate = true
	}

	if needsUpdate {
		if err := r.Update(ctx, clusterImageExport); err != nil {
			return ctrl.Result{}, err
		}
	}

	replaced, err := r.syncClusterImages(ctx, clusterImageExport)
	if err != nil {
		l.Error(err, "unable to sync ClusterImages with the export spec")
		return ctrl.Result{}, err
	}
	if replaced {
		// Creation waits for the next pass, so the cache no longer counts the deleted children.
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}

	// Proceed with reconciliation logic
	// Get list of all images to be exported
	fullImagesList, err := r.listImagesInCluster(ctx, clusterImageExport)
	if err != nil {
		l.Error(err, "unable to list images in the cluster")
		return ctrl.Result{}, err
	}

	// Add additional images if specified
	if len(clusterImageExport.Spec.AdditionalImages) > 0 {
		for _, image := range clusterImageExport.Spec.AdditionalImages {
			img, err := shared.ProcessContainerName(image)
			if err != nil {
				fullImagesList.Skipped = append(fullImagesList.Skipped, image)
				continue
			}
			fullImagesList.Containers = append(fullImagesList.Containers, img)
		}
	}

	// Include creation timestamp in the hash to differentiate between exports with the same name
	hashName := func(image shared.Container, separator string) string {
		name, tag, sha := image.Identity()
		// #nosec G401 - MD5 used for non-cryptographic unique identifier generation, not security
		return fmt.Sprintf("%x", md5.Sum([]byte(strings.Join([]string{clusterImageExport.Name, name, tag, sha,
			clusterImageExport.Annotations["export.raczylo.com/creation-timestamp"]}, separator))))[:14]
	}

	// Two list entries can share a child, and a child can outlive its workload.
	children, err = r.exportChildren(ctx, clusterImageExport)
	if err != nil {
		return ctrl.Result{}, err
	}
	// The listing order varies, and the first of two equal names keeps the plain one.
	slices.SortFunc(fullImagesList.Containers, func(a, b shared.Container) int { return strings.Compare(a.FullName, b.FullName) })
	childName := childNamer(children, hashName)
	names := map[string]struct{}{}
	for _, image := range fullImagesList.Containers {
		names[childName(image)] = struct{}{}
	}
	for _, child := range children {
		names[child.Name] = struct{}{}
	}

	// Update total image count and status
	totalImages := len(names)
	archives, clashes := claimedArchives(children)
	warning := exportWarning(clusterImageExport, totalImages, fullImagesList.Skipped, clashes)
	if warning != "" && warning != clusterImageExport.Status.Warning {
		l.Info("Export warning", "export", clusterImageExport.Name, "warning", warning)
	}
	if err := r.updateStatusWithRetry(ctx, clusterImageExport, func(export *raczylocomv1.ClusterImageExport) error {
		if export.Status.Progress == "" {
			export.Status.Progress = shared.STATUS_PENDING
		}
		if export.Status.Progress == shared.STATUS_PENDING {
			export.Status.Progress = shared.STATUS_RUNNING
		}
		// Without CompletedAt, so TTL and retention never count an empty export.
		switch {
		case totalImages == 0 && export.Status.Progress == shared.STATUS_RUNNING:
			export.Status.Progress = shared.STATUS_FAILED
		case totalImages > 0 && export.Status.TotalImages == 0 && export.Status.Progress == shared.STATUS_FAILED:
			export.Status.Progress = shared.STATUS_RUNNING
		}
		export.Status.Warning = warning
		export.Status.TotalImages = totalImages
		return nil
	}); err != nil {
		l.Error(err, "unable to update ClusterImageExport status")
		return ctrl.Result{}, err
	}

	for _, image := range fullImagesList.Containers {
		nameHash := childName(image)

		// Check if the ClusterImage already exists
		clusterImage := &raczylocomv1.ClusterImage{}
		err := r.Get(ctx, client.ObjectKey{Namespace: clusterImageExport.Namespace, Name: nameHash}, clusterImage)
		if err == nil {
			// ClusterImage exists, check its status
			if clusterImage.Status.Progress == shared.STATUS_FAILED {
				if err := r.updateStatusWithRetry(ctx, clusterImageExport, func(export *raczylocomv1.ClusterImageExport) error {
					export.Status.Progress = shared.STATUS_FAILED
					return nil
				}); err != nil {
					l.Error(err, "unable to update ClusterImageExport status to FAILED")
					return ctrl.Result{}, err
				}
				// Exports from older releases stop here, as before.
				if !optedIn(clusterImageExport) {
					return ctrl.Result{}, nil
				}
			}
			continue
		} else if !errors.IsNotFound(err) {
			l.Error(err, "unable to get ClusterImage")
			return ctrl.Result{}, err
		}

		// Create a new ClusterImage
		newClusterImage := &raczylocomv1.ClusterImage{
			ObjectMeta: metav1.ObjectMeta{
				Name:      nameHash,
				Namespace: clusterImageExport.Namespace,
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: clusterImageExport.APIVersion,
						Kind:       clusterImageExport.Kind,
						Name:       clusterImageExport.Name,
						UID:        clusterImageExport.UID,
						Controller: ptr.To(true),
					},
				},
			},
			Spec: raczylocomv1.ClusterImageSpec{
				Image:            image.Image,
				Tag:              image.Tag,
				Sha:              image.Sha,
				FullName:         image.FullName,
				ImageNamespace:   image.ImageNamespace,
				Storage:          clusterImageExport.Spec.Storage.StorageTarget,
				ExportName:       clusterImageExport.Name,
				ExportPath:       exportLocation(clusterImageExport).BasePath,
				JobAnnotations:   clusterImageExport.Spec.JobAnnotations,
				ImagePullSecrets: clusterImageExport.Spec.ImagePullSecrets,
				S3:               exportLocation(clusterImageExport).S3,
				ClaimName:        exportLocation(clusterImageExport).ClaimName,
				ArchiveName:      reserveArchive(archives, image.FullName),
			},
		}

		if err := r.Create(ctx, newClusterImage); err != nil {
			l.Error(err, "unable to create ClusterImage", "image", image)
			return ctrl.Result{}, err
		}
	}

	// Check completion status and update counts
	successCount := 0
	failedCount := 0
	pendingCount := 0
	// Any ClusterImage can name an export; only its own count.
	children, err = r.exportChildren(ctx, clusterImageExport)
	if err != nil {
		return ctrl.Result{}, err
	}

	for _, ci := range children {
		switch ci.Status.Progress {
		case shared.STATUS_SUCCESS, shared.STATUS_PRESENT:
			successCount++
		case shared.STATUS_FAILED:
			failedCount++
		case shared.STATUS_PENDING, shared.STATUS_RUNNING, shared.STATUS_RETRYING:
			pendingCount++
		}
	}

	completedCount := successCount + failedCount

	// Update status with completion info
	if err := r.updateStatusWithRetry(ctx, clusterImageExport, func(export *raczylocomv1.ClusterImageExport) error {
		export.Status.CompletedImages = completedCount
		if completedCount == totalImages && totalImages > 0 {
			if failedCount > 0 {
				export.Status.Progress = shared.STATUS_FAILED
			} else {
				export.Status.Progress = shared.STATUS_SUCCESS
				export.Status.Succeeded = true
			}
			// TTL and retention start here, so an export from an older release never gets it.
			if export.Status.CompletedAt == nil && optedIn(export) {
				now := metav1.Now()
				export.Status.CompletedAt = &now
			}
		}
		return nil
	}); err != nil {
		l.Error(err, "unable to update ClusterImageExport status")
		return ctrl.Result{}, err
	}

	// If export is complete, run retention cleanup
	if clusterImageExport.Status.Progress == shared.STATUS_SUCCESS ||
		clusterImageExport.Status.Progress == shared.STATUS_FAILED {
		if err := r.cleanupByRetention(ctx, clusterImageExport); err != nil {
			l.Error(err, "Failed to cleanup by retention policy")
			// Don't return error - this is non-critical
		}
	}

	// If there are still pending images, requeue
	if pendingCount > 0 {
		return ctrl.Result{RequeueAfter: time.Second * 30}, nil
	}

	return ctrl.Result{RequeueAfter: time.Second * 30}, nil
}

// syncClusterImages applies the export spec to existing children and reports
// whether any child was deleted to be exported again.
func (r *ClusterImageExportReconciler) syncClusterImages(ctx context.Context, export *raczylocomv1.ClusterImageExport) (bool, error) {
	children, err := r.exportChildren(ctx, export)
	if err != nil {
		return false, err
	}
	// Recorded before any delete, or the old location would be lost.
	if err := r.rememberLocations(ctx, export, children); err != nil {
		return false, fmt.Errorf("failed to record previous locations: %w", err)
	}

	replaced := false
	current := exportLocation(export)
	for _, child := range children {
		location := childLocation(&child, export)
		if !equality.Semantic.DeepEqual(location, current) {
			// An earlier release ignored edits: an older export moves only what it recorded.
			if !export.Status.CleanupEligible && !slices.ContainsFunc(export.Status.PreviousLocations, func(previous raczylocomv1.StorageLocation) bool {
				return equality.Semantic.DeepEqual(previous, location)
			}) {
				continue
			}
			// A running job holds a parallelism slot that only its own completion releases.
			if child.Status.Progress == shared.STATUS_RUNNING || child.Status.Progress == shared.STATUS_RETRYING {
				continue
			}
			unchanged := client.Preconditions{UID: &child.UID, ResourceVersion: &child.ResourceVersion}
			if err := r.Delete(ctx, &child, unchanged); client.IgnoreNotFound(err) != nil {
				return false, fmt.Errorf("failed to delete stale ClusterImage %s: %w", child.Name, err)
			}
			replaced = true
			continue
		}

		if equality.Semantic.DeepEqual(child.Spec.JobAnnotations, export.Spec.JobAnnotations) &&
			equality.Semantic.DeepEqual(child.Spec.ImagePullSecrets, export.Spec.ImagePullSecrets) &&
			equality.Semantic.DeepEqual(child.Spec.S3, current.S3) {
			continue
		}
		child.Spec.S3 = current.S3
		child.Spec.JobAnnotations = export.Spec.JobAnnotations
		child.Spec.ImagePullSecrets = export.Spec.ImagePullSecrets
		if err := r.Update(ctx, &child); client.IgnoreNotFound(err) != nil {
			return false, fmt.Errorf("failed to update ClusterImage %s: %w", child.Name, err)
		}
	}

	if !replaced {
		return false, nil
	}
	// A stale CompletedAt would let TTL or retention delete the export mid re-export.
	return true, r.updateStatusWithRetry(ctx, export, func(latest *raczylocomv1.ClusterImageExport) error {
		latest.Status.Progress = shared.STATUS_RUNNING
		latest.Status.CompletedImages = 0
		latest.Status.CompletedAt = nil
		latest.Status.Succeeded = false
		return nil
	})
}

// updateStatusWithRetry attempts to update the status of a ClusterImageExport with retries
func (r *ClusterImageExportReconciler) updateStatusWithRetry(ctx context.Context, clusterImageExport *raczylocomv1.ClusterImageExport, updateFn func(*raczylocomv1.ClusterImageExport) error) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		// Get the latest version of the resource
		latest := &raczylocomv1.ClusterImageExport{}
		if err := r.Get(ctx, client.ObjectKey{
			Namespace: clusterImageExport.Namespace,
			Name:      clusterImageExport.Name,
		}, latest); err != nil {
			return err
		}

		// Apply the update function to the latest version
		if err := updateFn(latest); err != nil {
			return err
		}

		// Update the status
		return r.Status().Update(ctx, latest)
	})
}

// SetupWithManager sets up the controller with the Manager.

func (r *ClusterImageExportReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.apiReader = mgr.GetAPIReader()
	return ctrl.NewControllerManagedBy(mgr).
		For(&raczylocomv1.ClusterImageExport{}).
		Owns(&raczylocomv1.ClusterImage{}).
		Complete(r)
}

func (r *ClusterImageExportReconciler) listImagesInCluster(ctx context.Context, clusterImageExport *raczylocomv1.ClusterImageExport) (shared.ContainersList, error) {
	containersList := shared.ContainersList{}
	// Exports from older releases keep the image set that they had.
	if clusterImageExport.Status.CleanupEligible {
		if err := r.listStatefulSetsAndPods(ctx, &containersList); err != nil {
			return shared.ContainersList{}, err
		}
	}
	if err := shared.ListAndProcessResources[*shared.DeploymentWrapper](ctx, r.Client, &appsv1.DeploymentList{}, &containersList); err != nil {
		return shared.ContainersList{}, err
	}
	if err := shared.ListAndProcessResources[*shared.JobWrapper](ctx, r.Client, &batchv1.JobList{}, &containersList); err != nil {
		return shared.ContainersList{}, err
	}
	if err := shared.ListAndProcessResources[*shared.DaemonSetWrapper](ctx, r.Client, &appsv1.DaemonSetList{}, &containersList); err != nil {
		return shared.ContainersList{}, err
	}
	if err := shared.ListAndProcessResources[*shared.CronJobWrapper](ctx, r.Client, &batchv1.CronJobList{}, &containersList); err != nil {
		return shared.ContainersList{}, err
	}

	if len(clusterImageExport.Spec.Includes) > 0 {
		containersList = shared.IncludeOnlyImages(containersList, clusterImageExport.Spec.Includes)
	}

	if len(clusterImageExport.Spec.Excludes) > 0 {
		containersList = shared.RemoveExcludedImages(containersList, clusterImageExport.Spec.Excludes)
	}

	if len(clusterImageExport.Spec.Namespaces) > 0 {
		containersList = shared.FilterOnlyFromNamespaces(containersList, clusterImageExport.Spec.Namespaces)
	}

	if len(clusterImageExport.Spec.ExcludedNamespaces) > 0 {
		containersList = shared.FilterOutWholeNamespaces(containersList, clusterImageExport.Spec.ExcludedNamespaces)
	}

	containersList = shared.RemoveDuplicates(containersList)
	// l.Info("List of containers in the cluster", "containers", containersList)

	return containersList, nil
}

// listStatefulSetsAndPods reads StatefulSets uncached: a cached list blocks
// forever under a ClusterRole of an earlier release.
func (r *ClusterImageExportReconciler) listStatefulSetsAndPods(ctx context.Context, containersList *shared.ContainersList) error {
	reader := client.Reader(r.Client)
	if r.apiReader != nil {
		reader = r.apiReader
	}
	err := shared.ListAndProcessResources[*shared.StatefulSetWrapper](ctx, reader, &appsv1.StatefulSetList{}, containersList)
	if errors.IsForbidden(err) {
		log.FromContext(ctx).Info("StatefulSet images are not exported: update the operator ClusterRole", "reason", err.Error())
	} else if err != nil {
		return err
	}
	return shared.ListAndProcessResources[*shared.PodWrapper](ctx, r.Client, &corev1.PodList{}, containersList)
}

func (r *ClusterImageExportReconciler) handleDeletion(ctx context.Context, clusterImageExport *raczylocomv1.ClusterImageExport) (ctrl.Result, error) {
	l := log.FromContext(ctx)

	if controllerutil.ContainsFinalizer(clusterImageExport, clusterImageExportFinalizer) {
		children, err := r.exportChildren(ctx, clusterImageExport)
		if err != nil {
			return ctrl.Result{}, err
		}
		if err := r.rememberLocations(ctx, clusterImageExport, children); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to record previous locations: %w", err)
		}
		// Recorded before the children go, or a retry would not see the dependents.
		if err := r.recordDependents(ctx, clusterImageExport, children); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to record dependent exports: %w", err)
		}

		// Delete all associated ClusterImages first
		if err := r.deleteAssociatedClusterImages(ctx, clusterImageExport); err != nil {
			l.Error(err, "Failed to delete associated ClusterImages")
			// Continue with deletion even if cleanup fails
		}

		if err := r.runCleanupJob(ctx, clusterImageExport); err != nil {
			l.Error(err, "Failed to create cleanup job")
			return ctrl.Result{RequeueAfter: time.Second * 30}, nil
		}

		// Only remove finalizer after cleanup job is created successfully
		controllerutil.RemoveFinalizer(clusterImageExport, clusterImageExportFinalizer)
		if err := r.Update(ctx, clusterImageExport); err != nil {
			if errors.IsNotFound(err) {
				// Object is already gone, which is fine
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, err
		}
	}

	return ctrl.Result{}, nil
}

func (r *ClusterImageExportReconciler) deleteAssociatedClusterImages(ctx context.Context, clusterImageExport *raczylocomv1.ClusterImageExport) error {
	l := log.FromContext(ctx)

	// List all ClusterImages associated with this export
	clusterImageList := &raczylocomv1.ClusterImageList{}
	if err := r.List(ctx, clusterImageList, client.InNamespace(clusterImageExport.Namespace),
		client.MatchingFields{shared.FIELD_EXPORT_NAME: clusterImageExport.Name}); err != nil {
		return fmt.Errorf("failed to list ClusterImages: %w", err)
	}

	// Delete each ClusterImage
	for _, ci := range clusterImageList.Items {
		if err := r.Delete(ctx, &ci); err != nil && !errors.IsNotFound(err) {
			l.Error(err, "Failed to delete ClusterImage", "name", ci.Name)
			// Continue deleting other ClusterImages even if one fails
		}
	}

	return nil
}

// createCleanupJob accepts an existing Job of this export. Another Job under the
// same name does not count, so ours then gets a generated name.
func (r *ClusterImageExportReconciler) createCleanupJob(ctx context.Context, job *batchv1.Job, credentials s3Credentials) error {
	err := r.Create(ctx, job)
	if err == nil {
		return credentials.createSecret(ctx, r.Client, job)
	}
	if !errors.IsAlreadyExists(err) {
		return err
	}
	existing := &batchv1.Job{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(job), existing); err != nil {
		return fmt.Errorf("failed to get the existing cleanup job: %w", err)
	}
	if existing.Annotations[exportUIDAnnotation] == job.Annotations[exportUIDAnnotation] {
		return credentials.createSecret(ctx, r.Client, existing)
	}
	job.GenerateName, job.Name, job.ResourceVersion = job.Name+"-", "", ""
	if err := r.Create(ctx, job); err != nil {
		return err
	}
	return credentials.createSecret(ctx, r.Client, job)
}

// cleanupCommand removes one location with the credentials of the current spec.
func cleanupCommand(export *raczylocomv1.ClusterImageExport, location raczylocomv1.StorageLocation, s3 raczylocomv1.ClusterImageStorageS3, claimMount string) string {
	target := exportDirectory(location, export.Name)
	if claimMount != "" {
		target = claimPath(claimMount, location.BasePath+"/"+export.Name) + "/"
	}
	directory := shared.ShellQuote(target)
	if location.S3 == nil {
		return "./worker cleanup -- " + directory
	}
	s3.Endpoint = location.S3.Endpoint
	params := shared.SetupS3Params(s3)
	// AWS_REGION is set only for a current S3 target, and only to its region.
	if location.S3.Region != "" {
		params = append(params, "--region="+shared.ShellQuote(location.S3.Region))
	}
	return "./worker cleanup " + strings.Join(params, " ") + " -- " + directory
}

// cleanupJobName is unique per export instance and fits the 63 character job-name label.
func cleanupJobName(export *raczylocomv1.ClusterImageExport) string {
	// #nosec G401 - MD5 used for non-cryptographic unique identifier generation, not security
	suffix := fmt.Sprintf("-%x", md5.Sum([]byte(export.UID)))[:cleanupJobSuffixLen]
	prefix := "cleanup-" + shared.NormalizeImageName(export.Name)
	if limit := validation.DNS1123LabelMaxLength - cleanupJobSuffixLen; len(prefix) > limit {
		prefix = strings.TrimRight(prefix[:limit], "-.")
	}
	return prefix + suffix
}

func (r *ClusterImageExportReconciler) runCleanupJob(ctx context.Context, clusterImageExport *raczylocomv1.ClusterImageExport) error {
	l := log.FromContext(ctx)
	locations, err := r.removableLocations(ctx, clusterImageExport)
	if err != nil {
		return err
	}
	if len(locations) == 0 {
		return nil
	}
	credentials := s3Credentials{config: clusterImageExport.Spec.Storage.S3}
	if slices.ContainsFunc(locations, func(l raczylocomv1.StorageLocation) bool { return l.S3 != nil }) {
		credentials, err = newS3Credentials(ctx, r.Client, credentials.config, clusterImageExport.Namespace, cleanupJobName(clusterImageExport))
		if err != nil {
			return err
		}
	}
	defaultCommands := make([]string, 0, len(locations))
	var claims []shared.ClaimMount
	mounts := map[string]string{}
	for _, location := range locations {
		if claim := location.ClaimName; claim != "" && mounts[claim] == "" {
			mounts[claim] = fmt.Sprintf("%s-%d", claimRoot, len(claims))
			claims = append(claims, shared.ClaimMount{ClaimName: claim, Path: mounts[claim]})
		}
		defaultCommands = append(defaultCommands, cleanupCommand(clusterImageExport, location, credentials.config, mounts[location.ClaimName]))
	}
	// One failed location must not skip the others.
	if len(defaultCommands) > 1 {
		defaultCommands = []string{"status=0; " + strings.Join(defaultCommands, " || status=1; ") + " || status=1; exit $status"}
	}

	// Set up the cleanup job with retry limits and TTL
	backoffLimit := int32(2)              // 3 total attempts (initial + 2 retries)
	ttlSecondsAfterFinished := int32(300) // Delete job 5 minutes after completion

	// Merge annotations from different sources
	mergedAnnotations := make(map[string]string)
	// 1. Add CRD metadata annotations
	for k, v := range clusterImageExport.Annotations {
		mergedAnnotations[k] = v
	}
	// 2. Add controller pod annotations
	for k, v := range r.podAnnotations {
		mergedAnnotations[k] = v
	}
	// 3. Add job-specific annotations from spec (these take precedence)
	for k, v := range clusterImageExport.Spec.JobAnnotations {
		mergedAnnotations[k] = v
	}

	dropKeyAnnotations(mergedAnnotations, clusterImageExport.Spec.Storage.S3)
	mergedAnnotations[exportUIDAnnotation] = string(clusterImageExport.UID)

	reader := r.apiReader
	if reader == nil {
		reader = r.Client
	}
	serviceAccount, err := jobServiceAccount(ctx, reader, clusterImageExport.Namespace)
	if err != nil {
		return err
	}

	jobParams := shared.JobParams{
		Name:                    cleanupJobName(clusterImageExport),
		Namespace:               clusterImageExport.Namespace,
		Image:                   shared.BACKUP_JOB_IMAGE,
		Commands:                defaultCommands,
		Annotations:             mergedAnnotations,
		ServiceAccount:          serviceAccount,
		ImagePullSecrets:        clusterImageExport.Spec.ImagePullSecrets,
		BackoffLimit:            &backoffLimit,
		TTLSecondsAfterFinished: &ttlSecondsAfterFinished,
		EnvVars:                 append(regionEnv(exportLocation(clusterImageExport).S3), credentials.env...),
		Claims:                  claims,
	}

	cleanupJob := shared.CreateJob(jobParams, func(raczylocomv1.ClusterImageExport) []string { return nil })

	if err := r.createCleanupJob(ctx, cleanupJob, credentials); err != nil {
		// Waiting cannot help: the namespace refuses new Jobs and cannot finish while the finalizer stays.
		if errors.HasStatusCause(err, corev1.NamespaceTerminatingCause) {
			for _, location := range locations {
				endpoint := ""
				if location.S3 != nil {
					endpoint = location.S3.Endpoint
				}
				l.Info("Namespace is terminating, so no cleanup Job can run. These images stay in storage; delete them by hand.",
					"directory", exportDirectory(location, clusterImageExport.Name), "endpoint", endpoint)
			}
			return nil
		}
		l.Error(err, "Failed to create cleanup job")
		return err
	}

	l.Info("Created cleanup job with retry limit and TTL")
	return nil
}

// optedIn does not set status.cleanupEligible, so an older export that opts in
// is still checked for dependents.
func optedIn(export *raczylocomv1.ClusterImageExport) bool {
	return export.Status.CleanupEligible || export.Annotations[autoCleanupAnnotation] == "true"
}

// expirable reports whether TTL and retention can delete an export. completedAt
// alone is not enough: the previous release can write it during an upgrade.
func expirable(export *raczylocomv1.ClusterImageExport) bool {
	return optedIn(export) && !export.Status.KeepImages && export.Status.CompletedAt != nil
}

// shouldDeleteByTTL checks if the export should be deleted based on TTL (in days)
func (r *ClusterImageExportReconciler) shouldDeleteByTTL(clusterImageExport *raczylocomv1.ClusterImageExport) bool {
	// Only apply TTL to completed exports
	if clusterImageExport.Status.Progress != shared.STATUS_SUCCESS &&
		clusterImageExport.Status.Progress != shared.STATUS_FAILED {
		return false
	}

	// Check if TTL is configured
	if clusterImageExport.Spec.TTLDaysAfterFinished == nil {
		return false
	}

	// Check if CompletedAt is set
	if !expirable(clusterImageExport) {
		return false
	}

	// Convert days to duration (24 hours per day)
	ttlDuration := time.Duration(*clusterImageExport.Spec.TTLDaysAfterFinished) * 24 * time.Hour
	expirationTime := clusterImageExport.Status.CompletedAt.Add(ttlDuration)

	return time.Now().After(expirationTime)
}

// cleanupByRetention enforces the retention policy for completed exports
func (r *ClusterImageExportReconciler) cleanupByRetention(ctx context.Context, clusterImageExport *raczylocomv1.ClusterImageExport) error {
	l := log.FromContext(ctx)

	// Check if retention policy is configured
	if clusterImageExport.Spec.Retention == nil || !expirable(clusterImageExport) {
		return nil
	}

	// List all ClusterImageExports in the same namespace
	exportList := &raczylocomv1.ClusterImageExportList{}
	if err := r.List(ctx, exportList, client.InNamespace(clusterImageExport.Namespace)); err != nil {
		return fmt.Errorf("failed to list ClusterImageExports: %w", err)
	}

	// Separate successful and failed exports, sorted by completion time
	var successfulExports, failedExports []*raczylocomv1.ClusterImageExport
	for i := range exportList.Items {
		export := &exportList.Items[i]
		// Another path, target or bucket is another backup set.
		if !sameBackupSet(export, clusterImageExport) {
			continue
		}
		if !expirable(export) || !export.DeletionTimestamp.IsZero() {
			continue
		}
		// Skip exports that are still running
		if export.Status.Progress != shared.STATUS_SUCCESS &&
			export.Status.Progress != shared.STATUS_FAILED {
			continue
		}
		// A late image that fails must not move a good backup under maxFailed.
		switch {
		case export.Status.Succeeded || export.Status.Progress == shared.STATUS_SUCCESS:
			successfulExports = append(successfulExports, export)
		default:
			failedExports = append(failedExports, export)
		}
	}

	// Sort by CompletedAt (newest first)
	sortByCompletionTime := func(exports []*raczylocomv1.ClusterImageExport) {
		for i := 0; i < len(exports); i++ {
			for j := i + 1; j < len(exports); j++ {
				iTime := exports[i].Status.CompletedAt
				jTime := exports[j].Status.CompletedAt
				if iTime == nil || (jTime != nil && jTime.After(iTime.Time)) {
					exports[i], exports[j] = exports[j], exports[i]
				}
			}
		}
	}

	sortByCompletionTime(successfulExports)
	sortByCompletionTime(failedExports)

	// Delete excess successful exports
	if clusterImageExport.Spec.Retention.MaxSuccessful != nil {
		maxSuccessful := int(*clusterImageExport.Spec.Retention.MaxSuccessful)
		if len(successfulExports) > maxSuccessful {
			for _, export := range successfulExports[maxSuccessful:] {
				l.Info("Deleting export due to retention policy (maxSuccessful exceeded)",
					"export", export.Name, "maxSuccessful", maxSuccessful)
				if err := r.Delete(ctx, export); err != nil && !errors.IsNotFound(err) {
					l.Error(err, "Failed to delete export for retention", "export", export.Name)
				}
			}
		}
	}

	// Delete excess failed exports
	if clusterImageExport.Spec.Retention.MaxFailed != nil {
		maxFailed := int(*clusterImageExport.Spec.Retention.MaxFailed)
		if len(failedExports) > maxFailed {
			for _, export := range failedExports[maxFailed:] {
				l.Info("Deleting export due to retention policy (maxFailed exceeded)",
					"export", export.Name, "maxFailed", maxFailed)
				if err := r.Delete(ctx, export); err != nil && !errors.IsNotFound(err) {
					l.Error(err, "Failed to delete export for retention", "export", export.Name)
				}
			}
		}
	}

	return nil
}
