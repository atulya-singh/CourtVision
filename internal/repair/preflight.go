// Package repair checks whether a node can be reserved for a future repair.
package repair

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/atulya-singh/CourtVision/internal/nodehealth"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

const (
	poolLabel = "karpenter.sh/nodepool"
	stateKey  = "reservation.json"
)

var (
	claims = schema.GroupVersionResource{Group: "karpenter.sh", Version: "v1", Resource: "nodeclaims"}
	pools  = schema.GroupVersionResource{Group: "karpenter.sh", Version: "v1", Resource: "nodepools"}
)

type Target struct {
	Node     string    `json:"node"`
	NodeUID  types.UID `json:"node_uid"`
	Claim    string    `json:"node_claim"`
	ClaimUID types.UID `json:"node_claim_uid"`
	Provider string    `json:"provider_id"`
	Pool     string    `json:"pool"`
	PoolUID  types.UID `json:"pool_uid"`
	Zone     string    `json:"zone"`
}

type Reservation struct {
	Target
	Phase      string           `json:"phase"`
	ReservedAt time.Time        `json:"reserved_at"`
	Pods       []podTarget      `json:"pods,omitempty"`
	Workloads  []workloadTarget `json:"workloads,omitempty"`
}

// Check uses fresh API reads and requires a positive ARC safety check for the
// selected EKS cluster. A reservation is intent only, never a permit to mutate
// a node. The eventual executor must repeat these checks before disruption.
func Check(ctx context.Context, core kubernetes.Interface, infra dynamic.Interface, nodeName, pool string, arcCheck func(context.Context, string, string) error) (Target, error) {
	if pool == "" || arcCheck == nil {
		return Target{}, fmt.Errorf("an explicit Karpenter pool and ARC safety check are required")
	}
	initial, err := core.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return Target{}, fmt.Errorf("read candidate node: %w", err)
	}
	zone := initial.Labels[corev1.LabelTopologyZone]
	zoneID := initial.Labels["topology.k8s.aws/zone-id"]
	if zone == "" {
		return Target{}, fmt.Errorf("node %q has no availability zone", nodeName)
	}
	if err := arcCheck(ctx, zone, zoneID); err != nil {
		return Target{}, err
	}
	list, err := core.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return Target{}, fmt.Errorf("read fresh nodes: %w", err)
	}
	index := slices.IndexFunc(list.Items, func(node corev1.Node) bool { return node.Name == nodeName })
	if index < 0 {
		return Target{}, fmt.Errorf("node %q is absent", nodeName)
	}
	node := &list.Items[index]
	if node.UID == "" || node.UID != initial.UID || node.Spec.ProviderID == "" ||
		node.Labels[corev1.LabelTopologyZone] != zone || node.Labels["topology.k8s.aws/zone-id"] != zoneID ||
		node.Labels[poolLabel] != pool || node.DeletionTimestamp != nil {
		return Target{}, fmt.Errorf("node %q lacks stable identity or is outside the selected pool", nodeName)
	}
	report := nodehealth.EvaluateSnapshot(list.Items, time.Now())
	byUID := make(map[types.UID]nodehealth.Node, len(report.Nodes))
	for _, status := range report.Nodes {
		byUID[status.UID] = status
	}
	health := byUID[node.UID]
	if health.State != "eligible" {
		return Target{}, fmt.Errorf("node %q is %s (blocker: %q)", nodeName, health.State, health.Blocker)
	}
	// A separate healthy and schedulable node in the pool is a minimum capacity
	// check. Admission does not imply that the displaced pods will fit.
	spare := slices.ContainsFunc(list.Items, func(other corev1.Node) bool {
		if other.UID == node.UID || other.Labels[poolLabel] != pool || other.Spec.Unschedulable || other.DeletionTimestamp != nil {
			return false
		}
		status := byUID[other.UID]
		return status.State == "observed" && slices.ContainsFunc(status.Conditions, func(condition nodehealth.Condition) bool {
			return condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue
		})
	})
	if !spare {
		return Target{}, fmt.Errorf("pool %q has no other healthy schedulable node", pool)
	}
	claimList, err := infra.Resource(claims).List(ctx, metav1.ListOptions{LabelSelector: poolLabel + "=" + pool})
	if err != nil {
		return Target{}, fmt.Errorf("list Karpenter v1 NodeClaims: %w", err)
	}
	var selected *unstructured.Unstructured
	for i := range claimList.Items {
		claim := &claimList.Items[i]
		name, _, _ := unstructured.NestedString(claim.Object, "status", "nodeName")
		provider, _, _ := unstructured.NestedString(claim.Object, "status", "providerID")
		if name != node.Name && provider != node.Spec.ProviderID {
			continue
		}
		if name != node.Name || provider != node.Spec.ProviderID || claim.GetUID() == "" ||
			claim.GetLabels()[poolLabel] != pool || claim.GetDeletionTimestamp() != nil || selected != nil {
			return Target{}, fmt.Errorf("node %q has ambiguous or stale NodeClaim identity", nodeName)
		}
		selected = claim
	}
	if selected == nil {
		return Target{}, fmt.Errorf("node %q has no matching Karpenter NodeClaim", nodeName)
	}
	group, _, _ := unstructured.NestedString(selected.Object, "spec", "nodeClassRef", "group")
	if group != "karpenter.k8s.aws" {
		return Target{}, fmt.Errorf("node %q is outside the supported self-managed AWS Karpenter backend", nodeName)
	}
	nodePool, err := infra.Resource(pools).Get(ctx, pool, metav1.GetOptions{})
	if err != nil {
		return Target{}, fmt.Errorf("read NodePool identity: %w", err)
	}
	if nodePool.GetUID() == "" || nodePool.GetDeletionTimestamp() != nil ||
		!slices.ContainsFunc(selected.GetOwnerReferences(), func(owner metav1.OwnerReference) bool {
			return owner.APIVersion == "karpenter.sh/v1" && owner.Kind == "NodePool" && owner.Name == pool && owner.UID == nodePool.GetUID()
		}) {
		return Target{}, fmt.Errorf("NodeClaim %q does not belong to the current NodePool %q", selected.GetName(), pool)
	}
	currentClaim, err := infra.Resource(claims).Get(ctx, selected.GetName(), metav1.GetOptions{})
	if err != nil {
		return Target{}, fmt.Errorf("revalidate NodeClaim identity: %w", err)
	}
	if currentClaim.GetUID() != selected.GetUID() || currentClaim.GetResourceVersion() != selected.GetResourceVersion() || currentClaim.GetDeletionTimestamp() != nil {
		return Target{}, fmt.Errorf("NodeClaim %q changed during preflight; retry with fresh state", selected.GetName())
	}
	current, err := core.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return Target{}, fmt.Errorf("revalidate node identity: %w", err)
	}
	if current.UID != node.UID || current.ResourceVersion != node.ResourceVersion ||
		current.Spec.ProviderID != node.Spec.ProviderID || current.Labels[poolLabel] != pool || current.Labels[corev1.LabelTopologyZone] != zone || current.DeletionTimestamp != nil {
		return Target{}, fmt.Errorf("node %q changed during preflight; retry with fresh state", nodeName)
	}
	return Target{Node: nodeName, NodeUID: node.UID, Claim: selected.GetName(), ClaimUID: selected.GetUID(),
		Provider: node.Spec.ProviderID, Pool: pool, PoolUID: nodePool.GetUID(), Zone: zone}, nil
}

