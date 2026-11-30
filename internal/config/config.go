package config

import (
	"fmt"
	"io"
	"os"

	"github.com/Infisical/infisical/k8-operator/api/v1alpha1"
)

type SDKLogWriter string

const (
	Stderr SDKLogWriter = "stderr"
	Stdout SDKLogWriter = "stdout"
)

func (w SDKLogWriter) Writer() io.Writer {
	switch w {
	case Stderr:
		return os.Stderr
	case Stdout:
		return os.Stdout
	default:
		return os.Stderr
	}
}

func parseSDKLogWriter(s string) SDKLogWriter {
	if s == "" {
		return Stderr
	}
	w := SDKLogWriter(s)
	switch w {
	case Stderr, Stdout:
		return w
	default:
		return Stderr
	}
}

type InfisicalGlobalConfig struct {
	HostAPI string              `json:"hostAPI"`
	TLS     *v1alpha1.TLSConfig `json:"tls,omitempty"`
}

func GetDefaultHostAPI() string {
	if v := os.Getenv("INFISICAL_HOST_API"); v != "" {
		return v
	}
	return "https://app.infisical.com/api"
}

func GetDefaultLogWriter() SDKLogWriter {
	return parseSDKLogWriter(os.Getenv("INFISICAL_LOG_WRITER"))
}

var API_HOST_URL string = GetDefaultHostAPI()
var API_CA_CERTIFICATE string = ""
var API_LOG_WRITER io.Writer = GetDefaultLogWriter().Writer()

// NAMESPACE_ISOLATION is set once at startup from --namespace-isolation. When true, every
// object a v1beta1 resource references must be in that resource's own namespace.
var NAMESPACE_ISOLATION bool

// GCP_WORKLOAD_IDENTITY_POOL and GCP_WORKLOAD_IDENTITY_PROVIDER are set once at startup from
// --gcp-workload-identity-pool and --gcp-workload-identity-provider. When set, GCP ID Token Auth with a
// service account uses them instead of reading the cluster's workload identity from its fleet membership or the
// GKE metadata server.
var GCP_WORKLOAD_IDENTITY_POOL string
var GCP_WORKLOAD_IDENTITY_PROVIDER string

func ParseInfisicalGlobalConfig(rawMap map[string]string) (InfisicalGlobalConfig, error) {
	config := InfisicalGlobalConfig{}

	if hostAPI, ok := rawMap["hostAPI"]; ok {
		config.HostAPI = hostAPI
	}

	secretName := rawMap["tls.caRef.secretName"]
	secretNamespace := rawMap["tls.caRef.secretNamespace"]
	secretKey := rawMap["tls.caRef.key"]

	if secretName != "" || secretNamespace != "" || secretKey != "" {
		if secretName == "" || secretNamespace == "" || secretKey == "" {
			return config, fmt.Errorf("when tls.caRef is configured in the infisical-config, all fields must be set (secretName, secretNamespace, key)")
		}
		config.TLS = &v1alpha1.TLSConfig{
			CaRef: v1alpha1.CaReference{
				SecretName:      secretName,
				SecretNamespace: secretNamespace,
				SecretKey:       secretKey,
			},
		}
	}

	return config, nil
}
