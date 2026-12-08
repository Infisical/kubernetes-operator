package infisicaldynamicsecretlease_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	infisicalSdk "github.com/infisical/go-sdk"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/Infisical/infisical/k8-operator/api/v1beta1"
	"github.com/Infisical/infisical/k8-operator/internal/api"
	"github.com/Infisical/infisical/k8-operator/internal/auth"
	"github.com/Infisical/infisical/k8-operator/internal/cache"
	"github.com/Infisical/infisical/k8-operator/internal/conditions"
	"github.com/Infisical/infisical/k8-operator/internal/constants"
	"github.com/Infisical/infisical/k8-operator/internal/model"
	svc "github.com/Infisical/infisical/k8-operator/internal/services/infisicaldynamicsecretlease"
	"github.com/Infisical/infisical/k8-operator/internal/testutil/fakeinfisical"
	"github.com/Infisical/infisical/k8-operator/internal/util"
	"github.com/Infisical/infisical/k8-operator/internal/util/kubetarget"
)

const (
	projectID   = "project-1"
	projectSlug = "my-project"
	namespace   = "default"

	createLeaseReq = "POST /api/v1/dynamic-secrets/leases"
	leaseReqPrefix = "/api/v1/dynamic-secrets/leases/"
)

type fakeAuthStrategy struct{}

func (fakeAuthStrategy) Validate(context.Context, *v1beta1.InfisicalAuth) error { return nil }

func (fakeAuthStrategy) Authenticate(context.Context, *model.InfisicalConnection, *v1beta1.InfisicalAuth) (*model.AuthenticationResult, error) {
	return &model.AuthenticationResult{
		MachineIdentity: infisicalSdk.MachineIdentityCredential{AccessToken: "token", ExpiresIn: 3600},
	}, nil
}

type testEnv struct {
	ctx       context.Context
	infisical *fakeinfisical.Server
	client    client.Client
	handler   *svc.InfisicalDynamicSecretLeaseHandler
	// unwritableTargets holds the names of the target Secrets that can't be created or
	// updated, which a dry run reports too.
	unwritableTargets map[string]bool
	// unreadableTargets holds the names of the target Secrets that can't be read.
	unreadableTargets map[string]bool
	// strictTargets holds the names of the target Secrets that only accept data with the
	// key tls.crt, like a Secret of the type kubernetes.io/tls. A dry run is rejected too.
	strictTargets map[string]bool
	// afterRenewal, when set, runs once after the lease was renewed in Infisical, when
	// the renewal is saved to the status.
	afterRenewal func()
	// failingWrites holds the names of the target Secrets whose writes fail although a
	// dry run of them succeeds.
	failingWrites map[string]bool
	// requiredSecretLabel, when set, is a label Secrets must have to be created, as an
	// admission policy can demand. A dry run is rejected without it too.
	requiredSecretLabel string
}

// newTestEnv starts a fake Infisical with the dynamic secret "postgres" in /databases of
// the dev environment, which has no max TTL and a default TTL of one hour.
func newTestEnv(objects ...client.Object) *testEnv {
	server := fakeinfisical.New([]string{projectID}, []string{"dev"})
	DeferCleanup(server.Close)
	server.AddProjectSlug(projectSlug, projectID)
	server.AddDynamicSecret(fakeinfisical.DynamicSecret{ProjectSlug: projectSlug, Environment: "dev", SecretPath: "/databases", Name: "postgres"})

	ready := []metav1.Condition{{
		Type:               conditions.IsReady,
		Status:             metav1.ConditionTrue,
		Reason:             "OK",
		LastTransitionTime: metav1.Now(),
	}}
	connection := &v1beta1.InfisicalConnection{
		ObjectMeta: metav1.ObjectMeta{Name: "connection", Namespace: namespace},
		Spec:       v1beta1.InfisicalConnectionSpec{Address: server.URL},
		Status:     v1beta1.InfisicalConnectionStatus{Conditions: ready},
	}
	infisicalAuth := &v1beta1.InfisicalAuth{
		ObjectMeta: metav1.ObjectMeta{Name: "auth", Namespace: namespace},
		Spec: v1beta1.InfisicalAuthSpec{
			InfisicalConnectionRef: v1beta1.NamespacedName{Name: connection.Name, Namespace: namespace},
			Method:                 v1beta1.UniversalAuth,
		},
		Status: v1beta1.InfisicalAuthStatus{Conditions: ready},
	}

	scheme := runtime.NewScheme()
	Expect(corev1.AddToScheme(scheme)).To(Succeed())
	Expect(appsv1.AddToScheme(scheme)).To(Succeed())
	Expect(v1beta1.AddToScheme(scheme)).To(Succeed())

	env := &testEnv{ctx: context.Background(), infisical: server, unwritableTargets: map[string]bool{}, unreadableTargets: map[string]bool{}, strictTargets: map[string]bool{}, failingWrites: map[string]bool{}}

	beforeWrite := func(obj client.Object, dryRun bool) error {
		if _, isSecret := obj.(*corev1.Secret); !isSecret {
			return nil
		}
		if env.unwritableTargets[obj.GetName()] || (!dryRun && env.failingWrites[obj.GetName()]) {
			return fmt.Errorf("secrets %q is forbidden", obj.GetName())
		}
		if secret := obj.(*corev1.Secret); env.strictTargets[secret.Name] && len(secret.Data) > 0 && secret.Data[corev1.TLSCertKey] == nil {
			return fmt.Errorf("secrets %q is invalid: data[tls.crt]: Required value", secret.Name)
		}
		if _, labelled := obj.GetLabels()[env.requiredSecretLabel]; env.requiredSecretLabel != "" && !labelled {
			return fmt.Errorf("secrets %q is denied by a policy: label %q is required", obj.GetName(), env.requiredSecretLabel)
		}
		return nil
	}

	env.client = fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(append(objects, connection, infisicalAuth)...).
		WithStatusSubresource(&v1beta1.InfisicalDynamicSecretLease{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				leaseCRD, isLease := obj.(*v1beta1.InfisicalDynamicSecretLease)
				if isLease && env.afterRenewal != nil && leaseCRD.Status.Lease != nil && leaseCRD.Status.Lease.LastRenewedAt != nil {
					hook := env.afterRenewal
					env.afterRenewal = nil
					hook()
				}
				return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, isSecret := obj.(*corev1.Secret); isSecret && env.unreadableTargets[key.Name] {
					return fmt.Errorf("secrets %q is forbidden", key.Name)
				}
				return c.Get(ctx, key, obj, opts...)
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				options := &client.CreateOptions{}
				options.ApplyOptions(opts)
				if err := beforeWrite(obj, len(options.DryRun) > 0); err != nil {
					return err
				}
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				options := &client.UpdateOptions{}
				options.ApplyOptions(opts)
				if err := beforeWrite(obj, len(options.DryRun) > 0); err != nil {
					return err
				}
				return c.Update(ctx, obj, opts...)
			},
		}).
		Build()

	authCache, err := cache.NewAuthCache()
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(authCache.Cleanup)
	resolver := auth.NewAuthStrategyResolverForTesting(env.client, authCache, map[v1beta1.InfisicalAuthMethod]auth.InfisicalAuthStrategy{
		v1beta1.UniversalAuth: fakeAuthStrategy{},
	})

	projectIDCache, err := cache.NewResourceCache[string](time.Minute)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(projectIDCache.Cleanup)

	env.handler = svc.NewInfisicalDynamicSecretLeaseHandler(env.client, env.client, scheme, false, resolver, projectIDCache, logr.Discard())
	return env
}

