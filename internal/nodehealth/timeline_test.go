package nodehealth

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestTimelineIncidentLifecycle(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	report := Report{Cluster: "test", Nodes: []Node{{
		Name: "worker", UID: "old", Conditions: []Condition{{Type: corev1.NodeReady}},
	}}}
	node := &report.Nodes[0]
	var timeline Timeline

	observe := func(after time.Duration, want ...string) []IncidentEvent {
		t.Helper()
		now := start.Add(after)
		events := timeline.Observe(report, now)
		if len(events) != len(want) {
			t.Fatalf("events = %+v, want states %v", events, want)
		}
		for i, event := range events {
			if event.State != want[i] || !event.ObservedAt.Equal(now) {
				t.Fatalf("event = %+v, want state %q at %s", event, want[i], now)
			}
		}
		return events
	}

	observe(0)
	node.Conditions[0].Status = corev1.ConditionFalse
	node.State = "waiting"
	observe(time.Minute, "waiting")
	observe(2 * time.Minute)
	node.State, node.Blocker = "blocked", "unhealthy_node_threshold"
	observe(31*time.Minute, "blocked")
	node.State, node.Blocker = "eligible", ""
	event := observe(32*time.Minute, "eligible")[0]
	if event.Previous != "blocked" || !event.FirstSeen.Equal(start.Add(time.Minute)) {
		t.Fatalf("wrong incident identity or previous state: %+v", event)
	}

	node.UID = types.UID("replacement")
	events := observe(33*time.Minute, "node_removed", "eligible")
	if events[0].UID != "old" || events[1].UID != "replacement" {
		t.Fatalf("incidents were not separated by UID: %+v", events)
	}
	node.Conditions[0].Status = ""
	observe(34*time.Minute, "signal_lost")

	node.Conditions[0].Status = corev1.ConditionFalse
	observe(35*time.Minute, "eligible")
	node.Conditions[0].Status = corev1.ConditionTrue
	observe(36*time.Minute, "recovered")
	observe(37 * time.Minute)
}

func TestTimelineRequiresRecoveryEvidenceForEveryFault(t *testing.T) {
	now := time.Now()
	var timeline Timeline
	report := Report{Cluster: "test", Nodes: []Node{{
		Name: "worker", UID: "uid", State: "waiting",
		Conditions: []Condition{
			{Type: corev1.NodeReady, Status: corev1.ConditionFalse},
			{Type: "StorageReady", Status: corev1.ConditionFalse},
		},
	}}}
	timeline.Observe(report, now)
	// Storage monitoring disappears while Ready remains faulted.
	report.Nodes[0].Conditions = report.Nodes[0].Conditions[:1]
	timeline.Observe(report, now.Add(time.Second))
	report.Nodes[0].Conditions[0].Status = corev1.ConditionTrue
	events := timeline.Observe(report, now.Add(2*time.Second))
	if len(events) != 1 || events[0].State != "signal_lost" {
		t.Fatalf("expected signal loss when StorageReady never confirmed recovery, got %+v", events)
	}
}
