package raczylocom

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	v1batch "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	raczylocomv1 "github.com/lukaszraczylo/kubernetes-images-sync-operator/api/raczylo.com/v1"
	"github.com/lukaszraczylo/kubernetes-images-sync-operator/internal/shared"
)

type ClusterImageReconciler struct {
	client.Client
	Scheme          *runtime.Scheme
	MaxParallelJobs int
	KubeClient      kubernetes.Interface
	jobReader       client.Reader // uncached, so a Job just created counts
}

// +kubebuilder:rbac:groups=raczylo.com,resources=*,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=raczylo.com,resources=*/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=raczylo.com,resources=*/finalizers,verbs=update
// # additional RBAC rules - create and manage jobs
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;delete;deletecollection
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get

// Reconcile drives one image from PENDING to a finished backup.
func (r *ClusterImageReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	l := log.FromContext(ctx)

	clusterImage := &raczylocomv1.ClusterImage{}
	if err := r.Get(ctx, req.NamespacedName, clusterImage); err != nil {
		if errors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		l.Error(err, "unable to fetch ClusterImage")
		return ctrl.Result{}, err
	}

	clusterImageExport := &raczylocomv1.ClusterImageExport{}
	if err := r.Get(ctx, types.NamespacedName{Name: clusterImage.Spec.ExportName, Namespace: clusterImage.Namespace}, clusterImageExport); err != nil {
		l.Error(err, "unable to fetch ClusterImageExport")
		return ctrl.Result{}, err
	}

	r.MaxParallelJobs = clusterImageExport.Spec.MaxConcurrentJobs

	// If the ClusterImage is new, set its status to PENDING
	if clusterImage.Status.Progress == "" {
		// Get the latest version before updating
		latest := &raczylocomv1.ClusterImage{}
		if err := r.Get(ctx, req.NamespacedName, latest); err != nil {
			return ctrl.Result{}, err
		}

		latest.Status.Progress = shared.STATUS_PENDING
		if err := r.Status().Update(ctx, latest); err != nil {
			if errors.IsConflict(err) {
				// Resource was modified, requeue and try again
				return ctrl.Result{RequeueAfter: time.Second * 30}, nil
			}
			l.Error(err, "unable to update ClusterImage status to PENDING")
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: time.Second * 30}, nil
	}

	// If we've reached the maximum number of parallel jobs, requeue
	if clusterImage.Status.Progress == shared.STATUS_PENDING {
		active, err := r.activeBackupJobs(ctx, clusterImage)
		if err != nil {
			return ctrl.Result{}, err
		}
		if active >= r.MaxParallelJobs {
			return ctrl.Result{RequeueAfter: time.Second * 30}, nil
		}
	}

	// Process the ClusterImage based on its current status
	switch clusterImage.Status.Progress {
	case shared.STATUS_PENDING:
		return r.handlePendingClusterImage(ctx, clusterImage, l)
	case shared.STATUS_RUNNING, shared.STATUS_RETRYING:
		return r.handleRunningClusterImage(ctx, clusterImage, l)
	case shared.STATUS_SUCCESS, shared.STATUS_FAILED, shared.STATUS_PRESENT:
		return ctrl.Result{}, nil // No further action needed
	default:
		// l.Info("Unexpected ClusterImage status", "Status", clusterImage.Status.Progress)
		return ctrl.Result{}, nil
	}
}

