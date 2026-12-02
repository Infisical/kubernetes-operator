package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"cloud.google.com/go/compute/metadata"
	"github.com/Infisical/infisical/k8-operator/api/v1beta1"
	"github.com/Infisical/infisical/k8-operator/internal/model"
	"github.com/Infisical/infisical/k8-operator/internal/util"
	infisicalSdk "github.com/infisical/go-sdk"
	iamcredentials "google.golang.org/api/iamcredentials/v1"
	"google.golang.org/api/option"
	sts "google.golang.org/api/sts/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const gcpServiceAccountAnnotation = "iam.gke.io/gcp-service-account"

var serviceAccountImpersonationURLPattern = regexp.MustCompile(`/serviceAccounts/([^/:]+):generateAccessToken$`)

type gcpIdTokenAuth struct {
	client          client.Client
	namespaceScoped bool

	// metadataClient reads the GKE cluster's workload identity when workloadIdentity.audience isn't set
	metadataClient *metadata.Client
}

func NewGCPIdTokenAuth(client client.Client, namespaceScoped bool) InfisicalAuthStrategy {
	return &gcpIdTokenAuth{
		client:          client,
		namespaceScoped: namespaceScoped,
		// The metadata package's default client skips HTTP_PROXY, which can't reach the node-local metadata server,
		// and honors GCE_METADATA_HOST
		metadataClient: metadata.NewClient(nil),
	}
}

func (g *gcpIdTokenAuth) Validate(ctx context.Context, auth *v1beta1.InfisicalAuth) error {
	if auth == nil {
		return model.ErrInvalidAuthObject
	}

	if auth.Spec.GCPIdToken == nil {
		return fmt.Errorf("auth method is %q but .spec.gcpIdToken is not set", v1beta1.GCPIdTokenAuth)
	}

	workloadIdentity := auth.Spec.GCPIdToken.WorkloadIdentity
	if workloadIdentity == nil {
		return nil
	}

	if workloadIdentity.ServiceAccountRef.Name == "" || workloadIdentity.ServiceAccountRef.Namespace == "" {
		return fmt.Errorf(`"workloadIdentity.serviceAccountRef.name" and "workloadIdentity.serviceAccountRef.namespace" are required`)
	}

	if ref := workloadIdentity.CredentialConfigRef; ref != nil {
		if ref.Name == "" || ref.Namespace == "" || ref.Key == "" {
			return fmt.Errorf(`"workloadIdentity.credentialConfigRef.name", "workloadIdentity.credentialConfigRef.namespace" and ` +
				`"workloadIdentity.credentialConfigRef.key" are required`)
		}
		if workloadIdentity.Audience != "" {
			return fmt.Errorf(`"workloadIdentity.audience" can't be set with "workloadIdentity.credentialConfigRef", which has its own audience`)
		}
	}

	if len(workloadIdentity.ServiceAccountTokenAudiences) > 0 && workloadIdentity.Audience == "" && workloadIdentity.CredentialConfigRef == nil {
		return fmt.Errorf(`"workloadIdentity.serviceAccountTokenAudiences" can only be set with "workloadIdentity.audience" or ` +
			`"workloadIdentity.credentialConfigRef"`)
	}

	if workloadIdentity.Audience != "" && len(workloadIdentity.ServiceAccountTokenAudiences) == 0 &&
		defaultServiceAccountTokenAudience(workloadIdentity.Audience) == "" {
		return fmt.Errorf(`"workloadIdentity.serviceAccountTokenAudiences" is required when "workloadIdentity.audience" isn't ` +
			`"identitynamespace:<pool>:<provider>" or "//iam.googleapis.com/<provider>"`)
	}

	return nil
}

