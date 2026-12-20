package nodehealth

import (
	"reflect"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

// IncidentEvent describes a change observed by a single node-health watch.
type IncidentEvent struct {
	Cluster    string    `json:"cluster"`
	ObservedAt time.Time `json:"observed_at"`
	FirstSeen  time.Time `json:"first_seen"`
	Previous   string    `json:"previous_state,omitempty"`
	Node
}

type incidentKey struct {
	cluster string
	uid     types.UID
}

type activeIncident struct {
	event      IncidentEvent
	unresolved map[corev1.NodeConditionType]struct{}
}

type Timeline struct {
	active map[incidentKey]activeIncident
}

// Observe emits changes to active incidents. A missing node or condition is
// recorded separately from positive evidence that a fault cleared.
func (t *Timeline) Observe(report Report, now time.Time) []IncidentEvent {
	next := make(map[incidentKey]activeIncident)
	var events []IncidentEvent
	seen := make(map[incidentKey]struct{}, len(report.Nodes))
	for _, node := range report.Nodes {
		key := incidentKey{cluster: report.Cluster, uid: node.UID}
		seen[key] = struct{}{}
		incident, active := t.active[key]
		faults := faultConditions(node.Conditions)
		if !active && len(faults) == 0 {
			continue
		}
		if !active {
			incident.unresolved = make(map[corev1.NodeConditionType]struct{})
		}
		for _, condition := range node.Conditions {
			if condition.Status == corev1.ConditionTrue {
				delete(incident.unresolved, condition.Type)
			}
		}
		for _, condition := range faults {
			incident.unresolved[condition.Type] = struct{}{}
		}
		if len(faults) == 0 {
			resolution := "recovered"
			if len(incident.unresolved) != 0 {
				resolution = "signal_lost"
			}
			events = append(events, closeIncident(incident.event, resolution, now))
			continue
		}
		node.Conditions = faults
		event := IncidentEvent{Cluster: report.Cluster, ObservedAt: now, FirstSeen: now, Node: node}
		if active {
			event.FirstSeen = incident.event.FirstSeen
			event.Previous = incident.event.State
		}
		if !active || !reflect.DeepEqual(incident.event.Node, event.Node) {
			events = append(events, event)
		}
		incident.event = event
		next[key] = incident
	}
	for key, incident := range t.active {
		if key.cluster != report.Cluster {
			next[key] = incident
			continue
		}
		if _, present := seen[key]; !present {
			events = append(events, closeIncident(incident.event, "node_removed", now))
		}
	}
	t.active = next
	// Emit the end of an old incident before a new node with the same name.
	slices.SortStableFunc(events, func(a, b IncidentEvent) int {
		if byName := strings.Compare(a.Name, b.Name); byName != 0 {
			return byName
		}
		if byStart := a.FirstSeen.Compare(b.FirstSeen); byStart != 0 {
			return byStart
		}
		if (a.State == "node_removed") != (b.State == "node_removed") {
			if a.State == "node_removed" {
				return -1
			}
			return 1
		}
		return strings.Compare(string(a.UID), string(b.UID))
	})
	return events
}

func faultConditions(conditions []Condition) []Condition {
	var faults []Condition
	for _, condition := range conditions {
		if isFault(condition.Type, condition.Status) {
			faults = append(faults, condition)
		}
	}
	return faults
}

func closeIncident(previous IncidentEvent, state string, now time.Time) IncidentEvent {
	previous.ObservedAt = now
	previous.Previous = previous.State
	previous.State = state
	previous.Blocker = ""
	return previous
}
