package v1beta1_test

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	secretsv1beta1 "github.com/Infisical/infisical/k8-operator/api/v1beta1"
	"github.com/Infisical/infisical/k8-operator/internal/auth"
	"github.com/Infisical/infisical/k8-operator/internal/cache"
	"github.com/Infisical/infisical/k8-operator/internal/conditions"
	"github.com/Infisical/infisical/k8-operator/internal/constants"
	controllerv1beta1 "github.com/Infisical/infisical/k8-operator/internal/controller/v1beta1"
	"github.com/Infisical/infisical/k8-operator/internal/services/infisicalsession"
	"github.com/Infisical/infisical/k8-operator/internal/testutil/fakeinfisical"
)

var _ = Describe("InfisicalDynamicSecretLease Controller", func() {
	const (
		projectID   = "project-1"
		projectSlug = "my-project"
	)

	var (
		ctx        context.Context
		infisical  *fakeinfisical.Server
		reconciler *controllerv1beta1.InfisicalDynamicSecretLeaseReconciler
		suffix     string
		leaseKey   types.NamespacedName
		targetKey  types.NamespacedName
		authRef    secretsv1beta1.NamespacedName
	)

	markReady := func(obj client.Object, statusConditions *[]metav1.Condition) {
		*statusConditions = []metav1.Condition{{
			Type:               conditions.IsReady,
			Status:             metav1.ConditionTrue,
			Reason:             "OK",
			LastTransitionTime: metav1.Now(),
		}}
		Expect(k8sClient.Status().Update(ctx, obj)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		infisical = fakeinfisical.New([]string{projectID}, []string{"dev"})
		DeferCleanup(infisical.Close)
		infisical.AddProjectSlug(projectSlug, projectID)
		infisical.AddDynamicSecret(fakeinfisical.DynamicSecret{ProjectSlug: projectSlug, Environment: "dev", SecretPath: "/databases", Name: "postgres"})

		suffix = fmt.Sprintf("%d", time.Now().UnixNano())
		leaseKey = types.NamespacedName{Name: "dynamic-secret-lease-" + suffix, Namespace: "default"}
		targetKey = types.NamespacedName{Name: "lease-target-" + suffix, Namespace: "default"}

		connection := createInfisicalConnection(ctx, WithName("lease-connection-"+suffix), WithAddress(infisical.URL))
		DeferCleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(ctx, connection)) })
		markReady(connection, &connection.Status.Conditions)

		infisicalAuth := &secretsv1beta1.InfisicalAuth{
			ObjectMeta: metav1.ObjectMeta{Name: "lease-auth-" + suffix, Namespace: "default"},
			Spec: secretsv1beta1.InfisicalAuthSpec{
				InfisicalConnectionRef: secretsv1beta1.NamespacedName{Name: connection.Name, Namespace: "default"},
				Method:                 secretsv1beta1.UniversalAuth,
				Universal: &secretsv1beta1.UniversalAuthConfig{
					ClientIdRef:     secretsv1beta1.SecretReference{Name: "unused", Namespace: "default", Key: "clientId"},
					ClientSecretRef: secretsv1beta1.SecretReference{Name: "unused", Namespace: "default", Key: "clientSecret"},
				},
			},
		}
		Expect(k8sClient.Create(ctx, infisicalAuth)).To(Succeed())
		DeferCleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(ctx, infisicalAuth)) })
		markReady(infisicalAuth, &infisicalAuth.Status.Conditions)
		authRef = secretsv1beta1.NamespacedName{Name: infisicalAuth.Name, Namespace: "default"}

		authCache, err := cache.NewAuthCache()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(authCache.Cleanup)

		reconciler = &controllerv1beta1.InfisicalDynamicSecretLeaseReconciler{
			Client:     k8sClient,
			APIReader:  k8sClient,
			BaseLogger: log.Log,
			Scheme:     k8sClient.Scheme(),
			AuthResolver: auth.NewAuthStrategyResolverForTesting(k8sClient, authCache, map[secretsv1beta1.InfisicalAuthMethod]auth.InfisicalAuthStrategy{
				secretsv1beta1.UniversalAuth: successStrategy(),
			}),
		}
	})

	createLeaseCRD := func(leaseOptions secretsv1beta1.LeaseOptions) {
		leaseCRD := &secretsv1beta1.InfisicalDynamicSecretLease{
			ObjectMeta: metav1.ObjectMeta{Name: leaseKey.Name, Namespace: leaseKey.Namespace},
			Spec: secretsv1beta1.InfisicalDynamicSecretLeaseSpec{
				InfisicalAuthRef: authRef,
				LeaseOptions:     leaseOptions,
				DynamicSecret: secretsv1beta1.DynamicSecretReference{
					ProjectSlug: projectSlug, EnvironmentSlug: "dev", SecretPath: "/databases", Name: "postgres",
				},
				Targets: []secretsv1beta1.LeaseTarget{{
					Name: targetKey.Name, Namespace: targetKey.Namespace, CreationPolicy: secretsv1beta1.CreationPolicyOwner,
				}},
			},
		}
		Expect(k8sClient.Create(ctx, leaseCRD)).To(Succeed())
		DeferCleanup(func() {
			latest := &secretsv1beta1.InfisicalDynamicSecretLease{}
			if err := k8sClient.Get(ctx, leaseKey, latest); err == nil {
				controllerutil.RemoveFinalizer(latest, constants.INFISICAL_DYNAMIC_SECRET_LEASE_FINALIZER_NAME)
				_ = k8sClient.Update(ctx, latest)
				_ = client.IgnoreNotFound(k8sClient.Delete(ctx, latest))
			}
			_ = client.IgnoreNotFound(k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: targetKey.Name, Namespace: targetKey.Namespace}}))
		})
	}

	getLeaseCRD := func() *secretsv1beta1.InfisicalDynamicSecretLease {
		leaseCRD := &secretsv1beta1.InfisicalDynamicSecretLease{}
		Expect(k8sClient.Get(ctx, leaseKey, leaseCRD)).To(Succeed())
		return leaseCRD
	}

	reconcileLease := func() reconcile.Result {
		result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: leaseKey})
		Expect(err).NotTo(HaveOccurred())
		return result
	}

	hasFinalizer := func() bool {
		return controllerutil.ContainsFinalizer(getLeaseCRD(), constants.INFISICAL_DYNAMIC_SECRET_LEASE_FINALIZER_NAME)
	}

	expectDeleted := func() {
		GinkgoHelper()
		err := k8sClient.Get(ctx, leaseKey, &secretsv1beta1.InfisicalDynamicSecretLease{})
		Expect(k8sErrors.IsNotFound(err)).To(BeTrue())
	}

	It("applies the documented defaults", func() {
		createLeaseCRD(secretsv1beta1.LeaseOptions{})

		leaseOptions := getLeaseCRD().Spec.LeaseOptions
		Expect(leaseOptions.RevocationPolicy).To(Equal(secretsv1beta1.LeaseRevocationPolicyRevoke))
		Expect(leaseOptions.TTL).To(BeEmpty())
	})

	It("rejects a resource without targets", func() {
		leaseCRD := &secretsv1beta1.InfisicalDynamicSecretLease{
			ObjectMeta: metav1.ObjectMeta{Name: leaseKey.Name, Namespace: leaseKey.Namespace},
			Spec: secretsv1beta1.InfisicalDynamicSecretLeaseSpec{
				DynamicSecret: secretsv1beta1.DynamicSecretReference{ProjectSlug: projectSlug, EnvironmentSlug: "dev", SecretPath: "/", Name: "postgres"},
				Targets:       []secretsv1beta1.LeaseTarget{},
			},
		}

		Expect(k8sErrors.IsInvalid(k8sClient.Create(ctx, leaseCRD))).To(BeTrue())
	})

	It("adds the finalizer, writes the lease to the target and checks it again before it expires", func() {
		createLeaseCRD(secretsv1beta1.LeaseOptions{})

		result := reconcileLease()

		Expect(result.RequeueAfter).To(Equal(5 * time.Minute))
		Expect(hasFinalizer()).To(BeTrue())

		leaseCRD := getLeaseCRD()
		Expect(leaseCRD.Status.Lease).NotTo(BeNil())
		Expect(leaseCRD.Status.Lease.Written).To(BeTrue())
		Expect(infisical.LeaseExists(leaseCRD.Status.Lease.ID)).To(BeTrue())

		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, targetKey, secret)).To(Succeed())
		Expect(secret.Data).To(HaveKey("DB_USERNAME"))
		Expect(secret.Data).To(HaveKey("DB_PASSWORD"))
		Expect(secret.Annotations).To(HaveKeyWithValue(constants.LEASE_ID_ANNOTATION, leaseCRD.Status.Lease.ID))
		Expect(secret.OwnerReferences).To(HaveLen(1))
		Expect(secret.OwnerReferences[0].UID).To(Equal(leaseCRD.UID))
	})

	It("keeps the lease on the following reconciles", func() {
		createLeaseCRD(secretsv1beta1.LeaseOptions{})
		reconcileLease()
		leaseID := getLeaseCRD().Status.Lease.ID

		reconcileLease()
		reconcileLease()

		Expect(getLeaseCRD().Status.Lease.ID).To(Equal(leaseID))
		Expect(infisical.Leases()).To(HaveLen(1))
	})

	It("records error: false on a resource whose first sync succeeds", func() {
		createLeaseCRD(secretsv1beta1.LeaseOptions{})
		reconcileLease()

		// The typed client reads a missing field as false, so check the stored object.
		raw := &unstructured.Unstructured{}
		raw.SetGroupVersionKind(secretsv1beta1.GroupVersion.WithKind("InfisicalDynamicSecretLease"))
		Expect(k8sClient.Get(ctx, leaseKey, raw)).To(Succeed())
		value, found, err := unstructured.NestedBool(raw.Object, "status", "error")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(value).To(BeFalse())
	})

	// interceptedClient returns a client for the reconciler whose calls go through funcs.
	interceptedClient := func(funcs interceptor.Funcs) client.Client {
		GinkgoHelper()
		watchClient, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		return interceptor.NewClient(watchClient, funcs)
	}

	addTargetInMissingNamespace := func() {
		GinkgoHelper()
		leaseCRD := getLeaseCRD()
		leaseCRD.Spec.Targets = append(leaseCRD.Spec.Targets, secretsv1beta1.LeaseTarget{
			Name: targetKey.Name, Namespace: "missing-" + suffix, CreationPolicy: secretsv1beta1.CreationPolicyOrphan,
		})
		Expect(k8sClient.Update(ctx, leaseCRD)).To(Succeed())
	}

	It("doesn't create a lease while a target can't be written", func() {
		createLeaseCRD(secretsv1beta1.LeaseOptions{})
		addTargetInMissingNamespace()

		for range 3 {
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: leaseKey})
			Expect(err).To(MatchError(ContainSubstring("not every target can be read and written")))
		}

		Expect(infisical.CountRequests("POST /api/v1/dynamic-secrets/leases")).To(BeZero())
		Expect(getLeaseCRD().Status.Lease).To(BeNil())
		// Checking whether the targets can be written didn't create the one that can.
		Expect(k8sErrors.IsNotFound(k8sClient.Get(ctx, targetKey, &corev1.Secret{}))).To(BeTrue())
	})

	It("keeps the lease that is in use and checks it on time while a target can't be written", func() {
		createLeaseCRD(secretsv1beta1.LeaseOptions{})
		reconcileLease()
		leaseID := getLeaseCRD().Status.Lease.ID
		addTargetInMissingNamespace()

		for range 3 {
			// No error is returned, so the lease is checked on time instead of after a backoff.
			result := reconcileLease()
			Expect(result.RequeueAfter).To(Equal(5 * time.Minute))
		}

		leaseCRD := getLeaseCRD()
		Expect(leaseCRD.Status.Lease.ID).To(Equal(leaseID))
		Expect(leaseCRD.Status.Error).To(BeTrue())
		Expect(infisical.Leases()).To(HaveLen(1))
	})

	// addTLSTarget adds a target that is an existing Secret of the type kubernetes.io/tls.
	// The API server rejects the credentials of a lease for it, because they lack its keys.
	addTLSTarget := func() types.NamespacedName {
		GinkgoHelper()
		tlsKey := types.NamespacedName{Name: "lease-tls-target-" + suffix, Namespace: "default"}
		tlsSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: tlsKey.Name, Namespace: tlsKey.Namespace},
			Type:       corev1.SecretTypeTLS,
			Data:       map[string][]byte{corev1.TLSCertKey: []byte("cert"), corev1.TLSPrivateKeyKey: []byte("key")},
		}
		Expect(k8sClient.Create(ctx, tlsSecret)).To(Succeed())
		DeferCleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(ctx, tlsSecret)) })

		leaseCRD := getLeaseCRD()
		leaseCRD.Spec.Targets = append(leaseCRD.Spec.Targets, secretsv1beta1.LeaseTarget{
			Name: tlsKey.Name, Namespace: tlsKey.Namespace, CreationPolicy: secretsv1beta1.CreationPolicyOrphan,
		})
		Expect(k8sClient.Update(ctx, leaseCRD)).To(Succeed())
		return tlsKey
	}

	It("writes no target and revokes the lease when a target rejects its credentials", func() {
		createLeaseCRD(secretsv1beta1.LeaseOptions{})
		tlsKey := addTLSTarget()

		for range 3 {
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: leaseKey})
			Expect(err).To(MatchError(ContainSubstring("unable to write target " + tlsKey.String())))
		}

		// Every lease that was created for a retry was revoked again.
		Expect(infisical.CountRequests("POST /api/v1/dynamic-secrets/leases")).To(Equal(3))
		Expect(infisical.Leases()).To(BeEmpty())
		Expect(getLeaseCRD().Status.Lease).To(BeNil())
		// The target that could have been written wasn't, and the other one is untouched.
		Expect(k8sErrors.IsNotFound(k8sClient.Get(ctx, targetKey, &corev1.Secret{}))).To(BeTrue())
		tlsSecret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, tlsKey, tlsSecret)).To(Succeed())
		Expect(tlsSecret.Data).To(HaveKey(corev1.TLSCertKey))
	})

	It("keeps the lease that is in use when a new target rejects the credentials", func() {
		createLeaseCRD(secretsv1beta1.LeaseOptions{})
		reconcileLease()
		leaseID := getLeaseCRD().Status.Lease.ID
		addTLSTarget()

		for range 3 {
			result := reconcileLease()
			Expect(result.RequeueAfter).To(Equal(5 * time.Minute))
		}

		leaseCRD := getLeaseCRD()
		Expect(leaseCRD.Status.Lease.ID).To(Equal(leaseID))
		Expect(leaseCRD.Status.Lease.Written).To(BeTrue())
		Expect(leaseCRD.Status.Error).To(BeTrue())
		Expect(infisical.Leases()).To(HaveLen(1))
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, targetKey, secret)).To(Succeed())
		Expect(secret.Annotations).To(HaveKeyWithValue(constants.LEASE_ID_ANNOTATION, leaseID))
	})

	It("doesn't create a second lease when the cache still holds the resource without its lease", func() {
		createLeaseCRD(secretsv1beta1.LeaseOptions{})
		stale := getLeaseCRD()
		// The reconciler's cached client keeps returning the resource as it was before
		// the first reconcile recorded a lease on it.
		reconciler.Client = interceptedClient(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if leaseCRD, ok := obj.(*secretsv1beta1.InfisicalDynamicSecretLease); ok {
					stale.DeepCopyInto(leaseCRD)
					return nil
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})

		reconcileLease()
		reconcileLease()

		Expect(infisical.Leases()).To(HaveLen(1))
	})

	It("records the outcome of a sync during which someone else changed the resource", func() {
		createLeaseCRD(secretsv1beta1.LeaseOptions{})
		// A GitOps tool, for example, changes the resource after the lease was saved to
		// the status and before the outcome of the sync is. Listing the workloads to
		// redeploy is a step in between. The status patches must not fail on the
		// resource version that changed.
		changed := false
		reconciler.Client = interceptedClient(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, isDeployments := list.(*appsv1.DeploymentList); isDeployments && !changed {
					changed = true
					leaseCRD := getLeaseCRD()
					leaseCRD.Labels = map[string]string{"changed-by": "someone-else"}
					Expect(k8sClient.Update(ctx, leaseCRD)).To(Succeed())
				}
				return c.List(ctx, list, opts...)
			},
		})

		reconcileLease()

		leaseCRD := getLeaseCRD()
		Expect(leaseCRD.Labels).To(HaveKeyWithValue("changed-by", "someone-else"))
		Expect(leaseCRD.Status.Lease.Written).To(BeTrue())
		Expect(leaseCRD.Status.Error).To(BeFalse())
	})

	It("requeues after the Retry-After delay when Infisical rate limits it", func() {
		createLeaseCRD(secretsv1beta1.LeaseOptions{})
		// A delay this long isn't waited for inside the reconcile.
		infisical.RateLimit("POST /api/v1/dynamic-secrets/leases", 1, 45)

		result := reconcileLease()

		Expect(result.RequeueAfter).To(BeNumerically(">=", 45*time.Second))
		Expect(result.RequeueAfter).To(BeNumerically("<", 50*time.Second))
		Expect(getLeaseCRD().Status.Error).To(BeTrue())
	})

	It("only keeps a finalizer while revocationPolicy is Revoke", func() {
		createLeaseCRD(secretsv1beta1.LeaseOptions{RevocationPolicy: secretsv1beta1.LeaseRevocationPolicyNone})
		reconcileLease()
		Expect(hasFinalizer()).To(BeFalse())

		leaseCRD := getLeaseCRD()
		leaseCRD.Spec.LeaseOptions.RevocationPolicy = secretsv1beta1.LeaseRevocationPolicyRevoke
		Expect(k8sClient.Update(ctx, leaseCRD)).To(Succeed())
		reconcileLease()
		Expect(hasFinalizer()).To(BeTrue())

		leaseCRD = getLeaseCRD()
		leaseCRD.Spec.LeaseOptions.RevocationPolicy = secretsv1beta1.LeaseRevocationPolicyNone
		Expect(k8sClient.Update(ctx, leaseCRD)).To(Succeed())
		reconcileLease()
		Expect(hasFinalizer()).To(BeFalse())
	})

	It("revokes the lease and removes the finalizer when it is deleted", func() {
		createLeaseCRD(secretsv1beta1.LeaseOptions{})
		reconcileLease()
		Expect(infisical.Leases()).To(HaveLen(1))

		Expect(k8sClient.Delete(ctx, getLeaseCRD())).To(Succeed())
		reconcileLease()

		Expect(infisical.Leases()).To(BeEmpty())
		expectDeleted()
	})

	It("leaves the lease to expire when it is deleted with revocationPolicy None", func() {
		createLeaseCRD(secretsv1beta1.LeaseOptions{RevocationPolicy: secretsv1beta1.LeaseRevocationPolicyNone})
		reconcileLease()

		Expect(k8sClient.Delete(ctx, getLeaseCRD())).To(Succeed())

		expectDeleted()
		Expect(infisical.Leases()).To(HaveLen(1))
	})

	It("keeps the finalizer and retries while the revocation fails within the grace period", func() {
		createLeaseCRD(secretsv1beta1.LeaseOptions{})
		reconcileLease()
		infisical.RateLimit("DELETE /api/v1/dynamic-secrets/leases/", 1, 60)

		Expect(k8sClient.Delete(ctx, getLeaseCRD())).To(Succeed())
		result := reconcileLease()

		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		Expect(hasFinalizer()).To(BeTrue())
		Expect(getLeaseCRD().Status.Error).To(BeTrue())
		Expect(infisical.Leases()).To(HaveLen(1))

		// The next attempt succeeds.
		reconcileLease()
		Expect(infisical.Leases()).To(BeEmpty())
		expectDeleted()
	})

	It("removes the finalizer without contacting Infisical once the grace period has passed", func() {
		createLeaseCRD(secretsv1beta1.LeaseOptions{})
		reconcileLease()
		reconciler.RevocationGracePeriod = time.Nanosecond
		infisical.ResetRequests()

		Expect(k8sClient.Delete(ctx, getLeaseCRD())).To(Succeed())
		reconcileLease()

		Expect(infisical.Requests()).To(BeEmpty())
		Expect(infisical.Leases()).To(HaveLen(1))
		expectDeleted()
	})

	It("stops a stalled revocation at the end of the grace period and removes the finalizer", func() {
		createLeaseCRD(secretsv1beta1.LeaseOptions{})
		reconcileLease()
		reconciler.RevocationGracePeriod = 2 * time.Second
		release := infisical.Stall()
		DeferCleanup(release)

		Expect(k8sClient.Delete(ctx, getLeaseCRD())).To(Succeed())
		Eventually(func() bool {
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: leaseKey})
			Expect(err).NotTo(HaveOccurred())
			return k8sErrors.IsNotFound(k8sClient.Get(ctx, leaseKey, &secretsv1beta1.InfisicalDynamicSecretLease{}))
		}, 15*time.Second, 100*time.Millisecond).Should(BeTrue())
	})

	Describe("finding the resources that use an InfisicalAuth", func() {
		It("indexes a resource by its InfisicalAuth, defaulting to the default one", func() {
			explicit := &secretsv1beta1.InfisicalDynamicSecretLease{
				Spec: secretsv1beta1.InfisicalDynamicSecretLeaseSpec{InfisicalAuthRef: secretsv1beta1.NamespacedName{Name: "my-auth", Namespace: "apps"}},
			}
			Expect(controllerv1beta1.IndexDynamicSecretLeaseByAuth(explicit)).To(Equal([]string{"apps/my-auth"}))

			defaultRef := infisicalsession.ResolveAuthRef(secretsv1beta1.NamespacedName{})
			Expect(controllerv1beta1.IndexDynamicSecretLeaseByAuth(&secretsv1beta1.InfisicalDynamicSecretLease{})).
				To(Equal([]string{types.NamespacedName{Namespace: defaultRef.Namespace, Name: defaultRef.Name}.String()}))
		})

		It("ignores other objects", func() {
			Expect(controllerv1beta1.IndexDynamicSecretLeaseByAuth(&corev1.Secret{})).To(BeNil())
		})
	})
})
