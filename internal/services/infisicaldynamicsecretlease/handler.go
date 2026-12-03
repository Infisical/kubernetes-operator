package infisicaldynamicsecretlease

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Infisical/infisical/k8-operator/api/v1beta1"
	"github.com/Infisical/infisical/k8-operator/internal/auth"
	"github.com/Infisical/infisical/k8-operator/internal/cache"
	"github.com/Infisical/infisical/k8-operator/internal/model"
	"github.com/Infisical/infisical/k8-operator/internal/services/infisicalsession"
)

// NewInfisicalDynamicSecretLeaseHandler returns a handler. targetReader reads the target
// Secrets and must not be a cached reader. projectIDCache may be nil, in which case
// project slugs are looked up on every reconcile.
func NewInfisicalDynamicSecretLeaseHandler(
	client client.Client,
	targetReader client.Reader,
	scheme *runtime.Scheme,
	isNamespaceScoped bool,
	authResolver *auth.AuthStrategyResolver,
	projectIDCache *cache.ResourceCache[string],
	logger logr.Logger,
) *InfisicalDynamicSecretLeaseHandler {
	return &InfisicalDynamicSecretLeaseHandler{
		reconciler: &InfisicalDynamicSecretLeaseReconciler{
			Client:            client,
			targetReader:      targetReader,
			Scheme:            scheme,
			IsNamespaceScoped: isNamespaceScoped,
			session:           infisicalsession.NewResolver(client, isNamespaceScoped, authResolver, projectIDCache),
			logger:            logger,
		},
	}
}

type InfisicalDynamicSecretLeaseHandler struct {
	reconciler *InfisicalDynamicSecretLeaseReconciler
}

// SyncLease makes every target hold the credentials of a valid lease, redeploys the
// workloads that consume them, and records the outcome on the status. It returns how
// long to wait before the lease is checked again. With an error, that is only set when a
// lease in use is kept and has to be checked on time; otherwise the caller backs off.
func (h *InfisicalDynamicSecretLeaseHandler) SyncLease(ctx context.Context, leaseCRD *v1beta1.InfisicalDynamicSecretLease) (nextCheckAfter time.Duration, err error) {
	if leaseCRD == nil {
		return 0, model.ErrInvalidDynamicSecretLeaseObject
	}

	original := leaseCRD.DeepCopy()
	defer func() {
		setReconcileStatusCondition(leaseCRD, err)
		if err == nil {
			setLastSuccessfulReconcileAtCondition(leaseCRD)
		}
		// The status is still updated after ctx ended, so the outcome isn't lost.
		if statusErr := h.reconciler.patchStatus(context.WithoutCancel(ctx), leaseCRD, original); statusErr != nil {
			err = errors.Join(err, statusErr)
		}
	}()

	if err := h.reconciler.Validate(leaseCRD); err != nil {
		return 0, fmt.Errorf("validation failed: %w", err)
	}

	session, err := h.reconciler.Authenticate(ctx, leaseCRD)
	if err != nil {
		return 0, fmt.Errorf("unable to authenticate: %w", err)
	}

	restClient, err := h.reconciler.NewAPIClient(ctx, session)
	if err != nil {
		return 0, err
	}
	defer restClient.GetClient().CloseIdleConnections()

	version, err := h.reconciler.EnsureLease(ctx, restClient, leaseCRD)
	if err != nil {
		h.reconciler.InvalidateOnUnauthorized(session, err)

		// The lease that is in use is kept until the targets can be read and written, so
		// it is checked as often as on a successful sync, to renew it in time.
		if now := time.Now(); errors.Is(err, ErrTargetsUnavailable) && leaseInUse(leaseCRD.Status.Lease, now) {
			return nextCheck(leaseCRD.Status.Lease, now), err
		}
		return 0, err
	}

	// Workloads are only redeployed here, after every target holds the lease. Redeploying
	// one earlier could restart its pods on credentials that are revoked when another
	// target then fails.
	affectedWorkloads, err := h.reconciler.ReloadWorkloads(ctx, leaseCRD, version)
	setAutoRedeployReadyCondition(leaseCRD, affectedWorkloads)
	if err != nil {
		return 0, err
	}

	return nextCheck(leaseCRD.Status.Lease, time.Now()), nil
}

// RevokeLease revokes the lease of a resource that is being deleted, so its credentials
// stop working, and removes it from the status.
func (h *InfisicalDynamicSecretLeaseHandler) RevokeLease(ctx context.Context, leaseCRD *v1beta1.InfisicalDynamicSecretLease) (err error) {
	if leaseCRD == nil {
		return model.ErrInvalidDynamicSecretLeaseObject
	}

	if leaseCRD.Status.Lease == nil {
		return nil
	}

	// Revoking can take a while when Infisical is slow or unreachable, so show it on the
	// status before starting instead of only once it has finished.
	original := leaseCRD.DeepCopy()
	setRevokingCondition(leaseCRD)
	if err := h.reconciler.patchStatus(ctx, leaseCRD, original); err != nil {
		return err
	}

	original = leaseCRD.DeepCopy()
	defer func() {
		if err == nil {
			return
		}
		setReconcileStatusCondition(leaseCRD, fmt.Errorf("unable to revoke the lease: %w", err))
		if statusErr := h.reconciler.patchStatus(context.WithoutCancel(ctx), leaseCRD, original); statusErr != nil {
			err = errors.Join(err, statusErr)
		}
	}()

	session, err := h.reconciler.Authenticate(ctx, leaseCRD)
	if err != nil {
		return fmt.Errorf("unable to authenticate: %w", err)
	}

	restClient, err := h.reconciler.NewAPIClient(ctx, session)
	if err != nil {
		return err
	}
	defer restClient.GetClient().CloseIdleConnections()

	if err := h.reconciler.RevokeLease(ctx, restClient, leaseCRD); err != nil {
		h.reconciler.InvalidateOnUnauthorized(session, err)
		return err
	}

	return nil
}
