package kubetarget_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8Errors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/Infisical/infisical/k8-operator/api/v1beta1"
	"github.com/Infisical/infisical/k8-operator/internal/constants"
	"github.com/Infisical/infisical/k8-operator/internal/util"
	"github.com/Infisical/infisical/k8-operator/internal/util/kubetarget"
)

func newScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = corev1.AddToScheme(s)
	_ = appsv1.AddToScheme(s)
	return s
}

func newClient(objs ...client.Object) client.Client {
	return fake.NewClientBuilder().WithScheme(newScheme()).WithObjects(objs...).Build()
}

var _ = Describe("PropagateToWorkloads", func() {
	ctx := context.Background()
	const namespace = "default"
	const secretName = "app-secret"
	const etag = "v2-etag"
	annotationKey := util.ComputeManagedSecretAnnotation(secretName)

	target := kubetarget.Ref{
		Name:      secretName,
		Namespace: namespace,
		Kind:      v1beta1.SecretTargetKindSecret,
	}

	newTargetSecret := func() *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      secretName,
				Namespace: namespace,
				Annotations: map[string]string{
					constants.SECRET_VERSION_ANNOTATION: etag,
				},
			},
			Data: map[string][]byte{"KEY": []byte("value")},
		}
	}

	type workloadConsumesKind string

	const (
		consumesSecret    workloadConsumesKind = "Secret"
		consumesConfigMap workloadConsumesKind = "ConfigMap"
		consumesNothing   workloadConsumesKind = ""
	)

	envFromForKind := func(kind workloadConsumesKind, resourceName string) []corev1.EnvFromSource {
		switch kind {
		case consumesSecret:
			return []corev1.EnvFromSource{
				{SecretRef: &corev1.SecretEnvSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: resourceName},
				}},
			}
		case consumesConfigMap:
			return []corev1.EnvFromSource{
				{ConfigMapRef: &corev1.ConfigMapEnvSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: resourceName},
				}},
			}
		default:
			return nil
		}
	}

	newDeployment := func(name string, autoReload bool, consumes workloadConsumesKind, resourceName string) *appsv1.Deployment {
		annotations := map[string]string{}
		if autoReload {
			annotations[kubetarget.AutoReloadAnnotation] = "true"
		}
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Annotations: annotations},
			Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "main", Image: "busybox", EnvFrom: envFromForKind(consumes, resourceName)},
						},
					},
				},
			},
		}
	}

	newDaemonSet := func(name string, autoReload bool, consumes workloadConsumesKind, resourceName string) *appsv1.DaemonSet {
		annotations := map[string]string{}
		if autoReload {
			annotations[kubetarget.AutoReloadAnnotation] = "true"
		}
		return &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Annotations: annotations},
			Spec: appsv1.DaemonSetSpec{
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "main", Image: "busybox", EnvFrom: envFromForKind(consumes, resourceName)},
						},
					},
				},
			},
		}
	}

	newStatefulSet := func(name string, autoReload bool, consumes workloadConsumesKind, resourceName string) *appsv1.StatefulSet {
		annotations := map[string]string{}
		if autoReload {
			annotations[kubetarget.AutoReloadAnnotation] = "true"
		}
		return &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Annotations: annotations},
			Spec: appsv1.StatefulSetSpec{
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "main", Image: "busybox", EnvFrom: envFromForKind(consumes, resourceName)},
						},
					},
				},
			},
		}
	}

	newDeploymentWithInitContainer := func(name string, autoReload bool, consumes workloadConsumesKind, resourceName string) *appsv1.Deployment {
		dep := newDeployment(name, autoReload, consumesNothing, "")
		dep.Spec.Template.Spec.InitContainers = []corev1.Container{
			{Name: "init", Image: "busybox", EnvFrom: envFromForKind(consumes, resourceName)},
		}
		return dep
	}

	newDaemonSetWithInitContainer := func(name string, autoReload bool, consumes workloadConsumesKind, resourceName string) *appsv1.DaemonSet {
		ds := newDaemonSet(name, autoReload, consumesNothing, "")
		ds.Spec.Template.Spec.InitContainers = []corev1.Container{
			{Name: "init", Image: "busybox", EnvFrom: envFromForKind(consumes, resourceName)},
		}
		return ds
	}

	newStatefulSetWithInitContainer := func(name string, autoReload bool, consumes workloadConsumesKind, resourceName string) *appsv1.StatefulSet {
		ss := newStatefulSet(name, autoReload, consumesNothing, "")
		ss.Spec.Template.Spec.InitContainers = []corev1.Container{
			{Name: "init", Image: "busybox", EnvFrom: envFromForKind(consumes, resourceName)},
		}
		return ss
	}

	Context("with a Secret target", func() {
		It("reconciles a deployment that consumes the secret via envFrom", func() {
			dep := newDeployment("web", true, consumesSecret, secretName)
			c := newClient(newTargetSecret(), dep)

			affected, _, err := kubetarget.PropagateToWorkloads(ctx, c, target, etag)
			Expect(err).NotTo(HaveOccurred())
			Expect(affected).To(Equal(1))

			updated := &appsv1.Deployment{}
			Expect(c.Get(ctx, types.NamespacedName{Name: "web", Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Annotations[annotationKey]).To(Equal(etag))
			Expect(updated.Spec.Template.Annotations[annotationKey]).To(Equal(etag))
		})

		It("propagates when the workload is modified concurrently and the cache is stale", func() {
			const concurrentKey = "secrets.infisical.com/managed-other-secret"
			dep := newDeployment("web", true, consumesSecret, secretName)
			s := newScheme()
			underlying := fake.NewClientBuilder().WithScheme(s).WithObjects(newTargetSecret(), dep).Build()

			// What the informer cache holds: the workload as it was before the concurrent write.
			stale := &appsv1.Deployment{}
			Expect(underlying.Get(ctx, client.ObjectKeyFromObject(dep), stale)).To(Succeed())

			concurrentWrite := func(ctx context.Context, c client.WithWatch) {
				// Another reconcile updates the same workload first.
				current := &appsv1.Deployment{}
				Expect(c.Get(ctx, client.ObjectKeyFromObject(dep), current)).To(Succeed())
				current.Spec.Template.Annotations = map[string]string{concurrentKey: "other-etag"}
				Expect(c.Update(ctx, current)).To(Succeed())
			}

			wrote := false
			wrapped := interceptor.NewClient(underlying, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if d, ok := obj.(*appsv1.Deployment); ok && key == client.ObjectKeyFromObject(dep) {
						stale.DeepCopyInto(d)
						return nil
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if !wrote {
						wrote = true
						concurrentWrite(ctx, c)
					}
					return c.Update(ctx, obj, opts...)
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if !wrote {
						wrote = true
						concurrentWrite(ctx, c)
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			})
			c := wrapped

			affected, _, err := kubetarget.PropagateToWorkloads(ctx, c, target, etag)
			Expect(err).NotTo(HaveOccurred())
			Expect(affected).To(Equal(1))

			updated := &appsv1.Deployment{}
			Expect(underlying.Get(ctx, types.NamespacedName{Name: "web", Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Annotations[annotationKey]).To(Equal(etag))
			Expect(updated.Spec.Template.Annotations[annotationKey]).To(Equal(etag))
			Expect(updated.Spec.Template.Annotations[concurrentKey]).To(Equal("other-etag"))
		})

		It("reconciles a daemonset that consumes the secret", func() {
			ds := newDaemonSet("agent", true, consumesSecret, secretName)
			c := newClient(newTargetSecret(), ds)

			affected, _, err := kubetarget.PropagateToWorkloads(ctx, c, target, etag)
			Expect(err).NotTo(HaveOccurred())
			Expect(affected).To(Equal(1))

			updated := &appsv1.DaemonSet{}
			Expect(c.Get(ctx, types.NamespacedName{Name: "agent", Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Annotations[annotationKey]).To(Equal(etag))
			Expect(updated.Spec.Template.Annotations[annotationKey]).To(Equal(etag))
		})

		It("reconciles a statefulset that consumes the secret", func() {
			ss := newStatefulSet("db", true, consumesSecret, secretName)
			c := newClient(newTargetSecret(), ss)

			affected, _, err := kubetarget.PropagateToWorkloads(ctx, c, target, etag)
			Expect(err).NotTo(HaveOccurred())
			Expect(affected).To(Equal(1))

			updated := &appsv1.StatefulSet{}
			Expect(c.Get(ctx, types.NamespacedName{Name: "db", Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Annotations[annotationKey]).To(Equal(etag))
			Expect(updated.Spec.Template.Annotations[annotationKey]).To(Equal(etag))
		})

		It("skips workloads without auto-reload annotation", func() {
			dep := newDeployment("no-reload", false, consumesSecret, secretName)
			c := newClient(newTargetSecret(), dep)

			affected, _, err := kubetarget.PropagateToWorkloads(ctx, c, target, etag)
			Expect(err).NotTo(HaveOccurred())
			Expect(affected).To(Equal(0))

			updated := &appsv1.Deployment{}
			Expect(c.Get(ctx, types.NamespacedName{Name: "no-reload", Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Annotations).NotTo(HaveKey(annotationKey))
		})

		It("skips workloads that do not consume the secret", func() {
			dep := newDeployment("unrelated", true, consumesNothing, "")
			c := newClient(newTargetSecret(), dep)

			affected, _, err := kubetarget.PropagateToWorkloads(ctx, c, target, etag)
			Expect(err).NotTo(HaveOccurred())
			Expect(affected).To(Equal(0))

			updated := &appsv1.Deployment{}
			Expect(c.Get(ctx, types.NamespacedName{Name: "unrelated", Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Annotations).NotTo(HaveKey(annotationKey))
		})

		It("skips workloads already at the current etag", func() {
			dep := newDeployment("up-to-date", true, consumesSecret, secretName)
			dep.Annotations[annotationKey] = etag
			dep.Spec.Template.Annotations = map[string]string{annotationKey: etag}
			c := newClient(newTargetSecret(), dep)

			affected, _, err := kubetarget.PropagateToWorkloads(ctx, c, target, etag)
			Expect(err).NotTo(HaveOccurred())
			Expect(affected).To(Equal(1))

			updated := &appsv1.Deployment{}
			Expect(c.Get(ctx, types.NamespacedName{Name: "up-to-date", Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Annotations[annotationKey]).To(Equal(etag))
		})

		It("reconciles multiple workload types in the same namespace", func() {
			dep := newDeployment("web", true, consumesSecret, secretName)
			ds := newDaemonSet("agent", true, consumesSecret, secretName)
			ss := newStatefulSet("db", true, consumesSecret, secretName)
			c := newClient(newTargetSecret(), dep, ds, ss)

			affected, _, err := kubetarget.PropagateToWorkloads(ctx, c, target, etag)
			Expect(err).NotTo(HaveOccurred())
			Expect(affected).To(Equal(3))

			updatedDep := &appsv1.Deployment{}
			Expect(c.Get(ctx, types.NamespacedName{Name: "web", Namespace: namespace}, updatedDep)).To(Succeed())
			Expect(updatedDep.Annotations[annotationKey]).To(Equal(etag))
			Expect(updatedDep.Spec.Template.Annotations[annotationKey]).To(Equal(etag))

			updatedDS := &appsv1.DaemonSet{}
			Expect(c.Get(ctx, types.NamespacedName{Name: "agent", Namespace: namespace}, updatedDS)).To(Succeed())
			Expect(updatedDS.Annotations[annotationKey]).To(Equal(etag))
			Expect(updatedDS.Spec.Template.Annotations[annotationKey]).To(Equal(etag))

			updatedSS := &appsv1.StatefulSet{}
			Expect(c.Get(ctx, types.NamespacedName{Name: "db", Namespace: namespace}, updatedSS)).To(Succeed())
			Expect(updatedSS.Annotations[annotationKey]).To(Equal(etag))
			Expect(updatedSS.Spec.Template.Annotations[annotationKey]).To(Equal(etag))
		})

		It("reconciles a deployment consuming the secret via init container", func() {
			dep := newDeploymentWithInitContainer("web-init", true, consumesSecret, secretName)
			c := newClient(newTargetSecret(), dep)

			affected, _, err := kubetarget.PropagateToWorkloads(ctx, c, target, etag)
			Expect(err).NotTo(HaveOccurred())
			Expect(affected).To(Equal(1))

			updated := &appsv1.Deployment{}
			Expect(c.Get(ctx, types.NamespacedName{Name: "web-init", Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Annotations[annotationKey]).To(Equal(etag))
			Expect(updated.Spec.Template.Annotations[annotationKey]).To(Equal(etag))
		})

		It("reconciles a daemonset consuming the secret via init container", func() {
			ds := newDaemonSetWithInitContainer("agent-init", true, consumesSecret, secretName)
			c := newClient(newTargetSecret(), ds)

			affected, _, err := kubetarget.PropagateToWorkloads(ctx, c, target, etag)
			Expect(err).NotTo(HaveOccurred())
			Expect(affected).To(Equal(1))

			updated := &appsv1.DaemonSet{}
			Expect(c.Get(ctx, types.NamespacedName{Name: "agent-init", Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Annotations[annotationKey]).To(Equal(etag))
			Expect(updated.Spec.Template.Annotations[annotationKey]).To(Equal(etag))
		})

		It("reconciles a statefulset consuming the secret via init container", func() {
			ss := newStatefulSetWithInitContainer("db-init", true, consumesSecret, secretName)
			c := newClient(newTargetSecret(), ss)

			affected, _, err := kubetarget.PropagateToWorkloads(ctx, c, target, etag)
			Expect(err).NotTo(HaveOccurred())
			Expect(affected).To(Equal(1))

			updated := &appsv1.StatefulSet{}
			Expect(c.Get(ctx, types.NamespacedName{Name: "db-init", Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Annotations[annotationKey]).To(Equal(etag))
			Expect(updated.Spec.Template.Annotations[annotationKey]).To(Equal(etag))
		})

		It("does nothing when no workloads exist", func() {
			c := newClient(newTargetSecret())

			affected, _, err := kubetarget.PropagateToWorkloads(ctx, c, target, etag)
			Expect(err).NotTo(HaveOccurred())
			Expect(affected).To(Equal(0))
		})
	})

	Context("with a ConfigMap target", func() {
		const configMapName = "app-config"
		configMapAnnotationKey := util.ComputeManagedSecretAnnotation(configMapName)

		configMapTarget := kubetarget.Ref{
			Name:      configMapName,
			Namespace: namespace,
			Kind:      v1beta1.SecretTargetKindConfigMap,
		}

		newTargetConfigMap := func() *corev1.ConfigMap {
			return &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      configMapName,
					Namespace: namespace,
					Annotations: map[string]string{
						constants.SECRET_VERSION_ANNOTATION: etag,
					},
				},
				Data: map[string]string{"KEY": "value"},
			}
		}

		It("reconciles a deployment consuming the configmap via envFrom", func() {
			dep := newDeployment("web", true, consumesConfigMap, configMapName)
			c := newClient(newTargetConfigMap(), dep)

			affected, _, err := kubetarget.PropagateToWorkloads(ctx, c, configMapTarget, etag)
			Expect(err).NotTo(HaveOccurred())
			Expect(affected).To(Equal(1))

			updated := &appsv1.Deployment{}
			Expect(c.Get(ctx, types.NamespacedName{Name: "web", Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Annotations[configMapAnnotationKey]).To(Equal(etag))
			Expect(updated.Spec.Template.Annotations[configMapAnnotationKey]).To(Equal(etag))
		})

		It("reconciles a statefulset consuming the configmap via envFrom", func() {
			ss := newStatefulSet("db", true, consumesConfigMap, configMapName)
			c := newClient(newTargetConfigMap(), ss)

			affected, _, err := kubetarget.PropagateToWorkloads(ctx, c, configMapTarget, etag)
			Expect(err).NotTo(HaveOccurred())
			Expect(affected).To(Equal(1))

			updated := &appsv1.StatefulSet{}
			Expect(c.Get(ctx, types.NamespacedName{Name: "db", Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Annotations[configMapAnnotationKey]).To(Equal(etag))
			Expect(updated.Spec.Template.Annotations[configMapAnnotationKey]).To(Equal(etag))
		})

		It("reconciles a deployment consuming the configmap via init container", func() {
			dep := newDeploymentWithInitContainer("web-init", true, consumesConfigMap, configMapName)
			c := newClient(newTargetConfigMap(), dep)

			affected, _, err := kubetarget.PropagateToWorkloads(ctx, c, configMapTarget, etag)
			Expect(err).NotTo(HaveOccurred())
			Expect(affected).To(Equal(1))

			updated := &appsv1.Deployment{}
			Expect(c.Get(ctx, types.NamespacedName{Name: "web-init", Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Annotations[configMapAnnotationKey]).To(Equal(etag))
			Expect(updated.Spec.Template.Annotations[configMapAnnotationKey]).To(Equal(etag))
		})

		It("reconciles a daemonset consuming the configmap via init container", func() {
			ds := newDaemonSetWithInitContainer("agent-init", true, consumesConfigMap, configMapName)
			c := newClient(newTargetConfigMap(), ds)

			affected, _, err := kubetarget.PropagateToWorkloads(ctx, c, configMapTarget, etag)
			Expect(err).NotTo(HaveOccurred())
			Expect(affected).To(Equal(1))

			updated := &appsv1.DaemonSet{}
			Expect(c.Get(ctx, types.NamespacedName{Name: "agent-init", Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Annotations[configMapAnnotationKey]).To(Equal(etag))
			Expect(updated.Spec.Template.Annotations[configMapAnnotationKey]).To(Equal(etag))
		})

		It("reconciles a statefulset consuming the configmap via init container", func() {
			ss := newStatefulSetWithInitContainer("db-init", true, consumesConfigMap, configMapName)
			c := newClient(newTargetConfigMap(), ss)

			affected, _, err := kubetarget.PropagateToWorkloads(ctx, c, configMapTarget, etag)
			Expect(err).NotTo(HaveOccurred())
			Expect(affected).To(Equal(1))

			updated := &appsv1.StatefulSet{}
			Expect(c.Get(ctx, types.NamespacedName{Name: "db-init", Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Annotations[configMapAnnotationKey]).To(Equal(etag))
			Expect(updated.Spec.Template.Annotations[configMapAnnotationKey]).To(Equal(etag))
		})

		It("skips a deployment consuming a secret but not the configmap", func() {
			dep := newDeployment("secret-only", true, consumesSecret, configMapName)
			c := newClient(newTargetConfigMap(), dep)

			affected, _, err := kubetarget.PropagateToWorkloads(ctx, c, configMapTarget, etag)
			Expect(err).NotTo(HaveOccurred())
			Expect(affected).To(Equal(0))

			updated := &appsv1.Deployment{}
			Expect(c.Get(ctx, types.NamespacedName{Name: "secret-only", Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Annotations).NotTo(HaveKey(configMapAnnotationKey))
		})

	})

	Context("when counting auto-reload workloads", func() {
		configMapTarget := kubetarget.Ref{
			Name:      "app-config",
			Namespace: namespace,
			Kind:      v1beta1.SecretTargetKindConfigMap,
		}

		It("counts the opted-in workloads consuming any of the targets", func() {
			c := newClient(
				newDeployment("web", true, consumesSecret, secretName),
				newDaemonSet("agent", true, consumesConfigMap, "app-config"),
				newStatefulSet("db", false, consumesSecret, secretName),
				newDeployment("unrelated", true, consumesSecret, "other-secret"),
			)

			count, err := kubetarget.CountAutoReloadWorkloads(ctx, c, []kubetarget.Ref{target, configMapTarget})
			Expect(err).NotTo(HaveOccurred())
			Expect(count).To(Equal(2))
		})

		It("counts a workload consuming several targets once", func() {
			dep := newDeployment("web", true, consumesSecret, secretName)
			dep.Spec.Template.Spec.Containers[0].EnvFrom = append(dep.Spec.Template.Spec.Containers[0].EnvFrom,
				envFromForKind(consumesConfigMap, "app-config")...)
			c := newClient(dep)

			count, err := kubetarget.CountAutoReloadWorkloads(ctx, c, []kubetarget.Ref{target, configMapTarget})
			Expect(err).NotTo(HaveOccurred())
			Expect(count).To(Equal(1))
		})

		It("does not redeploy the workloads it counts", func() {
			dep := newDeployment("web", true, consumesSecret, secretName)
			c := newClient(dep)

			count, err := kubetarget.CountAutoReloadWorkloads(ctx, c, []kubetarget.Ref{target})
			Expect(err).NotTo(HaveOccurred())
			Expect(count).To(Equal(1))

			updated := &appsv1.Deployment{}
			Expect(c.Get(ctx, types.NamespacedName{Name: "web", Namespace: namespace}, updated)).To(Succeed())
			Expect(updated.Annotations).NotTo(HaveKey(annotationKey))
			Expect(updated.Spec.Template.Annotations).NotTo(HaveKey(annotationKey))
		})
	})

	Context("when counting redeployed workloads", func() {
		It("does not count workloads already at the current etag", func() {
			upToDate := newDeployment("up-to-date", true, consumesSecret, secretName)
			upToDate.Annotations[annotationKey] = etag
			upToDate.Spec.Template.Annotations = map[string]string{annotationKey: etag}
			c := newClient(newTargetSecret(), upToDate, newDeployment("stale", true, consumesSecret, secretName))

			affected, redeployed, err := kubetarget.PropagateToWorkloads(ctx, c, target, etag)
			Expect(err).NotTo(HaveOccurred())
			Expect(affected).To(Equal(2))
			Expect(redeployed).To(Equal(1))
		})

		It("does not count workloads whose update failed", func() {
			s := newScheme()
			failingClient := interceptor.NewClient(
				fake.NewClientBuilder().WithScheme(s).WithObjects(newTargetSecret(), newDeployment("web", true, consumesSecret, secretName)).Build(),
				interceptor.Funcs{
					Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
						return k8Errors.NewServiceUnavailable("api server unavailable")
					},
				},
			)
			c := failingClient

			affected, redeployed, err := kubetarget.PropagateToWorkloads(ctx, c, target, etag)
			Expect(err).To(HaveOccurred())
			Expect(affected).To(Equal(1))
			Expect(redeployed).To(Equal(0))
		})
	})
})
