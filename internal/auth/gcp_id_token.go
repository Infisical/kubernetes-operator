package auth

import (
	"context"
	"fmt"
	"time"

	"cloud.google.com/go/compute/metadata"
	"github.com/Infisical/infisical/k8-operator/api/v1beta1"
	"github.com/Infisical/infisical/k8-operator/internal/config"
	"github.com/Infisical/infisical/k8-operator/internal/model"
	"github.com/Infisical/infisical/k8-operator/internal/util"
	infisicalSdk "github.com/infisical/go-sdk"
	iamcredentials "google.golang.org/api/iamcredentials/v1"
	"google.golang.org/api/option"
	sts "google.golang.org/api/sts/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const gcpServiceAccountAnnotation = "iam.gke.io/gcp-service-account"

// fleetMembershipGVK is the resource that registering a cluster to a fleet creates in it, named "membership". When
// fleet Workload Identity is enabled, it has the cluster's workload identity pool and provider.
var fleetMembershipGVK = schema.GroupVersionKind{Group: "hub.gke.io", Version: "v1", Kind: "Membership"}

type gcpIdTokenAuth struct {
	client          client.Client
	namespaceScoped bool

	// The fields below are used to authenticate as a service account through Workload Identity
	metadataClient gcpMetadataClient
	// identityPool and identityProvider, when set, are used instead of looking them up on the cluster
	identityPool              string
	identityProvider          string
	createServiceAccountToken func(ctx context.Context, namespace, name string, audiences []string) (string, error)
}

type gcpMetadataClient interface {
	ProjectIDWithContext(ctx context.Context) (string, error)
	InstanceAttributeValueWithContext(ctx context.Context, attr string) (string, error)
}

func NewGCPIdTokenAuth(client client.Client, namespaceScoped bool) InfisicalAuthStrategy {
	return &gcpIdTokenAuth{
		client:          client,
		namespaceScoped: namespaceScoped,
		// The metadata package's default client skips HTTP_PROXY, which can't reach the node-local metadata server,
		// and honors GCE_METADATA_HOST
		metadataClient:            metadata.NewClient(nil),
		identityPool:              config.GCP_WORKLOAD_IDENTITY_POOL,
		identityProvider:          config.GCP_WORKLOAD_IDENTITY_PROVIDER,
		createServiceAccountToken: createServiceAccountToken,
	}
}

func (g *gcpIdTokenAuth) Validate(ctx context.Context, auth *v1beta1.InfisicalAuth) error {
	if auth == nil {
		return model.ErrInvalidAuthObject
	}

	if auth.Spec.GCPIdToken == nil {
		return fmt.Errorf("auth method is %q but .spec.gcpIdToken is not set", v1beta1.GCPIdTokenAuth)
	}

	if ref := auth.Spec.GCPIdToken.ServiceAccountRef; ref != nil && (ref.Name == "" || ref.Namespace == "") {
		return fmt.Errorf(`"serviceAccountRef.name" and "serviceAccountRef.namespace" are required when "serviceAccountRef" is set`)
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
	if ref := auth.Spec.GCPIdToken.ServiceAccountRef; ref != nil {
		tokenFunc, err := g.serviceAccountIdTokenFunc(ctx, *ref)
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
// account. The service account and its Google service account are looked up once here, so a missing service account
// or annotation fails before any call to Google.
func (g *gcpIdTokenAuth) serviceAccountIdTokenFunc(ctx context.Context, ref v1beta1.NamespacedName) (infisicalSdk.GcpIdTokenFunc, error) {
	sa := &corev1.ServiceAccount{}
	if err := g.client.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, sa); err != nil {
		if util.IsNamespaceScopedError(err, g.namespaceScoped) {
			return nil, model.NewNamespaceScopedError(err, "service account")
		}
		return nil, fmt.Errorf("unable to get service account: %w", err)
	}

	googleServiceAccount := sa.Annotations[gcpServiceAccountAnnotation]
	if googleServiceAccount == "" {
		return nil, fmt.Errorf("%w: service account %s/%s has no %q annotation, so there is no Google service account to authenticate as",
			model.ErrValidation, sa.Namespace, sa.Name, gcpServiceAccountAnnotation)
	}

	return func(tokenCtx context.Context, audience string) (string, error) {
		// The SDK passes a context without a deadline, and Google or the Kubernetes API can hang
		tokenCtx, cancel := context.WithTimeout(tokenCtx, time.Minute)
		defer cancel()
		return g.serviceAccountIdToken(tokenCtx, sa.Namespace, sa.Name, googleServiceAccount, audience)
	}, nil
}

// serviceAccountIdToken returns an ID token for the Google service account, with the given audience, authenticating
// as the Kubernetes service account namespace/name that is bound to it through Workload Identity. It's the same
// exchange the GKE metadata server does for pods running as that service account, and it also works on Fleet
// clusters, such as on-prem Anthos, where Google verifies the service account token against the keys registered on
// the Fleet membership, so it doesn't need to reach the cluster's API server.
func (g *gcpIdTokenAuth) serviceAccountIdToken(ctx context.Context, namespace, name, googleServiceAccount, audience string) (string, error) {
	identityPool, identityProvider, err := g.clusterIdentity(ctx)
	if err != nil {
		return "", fmt.Errorf("unable to look up the cluster's workload identity pool: %w", err)
	}

	serviceAccountToken, err := g.createServiceAccountToken(ctx, namespace, name, []string{identityPool})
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
		Audience:           fmt.Sprintf("identitynamespace:%s:%s", identityPool, identityProvider),
		// generateIdToken is the only call made with the federated token
		Scope: "https://www.googleapis.com/auth/iam",
	}).Context(ctx).Do()
	if err != nil {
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

// clusterIdentity returns the cluster's workload identity pool and provider: the configured ones, else the ones on the
// cluster's fleet membership, else the GKE ones built from the metadata server.
func (g *gcpIdTokenAuth) clusterIdentity(ctx context.Context) (identityPool string, identityProvider string, err error) {
	if g.identityPool != "" && g.identityProvider != "" {
		return g.identityPool, g.identityProvider, nil
	}

	identityPool, identityProvider, found, err := g.fleetIdentity(ctx)
	if err != nil {
		return "", "", err
	}
	if found {
		return identityPool, identityProvider, nil
	}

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

// fleetIdentity returns the workload identity pool and provider on the cluster's fleet membership. found is false when
// the cluster isn't registered to a fleet, or the operator can't read the membership, such as when it only has
// namespaced permissions.
func (g *gcpIdTokenAuth) fleetIdentity(ctx context.Context) (identityPool string, identityProvider string, found bool, err error) {
	membership := &unstructured.Unstructured{}
	membership.SetGroupVersionKind(fleetMembershipGVK)
	if err := g.client.Get(ctx, client.ObjectKey{Name: "membership"}, membership); err != nil {
		if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
			return "", "", false, nil
		}
		return "", "", false, fmt.Errorf("unable to get the cluster's fleet membership: %w", err)
	}

	identityPool, _, _ = unstructured.NestedString(membership.Object, "spec", "workload_identity_pool")
	identityProvider, _, _ = unstructured.NestedString(membership.Object, "spec", "identity_provider")
	if identityPool == "" || identityProvider == "" {
		return "", "", false, fmt.Errorf("the cluster is registered to a fleet, but fleet Workload Identity isn't enabled on its membership")
	}
	return identityPool, identityProvider, true, nil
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
