package auth

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/Infisical/infisical/k8-operator/api/v1beta1"
	"github.com/Infisical/infisical/k8-operator/internal/cache"
	"github.com/Infisical/infisical/k8-operator/internal/model"
	"github.com/Infisical/infisical/k8-operator/internal/util"
	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type InfisicalAuthStrategy interface {
	Validate(context.Context, *v1beta1.InfisicalAuth) error
	Authenticate(context.Context, *model.InfisicalConnection, *v1beta1.InfisicalAuth) (*model.AuthenticationResult, error)
}

type AuthStrategyResolver struct {
	entries           map[v1beta1.InfisicalAuthMethod]InfisicalAuthStrategy
	client            client.Client
	cache             *cache.AuthCache
	logger            logr.Logger
	isNamespaceScoped bool

	// loginLocks holds one lock per InfisicalAuth so that concurrent reconciles missing
	// the cache for the same auth trigger a single login. Locks are never removed:
	// DeleteCacheEntry also runs on spec changes and token invalidation, and dropping a
	// lock while it is held would let a second login run alongside the first. The map
	// grows by one small entry per InfisicalAuth.
	loginLocksMu sync.Mutex
	loginLocks   map[string]*sync.Mutex
}

func NewAuthStrategyResolver(client client.Client, cache *cache.AuthCache, logger logr.Logger, isNamespaceScoped bool) *AuthStrategyResolver {
	r := &AuthStrategyResolver{
		entries:           make(map[v1beta1.InfisicalAuthMethod]InfisicalAuthStrategy),
		client:            client,
		cache:             cache,
		logger:            logger.WithName("AuthStrategyResolver"),
		isNamespaceScoped: isNamespaceScoped,
	}

	r.add(v1beta1.UniversalAuth, NewUniversalAuth(client))
	r.add(v1beta1.KubernetesAuth, NewKubernetesAuth(client, isNamespaceScoped))
	r.add(v1beta1.AWSIamAuth, NewAWSIamAuth(client))
	r.add(v1beta1.AzureAuth, NewAzureAuth(client))
	r.add(v1beta1.GCPIdTokenAuth, NewGCPIdTokenAuth(client, isNamespaceScoped))
	r.add(v1beta1.GCPIamAuth, NewGCPIamAuth(client))
	r.add(v1beta1.LDAPAuth, NewLDAPAuth(client))

	return r
}

// NewAuthStrategyResolverForTesting should not be used outside its testing file
// I didn't find a better approach for injecting mocked auth strategies.
func NewAuthStrategyResolverForTesting(k8sClient client.Client, cache *cache.AuthCache, providers map[v1beta1.InfisicalAuthMethod]InfisicalAuthStrategy) *AuthStrategyResolver {
	return &AuthStrategyResolver{
		entries: providers,
		client:  k8sClient,
		cache:   cache,
		logger:  logr.New(nil),
	}
}

func (r *AuthStrategyResolver) add(method v1beta1.InfisicalAuthMethod, provider InfisicalAuthStrategy) {
	if _, found := r.entries[method]; found {
		panic(fmt.Sprintf("method %q is already defined in AuthStrategyResolver", method))
	}

	r.entries[method] = provider
}

func (r *AuthStrategyResolver) Validate(ctx context.Context, auth *v1beta1.InfisicalAuth) error {
	if auth == nil {
		return model.ErrInvalidAuthObject
	}

	provider, found := r.entries[auth.Spec.Method]
	if !found {
		return fmt.Errorf("unsupported auth method: %q", auth.Spec.Method)
	}

	return provider.Validate(ctx, auth)
}

func (r *AuthStrategyResolver) Authenticate(
	ctx context.Context,
	connection *v1beta1.InfisicalConnection,
	auth *v1beta1.InfisicalAuth,
) (*model.AuthenticationResult, error) {
	if connection == nil {
		return nil, model.ErrInvalidConnectionObject
	}

	if auth == nil {
		return nil, model.ErrInvalidAuthObject
	}

	provider, found := r.entries[auth.Spec.Method]
	if !found {
		return nil, fmt.Errorf("unsupported auth method: %q", auth.Spec.Method)
	}

	cacheKey := cache.ClientCacheKey{
		Name:      auth.GetObjectMeta().GetName(),
		Namespace: auth.GetObjectMeta().GetNamespace(),
	}

	if v, found := r.cache.Get(cacheKey); found {
		r.logger.Info(fmt.Sprintf("Reusing cached authentication: %v", cacheKey))
		return v, nil
	}

	lock := r.loginLock(cacheKey.String())
	lock.Lock()
	defer lock.Unlock()

	// Another reconcile may have logged in while we were waiting for the lock.
	if v, found := r.cache.Get(cacheKey); found {
		r.logger.Info(fmt.Sprintf("Reusing cached authentication: %v", cacheKey))
		return v, nil
	}

	r.logger.Info("Auth not found in cache, running authentication process")

	caCertificate, err := util.ResolveTLSCaCertificate(ctx, r.client, connection.Spec.TLS)
	if err != nil {
		return nil, fmt.Errorf("Unable to authenticate: %w", err)
	}

	conn := model.InfisicalConnection{
		Host:          connection.Address(),
		CaCertificate: caCertificate,
	}

	authResult, err := provider.Authenticate(ctx, &conn, auth)
	if err != nil {
		return nil, err
	}

	// Use 70% of the TTL as a safe-guard
	ttl := time.Duration(float64(authResult.MachineIdentity.ExpiresIn)*0.7) * time.Second
	r.cache.Set(cacheKey, authResult, ttl)
	r.logger.Info(fmt.Sprintf("successful authentication with %q, caching credentials for %v", auth.Spec.Method, ttl))

	return authResult, nil
}

func (r *AuthStrategyResolver) loginLock(key string) *sync.Mutex {
	r.loginLocksMu.Lock()
	defer r.loginLocksMu.Unlock()

	if r.loginLocks == nil {
		r.loginLocks = make(map[string]*sync.Mutex)
	}

	lock, ok := r.loginLocks[key]
	if !ok {
		lock = &sync.Mutex{}
		r.loginLocks[key] = lock
	}
	return lock
}

func (r *AuthStrategyResolver) DeleteCacheEntry(auth *v1beta1.InfisicalAuth) {
	if auth == nil {
		r.logger.Info("DeleteCacheEntry called with nil auth, skipping")
		return
	}

	cacheKey := cache.ClientCacheKey{
		Name:      auth.GetObjectMeta().GetName(),
		Namespace: auth.GetObjectMeta().GetNamespace(),
	}

	r.logger.Info(fmt.Sprintf("deleting credential for %q", auth.Spec.Method))
	r.cache.Delete(cacheKey)
}
