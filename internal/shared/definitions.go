package shared

import (
	"os"
	"regexp"
	"strings"
)

// BACKUP_JOB_IMAGE is the image of backup jobs. Release builds set it with -ldflags -X.
var BACKUP_JOB_IMAGE string

const fallbackWorkerImage = "ghcr.io/lukaszraczylo/kubernetes-images-sync-worker:0.5.54"

func init() {
	BACKUP_JOB_IMAGE = workerImage(os.Getenv("WORKER_IMAGE"), BACKUP_JOB_IMAGE)
}

// workerImage prefers WORKER_IMAGE, then the linked image. A build without
// IMAGE_VERSION_TAG links a reference that ends in ":".
func workerImage(env, linked string) string {
	if env != "" {
		return env
	}
	if linked == "" || strings.HasSuffix(linked, ":") {
		return fallbackWorkerImage
	}
	return linked
}

const (
	// AVAILABLE STATUSES
	STATUS_PENDING  = "PENDING"
	STATUS_STARTING = "STARTING"
	STATUS_RETRYING = "RETRYING"
	STATUS_RUNNING  = "RUNNING"
	STATUS_FAILED   = "FAILED"
	STATUS_SUCCESS  = "COMPLETED"
	STATUS_PRESENT  = "PRESENT"

	// STORAGE DEFINITIONS
	STORAGE_S3   = "S3"
	STORAGE_FILE = "FILE"

	FIELD_EXPORT_NAME  = "spec.exportName"
	DEFAULT_IMAGE_TAG  = "latest"
	LABEL_APP          = "app"
	EXPORTER_CONTAINER = "exporter"
)

type Container struct {
	Image          string `json:"image"`
	Tag            string `json:"tag"`
	Sha            string `json:"sha"`
	FullName       string `json:"fullName"`
	ImageNamespace string `json:"imageNamespace"`
}

type ContainersList struct {
	Containers []Container `json:"containers"`
}

// RemoveDuplicates keeps one container per image, tag and digest, the identity of a ClusterImage.
func RemoveDuplicates(containersList ContainersList) ContainersList {
	type identity struct{ image, tag, sha string }
	encountered := map[identity]bool{}
	result := ContainersList{}
	for _, c := range containersList.Containers {
		key := identity{c.Image, c.Tag, c.Sha}
		if !encountered[key] {
			encountered[key] = true
			result.Containers = append(result.Containers, c)
		}
	}
	return result
}

// repository is the reference without tag and digest. Container.Image stops at a
// registry port, and changing that would rename existing ClusterImages.
func repository(c Container) string {
	if c.FullName == "" {
		return c.Image
	}
	name, _, _ := strings.Cut(c.FullName, "@")
	if colon := strings.LastIndex(name, ":"); colon > strings.LastIndex(name, "/") {
		return name[:colon]
	}
	return name
}

func RemoveExcludedImages(containers ContainersList, excludes []string) ContainersList {
	// remove excluded images from the list
	result := ContainersList{}
	for _, container := range containers.Containers {
		excluded := false
		for _, exclude := range excludes {
			if strings.Contains(strings.ToLower(repository(container)), strings.ToLower(exclude)) {
				excluded = true
				break
			}
		}
		if !excluded {
			result.Containers = append(result.Containers, container)
		}
	}
	return result
}

func IncludeOnlyImages(containers ContainersList, includes []string) ContainersList {
	// include only images from the list
	result := ContainersList{}
	for _, container := range containers.Containers {
		included := false
		for _, include := range includes {
			if strings.Contains(strings.ToLower(repository(container)), strings.ToLower(include)) {
				included = true
				break
			}
		}
		if included {
			result.Containers = append(result.Containers, container)
		}
	}
	return result
}

var imageNameRegexp = regexp.MustCompile(`[/:@&=+$,\?%\{\}\[\]\\^~#\s]`)
var imageNameRegexpReplace = regexp.MustCompile(`-+`)

func NormalizeImageName(name string) string {
	// Replace special characters with hyphens
	normalized := imageNameRegexp.ReplaceAllString(name, "-")

	// Remove consecutive hyphens
	normalized = imageNameRegexpReplace.ReplaceAllString(normalized, "-")

	// Trim leading and trailing hyphens
	return strings.Trim(normalized, "-")
}

// filterOnlyFromNamespaces filters out containers from namespaces that are not in the list
func FilterOnlyFromNamespaces(containers ContainersList, namespaces []string) ContainersList {
	result := ContainersList{}
	for _, container := range containers.Containers {
		for _, namespace := range namespaces {
			if container.ImageNamespace == namespace {
				result.Containers = append(result.Containers, container)
			}
		}
	}
	return result
}

// filterOutWholeNamespaces filters out containers from namespaces that are in the list
func FilterOutWholeNamespaces(containers ContainersList, namespaces []string) ContainersList {
	result := ContainersList{}
	for _, container := range containers.Containers {
		excluded := false
		for _, namespace := range namespaces {
			if container.ImageNamespace == namespace {
				excluded = true
				break
			}
		}
		if !excluded {
			result.Containers = append(result.Containers, container)
		}
	}
	return result
}
