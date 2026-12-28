/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// RetentionPolicy defines how many completed ClusterImageExport resources to keep
type RetentionPolicy struct {
	// Maximum number of successful exports to keep
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=3
	MaxSuccessful *int32 `json:"maxSuccessful,omitempty"`
	// Maximum number of failed exports to keep
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=1
	MaxFailed *int32 `json:"maxFailed,omitempty"`
}

type ClusterImageStorageS3 struct {
	// Bucket name
	Bucket string `json:"bucket"`
	Region string `json:"region"`
	// S3 bucket credentials
	AccessKey string `json:"accessKey,omitempty"`
	SecretKey string `json:"secretKey,omitempty"`
	UseRole   bool   `json:"useRole,omitempty"`
	// RoleARN is the ARN of the role to be used for the deployment
	RoleARN string `json:"roleARN,omitempty"`
	// Defines the endpoint for the S3 storage
	// If none specified - default AWS endpoint will be used
	Endpoint string `json:"endpoint,omitempty"`
	// SecretName names a Secret in the export's namespace with the keys
	// AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY. accessKey and secretKey
	// take precedence, and useRole ignores it.
	SecretName string `json:"secretName,omitempty"`
}

// ClusterImageStorageFile configures the FILE target.
type ClusterImageStorageFile struct {
	// ClaimName names a PersistentVolumeClaim in the export's namespace. The
	// backup and cleanup Jobs mount it and keep the archives below basePath.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Optional
	ClaimName string `json:"claimName,omitempty"`
}

// ClusterImageStorageSpec defines the desired state of ClusterImageStorage
type ClusterImageStorageSpec struct {
	// +kubebuilder:validation:Enum=FILE;S3
	StorageTarget string                `json:"target"`
	S3            ClusterImageStorageS3 `json:"s3,omitempty"`
	// +kubebuilder:validation:Optional
	File *ClusterImageStorageFile `json:"file,omitempty"`
}

// ClusterImageExportSpec defines the desired state of ClusterImageExport
// +kubebuilder:printcolumn:name="BasePath",type="string",JSONPath=".spec.basePath"
// +kubebuilder:printcolumn:name="Storage",type="string",JSONPath=".spec.storage.target"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
type ClusterImageExportSpec struct {
	Name      string      `json:"name"`
	CreatedAt metav1.Time `json:"createdAt,omitempty"`
	// Exclude images which contain these strings
	Excludes []string `json:"excludes,omitempty"`
	// Include only images which contain these strings
	Includes           []string `json:"includes,omitempty"`
	Namespaces         []string `json:"namespaces,omitempty"`
	ExcludedNamespaces []string `json:"excludedNamespaces,omitempty"`
	// Base path for the export - both file and S3
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	BasePath string                  `json:"basePath"`
	Storage  ClusterImageStorageSpec `json:"storage"`
	// +kubebuilder:validation:Optional
	JobAnnotations map[string]string `json:"jobAnnotations,omitempty"`
	// +kubebuilder:validation:Optional
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +kubebuilder:default=5
	MaxConcurrentJobs int      `json:"maxConcurrentJobs"`
	AdditionalImages  []string `json:"additionalImages,omitempty"`
	// TTLDaysAfterFinished specifies how many days to keep completed exports.
	// If set, the export (and its backed up images) will be deleted after this many days.
	// WARNING: Deletion removes both the CRD and the actual backed up images from storage.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Optional
	TTLDaysAfterFinished *int32 `json:"ttlDaysAfterFinished,omitempty"`
	// Retention specifies how many completed exports to keep per base path.
	// Oldest exports beyond this limit will be deleted (including their backed up images).
	// WARNING: Deletion removes both the CRD and the actual backed up images from storage.
	// +kubebuilder:validation:Optional
	Retention *RetentionPolicy `json:"retention,omitempty"`
}

// StorageLocation identifies where an export wrote its images.
type StorageLocation struct {
	Target   string `json:"target"`
	BasePath string `json:"basePath"`
	// +kubebuilder:validation:Optional
	S3 *S3Location `json:"s3,omitempty"`
	// ClaimName is the PersistentVolumeClaim of a FILE destination.
	// +kubebuilder:validation:Optional
	ClaimName string `json:"claimName,omitempty"`
}

// ClusterImageExportStatus defines the observed state of ClusterImageExport
type ClusterImageExportStatus struct {
	Progress string `json:"progress,omitempty"`
	// Succeeded marks an export that completed without a failure at least once.
	// Retention counts it as successful even when a later image fails.
	// +kubebuilder:validation:Optional
	Succeeded bool `json:"succeeded,omitempty"`
	// Warning describes problems that the export does not fail on.
	// +kubebuilder:validation:Optional
	Warning string `json:"warning,omitempty"`
	// Total number of images to be exported
	TotalImages int `json:"totalImages,omitempty"`
	// Number of images that have completed export
	CompletedImages int `json:"completedImages,omitempty"`
	// CompletedAt is the timestamp when the export completed (SUCCESS or FAILED)
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
	// CleanupEligible lets TTL and retention delete the export after it completes.
	// The operator sets it on the exports that it starts.
	// +kubebuilder:validation:Optional
	CleanupEligible bool `json:"cleanupEligible,omitempty"`
	// KeepImages marks an export whose images other exports depend on.
	// +kubebuilder:validation:Optional
	KeepImages bool `json:"keepImages,omitempty"`
	// CurrentLocation is the destination that the current children write to.
	// +kubebuilder:validation:Optional
	CurrentLocation *StorageLocation `json:"currentLocation,omitempty"`
	// PreviousLocations lists earlier destinations. Their images stay until the export is deleted.
	// +kubebuilder:validation:Optional
	PreviousLocations []StorageLocation `json:"previousLocations,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// ClusterImageExport is the Schema for the clusterimageexports API
// +kubebuilder:printcolumn:name="BasePath",type="string",JSONPath=".spec.basePath"
// +kubebuilder:printcolumn:name="Storage",type="string",JSONPath=".spec.storage.target"
// +kubebuilder:printcolumn:name="Progress",type="string",JSONPath=".status.progress"
// +kubebuilder:printcolumn:name="Images",type="string",JSONPath=".status.completedImages"
// +kubebuilder:printcolumn:name="Total",type="string",JSONPath=".status.totalImages"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
type ClusterImageExport struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ClusterImageExportSpec   `json:"spec,omitempty"`
	Status ClusterImageExportStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ClusterImageExportList contains a list of ClusterImageExport
type ClusterImageExportList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ClusterImageExport `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &ClusterImageExport{}, &ClusterImageExportList{})
		return nil
	})
}
