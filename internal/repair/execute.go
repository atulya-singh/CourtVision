package repair

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

const (
	phaseReserved    = "reserved"
	phaseCordoning   = "cordoning"
	phaseDraining    = "draining"
	phaseTerminating = "terminating"
	phaseComplete    = "complete"
	repairOwner      = "courtvision.io/repair-reservation"
)

type Progress struct {
	Reservation
	WaitingFor string `json:"waiting_for,omitempty"`
}

func (p Progress) Complete() bool { return p.Phase == phaseComplete }

type podTarget struct {
	Namespace string    `json:"namespace"`
	Name      string    `json:"name"`
	UID       types.UID `json:"uid"`
	OwnerUID  types.UID `json:"owner_uid"`
}

type workloadTarget struct {
	Namespace string    `json:"namespace"`
	Kind      string    `json:"kind"`
	Name      string    `json:"name"`
	UID       types.UID `json:"uid"`
	Replicas  int32     `json:"replicas"`
}

type execution struct {
	core     kubernetes.Interface
	infra    dynamic.Interface
	checkARC func(context.Context, string, string) error
	record   *corev1.ConfigMap
	state    Reservation
}

// Step advances a previously reserved repair by one checkpoint. Callers must
// explicitly own the pool's repair policy. Destructive requests use object
// preconditions and are retried against the same durable identities.
func Step(ctx context.Context, core kubernetes.Interface, infra dynamic.Interface, pool string, uid types.UID, checkARC func(context.Context, string, string) error) (Progress, error) {
	record, state, err := readReservation(ctx, core, pool)
	if err != nil {
		return Progress{}, err
	}
	if uid == "" || state.NodeUID != uid || record.UID == "" || record.ResourceVersion == "" {
		return Progress{}, fmt.Errorf("repair reservation identity does not match the requested node UID")
	}
	run := execution{core: core, infra: infra, checkARC: checkARC, record: record, state: state}
	waiting, err := run.step(ctx)
	return Progress{Reservation: run.state, WaitingFor: waiting}, err
}

func (r *execution) step(ctx context.Context) (string, error) {
	switch r.state.Phase {
	case phaseComplete:
		return "", nil
	case phaseTerminating:
		waiting, handled, err := r.observeTermination(ctx)
		if handled || err != nil {
			return waiting, err
		}
	case phaseReserved, phaseCordoning, phaseDraining:
	default:
		return "", fmt.Errorf("unsupported repair phase %q", r.state.Phase)
	}

	node, err := r.check(ctx)
	if err != nil {
		return "", err
	}
	pods, err := r.boundPods(ctx)
	if err != nil {
		return "", err
	}
	switch r.state.Phase {
	case phaseReserved:
		if node.Spec.Unschedulable || node.Annotations[repairOwner] != "" {
			return "", fmt.Errorf("node %q is already cordoned or owned by another repair", node.Name)
		}
		r.state.Pods, r.state.Workloads, err = r.planDrain(ctx, pods)
		if err != nil {
			return "", err
		}
		return "", r.save(ctx, phaseCordoning)
	case phaseCordoning:
		if err := r.checkDrainPlan(pods); err != nil {
			return "", err
		}
		if node.Annotations[repairOwner] != string(r.record.UID) || !node.Spec.Unschedulable {
			if node.Spec.Unschedulable || node.Annotations[repairOwner] != "" {
				return "", fmt.Errorf("node %q has a cordon CourtVision does not own", node.Name)
			}
			if node.Annotations == nil {
				node.Annotations = make(map[string]string)
			}
			node.Annotations[repairOwner] = string(r.record.UID)
			node.Spec.Unschedulable = true
			if _, err := r.core.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{}); err != nil {
				return "", fmt.Errorf("cordon %q: %w", node.Name, err)
			}
		}
		return "", r.save(ctx, phaseDraining)
	case phaseDraining:
		if err := r.checkCordon(node); err != nil {
			return "", err
		}
		if err := r.checkDrainPlan(pods); err != nil {
			return "", err
		}
		if len(pods) == 0 {
			return "", r.save(ctx, phaseTerminating)
		}
		for _, pod := range pods {
			if pod.DeletionTimestamp != nil {
				return "pod termination", nil
			}
		}
		return r.evict(ctx, node, pods[0])
	case phaseTerminating:
		if err := r.checkCordon(node); err != nil {
			return "", err
		}
		if len(pods) != 0 {
			return "", fmt.Errorf("node %q received pods after drain; termination paused", node.Name)
		}
		return r.terminate(ctx, node)
	}
	return "", nil
}

