package v1beta1

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	secretsv1beta1 "github.com/Infisical/infisical/k8-operator/api/v1beta1"
	"github.com/Infisical/infisical/k8-operator/internal/auth"
	"github.com/Infisical/infisical/k8-operator/internal/cache"
	"github.com/Infisical/infisical/k8-operator/internal/constants"
	"github.com/Infisical/infisical/k8-operator/internal/model"
	"github.com/Infisical/infisical/k8-operator/internal/services/infisicaldynamicsecretlease"
	"github.com/Infisical/infisical/k8-operator/internal/services/infisicalsession"
	"github.com/Infisical/infisical/k8-operator/internal/util"
)

const (
	// dynamicSecretLeaseAuthIndex indexes InfisicalDynamicSecretLeases by the namespace/name
	// of the InfisicalAuth they use, after defaulting.
	dynamicSecretLeaseAuthIndex = ".spec.infisicalAuthRef"
	// dynamicSecretLeaseTargetIndex indexes InfisicalDynamicSecretLeases by the
	// namespace/name of the Secrets they write to.
	dynamicSecretLeaseTargetIndex = ".spec.targets"

	// dynamicSecretLeaseRevocationGracePeriod bounds how long the deletion of an
	// InfisicalDynamicSecretLease waits for its lease to be revoked in Infisical. After
	// it, the finalizer is removed and the lease is left to expire at its TTL, so a broken
	// InfisicalAuth or an unreachable Infisical can't block a namespace deletion or an
	// uninstall indefinitely.
	dynamicSecretLeaseRevocationGracePeriod = 5 * time.Minute
	dynamicSecretLeaseRevocationRetryDelay  = 15 * time.Second
)

type InfisicalDynamicSecretLeaseReconciler struct {
	client.Client
	// APIReader reads the target Secrets straight from the API server, see the handler.
	APIReader         client.Reader
	BaseLogger        logr.Logger
	Scheme            *runtime.Scheme
	IsNamespaceScoped bool
	AuthResolver      *auth.AuthStrategyResolver
	// ProjectIDCache caches project lookups. It is the cache the other v1beta1 controllers use.
	ProjectIDCache *cache.ResourceCache[string]
	// MaxConcurrentReconciles is the number of InfisicalDynamicSecretLeases reconciled in parallel.
	// The workqueue guarantees a single resource is never reconciled by two workers at once.
	MaxConcurrentReconciles int
	// RevocationGracePeriod overrides the default grace period for revoking the lease when set.
	RevocationGracePeriod time.Duration
}

func (r *InfisicalDynamicSecretLeaseReconciler) revocationGracePeriod() time.Duration {
	if r.RevocationGracePeriod > 0 {
		return r.RevocationGracePeriod
	}
	return dynamicSecretLeaseRevocationGracePeriod
}

func (r *InfisicalDynamicSecretLeaseReconciler) GetLogger(req ctrl.Request) logr.Logger {
	return r.BaseLogger.WithValues("infisicaldynamicsecretlease", req.NamespacedName)
}

// +kubebuilder:rbac:groups=secrets.infisical.com,resources=infisicaldynamicsecretleases,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=secrets.infisical.com,resources=infisicaldynamicsecretleases/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=secrets.infisical.com,resources=infisicaldynamicsecretleases/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=list;watch;get;update;patch
// +kubebuilder:rbac:groups=apps,resources=daemonsets,verbs=list;watch;get;update;patch
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=list;watch;get;update;patch
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch
// +kubebuilder:rbac:groups="authentication.k8s.io",resources=tokenreviews,verbs=create
// +kubebuilder:rbac:groups="",resources=serviceaccounts/token,verbs=create

func (r *InfisicalDynamicSecretLeaseReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := r.GetLogger(req)

	var leaseCRD secretsv1beta1.InfisicalDynamicSecretLease
	// Read from the API server and not from the cache. The status records the lease, and
	// acting on a copy that misses a lease saved moments ago would create a second one.
	if err := r.APIReader.Get(ctx, req.NamespacedName, &leaseCRD); err != nil {
		if util.IsNamespaceScopedError(err, r.IsNamespaceScoped) {
			return ctrl.Result{}, model.NewNamespaceScopedError(err, "InfisicalDynamicSecretLease")
		}

		if k8sErrors.IsNotFound(err) {
			logger.Info("Dynamic Secret Lease CRD not found")
			return ctrl.Result{}, nil
		}

		logger.Error(err, "Unable to fetch Infisical Dynamic Secret Lease CRD from cluster")
		return ctrl.Result{}, fmt.Errorf("unable to fetch Infisical Dynamic Secret Lease CRD from cluster: %w", err)
	}

	leaseHandler := infisicaldynamicsecretlease.NewInfisicalDynamicSecretLeaseHandler(r.Client, r.APIReader, r.Scheme, r.IsNamespaceScoped, r.AuthResolver, r.ProjectIDCache, logger)

	if !leaseCRD.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, logger, leaseHandler, &leaseCRD)
	}

	// The finalizer is only needed to revoke the lease, so it follows the revocation policy.
	wantsFinalizer := leaseCRD.Spec.LeaseOptions.GetRevocationPolicy() == secretsv1beta1.LeaseRevocationPolicyRevoke
	if err := setFinalizer(ctx, r.Client, &leaseCRD, constants.INFISICAL_DYNAMIC_SECRET_LEASE_FINALIZER_NAME, wantsFinalizer); err != nil {
		return ctrl.Result{}, err
	}

	nextCheckAfter, err := leaseHandler.SyncLease(ctx, &leaseCRD)
	if err != nil {
		if result, ok := requeueOnRateLimit(logger, err); ok {
			return result, nil
		}

		if nextCheckAfter > 0 {
			logger.Error(err, fmt.Sprintf("Reconciliation failed, keeping the current lease and checking again after %v", nextCheckAfter.Round(time.Second)))
			return ctrl.Result{RequeueAfter: nextCheckAfter}, nil
		}

		return ctrl.Result{}, err
	}

	logger.Info(fmt.Sprintf("Reconciliation successful, checking the lease again after %v", nextCheckAfter.Round(time.Second)))
	return ctrl.Result{RequeueAfter: nextCheckAfter}, nil
}

// reconcileDelete revokes the lease, retrying until the revocation grace period has
// passed, and then removes the finalizer. Requests to Infisical are cancelled when the
// grace period ends.
func (r *InfisicalDynamicSecretLeaseReconciler) reconcileDelete(
	ctx context.Context,
	logger logr.Logger,
	leaseHandler *infisicaldynamicsecretlease.InfisicalDynamicSecretLeaseHandler,
	leaseCRD *secretsv1beta1.InfisicalDynamicSecretLease,
) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(leaseCRD, constants.INFISICAL_DYNAMIC_SECRET_LEASE_FINALIZER_NAME) {
		return ctrl.Result{}, nil
	}

	if leaseCRD.Spec.LeaseOptions.GetRevocationPolicy() == secretsv1beta1.LeaseRevocationPolicyRevoke && leaseCRD.Status.Lease != nil {
		leaseID := leaseCRD.Status.Lease.ID
		gracePeriod := r.revocationGracePeriod()
		deadline := leaseCRD.DeletionTimestamp.Add(gracePeriod)

		var err error
		if time.Now().Before(deadline) {
			revokeCtx, cancel := context.WithDeadline(ctx, deadline)
			err = leaseHandler.RevokeLease(revokeCtx, leaseCRD)
			cancel()
		} else {
			err = fmt.Errorf("the revocation grace period of %v has passed", gracePeriod)
		}

		if err != nil {
			if remaining := time.Until(deadline); remaining > 0 {
				retryAfter := dynamicSecretLeaseRevocationRetryDelay
				if delay, rateLimited := rateLimitDelay(err); rateLimited {
					retryAfter = withRateLimitJitter(delay)
				}
				retryAfter = min(retryAfter, remaining)

				logger.Error(err, fmt.Sprintf("Unable to revoke the lease in Infisical, retrying after %v", retryAfter.Round(100*time.Millisecond)))
				return ctrl.Result{RequeueAfter: retryAfter}, nil
			}

			logger.Error(err, fmt.Sprintf("Unable to revoke the lease in Infisical within %v, removing the finalizer and leaving it to expire", gracePeriod),
				"leaseId", leaseID)
		}
	}

	if err := setFinalizer(ctx, r.Client, leaseCRD, constants.INFISICAL_DYNAMIC_SECRET_LEASE_FINALIZER_NAME, false); err != nil {
		return ctrl.Result{}, err
	}

	logger.Info("Removed finalizer from Dynamic Secret Lease CRD")
	return ctrl.Result{}, nil
}

