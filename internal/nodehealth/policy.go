// Package nodehealth evaluates Kubernetes node conditions independently of workload metrics.
package nodehealth

import (
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

var policies = []struct {
	condition corev1.NodeConditionType
	grace     time.Duration
}{
	{corev1.NodeReady, 30 * time.Minute},
	{"KernelReady", 30 * time.Minute},
	{"ContainerRuntimeReady", 30 * time.Minute},
	{"NetworkingReady", 30 * time.Minute},
	{"StorageReady", 30 * time.Minute},
	{"AcceleratedHardwareReady", 10 * time.Minute},
}

type Condition struct {
	Type       corev1.NodeConditionType `json:"type"`
	Status     corev1.ConditionStatus   `json:"status,omitempty"`
	Reason     string                   `json:"reason,omitempty"`
	Message    string                   `json:"message,omitempty"`
	Transition *time.Time               `json:"last_transition_time,omitempty"`
	EligibleAt *time.Time               `json:"eligible_at,omitempty"`
}

type Node struct {
	Name       string      `json:"name"`
	UID        types.UID   `json:"uid"`
	ProviderID string      `json:"provider_id,omitempty"`
	Pool       string      `json:"pool"`
	Zone       string      `json:"zone,omitempty"`
	State      string      `json:"state"`
	Blocker    string      `json:"blocker,omitempty"`
	Conditions []Condition `json:"conditions"`
}

type Report struct {
	Cluster string `json:"cluster"`
	Nodes   []Node `json:"nodes"`
}

type poolKey struct {
	label string
	name  string
}

type poolCount struct {
	total, unhealthy int
}

// EvaluateSnapshot applies the same repair policy to a fresh Kubernetes node list.
func EvaluateSnapshot(nodes []corev1.Node, now time.Time) Report {
	pointers := make([]*corev1.Node, 0, len(nodes))
	for i := range nodes {
		pointers = append(pointers, &nodes[i])
	}
	return evaluate("", pointers, now)
}

func evaluate(cluster string, nodes []*corev1.Node, now time.Time) Report {
	report := Report{Cluster: cluster, Nodes: make([]Node, 0, len(nodes))}
	counts := make(map[poolKey]poolCount)
	keys := make([]poolKey, 0, len(nodes))
	clusterCount := poolCount{total: len(nodes)}
	for _, node := range nodes {
		key := poolFor(node)
		count := counts[key]
		count.total++
		health, unhealthy := evaluateNode(node, now)
		health.Pool = key.name
		if unhealthy {
			count.unhealthy++
			clusterCount.unhealthy++
		}
		counts[key] = count
		keys = append(keys, key)
		report.Nodes = append(report.Nodes, health)
	}
	for i, key := range keys {
		count := counts[key]
		if key.label == "" {
			count = clusterCount
		}
		// Exactly 20% is allowed. Division avoids rounding up small pools.
		if report.Nodes[i].State == "eligible" && count.unhealthy > count.total/5 {
			report.Nodes[i].State = "blocked"
			report.Nodes[i].Blocker = "unhealthy_node_threshold"
		}
	}
	slices.SortFunc(report.Nodes, func(a, b Node) int { return strings.Compare(a.Name, b.Name) })
	return report
}

func poolFor(node *corev1.Node) poolKey {
	for _, label := range []string{"karpenter.sh/nodepool", "eks.amazonaws.com/nodegroup"} {
		if name := node.Labels[label]; name != "" {
			return poolKey{label: label, name: name}
		}
	}
	return poolKey{name: "cluster"}
}

func evaluateNode(node *corev1.Node, now time.Time) (Node, bool) {
	health := Node{
		Name: node.Name, UID: node.UID, ProviderID: node.Spec.ProviderID,
		Zone: node.Labels[corev1.LabelTopologyZone], State: "unobserved",
		Conditions: make([]Condition, 0, len(policies)),
	}
	var unhealthy, waiting, eligible bool
	for _, policy := range policies {
		result := Condition{Type: policy.condition}
		for _, condition := range node.Status.Conditions {
			if condition.Type != policy.condition {
				continue
			}
			result.Status = condition.Status
			result.Reason = condition.Reason
			result.Message = condition.Message
			if !condition.LastTransitionTime.IsZero() {
				transition := condition.LastTransitionTime.Time
				result.Transition = &transition
			}
			if condition.Status == corev1.ConditionTrue && health.State == "unobserved" {
				health.State = "observed"
			}
			if isFault(condition.Type, condition.Status) {
				unhealthy = true
				if result.Transition != nil && !result.Transition.After(now) {
					deadline := result.Transition.Add(policy.grace)
					result.EligibleAt = &deadline
					waiting = waiting || now.Before(deadline)
					eligible = eligible || !now.Before(deadline)
				}
			}
			break
		}
		health.Conditions = append(health.Conditions, result)
	}
	switch {
	case eligible:
		health.State = "eligible"
	case waiting:
		health.State = "waiting"
	case unhealthy:
		health.State = "blocked"
		health.Blocker = "invalid_condition_transition_time"
	}
	return health, unhealthy
}

func isFault(kind corev1.NodeConditionType, status corev1.ConditionStatus) bool {
	return status == corev1.ConditionFalse || (kind == corev1.NodeReady && status == corev1.ConditionUnknown)
}
