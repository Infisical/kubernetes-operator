/*
MIT License

Copyright (c) 2024 Infisical

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
*/

package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// InfisicalAuth is the Schema for the InfisicalAuth API.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Connection",type=string,JSONPath=`.spec.infisicalConnectionRef.name`
// +kubebuilder:printcolumn:name="Method",type=string,JSONPath=`.spec.method`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="secrets.infisical.com/IsReady")].status`
type InfisicalAuth struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   InfisicalAuthSpec   `json:"spec,omitempty"`
	Status InfisicalAuthStatus `json:"status,omitempty"`
}

func (a InfisicalAuth) GetConditions() []metav1.Condition {
	return a.Status.Conditions
}

// SecretReferences returns the Secrets that the InfisicalAuth reads its credentials from.
func (a InfisicalAuth) SecretReferences() []SecretReference {
	var refs []SecretReference
	if a.Spec.Universal != nil {
		refs = append(refs, a.Spec.Universal.ClientIdRef, a.Spec.Universal.ClientSecretRef)
	}
	if a.Spec.Kubernetes != nil {
		refs = append(refs, a.Spec.Kubernetes.IdentityIDRef)
	}
	if a.Spec.AWSIam != nil {
		refs = append(refs, a.Spec.AWSIam.IdentityIDRef)
	}
	if a.Spec.Azure != nil {
		refs = append(refs, a.Spec.Azure.IdentityIDRef)
	}
	if a.Spec.GCPIdToken != nil {
		refs = append(refs, a.Spec.GCPIdToken.IdentityIDRef)
	}
	if a.Spec.GCPIam != nil {
		refs = append(refs, a.Spec.GCPIam.IdentityIDRef)
	}
	if a.Spec.LDAP != nil {
		refs = append(refs, a.Spec.LDAP.UsernameRef, a.Spec.LDAP.PasswordRef, a.Spec.LDAP.IdentityIDRef)
	}
	return refs
}

type InfisicalAuthSpec struct {
	// +kubebuilder:validation:Optional
	InfisicalConnectionRef NamespacedName `json:"infisicalConnectionRef,omitempty"`

	// +kubebuilder:validation:Required
	Method InfisicalAuthMethod `json:"method"`

	// +kubebuilder:validation:Optional
	Universal *UniversalAuthConfig `json:"universal,omitempty"`

	// +kubebuilder:validation:Optional
	Kubernetes *KubernetesAuthConfig `json:"kubernetes,omitempty"`

	// +kubebuilder:validation:Optional
	AWSIam *AWSIamAuthConfig `json:"awsIam,omitempty"`

	// +kubebuilder:validation:Optional
	Azure *AzureAuthConfig `json:"azure,omitempty"`

	// +kubebuilder:validation:Optional
	GCPIdToken *GCPIdTokenAuthConfig `json:"gcpIdToken,omitempty"`

	// +kubebuilder:validation:Optional
	GCPIam *GCPIamAuthConfig `json:"gcpIam,omitempty"`

	// +kubebuilder:validation:Optional
	LDAP *LDAPAuthConfig `json:"ldap,omitempty"`
}

type UniversalAuthConfig struct {
	// +kubebuilder:validation:Required
	ClientIdRef SecretReference `json:"clientIdRef"`

	// +kubebuilder:validation:Required
	ClientSecretRef SecretReference `json:"clientSecretRef"`
}

type KubernetesAuthConfig struct {
	// +kubebuilder:validation:Required
	IdentityIDRef SecretReference `json:"identityIdRef"`

	// +kubebuilder:validation:Required
	ServiceAccountRef NamespacedName `json:"serviceAccountRef"`

	// The audiences to use for the service account token. This is only relevant if `autoCreateServiceAccountToken` is true.
	// +kubebuilder:validation:Optional
	ServiceAccountTokenAudiences []string `json:"serviceAccountTokenAudiences"`
}

type AWSIamAuthConfig struct {
	// +kubebuilder:validation:Required
	IdentityIDRef SecretReference `json:"identityIdRef"`
}

type AzureAuthConfig struct {
	// +kubebuilder:validation:Required
	IdentityIDRef SecretReference `json:"identityIdRef"`

	// +kubebuilder:validation:Optional
	Resource string `json:"resource"`
}

type GCPIdTokenAuthConfig struct {
	// +kubebuilder:validation:Required
	IdentityIDRef SecretReference `json:"identityIdRef"`

	// Authenticates as a Kubernetes service account through Workload Identity, instead of as the operator's own
	// service account.
	// +kubebuilder:validation:Optional
	WorkloadIdentity *GCPWorkloadIdentityConfig `json:"workloadIdentity,omitempty"`
}

