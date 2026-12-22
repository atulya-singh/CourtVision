package repair

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func (r *execution) planDrain(ctx context.Context, pods []corev1.Pod) ([]podTarget, []workloadTarget, error) {
	var planned []podTarget
	var workloads []workloadTarget
	seen := make(map[types.UID]bool)
	for _, pod := range pods {
		owner := metav1.GetControllerOf(&pod)
		if pod.UID == "" || owner == nil || owner.UID == "" || owner.APIVersion != "apps/v1" ||
			(owner.Kind != "ReplicaSet" && owner.Kind != "StatefulSet") ||
			pod.Annotations["karpenter.sh/do-not-disrupt"] == "true" {
			return nil, nil, fmt.Errorf("pod %s/%s is outside the supported drain policy", pod.Namespace, pod.Name)
		}
		for _, volume := range pod.Spec.Volumes {
			if volume.EmptyDir != nil || volume.HostPath != nil || volume.Ephemeral != nil || volume.CSI != nil || volume.PersistentVolumeClaim != nil {
				return nil, nil, fmt.Errorf("pod %s/%s uses storage that this repair path cannot verify as portable", pod.Namespace, pod.Name)
			}
		}
		planned = append(planned, podTarget{pod.Namespace, pod.Name, pod.UID, owner.UID})
		if !seen[owner.UID] {
			workload := workloadTarget{Namespace: pod.Namespace, Kind: owner.Kind, Name: owner.Name, UID: owner.UID}
			replicas, err := r.desiredReplicas(ctx, workload)
			if err != nil {
				return nil, nil, err
			}
			workload.Replicas = replicas
			workloads = append(workloads, workload)
			seen[owner.UID] = true
		}
	}
	return planned, workloads, nil
}

func (r *execution) desiredReplicas(ctx context.Context, workload workloadTarget) (int32, error) {
	var metadata metav1.Object
	var replicas *int32
	switch workload.Kind {
	case "ReplicaSet":
		object, err := r.core.AppsV1().ReplicaSets(workload.Namespace).Get(ctx, workload.Name, metav1.GetOptions{})
		if err != nil {
			return 0, err
		}
		metadata, replicas = object, object.Spec.Replicas
	case "StatefulSet":
		object, err := r.core.AppsV1().StatefulSets(workload.Namespace).Get(ctx, workload.Name, metav1.GetOptions{})
		if err != nil {
			return 0, err
		}
		metadata, replicas = object, object.Spec.Replicas
	default:
		return 0, fmt.Errorf("unsupported workload kind %q", workload.Kind)
	}
	if metadata.GetUID() != workload.UID || metadata.GetDeletionTimestamp() != nil || replicas == nil || *replicas < 1 {
		return 0, fmt.Errorf("workload %s/%s is no longer an active workload with the recorded UID", workload.Namespace, workload.Name)
	}
	return *replicas, nil
}

func (r *execution) verifyRecovery(ctx context.Context) (string, error) {
	nodes, err := r.core.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", err
	}
	ready := make(map[string]bool)
	for _, node := range nodes.Items {
		if node.UID == r.state.NodeUID || node.Spec.ProviderID == r.state.Provider {
			return "old node removal", nil
		}
		if node.DeletionTimestamp == nil && node.Labels[poolLabel] == r.state.Pool &&
			slices.ContainsFunc(node.Status.Conditions, func(condition corev1.NodeCondition) bool {
				return condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue
			}) {
			ready[node.Name] = true
		}
	}
	if len(ready) == 0 {
		return "ready capacity in the repair pool", nil
	}
	// Workloads may legitimately move to another pool. Count only Ready pods
	// on Ready nodes and require the recorded workload UID to remain current.
	for _, node := range nodes.Items {
		if node.DeletionTimestamp == nil && slices.ContainsFunc(node.Status.Conditions, func(c corev1.NodeCondition) bool {
			return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
		}) {
			ready[node.Name] = true
		}
	}
	for _, workload := range r.state.Workloads {
		desired, err := r.desiredReplicas(ctx, workload)
		if err != nil {
			return "", fmt.Errorf("verify workload %s/%s: %w", workload.Namespace, workload.Name, err)
		}
		pods, err := r.core.CoreV1().Pods(workload.Namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return "", err
		}
		var count int32
		for _, pod := range pods.Items {
			owner := metav1.GetControllerOf(&pod)
			if owner != nil && owner.UID == workload.UID && pod.DeletionTimestamp == nil && ready[pod.Spec.NodeName] &&
				slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
					return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
				}) {
				count++
			}
		}
		if count < max(desired, workload.Replicas) {
			return fmt.Sprintf("ready replicas for %s/%s", workload.Namespace, workload.Name), nil
		}
	}
	return "", nil
}
