package e2e

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	secretsv1beta1 "github.com/Infisical/infisical/k8-operator/api/v1beta1"
	"github.com/Infisical/infisical/k8-operator/internal/testutil/infra"
	"github.com/Infisical/infisical/k8-operator/internal/util"
)

var _ = Describe("InfisicalDynamicSecretLease", Ordered, ContinueOnFailure, func() {
	const (
		leaseTimeout  = 60 * time.Second
		pollInterval  = time.Second
		dynamicSecret = "postgres-roles"
		// shortLived has the shortest TTL Infisical accepts, so its leases are renewed within the test.
		shortLived = "postgres-short-lived"

		leaseIDAnnotation = "secrets.infisical.com/lease-id"
		versionAnnotation = "secrets.infisical.com/version"
	)

	var (
		ctx      context.Context
		api      *infra.NodeJSService
		postgres *infra.PostgresService
		k        client.Client
		project  *infra.ProjectSeed
		authRef  secretsv1beta1.NamespacedName
	)

	BeforeAll(func() {
		ctx = context.Background()
		api = testInfra.NodeJS()
		postgres = testInfra.Postgres()
		k = testManager.Client()

		project = api.CreateProject(GinkgoT(), "dynamic-secret-lease")
		DeferCleanup(func() { api.DeleteProject(GinkgoT(), project.ID) })

		api.CreatePostgresDynamicSecret(GinkgoT(), project.Slug, project.EnvSlug, "/", dynamicSecret, "1h", "24h")
		api.CreatePostgresDynamicSecret(GinkgoT(), project.Slug, project.EnvSlug, "/", shortLived, "1m", "1h")

		identity := api.CreateIdentity(GinkgoT(), "lease-identity")
		DeferCleanup(func() { api.DeleteIdentity(GinkgoT(), identity.ID) })

		api.AddIdentityToProject(GinkgoT(), project.ID, identity.ID, infra.Role("admin"))
		creds := api.SetupUniversalAuth(GinkgoT(), identity.ID)

		credentialSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "e2e-lease-ua-credentials", Namespace: testNamespace},
			StringData: map[string]string{"clientId": creds.ClientID, "clientSecret": creds.ClientSecret},
		}
		Expect(k.Create(ctx, credentialSecret)).To(Succeed())
		DeferCleanup(func() { _ = client.IgnoreNotFound(k.Delete(ctx, credentialSecret)) })

		connection := &secretsv1beta1.InfisicalConnection{
			ObjectMeta: metav1.ObjectMeta{Name: "e2e-lease-connection", Namespace: testNamespace},
			Spec:       secretsv1beta1.InfisicalConnectionSpec{Address: testManager.InClusterAPIURL()},
		}
		Expect(k.Create(ctx, connection)).To(Succeed())
		DeferCleanup(func() { _ = client.IgnoreNotFound(k.Delete(ctx, connection)) })

		infisicalAuth := &secretsv1beta1.InfisicalAuth{
			ObjectMeta: metav1.ObjectMeta{Name: "e2e-lease-auth", Namespace: testNamespace},
			Spec: secretsv1beta1.InfisicalAuthSpec{
				InfisicalConnectionRef: secretsv1beta1.NamespacedName{Name: connection.Name, Namespace: connection.Namespace},
				Method:                 secretsv1beta1.UniversalAuth,
				Universal: &secretsv1beta1.UniversalAuthConfig{
					ClientIdRef:     secretsv1beta1.SecretReference{Name: credentialSecret.Name, Namespace: testNamespace, Key: "clientId"},
					ClientSecretRef: secretsv1beta1.SecretReference{Name: credentialSecret.Name, Namespace: testNamespace, Key: "clientSecret"},
				},
			},
		}
		Expect(k.Create(ctx, infisicalAuth)).To(Succeed())
		DeferCleanup(func() { _ = client.IgnoreNotFound(k.Delete(ctx, infisicalAuth)) })
		authRef = secretsv1beta1.NamespacedName{Name: infisicalAuth.Name, Namespace: testNamespace}

		By("waiting for InfisicalAuth to become ready")
		Eventually(func(g Gomega) {
			var a secretsv1beta1.InfisicalAuth
			g.Expect(k.Get(ctx, types.NamespacedName{Name: infisicalAuth.Name, Namespace: testNamespace}, &a)).To(Succeed())
			cond := meta.FindStatusCondition(a.Status.Conditions, "secrets.infisical.com/IsReady")
			g.Expect(cond).NotTo(BeNil(), "InfisicalAuth has no IsReady condition yet")
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue), "InfisicalAuth not ready: %s", cond.Message)
		}).WithTimeout(60 * time.Second).WithPolling(pollInterval).Should(Succeed())
	})

	target := func(name string) secretsv1beta1.LeaseTarget {
		return secretsv1beta1.LeaseTarget{Name: name, Namespace: testNamespace, CreationPolicy: secretsv1beta1.CreationPolicyOwner}
	}

	createLease := func(name, dynamicSecretName string, leaseOptions secretsv1beta1.LeaseOptions, targets ...secretsv1beta1.LeaseTarget) {
		GinkgoHelper()
		leaseCRD := &secretsv1beta1.InfisicalDynamicSecretLease{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: secretsv1beta1.InfisicalDynamicSecretLeaseSpec{
				InfisicalAuthRef: authRef,
				LeaseOptions:     leaseOptions,
				DynamicSecret: secretsv1beta1.DynamicSecretReference{
					ProjectId: project.ID, EnvironmentSlug: project.EnvSlug, SecretPath: "/", Name: dynamicSecretName,
				},
				Targets: targets,
			},
		}
		Expect(k.Create(ctx, leaseCRD)).To(Succeed())
		// Wait until the finalizer is done, so the lease is revoked while its InfisicalAuth still exists.
		DeferCleanup(func() {
			_ = client.IgnoreNotFound(k.Delete(ctx, leaseCRD))
			Eventually(func() bool {
				return k8sErrors.IsNotFound(k.Get(ctx, client.ObjectKeyFromObject(leaseCRD), &secretsv1beta1.InfisicalDynamicSecretLease{}))
			}).WithTimeout(leaseTimeout).WithPolling(pollInterval).Should(BeTrue())
		})
	}

	getLease := func(name string) *secretsv1beta1.InfisicalDynamicSecretLease {
		GinkgoHelper()
		var leaseCRD secretsv1beta1.InfisicalDynamicSecretLease
		Expect(k.Get(ctx, types.NamespacedName{Name: name, Namespace: testNamespace}, &leaseCRD)).To(Succeed())
		return &leaseCRD
	}

	deleteLease := func(name string) {
		GinkgoHelper()
		Expect(k.Delete(ctx, getLease(name))).To(Succeed())
		Eventually(func() bool {
			err := k.Get(ctx, types.NamespacedName{Name: name, Namespace: testNamespace}, &secretsv1beta1.InfisicalDynamicSecretLease{})
			return k8sErrors.IsNotFound(err)
		}).WithTimeout(leaseTimeout).WithPolling(pollInterval).Should(BeTrue())
	}

	// expectSynced waits until the latest spec was reconciled successfully and returns the lease it holds.
	expectSynced := func(name string) *secretsv1beta1.DynamicSecretLeaseStatus {
		GinkgoHelper()
		var lease *secretsv1beta1.DynamicSecretLeaseStatus
		Eventually(func(g Gomega) {
			leaseCRD := getLease(name)
			cond := meta.FindStatusCondition(leaseCRD.Status.Conditions, "secrets.infisical.com/LastReconcileStatus")
			g.Expect(cond).NotTo(BeNil())
			g.Expect(leaseCRD.Status.ObservedGeneration).To(Equal(leaseCRD.Generation))
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue), "InfisicalDynamicSecretLease %q failed: %s", name, cond.Message)
			g.Expect(leaseCRD.Status.Lease).NotTo(BeNil())
			lease = leaseCRD.Status.Lease
		}).WithTimeout(leaseTimeout).WithPolling(pollInterval).Should(Succeed())
		return lease
	}

	getSecret := func(name string) *corev1.Secret {
		GinkgoHelper()
		var secret corev1.Secret
		Expect(k.Get(ctx, types.NamespacedName{Name: name, Namespace: testNamespace}, &secret)).To(Succeed())
		return &secret
	}

	// expectWorkingCredentials checks that a target holds the credentials of the lease and
	// that they log in to the database. It returns the database username.
	expectWorkingCredentials := func(secretName, leaseID string) string {
		GinkgoHelper()
		secret := getSecret(secretName)
		Expect(secret.Annotations).To(HaveKeyWithValue(leaseIDAnnotation, leaseID))
		username, password := string(secret.Data["DB_USERNAME"]), string(secret.Data["DB_PASSWORD"])
		Expect(username).NotTo(BeEmpty())
		Expect(password).NotTo(BeEmpty())

		canLogin, err := postgres.CanLogin(ctx, username, password)
		Expect(err).NotTo(HaveOccurred())
		Expect(canLogin).To(BeTrue(), "the credentials in Secret %q don't log in to the database", secretName)
		return username
	}

	leaseIDs := func(dynamicSecretName string) []string {
		return api.ListDynamicSecretLeaseIDs(GinkgoT(), project.Slug, project.EnvSlug, "/", dynamicSecretName)
	}

	// These specs follow one resource through its life, so it is created once for all of them.
	Context("with a lease written to two targets", func() {
		BeforeAll(func() {
			createLease("e2e-lease-basic", dynamicSecret, secretsv1beta1.LeaseOptions{}, target("e2e-lease-basic-api"), target("e2e-lease-basic-worker"))
		})

		It("should write working credentials of one lease to every target", func() {
			lease := expectSynced("e2e-lease-basic")

			Expect(lease.Written).To(BeTrue())
			Expect(lease.DynamicSecret.Name).To(Equal(dynamicSecret))
			Expect(lease.ExpiresAt.Sub(lease.CreationTimestamp.Time)).To(BeNumerically("~", time.Hour, time.Minute))
			Expect(getLease("e2e-lease-basic").Status.MaxTTL).To(Equal("24h"))
			Expect(getLease("e2e-lease-basic").Status.DynamicSecretID).NotTo(BeEmpty())
			Expect(leaseIDs(dynamicSecret)).To(ContainElement(lease.ID))

			apiUser := expectWorkingCredentials("e2e-lease-basic-api", lease.ID)
			workerUser := expectWorkingCredentials("e2e-lease-basic-worker", lease.ID)
			Expect(workerUser).To(Equal(apiUser))
		})

		It("should keep the lease while nothing changes", func() {
			leaseID := expectSynced("e2e-lease-basic").ID

			Consistently(func() string {
				return getLease("e2e-lease-basic").Status.Lease.ID
			}).WithTimeout(10 * time.Second).WithPolling(pollInterval).Should(Equal(leaseID))
		})

		It("should replace the lease when a target is deleted, without revoking the old one", func() {
			oldLease := expectSynced("e2e-lease-basic")
			oldUser := string(getSecret("e2e-lease-basic-api").Data["DB_USERNAME"])
			oldPassword := string(getSecret("e2e-lease-basic-api").Data["DB_PASSWORD"])

			Expect(k.Delete(ctx, getSecret("e2e-lease-basic-worker"))).To(Succeed())

			// The operator watches its targets, so it doesn't wait for the next check of the
			// lease, which could be five minutes away.
			var newLease *secretsv1beta1.DynamicSecretLeaseStatus
			Eventually(func(g Gomega) {
				newLease = getLease("e2e-lease-basic").Status.Lease
				g.Expect(newLease).NotTo(BeNil())
				g.Expect(newLease.ID).NotTo(Equal(oldLease.ID))
				// The lease is recorded before the targets are written, so wait for both of them.
				for _, name := range []string{"e2e-lease-basic-api", "e2e-lease-basic-worker"} {
					var secret corev1.Secret
					g.Expect(k.Get(ctx, types.NamespacedName{Name: name, Namespace: testNamespace}, &secret)).To(Succeed())
					g.Expect(secret.Annotations).To(HaveKeyWithValue(leaseIDAnnotation, newLease.ID))
				}
			}).WithTimeout(30 * time.Second).WithPolling(pollInterval).Should(Succeed())
			expectSynced("e2e-lease-basic")

			newUser := expectWorkingCredentials("e2e-lease-basic-api", newLease.ID)
			expectWorkingCredentials("e2e-lease-basic-worker", newLease.ID)
			Expect(newUser).NotTo(Equal(oldUser))

			// Pods that haven't restarted still use the old credentials, so they keep working.
			Expect(leaseIDs(dynamicSecret)).To(ContainElements(oldLease.ID, newLease.ID))
			canLogin, err := postgres.CanLogin(ctx, oldUser, oldPassword)
			Expect(err).NotTo(HaveOccurred())
			Expect(canLogin).To(BeTrue())
		})

		It("should revoke the lease when the resource is deleted", func() {
			lease := expectSynced("e2e-lease-basic")
			username := string(getSecret("e2e-lease-basic-api").Data["DB_USERNAME"])

			deleteLease("e2e-lease-basic")

			Expect(leaseIDs(dynamicSecret)).NotTo(ContainElement(lease.ID))
			Eventually(func(g Gomega) {
				exists, err := postgres.RoleExists(ctx, username)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(exists).To(BeFalse())
			}).WithTimeout(leaseTimeout).WithPolling(pollInterval).Should(Succeed())
		})
	})

	It("should leave the lease to expire when deleted with revocationPolicy None", func() {
		createLease("e2e-lease-keep", dynamicSecret, secretsv1beta1.LeaseOptions{RevocationPolicy: secretsv1beta1.LeaseRevocationPolicyNone}, target("e2e-lease-keep-target"))
		lease := expectSynced("e2e-lease-keep")
		Expect(getLease("e2e-lease-keep").Finalizers).To(BeEmpty())

		deleteLease("e2e-lease-keep")

		Expect(leaseIDs(dynamicSecret)).To(ContainElement(lease.ID))
	})

	It("should not create a lease while a target can't be written", func() {
		leasesBefore := leaseIDs(dynamicSecret)
		unwritable := secretsv1beta1.LeaseTarget{Name: "e2e-lease-blocked-other", Namespace: "e2e-namespace-that-does-not-exist", CreationPolicy: secretsv1beta1.CreationPolicyOrphan}
		createLease("e2e-lease-blocked", dynamicSecret, secretsv1beta1.LeaseOptions{}, target("e2e-lease-blocked-target"), unwritable)

		Eventually(func(g Gomega) {
			cond := meta.FindStatusCondition(getLease("e2e-lease-blocked").Status.Conditions, "secrets.infisical.com/LastReconcileStatus")
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Message).To(ContainSubstring("not every target can be read and written"))
		}).WithTimeout(leaseTimeout).WithPolling(pollInterval).Should(Succeed())

		// The operator keeps retrying, and none of the retries creates a lease or writes the other target.
		Consistently(func() []string { return leaseIDs(dynamicSecret) }).WithTimeout(20 * time.Second).WithPolling(2 * time.Second).Should(ConsistOf(leasesBefore))
		Expect(getLease("e2e-lease-blocked").Status.Lease).To(BeNil())
		err := k.Get(ctx, types.NamespacedName{Name: "e2e-lease-blocked-target", Namespace: testNamespace}, &corev1.Secret{})
		Expect(k8sErrors.IsNotFound(err)).To(BeTrue())
	})

	It("should redeploy a workload that consumes a target once the lease is written", func() {
		const secretName = "e2e-lease-reload-target"

		// No replicas: the redeploy shows on the pod template without waiting for an image.
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "e2e-lease-consumer",
				Namespace:   testNamespace,
				Annotations: map[string]string{"secrets.infisical.com/auto-reload": "true"},
			},
			Spec: appsv1.DeploymentSpec{
				Replicas: ptr.To(int32(0)),
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "e2e-lease-consumer"}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "e2e-lease-consumer"}},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{
							Name:  "main",
							Image: "busybox",
							EnvFrom: []corev1.EnvFromSource{{
								SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: secretName}},
							}},
						}},
					},
				},
			},
		}
		Expect(k.Create(ctx, deployment)).To(Succeed())
		DeferCleanup(func() { _ = client.IgnoreNotFound(k.Delete(ctx, deployment)) })

		createLease("e2e-lease-reload", dynamicSecret, secretsv1beta1.LeaseOptions{}, target(secretName))
		expectSynced("e2e-lease-reload")

		version := getSecret(secretName).Annotations[versionAnnotation]
		Expect(version).NotTo(BeEmpty())
		Eventually(func(g Gomega) {
			var current appsv1.Deployment
			g.Expect(k.Get(ctx, types.NamespacedName{Name: deployment.Name, Namespace: testNamespace}, &current)).To(Succeed())
			g.Expect(current.Spec.Template.Annotations).To(HaveKeyWithValue(util.ComputeManagedSecretAnnotation(secretName), version))
		}).WithTimeout(leaseTimeout).WithPolling(pollInterval).Should(Succeed())
	})

	It("should renew a lease before it expires, keeping its credentials", func() {
		createLease("e2e-lease-renew", shortLived, secretsv1beta1.LeaseOptions{TTL: "1m"}, target("e2e-lease-renew-target"))
		lease := expectSynced("e2e-lease-renew")
		username := expectWorkingCredentials("e2e-lease-renew-target", lease.ID)
		resourceVersion := getSecret("e2e-lease-renew-target").ResourceVersion

		// A one minute lease is renewed once less than 30 seconds of it are left.
		Eventually(func(g Gomega) {
			current := getLease("e2e-lease-renew").Status.Lease
			g.Expect(current).NotTo(BeNil())
			g.Expect(current.LastRenewedAt).NotTo(BeNil())
			g.Expect(current.ExpiresAt.After(lease.ExpiresAt.Time)).To(BeTrue())
		}).WithTimeout(90 * time.Second).WithPolling(2 * time.Second).Should(Succeed())

		renewed := getLease("e2e-lease-renew").Status.Lease
		Expect(renewed.ID).To(Equal(lease.ID))
		Expect(getSecret("e2e-lease-renew-target").ResourceVersion).To(Equal(resourceVersion))
		Expect(expectWorkingCredentials("e2e-lease-renew-target", lease.ID)).To(Equal(username))

		// The credentials outlive the original expiry of the lease.
		time.Sleep(time.Until(lease.ExpiresAt.Add(5 * time.Second)))
		Expect(leaseIDs(shortLived)).To(ContainElement(lease.ID))
		expectWorkingCredentials("e2e-lease-renew-target", getLease("e2e-lease-renew").Status.Lease.ID)
	})
})
