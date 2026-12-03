package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/go-resty/resty/v2"
)

// ErrLeaseNotRenewable is returned when Infisical refuses to renew a lease for good:
// the lease no longer exists, or renewing it would exceed the max TTL of its dynamic
// secret. The lease has to be replaced by a new one.
var ErrLeaseNotRenewable = errors.New("lease cannot be renewed")

// DynamicSecretLocation identifies the folder of a dynamic secret. The lease API takes
// the slug of the project, not its ID.
type DynamicSecretLocation struct {
	ProjectSlug     string `json:"projectSlug"`
	EnvironmentSlug string `json:"environmentSlug"`
	SecretPath      string `json:"path"`
}

type DynamicSecretLease struct {
	ID        string    `json:"id"`
	Version   int64     `json:"version"`
	ExpireAt  time.Time `json:"expireAt"`
	CreatedAt time.Time `json:"createdAt"`
}

type DynamicSecret struct {
	ID string `json:"id"`
	// MaxTTL is empty when the dynamic secret has no max TTL.
	MaxTTL string `json:"maxTTL"`
}

type CreateDynamicSecretLeaseRequest struct {
	DynamicSecretLocation
	DynamicSecretName string `json:"dynamicSecretName"`
	// TTL is optional. Infisical uses the default TTL of the dynamic secret when it is empty.
	TTL string `json:"ttl,omitempty"`
}

type CreateDynamicSecretLeaseResponse struct {
	Lease         DynamicSecretLease `json:"lease"`
	DynamicSecret DynamicSecret      `json:"dynamicSecret"`
	// Data holds the credentials of the lease. Infisical returns them only here, when
	// the lease is created.
	Data map[string]any `json:"data"`
}

// CreateDynamicSecretLease creates a lease of a dynamic secret and returns it with its credentials.
func CreateDynamicSecretLease(httpClient *resty.Client, request CreateDynamicSecretLeaseRequest) (CreateDynamicSecretLeaseResponse, error) {
	var result CreateDynamicSecretLeaseResponse
	response, err := httpClient.
		R().
		SetBody(request).
		SetResult(&result).
		Post("/api/v1/dynamic-secrets/leases")
	if err != nil {
		return CreateDynamicSecretLeaseResponse{}, fmt.Errorf("failed to create dynamic secret lease: %w", err)
	}

	if err := checkResponse(response, "create dynamic secret lease"); err != nil {
		return CreateDynamicSecretLeaseResponse{}, err
	}

	return result, nil
}

type RenewDynamicSecretLeaseRequest struct {
	DynamicSecretLocation
	LeaseID string `json:"-"`
	// TTL is optional. Infisical uses the default TTL of the dynamic secret when it is empty.
	TTL string `json:"ttl,omitempty"`
}

// RenewDynamicSecretLease extends a lease and returns it with its new expiry. It returns
// an error wrapping ErrLeaseNotRenewable when the lease has to be replaced instead.
func RenewDynamicSecretLease(httpClient *resty.Client, request RenewDynamicSecretLeaseRequest) (DynamicSecretLease, error) {
	var result struct {
		Lease DynamicSecretLease `json:"lease"`
	}
	response, err := httpClient.
		R().
		SetBody(request).
		SetResult(&result).
		Post(fmt.Sprintf("/api/v1/dynamic-secrets/leases/%s/renew", url.PathEscape(request.LeaseID)))
	if err != nil {
		return DynamicSecretLease{}, fmt.Errorf("failed to renew dynamic secret lease: %w", err)
	}

	if err := checkResponse(response, "renew dynamic secret lease"); err != nil {
		// Infisical answers 404 when the lease is gone, which includes a lease it already
		// revoked at its expiry, and 400 when the renewal would exceed the max TTL. It has
		// no error code to tell these apart from other bad requests, and matching on the
		// message would break when it is reworded. A lease that can't be renewed for
		// another reason is about to expire anyway, so replacing it is the safe answer.
		var apiErr *Error
		if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusNotFound || apiErr.StatusCode == http.StatusBadRequest) {
			return DynamicSecretLease{}, fmt.Errorf("%w: %w", ErrLeaseNotRenewable, err)
		}
		return DynamicSecretLease{}, err
	}

	return result.Lease, nil
}

type RevokeDynamicSecretLeaseRequest struct {
	DynamicSecretLocation
	LeaseID string `json:"-"`
}

// RevokeDynamicSecretLease revokes a lease, so its credentials stop working. It returns
// an error wrapping ErrNotFound when the lease doesn't exist anymore.
func RevokeDynamicSecretLease(httpClient *resty.Client, request RevokeDynamicSecretLeaseRequest) error {
	response, err := httpClient.
		R().
		SetBody(request).
		Delete(fmt.Sprintf("/api/v1/dynamic-secrets/leases/%s", url.PathEscape(request.LeaseID)))
	if err != nil {
		return fmt.Errorf("failed to revoke dynamic secret lease: %w", err)
	}

	return checkResponse(response, "revoke dynamic secret lease")
}
