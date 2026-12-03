package infisicaldynamicsecretlease

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Infisical/infisical/k8-operator/api/v1beta1"
	"github.com/Infisical/infisical/k8-operator/internal/conditions"
)

const (
	ConditionLastSuccessfulReconcileAt = conditions.LastSuccessfulReconcileAt
	ConditionLastReconcileStatus       = conditions.LastReconcileStatus
	ConditionLastReconcileAuthMethod   = conditions.LastReconcileAuthMethod
	ConditionAutoRedeployReady         = "secrets.infisical.com/LastReconcileAffectedDeployments"
)

func setLastSuccessfulReconcileAtCondition(leaseCRD *v1beta1.InfisicalDynamicSecretLease) {
	conditions.SetLastSuccessfulReconcileAt(&leaseCRD.Status.Conditions, leaseCRD.Generation)
}

func setAuthMethodCondition(leaseCRD *v1beta1.InfisicalDynamicSecretLease, authMethod string) {
	conditions.SetAuthMethod(&leaseCRD.Status.Conditions, leaseCRD.Generation, authMethod)
}

// setReconcileStatusCondition records the outcome of a reconciliation on status.error, the LastReconcileStatus
// condition and status.observedGeneration. A nil error marks the resource as healthy.
func setReconcileStatusCondition(leaseCRD *v1beta1.InfisicalDynamicSecretLease, errorToConditionOn error) {
	leaseCRD.Status.ObservedGeneration = leaseCRD.Generation
	leaseCRD.Status.Error = errorToConditionOn != nil
	conditions.SetReconcileStatus(&leaseCRD.Status.Conditions, leaseCRD.Generation, errorToConditionOn)
}

func setAutoRedeployReadyCondition(leaseCRD *v1beta1.InfisicalDynamicSecretLease, numDeployments int) {
	conditions.Set(&leaseCRD.Status.Conditions, metav1.Condition{
		Type:               ConditionAutoRedeployReady,
		Status:             metav1.ConditionTrue,
		Reason:             "OK",
		Message:            fmt.Sprintf("%d deployments were redeployed due to secret changes", numDeployments),
		ObservedGeneration: leaseCRD.Generation,
	})
}

// setRevokingCondition records on the LastReconcileStatus condition that the lease is
// being revoked in Infisical.
func setRevokingCondition(leaseCRD *v1beta1.InfisicalDynamicSecretLease) {
	conditions.Set(&leaseCRD.Status.Conditions, metav1.Condition{
		Type:               ConditionLastReconcileStatus,
		Status:             metav1.ConditionFalse,
		Reason:             "Revoking",
		Message:            "Revoking the lease in Infisical",
		ObservedGeneration: leaseCRD.Generation,
	})
}

// patchStatus persists the status changes made since original was copied. A merge patch
// doesn't depend on the resource version, so it can't fail on a conflict and drop the
// recorded lease, which the operator needs to renew and revoke it.
func (r *InfisicalDynamicSecretLeaseReconciler) patchStatus(ctx context.Context, leaseCRD, original *v1beta1.InfisicalDynamicSecretLease) error {
	// A merge patch only carries the fields that changed, so status.error would never be
	// written on a resource whose first sync succeeds, and its Error column would stay
	// empty. Diffing against the opposite value always includes it.
	original = original.DeepCopy()
	original.Status.Error = !leaseCRD.Status.Error
	// The CRD requires status.conditions, and the lease is saved before the conditions
	// of the reconcile are. Diffing against no conditions always includes them, so the
	// first save of a new resource isn't rejected.
	original.Status.Conditions = nil

	if err := r.Client.Status().Patch(ctx, leaseCRD, client.MergeFrom(original)); err != nil {
		return fmt.Errorf("unable to update status: %w", err)
	}
	return nil
}
