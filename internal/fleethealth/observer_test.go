package fleethealth

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestObserverReportsIncidentsAndSeparatesSourceErrors(t *testing.T) {
	ctx := context.Background()
	now := metav1.Now()
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "node-1"},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{
			Type: corev1.NodeReady, Status: corev1.ConditionFalse, LastTransitionTime: now,
		}}},
	}
	event := &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "repair", Namespace: "default", UID: "event-1"},
		InvolvedObject: corev1.ObjectReference{Kind: "Node", Name: node.Name},
		Type:           corev1.EventTypeNormal, Reason: "NodeRepairBlocked", ReportingController: "karpenter",
		LastTimestamp: now,
	}
	client := fake.NewClientset(node, event)
	observer := New("test")
	observer.refresh(ctx, client)
	snapshot := observer.Snapshot()
	if snapshot.ObservedAt == "" || len(snapshot.Incidents) != 1 || snapshot.Incidents[0].State != "waiting" {
		t.Fatalf("expected waiting incident, got %+v", snapshot)
	}
	if len(snapshot.Events) != 1 || snapshot.Events[0].Source != "karpenter" {
		t.Fatalf("expected Kubernetes repair event, got %+v", snapshot.Events)
	}

	// A caller cannot change published data through a returned projection.
	snapshot.Incidents[0].Conditions[0].Type = "modified"
	if got := observer.Snapshot().Incidents[0].Conditions[0].Type; got != string(corev1.NodeReady) {
		t.Fatalf("snapshot was modified via caller: %s", got)
	}
	node.Status.Conditions[0].Status = corev1.ConditionTrue
	node.Status.Conditions[0].LastTransitionTime = metav1.NewTime(time.Now())
	if _, err := client.CoreV1().Nodes().UpdateStatus(ctx, node, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	client.PrependReactor("list", "events", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("events unavailable")
	})
	observer.refresh(ctx, client)
	snapshot = observer.Snapshot()
	if len(snapshot.Incidents) != 2 || snapshot.Incidents[0].State != "recovered" ||
		!snapshot.EventsUnavailable || len(snapshot.Events) != 0 || snapshot.NodesUnavailable {
		t.Fatalf("expected recovery independently of events failure, got %+v", snapshot)
	}
}
