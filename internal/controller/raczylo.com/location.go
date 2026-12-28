package raczylocom

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	raczylocomv1 "github.com/lukaszraczylo/kubernetes-images-sync-operator/api/raczylo.com/v1"
	"github.com/lukaszraczylo/kubernetes-images-sync-operator/internal/shared"
)

func exportLocation(export *raczylocomv1.ClusterImageExport) raczylocomv1.StorageLocation {
	location := raczylocomv1.StorageLocation{Target: export.Spec.Storage.StorageTarget, BasePath: export.Spec.BasePath}
	if location.Target != shared.STORAGE_S3 {
		if file := export.Spec.Storage.File; file != nil && location.Target == shared.STORAGE_FILE {
			location.ClaimName = file.ClaimName
		}
		return location
	}
	location.S3 = s3Location(export)
	// Without "/" the path extends the bucket name. Older exports keep that, as their data is there.
	if export.Status.CleanupEligible && !strings.HasPrefix(location.BasePath, "/") {
		location.BasePath = "/" + location.BasePath
	}
	return location
}

func s3Location(export *raczylocomv1.ClusterImageExport) *raczylocomv1.S3Location {
	s3 := export.Spec.Storage.S3
	return &raczylocomv1.S3Location{Bucket: s3.Bucket, Region: s3.Region, Endpoint: s3.Endpoint}
}

// childLocation assumes the current S3 store for a child that predates spec.s3,
// so an upgrade does not export everything again.
func childLocation(child *raczylocomv1.ClusterImage, export *raczylocomv1.ClusterImageExport) raczylocomv1.StorageLocation {
	location := raczylocomv1.StorageLocation{Target: child.Spec.Storage, BasePath: child.Spec.ExportPath}
	if location.Target == shared.STORAGE_S3 {
		location.S3 = child.Spec.S3
		if location.S3 == nil {
			location.S3 = s3Location(export)
		}
	}
	if location.Target == shared.STORAGE_FILE {
		location.ClaimName = child.Spec.ClaimName
	}
	return location
}

// workerHome is the working directory of the worker image.
const workerHome = "/home/runner"

// regionEnv tells the worker which region an S3 store is in.
func regionEnv(s3 *raczylocomv1.S3Location) []corev1.EnvVar {
	if s3 == nil || s3.Region == "" {
		return nil
	}
	return []corev1.EnvVar{{Name: "AWS_REGION", Value: s3.Region}, {Name: "AWS_DEFAULT_REGION", Value: s3.Region}}
}

// exportDirectory is the directory or S3 URL that holds one export's images.
func exportDirectory(location raczylocomv1.StorageLocation, exportName string) string {
	directory := location.BasePath + "/" + exportName + "/"
	if location.Target == shared.STORAGE_S3 && location.S3 != nil {
		return "s3://" + location.S3.Bucket + directory
	}
	return localPath(directory)
}

// localPath keeps the worker, which picks S3 by prefix, away from S3 for a FILE path.
func localPath(value string) string {
	if strings.HasPrefix(value, "s3://") {
		return "./" + value
	}
	return value
}

// overlaps ignores endpoint and region, because two of them can name one store.
func overlaps(a, b raczylocomv1.StorageLocation, aName, bName string) bool {
	if a.Target != b.Target {
		return false
	}
	comparable := func(location raczylocomv1.StorageLocation, name string) string {
		directory := exportDirectory(location, name)
		// S3 keys are literal; only file paths resolve "..".
		if location.Target == shared.STORAGE_S3 {
			return directory
		}
		// Jobs resolve a claim path from the mount, not from the worker's home.
		if location.ClaimName != "" {
			return strings.TrimSuffix(claimPath("/", location.BasePath+"/"+name), "/") + "/"
		}
		if !path.IsAbs(directory) {
			directory = path.Join(workerHome, directory)
		}
		return strings.TrimSuffix(path.Clean(directory), "/") + "/"
	}
	first, second := comparable(a, aName), comparable(b, bName)
	return strings.HasPrefix(first, second) || strings.HasPrefix(second, first)
}

// recordedLocations lists every destination the export status and spec name.
func recordedLocations(export *raczylocomv1.ClusterImageExport) []raczylocomv1.StorageLocation {
	locations := []raczylocomv1.StorageLocation{exportLocation(export)}
	if export.Status.CurrentLocation != nil {
		locations = appendNew(locations, *export.Status.CurrentLocation)
	}
	for _, previous := range export.Status.PreviousLocations {
		locations = appendNew(locations, previous)
	}
	return locations
}

func appendNew(list []raczylocomv1.StorageLocation, location raczylocomv1.StorageLocation) []raczylocomv1.StorageLocation {
	if slices.ContainsFunc(list, func(other raczylocomv1.StorageLocation) bool {
		return equality.Semantic.DeepEqual(other, location)
	}) {
		return list
	}
	return append(list, location)
}

// rememberLocations keeps the current destination in the status and moves the
// former one to the previous list. Cleanup trusts only these records.
func (r *ClusterImageExportReconciler) rememberLocations(ctx context.Context, export *raczylocomv1.ClusterImageExport, children []raczylocomv1.ClusterImage) error {
	current := exportLocation(export)
	recorded := export.Status.CurrentLocation
	if recorded != nil && equality.Semantic.DeepEqual(*recorded, current) {
		return nil
	}

	var former []raczylocomv1.StorageLocation
	if recorded != nil {
		former = []raczylocomv1.StorageLocation{*recorded}
	} else {
		// An owner reference can be forged, so a child never adds a cleanup path.
		for _, child := range children {
			if child.Spec.ExportPath != current.BasePath || child.Spec.Storage != current.Target {
				log.FromContext(ctx).Info("Cleanup does not cover this earlier destination; delete it by hand",
					"clusterImage", child.Name, "storage", child.Spec.Storage, "basePath", child.Spec.ExportPath)
			}
		}
	}

	return r.recordStatus(ctx, export, func(status *raczylocomv1.ClusterImageExportStatus) {
		status.CurrentLocation = current.DeepCopy()
		for _, location := range former {
			status.PreviousLocations = appendNew(status.PreviousLocations, location)
		}
	})
}

