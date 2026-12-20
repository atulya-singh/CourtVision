package nodehealth

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestWatchReportsConditionUpdate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker"}}
	client := fake.NewClientset(node)
	reports := make(chan Report, 2)
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, client, "test", false, func(report Report) error {
			reports <- report
			return nil
		})
	}()
	expectState := func(want string) {
		t.Helper()
		select {
		case report := <-reports:
			if len(report.Nodes) != 1 || report.Nodes[0].State != want {
				t.Fatalf("report = %+v, want one %s node", report, want)
			}
		case err := <-done:
			t.Fatalf("watch stopped before reporting %s: %v", want, err)
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", want)
		}
	}
	expectState("unobserved")
	node.Status.Conditions = []corev1.NodeCondition{{
		Type: corev1.NodeReady, Status: corev1.ConditionFalse, LastTransitionTime: metav1.Now(),
	}}
	if _, err := client.CoreV1().Nodes().UpdateStatus(ctx, node, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	expectState("waiting")
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("watch did not stop after cancellation")
	}
}
