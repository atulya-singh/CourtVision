package repair

import (
	"context"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const recordLabel = "courtvision.io/repair-reservation"

// PoolStatus is the public projection of a reservation. It omits eviction
// plans and workload identities.
type PoolStatus struct {
	Node       string    `json:"node"`
	Pool       string    `json:"pool"`
	Phase      string    `json:"phase"`
	ReservedAt time.Time `json:"reserved_at"`
}

func ListStatus(ctx context.Context, core kubernetes.Interface) ([]PoolStatus, error) {
	records, err := core.CoreV1().ConfigMaps(metav1.NamespaceSystem).List(ctx, metav1.ListOptions{
		LabelSelector: recordLabel + "=true",
	})
	if err != nil {
		return nil, err
	}
	out := make([]PoolStatus, 0, len(records.Items))
	for _, record := range records.Items {
		state, err := decodeReservation(&record)
		if err != nil {
			return nil, err
		}
		out = append(out, PoolStatus{Node: state.Node, Pool: state.Pool, Phase: state.Phase, ReservedAt: state.ReservedAt})
	}
	slices.SortFunc(out, func(a, b PoolStatus) int { return strings.Compare(a.Pool, b.Pool) })
	return out, nil
}
