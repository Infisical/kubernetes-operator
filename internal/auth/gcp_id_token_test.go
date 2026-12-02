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
	credentialConfigRef := &secretsv1beta1.ConfigMapReference{Name: "my-config", Namespace: "default", Key: "config"}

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
		Entry("credential configuration", secretsv1beta1.GCPWorkloadIdentityConfig{
			ServiceAccountRef:   serviceAccountRef,
			CredentialConfigRef: credentialConfigRef,
		}, ""),
		Entry("credential configuration with token audiences", secretsv1beta1.GCPWorkloadIdentityConfig{
			ServiceAccountRef:            serviceAccountRef,
			CredentialConfigRef:          credentialConfigRef,
			ServiceAccountTokenAudiences: []string{"my-token-audience"},
		}, ""),
		Entry("credential configuration without a key", secretsv1beta1.GCPWorkloadIdentityConfig{
			ServiceAccountRef:   serviceAccountRef,
			CredentialConfigRef: &secretsv1beta1.ConfigMapReference{Name: "my-config", Namespace: "default"},
		}, "credentialConfigRef.key"),
		Entry("credential configuration with audience", secretsv1beta1.GCPWorkloadIdentityConfig{
			ServiceAccountRef:   serviceAccountRef,
			CredentialConfigRef: credentialConfigRef,
			Audience:            "identitynamespace:my-project.svc.id.goog:my-provider",
		}, `"workloadIdentity.audience" can't be set with "workloadIdentity.credentialConfigRef"`),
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

	Context("Authenticate with a credential configuration", func() {
		const (
			identitySecretName = "gcp-id-token-config-identity-id"
			configMapName      = "gcp-id-token-credential-config"
			serviceAccountName = "gcp-id-token-config-sa"
		)

		BeforeEach(func() {
			createSecret(identitySecretName, "default", map[string][]byte{"value": []byte("identity-id")})
			DeferCleanup(deleteSecret, identitySecretName, "default")

			// No annotation, the Google service account comes from the credential configuration
			sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: serviceAccountName, Namespace: "default"}}
			Expect(k8sClient.Create(ctx, sa)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, sa)
		})

		authenticateWithConfig := func(data map[string]string, tokenAudiences []string) error {
			if data != nil {
				configMap := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: configMapName, Namespace: "default"}, Data: data}
				Expect(k8sClient.Create(ctx, configMap)).To(Succeed())
				DeferCleanup(k8sClient.Delete, ctx, configMap)
			}

			authCR := newInfisicalAuth(secretsv1beta1.GCPIdTokenAuth)
			authCR.Spec.GCPIdToken = &secretsv1beta1.GCPIdTokenAuthConfig{
				IdentityIDRef: secretsv1beta1.SecretReference{Name: identitySecretName, Namespace: "default", Key: "value"},
				WorkloadIdentity: &secretsv1beta1.GCPWorkloadIdentityConfig{
					ServiceAccountRef:            secretsv1beta1.NamespacedName{Name: serviceAccountName, Namespace: "default"},
					CredentialConfigRef:          &secretsv1beta1.ConfigMapReference{Name: configMapName, Namespace: "default", Key: "config"},
					ServiceAccountTokenAudiences: tokenAudiences,
				},
			}
			provider := auth.NewGCPIdTokenAuth(k8sClient, false)
			_, err := provider.Authenticate(ctx, &model.InfisicalConnection{Host: "http://127.0.0.1:0"}, authCR)
			return err
		}

		It("should fail when the ConfigMap doesn't exist", func() {
			err := authenticateWithConfig(nil, nil)
			Expect(err).To(MatchError(ContainSubstring("unable to get the credential configuration ConfigMap")))
		})

		DescribeTable("invalid credential configurations",
			func(config string, tokenAudiences []string, expectedError string) {
				data := map[string]string{"config": config}
				if config == "" {
					data = map[string]string{"other": "{}"}
				}
				err := authenticateWithConfig(data, tokenAudiences)
				Expect(errors.Is(err, model.ErrValidation)).To(BeTrue(), "unexpected error: %v", err)
				Expect(err.Error()).To(ContainSubstring(expectedError))
			},
			Entry("missing key", "", nil, `has no key "config"`),
			Entry("not JSON", "not json", nil, "isn't valid JSON"),
			Entry("wrong type", `{"type": "service_account"}`, nil, `must be "external_account"`),
			Entry("no audience", `{"type": "external_account"}`, nil, `has no "audience"`),
			Entry("no impersonation URL", `{"type": "external_account", "audience": "identitynamespace:pool:provider"}`, nil,
				`doesn't name a Google service account`),
			Entry("other audience without token audiences", `{"type": "external_account", "audience": "my-audience",
				"service_account_impersonation_url": "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/sa@p.iam.gserviceaccount.com:generateAccessToken"}`,
				nil, `"workloadIdentity.serviceAccountTokenAudiences" is required`),
		)
	})
})