type GCPWorkloadIdentityConfig struct {
	// The Kubernetes service account to authenticate as, through the Google service account set in its
	// `iam.gke.io/gcp-service-account` annotation, or in `credentialConfigRef`.
	// +kubebuilder:validation:Required
	ServiceAccountRef NamespacedName `json:"serviceAccountRef"`

	// A ConfigMap key holding a Google credential configuration file of type `external_account`, such as one created
	// with `gcloud iam workload-identity-pools create-cred-config`. When set, the operator takes the audience from its
	// `audience`, and the Google service account from its `service_account_impersonation_url`, instead of from
	// `audience` and the service account's `iam.gke.io/gcp-service-account` annotation. It ignores `credential_source`
	// and `token_url`, since it creates the service account's token itself and exchanges it with sts.googleapis.com.
	// +kubebuilder:validation:Optional
	CredentialConfigRef *ConfigMapReference `json:"credentialConfigRef,omitempty"`

	// The audience Google's STS checks, which names the workload identity pool and provider to exchange the service
	// account's token with. It's the `audience` in a Google credential configuration file. Use
	// `identitynamespace:<pool>:<provider>` for fleet clusters, with the values from
	// `gcloud container fleet memberships describe`, or the provider's resource name,
	// `//iam.googleapis.com/projects/<number>/locations/global/workloadIdentityPools/<pool>/providers/<provider>`,
	// for a pool you created. When not set, the operator must run on GKE, and it uses the pool
	// `<cluster-project>.svc.id.goog` with the cluster's own provider, built from the metadata server. Set it when the
	// cluster's workload pool is in another project, such as a fleet host project, with
	// `identitynamespace:<pool>:https://container.googleapis.com/v1/projects/<cluster-project>/locations/<location>/clusters/<cluster>`.
	// Can't be set with `credentialConfigRef`, which has its own audience.
	// +kubebuilder:validation:Optional
	Audience string `json:"audience,omitempty"`

	// The `aud` claim of the Kubernetes service account token the operator creates and sends to Google's STS. It must
	// be an audience the provider in `audience` accepts. Only used with `audience` or `credentialConfigRef`, whose
	// audience it then refers to. Defaults to the pool for
	// `identitynamespace:<pool>:<provider>`, and to `https:` followed by the provider's resource name for a pool you
	// created, which is the provider's default allowed audience. Set it when the provider has custom allowed audiences.
	// +kubebuilder:validation:Optional
	ServiceAccountTokenAudiences []string `json:"serviceAccountTokenAudiences,omitempty"`
}

type GCPIamAuthConfig struct {
	// +kubebuilder:validation:Required
	IdentityIDRef SecretReference `json:"identityIdRef"`

	// +kubebuilder:validation:Required
	ServiceAccountKeyFilePath string `json:"serviceAccountKeyFilePath"`
}

type LDAPAuthConfig struct {
	// +kubebuilder:validation:Required
	UsernameRef SecretReference `json:"usernameRef"`

	// +kubebuilder:validation:Required
	PasswordRef SecretReference `json:"passwordRef"`

	// +kubebuilder:validation:Required
	IdentityIDRef SecretReference `json:"identityIdRef"`
}

type NamespacedName struct {
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// +kubebuilder:validation:Required
	Namespace string `json:"namespace"`
}

// InfisicalAuthStatus defines the observed state of InfisicalAuth
type InfisicalAuthStatus struct {
	Conditions []metav1.Condition `json:"conditions"`
}

// +kubebuilder:validation:Enum=universal;kubernetes;aws-iam;azure;gcp-id-token;gcp-iam;ldap
type InfisicalAuthMethod string

const (
	AWSIamAuth     InfisicalAuthMethod = "aws-iam"
	AzureAuth      InfisicalAuthMethod = "azure"
	GCPIamAuth     InfisicalAuthMethod = "gcp-iam"
	GCPIdTokenAuth InfisicalAuthMethod = "gcp-id-token"
	KubernetesAuth InfisicalAuthMethod = "kubernetes"
	LDAPAuth       InfisicalAuthMethod = "ldap"
	UniversalAuth  InfisicalAuthMethod = "universal"
)

// InfisicalAuthList contains a list of InfisicalAuth.
// +kubebuilder:object:root=true
type InfisicalAuthList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []InfisicalAuth `json:"items"`
}

func init() {
	SchemeBuilder.Register(&InfisicalAuth{}, &InfisicalAuthList{})
}
