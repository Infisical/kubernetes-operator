package constants

import (
	"errors"
	"os"
	"strings"
	"sync"
)

const USER_AGENT_NAME = "k8-operator"

const INFISICAL_SECRET_KIND = "InfisicalSecret"

const SERVICE_ACCOUNT_ACCESS_KEY = "serviceAccountAccessKey"
const SERVICE_ACCOUNT_PUBLIC_KEY = "serviceAccountPublicKey"
const SERVICE_ACCOUNT_PRIVATE_KEY = "serviceAccountPrivateKey"

const INFISICAL_MACHINE_IDENTITY_CLIENT_ID = "clientId"
const INFISICAL_MACHINE_IDENTITY_CLIENT_SECRET = "clientSecret"

const INFISICAL_TOKEN_SECRET_KEY_NAME = "infisicalToken"
const SECRET_VERSION_ANNOTATION = "secrets.infisical.com/version"                  // used to set the version of secrets via Etag
const LEASE_ID_ANNOTATION = "secrets.infisical.com/lease-id"                       // ID of the dynamic secret lease whose credentials a Secret holds
const MANAGED_LABELS_ANNOTATION = "secrets.infisical.com/managed-labels"           // comma-separated list of label keys we manage
const MANAGED_ANNOTATIONS_ANNOTATION = "secrets.infisical.com/managed-annotations" // comma-separated list of annotation keys we manage
const OPERATOR_SETTINGS_CONFIGMAP_NAME = "infisical-config"
const OPERATOR_SETTINGS_CONFIGMAP_NAMESPACE = "infisical-operator-system"
const INFISICAL_DOMAIN = "https://app.infisical.com/api"

const DEFAULT_INFISICAL_CONNECTION_NAME = "default"
const DEFAULT_INFISICAL_AUTH_NAME = "default"

const INFISICAL_PUSH_SECRET_FINALIZER_NAME = "pushsecret.secrets.infisical.com/finalizer"
const INFISICAL_DYNAMIC_SECRET_FINALIZER_NAME = "dynamicsecret.secrets.infisical.com/finalizer"
const INFISICAL_STATIC_SECRET_PUSH_FINALIZER_NAME = "staticsecretpush.secrets.infisical.com/finalizer"
const INFISICAL_DYNAMIC_SECRET_LEASE_FINALIZER_NAME = "dynamicsecretlease.secrets.infisical.com/finalizer"

type PushSecretReplacePolicy string
type PushSecretDeletionPolicy string

const (
	PUSH_SECRET_REPLACE_POLICY_ENABLED PushSecretReplacePolicy  = "Replace"
	PUSH_SECRET_REPLACE_POLICY_NONE    PushSecretReplacePolicy  = "None"
	PUSH_SECRET_DELETE_POLICY_ENABLED  PushSecretDeletionPolicy = "Delete"
)

type ManagedKubeResourceType string

const (
	MANAGED_KUBE_RESOURCE_TYPE_SECRET     ManagedKubeResourceType = "Secret"
	MANAGED_KUBE_RESOURCE_TYPE_CONFIG_MAP ManagedKubeResourceType = "ConfigMap"
)

type DynamicSecretLeaseRevocationPolicy string

const (
	DYNAMIC_SECRET_LEASE_REVOCATION_POLICY_ENABLED DynamicSecretLeaseRevocationPolicy = "Revoke"
)

var ErrInvalidLease = errors.New("invalid dynamic secret lease")

const serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

var (
	operatorNamespace     string
	operatorNamespaceOnce sync.Once
)

// GetOperatorNamespace returns the namespace the operator is running in.
// It first checks the OPERATOR_NAMESPACE env var (set by the Helm chart via
// the downward API), then falls back to reading the namespace from the
// mounted service account token.
func GetOperatorNamespace() string {
	operatorNamespaceOnce.Do(func() {
		if ns := os.Getenv("OPERATOR_NAMESPACE"); ns != "" {
			operatorNamespace = ns
			return
		}

		if data, err := os.ReadFile(serviceAccountNamespaceFile); err == nil {
			operatorNamespace = strings.TrimSpace(string(data))
		}
	})
	return operatorNamespace
}
