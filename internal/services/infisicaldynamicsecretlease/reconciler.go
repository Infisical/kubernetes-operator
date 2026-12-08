package infisicaldynamicsecretlease

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-resty/resty/v2"
	corev1 "k8s.io/api/core/v1"
	k8Errors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Infisical/infisical/k8-operator/api/v1beta1"
	"github.com/Infisical/infisical/k8-operator/internal/api"
	"github.com/Infisical/infisical/k8-operator/internal/constants"
	"github.com/Infisical/infisical/k8-operator/internal/model"
	"github.com/Infisical/infisical/k8-operator/internal/services/infisicalsession"
	"github.com/Infisical/infisical/k8-operator/internal/util"
	"github.com/Infisical/infisical/k8-operator/internal/util/drift"
	"github.com/Infisical/infisical/k8-operator/internal/util/kubetarget"
)

const (
	// rateLimitRetries is how many times creating or revoking a lease is retried inside
	// the same reconcile when Infisical rate limits it.
	rateLimitRetries = 2
	// maxRateLimitWait is the longest Retry-After delay worth waiting for inside a
	// reconcile. A longer one fails the reconcile, which is then requeued after the delay.
	maxRateLimitWait = 30 * time.Second
	// rateLimitRetryJitter spreads out retries of resources that were rate limited together.
	rateLimitRetryJitter = 500 * time.Millisecond
)

type InfisicalDynamicSecretLeaseReconciler struct {
	client.Client
	// targetReader reads the target Secrets straight from the API server. A cached read
	// can miss a Secret the operator has just written, and a target that seems not to
	// hold the lease costs a new lease.
	targetReader      client.Reader
	Scheme            *runtime.Scheme
	IsNamespaceScoped bool
	session           *infisicalsession.Resolver
	logger            logr.Logger
}

// Validate checks the parts of the spec that the CRD schema can't express.
func (r *InfisicalDynamicSecretLeaseReconciler) Validate(leaseCRD *v1beta1.InfisicalDynamicSecretLease) error {
	spec := &leaseCRD.Spec

	dynamicSecret := spec.DynamicSecret
	if dynamicSecret.ProjectId == "" && dynamicSecret.ProjectSlug == "" {
		return fmt.Errorf("either dynamicSecret.projectId or dynamicSecret.projectSlug must be set")
	}
	if dynamicSecret.ProjectId != "" && dynamicSecret.ProjectSlug != "" {
		return fmt.Errorf("you declared both dynamicSecret.projectId and dynamicSecret.projectSlug: you should declare only one")
	}
	if dynamicSecret.EnvironmentSlug == "" {
		return fmt.Errorf("dynamicSecret.environmentSlug is required")
	}
	if !strings.HasPrefix(dynamicSecret.SecretPath, "/") {
		return fmt.Errorf("dynamicSecret.secretPath must start with /")
	}
	if dynamicSecret.Name == "" {
		return fmt.Errorf("dynamicSecret.name is required")
	}

	if len(spec.Targets) == 0 {
		return fmt.Errorf("at least one target is required")
	}

	targets := make(map[string]struct{}, len(spec.Targets))
	for i, target := range spec.Targets {
		if target.Name == "" {
			return fmt.Errorf("targets[%d].name is required", i)
		}
		if target.Namespace == "" {
			return fmt.Errorf("targets[%d].namespace is required", i)
		}
		if err := util.CheckNamespaceIsolation(leaseCRD.Namespace, target.Namespace, fmt.Sprintf("targets[%d].namespace", i)); err != nil {
			return err
		}
		// Kubernetes doesn't allow an owner in another namespace. Checked here, because
		// writing the target would only fail after a lease was created for it.
		if target.CreationPolicy == v1beta1.CreationPolicyOwner && target.Namespace != leaseCRD.Namespace {
			return fmt.Errorf("targets[%d]: creationPolicy Owner needs the target to be in the namespace of this resource, %q, not %q: use Orphan for a target in another namespace",
				i, leaseCRD.Namespace, target.Namespace)
		}

		key := targetName(target).String()
		if _, exists := targets[key]; exists {
			return fmt.Errorf("duplicate target %q", key)
		}
		targets[key] = struct{}{}
	}

	return nil
}

// Authenticate logs in through the InfisicalAuth the resource references and records
// the auth method on the status as soon as the InfisicalAuth is found.
func (r *InfisicalDynamicSecretLeaseReconciler) Authenticate(ctx context.Context, leaseCRD *v1beta1.InfisicalDynamicSecretLease) (infisicalsession.Session, error) {
	infisicalAuth, err := r.session.GetInfisicalAuth(ctx, leaseCRD.Namespace, leaseCRD.Spec.InfisicalAuthRef)
	if err != nil {
		return infisicalsession.Session{}, err
	}
	setAuthMethodCondition(leaseCRD, string(infisicalAuth.Spec.Method))

	return r.session.Authenticate(ctx, infisicalAuth)
}