func (r *execution) check(ctx context.Context) (*corev1.Node, error) {
	nodes := r.core.CoreV1().Nodes()
	node, err := nodes.Get(ctx, r.state.Node, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if node.UID != r.state.NodeUID || node.ResourceVersion == "" {
		return nil, fmt.Errorf("node identity changed")
	}
	target, err := Check(ctx, r.core, r.infra, r.state.Node, r.state.Pool, r.checkARC)
	if err != nil {
		return nil, err
	}
	if node.Annotations["karpenter.sh/do-not-disrupt"] == "true" {
		return nil, fmt.Errorf("node %q opted out of disruption", node.Name)
	}
	claim, err := r.infra.Resource(claims).Get(ctx, r.state.Claim, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if err := r.checkClaim(claim); err != nil {
		return nil, err
	}
	if target != r.state.Target {
		return nil, fmt.Errorf("node, NodeClaim or NodePool identity changed")
	}
	if err := r.checkNodeVersion(ctx, node); err != nil {
		return nil, err
	}
	return node, nil
}

func (r *execution) checkNodeVersion(ctx context.Context, node *corev1.Node) error {
	latest, err := r.core.CoreV1().Nodes().Get(ctx, node.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if latest.UID != node.UID || latest.ResourceVersion != node.ResourceVersion {
		return fmt.Errorf("node %q changed during repair preflight; retry", node.Name)
	}
	return nil
}

func (r *execution) checkCordon(node *corev1.Node) error {
	if !node.Spec.Unschedulable || node.Annotations[repairOwner] != string(r.record.UID) {
		return fmt.Errorf("node %q lost the repair cordon", node.Name)
	}
	return nil
}

func (r *execution) save(ctx context.Context, phase string) error {
	state := r.state
	state.Phase = phase
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	r.record.Data[stateKey] = string(data)
	if r.record.Labels == nil {
		r.record.Labels = make(map[string]string)
	}
	r.record.Labels[recordLabel] = "true"
	// ResourceVersion makes concurrent phase changes and pre-execution release
	// mutually exclusive. If a request fails, the next step reads the record.
	if _, err := r.core.CoreV1().ConfigMaps(metav1.NamespaceSystem).Update(ctx, r.record, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("persist repair phase %q: %w", phase, err)
	}
	r.state = state
	return nil
}

func (r *execution) boundPods(ctx context.Context) ([]corev1.Pod, error) {
	list, err := r.core.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("spec.nodeName", r.state.Node).String(),
	})
	if err != nil {
		return nil, err
	}
	pods := slices.DeleteFunc(list.Items, func(pod corev1.Pod) bool {
		if pod.Spec.NodeName != r.state.Node {
			return true
		}
		owner := metav1.GetControllerOf(&pod)
		return owner != nil && owner.APIVersion == "apps/v1" && owner.Kind == "DaemonSet"
	})
	slices.SortFunc(pods, func(a, b corev1.Pod) int {
		if byNS := strings.Compare(a.Namespace, b.Namespace); byNS != 0 {
			return byNS
		}
		return strings.Compare(a.Name, b.Name)
	})
	return pods, nil
}

func (r *execution) checkDrainPlan(pods []corev1.Pod) error {
	planned := make(map[podTarget]struct{}, len(r.state.Pods))
	for _, pod := range r.state.Pods {
		planned[pod] = struct{}{}
	}
	for _, pod := range pods {
		owner := metav1.GetControllerOf(&pod)
		if owner == nil || pod.Annotations["karpenter.sh/do-not-disrupt"] == "true" {
			return fmt.Errorf("pod %s/%s changed drain eligibility", pod.Namespace, pod.Name)
		}
		if _, ok := planned[podTarget{pod.Namespace, pod.Name, pod.UID, owner.UID}]; !ok {
			return fmt.Errorf("unplanned pod %s/%s on repair node; drain paused", pod.Namespace, pod.Name)
		}
	}
	return nil
}

func (r *execution) evict(ctx context.Context, node *corev1.Node, pod corev1.Pod) (string, error) {
	if pod.ResourceVersion == "" {
		return "", fmt.Errorf("pod %s/%s has no resource version", pod.Namespace, pod.Name)
	}
	if err := r.checkNodeVersion(ctx, node); err != nil {
		return "", err
	}
	owner := metav1.GetControllerOf(&pod)
	index := slices.IndexFunc(r.state.Workloads, func(workload workloadTarget) bool {
		return workload.Namespace == pod.Namespace && workload.UID == owner.UID &&
			workload.Name == owner.Name && workload.Kind == owner.Kind && owner.APIVersion == "apps/v1"
	})
	if index < 0 {
		return "", fmt.Errorf("pod %s/%s no longer has its recorded workload owner", pod.Namespace, pod.Name)
	}
	if _, err := r.desiredReplicas(ctx, r.state.Workloads[index]); err != nil {
		return "", err
	}
	err := r.core.CoreV1().Pods(pod.Namespace).EvictV1(ctx, &policyv1.Eviction{
		ObjectMeta:    metav1.ObjectMeta{Namespace: pod.Namespace, Name: pod.Name},
		DeleteOptions: &metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion}},
	})
	switch {
	case err == nil || apierrors.IsNotFound(err):
		return "pod termination", nil
	case apierrors.IsTooManyRequests(err):
		return fmt.Sprintf("eviction budget or API rate limit for %s/%s", pod.Namespace, pod.Name), nil
	default:
		return "", fmt.Errorf("evict pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}
}

func (r *execution) checkClaim(claim *unstructured.Unstructured) error {
	node, _, _ := unstructured.NestedString(claim.Object, "status", "nodeName")
	provider, _, _ := unstructured.NestedString(claim.Object, "status", "providerID")
	group, _, _ := unstructured.NestedString(claim.Object, "spec", "nodeClassRef", "group")
	if claim.GetUID() != r.state.ClaimUID || claim.GetDeletionTimestamp() != nil ||
		node != r.state.Node || provider != r.state.Provider || group != "karpenter.k8s.aws" ||
		claim.GetLabels()[poolLabel] != r.state.Pool ||
		!slices.Contains(claim.GetFinalizers(), "karpenter.sh/termination") ||
		!slices.ContainsFunc(claim.GetOwnerReferences(), func(owner metav1.OwnerReference) bool {
			return owner.APIVersion == "karpenter.sh/v1" && owner.Kind == "NodePool" &&
				owner.Name == r.state.Pool && owner.UID == r.state.PoolUID
		}) {
		return fmt.Errorf("NodeClaim identity or Karpenter termination finalizer changed")
	}
	if _, set, err := unstructured.NestedFieldNoCopy(claim.Object, "spec", "terminationGracePeriod"); set || err != nil {
		return fmt.Errorf("NodeClaim %q has a forced termination deadline or an invalid grace period", claim.GetName())
	}
	return nil
}

func (r *execution) terminate(ctx context.Context, node *corev1.Node) (string, error) {
	client := r.infra.Resource(claims)
	claim, err := client.Get(ctx, r.state.Claim, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	uid, version := claim.GetUID(), claim.GetResourceVersion()
	if err := r.checkClaim(claim); err != nil {
		return "", err
	}
	if version == "" {
		return "", fmt.Errorf("NodeClaim has no resource version")
	}
	// The finalizer still owns the drain and protects late arrivals. Refuse
	// termination if another workload is visible immediately before handoff.
	pods, err := r.boundPods(ctx)
	if err != nil {
		return "", err
	}
	if len(pods) != 0 {
		return "", fmt.Errorf("node %q received pods after drain; termination paused", node.Name)
	}
	if err := r.checkNodeVersion(ctx, node); err != nil {
		return "", err
	}
	if err := client.Delete(ctx, r.state.Claim, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &version},
	}); err != nil && !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("request Karpenter termination: %w", err)
	}
	return "Karpenter termination", nil
}

func (r *execution) observeTermination(ctx context.Context) (waiting string, handled bool, err error) {
	claim, err := r.infra.Resource(claims).Get(ctx, r.state.Claim, metav1.GetOptions{})
	if err == nil {
		if claim.GetUID() != r.state.ClaimUID {
			return "", true, fmt.Errorf("NodeClaim name was reused")
		}
		return "Karpenter termination", claim.GetDeletionTimestamp() != nil, nil
	}
	if !apierrors.IsNotFound(err) {
		return "", true, err
	}
	node, err := r.core.CoreV1().Nodes().Get(ctx, r.state.Node, metav1.GetOptions{})
	if err == nil && node.UID == r.state.NodeUID {
		return "old node removal", true, nil
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return "", true, err
	}
	if waiting, err := r.verifyRecovery(ctx); err != nil || waiting != "" {
		return waiting, true, err
	}
	return "", true, r.save(ctx, phaseComplete)
}
