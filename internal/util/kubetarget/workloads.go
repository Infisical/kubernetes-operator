package kubetarget

import (
	"context"
	"errors"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Infisical/infisical/k8-operator/api/v1beta1"
	"github.com/Infisical/infisical/k8-operator/internal/util"
)

// AutoReloadAnnotation is the annotation a workload sets to "true" to be redeployed when a
// target it consumes changes.
const AutoReloadAnnotation = "secrets.infisical.com/auto-reload"

// Ref identifies a Secret or ConfigMap the operator writes to.
type Ref struct {
	Kind      v1beta1.SecretTargetKind
	Namespace string
	Name      string
}

// PropagateToWorkloads returns how many workloads consume the target, followed by how many
// of them were updated and so redeployed. Workloads already at the etag or failing to update are
// not redeployed.
func PropagateToWorkloads(ctx context.Context, c client.Client, target Ref, etag string) (int, int, error) {
	annotationKey := util.ComputeManagedSecretAnnotation(target.Name)

	workloads, err := listWorkloadsConsumingTarget(ctx, c, target)
	if err != nil {
		return 0, 0, err
	}

	// Prevents one workload from stopping our operator from updating all others
	var errs []error
	redeployed := 0
	for _, workload := range workloads {
		updated, err := updateWorkloadAnnotations(ctx, c, workload, annotationKey, etag)
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to reconcile workload. Kind: %q, Name: %q", workload.kind, workload.name))
		} else if updated {
			redeployed++
		}
	}

	return len(workloads), redeployed, errors.Join(errs...)
}

// CountAutoReloadWorkloads returns how many workloads opted into auto-reload consume the targets.
// A workload consuming several targets is counted once.
func CountAutoReloadWorkloads(ctx context.Context, c client.Client, targets []Ref) (int, error) {
	workloads := make(map[string]bool)
	for _, target := range targets {
		consuming, err := listWorkloadsConsumingTarget(ctx, c, target)
		if err != nil {
			return 0, err
		}
		for _, workload := range consuming {
			workloads[workload.kind+"/"+target.Namespace+"/"+workload.name] = true
		}
	}

	return len(workloads), nil
}

type workloadRef struct {
	kind string
	name string
	obj  client.Object
}

func listWorkloadsConsumingTarget(ctx context.Context, c client.Client, target Ref) ([]workloadRef, error) {
	var workloads []workloadRef

	isConsuming := isPodSpecConsumingSecret
	if target.Kind == v1beta1.SecretTargetKindConfigMap {
		isConsuming = isPodSpecConsumingConfigMap
	}

	deployments := &appsv1.DeploymentList{}
	if err := c.List(ctx, deployments, &client.ListOptions{Namespace: target.Namespace}); err != nil {
		return nil, fmt.Errorf("failed to list deployments in namespace %q: %w", target.Namespace, err)
	}

	for _, deployment := range deployments.Items {
		if deployment.Annotations[AutoReloadAnnotation] == "true" && isConsuming(deployment.Spec.Template.Spec, target.Name) {
			workloads = append(workloads, workloadRef{kind: "Deployment", name: deployment.Name, obj: &deployment})
		}
	}

	daemonSets := &appsv1.DaemonSetList{}
	if err := c.List(ctx, daemonSets, &client.ListOptions{Namespace: target.Namespace}); err != nil {
		return nil, fmt.Errorf("failed to list daemonsets in namespace %q: %w", target.Namespace, err)
	}

	for _, daemonSet := range daemonSets.Items {
		if daemonSet.Annotations[AutoReloadAnnotation] == "true" && isConsuming(daemonSet.Spec.Template.Spec, target.Name) {
			workloads = append(workloads, workloadRef{kind: "DaemonSet", name: daemonSet.Name, obj: &daemonSet})
		}
	}

	statefulSets := &appsv1.StatefulSetList{}
	if err := c.List(ctx, statefulSets, &client.ListOptions{Namespace: target.Namespace}); err != nil {
		return nil, fmt.Errorf("failed to list statefulsets in namespace %q: %w", target.Namespace, err)
	}

	for _, statefulSet := range statefulSets.Items {
		if statefulSet.Annotations[AutoReloadAnnotation] == "true" && isConsuming(statefulSet.Spec.Template.Spec, target.Name) {
			workloads = append(workloads, workloadRef{kind: "StatefulSet", name: statefulSet.Name, obj: &statefulSet})
		}
	}

	return workloads, nil
}

