package infisicaldynamicsecretlease

import (
	"math/rand/v2"
	"time"

	"github.com/Infisical/infisical/k8-operator/api/v1beta1"
)

// These thresholds are the ones InfisicalDynamicSecret (v1alpha1) uses.
const (
	// A lease is renewed once less than a random 20% to 30% of its lifetime remains.
	// The randomness spreads out the renewals of leases that were created together.
	minRenewalThresholdPercent = 20
	maxRenewalThresholdPercent = 30
	// minRenewalWindow renews a lease this close to its expiry whatever its lifetime.
	minRenewalWindow = 30 * time.Second

	// A lease is replaced once less than 40% of the max TTL remains until the lease
	// reaches it, because Infisical refuses to renew a lease beyond its max TTL.
	maxTTLReplacementThresholdPercent = 40

	// A lease is checked again after 40% of the time it has left, within these bounds.
	nextCheckPercent = 40
	minNextCheck     = 5 * time.Second
	maxNextCheck     = 5 * time.Minute
)

// ageReplacementReason returns why the lease is too old to keep, or an empty string
// when it can be kept. A maxTTL of 0 means the dynamic secret has no max TTL.
func ageReplacementReason(lease *v1beta1.DynamicSecretLeaseStatus, maxTTL time.Duration, now time.Time) string {
	if !now.Before(lease.ExpiresAt.Time) {
		return "the lease has expired"
	}

	if maxTTL > 0 {
		untilMaxTTL := lease.CreationTimestamp.Add(maxTTL).Sub(now)
		if untilMaxTTL <= maxTTL*maxTTLReplacementThresholdPercent/100 {
			return "the lease is close to its max TTL"
		}
	}

	return ""
}

// renewalDue reports whether the lease is close enough to its expiry to be renewed. The
// lifetime that thresholdPercent applies to runs from the last time the lease was
// extended, by its creation or its last renewal, to its expiry.
func renewalDue(lease *v1beta1.DynamicSecretLeaseStatus, thresholdPercent int, now time.Time) bool {
	lastExtendedAt := lease.CreationTimestamp.Time
	if lease.LastRenewedAt != nil {
		lastExtendedAt = lease.LastRenewedAt.Time
	}

	lifetime := lease.ExpiresAt.Sub(lastExtendedAt)
	threshold := max(lifetime*time.Duration(thresholdPercent)/100, minRenewalWindow)

	return lease.ExpiresAt.Sub(now) < threshold
}

func randomRenewalThresholdPercent() int {
	return minRenewalThresholdPercent + rand.IntN(maxRenewalThresholdPercent-minRenewalThresholdPercent+1)
}

// nextCheck returns how long to wait before the lease is checked again.
func nextCheck(lease *v1beta1.DynamicSecretLeaseStatus, now time.Time) time.Duration {
	if lease == nil {
		return minNextCheck
	}

	untilExpiry := lease.ExpiresAt.Sub(now)
	return min(max(untilExpiry*nextCheckPercent/100, minNextCheck), maxNextCheck)
}

// leaseInUse reports whether targets hold the lease and its credentials still work.
func leaseInUse(lease *v1beta1.DynamicSecretLeaseStatus, now time.Time) bool {
	return lease != nil && lease.Written && now.Before(lease.ExpiresAt.Time)
}