func (g *gcpIdTokenAuth) Authenticate(
	ctx context.Context,
	connection *model.InfisicalConnection,
	auth *v1beta1.InfisicalAuth,
) (*model.AuthenticationResult, error) {
	if connection == nil {
		return nil, model.ErrInvalidConnectionObject
	}

	if auth == nil {
		return nil, model.ErrInvalidAuthObject
	}

	if auth.Spec.GCPIdToken == nil {
		return nil, fmt.Errorf("%w: spec.gcpIdToken is nil", model.ErrInvalidAuthObject)
	}

	sdkClient := infisicalSdk.NewInfisicalClient(ctx, infisicalSdk.Config{
		SiteUrl:          connection.Host,
		CaCertificate:    connection.CaCertificate,
		AutoTokenRefresh: infisicalSdk.BoolPtr(false),
	})

	identityID, err := util.ResolveSecretReference(ctx, g.client, auth.Spec.GCPIdToken.IdentityIDRef, ".spec.gcpIdToken.identityIdRef")
	if err != nil {
		return nil, err
	}

	var opts []infisicalSdk.GcpIdTokenAuthOption
	if workloadIdentity := auth.Spec.GCPIdToken.WorkloadIdentity; workloadIdentity != nil {
		tokenFunc, err := g.serviceAccountIdTokenFunc(ctx, *workloadIdentity)
		if err != nil {
			return nil, err
		}
		opts = append(opts, infisicalSdk.WithGcpIdTokenFunc(tokenFunc))
	}

	cred, err := sdkClient.Auth().GcpIdTokenAuthLogin(string(identityID), opts...)
	if err != nil {
		return nil, fmt.Errorf("unable to authenticate with GCP ID Token: %w", err)
	}

	return &model.AuthenticationResult{MachineIdentity: cred, SdkClient: sdkClient}, nil
}

// serviceAccountIdTokenFunc returns a token function that mints the ID token as the referenced Kubernetes service
// account. The service account, its Google service account and the credential configuration are looked up once here,
// so a missing or invalid one fails before any call to Google.
func (g *gcpIdTokenAuth) serviceAccountIdTokenFunc(
	ctx context.Context,
	workloadIdentity v1beta1.GCPWorkloadIdentityConfig,
) (infisicalSdk.GcpIdTokenFunc, error) {
	ref := workloadIdentity.ServiceAccountRef
	sa := &corev1.ServiceAccount{}
	if err := g.client.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, sa); err != nil {
		if util.IsNamespaceScopedError(err, g.namespaceScoped) {
			return nil, model.NewNamespaceScopedError(err, "service account")
		}
		return nil, fmt.Errorf("unable to get service account: %w", err)
	}

	var googleServiceAccount, stsAudience string
	if ref := workloadIdentity.CredentialConfigRef; ref != nil {
		credentialConfig, err := g.credentialConfig(ctx, *ref)
		if err != nil {
			return nil, err
		}
		googleServiceAccount, stsAudience = credentialConfig.googleServiceAccount, credentialConfig.audience
		if len(workloadIdentity.ServiceAccountTokenAudiences) == 0 && defaultServiceAccountTokenAudience(stsAudience) == "" {
			return nil, fmt.Errorf(`%w: "workloadIdentity.serviceAccountTokenAudiences" is required when the audience in the `+
				`credential configuration isn't "identitynamespace:<pool>:<provider>" or "//iam.googleapis.com/<provider>"`, model.ErrValidation)
		}
	} else {
		googleServiceAccount, stsAudience = sa.Annotations[gcpServiceAccountAnnotation], workloadIdentity.Audience
		if googleServiceAccount == "" {
			return nil, fmt.Errorf("%w: service account %s/%s has no %q annotation, so there is no Google service account to authenticate as",
				model.ErrValidation, sa.Namespace, sa.Name, gcpServiceAccountAnnotation)
		}
	}

	return func(tokenCtx context.Context, audience string) (string, error) {
		// The SDK passes a context without a deadline, and Google or the Kubernetes API can hang
		tokenCtx, cancel := context.WithTimeout(tokenCtx, time.Minute)
		defer cancel()
		return g.serviceAccountIdToken(tokenCtx, sa.Namespace, sa.Name, googleServiceAccount,
			stsAudience, workloadIdentity.ServiceAccountTokenAudiences, audience)
	}, nil
}

type gcpCredentialConfig struct {
	audience             string
	googleServiceAccount string
}

