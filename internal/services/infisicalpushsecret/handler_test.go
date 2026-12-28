package infisicalpushsecret_test

import (
	"context"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/Infisical/infisical/k8-operator/api/v1alpha1"
	"github.com/Infisical/infisical/k8-operator/internal/config"
	svc "github.com/Infisical/infisical/k8-operator/internal/services/infisicalpushsecret"
	"github.com/Infisical/infisical/k8-operator/internal/testutil/fakeinfisical"
	"github.com/Infisical/infisical/k8-operator/internal/util"
)

const (
	projectID = "project-1"
	namespace = "default"

	policyUnset   = ""
	policyNone    = "None"
	policyReplace = "Replace"
)

type testEnv struct {
	ctx       context.Context
	infisical *fakeinfisical.Server
	client    client.Client
	handler   *svc.InfisicalPushSecretHandler
	// resourceVariables is what the operator keeps in memory between reconciles.
	resourceVariables map[string]util.ResourceVariables
}

// newTestEnv stores an InfisicalPushSecret that pushes STATIC from a Kubernetes Secret and
// GENERATED from a password generator.
func newTestEnv(updatePolicy string) *testEnv {
	server := fakeinfisical.New([]string{projectID}, []string{"dev"})
	DeferCleanup(server.Close)

	scheme := runtime.NewScheme()
	Expect(corev1.AddToScheme(scheme)).To(Succeed())
	Expect(v1alpha1.AddToScheme(scheme)).To(Succeed())

	push := &v1alpha1.InfisicalPushSecret{
		ObjectMeta: metav1.ObjectMeta{Name: "push", Namespace: namespace, UID: "push-uid"},
		Spec: v1alpha1.InfisicalPushSecretSpec{
			UpdatePolicy: updatePolicy,
			HostAPI:      server.URL + "/api",
			Destination:  v1alpha1.InfisicalPushSecretDestination{ProjectID: projectID, EnvironmentSlug: "dev", SecretsPath: "/"},
			Push: v1alpha1.SecretPush{
				Secret: &v1alpha1.InfisicalPushSecretSource{SecretName: "source", SecretNamespace: namespace},
				Generators: []v1alpha1.SecretPushGenerator{{
					DestinationSecretName: "GENERATED",
					GeneratorRef:          v1alpha1.GeneratorRef{Kind: v1alpha1.GeneratorKindPassword, Name: "password"},
				}},
			},
		},
	}
	push.Spec.Authentication.UniversalAuth.CredentialsRef = v1alpha1.KubeSecretReference{SecretName: "credentials", SecretNamespace: namespace}

	generator := &v1alpha1.ClusterGenerator{ObjectMeta: metav1.ObjectMeta{Name: "password"}}
	generator.Spec.Kind = v1alpha1.GeneratorKindPassword
	generator.Spec.Generator.PasswordSpec = &v1alpha1.PasswordSpec{Length: 32, AllowRepeat: true}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(push, generator,
			kubeSecret("source", map[string]string{"STATIC": "v1"}),
			kubeSecret("credentials", map[string]string{"clientId": "id", "clientSecret": "secret"}),
		).
		WithStatusSubresource(&v1alpha1.InfisicalPushSecret{}).
		Build()

	env := &testEnv{ctx: context.Background(), infisical: server, client: k8sClient}
	env.restartOperator()
	DeferCleanup(env.stopOperator)
	return env
}

func kubeSecret(name string, data map[string]string) *corev1.Secret {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Data: map[string][]byte{}}
	for key, value := range data {
		secret.Data[key] = []byte(value)
	}
	return secret
}

func (e *testEnv) stopOperator() {
	for _, variables := range e.resourceVariables {
		variables.CancelCtx()
	}
	e.resourceVariables = nil
}

// restartOperator drops everything the operator keeps in memory. Only the status of the
// resource survives, as it does when the operator pod restarts.
func (e *testEnv) restartOperator() {
	e.stopOperator()
	e.handler = svc.NewInfisicalPushSecretHandler(e.client, e.client.Scheme(), false)
	e.resourceVariables = map[string]util.ResourceVariables{}
}