func (r *ClusterImageReconciler) handlePendingClusterImage(ctx context.Context, clusterImage *raczylocomv1.ClusterImage, l logr.Logger) (ctrl.Result, error) {
	// Get the latest version before proceeding
	latest := &raczylocomv1.ClusterImage{}
	if err := r.Get(ctx, types.NamespacedName{Name: clusterImage.Name, Namespace: clusterImage.Namespace}, latest); err != nil {
		return ctrl.Result{}, err
	}
	clusterImage = latest
	// Check if the image is present
	exists, err := r.checkImageExists(ctx, clusterImage)
	if err != nil {
		l.Error(err, "unable to check if image exists")
		return ctrl.Result{}, err
	}
	if exists {
		// Get latest version before updating status
		latest := &raczylocomv1.ClusterImage{}
		if err := r.Get(ctx, types.NamespacedName{Name: clusterImage.Name, Namespace: clusterImage.Namespace}, latest); err != nil {
			return ctrl.Result{}, err
		}

		latest.Status.Progress = shared.STATUS_PRESENT
		if err := r.Status().Update(ctx, latest); err != nil {
			if errors.IsConflict(err) {
				// Resource was modified, requeue and try again
				return ctrl.Result{RequeueAfter: time.Second * 30}, nil
			}
			l.Error(err, "unable to update ClusterImage status")
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	// Fetch the associated ClusterImageExport
	clusterImageExport := &raczylocomv1.ClusterImageExport{}
	if err := r.Get(ctx, types.NamespacedName{Name: clusterImage.Spec.ExportName, Namespace: clusterImage.Namespace}, clusterImageExport); err != nil {
		l.Error(err, "unable to fetch ClusterImageExport")
		return ctrl.Result{}, err
	}

	return r.startBackup(ctx, clusterImage, clusterImageExport)
}

// startBackup creates the backup Job and marks the image RUNNING.
func (r *ClusterImageReconciler) startBackup(ctx context.Context, clusterImage *raczylocomv1.ClusterImage, export *raczylocomv1.ClusterImageExport) (ctrl.Result, error) {
	// The Job gets the export's credentials, so only the export's own images run.
	if !metav1.IsControlledBy(clusterImage, export) {
		log.FromContext(ctx).Info("Ignoring a ClusterImage that its export does not control", "export", export.Name)
		return ctrl.Result{}, nil
	}
	// A Job would pair the old path with the new store; the export recreates the image.
	if !equality.Semantic.DeepEqual(childLocation(clusterImage, export), exportLocation(export)) {
		return ctrl.Result{}, client.IgnoreNotFound(r.Delete(ctx, clusterImage))
	}
	// A conflict means the cached image was stale; the next pass reads it again.
	if err := r.createBackupJob(ctx, clusterImage, export); err != nil && !errors.IsConflict(err) {
		log.FromContext(ctx).Error(err, "unable to create backup job")
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: time.Second * 30}, nil
}

func (r *ClusterImageReconciler) handleRunningClusterImage(ctx context.Context, clusterImage *raczylocomv1.ClusterImage, l logr.Logger) (ctrl.Result, error) {
	// Get the latest version before proceeding
	latest := &raczylocomv1.ClusterImage{}
	if err := r.Get(ctx, types.NamespacedName{Name: clusterImage.Name, Namespace: clusterImage.Namespace}, latest); err != nil {
		return ctrl.Result{}, err
	}
	clusterImage = latest

	// Check for existing job for this ClusterImage
	existingJob := &v1batch.Job{}
	jobName := fmt.Sprintf("img-export-%s", clusterImage.Name)
	// A cached read can miss a new Job or still show a deleted one.
	err := r.uncached().Get(ctx, types.NamespacedName{Name: jobName, Namespace: clusterImage.Namespace}, existingJob)

	if err != nil {
		if errors.IsNotFound(err) {
			if clusterImage.Status.Progress == shared.STATUS_RETRYING {
				return r.retryBackup(ctx, clusterImage)
			}
			l.Info("Backup Job is gone before it finished", "job", jobName)

			// Get latest version before updating status
			latest := &raczylocomv1.ClusterImage{}
			if err := r.Get(ctx, types.NamespacedName{Name: clusterImage.Name, Namespace: clusterImage.Namespace}, latest); err != nil {
				return ctrl.Result{}, err
			}

			// If we have retries left, consider retrying
			if latest.Status.RetryCount < 3 {
				latest.Status.Progress = shared.STATUS_RETRYING
				latest.Status.RetryCount++
			} else {
				// Exceeded retries; mark as FAILED
				latest.Status.Progress = shared.STATUS_FAILED
			}

			if err := r.Status().Update(ctx, latest); err != nil {
				if errors.IsConflict(err) {
					// Resource was modified, requeue and try again
					return ctrl.Result{RequeueAfter: time.Second * 30}, nil
				}
				l.Error(err, "unable to update ClusterImage status after job not found")
				return ctrl.Result{}, err
			}

			return ctrl.Result{RequeueAfter: time.Second * 30}, nil
		}
		l.Error(err, "unable to check for existing job")
		return ctrl.Result{}, err
	}

	if !existingJob.DeletionTimestamp.IsZero() {
		return ctrl.Result{RequeueAfter: time.Second * 5}, nil
	}

	// Check job status and update ClusterImage accordingly
	if existingJob.Status.Succeeded > 0 {
		// Get latest version before updating status
		latest := &raczylocomv1.ClusterImage{}
		if err := r.Get(ctx, types.NamespacedName{Name: clusterImage.Name, Namespace: clusterImage.Namespace}, latest); err != nil {
			return ctrl.Result{}, err
		}

		latest.Status.Progress = shared.STATUS_SUCCESS
		// Update the status before cleaning up the job
		if err := r.Status().Update(ctx, latest); err != nil {
			if errors.IsConflict(err) {
				// Resource was modified, requeue and try again
				return ctrl.Result{RequeueAfter: time.Second * 30}, nil
			}
			l.Error(err, "unable to update ClusterImage status to SUCCESS")
			return ctrl.Result{}, err
		}
		if err := r.cleanupJobAndPods(ctx, existingJob); err != nil {
			l.Error(err, "unable to cleanup job and pods")
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	} else if existingJob.Status.Failed > 0 {
		if clusterImage.Status.RetryCount < 3 {
			// Cleanup the failed job before retrying
			if err := r.cleanupJobAndPods(ctx, existingJob); err != nil {
				l.Error(err, "unable to cleanup failed job and pods for retry")
				return ctrl.Result{}, err
			}

			// Get latest version before updating status
			latest := &raczylocomv1.ClusterImage{}
			if err := r.Get(ctx, types.NamespacedName{Name: clusterImage.Name, Namespace: clusterImage.Namespace}, latest); err != nil {
				return ctrl.Result{}, err
			}

			// Update status and retry count
			latest.Status.Progress = shared.STATUS_RETRYING
			latest.Status.RetryCount++
			if err := r.Status().Update(ctx, latest); err != nil {
				if errors.IsConflict(err) {
					// Resource was modified, requeue and try again
					return ctrl.Result{RequeueAfter: time.Second * 30}, nil
				}
				l.Error(err, "unable to update ClusterImage status for retry")
				return ctrl.Result{}, err
			}

			// Requeue immediately to create a new job
			return ctrl.Result{RequeueAfter: time.Second * 30}, nil
		}

		// Get latest version before updating status
		latest := &raczylocomv1.ClusterImage{}
		if err := r.Get(ctx, types.NamespacedName{Name: clusterImage.Name, Namespace: clusterImage.Namespace}, latest); err != nil {
			return ctrl.Result{}, err
		}

		// Max retries reached, mark as failed
		latest.Status.Progress = shared.STATUS_FAILED
		if err := r.Status().Update(ctx, latest); err != nil {
			if errors.IsConflict(err) {
				// Resource was modified, requeue and try again
				return ctrl.Result{RequeueAfter: time.Second * 30}, nil
			}
			l.Error(err, "unable to update ClusterImage status to FAILED")
			return ctrl.Result{}, err
		}

		// Cleanup the failed job
		if err := r.cleanupJobAndPods(ctx, existingJob); err != nil {
			l.Error(err, "unable to cleanup failed job and pods")
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	if err := r.handleJobRestarts(ctx, existingJob, clusterImage); err != nil {
		l.Error(err, "unable to handle job restarts")
		return ctrl.Result{}, err
	}

	return r.updateClusterImageExportStatus(ctx, clusterImage)
}

// retryBackup starts a new Job for a RETRYING image when a slot is free.
func (r *ClusterImageReconciler) retryBackup(ctx context.Context, clusterImage *raczylocomv1.ClusterImage) (ctrl.Result, error) {
	export := &raczylocomv1.ClusterImageExport{}
	if err := r.Get(ctx, types.NamespacedName{Name: clusterImage.Spec.ExportName, Namespace: clusterImage.Namespace}, export); err != nil {
		return ctrl.Result{}, err
	}
	active, err := r.activeBackupJobs(ctx, clusterImage)
	if err != nil {
		return ctrl.Result{}, err
	}
	if active >= export.Spec.MaxConcurrentJobs {
		return ctrl.Result{RequeueAfter: time.Second * 30}, nil
	}
	return r.startBackup(ctx, clusterImage, export)
}

func (r *ClusterImageReconciler) cleanupJobAndPods(ctx context.Context, job *v1batch.Job) error {
	// Wait for job status to propagate before deletion
	jobKey := types.NamespacedName{Name: job.Name, Namespace: job.Namespace}
	err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 5*time.Second, true, func(ctx context.Context) (done bool, err error) {
		currentJob := &v1batch.Job{}
		if err := r.Get(ctx, jobKey, currentJob); err != nil {
			if errors.IsNotFound(err) {
				return true, nil // Job already deleted
			}
			return false, nil // Retry on transient errors
		}
		// Job status has been updated, proceed with deletion
		return currentJob.Status.Active == 0, nil
	})
	if err != nil && !errors.IsNotFound(err) && err != context.DeadlineExceeded {
		return fmt.Errorf("failed to wait for job status: %w", err)
	}

	// Delete the job
	if err := r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !errors.IsNotFound(err) {
		return fmt.Errorf("failed to delete job: %w", err)
	}

	// Delete the associated pods
	labelSelector := metav1.LabelSelector{
		MatchLabels: job.Spec.Selector.MatchLabels,
	}
	listOptions := metav1.ListOptions{
		LabelSelector: metav1.FormatLabelSelector(&labelSelector),
	}

	if err := r.KubeClient.CoreV1().Pods(job.Namespace).DeleteCollection(ctx, metav1.DeleteOptions{}, listOptions); err != nil {
		return fmt.Errorf("failed to delete pods: %w", err)
	}

	return nil
}

func (r *ClusterImageReconciler) createBackupJob(ctx context.Context, clusterImage *raczylocomv1.ClusterImage, clusterImageExport *raczylocomv1.ClusterImageExport) error {
	image := shared.ShellQuote(clusterImage.Spec.FullName)
	fileName := archiveName(clusterImage) + ".tar"
	archive := shared.ShellQuote("/tmp/" + fileName)
	target := clusterImage.Spec.ExportPath + "/" + clusterImage.Spec.ExportName + "/" + fileName
	filePath := localPath(target)
	var claims []shared.ClaimMount
	if claim := childLocation(clusterImage, clusterImageExport).ClaimName; claim != "" {
		claims = []shared.ClaimMount{{ClaimName: claim, Path: claimRoot}}
		filePath = claimPath(claimRoot, target)
	}

	// "--" stops a value that starts with "-" from being read as an option.
	defaultCommands := []string{
		"podman pull -- " + image,
		"podman save --quiet -o " + archive + " -- " + image,
	}

	jobName := fmt.Sprintf("img-export-%s", clusterImage.Name)
	credentials := s3Credentials{config: clusterImageExport.Spec.Storage.S3}
	if clusterImage.Spec.Storage == shared.STORAGE_S3 {
		var err error
		if credentials, err = newS3Credentials(ctx, r.Client, credentials.config, clusterImage.Namespace, jobName); err != nil {
			return err
		}
	}

	switch clusterImage.Spec.Storage {
	case shared.STORAGE_S3:
		s3Params := shared.SetupS3Params(credentials.config)
		additionalCommands := []string{
			"./worker export " + strings.Join(s3Params, " ") + " -- " + archive + " " + shared.ShellQuote("s3://"+clusterImageExport.Spec.Storage.S3.Bucket+target),
		}
		defaultCommands = append(defaultCommands, additionalCommands...)
	case shared.STORAGE_FILE:
		additionalCommands := []string{
			"./worker export -- " + archive + " " + shared.ShellQuote(filePath),
		}
		defaultCommands = append(defaultCommands, additionalCommands...)
	}
	defaultCommands = append(defaultCommands, "rm -f "+archive)

	// Merge annotations from different sources
	mergedAnnotations := make(map[string]string)
	// 1. Add ClusterImageExport metadata annotations
	for k, v := range clusterImageExport.Annotations {
		mergedAnnotations[k] = v
	}
	// 2. Add ClusterImage metadata annotations
	for k, v := range clusterImage.Annotations {
		mergedAnnotations[k] = v
	}
	// 3. Add job-specific annotations from spec (these take precedence)
	for k, v := range clusterImage.Spec.JobAnnotations {
		mergedAnnotations[k] = v
	}
	dropKeyAnnotations(mergedAnnotations, clusterImageExport.Spec.Storage.S3)

	serviceAccount, err := jobServiceAccount(ctx, r.uncached(), clusterImage.Namespace)
	if err != nil {
		return err
	}

	jobParams := shared.JobParams{
		Name:             jobName,
		Namespace:        clusterImage.Namespace,
		Image:            shared.BACKUP_JOB_IMAGE,
		Annotations:      mergedAnnotations,
		Commands:         defaultCommands,
		ServiceAccount:   serviceAccount,
		ImagePullSecrets: clusterImage.Spec.ImagePullSecrets,
		EnvVars:          append(regionEnv(childLocation(clusterImage, clusterImageExport).S3), credentials.env...),
		Claims:           claims,
		OwnerReferences: []metav1.OwnerReference{
			{
				APIVersion:         clusterImage.APIVersion,
				Kind:               clusterImage.Kind,
				Name:               clusterImage.Name,
				UID:                clusterImage.UID,
				BlockOwnerDeletion: ptr.To(true),
				Controller:         ptr.To(true),
			},
		},
	}

	backupJob := shared.CreateJob(jobParams, func(raczylocomv1.ClusterImageExport) []string { return nil })

	// The Job can exist already when the status update after its creation failed.
	if err := r.Create(ctx, backupJob); err != nil {
		if !errors.IsAlreadyExists(err) {
			return err
		}
		existing := &v1batch.Job{}
		if getErr := r.Get(ctx, client.ObjectKeyFromObject(backupJob), existing); getErr != nil {
			return getErr
		}
		if !metav1.IsControlledBy(existing, clusterImage) {
			return err
		}
		backupJob = existing
	}
	if err := credentials.createSecret(ctx, r.Client, backupJob); err != nil {
		return err
	}

	clusterImage.Status.Progress = shared.STATUS_RUNNING
	return r.Status().Update(ctx, clusterImage)
}

func (r *ClusterImageReconciler) updateClusterImageExportStatus(ctx context.Context, clusterImage *raczylocomv1.ClusterImage) (ctrl.Result, error) {
	l := log.FromContext(ctx)

	clusterImageExport := &raczylocomv1.ClusterImageExport{}
	if err := r.Get(ctx, types.NamespacedName{Name: clusterImage.Spec.ExportName, Namespace: clusterImage.Namespace}, clusterImageExport); err != nil {
		l.Error(err, "unable to fetch ClusterImageExport")
		return ctrl.Result{}, err
	}

	clusterImageList := &raczylocomv1.ClusterImageList{}
	if err := r.List(ctx, clusterImageList, client.InNamespace(clusterImage.Namespace), client.MatchingFields{shared.FIELD_EXPORT_NAME: clusterImage.Spec.ExportName}); err != nil {
		l.Error(err, "unable to list ClusterImages")
		return ctrl.Result{}, err
	}

	allCompleted := true
	anyFailed := false
	anyRunning := false
	anyMaxRetries := false

	for _, ci := range clusterImageList.Items {
		if !metav1.IsControlledBy(&ci, clusterImageExport) {
			continue
		}
		switch ci.Status.Progress {
		case shared.STATUS_SUCCESS, shared.STATUS_PRESENT:
			// These statuses are considered completed
		case shared.STATUS_FAILED:
			if ci.Status.RetryCount >= 3 {
				anyMaxRetries = true
			}
			anyFailed = true
			allCompleted = false
		case shared.STATUS_RUNNING, shared.STATUS_RETRYING:
			allCompleted = false
			anyRunning = true
		case shared.STATUS_PENDING:
			allCompleted = false
		}
	}

	var newStatus string
	if allCompleted {
		newStatus = shared.STATUS_SUCCESS
	} else if anyMaxRetries {
		// Only mark as failed if at least one job has reached max retries
		newStatus = shared.STATUS_FAILED
	} else if anyFailed {
		// If there are failures but no max retries reached, keep running
		newStatus = shared.STATUS_RUNNING
	} else if anyRunning {
		newStatus = shared.STATUS_RUNNING
	} else {
		newStatus = shared.STATUS_PENDING
	}

	if clusterImageExport.Status.Progress != newStatus {
		clusterImageExport.Status.Progress = newStatus
		if err := r.Status().Update(ctx, clusterImageExport); err != nil {
			l.Error(err, "unable to update ClusterImageExport status")
			return ctrl.Result{}, err
		}
		l.Info("Updated ClusterImageExport status", "ExportName", clusterImageExport.Name, "NewStatus", newStatus)
	}

	// If there are still pending or running images, requeue
	if !allCompleted {
		return ctrl.Result{RequeueAfter: time.Second * 30}, nil
	}

	return ctrl.Result{}, nil
}

func (r *ClusterImageReconciler) handleJobRestarts(ctx context.Context, job *v1batch.Job, clusterImage *raczylocomv1.ClusterImage) error {
	l := log.FromContext(ctx)

	// Get the latest version before proceeding
	latest := &raczylocomv1.ClusterImage{}
	if err := r.Get(ctx, types.NamespacedName{Name: clusterImage.Name, Namespace: clusterImage.Namespace}, latest); err != nil {
		return err
	}
	clusterImage = latest

	podList := &v1.PodList{}
	if err := r.List(ctx, podList, client.InNamespace(job.Namespace), client.MatchingLabels(job.Spec.Selector.MatchLabels)); err != nil {
		return err
	}

	totalRestarts := 0
	for _, pod := range podList.Items {
		for _, containerStatus := range pod.Status.ContainerStatuses {
			totalRestarts += int(containerStatus.RestartCount)
		}
	}

	if totalRestarts > 0 {
		// Only count new restarts
		newRestarts := totalRestarts - clusterImage.Status.RetryCount
		if newRestarts > 0 {
			l.Info("Container restarts detected", "job", job.Name, "newRestarts", newRestarts, "totalRestarts", totalRestarts)

			// Get latest version before updating
			latest := &raczylocomv1.ClusterImage{}
			if err := r.Get(ctx, types.NamespacedName{Name: clusterImage.Name, Namespace: clusterImage.Namespace}, latest); err != nil {
				return err
			}

			// Update retry count with new restarts
			latest.Status.RetryCount = clusterImage.Status.RetryCount + newRestarts

			if latest.Status.RetryCount >= 3 {
				// Max retries reached
				latest.Status.Progress = shared.STATUS_FAILED
				if err := r.Status().Update(ctx, latest); err != nil {
					if errors.IsConflict(err) {
						// Resource was modified, requeue and try again
						return nil
					}
					return fmt.Errorf("failed to update status to FAILED: %w", err)
				}

				// Only this image's Job: other images and cleanup Jobs keep running.
				if err := r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationForeground)); client.IgnoreNotFound(err) != nil {
					return fmt.Errorf("failed to delete job: %w", err)
				}
			} else {
				// Still have retries left
				latest.Status.Progress = shared.STATUS_RETRYING
				if err := r.Status().Update(ctx, latest); err != nil {
					if errors.IsConflict(err) {
						// Resource was modified, requeue and try again
						return nil
					}
					return fmt.Errorf("failed to update status to RETRYING: %w", err)
				}
			}
		}
	}

	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ClusterImageReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Create a Kubernetes clientset
	var err error
	config := mgr.GetConfig()
	r.KubeClient, err = kubernetes.NewForConfig(config)
	if err != nil {
		return fmt.Errorf("unable to create Kubernetes client: %w", err)
	}
	r.jobReader = mgr.GetAPIReader()

	return ctrl.NewControllerManagedBy(mgr).
		For(&raczylocomv1.ClusterImage{}).
		Owns(&v1batch.Job{}).
		Complete(r)
}

func (r *ClusterImageReconciler) uncached() client.Reader {
	if r.jobReader == nil {
		return r.Client
	}
	return r.jobReader
}

// activeBackupJobs counts unfinished backup Jobs of all images except self.
func (r *ClusterImageReconciler) activeBackupJobs(ctx context.Context, self *raczylocomv1.ClusterImage) (int, error) {
	jobs := &v1batch.JobList{}
	if err := r.uncached().List(ctx, jobs, client.MatchingLabels{shared.LABEL_APP: "image-export"}); err != nil {
		return 0, fmt.Errorf("failed to list backup jobs: %w", err)
	}

	active := 0
	for i := range jobs.Items {
		job := &jobs.Items[i]
		owner := metav1.GetControllerOf(job)
		if owner == nil || owner.Kind != "ClusterImage" || owner.UID == self.UID {
			continue
		}
		// Anyone who can create Jobs can copy the label, so require the name the operator
		// gives. Kubernetes removes a Job whose owner does not exist.
		if job.Name != "img-export-"+owner.Name || ptr.Deref(job.Spec.Suspend, false) {
			continue
		}
		if job.DeletionTimestamp.IsZero() && job.Status.Succeeded == 0 && job.Status.Failed == 0 {
			active++
		}
	}
	return active, nil
}

// checkImageExists reports whether this export already wrote the image to the same destination.
func (r *ClusterImageReconciler) checkImageExists(ctx context.Context, clusterImage *raczylocomv1.ClusterImage) (bool, error) {
	clusterImageList := &raczylocomv1.ClusterImageList{}
	if err := r.List(ctx, clusterImageList, client.InNamespace(clusterImage.Namespace)); err != nil {
		return false, err
	}

	for _, ci := range clusterImageList.Items {
		if ci.Name != clusterImage.Name && sameDestination(&ci, clusterImage) &&
			(ci.Status.Progress == shared.STATUS_SUCCESS || ci.Status.Progress == shared.STATUS_PRESENT) {
			return true, nil
		}
	}

	// Check if the image is already in the COMPLETED state
	if clusterImage.Status.Progress == shared.STATUS_SUCCESS {
		return true, nil
	}

	return false, nil
}

// sameDestination compares what decides the archive's address. A child owned by
// another export object does not count: deleting that export removes its archive.
func sameDestination(a, b *raczylocomv1.ClusterImage) bool {
	return a.Spec.FullName == b.Spec.FullName &&
		a.Spec.ExportName == b.Spec.ExportName &&
		a.Spec.ExportPath == b.Spec.ExportPath &&
		a.Spec.Storage == b.Spec.Storage &&
		a.Spec.ClaimName == b.Spec.ClaimName &&
		equality.Semantic.DeepEqual(a.Spec.S3, b.Spec.S3) &&
		equality.Semantic.DeepEqual(metav1.GetControllerOf(a), metav1.GetControllerOf(b))
}