// credentialConfig reads the audience and the Google service account from a Google credential configuration file
// stored in a ConfigMap. The file is Google's standard "external_account" credential configuration
// (https://google.aip.dev/auth/4117), the one Application Default Credentials loads from GOOGLE_APPLICATION_CREDENTIALS
// and `gcloud iam workload-identity-pools create-cred-config` generates. Google's Fleet Workload Identity Federation
// guide has workloads mount it from a ConfigMap, so clusters set up that way already have it.
func (g *gcpIdTokenAuth) credentialConfig(ctx context.Context, ref v1beta1.ConfigMapReference) (gcpCredentialConfig, error) {
	configMap := &corev1.ConfigMap{}
	if err := g.client.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, configMap); err != nil {
		if util.IsNamespaceScopedError(err, g.namespaceScoped) {
			return gcpCredentialConfig{}, model.NewNamespaceScopedError(err, "credential configuration ConfigMap")
		}
		return gcpCredentialConfig{}, fmt.Errorf("unable to get the credential configuration ConfigMap: %w", err)
	}

	data, ok := configMap.Data[ref.Key]
	if !ok {
		return gcpCredentialConfig{}, fmt.Errorf("%w: ConfigMap %s/%s has no key %q",
			model.ErrValidation, ref.Namespace, ref.Name, ref.Key)
	}
	return parseCredentialConfig(data)
}

func parseCredentialConfig(data string) (gcpCredentialConfig, error) {
	var file struct {
		Type                           string `json:"type"`
		Audience                       string `json:"audience"`
		ServiceAccountImpersonationURL string `json:"service_account_impersonation_url"`
	}
	if err := json.Unmarshal([]byte(data), &file); err != nil {
		return gcpCredentialConfig{}, fmt.Errorf("%w: the credential configuration isn't valid JSON: %v", model.ErrValidation, err)
	}
	if file.Type != "external_account" {
		return gcpCredentialConfig{}, fmt.Errorf("%w: the credential configuration's type is %q, it must be \"external_account\"",
			model.ErrValidation, file.Type)
	}
	if file.Audience == "" {
		return gcpCredentialConfig{}, fmt.Errorf("%w: the credential configuration has no \"audience\"", model.ErrValidation)
	}
	match := serviceAccountImpersonationURLPattern.FindStringSubmatch(file.ServiceAccountImpersonationURL)
	if match == nil {
		return gcpCredentialConfig{}, fmt.Errorf("%w: the credential configuration's \"service_account_impersonation_url\" %q doesn't name "+
			"a Google service account, it must end with \"/serviceAccounts/<email>:generateAccessToken\"",
			model.ErrValidation, file.ServiceAccountImpersonationURL)
	}
	return gcpCredentialConfig{audience: file.Audience, googleServiceAccount: match[1]}, nil
}

// serviceAccountIdToken returns an ID token for the Google service account, with the given audience, authenticating
// as the Kubernetes service account namespace/name that is bound to it through Workload Identity. It's the same
// exchange the GKE metadata server does for pods running as that service account. It also works outside GKE, such as
// on fleet clusters or with a pool you created, where Google verifies the service account token against the keys
// registered on the provider, so it doesn't need to reach the cluster's API server.
func (g *gcpIdTokenAuth) serviceAccountIdToken(
	ctx context.Context,
	namespace, name, googleServiceAccount string,
	stsAudience string,
	serviceAccountTokenAudiences []string,
	audience string,
) (string, error) {
	// The default assumes the GKE cluster's workload pool is in its own project. The metadata server doesn't say which
	// pool the cluster uses, so a pool in another project, such as a fleet host project's, needs "audience".
	var defaultIdentityPool string
	if stsAudience == "" {
		identityPool, identityProvider, err := g.gkeIdentity(ctx)
		if err != nil {
			return "", fmt.Errorf("unable to look up the GKE cluster's workload identity pool, set \"audience\" if the cluster isn't on GKE: %w", err)
		}
		stsAudience = fmt.Sprintf("identitynamespace:%s:%s", identityPool, identityProvider)
		defaultIdentityPool = identityPool
	}
	if len(serviceAccountTokenAudiences) == 0 {
		serviceAccountTokenAudiences = []string{defaultServiceAccountTokenAudience(stsAudience)}
	}

	serviceAccountToken, err := createServiceAccountToken(ctx, namespace, name, serviceAccountTokenAudiences)
	if err != nil {
		return "", err
	}

	// Both calls authenticate with the tokens passed in, so the clients must not pick up the operator's own credentials
	stsService, err := sts.NewService(ctx, option.WithoutAuthentication())
	if err != nil {
		return "", fmt.Errorf("unable to create the Google STS client: %w", err)
	}
	federatedToken, err := stsService.V1.Token(&sts.GoogleIdentityStsV1ExchangeTokenRequest{
		GrantType:          "urn:ietf:params:oauth:grant-type:token-exchange",
		SubjectTokenType:   "urn:ietf:params:oauth:token-type:jwt",
		RequestedTokenType: "urn:ietf:params:oauth:token-type:access_token",
		SubjectToken:       serviceAccountToken,
		Audience:           stsAudience,
		// generateIdToken is the only call made with the federated token
		Scope: "https://www.googleapis.com/auth/iam",
	}).Context(ctx).Do()
	if err != nil {
		if defaultIdentityPool != "" {
			return "", fmt.Errorf("unable to exchange the token of service account %s/%s with Google, using the workload pool %q "+
				"of the cluster's project. Set \"audience\" if the cluster uses a pool in another project: %w",
				namespace, name, defaultIdentityPool, err)
		}
		return "", fmt.Errorf("unable to exchange the token of service account %s/%s with Google: %w", namespace, name, err)
	}

	iamService, err := iamcredentials.NewService(ctx, option.WithoutAuthentication())
	if err != nil {
		return "", fmt.Errorf("unable to create the Google IAM Credentials client: %w", err)
	}
	idTokenCall := iamService.Projects.ServiceAccounts.GenerateIdToken("projects/-/serviceAccounts/"+googleServiceAccount,
		&iamcredentials.GenerateIdTokenRequest{
			Audience: audience,
			// Infisical matches the token's email claim against the identity's allowed service accounts
			IncludeEmail: true,
		})
	idTokenCall.Header().Set("Authorization", "Bearer "+federatedToken.AccessToken)
	idToken, err := idTokenCall.Context(ctx).Do()
	if err != nil {
		return "", fmt.Errorf("unable to generate an ID token for Google service account %q as service account %s/%s: %w",
			googleServiceAccount, namespace, name, err)
	}
	return idToken.Token, nil
}

