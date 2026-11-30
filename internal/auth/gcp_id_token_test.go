package auth_test

import (
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	secretsv1beta1 "github.com/Infisical/infisical/k8-operator/api/v1beta1"
	"github.com/Infisical/infisical/k8-operator/internal/auth"
	"github.com/Infisical/infisical/k8-operator/internal/model"
)

var _ = Describe("GCP ID Token Auth", func() {
	It("should fail when .spec.gcpIdToken is nil", func() {
		provider := auth.NewGCPIdTokenAuth(k8sClient, false)
		authCR := newInfisicalAuth(secretsv1beta1.GCPIdTokenAuth)

		err := provider.Validate(ctx, authCR)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(".spec.gcpIdToken is not set"))
	})

	It("should succeed when .spec.gcpIdToken is set", func() {
		provider := auth.NewGCPIdTokenAuth(k8sClient, false)
		authCR := newInfisicalAuth(secretsv1beta1.GCPIdTokenAuth)
		authCR.Spec.GCPIdToken = &secretsv1beta1.GCPIdTokenAuthConfig{
			IdentityIDRef: secretsv1beta1.SecretReference{Name: "gcp-id-token-identity-id", Namespace: "default", Key: "value"},
		}

		Expect(provider.Validate(ctx, authCR)).To(Succeed())
	})

	It("should fail when serviceAccountRef is set without a name", func() {
		provider := auth.NewGCPIdTokenAuth(k8sClient, false)
		authCR := newInfisicalAuth(secretsv1beta1.GCPIdTokenAuth)
		authCR.Spec.GCPIdToken = &secretsv1beta1.GCPIdTokenAuthConfig{
			IdentityIDRef:     secretsv1beta1.SecretReference{Name: "gcp-id-token-identity-id", Namespace: "default", Key: "value"},
			ServiceAccountRef: &secretsv1beta1.NamespacedName{Name: "", Namespace: "default"},
		}

		err := provider.Validate(ctx, authCR)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("serviceAccountRef.name"))
	})

	It("should fail when serviceAccountRef is set without a namespace", func() {
		provider := auth.NewGCPIdTokenAuth(k8sClient, false)
		authCR := newInfisicalAuth(secretsv1beta1.GCPIdTokenAuth)
		authCR.Spec.GCPIdToken = &secretsv1beta1.GCPIdTokenAuthConfig{
			IdentityIDRef:     secretsv1beta1.SecretReference{Name: "gcp-id-token-identity-id", Namespace: "default", Key: "value"},
			ServiceAccountRef: &secretsv1beta1.NamespacedName{Name: "my-sa", Namespace: ""},
		}

		err := provider.Validate(ctx, authCR)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("serviceAccountRef.namespace"))
	})

	It("should succeed when serviceAccountRef name and namespace are set", func() {
		provider := auth.NewGCPIdTokenAuth(k8sClient, false)
		authCR := newInfisicalAuth(secretsv1beta1.GCPIdTokenAuth)
		authCR.Spec.GCPIdToken = &secretsv1beta1.GCPIdTokenAuthConfig{
			IdentityIDRef:     secretsv1beta1.SecretReference{Name: "gcp-id-token-identity-id", Namespace: "default", Key: "value"},
			ServiceAccountRef: &secretsv1beta1.NamespacedName{Name: "my-sa", Namespace: "default"},
		}

		Expect(provider.Validate(ctx, authCR)).To(Succeed())
	})

	// The Authenticate tests below fail before any call to Google. The exchange with Google itself is tested
	// manually, against a real cluster.
	Context("Authenticate with a service account", func() {
		const identitySecretName = "gcp-id-token-sa-identity-id"

		BeforeEach(func() {
			createSecret(identitySecretName, "default", map[string][]byte{"value": []byte("identity-id")})
			DeferCleanup(deleteSecret, identitySecretName, "default")
		})

		authWithServiceAccount := func(name string) *secretsv1beta1.InfisicalAuth {
			authCR := newInfisicalAuth(secretsv1beta1.GCPIdTokenAuth)
			authCR.Spec.GCPIdToken = &secretsv1beta1.GCPIdTokenAuthConfig{
				IdentityIDRef:     secretsv1beta1.SecretReference{Name: identitySecretName, Namespace: "default", Key: "value"},
				ServiceAccountRef: &secretsv1beta1.NamespacedName{Name: name, Namespace: "default"},
			}
			return authCR
		}

		It("should fail when the service account has no Google service account annotation", func() {
			sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "gcp-id-token-no-annotation", Namespace: "default"}}
			Expect(k8sClient.Create(ctx, sa)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, sa)

			provider := auth.NewGCPIdTokenAuth(k8sClient, false)
			_, err := provider.Authenticate(ctx, &model.InfisicalConnection{Host: "http://127.0.0.1:0"}, authWithServiceAccount(sa.Name))
			Expect(errors.Is(err, model.ErrValidation)).To(BeTrue(), "unexpected error: %v", err)
			Expect(err.Error()).To(ContainSubstring("iam.gke.io/gcp-service-account"))
		})

		It("should fail when the service account doesn't exist", func() {
			provider := auth.NewGCPIdTokenAuth(k8sClient, false)
			_, err := provider.Authenticate(ctx, &model.InfisicalConnection{Host: "http://127.0.0.1:0"}, authWithServiceAccount("gcp-id-token-missing"))
			Expect(err).To(MatchError(ContainSubstring("unable to get service account")))
		})
	})
})