func (r *InfisicalDynamicSecretLeaseReconciler) SetupWithManager(mgr ctrl.Manager) error {
	ctx := context.Background()
	indexer := mgr.GetFieldIndexer()
	if err := indexer.IndexField(ctx, &secretsv1beta1.InfisicalDynamicSecretLease{}, dynamicSecretLeaseAuthIndex, indexDynamicSecretLeaseByAuth); err != nil {
		return fmt.Errorf("unable to index InfisicalDynamicSecretLease by InfisicalAuth: %w", err)
	}
	if err := indexer.IndexField(ctx, &secretsv1beta1.InfisicalDynamicSecretLease{}, dynamicSecretLeaseTargetIndex, indexDynamicSecretLeaseByTarget); err != nil {
		return fmt.Errorf("unable to index InfisicalDynamicSecretLease by target: %w", err)
	}

	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: r.MaxConcurrentReconciles}).
		// Deleting a resource that has a finalizer changes its generation, so the
		// generation predicate also admits the start of a deletion. Labels and
		// annotations are copied to the targets, so their changes are admitted too.
		For(&secretsv1beta1.InfisicalDynamicSecretLease{}, builder.WithPredicates(predicate.Or[client.Object](
			predicate.GenerationChangedPredicate{},
			predicate.AnnotationChangedPredicate{},
			predicate.LabelChangedPredicate{},
		))).
		// A target that was deleted or edited by hand needs a new lease right away, not
		// only at the next check of the lease. The operator's own writes pass here too:
		// the reconcile they cause finds every target in order and changes nothing.
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.FindDynamicSecretLeasesReferencingTarget),
			builder.WithPredicates(secretDataChangedPredicate()),
		).
		Watches(&secretsv1beta1.InfisicalAuth{}, handler.EnqueueRequestsFromMapFunc(r.FindDynamicSecretLeasesReferencingAuth)).
		Complete(r)
}

// FindDynamicSecretLeasesReferencingTarget returns the InfisicalDynamicSecretLeases that
// write to the Secret.
func (r *InfisicalDynamicSecretLeaseReconciler) FindDynamicSecretLeasesReferencingTarget(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.findDynamicSecretLeases(ctx, dynamicSecretLeaseTargetIndex, client.ObjectKeyFromObject(obj).String())
}

// FindDynamicSecretLeasesReferencingAuth returns the InfisicalDynamicSecretLeases that use the
// InfisicalAuth, including the ones without an explicit auth ref when it is the default InfisicalAuth.
func (r *InfisicalDynamicSecretLeaseReconciler) FindDynamicSecretLeasesReferencingAuth(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.findDynamicSecretLeases(ctx, dynamicSecretLeaseAuthIndex, client.ObjectKeyFromObject(obj).String())
}

func (r *InfisicalDynamicSecretLeaseReconciler) findDynamicSecretLeases(ctx context.Context, index, key string) []reconcile.Request {
	var leaseList secretsv1beta1.InfisicalDynamicSecretLeaseList
	if err := r.List(ctx, &leaseList, client.MatchingFields{index: key}, client.UnsafeDisableDeepCopy); err != nil {
		r.BaseLogger.Error(err, "Unable to list InfisicalDynamicSecretLeases", "index", index, "key", key)
		return nil
	}

	requests := make([]reconcile.Request, 0, len(leaseList.Items))
	for i := range leaseList.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&leaseList.Items[i])})
	}
	return requests
}

func indexDynamicSecretLeaseByTarget(obj client.Object) []string {
	leaseCRD, ok := obj.(*secretsv1beta1.InfisicalDynamicSecretLease)
	if !ok {
		return nil
	}

	keys := make([]string, 0, len(leaseCRD.Spec.Targets))
	for _, target := range leaseCRD.Spec.Targets {
		keys = append(keys, types.NamespacedName{Namespace: target.Namespace, Name: target.Name}.String())
	}
	return keys
}

func indexDynamicSecretLeaseByAuth(obj client.Object) []string {
	leaseCRD, ok := obj.(*secretsv1beta1.InfisicalDynamicSecretLease)
	if !ok {
		return nil
	}

	ref := infisicalsession.ResolveAuthRef(leaseCRD.Spec.InfisicalAuthRef)
	return []string{types.NamespacedName{Namespace: ref.Namespace, Name: ref.Name}.String()}
}
