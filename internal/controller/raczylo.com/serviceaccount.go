package raczylocom

import (
	"context"
	"fmt"
	"os"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// jobServiceAccount names the ServiceAccount of a Job in a namespace. An empty
// name makes the Job use the operator's own, which other namespaces often lack.
func jobServiceAccount(ctx context.Context, reader client.Reader, namespace string) (string, error) {
	name := os.Getenv("POD_SERVICE_ACCOUNT")
	if name == "" {
		return "", nil
	}
	err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &corev1.ServiceAccount{})
	switch {
	case errors.IsNotFound(err):
		return "default", nil
	// A role from an older install cannot read ServiceAccounts.
	case err == nil, errors.IsForbidden(err):
		return "", nil
	}
	return "", fmt.Errorf("failed to get ServiceAccount %s/%s: %w", namespace, name, err)
}