// recordStatus applies record to the stored status and to the caller's copy,
// which cleanup reads in the same pass.
func (r *ClusterImageExportReconciler) recordStatus(ctx context.Context, export *raczylocomv1.ClusterImageExport, record func(*raczylocomv1.ClusterImageExportStatus)) error {
	var read string
	var written *raczylocomv1.ClusterImageExport
	if err := r.updateStatusWithRetry(ctx, export, func(latest *raczylocomv1.ClusterImageExport) error {
		read, written = latest.ResourceVersion, latest
		record(&latest.Status)
		return nil
	}); err != nil {
		// A stale read of a deleted export leaves nothing to record.
		return client.IgnoreNotFound(err)
	}
	record(&export.Status)
	// Without a concurrent change, the caller can still update its copy.
	if read == export.ResourceVersion {
		export.ResourceVersion = written.ResourceVersion
	}
	return nil
}

func sameBackupSet(a, b *raczylocomv1.ClusterImageExport) bool {
	first, second := exportLocation(a), exportLocation(b)
	if first.Target != second.Target || first.BasePath != second.BasePath || first.ClaimName != second.ClaimName {
		return false
	}
	return first.S3 == nil || first.S3.Bucket == second.S3.Bucket
}

// recordDependents marks an export that holds the only copy of another export's
// image: older releases marked an image PRESENT if any export had it.
func (r *ClusterImageExportReconciler) recordDependents(ctx context.Context, export *raczylocomv1.ClusterImageExport, children []raczylocomv1.ClusterImage) error {
	if export.Status.KeepImages || export.Status.CleanupEligible {
		return nil
	}
	held := map[string]bool{}
	for _, child := range children {
		if child.Status.Progress != shared.STATUS_PRESENT {
			held[child.Spec.FullName] = true
		}
	}
	// Foreground deletion removes the children first, so any skipped image can be ours.
	deleting := controllerutil.ContainsFinalizer(export, metav1.FinalizerDeleteDependents)
	unknown := (len(children) == 0 || deleting) && export.Status.TotalImages > 0
	if len(held) == 0 && !unknown {
		return nil
	}
	all := &raczylocomv1.ClusterImageList{}
	if err := r.List(ctx, all); err != nil {
		return fmt.Errorf("failed to list ClusterImages: %w", err)
	}
	if !slices.ContainsFunc(all.Items, func(other raczylocomv1.ClusterImage) bool {
		return other.Status.Progress == shared.STATUS_PRESENT && (unknown || held[other.Spec.FullName]) && !metav1.IsControlledBy(&other, export)
	}) {
		return nil
	}
	return r.recordStatus(ctx, export, func(status *raczylocomv1.ClusterImageExportStatus) {
		status.KeepImages = true
	})
}

// removableLocations returns the recorded locations that no other export uses.
func (r *ClusterImageExportReconciler) removableLocations(ctx context.Context, export *raczylocomv1.ClusterImageExport) ([]raczylocomv1.StorageLocation, error) {
	if export.Status.KeepImages {
		for _, location := range recordedLocations(export) {
			log.FromContext(ctx).Info("Keeping images that another export skipped and depends on",
				"directory", exportDirectory(location, export.Name))
		}
		return nil, nil
	}

	others := &raczylocomv1.ClusterImageExportList{}
	if err := r.List(ctx, others); err != nil {
		return nil, fmt.Errorf("failed to list ClusterImageExports: %w", err)
	}

	usedBy := func(location raczylocomv1.StorageLocation) string {
		for i := range others.Items {
			other := &others.Items[i]
			if other.Namespace == export.Namespace && other.Name == export.Name {
				continue
			}
			for _, used := range recordedLocations(other) {
				if overlaps(location, used, export.Name, other.Name) {
					return other.Namespace + "/" + other.Name
				}
			}
		}
		return ""
	}

	var removable []raczylocomv1.StorageLocation
	for _, location := range recordedLocations(export) {
		if owner := usedBy(location); owner != "" {
			log.FromContext(ctx).Info("Keeping images that another export can own",
				"directory", exportDirectory(location, export.Name), "otherExport", owner)
			continue
		}
		removable = append(removable, location)
	}
	return removable, nil
}

func (r *ClusterImageExportReconciler) exportChildren(ctx context.Context, export *raczylocomv1.ClusterImageExport) ([]raczylocomv1.ClusterImage, error) {
	children := &raczylocomv1.ClusterImageList{}
	if err := r.List(ctx, children, client.InNamespace(export.Namespace),
		client.MatchingFields{shared.FIELD_EXPORT_NAME: export.Name}); err != nil {
		return nil, fmt.Errorf("failed to list ClusterImages: %w", err)
	}
	// Any ClusterImage can name an export, so require the owner too.
	owned := children.Items[:0]
	for i := range children.Items {
		if metav1.IsControlledBy(&children.Items[i], export) {
			owned = append(owned, children.Items[i])
		}
	}
	return owned, nil
}
