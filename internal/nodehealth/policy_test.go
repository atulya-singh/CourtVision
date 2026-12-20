package nodehealth

import (
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestConditionPolicy(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		kind   corev1.NodeConditionType
		status corev1.ConditionStatus
		since  time.Duration
		want   string
	}{
		{"ready toleration", corev1.NodeReady, corev1.ConditionFalse, 29 * time.Minute, "waiting"},
		{"ready unknown deadline", corev1.NodeReady, corev1.ConditionUnknown, 30 * time.Minute, "eligible"},
		{"accelerator deadline", "AcceleratedHardwareReady", corev1.ConditionFalse, 10 * time.Minute, "eligible"},
		{"recovered", corev1.NodeReady, corev1.ConditionTrue, time.Minute, "observed"},
		{"absent", "", "", 0, "unobserved"},
		{"custom unknown", "NetworkingReady", corev1.ConditionUnknown, time.Hour, "unobserved"},
		{"future transition", corev1.NodeReady, corev1.ConditionFalse, -time.Minute, "blocked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := &corev1.Node{}
			if tc.kind != "" {
				node.Status.Conditions = []corev1.NodeCondition{{
					Type: tc.kind, Status: tc.status, LastTransitionTime: metav1.NewTime(now.Add(-tc.since)),
				}}
			}
			got, _ := evaluateNode(node, now)
			if got.State != tc.want {
				t.Fatalf("state = %q, want %q", got.State, tc.want)
			}
		})
	}
}

func TestFleetBreaker(t *testing.T) {
	now := time.Now()
	nodes := make([]*corev1.Node, 5)
	for i := range nodes {
		nodes[i] = &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("node-%d", i), Labels: map[string]string{"karpenter.sh/nodepool": "workers"},
		}}
	}
	nodes[0].Status.Conditions = []corev1.NodeCondition{{
		Type: corev1.NodeReady, Status: corev1.ConditionFalse, LastTransitionTime: metav1.NewTime(now.Add(-time.Hour)),
	}}
	if got := evaluate("test", nodes, now).Nodes[0].State; got != "eligible" {
		t.Fatalf("at threshold state = %q, want eligible", got)
	}
	nodes[1].Status.Conditions = []corev1.NodeCondition{{
		Type: corev1.NodeReady, Status: corev1.ConditionFalse, LastTransitionTime: metav1.NewTime(now.Add(-time.Minute)),
	}}
	got := evaluate("test", nodes, now).Nodes[0]
	if got.State != "blocked" || got.Blocker != "unhealthy_node_threshold" {
		t.Fatalf("state = %q, blocker = %q", got.State, got.Blocker)
	}
}

func TestNextCheckUsesConditionDeadline(t *testing.T) {
	now := time.Now()
	deadline := now.Add(time.Second)
	report := Report{Nodes: []Node{{Conditions: []Condition{{EligibleAt: &deadline}}}}}
	if got := nextCheck(report, now); got != time.Second {
		t.Fatalf("next check in %s, want 1s", got)
	}
}

func TestUnpooledBreakerCountsAllClusterNodesOnce(t *testing.T) {
	now := time.Now()
	nodes := []*corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "a-unpooled"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "b-pooled", Labels: map[string]string{"karpenter.sh/nodepool": "workers"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "c-unpooled"}},
	}
	nodes[0].Status.Conditions = []corev1.NodeCondition{{
		Type: corev1.NodeReady, Status: corev1.ConditionFalse, LastTransitionTime: metav1.NewTime(now.Add(-time.Hour)),
	}}
	if got := evaluate("test", nodes, now).Nodes[0].State; got != "blocked" {
		t.Fatalf("one unhealthy node out of three: state = %q, want blocked", got)
	}
}

func TestIndependentConditionDeadlines(t *testing.T) {
	now := time.Now()
	transition := metav1.NewTime(now.Add(-10 * time.Minute))
	node := &corev1.Node{Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
		{Type: corev1.NodeReady, Status: corev1.ConditionFalse, LastTransitionTime: transition},
		{Type: "AcceleratedHardwareReady", Status: corev1.ConditionFalse, LastTransitionTime: transition},
	}}}
	got, _ := evaluateNode(node, now)
	if got.State != "eligible" {
		t.Fatalf("state = %q, want eligible once the hardware condition expires", got.State)
	}
}
