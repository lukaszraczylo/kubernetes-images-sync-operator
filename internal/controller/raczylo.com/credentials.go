package raczylocom

import (
	"context"
	"fmt"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	raczylocomv1 "github.com/lukaszraczylo/kubernetes-images-sync-operator/api/raczylo.com/v1"
)

const (
	accessKeyEnv = "AWS_ACCESS_KEY_ID"     // #nosec G101 - a variable name
	secretKeyEnv = "AWS_SECRET_ACCESS_KEY" // #nosec G101 - a variable name
	secretSuffix = 5
)

// s3Credentials is how one Job gets the S3 keys of its export.
type s3Credentials struct {
	secret *corev1.Secret // created after the Job, which owns it
	env    []corev1.EnvVar
	config raczylocomv1.ClusterImageStorageS3 // keys removed when env carries them
}

func secretKeyRefs(name string, optional bool) []corev1.EnvVar {
	refs := make([]corev1.EnvVar, 0, 2)
	for _, key := range []string{accessKeyEnv, secretKeyEnv} {
		refs = append(refs, corev1.EnvVar{Name: key, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: name}, Key: key, Optional: ptr.To(optional),
		}}})
	}
	return refs
}

// newS3Credentials keeps keys out of the Job spec. The operator never reads
// Secrets, so its role only creates them.
func newS3Credentials(ctx context.Context, c client.Client, config raczylocomv1.ClusterImageStorageS3, namespace, jobName string) (s3Credentials, error) {
	result := s3Credentials{config: config}
	if config.UseRole {
		return result, nil
	}
	if config.AccessKey == "" || config.SecretKey == "" {
		// Optional: a secretName that was never used must not stop older exports.
		if config.SecretName != "" {
			result.env = secretKeyRefs(config.SecretName, true)
		}
		return result, nil
	}

	prefix := jobName + "-s3-"
	if limit := validation.DNS1123SubdomainMaxLength - secretSuffix; len(prefix) > limit {
		prefix = prefix[:limit]
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: prefix + utilrand.String(secretSuffix), Namespace: namespace},
		StringData: map[string]string{accessKeyEnv: config.AccessKey, secretKeyEnv: config.SecretKey},
	}
	err := c.Create(ctx, secret.DeepCopy(), client.DryRunAll)
	// Only a missing permission: a quota or a policy refusal must not expose the keys.
	if errors.IsForbidden(err) && strings.Contains(err.Error(), `cannot create resource "secrets"`) {
		log.FromContext(ctx).Info("The S3 keys stay visible in the Job spec: the operator cannot create Secrets, update its ClusterRole",
			"reason", err.Error())
		return result, nil
	}
	if err != nil {
		return result, fmt.Errorf("failed to check the S3 credentials Secret: %w", err)
	}
	result.secret = secret
	result.env = secretKeyRefs(secret.Name, false)
	result.config.AccessKey, result.config.SecretKey = "", ""
	return result, nil
}

// createSecret stores the keys under the name that job refers to. job can be an
// earlier one, whose Secret was never created.
func (s s3Credentials) createSecret(ctx context.Context, c client.Client, job *batchv1.Job) error {
	if s.secret == nil {
		return nil
	}
	secret := s.secret.DeepCopy()
	referred := ""
	for _, env := range job.Spec.Template.Spec.Containers[0].Env {
		if env.Name == accessKeyEnv && env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil {
			referred = env.ValueFrom.SecretKeyRef.Name
		}
	}
	// A Job of an earlier release or with a secretName needs nothing from here.
	if !strings.HasPrefix(referred, secret.Name[:len(secret.Name)-secretSuffix]) {
		return nil
	}
	secret.Name = referred
	// Without BlockOwnerDeletion, so no extra permission is needed.
	secret.OwnerReferences = []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: job.Name, UID: job.UID}}
	if err := c.Create(ctx, secret); err != nil && !errors.IsAlreadyExists(err) {
		return fmt.Errorf("failed to create the S3 credentials Secret: %w", err)
	}
	return nil
}

// dropKeyAnnotations removes annotations that hold an S3 key, for example the
// copy of the whole spec that kubectl apply stores.
func dropKeyAnnotations(annotations map[string]string, s3 raczylocomv1.ClusterImageStorageS3) {
	delete(annotations, corev1.LastAppliedConfigAnnotation)
	for name, value := range annotations {
		for _, key := range []string{s3.AccessKey, s3.SecretKey} {
			if key != "" && strings.Contains(value, key) {
				delete(annotations, name)
				break
			}
		}
	}
}
