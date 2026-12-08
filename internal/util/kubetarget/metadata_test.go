package kubetarget_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Infisical/infisical/k8-operator/api/v1beta1"
	"github.com/Infisical/infisical/k8-operator/internal/constants"
	"github.com/Infisical/infisical/k8-operator/internal/util/kubetarget"
)

var _ = Describe("ComputeMetadata", func() {
	owner := func(labels, annotations map[string]string) metav1.Object {
		return &metav1.ObjectMeta{Labels: labels, Annotations: annotations}
	}

	Context("with target metadata", func() {
		It("uses the labels and annotations of the target, not those of the owner", func() {
			metadata := &v1beta1.SecretTargetMetadata{
				Labels:      map[string]string{"team": "payments"},
				Annotations: map[string]string{"note": "from-target"},
			}

			labels, annotations := kubetarget.ComputeMetadata(owner(map[string]string{"app": "api"}, map[string]string{"owner-note": "x"}), metadata, nil, nil)

			Expect(labels).To(Equal(map[string]string{"team": "payments"}))
			Expect(annotations).To(Equal(map[string]string{"note": "from-target"}))
		})

		It("keeps the system and version annotations of the existing resource and drops the others", func() {
			existing := map[string]string{
				"kubectl.kubernetes.io/last-applied-configuration": "{}",
				constants.SECRET_VERSION_ANNOTATION:                "etag",
				"left-over":                                        "x",
			}

			labels, annotations := kubetarget.ComputeMetadata(owner(nil, nil), &v1beta1.SecretTargetMetadata{}, existing, map[string]string{"old": "label"})

			Expect(labels).To(BeEmpty())
			Expect(annotations).To(Equal(map[string]string{
				"kubectl.kubernetes.io/last-applied-configuration": "{}",
				constants.SECRET_VERSION_ANNOTATION:                "etag",
			}))
		})
	})

	Context("without target metadata", func() {
		It("copies the labels and annotations of the owner and records which ones it manages", func() {
			labels, annotations := kubetarget.ComputeMetadata(
				owner(map[string]string{"app": "api", "tier": "backend"}, map[string]string{"note": "x", "kubectl.kubernetes.io/restartedAt": "now"}),
				nil, nil, nil,
			)

			Expect(labels).To(Equal(map[string]string{"app": "api", "tier": "backend"}))
			Expect(annotations).To(Equal(map[string]string{
				"note":                                   "x",
				constants.MANAGED_LABELS_ANNOTATION:      "app,tier",
				constants.MANAGED_ANNOTATIONS_ANNOTATION: "note",
			}))
		})

		It("removes what the owner no longer has and keeps what someone else set", func() {
			existingLabels := map[string]string{"app": "api", "removed": "x", "manual": "kept"}
			existingAnnotations := map[string]string{
				"note":                                   "old",
				"removed-note":                           "x",
				"manual-note":                            "kept",
				"helm.sh/resource-policy":                "keep",
				constants.SECRET_VERSION_ANNOTATION:      "etag",
				constants.MANAGED_LABELS_ANNOTATION:      "app,removed",
				constants.MANAGED_ANNOTATIONS_ANNOTATION: "note,removed-note",
			}

			labels, annotations := kubetarget.ComputeMetadata(
				owner(map[string]string{"app": "api-v2"}, map[string]string{"note": "new"}),
				nil, existingAnnotations, existingLabels,
			)

			Expect(labels).To(Equal(map[string]string{"app": "api-v2", "manual": "kept"}))
			Expect(annotations).To(Equal(map[string]string{
				"note":                                   "new",
				"manual-note":                            "kept",
				"helm.sh/resource-policy":                "keep",
				constants.SECRET_VERSION_ANNOTATION:      "etag",
				constants.MANAGED_LABELS_ANNOTATION:      "app",
				constants.MANAGED_ANNOTATIONS_ANNOTATION: "note",
			}))
		})
	})
})