// NewAPIClient returns an Infisical API client for the session whose requests are
// cancelled when ctx is done. Each client has its own connections, so callers close
// them when they are done with the client.
func (r *InfisicalDynamicSecretLeaseReconciler) NewAPIClient(ctx context.Context, session infisicalsession.Session) (*resty.Client, error) {
	restClient, err := r.session.NewAPIClient(ctx, session)
	if err != nil {
		return nil, err
	}

	restClient.OnBeforeRequest(func(_ *resty.Client, request *resty.Request) error {
		request.SetContext(ctx)
		return nil
	})
	return restClient, nil
}

// InvalidateOnUnauthorized drops the session's cached credentials when err reports
// that they were rejected, so the next reconcile logs in again.
func (r *InfisicalDynamicSecretLeaseReconciler) InvalidateOnUnauthorized(session infisicalsession.Session, err error) {
	r.session.InvalidateOnUnauthorized(session, err)
}

// ErrTargetsUnavailable is returned when the sync stops because a target can't be read
// or written. No lease is created then, and the lease that is in use is kept alive.
var ErrTargetsUnavailable = errors.New("not every target can be read and written")

// EnsureLease makes every target hold the credentials of a valid lease. It keeps the
// current lease when it can, renews it when it is close to its expiry, and replaces it
// with a new lease otherwise. It returns the version of the credentials the targets
// hold, which is what workloads are redeployed on.
//
// When it returns an error, some targets may not hold a valid lease, so workloads must
// not be redeployed.
func (r *InfisicalDynamicSecretLeaseReconciler) EnsureLease(ctx context.Context, restClient *resty.Client, leaseCRD *v1beta1.InfisicalDynamicSecretLease) (string, error) {
	now := time.Now()

	targets, err := r.getTargets(ctx, leaseCRD)
	if err != nil {
		// Without the targets the lease can't be checked, but it is still renewed, so the
		// targets that hold it keep working credentials.
		err = fmt.Errorf("unable to check the lease, because %w: %w", ErrTargetsUnavailable, err)
		return "", errors.Join(err, r.keepLeaseAlive(ctx, restClient, leaseCRD, now))
	}

	// Done before anything can end the sync early, so a leftover lease is always cleaned up.
	if err := r.settleUnwrittenLease(ctx, restClient, leaseCRD, targets); err != nil {
		return "", err
	}

	reason := r.replacementReason(leaseCRD, targets, now)
	renewalRefused := false
	if reason == "" && renewalDue(leaseCRD.Status.Lease, randomRenewalThresholdPercent(), now) {
		err := r.renewLease(ctx, restClient, leaseCRD)
		switch {
		case errors.Is(err, api.ErrLeaseNotRenewable):
			r.logger.Info("Infisical refused to renew the lease", "leaseId", leaseCRD.Status.Lease.ID, "error", err.Error())
			reason, renewalRefused = "the lease can no longer be renewed", true
		case err != nil:
			return "", fmt.Errorf("unable to renew lease %s: %w", leaseCRD.Status.Lease.ID, err)
		default:
			// A target can be deleted or edited while Infisical renews the lease, so they are
			// read again. Workloads must not be redeployed on a target that is gone.
			if targets, err = r.getTargets(ctx, leaseCRD); err != nil {
				return "", fmt.Errorf("unable to check the lease, because %w: %w", ErrTargetsUnavailable, err)
			}
			reason = r.replacementReason(leaseCRD, targets, now)
		}
	}

	if reason == "" {
		return r.syncTargetMetadata(ctx, leaseCRD, targets)
	}

	// A new lease is only created once every target can be written. Otherwise each retry
	// would create another lease for as long as a target can't be written.
	err = r.checkTargetsWritable(ctx, leaseCRD, targets)
	if err != nil {
		err = fmt.Errorf("a new lease is needed (%s), but isn't created, because %w: %w", reason, ErrTargetsUnavailable, err)
	}

	version := ""
	if err == nil {
		r.logger.Info("Replacing the lease", "reason", reason)
		version, err = r.replaceLease(ctx, restClient, leaseCRD)
	}

	// The lease in use stays the current one when the targets can't take a new one, so it
	// is renewed, unless Infisical has just refused that.
	if errors.Is(err, ErrTargetsUnavailable) && !renewalRefused {
		err = errors.Join(err, r.keepLeaseAlive(ctx, restClient, leaseCRD, now))
	}
	return version, err
}

