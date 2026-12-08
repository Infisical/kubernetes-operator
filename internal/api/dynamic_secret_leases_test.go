package api_test

import (
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/Infisical/infisical/k8-operator/internal/api"
	"github.com/Infisical/infisical/k8-operator/internal/testutil/fakeinfisical"
)

var leaseLocation = api.DynamicSecretLocation{ProjectSlug: "my-project", EnvironmentSlug: environment, SecretPath: "/databases"}

func addDynamicSecret(server *fakeinfisical.Server, maxTTL time.Duration) {
	server.AddDynamicSecret(fakeinfisical.DynamicSecret{
		ProjectSlug: leaseLocation.ProjectSlug,
		Environment: leaseLocation.EnvironmentSlug,
		SecretPath:  leaseLocation.SecretPath,
		Name:        "postgres",
		MaxTTL:      maxTTL,
	})
}

var _ = Describe("CreateDynamicSecretLease", func() {
	It("returns the lease, its dynamic secret and its credentials", func() {
		server, client := newFakeInfisical()
		addDynamicSecret(server, 24*time.Hour)

		created, err := api.CreateDynamicSecretLease(client, api.CreateDynamicSecretLeaseRequest{
			DynamicSecretLocation: leaseLocation,
			DynamicSecretName:     "postgres",
			TTL:                   "30m",
		})

		Expect(err).NotTo(HaveOccurred())
		Expect(created.Lease.ID).NotTo(BeEmpty())
		Expect(created.Lease.Version).To(BeEquivalentTo(1))
		Expect(created.Lease.ExpireAt.Sub(created.Lease.CreatedAt)).To(Equal(30 * time.Minute))
		Expect(created.DynamicSecret.ID).NotTo(BeEmpty())
		Expect(created.DynamicSecret.MaxTTL).To(Equal("24h"))
		Expect(created.Data).To(HaveKey("DB_USERNAME"))
		Expect(created.Data).To(HaveKey("DB_PASSWORD"))
	})

	It("uses the default TTL of the dynamic secret when none is given", func() {
		server, client := newFakeInfisical()
		addDynamicSecret(server, 0)

		created, err := api.CreateDynamicSecretLease(client, api.CreateDynamicSecretLeaseRequest{DynamicSecretLocation: leaseLocation, DynamicSecretName: "postgres"})

		Expect(err).NotTo(HaveOccurred())
		Expect(created.Lease.ExpireAt.Sub(created.Lease.CreatedAt)).To(Equal(time.Hour))
		Expect(created.DynamicSecret.MaxTTL).To(BeEmpty())
	})

	It("fails when the dynamic secret doesn't exist", func() {
		_, client := newFakeInfisical()

		_, err := api.CreateDynamicSecretLease(client, api.CreateDynamicSecretLeaseRequest{DynamicSecretLocation: leaseLocation, DynamicSecretName: "missing"})

		Expect(err).To(MatchError(api.ErrNotFound))
	})

	It("reports a rate limit with its Retry-After delay", func() {
		client := respondWith(http.StatusTooManyRequests, map[string]string{"Retry-After": "7"}, `{}`)

		_, err := api.CreateDynamicSecretLease(client, api.CreateDynamicSecretLeaseRequest{DynamicSecretLocation: leaseLocation, DynamicSecretName: "postgres"})

		var rateLimitErr *api.TooManyRequestsError
		Expect(err).To(BeAssignableToTypeOf(rateLimitErr))
		Expect(err.(*api.TooManyRequestsError).RetryAfter).To(Equal(7))
	})
})

var _ = Describe("RenewDynamicSecretLease", func() {
	createLease := func(server *fakeinfisical.Server, maxTTL time.Duration) (api.DynamicSecretLease, func() (api.DynamicSecretLease, error)) {
		addDynamicSecret(server, maxTTL)
		client := newClient(server)

		created, err := api.CreateDynamicSecretLease(client, api.CreateDynamicSecretLeaseRequest{DynamicSecretLocation: leaseLocation, DynamicSecretName: "postgres"})
		Expect(err).NotTo(HaveOccurred())

		return created.Lease, func() (api.DynamicSecretLease, error) {
			return api.RenewDynamicSecretLease(client, api.RenewDynamicSecretLeaseRequest{DynamicSecretLocation: leaseLocation, LeaseID: created.Lease.ID})
		}
	}

	It("extends the lease", func() {
		server, _ := newFakeInfisical()
		lease, renew := createLease(server, 0)

		renewed, err := renew()

		Expect(err).NotTo(HaveOccurred())
		Expect(renewed.ID).To(Equal(lease.ID))
		Expect(renewed.ExpireAt).To(BeTemporally("==", lease.ExpireAt.Add(time.Hour)))
	})

	It("reports a lease that would exceed its max TTL as not renewable", func() {
		server, _ := newFakeInfisical()
		_, renew := createLease(server, 90*time.Minute)

		_, err := renew()

		Expect(err).To(MatchError(api.ErrLeaseNotRenewable))
		Expect(err).To(MatchError(api.ErrBadRequest))
	})

	It("reports a lease that no longer exists as not renewable", func() {
		server, _ := newFakeInfisical()
		lease, renew := createLease(server, 0)
		server.ExpireLease(lease.ID)

		_, err := renew()

		Expect(err).To(MatchError(api.ErrLeaseNotRenewable))
		Expect(err).To(MatchError(api.ErrNotFound))
	})

	DescribeTable("doesn't report other failures as not renewable",
		func(status int, headers map[string]string) {
			client := respondWith(status, headers, `{}`)

			_, err := api.RenewDynamicSecretLease(client, api.RenewDynamicSecretLeaseRequest{DynamicSecretLocation: leaseLocation, LeaseID: "lease-1"})

			Expect(err).To(HaveOccurred())
			Expect(err).NotTo(MatchError(api.ErrLeaseNotRenewable))
		},
		Entry("401", http.StatusUnauthorized, nil),
		Entry("403", http.StatusForbidden, nil),
		Entry("429", http.StatusTooManyRequests, map[string]string{"Retry-After": "7"}),
		Entry("500", http.StatusInternalServerError, nil),
	)
})

var _ = Describe("RevokeDynamicSecretLease", func() {
	It("revokes the lease", func() {
		server, client := newFakeInfisical()
		addDynamicSecret(server, 0)
		created, err := api.CreateDynamicSecretLease(client, api.CreateDynamicSecretLeaseRequest{DynamicSecretLocation: leaseLocation, DynamicSecretName: "postgres"})
		Expect(err).NotTo(HaveOccurred())

		err = api.RevokeDynamicSecretLease(client, api.RevokeDynamicSecretLeaseRequest{DynamicSecretLocation: leaseLocation, LeaseID: created.Lease.ID})

		Expect(err).NotTo(HaveOccurred())
		Expect(server.LeaseExists(created.Lease.ID)).To(BeFalse())
	})

	It("reports a lease that no longer exists as not found", func() {
		_, client := newFakeInfisical()

		err := api.RevokeDynamicSecretLease(client, api.RevokeDynamicSecretLeaseRequest{DynamicSecretLocation: leaseLocation, LeaseID: "lease-1"})

		Expect(err).To(MatchError(api.ErrNotFound))
	})
})