func (t Target) valid() bool {
	return t.Node != "" && t.NodeUID != "" && t.Claim != "" && t.ClaimUID != "" &&
		t.Provider != "" && t.Pool != "" && t.PoolUID != "" && t.Zone != ""
}

func reservationName(pool string) string {
	return fmt.Sprintf("courtvision-repair-%x", sha256.Sum256([]byte(pool)))
}

// Reserve uses Kubernetes' atomic create to enforce one reservation per pool.
// Repeated requests for the same target return the existing record.
func Reserve(ctx context.Context, core kubernetes.Interface, target Target) (Reservation, error) {
	if !target.valid() {
		return Reservation{}, fmt.Errorf("complete node and NodeClaim identity is required")
	}
	records := core.CoreV1().ConfigMaps(metav1.NamespaceSystem)
	name := reservationName(target.Pool)
	reservation := Reservation{Target: target, Phase: phaseReserved, ReservedAt: time.Now().UTC()}
	data, err := json.Marshal(reservation)
	if err != nil {
		return Reservation{}, err
	}
	_, err = records.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{recordLabel: "true"}},
		Data:       map[string]string{stateKey: string(data)},
	}, metav1.CreateOptions{})
	if err == nil {
		return reservation, nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return Reservation{}, fmt.Errorf("reserve repair pool: %w", err)
	}
	_, existing, err := readReservation(ctx, core, target.Pool)
	if err != nil {
		return Reservation{}, err
	}
	if existing.Target != target || existing.Phase != phaseReserved {
		return Reservation{}, fmt.Errorf("pool %q already has an in-flight repair for node %q", target.Pool, existing.Node)
	}
	return existing, nil
}

func readReservation(ctx context.Context, core kubernetes.Interface, pool string) (*corev1.ConfigMap, Reservation, error) {
	record, err := core.CoreV1().ConfigMaps(metav1.NamespaceSystem).Get(ctx, reservationName(pool), metav1.GetOptions{})
	if err != nil {
		return nil, Reservation{}, fmt.Errorf("read repair reservation: %w", err)
	}
	existing, err := decodeReservation(record)
	if err != nil {
		return nil, Reservation{}, err
	}
	if existing.Pool != pool {
		return nil, Reservation{}, fmt.Errorf("repair reservation pool does not match %q", pool)
	}
	return record, existing, nil
}

func decodeReservation(record *corev1.ConfigMap) (Reservation, error) {
	var existing Reservation
	if err := json.Unmarshal([]byte(record.Data[stateKey]), &existing); err != nil || !existing.Target.valid() ||
		existing.Phase == "" || existing.ReservedAt.IsZero() || record.Name != reservationName(existing.Pool) ||
		record.Namespace != metav1.NamespaceSystem || record.DeletionTimestamp != nil {
		return Reservation{}, fmt.Errorf("invalid durable repair state in ConfigMap %q", record.Name)
	}
	return existing, nil
}

// Release removes a reservation that has not entered execution.
func Release(ctx context.Context, core kubernetes.Interface, pool string, nodeUID types.UID) error {
	record, reservation, err := readReservation(ctx, core, pool)
	if err != nil {
		return err
	}
	if (reservation.Phase != phaseReserved && reservation.Phase != phaseComplete) || reservation.NodeUID != nodeUID || record.UID == "" || record.ResourceVersion == "" {
		return fmt.Errorf("reservation identity or phase changed for pool %q", pool)
	}
	return core.CoreV1().ConfigMaps(metav1.NamespaceSystem).Delete(ctx, record.Name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &record.UID, ResourceVersion: &record.ResourceVersion},
	})
}