// settleUnwrittenLease deals with a lease that is recorded as never written to a target,
// which a sync that failed or was interrupted leaves behind. Such a lease can't be in
// use, so it is revoked instead of left to expire. Unless a target does hold it: then the
// sync was interrupted after it wrote the target and before it recorded that, and the
// lease is recorded as written.
func (r *InfisicalDynamicSecretLeaseReconciler) settleUnwrittenLease(ctx context.Context, restClient *resty.Client, leaseCRD *v1beta1.InfisicalDynamicSecretLease, targets []*corev1.Secret) error {
	lease := leaseCRD.Status.Lease
	if lease == nil || lease.Written {
		return nil
	}

	for _, secret := range targets {
		if secret != nil && secret.Annotations[constants.LEASE_ID_ANNOTATION] == lease.ID {
			return r.saveStatus(ctx, leaseCRD, func(status *v1beta1.InfisicalDynamicSecretLeaseStatus) {
				status.Lease.Written = true
			})
		}
	}

	if err := r.RevokeLease(ctx, restClient, leaseCRD); err != nil {
		return fmt.Errorf("unable to revoke unused lease %s: %w", lease.ID, err)
	}
	return nil
}

// checkTargetsWritable returns an error when a target can't be written, without changing
// any target. It finds what stays wrong until someone fixes it, such as a namespace that
// doesn't exist or a missing permission, before a lease is created.
func (r *InfisicalDynamicSecretLeaseReconciler) checkTargetsWritable(ctx context.Context, leaseCRD *v1beta1.InfisicalDynamicSecretLease, targets []*corev1.Secret) error {
	claimed, err := r.targetsClaimedByOthers(ctx, leaseCRD)
	if err != nil {
		return err
	}

	var errs []error
	for i, target := range leaseCRD.Spec.Targets {
		name := targetName(target)
		if other, isClaimed := claimed[name]; isClaimed {
			errs = append(errs, fmt.Errorf("unable to write target %s: InfisicalDynamicSecretLease %s writes to it already", name, other))
			continue
		}
		if err := r.checkTargetWritable(ctx, leaseCRD, target, targets[i]); err != nil {
			errs = append(errs, fmt.Errorf("unable to write target %s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// targetsClaimedByOthers returns the targets that another InfisicalDynamicSecretLease
// writes to as well, with the name of that resource. Two resources that write one Secret
// would replace each other's lease forever, so the Secret belongs to the older resource.
func (r *InfisicalDynamicSecretLeaseReconciler) targetsClaimedByOthers(ctx context.Context, leaseCRD *v1beta1.InfisicalDynamicSecretLease) (map[types.NamespacedName]types.NamespacedName, error) {
	var leaseList v1beta1.InfisicalDynamicSecretLeaseList
	if err := r.Client.List(ctx, &leaseList); err != nil {
		return nil, fmt.Errorf("unable to list InfisicalDynamicSecretLeases: %w", err)
	}

	own := make(map[types.NamespacedName]bool, len(leaseCRD.Spec.Targets))
	for _, target := range leaseCRD.Spec.Targets {
		own[targetName(target)] = true
	}

	claimed := make(map[types.NamespacedName]types.NamespacedName)
	for i := range leaseList.Items {
		other := &leaseList.Items[i]
		if client.ObjectKeyFromObject(other) == client.ObjectKeyFromObject(leaseCRD) || !other.DeletionTimestamp.IsZero() || !isOlder(other, leaseCRD) {
			continue
		}
		// A resource with an invalid spec never writes its targets, so it can't claim them.
		// Otherwise a resource in another namespace could block a target it isn't allowed
		// to write when namespace isolation is on.
		if r.Validate(other) != nil {
			continue
		}
		for _, target := range other.Spec.Targets {
			if name := targetName(target); own[name] {
				claimed[name] = client.ObjectKeyFromObject(other)
			}
		}
	}
	return claimed, nil
}

// isOlder reports whether a was created before b. Resources created in the same second
// are ordered by namespace and name, so that exactly one of two is the older one.
func isOlder(a, b *v1beta1.InfisicalDynamicSecretLease) bool {
	if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.CreationTimestamp.Before(&b.CreationTimestamp)
	}
	return client.ObjectKeyFromObject(a).String() < client.ObjectKeyFromObject(b).String()
}

// checkTargetWritable asks the API server whether the target Secret can be created or
// updated, with a dry run that doesn't store anything. existing is nil when the target
// doesn't exist.
func (r *InfisicalDynamicSecretLeaseReconciler) checkTargetWritable(ctx context.Context, leaseCRD *v1beta1.InfisicalDynamicSecretLease, target v1beta1.LeaseTarget, existing *corev1.Secret) error {
	found := existing != nil
	if !found {
		existing = &corev1.Secret{}
	}

	// The metadata is the one a real write sets, because what the API server and its
	// admission policies accept can depend on it.
	labels, annotations := r.targetMetadata(leaseCRD, target, existing, existing.Annotations[constants.LEASE_ID_ANNOTATION], existing.Annotations[constants.SECRET_VERSION_ANNOTATION])

	if !found {
		secret, err := r.newTargetSecret(leaseCRD, target, labels, annotations, nil)
		if err != nil {
			return err
		}
		// Some Secret types need keys that only the credentials of a lease provide.
		secret.Type = corev1.SecretTypeOpaque
		if err := r.Client.Create(ctx, secret, client.DryRunAll); err != nil {
			return fmt.Errorf("failed to create secret: %w", err)
		}
		return nil
	}

	if ptr.Deref(existing.Immutable, false) {
		return errors.New("the secret is immutable")
	}
	existing.Labels = labels
	existing.Annotations = annotations
	if err := r.Client.Update(ctx, existing, client.DryRunAll); err != nil {
		return fmt.Errorf("failed to update secret: %w", err)
	}
	return nil
}

// keepLeaseAlive renews the current lease when it is due, while it can't be replaced
// because a target can't be read or written. The targets that hold it keep working
// credentials this way.
func (r *InfisicalDynamicSecretLeaseReconciler) keepLeaseAlive(ctx context.Context, restClient *resty.Client, leaseCRD *v1beta1.InfisicalDynamicSecretLease, now time.Time) error {
	lease := leaseCRD.Status.Lease
	if !leaseInUse(lease, now) || !renewalDue(lease, randomRenewalThresholdPercent(), now) {
		return nil
	}

	if err := r.renewLease(ctx, restClient, leaseCRD); err != nil {
		return fmt.Errorf("unable to renew lease %s, which is kept meanwhile: %w", lease.ID, err)
	}
	return nil
}

// replacementReason returns why the current lease has to be replaced by a new one, or
// an empty string when it can be kept.
func (r *InfisicalDynamicSecretLeaseReconciler) replacementReason(leaseCRD *v1beta1.InfisicalDynamicSecretLease, targets []*corev1.Secret, now time.Time) string {
	lease := leaseCRD.Status.Lease
	if lease == nil {
		return "no lease has been created yet"
	}
	if lease.DynamicSecret != leaseCRD.Spec.DynamicSecret {
		return "spec.dynamicSecret changed"
	}
	if reason := ageReplacementReason(lease, r.maxTTL(leaseCRD), now); reason != "" {
		return reason
	}

	// Infisical returns the credentials of a lease only when it is created and the
	// operator doesn't keep them, so a target that doesn't hold them can only be
	// written again from a new lease.
	for i, target := range leaseCRD.Spec.Targets {
		if reason := targetDriftReason(targets[i], lease.ID); reason != "" {
			return fmt.Sprintf("target %s %s", targetName(target), reason)
		}
	}

	return ""
}

// maxTTL returns the max TTL of the dynamic secret, or 0 when it has none.
func (r *InfisicalDynamicSecretLeaseReconciler) maxTTL(leaseCRD *v1beta1.InfisicalDynamicSecretLease) time.Duration {
	maxTTL, err := util.ConvertIntervalToDuration(&leaseCRD.Status.MaxTTL)
	if err != nil {
		// Not fatal: without it the lease is renewed until Infisical refuses, and is replaced then.
		r.logger.Info("Unable to parse the max TTL of the dynamic secret, ignoring it", "maxTTL", leaseCRD.Status.MaxTTL, "error", err.Error())
		return 0
	}
	return maxTTL
}

// renewLease extends the current lease and records its new expiry on the status.
func (r *InfisicalDynamicSecretLeaseReconciler) renewLease(ctx context.Context, restClient *resty.Client, leaseCRD *v1beta1.InfisicalDynamicSecretLease) error {
	lease := leaseCRD.Status.Lease

	location, err := r.dynamicSecretLocation(restClient, leaseCRD, lease.DynamicSecret)
	if err != nil {
		return err
	}

	renewed, err := api.RenewDynamicSecretLease(restClient, api.RenewDynamicSecretLeaseRequest{
		DynamicSecretLocation: location,
		LeaseID:               lease.ID,
		TTL:                   leaseCRD.Spec.LeaseOptions.TTL,
	})
	if err != nil {
		return err
	}

	r.logger.Info("Renewed the lease", "leaseId", lease.ID, "expiresAt", renewed.ExpireAt)

	// The context may have ended while Infisical renewed the lease. The new expiry is
	// still recorded, so the next reconcile doesn't take the lease for an expired one.
	return r.saveStatus(context.WithoutCancel(ctx), leaseCRD, func(status *v1beta1.InfisicalDynamicSecretLeaseStatus) {
		status.Lease.ExpiresAt = metav1.NewTime(renewed.ExpireAt)
		status.Lease.LastRenewedAt = ptr.To(metav1.Now())
	})
}

// replaceLease creates a new lease and writes its credentials to every target. The
// lease it replaces isn't revoked: it expires at its own TTL, so pods that haven't
// restarted yet keep working.
func (r *InfisicalDynamicSecretLeaseReconciler) replaceLease(ctx context.Context, restClient *resty.Client, leaseCRD *v1beta1.InfisicalDynamicSecretLease) (string, error) {
	previous := leaseCRD.Status.DeepCopy()

	credentials, err := r.createLease(ctx, restClient, leaseCRD)
	if err == nil {
		version := drift.DesiredState{Data: credentials}.Etag()

		// Whether a target accepts the credentials is only known now that they exist: a
		// Secret of the type kubernetes.io/tls, for example, rejects data without its
		// keys. Checked for every target before any of them is written, so a target
		// that can never be written doesn't leave the others on a lease that the next
		// retry replaces again, with one more lease left behind by every retry.
		if _, err = r.writeTargets(ctx, leaseCRD, credentials, version, true); err != nil {
			err = fmt.Errorf("lease %s isn't written to any target, because %w: %w", leaseCRD.Status.Lease.ID, ErrTargetsUnavailable, err)
		} else {
			var written int
			written, err = r.writeTargets(ctx, leaseCRD, credentials, version, false)
			if written > 0 {
				// The lease is kept even when some targets failed: the targets that were
				// written would otherwise hold revoked credentials. The next reconcile
				// replaces it.
				return version, err
			}
		}
	}

	return "", errors.Join(err, r.discardUnusedLease(ctx, restClient, leaseCRD, previous))
}

// discardUnusedLease revokes the lease replaceLease created when no target holds it, and
// makes the lease it was meant to replace the current one again. When the revocation
// fails, the new lease stays on the status as never written, so the next reconcile
// revokes it.
func (r *InfisicalDynamicSecretLeaseReconciler) discardUnusedLease(ctx context.Context, restClient *resty.Client, leaseCRD *v1beta1.InfisicalDynamicSecretLease, previous *v1beta1.InfisicalDynamicSecretLeaseStatus) error {
	lease := leaseCRD.Status.Lease
	if lease == nil || lease.Written {
		// Creating the lease failed, so there is nothing to discard.
		return nil
	}

	if err := r.RevokeLease(ctx, restClient, leaseCRD); err != nil {
		return fmt.Errorf("unable to revoke unused lease %s: %w", lease.ID, err)
	}

	return r.saveStatus(context.WithoutCancel(ctx), leaseCRD, func(status *v1beta1.InfisicalDynamicSecretLeaseStatus) {
		status.Lease = previous.Lease
		status.DynamicSecretID = previous.DynamicSecretID
		status.MaxTTL = previous.MaxTTL
	})
}

// createLease creates a lease of spec.dynamicSecret, records it on the status as not yet
// written to a target, and returns its credentials. The lease is recorded before
// anything else is done with it, so a reconcile that fails or is interrupted later
// can't lose track of it. It can return an error after the lease was created.
func (r *InfisicalDynamicSecretLeaseReconciler) createLease(ctx context.Context, restClient *resty.Client, leaseCRD *v1beta1.InfisicalDynamicSecretLease) (map[string][]byte, error) {
	dynamicSecret := leaseCRD.Spec.DynamicSecret

	location, err := r.dynamicSecretLocation(restClient, leaseCRD, dynamicSecret)
	if err != nil {
		return nil, fmt.Errorf("unable to create lease: %w", err)
	}

	var created api.CreateDynamicSecretLeaseResponse
	err = retryOnRateLimit(ctx, func() error {
		var err error
		created, err = api.CreateDynamicSecretLease(restClient, api.CreateDynamicSecretLeaseRequest{
			DynamicSecretLocation: location,
			DynamicSecretName:     dynamicSecret.Name,
			TTL:                   leaseCRD.Spec.LeaseOptions.TTL,
		})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("unable to create lease: %w", err)
	}

	r.logger.Info("Created a lease", "leaseId", created.Lease.ID, "expiresAt", created.Lease.ExpireAt)

	// The lease exists in Infisical now, so it is recorded even when ctx has ended.
	err = r.saveStatus(context.WithoutCancel(ctx), leaseCRD, func(status *v1beta1.InfisicalDynamicSecretLeaseStatus) {
		status.Lease = &v1beta1.DynamicSecretLeaseStatus{
			ID:                created.Lease.ID,
			Version:           created.Lease.Version,
			CreationTimestamp: metav1.NewTime(created.Lease.CreatedAt),
			ExpiresAt:         metav1.NewTime(created.Lease.ExpireAt),
			DynamicSecret:     dynamicSecret,
		}
		status.DynamicSecretID = created.DynamicSecret.ID
		status.MaxTTL = created.DynamicSecret.MaxTTL
	})
	if err != nil {
		return nil, err
	}

	return credentialsToSecretData(created.Data)
}

// RevokeLease revokes the lease on the status, so its credentials stop working, and
// removes it from the status. A lease that no longer exists in Infisical counts as revoked.
func (r *InfisicalDynamicSecretLeaseReconciler) RevokeLease(ctx context.Context, restClient *resty.Client, leaseCRD *v1beta1.InfisicalDynamicSecretLease) error {
	lease := leaseCRD.Status.Lease
	if lease == nil {
		return nil
	}

	// The lease is revoked where it was created, which isn't spec.dynamicSecret anymore
	// when the spec changed since.
	location, err := r.dynamicSecretLocation(restClient, leaseCRD, lease.DynamicSecret)
	if err != nil {
		return err
	}

	err = retryOnRateLimit(ctx, func() error {
		return api.RevokeDynamicSecretLease(restClient, api.RevokeDynamicSecretLeaseRequest{
			DynamicSecretLocation: location,
			LeaseID:               lease.ID,
		})
	})
	if err != nil && !errors.Is(err, api.ErrNotFound) {
		return err
	}

	r.logger.Info("Revoked the lease", "leaseId", lease.ID)

	return r.saveStatus(context.WithoutCancel(ctx), leaseCRD, func(status *v1beta1.InfisicalDynamicSecretLeaseStatus) {
		status.Lease = nil
	})
}

// dynamicSecretLocation returns where a dynamic secret is in Infisical. The lease API
// takes the slug of the project, so a project ID is resolved to its slug.
func (r *InfisicalDynamicSecretLeaseReconciler) dynamicSecretLocation(restClient *resty.Client, leaseCRD *v1beta1.InfisicalDynamicSecretLease, dynamicSecret v1beta1.DynamicSecretReference) (api.DynamicSecretLocation, error) {
	projectSlug, err := r.session.ResolveProjectSlug(restClient, leaseCRD.Spec.InfisicalAuthRef, dynamicSecret.ProjectId, dynamicSecret.ProjectSlug)
	if err != nil {
		return api.DynamicSecretLocation{}, fmt.Errorf("unable to resolve the project slug: %w", err)
	}

	return api.DynamicSecretLocation{
		ProjectSlug:     projectSlug,
		EnvironmentSlug: dynamicSecret.EnvironmentSlug,
		SecretPath:      dynamicSecret.SecretPath,
	}, nil
}

// saveStatus applies mutate to the status and persists that change right away. Other
// status changes made during the reconcile, such as conditions, are persisted at its end.
func (r *InfisicalDynamicSecretLeaseReconciler) saveStatus(ctx context.Context, leaseCRD *v1beta1.InfisicalDynamicSecretLease, mutate func(status *v1beta1.InfisicalDynamicSecretLeaseStatus)) error {
	original := leaseCRD.DeepCopy()
	mutate(&leaseCRD.Status)

	// A patch replaces the object it is given with the stored resource, which would drop
	// the status changes that aren't persisted yet, so a copy is patched. The resource
	// version is taken over, so later updates of the resource don't conflict.
	saved := leaseCRD.DeepCopy()
	if err := r.patchStatus(ctx, saved, original); err != nil {
		return err
	}
	leaseCRD.ResourceVersion = saved.ResourceVersion
	return nil
}

// writeTargets writes the credentials of the current lease to every target and returns
// how many targets were written. It carries on after a target fails, so that one target
// that can't be written doesn't keep the others on the lease that is being replaced.
// With dryRun, the API server only checks the writes and stores nothing.
func (r *InfisicalDynamicSecretLeaseReconciler) writeTargets(ctx context.Context, leaseCRD *v1beta1.InfisicalDynamicSecretLease, credentials map[string][]byte, version string, dryRun bool) (int, error) {
	var errs []error
	written := 0

	for _, target := range leaseCRD.Spec.Targets {
		if err := r.writeTarget(ctx, leaseCRD, target, credentials, version, dryRun); err != nil {
			errs = append(errs, fmt.Errorf("unable to write target %s: %w", targetName(target), err))
			continue
		}
		written++

		if !dryRun && !leaseCRD.Status.Lease.Written {
			// Recorded as soon as one target holds the lease. When it can't be saved now,
			// it is saved with the rest of the status at the end of the reconcile.
			err := r.saveStatus(context.WithoutCancel(ctx), leaseCRD, func(status *v1beta1.InfisicalDynamicSecretLeaseStatus) {
				status.Lease.Written = true
			})
			if err != nil {
				r.logger.Error(err, "Unable to record that the lease was written to a target", "leaseId", leaseCRD.Status.Lease.ID)
			}
		}
	}

	return written, errors.Join(errs...)
}

// writeTarget creates or updates a target Secret so it holds the credentials of the
// current lease. The target is read again, so the update can't conflict with a copy that
// was read before the lease was created.
func (r *InfisicalDynamicSecretLeaseReconciler) writeTarget(ctx context.Context, leaseCRD *v1beta1.InfisicalDynamicSecretLease, target v1beta1.LeaseTarget, credentials map[string][]byte, version string, dryRun bool) error {
	existing, found, err := r.getTarget(ctx, target)
	if err != nil {
		return err
	}

	var createOptions []client.CreateOption
	var updateOptions []client.UpdateOption
	if dryRun {
		createOptions = append(createOptions, client.DryRunAll)
		updateOptions = append(updateOptions, client.DryRunAll)
	}

	labels, annotations := r.targetMetadata(leaseCRD, target, existing, leaseCRD.Status.Lease.ID, version)

	if !found {
		secret, err := r.newTargetSecret(leaseCRD, target, labels, annotations, credentials)
		if err != nil {
			return err
		}

		if err := r.Client.Create(ctx, secret, createOptions...); err != nil {
			return fmt.Errorf("failed to create secret: %w", err)
		}
		return nil
	}

	existing.Labels = labels
	existing.Annotations = annotations
	existing.Data = credentials
	if err := r.Client.Update(ctx, existing, updateOptions...); err != nil {
		return fmt.Errorf("failed to update secret: %w", err)
	}
	return nil
}

// targetMetadata returns the labels and annotations of a target that holds the given
// lease and version of its credentials. When the target doesn't exist yet, existing is
// zero-valued, so this merges against nil metadata exactly as a freshly created target should.
func (r *InfisicalDynamicSecretLeaseReconciler) targetMetadata(leaseCRD *v1beta1.InfisicalDynamicSecretLease, target v1beta1.LeaseTarget, existing *corev1.Secret, leaseID, version string) (labels, annotations map[string]string) {
	labels, annotations = kubetarget.ComputeMetadata(leaseCRD, target.Metadata, existing.Annotations, existing.Labels)
	annotations[constants.SECRET_VERSION_ANNOTATION] = version
	annotations[constants.LEASE_ID_ANNOTATION] = leaseID
	return labels, annotations
}

// newTargetSecret returns the Secret to create for a target that doesn't exist yet.
func (r *InfisicalDynamicSecretLeaseReconciler) newTargetSecret(leaseCRD *v1beta1.InfisicalDynamicSecretLease, target v1beta1.LeaseTarget, labels, annotations map[string]string, data map[string][]byte) (*corev1.Secret, error) {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        target.Name,
			Namespace:   target.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Type: target.SecretType,
		Data: data,
	}

	if target.CreationPolicy == v1beta1.CreationPolicyOwner {
		if err := ctrl.SetControllerReference(leaseCRD, secret, r.Scheme); err != nil {
			return nil, fmt.Errorf("failed to set owner reference: %w", err)
		}
	}
	return secret, nil
}

// syncTargetMetadata updates the labels and annotations of the targets when the ones
// they should have changed, without touching their data, and returns the version of the
// credentials the targets hold. It is only called when every target holds the current lease.
func (r *InfisicalDynamicSecretLeaseReconciler) syncTargetMetadata(ctx context.Context, leaseCRD *v1beta1.InfisicalDynamicSecretLease, targets []*corev1.Secret) (string, error) {
	version := ""

	for i, target := range leaseCRD.Spec.Targets {
		existing := targets[i]
		version = existing.Annotations[constants.SECRET_VERSION_ANNOTATION]

		labels, annotations := r.targetMetadata(leaseCRD, target, existing, existing.Annotations[constants.LEASE_ID_ANNOTATION], version)
		if maps.Equal(existing.Labels, labels) && maps.Equal(existing.Annotations, annotations) {
			continue
		}

		existing.Labels = labels
		existing.Annotations = annotations
		if err := r.Client.Update(ctx, existing); err != nil {
			return "", fmt.Errorf("failed to update the metadata of target %s: %w", targetName(target), err)
		}
	}

	return version, nil
}

// targetDriftReason returns why a target doesn't hold the credentials of the lease, or
// an empty string when it does. secret is nil when the target doesn't exist. The annotations the operator sets on a target tell: one
// names the lease the target was written from, the other is the etag of the data that
// was written, as on the targets of an InfisicalStaticSecret.
func targetDriftReason(secret *corev1.Secret, leaseID string) string {
	switch {
	case secret == nil:
		return "is missing"
	case secret.Annotations[constants.LEASE_ID_ANNOTATION] != leaseID:
		return "doesn't hold the current lease"
	case secret.Annotations[constants.SECRET_VERSION_ANNOTATION] != (drift.DesiredState{Data: secret.Data}).Etag():
		return "was edited outside the operator"
	default:
		return ""
	}
}

// getTargets reads every target Secret, in the order of spec.targets. A target that
// doesn't exist is nil.
func (r *InfisicalDynamicSecretLeaseReconciler) getTargets(ctx context.Context, leaseCRD *v1beta1.InfisicalDynamicSecretLease) ([]*corev1.Secret, error) {
	targets := make([]*corev1.Secret, len(leaseCRD.Spec.Targets))
	for i, target := range leaseCRD.Spec.Targets {
		secret, found, err := r.getTarget(ctx, target)
		if err != nil {
			return nil, err
		}
		if found {
			targets[i] = secret
		}
	}
	return targets, nil
}

// getTarget reads a target Secret. When the Secret doesn't exist, it returns a
// zero-valued Secret and false.
func (r *InfisicalDynamicSecretLeaseReconciler) getTarget(ctx context.Context, target v1beta1.LeaseTarget) (*corev1.Secret, bool, error) {
	name := targetName(target)

	secret := &corev1.Secret{}
	err := r.targetReader.Get(ctx, name, secret)
	if err == nil {
		return secret, true, nil
	}
	if k8Errors.IsNotFound(err) {
		return secret, false, nil
	}
	if util.IsNamespaceScopedError(err, r.IsNamespaceScoped) {
		return nil, false, model.NewNamespaceScopedError(err, fmt.Sprintf("Secret %s", name))
	}
	return nil, false, fmt.Errorf("failed to get target %s: %w", name, err)
}

// ReloadWorkloads redeploys the workloads that opted into auto-reload and consume a
// target but don't run on the given version of its credentials yet. It returns how many
// workloads consume the targets, like InfisicalStaticSecret reports them.
//
// It runs on every reconcile and not only after a new lease was written, so a redeploy
// that failed, or was skipped because a target couldn't be written, still happens later.
func (r *InfisicalDynamicSecretLeaseReconciler) ReloadWorkloads(ctx context.Context, leaseCRD *v1beta1.InfisicalDynamicSecretLease, version string) (int, error) {
	if version == "" {
		return 0, nil
	}

	var errs []error
	totalAffected := 0

	for _, target := range leaseCRD.Spec.Targets {
		ref := kubetarget.Ref{Kind: v1beta1.SecretTargetKindSecret, Namespace: target.Namespace, Name: target.Name}

		affected, _, err := kubetarget.PropagateToWorkloads(ctx, r.Client, ref, version)
		totalAffected += affected
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to reconcile dependent resources of target %s: %w", targetName(target), err))
		}
	}

	return totalAffected, errors.Join(errs...)
}

func targetName(target v1beta1.LeaseTarget) types.NamespacedName {
	return types.NamespacedName{Namespace: target.Namespace, Name: target.Name}
}

// credentialsToSecretData converts the credentials of a lease to the data of a Secret.
// Values that aren't strings, such as a port number, are written as JSON.
func credentialsToSecretData(credentials map[string]any) (map[string][]byte, error) {
	data := make(map[string][]byte, len(credentials))
	for key, value := range credentials {
		if text, ok := value.(string); ok {
			data[key] = []byte(text)
			continue
		}

		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("unable to convert the value of %q in the lease credentials: %w", key, err)
		}
		data[key] = encoded
	}
	return data, nil
}

// retryOnRateLimit calls fn again when Infisical rate limits it, after the delay
// Infisical asks for. Rescheduling the reconcile isn't enough for these calls: a lease
// that was just created has to be revoked in the same reconcile when it can't be used.
func retryOnRateLimit(ctx context.Context, fn func() error) error {
	for retry := 0; ; retry++ {
		err := fn()

		var rateLimitErr *api.TooManyRequestsError
		if !errors.As(err, &rateLimitErr) || retry == rateLimitRetries {
			return err
		}

		wait := time.Duration(rateLimitErr.RetryAfter) * time.Second
		if wait > maxRateLimitWait {
			return err
		}
		wait += time.Duration(rand.Int64N(int64(rateLimitRetryJitter)))

		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
	}
}
