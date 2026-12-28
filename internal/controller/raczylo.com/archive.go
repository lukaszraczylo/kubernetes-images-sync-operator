package raczylocom

import (
	"crypto/sha256"
	"fmt"
	"path"
	"slices"
	"strings"

	raczylocomv1 "github.com/lukaszraczylo/kubernetes-images-sync-operator/api/raczylo.com/v1"
	"github.com/lukaszraczylo/kubernetes-images-sync-operator/internal/shared"
)

// claimRoot is where Jobs mount a FILE claim.
const claimRoot = "/backup"

// claimPath keeps value below the mount, whatever ".." it holds.
func claimPath(mount, value string) string {
	return path.Join(mount, path.Clean("/"+value))
}

// archiveName is the file name of an image in its export, without ".tar".
func archiveName(image *raczylocomv1.ClusterImage) string {
	if image.Spec.ArchiveName != "" {
		return image.Spec.ArchiveName
	}
	return shared.NormalizeImageName(image.Spec.FullName)
}

// claimedArchives maps each archive name to its image and lists the names that
// two images already share.
func claimedArchives(children []raczylocomv1.ClusterImage) (claimed map[string]string, clashes []string) {
	claimed = map[string]string{}
	for i := range children {
		name := archiveName(&children[i])
		if owner, ok := claimed[name]; ok && owner != children[i].Spec.FullName {
			clashes = append(clashes, name)
		}
		claimed[name] = children[i].Spec.FullName
	}
	slices.Sort(clashes)
	return claimed, slices.Compact(clashes)
}

// reserveArchive returns the spec.archiveName of a new image: empty when the
// name of its reference is free.
func reserveArchive(claimed map[string]string, fullName string) string {
	name := shared.NormalizeImageName(fullName)
	if owner, ok := claimed[name]; !ok || owner == fullName {
		claimed[name] = fullName
		return ""
	}
	sum := sha256.Sum256([]byte(fullName))
	name = fmt.Sprintf("%s-%x", name, sum[:4])
	claimed[name] = fullName
	return name
}

const (
	warningListLimit  = 5
	warningValueLimit = 200 // bytes; a status that is too large stops the export
)

func limitedList(values []string) string {
	slices.Sort(values)
	values = slices.Compact(values)
	for i, value := range values {
		if len(value) > warningValueLimit {
			values[i] = strings.ToValidUTF8(value[:warningValueLimit], "") + "..."
		}
	}
	if len(values) > warningListLimit {
		return fmt.Sprintf("%s and %d more", strings.Join(values[:warningListLimit], ", "), len(values)-warningListLimit)
	}
	return strings.Join(values, ", ")
}

// exportWarning is status.warning: problems that do not fail a Job.
func exportWarning(export *raczylocomv1.ClusterImageExport, total int, skipped, clashes []string) string {
	var warnings []string
	if export.Spec.Storage.StorageTarget == shared.STORAGE_FILE && exportLocation(export).ClaimName == "" {
		warnings = append(warnings, "FILE storage has no volume: set spec.storage.file.claimName. "+
			"Unless a webhook or policy adds a volume to the Jobs, the archives are lost with the Job pod")
	}
	if total == 0 {
		warnings = append(warnings, "no image matches this export")
	}
	if len(skipped) > 0 {
		warnings = append(warnings, "skipped image references that do not parse: "+limitedList(skipped))
	}
	if len(clashes) > 0 {
		warnings = append(warnings, "two images share an archive name, so the archive holds only one of them: "+
			limitedList(clashes)+". Create a new export to keep both")
	}
	return strings.Join(warnings, "; ")
}

// childNamer gives each image its ClusterImage name. Earlier releases hash the
// parts without a separator, so two images can give one hash. The second one
// then gets a hash with separators.
func childNamer(children []raczylocomv1.ClusterImage, hash func(shared.Container, string) string) func(shared.Container) string {
	type identity struct{ image, tag, sha string }
	of := func(image shared.Container) identity {
		name, tag, sha := image.Identity()
		return identity{name, tag, sha}
	}
	taken := map[string]identity{}
	for i := range children {
		spec := &children[i].Spec
		taken[children[i].Name] = of(shared.Container{FullName: spec.FullName, Image: spec.Image, Tag: spec.Tag, Sha: spec.Sha})
	}
	return func(image shared.Container) string {
		name := hash(image, "")
		if owner, ok := taken[name]; ok && owner != of(image) {
			name = hash(image, "\x00")
		}
		taken[name] = of(image)
		return name
	}
}
