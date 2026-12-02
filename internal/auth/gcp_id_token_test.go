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
	serviceAccountRef := secretsv1beta1.NamespacedName{Name: "my-sa", Namespace: "default"}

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

	DescribeTable("workloadIdentity validation",
		func(workloadIdentity secretsv1beta1.GCPWorkloadIdentityConfig, expectedError string) {
			provider := auth.NewGCPIdTokenAuth(k8sClient, false)
			authCR := newInfisicalAuth(secretsv1beta1.GCPIdTokenAuth)
			authCR.Spec.GCPIdToken = &secretsv1beta1.GCPIdTokenAuthConfig{
				IdentityIDRef:    secretsv1beta1.SecretReference{Name: "gcp-id-token-identity-id", Namespace: "default", Key: "value"},
				WorkloadIdentity: &workloadIdentity,
			}

			err := provider.Validate(ctx, authCR)
			if expectedError == "" {
				Expect(err).ToNot(HaveOccurred())
			} else {
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring(expectedError))
			}
		},
		Entry("service account only", secretsv1beta1.GCPWorkloadIdentityConfig{
			ServiceAccountRef: serviceAccountRef,
		}, ""),
		Entry("service account without a name", secretsv1beta1.GCPWorkloadIdentityConfig{
			ServiceAccountRef: secretsv1beta1.NamespacedName{Namespace: "default"},
		}, "serviceAccountRef.name"),
		Entry("service account without a namespace", secretsv1beta1.GCPWorkloadIdentityConfig{
			ServiceAccountRef: secretsv1beta1.NamespacedName{Name: "my-sa"},
		}, "serviceAccountRef.namespace"),
		Entry("fleet audience", secretsv1beta1.GCPWorkloadIdentityConfig{
			ServiceAccountRef: serviceAccountRef,
			Audience:          "identitynamespace:my-project.svc.id.goog:https://gkehub.googleapis.com/projects/my-project/locations/global/memberships/my-cluster",
		}, ""),
		Entry("own pool audience", secretsv1beta1.GCPWorkloadIdentityConfig{
			ServiceAccountRef: serviceAccountRef,
			Audience:          "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/my-pool/providers/my-provider",
		}, ""),
		Entry("other audience with token audiences", secretsv1beta1.GCPWorkloadIdentityConfig{
			ServiceAccountRef:            serviceAccountRef,
			Audience:                     "my-audience",
			ServiceAccountTokenAudiences: []string{"my-token-audience"},
		}, ""),
		Entry("other audience without token audiences", secretsv1beta1.GCPWorkloadIdentityConfig{
			ServiceAccountRef: serviceAccountRef,
			Audience:          "my-audience",
		}, `"workloadIdentity.serviceAccountTokenAudiences" is required`),
		Entry("token audiences without audience", secretsv1beta1.GCPWorkloadIdentityConfig{
			ServiceAccountRef:            serviceAccountRef,
			ServiceAccountTokenAudiences: []string{"my-token-audience"},
		}, `"workloadIdentity.serviceAccountTokenAudiences" can only be set with "workloadIdentity.audience"`),
	)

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
				IdentityIDRef: secretsv1beta1.SecretReference{Name: identitySecretName, Namespace: "default", Key: "value"},
				WorkloadIdentity: &secretsv1beta1.GCPWorkloadIdentityConfig{
					ServiceAccountRef: secretsv1beta1.NamespacedName{Name: name, Namespace: "default"},
				},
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
