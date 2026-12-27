package raczylocom

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	raczylocomv1 "github.com/lukaszraczylo/kubernetes-images-sync-operator/api/raczylo.com/v1"
	"github.com/lukaszraczylo/kubernetes-images-sync-operator/internal/shared"
)

func exportLocation(export *raczylocomv1.ClusterImageExport) raczylocomv1.StorageLocation {
	location := raczylocomv1.StorageLocation{Target: export.Spec.Storage.StorageTarget, BasePath: export.Spec.BasePath}
	if location.Target == shared.STORAGE_S3 {
		location.S3 = s3Location(export)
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
	return location
}

// exportDirectory is the directory or S3 URL that holds one export's images.
func exportDirectory(location raczylocomv1.StorageLocation, exportName string) string {
	directory := location.BasePath + "/" + exportName + "/"
	if location.S3 != nil {
		return "s3://" + location.S3.Bucket + directory
	}
	return directory
}

// overlaps ignores endpoint and region, because two of them can name one store.
func overlaps(a, b raczylocomv1.StorageLocation, aName, bName string) bool {
	if a.Target != b.Target {
		return false
	}
	clean := func(location raczylocomv1.StorageLocation, name string) string {
		directory := strings.TrimPrefix(exportDirectory(location, name), "s3://")
		return strings.TrimSuffix(path.Clean("/"+directory), "/") + "/"
	}
	first, second := clean(a, aName), clean(b, bName)
	return strings.HasPrefix(first, second) || strings.HasPrefix(second, first)
}

// rememberLocations records destinations of children that the spec no longer points at.
func (r *ClusterImageExportReconciler) rememberLocations(ctx context.Context, export *raczylocomv1.ClusterImageExport, children []raczylocomv1.ClusterImage) error {
	current := exportLocation(export)
	var old []raczylocomv1.StorageLocation
	known := func(list []raczylocomv1.StorageLocation, location raczylocomv1.StorageLocation) bool {
		return slices.ContainsFunc(list, func(other raczylocomv1.StorageLocation) bool {
			return equality.Semantic.DeepEqual(other, location)
		})
	}
	for i := range children {
		location := childLocation(&children[i], export)
		if !equality.Semantic.DeepEqual(location, current) && !known(export.Status.PreviousLocations, location) && !known(old, location) {
			old = append(old, location)
		}
	}
	if len(old) == 0 {
		return nil
	}
	// The caller's copy also needs them: cleanup reads it in the same pass.
	export.Status.PreviousLocations = append(export.Status.PreviousLocations, old...)
	var read string
	var written *raczylocomv1.ClusterImageExport
	if err := r.updateStatusWithRetry(ctx, export, func(latest *raczylocomv1.ClusterImageExport) error {
		read, written = latest.ResourceVersion, latest
		for _, location := range old {
			if !known(latest.Status.PreviousLocations, location) {
				latest.Status.PreviousLocations = append(latest.Status.PreviousLocations, location)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	// Without a concurrent change, the caller can still update its copy.
	if read == export.ResourceVersion {
		export.ResourceVersion = written.ResourceVersion
	}
	return nil
}

// removableLocations returns the current and previous locations that no other export uses.
func (r *ClusterImageExportReconciler) removableLocations(ctx context.Context, export *raczylocomv1.ClusterImageExport) ([]raczylocomv1.StorageLocation, error) {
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
			for _, used := range append([]raczylocomv1.StorageLocation{exportLocation(other)}, other.Status.PreviousLocations...) {
				if overlaps(location, used, export.Name, other.Name) {
					return other.Namespace + "/" + other.Name
				}
			}
		}
		return ""
	}

	var removable []raczylocomv1.StorageLocation
	for _, location := range append([]raczylocomv1.StorageLocation{exportLocation(export)}, export.Status.PreviousLocations...) {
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
	return children.Items, nil
}