// reconcile runs a reconcile and returns the values in Infisical and the managed secrets.
func (e *testEnv) reconcile() (map[string]string, map[string]string) {
	GinkgoHelper()
	push := &v1alpha1.InfisicalPushSecret{}
	Expect(e.client.Get(e.ctx, client.ObjectKey{Name: "push", Namespace: namespace}, push)).To(Succeed())
	Expect(e.handler.SetupAPIConfig(*push, config.InfisicalGlobalConfig{})).To(Succeed())
	Expect(e.handler.ReconcileInfisicalPushSecret(e.ctx, logr.Discard(), push, e.resourceVariables)).To(Succeed())

	Expect(e.client.Get(e.ctx, client.ObjectKeyFromObject(push), push)).To(Succeed())
	return e.values(), push.Status.ManagedSecrets
}

func (e *testEnv) values() map[string]string {
	values := map[string]string{}
	for key, secret := range e.infisical.Secrets(projectID, "dev", "/") {
		values[key] = secret.Value
	}
	return values
}

func (e *testEnv) editSource(data map[string]string) {
	GinkgoHelper()
	source := &corev1.Secret{}
	Expect(e.client.Get(e.ctx, client.ObjectKey{Name: "source", Namespace: namespace}, source)).To(Succeed())
	source.Data = kubeSecret("source", data).Data
	Expect(e.client.Update(e.ctx, source)).To(Succeed())
}

var _ = Describe("InfisicalPushSecret updatePolicy", func() {
	It("never overwrites the secrets it created with None", func() {
		env := newTestEnv(policyNone)
		created, managed := env.reconcile()
		Expect(created).To(HaveKeyWithValue("STATIC", "v1"))
		Expect(created["GENERATED"]).To(HaveLen(32))
		Expect(managed).To(HaveLen(2))

		By("reconciling again")
		values, _ := env.reconcile()
		Expect(values).To(Equal(created))

		By("restarting the operator")
		env.restartOperator()
		values, _ = env.reconcile()
		Expect(values).To(Equal(created))

		By("editing the source Secret, which still creates the new key")
		env.editSource(map[string]string{"STATIC": "v2", "ADDED": "new"})
		values, managed = env.reconcile()
		Expect(values).To(Equal(map[string]string{"STATIC": "v1", "GENERATED": created["GENERATED"], "ADDED": "new"}))
		Expect(managed).To(HaveLen(3))
	})

	It("creates a secret again with None when it was deleted from Infisical", func() {
		env := newTestEnv(policyNone)
		created, _ := env.reconcile()

		env.infisical.DeleteSecret(env.infisical.Secrets(projectID, "dev", "/")["GENERATED"].ID)
		values, _ := env.reconcile()
		Expect(values["GENERATED"]).To(HaveLen(32))
		Expect(values["GENERATED"]).NotTo(Equal(created["GENERATED"]))
	})

	It("keeps a value edited in Infisical with None", func() {
		env := newTestEnv(policyNone)
		env.reconcile()

		env.infisical.EditSecret(env.infisical.Secrets(projectID, "dev", "/")["GENERATED"].ID, "manual")
		env.restartOperator()
		values, _ := env.reconcile()
		Expect(values).To(HaveKeyWithValue("GENERATED", "manual"))
	})

	DescribeTable("overwrites the secrets it created with any other policy",
		func(updatePolicy string) {
			env := newTestEnv(updatePolicy)
			created, _ := env.reconcile()

			env.editSource(map[string]string{"STATIC": "v2"})
			env.restartOperator()
			values, managed := env.reconcile()
			Expect(values).To(HaveKeyWithValue("STATIC", "v2"))
			Expect(values["GENERATED"]).To(HaveLen(32))
			Expect(values["GENERATED"]).NotTo(Equal(created["GENERATED"]))
			Expect(managed).To(HaveLen(2))
		},
		Entry("when unset", policyUnset),
		Entry("with Replace", policyReplace),
	)

	DescribeTable("handles a secret that existed before the resource",
		func(updatePolicy, expected string) {
			env := newTestEnv(updatePolicy)
			env.infisical.CreateSecret(projectID, "dev", "/", "STATIC", "manual")
			env.reconcile()
			values, _ := env.reconcile()
			Expect(values).To(HaveKeyWithValue("STATIC", expected))
		},
		Entry("left alone when unset", policyUnset, "manual"),
		Entry("left alone with None", policyNone, "manual"),
		Entry("overwritten with Replace", policyReplace, "v1"),
	)
})