func target(name string) v1beta1.LeaseTarget {
	return v1beta1.LeaseTarget{Name: name, Namespace: namespace, CreationPolicy: v1beta1.CreationPolicyOwner}
}

func dynamicSecret(name string) v1beta1.DynamicSecretReference {
	return v1beta1.DynamicSecretReference{ProjectSlug: projectSlug, EnvironmentSlug: "dev", SecretPath: "/databases", Name: name}
}

// createLeaseCRD stores a resource that leases the "postgres" dynamic secret, with
// defaulted lease options, as the API server would.
func (e *testEnv) createLeaseCRD(targets []v1beta1.LeaseTarget, mutate ...func(*v1beta1.InfisicalDynamicSecretLease)) *v1beta1.InfisicalDynamicSecretLease {
	leaseCRD := &v1beta1.InfisicalDynamicSecretLease{
		ObjectMeta: metav1.ObjectMeta{Name: "lease", Namespace: namespace},
		Spec: v1beta1.InfisicalDynamicSecretLeaseSpec{
			InfisicalAuthRef: v1beta1.NamespacedName{Name: "auth", Namespace: namespace},
			LeaseOptions:     v1beta1.LeaseOptions{RevocationPolicy: v1beta1.LeaseRevocationPolicyRevoke},
			DynamicSecret:    dynamicSecret("postgres"),
			Targets:          targets,
		},
	}
	for _, fn := range mutate {
		fn(leaseCRD)
	}

	Expect(e.client.Create(e.ctx, leaseCRD)).To(Succeed())
	return e.get(leaseCRD)
}

func (e *testEnv) get(leaseCRD *v1beta1.InfisicalDynamicSecretLease) *v1beta1.InfisicalDynamicSecretLease {
	latest := &v1beta1.InfisicalDynamicSecretLease{}
	Expect(e.client.Get(e.ctx, client.ObjectKeyFromObject(leaseCRD), latest)).To(Succeed())
	return latest
}

// sync runs a sync on the stored resource and returns the stored resource afterwards.
func (e *testEnv) sync(leaseCRD *v1beta1.InfisicalDynamicSecretLease) (*v1beta1.InfisicalDynamicSecretLease, error) {
	_, err := e.handler.SyncLease(e.ctx, e.get(leaseCRD))
	return e.get(leaseCRD), err
}

func (e *testEnv) mustSync(leaseCRD *v1beta1.InfisicalDynamicSecretLease) *v1beta1.InfisicalDynamicSecretLease {
	synced, err := e.sync(leaseCRD)
	Expect(err).NotTo(HaveOccurred())
	return synced
}

// ageLease moves the stored lease in time: it was created age ago and expires in untilExpiry.
func (e *testEnv) ageLease(leaseCRD *v1beta1.InfisicalDynamicSecretLease, age, untilExpiry time.Duration) {
	e.updateLeaseStatus(leaseCRD, func(lease *v1beta1.DynamicSecretLeaseStatus) {
		lease.CreationTimestamp = metav1.NewTime(time.Now().Add(-age))
		lease.ExpiresAt = metav1.NewTime(time.Now().Add(untilExpiry))
	})
}

// syncThenBlockWorkerTarget syncs a lease to the targets api-credentials and
// worker-credentials, then deletes the second one and makes it unwritable, so the lease
// has to be replaced but can't be.
func (e *testEnv) syncThenBlockWorkerTarget() *v1beta1.InfisicalDynamicSecretLease {
	GinkgoHelper()
	leaseCRD := e.mustSync(e.createLeaseCRD([]v1beta1.LeaseTarget{target("api-credentials"), target("worker-credentials")}))
	Expect(e.client.Delete(e.ctx, e.secret("worker-credentials"))).To(Succeed())
	e.unwritableTargets["worker-credentials"] = true
	return leaseCRD
}

// updateLeaseStatus changes the lease on the stored status.
func (e *testEnv) updateLeaseStatus(leaseCRD *v1beta1.InfisicalDynamicSecretLease, mutate func(*v1beta1.DynamicSecretLeaseStatus)) {
	latest := e.get(leaseCRD)
	mutate(latest.Status.Lease)
	Expect(e.client.Status().Update(e.ctx, latest)).To(Succeed())
}

func (e *testEnv) secret(name string) *corev1.Secret {
	secret := &corev1.Secret{}
	Expect(e.client.Get(e.ctx, types.NamespacedName{Namespace: namespace, Name: name}, secret)).To(Succeed())
	return secret
}

func (e *testEnv) secretExists(name string) bool {
	err := e.client.Get(e.ctx, types.NamespacedName{Namespace: namespace, Name: name}, &corev1.Secret{})
	return err == nil
}

// credentials returns the credentials Infisical handed out for a lease, as Secret data.
func (e *testEnv) credentials(leaseID string) map[string][]byte {
	for _, lease := range e.infisical.Leases() {
		if lease.ID == leaseID {
			data := map[string][]byte{}
			for key, value := range lease.Credentials {
				data[key] = []byte(value.(string))
			}
			return data
		}
	}
	Fail(fmt.Sprintf("lease %s doesn't exist in Infisical", leaseID))
	return nil
}

func (e *testEnv) leaseIDs() []string {
	ids := []string{}
	for _, lease := range e.infisical.Leases() {
		ids = append(ids, lease.ID)
	}
	return ids
}

// countLeaseRequests returns how many requests of the given kind ("renew" or "revoke")
// were made for existing leases.
func (e *testEnv) countLeaseRequests(kind string) int {
	count := 0
	for _, request := range e.infisical.Requests() {
		method, path, _ := strings.Cut(request, " ")
		if !strings.HasPrefix(path, leaseReqPrefix) {
			continue
		}
		isRenew := method == "POST" && strings.HasSuffix(path, "/renew")
		isRevoke := method == "DELETE"
		if (kind == "renew" && isRenew) || (kind == "revoke" && isRevoke) {
			count++
		}
	}
	return count
}

// autoReloadDeployment returns a Deployment that consumes the Secret and opted into auto-reload.
func autoReloadDeployment(name, secretName string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   namespace,
			Annotations: map[string]string{kubetarget.AutoReloadAnnotation: "true"},
		},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:    "app",
						EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: secretName}}}},
					}},
				},
			},
		},
	}
}

// deployedVersion returns the version of the Secret the pods of the Deployment were last deployed on.
func (e *testEnv) deployedVersion(name, secretName string) string {
	deployment := &appsv1.Deployment{}
	Expect(e.client.Get(e.ctx, types.NamespacedName{Namespace: namespace, Name: name}, deployment)).To(Succeed())
	return deployment.Spec.Template.Annotations[util.ComputeManagedSecretAnnotation(secretName)]
}

func condition(leaseCRD *v1beta1.InfisicalDynamicSecretLease, conditionType string) *metav1.Condition {
	return meta.FindStatusCondition(leaseCRD.Status.Conditions, conditionType)
}

