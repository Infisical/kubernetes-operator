package infisicaldynamicsecretlease

import (
	"context"
	"errors"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Infisical/infisical/k8-operator/api/v1beta1"
	"github.com/Infisical/infisical/k8-operator/internal/api"
)

var now = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// leaseWith returns a lease created the given time ago that expires in the given time.
func leaseWith(age, untilExpiry time.Duration) *v1beta1.DynamicSecretLeaseStatus {
	return &v1beta1.DynamicSecretLeaseStatus{
		CreationTimestamp: metav1.NewTime(now.Add(-age)),
		ExpiresAt:         metav1.NewTime(now.Add(untilExpiry)),
	}
}

var _ = Describe("ageReplacementReason", func() {
	DescribeTable("decides whether a lease is too old to keep",
		func(lease *v1beta1.DynamicSecretLeaseStatus, maxTTL time.Duration, expected string) {
			Expect(ageReplacementReason(lease, maxTTL, now)).To(Equal(expected))
		},
		Entry("a fresh lease", leaseWith(time.Minute, 59*time.Minute), time.Duration(0), ""),
		Entry("a lease about to expire is renewed, not replaced", leaseWith(59*time.Minute, time.Minute), time.Duration(0), ""),
		Entry("a lease at its expiry", leaseWith(time.Hour, 0), time.Duration(0), "the lease has expired"),
		Entry("an expired lease", leaseWith(2*time.Hour, -time.Hour), time.Duration(0), "the lease has expired"),
		Entry("more than 40% of the max TTL left", leaseWith(5*time.Hour, time.Hour), 10*time.Hour, ""),
		Entry("exactly 40% of the max TTL left", leaseWith(6*time.Hour, time.Hour), 10*time.Hour, "the lease is close to its max TTL"),
		Entry("less than 40% of the max TTL left", leaseWith(9*time.Hour, time.Hour), 10*time.Hour, "the lease is close to its max TTL"),
		Entry("past the max TTL", leaseWith(11*time.Hour, time.Hour), 10*time.Hour, "the lease is close to its max TTL"),
		Entry("an old lease of a dynamic secret without a max TTL", leaseWith(1000*time.Hour, time.Hour), time.Duration(0), ""),
	)
})

var _ = Describe("renewalDue", func() {
	DescribeTable("decides whether a lease is close enough to its expiry",
		func(lease *v1beta1.DynamicSecretLeaseStatus, thresholdPercent int, expected bool) {
			Expect(renewalDue(lease, thresholdPercent, now)).To(Equal(expected))
		},
		Entry("a fresh lease", leaseWith(0, time.Hour), 20, false),
		Entry("just over the threshold left", leaseWith(47*time.Minute, 13*time.Minute), 20, false),
		Entry("just under the threshold left", leaseWith(49*time.Minute, 11*time.Minute), 20, true),
		Entry("a higher threshold renews earlier", leaseWith(47*time.Minute, 13*time.Minute), 30, true),
		Entry("a short lease with less than 30 seconds left", leaseWith(35*time.Second, 25*time.Second), 20, true),
		Entry("a short lease with more than 30 seconds left", leaseWith(25*time.Second, 35*time.Second), 20, false),
	)

	It("measures the lifetime from the last renewal, so renewals don't become more frequent as the lease ages", func() {
		// Created ten hours ago and renewed 30 minutes ago for another hour.
		lease := leaseWith(10*time.Hour, 30*time.Minute)
		lease.LastRenewedAt = &metav1.Time{Time: now.Add(-30 * time.Minute)}

		Expect(renewalDue(lease, 30, now)).To(BeFalse())

		lease.LastRenewedAt = nil
		Expect(renewalDue(lease, 30, now)).To(BeTrue())
	})

	It("picks a threshold between 20% and 30%", func() {
		for range 200 {
			Expect(randomRenewalThresholdPercent()).To(And(BeNumerically(">=", 20), BeNumerically("<=", 30)))
		}
	})
})

var _ = Describe("nextCheck", func() {
	DescribeTable("returns 40% of the time the lease has left, between 5 seconds and 5 minutes",
		func(untilExpiry, expected time.Duration) {
			Expect(nextCheck(leaseWith(time.Minute, untilExpiry), now)).To(Equal(expected))
		},
		Entry("a long lease", time.Hour, 5*time.Minute),
		Entry("ten minutes left", 10*time.Minute, 4*time.Minute),
		Entry("one minute left", time.Minute, 24*time.Second),
		Entry("ten seconds left", 10*time.Second, 5*time.Second),
		Entry("an expired lease", -time.Minute, 5*time.Second),
	)

	It("returns the minimum when there is no lease", func() {
		Expect(nextCheck(nil, now)).To(Equal(5 * time.Second))
	})
})

var _ = Describe("credentialsToSecretData", func() {
	It("writes strings as they are and other values as JSON", func() {
		data, err := credentialsToSecretData(map[string]any{
			"DB_USERNAME": "user",
			"DB_PORT":     float64(5432),
			"DB_SSL":      true,
			"DB_HOSTS":    []any{"a", "b"},
		})

		Expect(err).NotTo(HaveOccurred())
		Expect(data).To(Equal(map[string][]byte{
			"DB_USERNAME": []byte("user"),
			"DB_PORT":     []byte("5432"),
			"DB_SSL":      []byte("true"),
			"DB_HOSTS":    []byte(`["a","b"]`),
		}))
	})
})

var _ = Describe("retryOnRateLimit", func() {
	rateLimited := func(retryAfter int) error { return &api.TooManyRequestsError{RetryAfter: retryAfter} }

	It("doesn't retry a success or another error", func() {
		calls := 0
		Expect(retryOnRateLimit(context.Background(), func() error { calls++; return nil })).To(Succeed())
		Expect(calls).To(Equal(1))

		failure := errors.New("boom")
		Expect(retryOnRateLimit(context.Background(), func() error { calls++; return failure })).To(MatchError(failure))
		Expect(calls).To(Equal(2))
	})

	It("gives up after the allowed number of retries", func() {
		calls := 0
		err := retryOnRateLimit(context.Background(), func() error { calls++; return rateLimited(0) })

		var rateLimitErr *api.TooManyRequestsError
		Expect(errors.As(err, &rateLimitErr)).To(BeTrue())
		Expect(calls).To(Equal(1 + rateLimitRetries))
	})

	It("doesn't wait for a delay longer than the maximum", func() {
		calls := 0
		start := time.Now()
		err := retryOnRateLimit(context.Background(), func() error { calls++; return rateLimited(60) })

		Expect(err).To(HaveOccurred())
		Expect(calls).To(Equal(1))
		Expect(time.Since(start)).To(BeNumerically("<", time.Second))
	})

	It("stops waiting when the context ends", func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		calls := 0
		err := retryOnRateLimit(ctx, func() error { calls++; return rateLimited(20) })

		Expect(err).To(HaveOccurred())
		Expect(calls).To(Equal(1))
	})
})
