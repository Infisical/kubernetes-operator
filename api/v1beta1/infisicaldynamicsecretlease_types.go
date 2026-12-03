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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// LeaseRevocationPolicy decides whether the lease is revoked when the resource is deleted.
// +kubebuilder:validation:Enum=Revoke;None
type LeaseRevocationPolicy string

const (
	// LeaseRevocationPolicyRevoke revokes the lease in Infisical when the resource is
	// deleted, so its credentials stop working.
	LeaseRevocationPolicyRevoke LeaseRevocationPolicy = "Revoke"
	// LeaseRevocationPolicyNone leaves the lease to expire at its TTL.
	LeaseRevocationPolicyNone LeaseRevocationPolicy = "None"
)

// InfisicalDynamicSecretLease leases credentials from a dynamic secret in Infisical and
// writes them to one or more Kubernetes Secrets.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:printcolumn:name="Auth Method",type=string,JSONPath=`.status.conditions[?(@.type=="secrets.infisical.com/LastReconcileAuthMethod")].message`
// +kubebuilder:printcolumn:name="Synced",type=string,JSONPath=`.status.conditions[?(@.type=="secrets.infisical.com/LastReconcileStatus")].status`
// +kubebuilder:printcolumn:name="Affected Deployments",type=string,JSONPath=`.status.conditions[?(@.type=="secrets.infisical.com/LastReconcileAffectedDeployments")].message`
// +kubebuilder:printcolumn:name="Error",type=boolean,JSONPath=`.status.error`
type InfisicalDynamicSecretLease struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   InfisicalDynamicSecretLeaseSpec   `json:"spec,omitempty"`
	Status InfisicalDynamicSecretLeaseStatus `json:"status,omitempty"`
}

type InfisicalDynamicSecretLeaseSpec struct {
	// The InfisicalAuth used to manage the lease. Defaults to the "default" InfisicalAuth in the operator namespace.
	// +kubebuilder:validation:Optional
	InfisicalAuthRef NamespacedName `json:"infisicalAuthRef,omitempty"`

	// +kubebuilder:validation:Optional
	// +kubebuilder:default={}
	LeaseOptions LeaseOptions `json:"leaseOptions,omitempty"`

	// The dynamic secret to lease from. It must already exist in Infisical. Changing it
	// replaces the lease.
	// +kubebuilder:validation:Required
	DynamicSecret DynamicSecretReference `json:"dynamicSecret"`

	// The Kubernetes Secrets the lease credentials are written to. Every key of the
	// credentials is written to every target as it is.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	Targets []LeaseTarget `json:"targets"`
}

type LeaseOptions struct {
	// How long the lease is valid before it has to be renewed, e.g. 30m, 1h. Defaults to
	// the dynamic secret's default TTL.
	// +kubebuilder:validation:Optional
	TTL string `json:"ttl,omitempty"`

	// Revoke revokes the lease in Infisical when this resource is deleted, so its
	// credentials stop working. None leaves the lease to expire at its TTL.
	// +kubebuilder:validation:Optional
	// +kubebuilder:default=Revoke
	RevocationPolicy LeaseRevocationPolicy `json:"revocationPolicy,omitempty"`
}

// GetRevocationPolicy returns the revocation policy, applying the default when it is unset.
func (o LeaseOptions) GetRevocationPolicy() LeaseRevocationPolicy {
	if o.RevocationPolicy == "" {
		return LeaseRevocationPolicyRevoke
	}
	return o.RevocationPolicy
}

// DynamicSecretReference identifies a dynamic secret in Infisical.
type DynamicSecretReference struct {
	// The Infisical project ID. Set either projectId or projectSlug.
	// +kubebuilder:validation:Optional
	ProjectId string `json:"projectId,omitempty"`

	// The Infisical project slug. Set either projectId or projectSlug.
	// +kubebuilder:validation:Optional
	ProjectSlug string `json:"projectSlug,omitempty"`

	// +kubebuilder:validation:Required
	EnvironmentSlug string `json:"environmentSlug"`

	// The folder of the dynamic secret, e.g. /databases. The root is /.
	// +kubebuilder:validation:Required
	SecretPath string `json:"secretPath"`

	// The name of the dynamic secret.
	// +kubebuilder:validation:Required
	Name string `json:"name"`
}

// LeaseTarget is a Kubernetes Secret the lease credentials are written to. It has the
// fields of an InfisicalStaticSecret target, without kind and template: lease credentials
// only go to Secrets and are written as they are.
type LeaseTarget struct {
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// +kubebuilder:validation:Required
	Namespace string `json:"namespace"`

	// The type of the Secret when the operator creates it. Defaults to Opaque.
	// +kubebuilder:validation:Optional
	SecretType corev1.SecretType `json:"secretType,omitempty"`

	// +kubebuilder:validation:Required
	CreationPolicy CreationPolicy `json:"creationPolicy"`

	// +kubebuilder:validation:Optional
	Metadata *SecretTargetMetadata `json:"metadata,omitempty"`
}

// DynamicSecretLeaseStatus describes the lease the operator currently holds.
type DynamicSecretLeaseStatus struct {
	ID      string `json:"id"`
	Version int64  `json:"version"`

	CreationTimestamp metav1.Time `json:"creationTimestamp"`
	ExpiresAt         metav1.Time `json:"expiresAt"`

	// LastRenewedAt is when the lease was last renewed. It is unset until the first renewal.
	// +optional
	LastRenewedAt *metav1.Time `json:"lastRenewedAt,omitempty"`

	// DynamicSecret is the dynamic secret this lease was created for. The lease is
	// replaced when it no longer matches spec.dynamicSecret.
	DynamicSecret DynamicSecretReference `json:"dynamicSecret"`

	// Written is true once the credentials of the lease were written to at least one
	// target. A lease that never reached a target can't be in use, so the operator
	// revokes it instead of leaving it to expire.
	// +optional
	Written bool `json:"written,omitempty"`
}

// InfisicalDynamicSecretLeaseStatus defines the observed state of InfisicalDynamicSecretLease
type InfisicalDynamicSecretLeaseStatus struct {
	// ObservedGeneration is the most recent metadata.generation the operator has reconciled.
	// When it is lower than metadata.generation, the status does not yet reflect the current spec.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Error is true when the last reconciliation failed. The failure details are in the
	// secrets.infisical.com/LastReconcileStatus condition. Only trust this value once
	// observedGeneration matches metadata.generation.
	// +optional
	Error bool `json:"error"`

	Conditions []metav1.Condition `json:"conditions"`

	// Lease is the lease whose credentials the targets hold.
	// +optional
	Lease *DynamicSecretLeaseStatus `json:"lease,omitempty"`

	// DynamicSecretID is the ID of the dynamic secret the lease belongs to.
	// +optional
	DynamicSecretID string `json:"dynamicSecretId,omitempty"`

	// MaxTTL is the longest a lease of the dynamic secret can live, counted from its
	// creation. It is empty when the dynamic secret has no max TTL.
	// +optional
	MaxTTL string `json:"maxTTL,omitempty"`
}

// InfisicalDynamicSecretLeaseList contains a list of InfisicalDynamicSecretLease.
// +kubebuilder:object:root=true
type InfisicalDynamicSecretLeaseList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []InfisicalDynamicSecretLease `json:"items"`
}

func init() {
	SchemeBuilder.Register(&InfisicalDynamicSecretLease{}, &InfisicalDynamicSecretLeaseList{})
}
