package repair

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

func repairFixture() (*fake.Clientset, *dynamicfake.FakeDynamicClient, *unstructured.Unstructured) {
	now := metav1.NewTime(time.Now().Add(-time.Hour))
	var objects []runtime.Object
	for i := 0; i < 5; i++ {
		name := fmt.Sprintf("worker-%d", i)
		status := corev1.ConditionTrue
		if i == 0 {
			status = corev1.ConditionFalse
		}
		objects = append(objects, &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name), ResourceVersion: "1",
				Labels: map[string]string{poolLabel: "workers", corev1.LabelTopologyZone: "test-a"}},
			Spec: corev1.NodeSpec{ProviderID: "aws:///test-a/" + name},
			Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{
				Type: corev1.NodeReady, Status: status, LastTransitionTime: now,
			}}},
		})
	}
	core := fake.NewClientset(objects...)
	claim := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "karpenter.sh/v1", "kind": "NodeClaim",
		"metadata": map[string]any{"name": "claim", "uid": "claim-uid", "resourceVersion": "1", "finalizers": []any{"karpenter.sh/termination"}, "labels": map[string]any{poolLabel: "workers"},
			"ownerReferences": []any{map[string]any{"apiVersion": "karpenter.sh/v1", "kind": "NodePool", "name": "workers", "uid": "pool-uid"}},
		},
		"spec":   map[string]any{"nodeClassRef": map[string]any{"group": "karpenter.k8s.aws"}},
		"status": map[string]any{"nodeName": "worker-0", "providerID": "aws:///test-a/worker-0"},
	}}
	nodePool := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "karpenter.sh/v1", "kind": "NodePool",
		"metadata": map[string]any{"name": "workers", "uid": "pool-uid"},
	}}
	infra := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), claim, nodePool)
	return core, infra, claim
}

func TestCheck(t *testing.T) {
	ctx := context.Background()
	core, infra, claim := repairFixture()
	ok := func(context.Context, string, string) error { return nil }
	target, err := Check(ctx, core, infra, "worker-0", "workers", ok)
	if err != nil || target.ClaimUID != "claim-uid" || target.NodeUID != "worker-0" {
		t.Fatalf("target = %+v, err = %v", target, err)
	}
	shift := errors.New("active shift")
	if _, err := Check(ctx, core, infra, "worker-0", "workers", func(context.Context, string, string) error { return shift }); !errors.Is(err, shift) {
		t.Fatalf("expected blocked ARC check, got %v", err)
	}
	if err := unstructured.SetNestedField(claim.Object, "aws:///test-a/another-node", "status", "providerID"); err != nil {
		t.Fatal(err)
	}
	if _, err := infra.Resource(claims).Update(ctx, claim, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := Check(ctx, core, infra, "worker-0", "workers", ok); err == nil || !strings.Contains(err.Error(), "NodeClaim identity") {
		t.Fatalf("expected NodeClaim identity failure, got %v", err)
	}
}

func TestReserveEnforcesOneTargetPerPool(t *testing.T) {
	ctx := context.Background()
	core := fake.NewClientset()
	first := Target{Node: "one", NodeUID: "one", Claim: "first", ClaimUID: "first", Provider: "first", Pool: "workers", PoolUID: "pool-uid", Zone: "zone"}
	second := Target{Node: "two", NodeUID: "two", Claim: "second", ClaimUID: "second", Provider: "second", Pool: "workers", PoolUID: "pool-uid", Zone: "zone"}
	results := make(chan Reservation, 2)
	var wg sync.WaitGroup
	for _, target := range []Target{first, second} {
		wg.Go(func() {
			reservation, err := Reserve(ctx, core, target)
			if err == nil {
				results <- reservation
			} else if !strings.Contains(err.Error(), "in-flight repair") {
				t.Errorf("unexpected reservation failure: %v", err)
			}
		})
	}
	wg.Wait()
	close(results)
	if len(results) != 1 {
		t.Fatalf("successful reservations = %d, want 1", len(results))
	}
	saved := <-results
	retry, err := Reserve(ctx, core, saved.Target)
	if err != nil || !retry.ReservedAt.Equal(saved.ReservedAt) {
		t.Fatalf("retry must return existing reservation: %+v, %v", retry, err)
	}
	record, _, err := readReservation(ctx, core, saved.Pool)
	if err != nil {
		t.Fatal(err)
	}
	record.UID, record.ResourceVersion = "reservation-uid", "1"
	if _, err := core.CoreV1().ConfigMaps(metav1.NamespaceSystem).Update(ctx, record, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := Release(ctx, core, saved.Pool, "wrong-node"); err == nil {
		t.Fatal("released reservation for a different node UID")
	}
	if err := Release(ctx, core, saved.Pool, saved.NodeUID); err != nil {
		t.Fatal(err)
	}
}