// defaultServiceAccountTokenAudience returns the audience Google expects on the service account token for the given STS
// audience: the pool for identitynamespace:<pool>:<provider>, or the provider's default allowed audience for a pool you
// created. It returns "" for any other audience.
func defaultServiceAccountTokenAudience(stsAudience string) string {
	if rest, ok := strings.CutPrefix(stsAudience, "identitynamespace:"); ok {
		identityPool, _, _ := strings.Cut(rest, ":")
		return identityPool
	}
	if strings.HasPrefix(stsAudience, "//iam.googleapis.com/") {
		return "https:" + stsAudience
	}
	return ""
}

// gkeIdentity returns the GKE cluster's workload identity pool and provider, built from the metadata server
func (g *gcpIdTokenAuth) gkeIdentity(ctx context.Context) (identityPool string, identityProvider string, err error) {
	projectID, err := g.metadataClient.ProjectIDWithContext(ctx)
	if err != nil {
		return "", "", fmt.Errorf("unable to get the project ID: %w", err)
	}
	clusterLocation, err := g.metadataClient.InstanceAttributeValueWithContext(ctx, "cluster-location")
	if err != nil {
		return "", "", fmt.Errorf("unable to get the cluster location: %w", err)
	}
	clusterName, err := g.metadataClient.InstanceAttributeValueWithContext(ctx, "cluster-name")
	if err != nil {
		return "", "", fmt.Errorf("unable to get the cluster name: %w", err)
	}

	identityPool = fmt.Sprintf("%s.svc.id.goog", projectID)
	identityProvider = fmt.Sprintf("https://container.googleapis.com/v1/projects/%s/locations/%s/clusters/%s", projectID, clusterLocation, clusterName)
	return identityPool, identityProvider, nil
}

func createServiceAccountToken(ctx context.Context, namespace, name string, audiences []string) (string, error) {
	restClient, err := util.GetRestClientFromClient()
	if err != nil {
		return "", fmt.Errorf("unable to get REST client: %w", err)
	}

	tokenRequest := &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{
			Audiences:         audiences,
			ExpirationSeconds: ptr.To[int64](600),
		},
	}

	result := &authenticationv1.TokenRequest{}
	err = restClient.
		Post().
		Namespace(namespace).
		Resource("serviceaccounts").
		Name(name).
		SubResource("token").
		Body(tokenRequest).
		Do(ctx).
		Into(result)
	if err != nil {
		return "", fmt.Errorf("unable to create service account token: %w", err)
	}

	return result.Status.Token, nil
}
