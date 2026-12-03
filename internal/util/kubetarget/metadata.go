// Package kubetarget holds what the v1beta1 resources that write to Kubernetes Secrets and
// ConfigMaps share: the labels and annotations of a target, and the redeployment of the
// workloads that consume it.
package kubetarget

import (
	"sort"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Infisical/infisical/k8-operator/api/v1beta1"
	"github.com/Infisical/infisical/k8-operator/internal/constants"
)

var systemAnnotationPrefixes = []string{"kubectl.kubernetes.io/", "kubernetes.io/", "k8s.io/", "helm.sh/"}

func isSystemAnnotation(key string) bool {
	for _, prefix := range systemAnnotationPrefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

func parseManagedKeys(value string) map[string]bool {
	keys := make(map[string]bool)
	if value == "" {
		return keys
	}
	for _, k := range strings.Split(value, ",") {
		k = strings.TrimSpace(k)
		if k != "" {
			keys[k] = true
		}
	}
	return keys
}

func formatManagedKeys(keys map[string]bool) string {
	if len(keys) == 0 {
		return ""
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	return strings.Join(sorted, ",")
}

// ComputeMetadata determines the labels and annotations to apply to a managed resource.
// When metadata is set, those values are injected directly.
// Otherwise, labels and annotations are merged from the owner CRD with tracking for cleanup.
func ComputeMetadata(owner metav1.Object, metadata *v1beta1.SecretTargetMetadata, existingAnnotations, existingLabels map[string]string) (labels, annotations map[string]string) {
	if metadata != nil {
		labels = make(map[string]string, len(metadata.Labels))
		for k, v := range metadata.Labels {
			labels[k] = v
		}

		annotations = make(map[string]string)
		for k, v := range existingAnnotations {
			if isSystemAnnotation(k) || k == constants.SECRET_VERSION_ANNOTATION {
				annotations[k] = v
			}
		}
		for k, v := range metadata.Annotations {
			annotations[k] = v
		}
		return labels, annotations
	}

	// Merge from owner CRD with tracking
	previouslyManagedLabels := parseManagedKeys(existingAnnotations[constants.MANAGED_LABELS_ANNOTATION])
	previouslyManagedAnnotations := parseManagedKeys(existingAnnotations[constants.MANAGED_ANNOTATIONS_ANNOTATION])

	labels = make(map[string]string)
	for k, v := range existingLabels {
		if !previouslyManagedLabels[k] {
			labels[k] = v
		}
	}
	for k, v := range owner.GetLabels() {
		labels[k] = v
	}

	annotations = make(map[string]string)
	for k, v := range existingAnnotations {
		if isSystemAnnotation(k) || k == constants.SECRET_VERSION_ANNOTATION || k == constants.MANAGED_LABELS_ANNOTATION || k == constants.MANAGED_ANNOTATIONS_ANNOTATION {
			annotations[k] = v
		} else if !previouslyManagedAnnotations[k] {
			annotations[k] = v
		}
	}
	for k, v := range owner.GetAnnotations() {
		if !isSystemAnnotation(k) {
			annotations[k] = v
		}
	}

	currentLabelKeys := make(map[string]bool)
	for k := range owner.GetLabels() {
		currentLabelKeys[k] = true
	}
	currentAnnotationKeys := make(map[string]bool)
	for k := range owner.GetAnnotations() {
		if !isSystemAnnotation(k) {
			currentAnnotationKeys[k] = true
		}
	}
	annotations[constants.MANAGED_LABELS_ANNOTATION] = formatManagedKeys(currentLabelKeys)
	annotations[constants.MANAGED_ANNOTATIONS_ANNOTATION] = formatManagedKeys(currentAnnotationKeys)

	return labels, annotations
}
