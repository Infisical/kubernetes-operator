package fakeinfisical

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// DynamicSecret configures a dynamic secret of the fake server.
type DynamicSecret struct {
	ProjectSlug string
	Environment string
	SecretPath  string
	Name        string
	// DefaultTTL is the TTL of leases created or renewed without one. It defaults to one hour.
	DefaultTTL time.Duration
	// MaxTTL is the longest a lease can live, counted from its creation. Zero means no max TTL.
	MaxTTL time.Duration
}

// Lease is a dynamic secret lease held by the fake server.
type Lease struct {
	ID                string
	DynamicSecretName string
	CreatedAt         time.Time
	ExpireAt          time.Time
	// Credentials are what the lease returned when it was created.
	Credentials map[string]any
}

type storedDynamicSecret struct {
	DynamicSecret
	id string
}

type storedLease struct {
	Lease
	folder string
}

type rateLimit struct {
	request    string
	remaining  int
	retryAfter int
}

// AddDynamicSecret creates a dynamic secret that leases can be created from.
func (s *Server) AddDynamicSecret(dynamicSecret DynamicSecret) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if dynamicSecret.DefaultTTL == 0 {
		dynamicSecret.DefaultTTL = time.Hour
	}
	dynamicSecret.SecretPath = cleanPath(dynamicSecret.SecretPath)

	s.nextID++
	key := dynamicSecretKey(dynamicSecret.ProjectSlug, dynamicSecret.Environment, dynamicSecret.SecretPath, dynamicSecret.Name)
	s.dynamicSecrets[key] = &storedDynamicSecret{DynamicSecret: dynamicSecret, id: fmt.Sprintf("dynamic-secret-%d", s.nextID)}
}

// Leases returns the leases that exist, oldest first. Revoked and expired leases don't exist anymore.
func (s *Server) Leases() []Lease {
	s.mu.Lock()
	defer s.mu.Unlock()

	leases := make([]Lease, 0, len(s.leases))
	for _, lease := range s.leases {
		leases = append(leases, lease.Lease)
	}
	sort.Slice(leases, func(i, j int) bool { return leaseNumber(leases[i].ID) < leaseNumber(leases[j].ID) })
	return leases
}

// LeaseExists reports whether the lease exists, which it no longer does once it is revoked or expired.
func (s *Server) LeaseExists(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, found := s.leases[id]
	return found
}

// ExpireLease removes a lease, as Infisical does when it revokes a lease at its expiry.
func (s *Server) ExpireLease(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.leases, id)
}

// RateLimit makes the next given number of requests that start with "METHOD /path" fail
// with a rate-limit error that asks to retry after the given number of seconds.
func (s *Server) RateLimit(request string, times, retryAfterSeconds int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rateLimits = append(s.rateLimits, &rateLimit{request: request, remaining: times, retryAfter: retryAfterSeconds})
}

// takeRateLimitLocked reports whether the request has to be rate limited, and how long
// the client is asked to wait.
func (s *Server) takeRateLimitLocked(request string) (int, bool) {
	for _, limit := range s.rateLimits {
		if strings.HasPrefix(request, limit.request) && limit.remaining > 0 {
			limit.remaining--
			return limit.retryAfter, true
		}
	}
	return 0, false
}

type leaseLocationBody struct {
	ProjectSlug     string `json:"projectSlug"`
	EnvironmentSlug string `json:"environmentSlug"`
	Path            string `json:"path"`
}

func (b leaseLocationBody) folder() string {
	return b.ProjectSlug + "/" + b.EnvironmentSlug + ":" + cleanPath(b.Path)
}

