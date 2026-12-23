// Package fleethealth supplies read-only node incident data to the fleet API.
package fleethealth

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/atulya-singh/CourtVision/internal/metrics"
	"github.com/atulya-singh/CourtVision/internal/nodehealth"
	"github.com/atulya-singh/CourtVision/internal/repair"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"
)

const historyLimit = 100

type Event struct {
	ID     string    `json:"id"`
	Node   string    `json:"node"`
	Type   string    `json:"type"`
	Reason string    `json:"reason"`
	Source string    `json:"source,omitempty"`
	Count  int32     `json:"count"`
	SeenAt time.Time `json:"seen_at"`
}

type NodeStatus struct {
	Name  string `json:"name"`
	State string `json:"state"`
}

type Condition struct {
	Type       string `json:"type"`
	Reason     string `json:"reason,omitempty"`
	EligibleAt string `json:"eligible_at,omitempty"`
}

type Incident struct {
	NodeStatus
	UID        string      `json:"uid"`
	Blocker    string      `json:"blocker,omitempty"`
	ObservedAt time.Time   `json:"observed_at"`
	Conditions []Condition `json:"conditions"`
}

type Snapshot struct {
	Cluster            string              `json:"cluster"`
	ObservedAt         string              `json:"observed_at,omitempty"`
	Nodes              []NodeStatus        `json:"nodes"`
	Incidents          []Incident          `json:"incidents"`
	Events             []Event             `json:"events"`
	Repairs            []repair.PoolStatus `json:"repairs"`
	NodesUnavailable   bool                `json:"nodes_unavailable"`
	EventsUnavailable  bool                `json:"events_unavailable"`
	RepairsUnavailable bool                `json:"repairs_unavailable"`
}

type Observer struct {
	mu       sync.RWMutex
	status   Snapshot
	timeline nodehealth.Timeline
}

func New(cluster string) *Observer {
	return &Observer{status: Snapshot{Cluster: cluster}}
}

// Snapshot returns an independent projection for an API consumer.
func (o *Observer) Snapshot() Snapshot {
	o.mu.RLock()
	defer o.mu.RUnlock()
	status := o.status
	status.Nodes = slices.Clone(status.Nodes)
	status.Events = slices.Clone(status.Events)
	status.Repairs = slices.Clone(status.Repairs)
	status.Incidents = slices.Clone(status.Incidents)
	for i := range status.Incidents {
		status.Incidents[i].Conditions = slices.Clone(status.Incidents[i].Conditions)
	}
	return status
}

func (o *Observer) record(report nodehealth.Report) {
	now := time.Now().UTC()
	o.mu.Lock()
	defer o.mu.Unlock()
	events := o.timeline.Observe(report, now)
	if len(events) != 0 {
		slices.Reverse(events)
		history := make([]Incident, 0, historyLimit)
		for _, event := range events[:min(len(events), historyLimit)] {
			incident := Incident{NodeStatus: NodeStatus{Name: event.Name, State: event.State},
				UID: string(event.UID), Blocker: event.Blocker, ObservedAt: event.ObservedAt}
			for _, condition := range event.Conditions {
				visible := Condition{Type: string(condition.Type), Reason: condition.Reason}
				if condition.EligibleAt != nil {
					visible.EligibleAt = condition.EligibleAt.Format(time.RFC3339Nano)
				}
				incident.Conditions = append(incident.Conditions, visible)
			}
			history = append(history, incident)
		}
		history = append(history, o.status.Incidents[:min(len(o.status.Incidents), historyLimit-len(history))]...)
		o.status.Incidents = history
	}
	o.status.Nodes = make([]NodeStatus, 0, len(report.Nodes))
	for _, node := range report.Nodes {
		o.status.Nodes = append(o.status.Nodes, NodeStatus{Name: node.Name, State: node.State})
	}
	o.status.ObservedAt = now.Format(time.RFC3339Nano)
	o.status.NodesUnavailable = false
}

func (o *Observer) Run(ctx context.Context, client kubernetes.Interface) {
	for ctx.Err() == nil {
		o.refresh(ctx, client)
		if !wait(ctx, 15*time.Second) {
			return
		}
	}
}

func (o *Observer) refresh(ctx context.Context, client kubernetes.Interface) {
	nodeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	nodes, nodeErr := metrics.ListNodes(nodeCtx, client)
	cancel()
	if nodeErr == nil {
		report := nodehealth.EvaluateSnapshot(nodes, time.Now())
		report.Cluster = o.status.Cluster
		o.record(report)
	} else {
		o.mu.Lock()
		o.status.NodesUnavailable = true
		o.mu.Unlock()
	}
	eventCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	events, eventErr := listEvents(eventCtx, client)
	cancel()
	repairCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	repairs, repairErr := repair.ListStatus(repairCtx, client)
	cancel()
	o.mu.Lock()
	defer o.mu.Unlock()
	o.status.EventsUnavailable = eventErr != nil
	o.status.RepairsUnavailable = repairErr != nil
	o.status.Events = events
	o.status.Repairs = repairs
}

func listEvents(ctx context.Context, client kubernetes.Interface) ([]Event, error) {
	out := make([]Event, 0)
	opts := metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("involvedObject.kind", "Node").String(),
		Limit:         250,
	}
	for {
		page, err := client.CoreV1().Events(metav1.NamespaceAll).List(ctx, opts)
		if err != nil {
			return nil, err
		}
		for _, item := range page.Items {
			if item.InvolvedObject.Kind != "Node" ||
				(item.Type != corev1.EventTypeWarning && !strings.Contains(strings.ToLower(item.Reason), "repair")) {
				continue
			}
			seen := item.LastTimestamp.Time
			if item.Series != nil {
				seen = item.Series.LastObservedTime.Time
			}
			if seen.IsZero() {
				seen = item.EventTime.Time
			}
			if seen.IsZero() {
				seen = item.CreationTimestamp.Time
			}
			source, count := item.ReportingController, item.Count
			if source == "" {
				source = item.Source.Component
			}
			if item.Series != nil {
				count = item.Series.Count
			}
			out = append(out, Event{ID: string(item.UID), Node: item.InvolvedObject.Name, Type: item.Type,
				Reason: item.Reason, Source: source, Count: max(1, count), SeenAt: seen})
		}
		slices.SortFunc(out, func(a, b Event) int {
			if timeOrder := b.SeenAt.Compare(a.SeenAt); timeOrder != 0 {
				return timeOrder
			}
			return strings.Compare(a.ID, b.ID)
		})
		out = out[:min(len(out), historyLimit)]
		if page.Continue == "" {
			return out, nil
		}
		opts.Continue = page.Continue
	}
}

func wait(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