var _ = Describe("SyncLease", func() {
	It("creates a lease and writes its credentials to every target", func() {
		env := newTestEnv()
		orphan := target("worker-credentials")
		orphan.CreationPolicy = v1beta1.CreationPolicyOrphan
		orphan.SecretType = corev1.SecretTypeBasicAuth
		leaseCRD := env.createLeaseCRD([]v1beta1.LeaseTarget{target("api-credentials"), orphan})

		nextCheckAfter, err := env.handler.SyncLease(env.ctx, env.get(leaseCRD))
		Expect(err).NotTo(HaveOccurred())
		leaseCRD = env.get(leaseCRD)

		Expect(env.leaseIDs()).To(HaveLen(1))
		lease := leaseCRD.Status.Lease
		Expect(lease).NotTo(BeNil())
		Expect(lease.ID).To(Equal(env.leaseIDs()[0]))
		Expect(lease.Version).To(BeEquivalentTo(1))
		Expect(lease.Written).To(BeTrue())
		Expect(lease.LastRenewedAt).To(BeNil())
		Expect(lease.DynamicSecret).To(Equal(dynamicSecret("postgres")))
		Expect(lease.ExpiresAt.Sub(lease.CreationTimestamp.Time)).To(Equal(time.Hour))
		Expect(leaseCRD.Status.DynamicSecretID).NotTo(BeEmpty())
		Expect(leaseCRD.Status.MaxTTL).To(BeEmpty())

		for _, name := range []string{"api-credentials", "worker-credentials"} {
			secret := env.secret(name)
			Expect(secret.Data).To(Equal(env.credentials(lease.ID)))
			Expect(secret.Annotations).To(HaveKeyWithValue(constants.LEASE_ID_ANNOTATION, lease.ID))
			Expect(secret.Annotations).To(HaveKey(constants.SECRET_VERSION_ANNOTATION))
		}
		Expect(env.secret("api-credentials").OwnerReferences).To(HaveLen(1))
		Expect(env.secret("api-credentials").OwnerReferences[0].Name).To(Equal(leaseCRD.Name))
		Expect(env.secret("worker-credentials").OwnerReferences).To(BeEmpty())
		Expect(env.secret("worker-credentials").Type).To(Equal(corev1.SecretTypeBasicAuth))

		Expect(leaseCRD.Status.Error).To(BeFalse())
		Expect(leaseCRD.Status.ObservedGeneration).To(Equal(leaseCRD.Generation))
		Expect(condition(leaseCRD, svc.ConditionLastReconcileStatus).Status).To(Equal(metav1.ConditionTrue))
		Expect(condition(leaseCRD, svc.ConditionLastReconcileAuthMethod).Message).To(Equal(string(v1beta1.UniversalAuth)))
		Expect(condition(leaseCRD, svc.ConditionLastSuccessfulReconcileAt)).NotTo(BeNil())
		Expect(condition(leaseCRD, svc.ConditionAutoRedeployReady).Message).To(Equal("0 deployments were redeployed due to secret changes"))

		// A one hour lease is checked again after 40% of it, capped at five minutes.
		Expect(nextCheckAfter).To(Equal(5 * time.Minute))
	})

	It("keeps the lease while it is valid and every target holds it", func() {
		env := newTestEnv()
		leaseCRD := env.mustSync(env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")}))
		before := env.secret("credentials")

		synced := env.mustSync(leaseCRD)

		Expect(synced.Status.Lease.ID).To(Equal(leaseCRD.Status.Lease.ID))
		Expect(env.infisical.CountRequests(createLeaseReq)).To(Equal(1))
		Expect(env.countLeaseRequests("renew")).To(BeZero())
		Expect(env.secret("credentials").ResourceVersion).To(Equal(before.ResourceVersion))
	})

	It("looks up the slug of a project given by ID once", func() {
		env := newTestEnv()
		leaseCRD := env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")}, func(leaseCRD *v1beta1.InfisicalDynamicSecretLease) {
			leaseCRD.Spec.DynamicSecret.ProjectSlug = ""
			leaseCRD.Spec.DynamicSecret.ProjectId = projectID
		})

		leaseCRD = env.mustSync(leaseCRD)
		Expect(env.client.Delete(env.ctx, env.secret("credentials"))).To(Succeed())
		leaseCRD = env.mustSync(leaseCRD)

		Expect(env.leaseIDs()).To(HaveLen(2))
		Expect(leaseCRD.Status.Lease.DynamicSecret.ProjectId).To(Equal(projectID))
		Expect(env.infisical.CountRequests("GET /api/v1/projects/" + projectID)).To(Equal(1))
	})

	Describe("renewing", func() {
		// closeToExpiry moves the lease to ten minutes before the end of its hour.
		closeToExpiry := func(env *testEnv, leaseCRD *v1beta1.InfisicalDynamicSecretLease) {
			env.ageLease(leaseCRD, 50*time.Minute, 10*time.Minute)
		}

		It("renews the lease when it is close to its expiry, without touching the targets", func() {
			env := newTestEnv(autoReloadDeployment("app", "credentials"))
			leaseCRD := env.mustSync(env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")}))
			before := env.secret("credentials")
			deployedBefore := env.deployedVersion("app", "credentials")
			closeToExpiry(env, leaseCRD)

			synced := env.mustSync(leaseCRD)

			Expect(env.countLeaseRequests("renew")).To(Equal(1))
			Expect(env.infisical.CountRequests(createLeaseReq)).To(Equal(1))
			Expect(synced.Status.Lease.ID).To(Equal(leaseCRD.Status.Lease.ID))
			Expect(synced.Status.Lease.LastRenewedAt).NotTo(BeNil())
			// Infisical extends the lease by its TTL of one hour.
			Expect(synced.Status.Lease.ExpiresAt.Time).To(BeTemporally("~", env.infisical.Leases()[0].ExpireAt, time.Second))
			Expect(time.Until(synced.Status.Lease.ExpiresAt.Time)).To(BeNumerically(">", time.Hour))

			Expect(env.secret("credentials").ResourceVersion).To(Equal(before.ResourceVersion))
			Expect(env.deployedVersion("app", "credentials")).To(Equal(deployedBefore))
			// The condition counts the workloads consuming the targets, not the redeploys of this reconcile.
			Expect(condition(synced, svc.ConditionAutoRedeployReady).Message).To(Equal("1 deployments were redeployed due to secret changes"))
		})

		It("doesn't renew a lease that still has most of its lifetime left", func() {
			env := newTestEnv()
			leaseCRD := env.mustSync(env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")}))
			env.ageLease(leaseCRD, 30*time.Minute, 30*time.Minute)

			env.mustSync(leaseCRD)

			Expect(env.countLeaseRequests("renew")).To(BeZero())
		})

		It("renews with the configured TTL", func() {
			env := newTestEnv()
			leaseCRD := env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")}, func(leaseCRD *v1beta1.InfisicalDynamicSecretLease) {
				leaseCRD.Spec.LeaseOptions.TTL = "30m"
			})
			leaseCRD = env.mustSync(leaseCRD)
			Expect(leaseCRD.Status.Lease.ExpiresAt.Sub(leaseCRD.Status.Lease.CreationTimestamp.Time)).To(Equal(30 * time.Minute))
			expiryBefore := env.infisical.Leases()[0].ExpireAt
			env.ageLease(leaseCRD, 28*time.Minute, 2*time.Minute)

			env.mustSync(leaseCRD)

			Expect(env.infisical.Leases()[0].ExpireAt).To(BeTemporally("==", expiryBefore.Add(30*time.Minute)))
		})

		It("replaces the lease when a target is deleted while it is renewed, before redeploying workloads", func() {
			env := newTestEnv(autoReloadDeployment("app", "credentials"))
			leaseCRD := env.mustSync(env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")}))
			closeToExpiry(env, leaseCRD)
			env.afterRenewal = func() {
				Expect(env.client.Delete(env.ctx, env.secret("credentials"))).To(Succeed())
			}

			synced := env.mustSync(leaseCRD)

			Expect(env.countLeaseRequests("renew")).To(Equal(1))
			Expect(synced.Status.Lease.ID).NotTo(Equal(leaseCRD.Status.Lease.ID))
			Expect(env.secret("credentials").Data).To(Equal(env.credentials(synced.Status.Lease.ID)))
			// The workload runs on the credentials of the target that exists.
			Expect(env.deployedVersion("app", "credentials")).To(Equal(env.secret("credentials").Annotations[constants.SECRET_VERSION_ANNOTATION]))
		})

		It("replaces the lease when Infisical refuses to renew it", func() {
			env := newTestEnv(autoReloadDeployment("app", "credentials"))
			leaseCRD := env.mustSync(env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")}))
			closeToExpiry(env, leaseCRD)
			// Infisical removes a lease when it revokes it at its expiry.
			env.infisical.ExpireLease(leaseCRD.Status.Lease.ID)

			synced := env.mustSync(leaseCRD)

			Expect(env.countLeaseRequests("renew")).To(Equal(1))
			Expect(synced.Status.Lease.ID).NotTo(Equal(leaseCRD.Status.Lease.ID))
			Expect(env.secret("credentials").Data).To(Equal(env.credentials(synced.Status.Lease.ID)))
			Expect(env.deployedVersion("app", "credentials")).To(Equal(env.secret("credentials").Annotations[constants.SECRET_VERSION_ANNOTATION]))
		})

		It("fails without replacing the lease when the renewal fails for another reason", func() {
			env := newTestEnv()
			leaseCRD := env.mustSync(env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")}))
			closeToExpiry(env, leaseCRD)
			// A Retry-After this long isn't waited for inside the reconcile.
			env.infisical.RateLimit("POST "+leaseReqPrefix, 1, 60)

			synced, err := env.sync(leaseCRD)

			var rateLimitErr *api.TooManyRequestsError
			Expect(errors.As(err, &rateLimitErr)).To(BeTrue())
			Expect(env.infisical.CountRequests(createLeaseReq)).To(Equal(1))
			Expect(synced.Status.Lease.ID).To(Equal(leaseCRD.Status.Lease.ID))
			Expect(synced.Status.Error).To(BeTrue())
		})
	})

	Describe("replacing", func() {
		// expectReplaced checks that a sync replaced the lease with a new one that every
		// target holds, and left the replaced lease alone.
		expectReplaced := func(env *testEnv, leaseCRD *v1beta1.InfisicalDynamicSecretLease, targets ...string) *v1beta1.InfisicalDynamicSecretLease {
			GinkgoHelper()
			replacedID := leaseCRD.Status.Lease.ID

			synced := env.mustSync(leaseCRD)

			newID := synced.Status.Lease.ID
			Expect(newID).NotTo(Equal(replacedID))
			Expect(synced.Status.Lease.Written).To(BeTrue())
			for _, name := range targets {
				Expect(env.secret(name).Data).To(Equal(env.credentials(newID)))
				Expect(env.secret(name).Annotations).To(HaveKeyWithValue(constants.LEASE_ID_ANNOTATION, newID))
			}
			// The replaced lease expires at its own TTL, so pods that haven't restarted keep working.
			Expect(env.infisical.LeaseExists(replacedID)).To(BeTrue())
			Expect(env.countLeaseRequests("revoke")).To(BeZero())
			return synced
		}

		It("replaces the lease when a target is missing", func() {
			env := newTestEnv()
			leaseCRD := env.mustSync(env.createLeaseCRD([]v1beta1.LeaseTarget{target("api-credentials"), target("worker-credentials")}))
			Expect(env.client.Delete(env.ctx, env.secret("worker-credentials"))).To(Succeed())

			expectReplaced(env, leaseCRD, "api-credentials", "worker-credentials")
		})

		It("replaces the lease when a target was edited by hand", func() {
			env := newTestEnv()
			leaseCRD := env.mustSync(env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")}))
			secret := env.secret("credentials")
			secret.Data["DB_PASSWORD"] = []byte("edited")
			Expect(env.client.Update(env.ctx, secret)).To(Succeed())

			expectReplaced(env, leaseCRD, "credentials")
		})

		It("replaces the lease when a target is added", func() {
			env := newTestEnv()
			leaseCRD := env.mustSync(env.createLeaseCRD([]v1beta1.LeaseTarget{target("api-credentials")}))
			leaseCRD.Spec.Targets = append(leaseCRD.Spec.Targets, target("worker-credentials"))
			Expect(env.client.Update(env.ctx, leaseCRD)).To(Succeed())

			expectReplaced(env, leaseCRD, "api-credentials", "worker-credentials")
		})

		It("replaces the lease when a target holds another lease", func() {
			env := newTestEnv()
			leaseCRD := env.mustSync(env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")}))
			secret := env.secret("credentials")
			secret.Annotations[constants.LEASE_ID_ANNOTATION] = "another-lease"
			Expect(env.client.Update(env.ctx, secret)).To(Succeed())

			expectReplaced(env, leaseCRD, "credentials")
		})

		It("replaces the lease when spec.dynamicSecret changes", func() {
			env := newTestEnv()
			env.infisical.AddDynamicSecret(fakeinfisical.DynamicSecret{ProjectSlug: projectSlug, Environment: "dev", SecretPath: "/databases", Name: "mysql"})
			leaseCRD := env.mustSync(env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")}))
			leaseCRD.Spec.DynamicSecret = dynamicSecret("mysql")
			Expect(env.client.Update(env.ctx, leaseCRD)).To(Succeed())

			synced := expectReplaced(env, leaseCRD, "credentials")

			Expect(synced.Status.Lease.DynamicSecret).To(Equal(dynamicSecret("mysql")))
			Expect(synced.Status.DynamicSecretID).NotTo(Equal(leaseCRD.Status.DynamicSecretID))
			Expect(env.infisical.Leases()[1].DynamicSecretName).To(Equal("mysql"))
		})

		It("replaces the lease when it has expired", func() {
			env := newTestEnv()
			leaseCRD := env.mustSync(env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")}))
			env.updateLeaseStatus(leaseCRD, func(lease *v1beta1.DynamicSecretLeaseStatus) {
				lease.ExpiresAt = metav1.NewTime(time.Now().Add(-time.Second))
			})

			expectReplaced(env, leaseCRD, "credentials")
			Expect(env.countLeaseRequests("renew")).To(BeZero())
		})

		It("replaces the lease when it is close to the max TTL of the dynamic secret", func() {
			env := newTestEnv()
			env.infisical.AddDynamicSecret(fakeinfisical.DynamicSecret{ProjectSlug: projectSlug, Environment: "dev", SecretPath: "/databases", Name: "capped", MaxTTL: 10 * time.Hour})
			leaseCRD := env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")}, func(leaseCRD *v1beta1.InfisicalDynamicSecretLease) {
				leaseCRD.Spec.DynamicSecret = dynamicSecret("capped")
			})
			leaseCRD = env.mustSync(leaseCRD)
			Expect(leaseCRD.Status.MaxTTL).To(Equal("10h"))

			// With more than 40% of the max TTL left, the lease is kept.
			env.ageLease(leaseCRD, 5*time.Hour, time.Hour)
			Expect(env.mustSync(leaseCRD).Status.Lease.ID).To(Equal(leaseCRD.Status.Lease.ID))

			env.ageLease(leaseCRD, 7*time.Hour, time.Hour)
			expectReplaced(env, leaseCRD, "credentials")
		})

		It("redeploys the workloads that consume a target", func() {
			env := newTestEnv(autoReloadDeployment("api", "api-credentials"), autoReloadDeployment("worker", "worker-credentials"))
			leaseCRD := env.mustSync(env.createLeaseCRD([]v1beta1.LeaseTarget{target("api-credentials"), target("worker-credentials")}))
			firstVersion := env.secret("api-credentials").Annotations[constants.SECRET_VERSION_ANNOTATION]
			Expect(env.deployedVersion("api", "api-credentials")).To(Equal(firstVersion))
			Expect(env.deployedVersion("worker", "worker-credentials")).To(Equal(firstVersion))
			Expect(condition(leaseCRD, svc.ConditionAutoRedeployReady).Message).To(Equal("2 deployments were redeployed due to secret changes"))

			Expect(env.client.Delete(env.ctx, env.secret("api-credentials"))).To(Succeed())
			synced := expectReplaced(env, leaseCRD, "api-credentials", "worker-credentials")

			newVersion := env.secret("api-credentials").Annotations[constants.SECRET_VERSION_ANNOTATION]
			Expect(newVersion).NotTo(Equal(firstVersion))
			Expect(env.deployedVersion("api", "api-credentials")).To(Equal(newVersion))
			Expect(env.deployedVersion("worker", "worker-credentials")).To(Equal(newVersion))
			Expect(condition(synced, svc.ConditionAutoRedeployReady).Message).To(Equal("2 deployments were redeployed due to secret changes"))
		})
	})

	Describe("when a target can't be written", func() {
		It("doesn't create a lease or write the other targets", func() {
			env := newTestEnv()
			leaseCRD := env.createLeaseCRD([]v1beta1.LeaseTarget{target("api-credentials"), target("worker-credentials")})
			env.unwritableTargets["worker-credentials"] = true

			for range 3 {
				nextCheckAfter, err := env.handler.SyncLease(env.ctx, env.get(leaseCRD))

				Expect(err).To(MatchError(svc.ErrTargetsUnavailable))
				Expect(err).To(MatchError(ContainSubstring("unable to write target default/worker-credentials")))
				// No lease has to be kept alive, so the caller backs off.
				Expect(nextCheckAfter).To(BeZero())
			}

			Expect(env.infisical.CountRequests(createLeaseReq)).To(BeZero())
			// Checking whether a target can be written doesn't store it.
			Expect(env.secretExists("api-credentials")).To(BeFalse())
			synced := env.get(leaseCRD)
			Expect(synced.Status.Lease).To(BeNil())
			Expect(synced.Status.Error).To(BeTrue())
			Expect(condition(synced, svc.ConditionLastReconcileStatus).Message).To(ContainSubstring("default/worker-credentials"))
		})

		It("keeps the lease that is in use instead of creating a new one on every retry", func() {
			env := newTestEnv()
			leaseCRD := env.syncThenBlockWorkerTarget()

			for range 3 {
				nextCheckAfter, err := env.handler.SyncLease(env.ctx, env.get(leaseCRD))

				Expect(err).To(MatchError(svc.ErrTargetsUnavailable))
				// The lease is checked as on a successful sync, so it is renewed in time.
				Expect(nextCheckAfter).To(Equal(5 * time.Minute))
			}

			Expect(env.infisical.CountRequests(createLeaseReq)).To(Equal(1))
			Expect(env.countLeaseRequests("revoke")).To(BeZero())
			synced := env.get(leaseCRD)
			Expect(synced.Status.Lease.ID).To(Equal(leaseCRD.Status.Lease.ID))
			Expect(env.secret("api-credentials").Data).To(Equal(env.credentials(leaseCRD.Status.Lease.ID)))
		})

		It("renews the lease that is in use when it is close to its expiry", func() {
			env := newTestEnv()
			leaseCRD := env.syncThenBlockWorkerTarget()
			env.ageLease(leaseCRD, 55*time.Minute, 5*time.Minute)

			synced, err := env.sync(leaseCRD)

			Expect(err).To(MatchError(svc.ErrTargetsUnavailable))
			Expect(env.countLeaseRequests("renew")).To(Equal(1))
			Expect(env.infisical.CountRequests(createLeaseReq)).To(Equal(1))
			Expect(synced.Status.Lease.ID).To(Equal(leaseCRD.Status.Lease.ID))
			Expect(synced.Status.Lease.LastRenewedAt).NotTo(BeNil())
		})

		It("replaces the lease once the target can be written again", func() {
			env := newTestEnv(autoReloadDeployment("worker", "worker-credentials"))
			leaseCRD := env.syncThenBlockWorkerTarget()
			_, err := env.sync(leaseCRD)
			Expect(err).To(HaveOccurred())
			delete(env.unwritableTargets, "worker-credentials")

			synced := env.mustSync(leaseCRD)

			Expect(synced.Status.Lease.ID).NotTo(Equal(leaseCRD.Status.Lease.ID))
			Expect(env.infisical.CountRequests(createLeaseReq)).To(Equal(2))
			for _, name := range []string{"api-credentials", "worker-credentials"} {
				Expect(env.secret(name).Data).To(Equal(env.credentials(synced.Status.Lease.ID)))
			}
			Expect(env.deployedVersion("worker", "worker-credentials")).To(Equal(env.secret("worker-credentials").Annotations[constants.SECRET_VERSION_ANNOTATION]))
		})

		It("checks the targets with the labels they are written with", func() {
			env := newTestEnv()
			env.requiredSecretLabel = "team"
			labelled := target("credentials")
			labelled.Metadata = &v1beta1.SecretTargetMetadata{Labels: map[string]string{"team": "payments"}}
			leaseCRD := env.createLeaseCRD([]v1beta1.LeaseTarget{labelled})

			synced := env.mustSync(leaseCRD)

			Expect(env.secret("credentials").Labels).To(HaveKeyWithValue("team", "payments"))
			Expect(env.secret("credentials").Data).To(Equal(env.credentials(synced.Status.Lease.ID)))
		})

		It("reports a renewal of the kept lease that fails", func() {
			env := newTestEnv()
			leaseCRD := env.syncThenBlockWorkerTarget()
			env.ageLease(leaseCRD, 55*time.Minute, 5*time.Minute)
			env.infisical.RateLimit("POST "+leaseReqPrefix, 1, 60)

			_, err := env.sync(leaseCRD)

			// The caller needs the error of the renewal to act on it: wait for a rate limit
			// to pass, or log in again when the access token was rejected.
			Expect(err).To(MatchError(svc.ErrTargetsUnavailable))
			var rateLimited *api.TooManyRequestsError
			Expect(errors.As(err, &rateLimited)).To(BeTrue())
			Expect(err).To(MatchError(ContainSubstring("unable to renew lease " + leaseCRD.Status.Lease.ID)))
		})

		It("still revokes a lease that was never written to a target", func() {
			env := newTestEnv()
			leaseCRD := env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")})
			// The write fails, and the lease can't be revoked right away either.
			env.failingWrites["credentials"] = true
			env.infisical.RateLimit("DELETE "+leaseReqPrefix, 1, 60)
			failed, err := env.sync(leaseCRD)
			Expect(err).To(HaveOccurred())
			Expect(failed.Status.Lease.Written).To(BeFalse())
			env.unwritableTargets["credentials"] = true

			synced, err := env.sync(leaseCRD)

			Expect(err).To(MatchError(svc.ErrTargetsUnavailable))
			Expect(env.infisical.LeaseExists(failed.Status.Lease.ID)).To(BeFalse())
			Expect(synced.Status.Lease).To(BeNil())
			Expect(env.infisical.CountRequests(createLeaseReq)).To(Equal(1))
		})

		It("renews the lease that is in use while a target can't be read", func() {
			env := newTestEnv()
			leaseCRD := env.mustSync(env.createLeaseCRD([]v1beta1.LeaseTarget{target("api-credentials"), target("worker-credentials")}))
			env.unreadableTargets["worker-credentials"] = true
			env.ageLease(leaseCRD, 55*time.Minute, 5*time.Minute)

			nextCheckAfter, err := env.handler.SyncLease(env.ctx, env.get(leaseCRD))

			Expect(err).To(MatchError(svc.ErrTargetsUnavailable))
			Expect(err).To(MatchError(ContainSubstring("worker-credentials")))
			Expect(nextCheckAfter).To(BeNumerically(">", 0))
			Expect(env.countLeaseRequests("renew")).To(Equal(1))
			Expect(env.infisical.CountRequests(createLeaseReq)).To(Equal(1))
			Expect(env.get(leaseCRD).Status.Lease.LastRenewedAt).NotTo(BeNil())
		})

		It("doesn't create a lease when the renewal is refused and a target can't be written", func() {
			env := newTestEnv()
			leaseCRD := env.mustSync(env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")}))
			env.ageLease(leaseCRD, 55*time.Minute, 5*time.Minute)
			env.infisical.ExpireLease(leaseCRD.Status.Lease.ID)
			env.unwritableTargets["credentials"] = true

			for range 3 {
				_, err := env.sync(leaseCRD)
				Expect(err).To(MatchError(svc.ErrTargetsUnavailable))
			}

			Expect(env.infisical.CountRequests(createLeaseReq)).To(Equal(1))
		})

		It("leaves a target to the older resource that writes to it", func() {
			env := newTestEnv()
			named := func(name string) func(*v1beta1.InfisicalDynamicSecretLease) {
				return func(leaseCRD *v1beta1.InfisicalDynamicSecretLease) { leaseCRD.Name = name }
			}
			// Created in the same second, so the name decides which one is the older.
			older := env.createLeaseCRD([]v1beta1.LeaseTarget{target("shared")}, named("a-lease"))
			newer := env.createLeaseCRD([]v1beta1.LeaseTarget{target("shared"), target("own")}, named("b-lease"))

			for range 3 {
				_, err := env.sync(newer)
				Expect(err).To(MatchError(svc.ErrTargetsUnavailable))
				Expect(err).To(MatchError(ContainSubstring("unable to write target default/shared: InfisicalDynamicSecretLease default/a-lease writes to it already")))
			}
			Expect(env.infisical.CountRequests(createLeaseReq)).To(BeZero())
			Expect(env.secretExists("own")).To(BeFalse())

			synced := env.mustSync(older)
			Expect(env.secret("shared").Data).To(Equal(env.credentials(synced.Status.Lease.ID)))

			// The write of the older resource doesn't make the newer one take the target over.
			_, err := env.sync(newer)
			Expect(err).To(MatchError(svc.ErrTargetsUnavailable))
			Expect(env.infisical.CountRequests(createLeaseReq)).To(Equal(1))
		})

		It("doesn't leave a target to an older resource with an invalid spec", func() {
			env := newTestEnv()
			env.createLeaseCRD([]v1beta1.LeaseTarget{target("shared")}, func(leaseCRD *v1beta1.InfisicalDynamicSecretLease) {
				leaseCRD.Name = "a-lease"
				leaseCRD.Spec.DynamicSecret.Name = ""
			})
			valid := env.createLeaseCRD([]v1beta1.LeaseTarget{target("shared")}, func(leaseCRD *v1beta1.InfisicalDynamicSecretLease) {
				leaseCRD.Name = "b-lease"
			})

			synced := env.mustSync(valid)

			Expect(env.secret("shared").Data).To(Equal(env.credentials(synced.Status.Lease.ID)))
		})

		It("writes no target and revokes the lease when a target rejects the credentials", func() {
			env := newTestEnv(autoReloadDeployment("api", "api-credentials"))
			leaseCRD := env.createLeaseCRD([]v1beta1.LeaseTarget{target("api-credentials"), target("tls-credentials")})
			env.strictTargets["tls-credentials"] = true

			synced, err := env.sync(leaseCRD)

			Expect(err).To(MatchError(svc.ErrTargetsUnavailable))
			Expect(err).To(MatchError(ContainSubstring("unable to write target default/tls-credentials")))
			Expect(env.infisical.CountRequests(createLeaseReq)).To(Equal(1))
			Expect(env.leaseIDs()).To(BeEmpty())
			Expect(synced.Status.Lease).To(BeNil())
			Expect(env.secretExists("api-credentials")).To(BeFalse())
			Expect(env.deployedVersion("api", "api-credentials")).To(BeEmpty())
		})

		It("keeps and renews the lease in use when a target rejects the credentials of a new one", func() {
			env := newTestEnv()
			leaseCRD := env.mustSync(env.createLeaseCRD([]v1beta1.LeaseTarget{target("api-credentials"), target("tls-credentials")}))
			Expect(env.client.Delete(env.ctx, env.secret("tls-credentials"))).To(Succeed())
			env.strictTargets["tls-credentials"] = true
			env.ageLease(leaseCRD, 55*time.Minute, 5*time.Minute)

			nextCheckAfter, err := env.handler.SyncLease(env.ctx, env.get(leaseCRD))

			Expect(err).To(MatchError(svc.ErrTargetsUnavailable))
			Expect(nextCheckAfter).To(BeNumerically(">", 0))
			// The lease created for the replacement is revoked, the one in use is renewed.
			Expect(env.leaseIDs()).To(Equal([]string{leaseCRD.Status.Lease.ID}))
			Expect(env.countLeaseRequests("renew")).To(Equal(1))
			synced := env.get(leaseCRD)
			Expect(synced.Status.Lease.ID).To(Equal(leaseCRD.Status.Lease.ID))
			Expect(synced.Status.Lease.LastRenewedAt).NotTo(BeNil())
			Expect(env.secret("api-credentials").Data).To(Equal(env.credentials(leaseCRD.Status.Lease.ID)))
		})

		It("doesn't create a lease for an immutable target", func() {
			env := newTestEnv(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: namespace},
				Immutable:  ptr.To(true),
			})
			leaseCRD := env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")})

			_, err := env.sync(leaseCRD)

			Expect(err).To(MatchError(ContainSubstring("unable to write target default/credentials: the secret is immutable")))
			Expect(env.infisical.CountRequests(createLeaseReq)).To(BeZero())
		})
	})

	Describe("when writing a target fails after the lease was created", func() {
		It("keeps the lease when another target was written, without redeploying workloads", func() {
			env := newTestEnv(autoReloadDeployment("api", "api-credentials"))
			leaseCRD := env.createLeaseCRD([]v1beta1.LeaseTarget{target("api-credentials"), target("worker-credentials")})
			env.failingWrites["worker-credentials"] = true

			synced, err := env.sync(leaseCRD)

			Expect(err).To(MatchError(ContainSubstring("unable to write target default/worker-credentials")))
			// The lease isn't revoked, so the target that was written doesn't hold dead credentials.
			Expect(env.leaseIDs()).To(HaveLen(1))
			Expect(env.countLeaseRequests("revoke")).To(BeZero())
			Expect(synced.Status.Lease.ID).To(Equal(env.leaseIDs()[0]))
			Expect(synced.Status.Lease.Written).To(BeTrue())
			Expect(env.secret("api-credentials").Data).To(Equal(env.credentials(synced.Status.Lease.ID)))
			Expect(env.secretExists("worker-credentials")).To(BeFalse())

			// Workloads are only redeployed once every target is written.
			Expect(env.deployedVersion("api", "api-credentials")).To(BeEmpty())

			Expect(synced.Status.Error).To(BeTrue())
			Expect(condition(synced, svc.ConditionLastReconcileStatus).Status).To(Equal(metav1.ConditionFalse))
			Expect(condition(synced, svc.ConditionLastReconcileStatus).Message).To(ContainSubstring("default/worker-credentials"))
		})

		It("replaces the lease and redeploys workloads once every target can be written", func() {
			env := newTestEnv(autoReloadDeployment("api", "api-credentials"))
			leaseCRD := env.createLeaseCRD([]v1beta1.LeaseTarget{target("api-credentials"), target("worker-credentials")})
			env.failingWrites["worker-credentials"] = true
			failed, err := env.sync(leaseCRD)
			Expect(err).To(HaveOccurred())
			delete(env.failingWrites, "worker-credentials")

			synced := env.mustSync(leaseCRD)

			Expect(synced.Status.Lease.ID).NotTo(Equal(failed.Status.Lease.ID))
			Expect(synced.Status.Error).To(BeFalse())
			for _, name := range []string{"api-credentials", "worker-credentials"} {
				Expect(env.secret(name).Data).To(Equal(env.credentials(synced.Status.Lease.ID)))
			}
			Expect(env.deployedVersion("api", "api-credentials")).To(Equal(env.secret("api-credentials").Annotations[constants.SECRET_VERSION_ANNOTATION]))
			// The lease of the failed attempt was written to a target, so it is left to expire.
			Expect(env.infisical.LeaseExists(failed.Status.Lease.ID)).To(BeTrue())
		})

		It("revokes the lease when no target was written", func() {
			env := newTestEnv()
			leaseCRD := env.createLeaseCRD([]v1beta1.LeaseTarget{target("api-credentials"), target("worker-credentials")})
			env.failingWrites["api-credentials"] = true
			env.failingWrites["worker-credentials"] = true

			synced, err := env.sync(leaseCRD)

			Expect(err).To(MatchError(ContainSubstring("unable to write target default/api-credentials")))
			Expect(err).To(MatchError(ContainSubstring("unable to write target default/worker-credentials")))
			Expect(env.infisical.CountRequests(createLeaseReq)).To(Equal(1))
			Expect(env.leaseIDs()).To(BeEmpty())
			Expect(synced.Status.Lease).To(BeNil())
			Expect(synced.Status.Error).To(BeTrue())
		})

		It("keeps the previous lease current when the new one was written to no target", func() {
			env := newTestEnv()
			leaseCRD := env.mustSync(env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")}))
			Expect(env.client.Delete(env.ctx, env.secret("credentials"))).To(Succeed())
			env.failingWrites["credentials"] = true

			synced, err := env.sync(leaseCRD)

			Expect(err).To(HaveOccurred())
			Expect(env.infisical.CountRequests(createLeaseReq)).To(Equal(2))
			Expect(env.leaseIDs()).To(Equal([]string{leaseCRD.Status.Lease.ID}))
			Expect(synced.Status.Lease).To(Equal(leaseCRD.Status.Lease))
			Expect(synced.Status.DynamicSecretID).To(Equal(leaseCRD.Status.DynamicSecretID))
		})

		It("keeps a lease that a target holds although it isn't recorded as written", func() {
			env := newTestEnv()
			leaseCRD := env.mustSync(env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")}))
			// The operator stopped right after it wrote the target, before it recorded that.
			env.updateLeaseStatus(leaseCRD, func(lease *v1beta1.DynamicSecretLeaseStatus) { lease.Written = false })

			synced := env.mustSync(leaseCRD)

			Expect(env.countLeaseRequests("revoke")).To(BeZero())
			Expect(env.infisical.CountRequests(createLeaseReq)).To(Equal(1))
			Expect(synced.Status.Lease.ID).To(Equal(leaseCRD.Status.Lease.ID))
			Expect(synced.Status.Lease.Written).To(BeTrue())
			Expect(env.secret("credentials").Data).To(Equal(env.credentials(leaseCRD.Status.Lease.ID)))
		})

		It("revokes a lease it couldn't revoke before on the next sync", func() {
			env := newTestEnv()
			leaseCRD := env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")})
			env.failingWrites["credentials"] = true
			// A Retry-After this long isn't waited for inside the reconcile.
			env.infisical.RateLimit("DELETE "+leaseReqPrefix, 1, 60)

			failed, err := env.sync(leaseCRD)

			Expect(err).To(MatchError(ContainSubstring("unable to revoke unused lease")))
			Expect(env.leaseIDs()).To(HaveLen(1))
			Expect(failed.Status.Lease.ID).To(Equal(env.leaseIDs()[0]))
			Expect(failed.Status.Lease.Written).To(BeFalse())

			delete(env.failingWrites, "credentials")
			synced := env.mustSync(leaseCRD)

			Expect(env.infisical.LeaseExists(failed.Status.Lease.ID)).To(BeFalse())
			Expect(env.leaseIDs()).To(Equal([]string{synced.Status.Lease.ID}))
			Expect(synced.Status.Lease.Written).To(BeTrue())
		})
	})

	Describe("rate limits", func() {
		It("retries creating the lease in the same sync", func() {
			env := newTestEnv()
			leaseCRD := env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")})
			env.infisical.RateLimit(createLeaseReq, 1, 1)

			synced := env.mustSync(leaseCRD)

			Expect(env.infisical.CountRequests(createLeaseReq)).To(Equal(2))
			Expect(env.leaseIDs()).To(Equal([]string{synced.Status.Lease.ID}))
		})

		It("retries revoking an unused lease in the same sync", func() {
			env := newTestEnv()
			leaseCRD := env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")})
			env.failingWrites["credentials"] = true
			env.infisical.RateLimit("DELETE "+leaseReqPrefix, 1, 1)

			synced, err := env.sync(leaseCRD)

			Expect(err).To(HaveOccurred())
			Expect(env.countLeaseRequests("revoke")).To(Equal(2))
			Expect(env.leaseIDs()).To(BeEmpty())
			Expect(synced.Status.Lease).To(BeNil())
		})

		It("fails with the rate limit error when creating the lease stays rate limited", func() {
			env := newTestEnv()
			leaseCRD := env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")})
			env.infisical.RateLimit(createLeaseReq, 1, 60)

			_, err := env.sync(leaseCRD)

			var rateLimitErr *api.TooManyRequestsError
			Expect(errors.As(err, &rateLimitErr)).To(BeTrue())
			Expect(rateLimitErr.RetryAfter).To(Equal(60))
			Expect(env.leaseIDs()).To(BeEmpty())
		})
	})

	Describe("target metadata", func() {
		It("copies the labels and annotations of the resource to the targets without a new lease", func() {
			env := newTestEnv()
			leaseCRD := env.mustSync(env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")}))
			leaseCRD.Labels = map[string]string{"team": "payments"}
			leaseCRD.Annotations = map[string]string{"example.com/owner": "payments"}
			Expect(env.client.Update(env.ctx, leaseCRD)).To(Succeed())

			synced := env.mustSync(leaseCRD)

			secret := env.secret("credentials")
			Expect(secret.Labels).To(HaveKeyWithValue("team", "payments"))
			Expect(secret.Annotations).To(HaveKeyWithValue("example.com/owner", "payments"))
			Expect(secret.Annotations).To(HaveKeyWithValue(constants.LEASE_ID_ANNOTATION, synced.Status.Lease.ID))
			Expect(env.infisical.CountRequests(createLeaseReq)).To(Equal(1))

			// The changed metadata isn't mistaken for a manual edit.
			env.mustSync(leaseCRD)
			Expect(env.infisical.CountRequests(createLeaseReq)).To(Equal(1))
		})

		It("applies the metadata of a target instead of the resource's", func() {
			env := newTestEnv()
			withMetadata := target("credentials")
			withMetadata.Metadata = &v1beta1.SecretTargetMetadata{
				Labels:      map[string]string{"app": "worker"},
				Annotations: map[string]string{"example.com/managed-by": "infisical"},
			}
			leaseCRD := env.createLeaseCRD([]v1beta1.LeaseTarget{withMetadata}, func(leaseCRD *v1beta1.InfisicalDynamicSecretLease) {
				leaseCRD.Labels = map[string]string{"team": "payments"}
			})

			synced := env.mustSync(leaseCRD)

			secret := env.secret("credentials")
			Expect(secret.Labels).To(Equal(map[string]string{"app": "worker"}))
			Expect(secret.Annotations).To(HaveKeyWithValue("example.com/managed-by", "infisical"))
			Expect(secret.Annotations).To(HaveKeyWithValue(constants.LEASE_ID_ANNOTATION, synced.Status.Lease.ID))

			env.mustSync(leaseCRD)
			Expect(env.infisical.CountRequests(createLeaseReq)).To(Equal(1))
		})
	})

	DescribeTable("rejects an invalid spec",
		func(mutate func(*v1beta1.InfisicalDynamicSecretLeaseSpec), message string) {
			env := newTestEnv()
			leaseCRD := env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")}, func(leaseCRD *v1beta1.InfisicalDynamicSecretLease) {
				mutate(&leaseCRD.Spec)
			})

			synced, err := env.sync(leaseCRD)

			Expect(err).To(MatchError(ContainSubstring(message)))
			Expect(env.infisical.Requests()).To(BeEmpty())
			Expect(synced.Status.Error).To(BeTrue())
			Expect(condition(synced, svc.ConditionLastReconcileStatus).Message).To(ContainSubstring(message))
		},
		Entry("no project", func(spec *v1beta1.InfisicalDynamicSecretLeaseSpec) { spec.DynamicSecret.ProjectSlug = "" },
			"either dynamicSecret.projectId or dynamicSecret.projectSlug must be set"),
		Entry("project ID and slug", func(spec *v1beta1.InfisicalDynamicSecretLeaseSpec) { spec.DynamicSecret.ProjectId = projectID },
			"you declared both dynamicSecret.projectId and dynamicSecret.projectSlug"),
		Entry("no environment", func(spec *v1beta1.InfisicalDynamicSecretLeaseSpec) { spec.DynamicSecret.EnvironmentSlug = "" },
			"dynamicSecret.environmentSlug is required"),
		Entry("relative secret path", func(spec *v1beta1.InfisicalDynamicSecretLeaseSpec) { spec.DynamicSecret.SecretPath = "databases" },
			"dynamicSecret.secretPath must start with /"),
		Entry("no dynamic secret name", func(spec *v1beta1.InfisicalDynamicSecretLeaseSpec) { spec.DynamicSecret.Name = "" },
			"dynamicSecret.name is required"),
		Entry("no targets", func(spec *v1beta1.InfisicalDynamicSecretLeaseSpec) { spec.Targets = nil },
			"at least one target is required"),
		Entry("target without a name", func(spec *v1beta1.InfisicalDynamicSecretLeaseSpec) { spec.Targets[0].Name = "" },
			"targets[0].name is required"),
		Entry("target without a namespace", func(spec *v1beta1.InfisicalDynamicSecretLeaseSpec) { spec.Targets[0].Namespace = "" },
			"targets[0].namespace is required"),
		Entry("owned target in another namespace", func(spec *v1beta1.InfisicalDynamicSecretLeaseSpec) { spec.Targets[0].Namespace = "other" },
			`targets[0]: creationPolicy Owner needs the target to be in the namespace of this resource, "default", not "other"`),
		Entry("duplicate targets", func(spec *v1beta1.InfisicalDynamicSecretLeaseSpec) {
			spec.Targets = append(spec.Targets, spec.Targets[0])
		}, `duplicate target "default/credentials"`),
	)

	It("fails when the dynamic secret doesn't exist", func() {
		env := newTestEnv()
		leaseCRD := env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")}, func(leaseCRD *v1beta1.InfisicalDynamicSecretLease) {
			leaseCRD.Spec.DynamicSecret = dynamicSecret("missing")
		})

		synced, err := env.sync(leaseCRD)

		Expect(err).To(MatchError(ContainSubstring("unable to create lease")))
		Expect(synced.Status.Lease).To(BeNil())
		Expect(env.secretExists("credentials")).To(BeFalse())
	})
})

var _ = Describe("RevokeLease", func() {
	It("revokes the lease and removes it from the status", func() {
		env := newTestEnv()
		leaseCRD := env.mustSync(env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")}))

		Expect(env.handler.RevokeLease(env.ctx, env.get(leaseCRD))).To(Succeed())

		Expect(env.leaseIDs()).To(BeEmpty())
		Expect(env.get(leaseCRD).Status.Lease).To(BeNil())
	})

	It("revokes the lease where it was created after spec.dynamicSecret changed", func() {
		env := newTestEnv()
		leaseCRD := env.mustSync(env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")}))
		leaseCRD.Spec.DynamicSecret.SecretPath = "/elsewhere"
		Expect(env.client.Update(env.ctx, leaseCRD)).To(Succeed())

		Expect(env.handler.RevokeLease(env.ctx, env.get(leaseCRD))).To(Succeed())

		Expect(env.leaseIDs()).To(BeEmpty())
	})

	It("succeeds when the lease no longer exists in Infisical", func() {
		env := newTestEnv()
		leaseCRD := env.mustSync(env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")}))
		env.infisical.ExpireLease(leaseCRD.Status.Lease.ID)

		Expect(env.handler.RevokeLease(env.ctx, env.get(leaseCRD))).To(Succeed())

		Expect(env.get(leaseCRD).Status.Lease).To(BeNil())
	})

	It("does nothing when there is no lease", func() {
		env := newTestEnv()
		leaseCRD := env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")})

		Expect(env.handler.RevokeLease(env.ctx, leaseCRD)).To(Succeed())

		Expect(env.infisical.Requests()).To(BeEmpty())
	})

	It("keeps the lease on the status and reports the failure when it can't be revoked", func() {
		env := newTestEnv()
		leaseCRD := env.mustSync(env.createLeaseCRD([]v1beta1.LeaseTarget{target("credentials")}))
		env.infisical.RateLimit("DELETE "+leaseReqPrefix, 1, 60)

		err := env.handler.RevokeLease(env.ctx, env.get(leaseCRD))

		Expect(err).To(HaveOccurred())
		stored := env.get(leaseCRD)
		Expect(stored.Status.Lease.ID).To(Equal(leaseCRD.Status.Lease.ID))
		Expect(stored.Status.Error).To(BeTrue())
		Expect(condition(stored, svc.ConditionLastReconcileStatus).Message).To(ContainSubstring("unable to revoke the lease"))
	})
})