func (s *Server) createLease(w http.ResponseWriter, r *http.Request) {
	var body struct {
		leaseLocationBody
		DynamicSecretName string `json:"dynamicSecretName"`
		TTL               string `json:"ttl"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.DynamicSecretName == "" {
		writeError(w, http.StatusBadRequest, "invalid lease request")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	dynamicSecret, found := s.dynamicSecrets[dynamicSecretKey(body.ProjectSlug, body.EnvironmentSlug, body.Path, body.DynamicSecretName)]
	if !found {
		writeError(w, http.StatusNotFound, fmt.Sprintf("Dynamic secret with name '%s' in folder with path '%s' not found", body.DynamicSecretName, cleanPath(body.Path)))
		return
	}

	ttl, ok := leaseTTL(w, body.TTL, dynamicSecret)
	if !ok {
		return
	}
	if dynamicSecret.MaxTTL > 0 && ttl > dynamicSecret.MaxTTL {
		writeError(w, http.StatusBadRequest, "TTL cannot be larger than max TTL")
		return
	}

	s.nextID++
	now := time.Now().UTC()
	lease := &storedLease{
		Lease: Lease{
			ID:                fmt.Sprintf("lease-%d", s.nextID),
			DynamicSecretName: dynamicSecret.Name,
			CreatedAt:         now,
			ExpireAt:          now.Add(ttl),
			Credentials: map[string]any{
				"DB_USERNAME": fmt.Sprintf("user-%d", s.nextID),
				"DB_PASSWORD": fmt.Sprintf("password-%d", s.nextID),
			},
		},
		folder: body.folder(),
	}
	s.leases[lease.ID] = lease

	writeJSON(w, http.StatusOK, map[string]any{
		"lease":         leaseJSON(lease),
		"dynamicSecret": map[string]any{"id": dynamicSecret.id, "name": dynamicSecret.Name, "maxTTL": formatTTL(dynamicSecret.MaxTTL)},
		"data":          lease.Credentials,
	})
}

func (s *Server) renewLease(w http.ResponseWriter, r *http.Request) {
	var body struct {
		leaseLocationBody
		TTL string `json:"ttl"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid renew request")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	lease, dynamicSecret, ok := s.findLeaseLocked(w, r.PathValue("leaseId"), body.leaseLocationBody)
	if !ok {
		return
	}

	ttl, ok := leaseTTL(w, body.TTL, dynamicSecret)
	if !ok {
		return
	}

	// Infisical extends a lease from its current expiry, not from now.
	expireAt := lease.ExpireAt.Add(ttl)
	if dynamicSecret.MaxTTL > 0 && expireAt.After(lease.CreatedAt.Add(dynamicSecret.MaxTTL)) {
		writeError(w, http.StatusBadRequest, "The requested renewal would exceed the maximum allowed lease duration. Please choose a shorter TTL")
		return
	}

	lease.ExpireAt = expireAt
	writeJSON(w, http.StatusOK, map[string]any{"lease": leaseJSON(lease)})
}

func (s *Server) revokeLease(w http.ResponseWriter, r *http.Request) {
	var body leaseLocationBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid revoke request")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	lease, _, ok := s.findLeaseLocked(w, r.PathValue("leaseId"), body)
	if !ok {
		return
	}

	delete(s.leases, lease.ID)
	writeJSON(w, http.StatusOK, map[string]any{"lease": leaseJSON(lease)})
}

// findLeaseLocked returns a lease and its dynamic secret. When the lease doesn't exist in
// the folder the request names, it writes the response and returns false.
func (s *Server) findLeaseLocked(w http.ResponseWriter, leaseID string, location leaseLocationBody) (*storedLease, *storedDynamicSecret, bool) {
	lease, found := s.leases[leaseID]
	if !found || lease.folder != location.folder() {
		writeError(w, http.StatusNotFound, fmt.Sprintf("Dynamic secret lease with ID '%s' not found", leaseID))
		return nil, nil, false
	}

	dynamicSecret := s.dynamicSecrets[dynamicSecretKey(location.ProjectSlug, location.EnvironmentSlug, location.Path, lease.DynamicSecretName)]
	return lease, dynamicSecret, true
}

func (s *Server) getProjectByID(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for slug, projectID := range s.projects {
		if projectID == r.PathValue("id") {
			writeJSON(w, http.StatusOK, map[string]any{"project": map[string]any{"id": projectID, "slug": slug}})
			return
		}
	}
	writeError(w, http.StatusNotFound, "Project not found")
}

// leaseTTL returns the TTL a request asks for, or the default TTL of the dynamic secret.
// When the TTL is invalid, it writes the response and returns false.
func leaseTTL(w http.ResponseWriter, requested string, dynamicSecret *storedDynamicSecret) (time.Duration, bool) {
	if requested == "" {
		return dynamicSecret.DefaultTTL, true
	}

	ttl, err := time.ParseDuration(requested)
	if err != nil || ttl < time.Minute {
		writeError(w, http.StatusUnprocessableEntity, "TTL must be a greater than 1min")
		return 0, false
	}
	return ttl, true
}

func leaseJSON(lease *storedLease) map[string]any {
	return map[string]any{
		"id":        lease.ID,
		"version":   1,
		"expireAt":  lease.ExpireAt.Format(time.RFC3339Nano),
		"createdAt": lease.CreatedAt.Format(time.RFC3339Nano),
	}
}

// formatTTL writes a TTL the way Infisical stores one, e.g. 24h. No TTL is an empty string.
func formatTTL(ttl time.Duration) string {
	if ttl == 0 {
		return ""
	}
	if ttl%time.Hour == 0 {
		return fmt.Sprintf("%dh", ttl/time.Hour)
	}
	return fmt.Sprintf("%dm", ttl/time.Minute)
}

func leaseNumber(id string) int {
	number, _ := strconv.Atoi(strings.TrimPrefix(id, "lease-"))
	return number
}

func dynamicSecretKey(projectSlug, environment, secretPath, name string) string {
	return projectSlug + "/" + environment + ":" + cleanPath(secretPath) + ":" + strings.ToLower(name)
}