func podTemplateMeta(obj client.Object) *metav1.ObjectMeta {
	switch o := obj.(type) {
	case *appsv1.Deployment:
		return &o.Spec.Template.ObjectMeta
	case *appsv1.DaemonSet:
		return &o.Spec.Template.ObjectMeta
	case *appsv1.StatefulSet:
		return &o.Spec.Template.ObjectMeta
	default:
		return nil
	}
}

// updateWorkloadAnnotations patches only the etag annotations and returns whether the workload
// was updated, which redeploys it. A merge patch carries no resourceVersion, so it never
// conflicts when the workload is modified concurrently (e.g. by other InfisicalStaticSecrets
// targeting it), and annotations written by others are kept.
// An Update would conflict, and retries re-read the workload from the informer cache, which can
// stay stale until the retries run out. The next reconcile then sees an unchanged target secret
// and never propagates the new etag.
func updateWorkloadAnnotations(ctx context.Context, c client.Client, w workloadRef, annotationKey, etag string) (bool, error) {
	templateMeta := podTemplateMeta(w.obj)
	if templateMeta == nil {
		return false, fmt.Errorf("unsupported workload kind %q", w.kind)
	}

	annotations := w.obj.GetAnnotations()
	if annotations[annotationKey] == etag && templateMeta.Annotations[annotationKey] == etag {
		return false, nil
	}

	patch := client.MergeFrom(w.obj.DeepCopyObject().(client.Object))

	if annotations == nil {
		annotations = make(map[string]string)
	}
	annotations[annotationKey] = etag
	w.obj.SetAnnotations(annotations)

	if templateMeta.Annotations == nil {
		templateMeta.Annotations = make(map[string]string)
	}
	templateMeta.Annotations[annotationKey] = etag

	if err := c.Patch(ctx, w.obj, patch); err != nil {
		return false, err
	}

	return true, nil
}

func isContainerConsumingSecret(containers []corev1.Container, secretName string) bool {
	for _, c := range containers {
		for _, envFrom := range c.EnvFrom {
			if envFrom.SecretRef != nil && envFrom.SecretRef.Name == secretName {
				return true
			}
		}
		for _, env := range c.Env {
			if env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil && env.ValueFrom.SecretKeyRef.Name == secretName {
				return true
			}
		}
	}
	return false
}

func isPodSpecConsumingSecret(spec corev1.PodSpec, secretName string) bool {
	if isContainerConsumingSecret(spec.Containers, secretName) || isContainerConsumingSecret(spec.InitContainers, secretName) {
		return true
	}
	for _, v := range spec.Volumes {
		if v.Secret != nil && v.Secret.SecretName == secretName {
			return true
		}
	}
	return false
}

func isContainerConsumingConfigMap(containers []corev1.Container, configMapName string) bool {
	for _, c := range containers {
		for _, envFrom := range c.EnvFrom {
			if envFrom.ConfigMapRef != nil && envFrom.ConfigMapRef.Name == configMapName {
				return true
			}
		}
		for _, env := range c.Env {
			if env.ValueFrom != nil && env.ValueFrom.ConfigMapKeyRef != nil && env.ValueFrom.ConfigMapKeyRef.Name == configMapName {
				return true
			}
		}
	}
	return false
}

func isPodSpecConsumingConfigMap(spec corev1.PodSpec, configMapName string) bool {
	if isContainerConsumingConfigMap(spec.Containers, configMapName) || isContainerConsumingConfigMap(spec.InitContainers, configMapName) {
		return true
	}
	for _, v := range spec.Volumes {
		if v.ConfigMap != nil && v.ConfigMap.Name == configMapName {
			return true
		}
	}
	return false
}
