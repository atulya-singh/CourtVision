package repair

import (
	"context"
	"fmt"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"
)

func TestStepResumesDrainAndVerifiesRecovery(t *testing.T) {
	ctx := context.Background()
	core, infra, _ := repairFixture()
	check := func(context.Context, string, string) error { return nil }
	target, err := Check(ctx, core, infra, "worker-0", "workers", check)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Reserve(ctx, core, target); err != nil {
		t.Fatal(err)
	}
	record, _, err := readReservation(ctx, core, target.Pool)
	if err != nil {
		t.Fatal(err)
	}
	record.UID, record.ResourceVersion = "repair-record", "1"
	if _, err := core.CoreV1().ConfigMaps(metav1.NamespaceSystem).Update(ctx, record, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	controller, replicas := true, int32(1)
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "app", UID: "app-1"},
		Spec: appsv1.ReplicaSetSpec{Replicas: &replicas}}
	if _, err := core.AppsV1().ReplicaSets("default").Create(ctx, rs, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "app-old", Namespace: "default", UID: "pod-1", ResourceVersion: "1",
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: &controller}},
	}, Spec: corev1.PodSpec{NodeName: target.Node}}
	if _, err := core.CoreV1().Pods(pod.Namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	var evictions int
	core.PrependReactor("create", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "eviction" {
			return false, nil, nil
		}
		evictions++
		eviction := action.(ktesting.CreateAction).GetObject().(*policyv1.Eviction)
		if eviction.DeleteOptions == nil || eviction.DeleteOptions.Preconditions == nil ||
			eviction.DeleteOptions.Preconditions.UID == nil || *eviction.DeleteOptions.Preconditions.UID != pod.UID {
			return true, nil, fmt.Errorf("missing pod UID precondition")
		}
		if evictions == 1 {
			return true, nil, apierrors.NewTooManyRequests("PDB blocks the eviction", 0)
		}
		return true, nil, core.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("pods"), pod.Namespace, pod.Name)
	})
	step := func(phase string) Progress {
		t.Helper()
		progress, err := Step(ctx, core, infra, target.Pool, target.NodeUID, check)
		if err != nil || progress.Phase != phase {
			t.Fatalf("step progress = %+v, error = %v, want %s", progress, err, phase)
		}
		return progress
	}

	step(phaseCordoning)
	step(phaseDraining)
	node, err := core.CoreV1().Nodes().Get(ctx, target.Node, metav1.GetOptions{})
	if err != nil || !node.Spec.Unschedulable || node.Annotations[repairOwner] != string(record.UID) {
		t.Fatalf("expected repair cordon, node = %+v, err = %v", node, err)
	}
	if progress := step(phaseDraining); !strings.Contains(progress.WaitingFor, "budget") {
		t.Fatalf("expected PDB wait, got %+v", progress)
	}
	if _, err := infra.Resource(claims).Get(ctx, target.Claim, metav1.GetOptions{}); err != nil {
		t.Fatalf("claim disappeared while PDB blocked drain: %v", err)
	}
	step(phaseDraining)
	step(phaseTerminating)
	step(phaseTerminating)
	if _, err := infra.Resource(claims).Get(ctx, target.Claim, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected Karpenter handoff, got %v", err)
	}
	step(phaseTerminating)
	if err := core.CoreV1().Nodes().Delete(ctx, target.Node, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if progress := step(phaseTerminating); !strings.Contains(progress.WaitingFor, "ready replicas") {
		t.Fatalf("expected workload wait, got %+v", progress)
	}
	replacement := pod.DeepCopy()
	replacement.Name, replacement.UID, replacement.Spec.NodeName = "app-new", "pod-2", "worker-1"
	replacement.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	if _, err := core.CoreV1().Pods(pod.Namespace).Create(ctx, replacement, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if progress := step(phaseComplete); !progress.Complete() || evictions != 2 {
		t.Fatalf("expected completed repair after two eviction attempts: %+v, attempts = %d", progress, evictions)
	}
}
