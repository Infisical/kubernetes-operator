package fakeinfisical

import (
	"encoding/json"
	"fmt"
	"net/http"
)

// The v3 raw secret endpoints and the login that the Go SDK uses for the v1alpha1 resources.

type rawSecretBody struct {
	ProjectID   string `json:"workspaceId"`
	Environment string `json:"environment"`
	SecretPath  string `json:"secretPath"`
	SecretValue string `json:"secretValue"`
}

func (s *Server) universalAuthLogin(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"accessToken":       "token",
		"expiresIn":         3600,
		"accessTokenMaxTTL": 3600,
		"tokenType":         "Bearer",
	})
}

func (s *Server) listRawSecrets(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	query.Set("projectId", query.Get("workspaceId"))
	r.URL.RawQuery = query.Encode()
	s.listSecrets(w, r)
}

func (s *Server) createRawSecret(w http.ResponseWriter, r *http.Request) {
	s.changeRawSecret(w, r, func(body rawSecretBody, secretPath string, existing *Secret) *Secret {
		if existing != nil {
			writeError(w, http.StatusBadRequest, "Secret already exist")
			return nil
		}
		return s.createSecretLocked(body.ProjectID, body.Environment, secretPath, r.PathValue("key"), body.SecretValue)
	})
}

func (s *Server) updateRawSecret(w http.ResponseWriter, r *http.Request) {
	s.changeRawSecret(w, r, func(body rawSecretBody, _ string, existing *Secret) *Secret {
		if existing == nil {
			writeError(w, http.StatusNotFound, fmt.Sprintf("Secret with name '%s' not found", r.PathValue("key")))
			return nil
		}
		existing.Value = normalizeValue(body.SecretValue)
		return existing
	})
}

func (s *Server) deleteRawSecret(w http.ResponseWriter, r *http.Request) {
	s.changeRawSecret(w, r, func(_ rawSecretBody, _ string, existing *Secret) *Secret {
		if existing == nil {
			writeError(w, http.StatusNotFound, fmt.Sprintf("Secret with name '%s' not found", r.PathValue("key")))
			return nil
		}
		delete(s.secrets, existing.ID)
		return existing
	})
}

// changeRawSecret runs change with the secret the request names, or nil if it doesn't exist,
// and responds with the secret it returns. When change returns nil it has written the response.
func (s *Server) changeRawSecret(w http.ResponseWriter, r *http.Request, change func(body rawSecretBody, secretPath string, existing *Secret) *Secret) {
	var body rawSecretBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid secret request")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	secretPath, existing, ok := s.batchFolderLocked(w, locationBody{ProjectID: body.ProjectID, Environment: body.Environment, SecretPath: body.SecretPath})
	if !ok {
		return
	}
	if secret := change(body, secretPath, existing[r.PathValue("key")]); secret != nil {
		writeJSON(w, http.StatusOK, map[string]any{"secret": toJSON(secret)})
	}
}
