package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/atulya-singh/CourtVision/internal/audit"
	"github.com/atulya-singh/CourtVision/internal/cluster"
	"github.com/atulya-singh/CourtVision/internal/fleethealth"
	"github.com/atulya-singh/CourtVision/internal/store"
	"github.com/atulya-singh/CourtVision/internal/types"
)

// ── helpers ───────────────────────────────────────────────────────────────────

func newServer() (*Server, *store.Store) {
	st := store.New()
	return NewServer(st, "0"), st
}

func addDecision(st *store.Store, id string) {
	st.AddDecision(types.Decision{
		ID:        id,
		Timestamp: time.Now(),
		Severity:  types.SeverityMedium,
		Action:    types.ActionNone,
		TargetPod: "test-pod",
		Namespace: "default",
		Reasoning: "test",
	})
}

// ── /api/health ───────────────────────────────────────────────────────────────

func TestHandleHealth(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})

	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("want 200, got %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "ok") {
		t.Errorf("want body with 'ok', got %s", w.Body.String())
	}
}

// ── /api/cluster ──────────────────────────────────────────────────────────────

func TestHandleCluster_EmptyStore(t *testing.T) {
	srv, _ := newServer()
	req := httptest.NewRequest(http.MethodGet, "/api/cluster", nil)
	w := httptest.NewRecorder()
	srv.handleCluster(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("want 200, got %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type: want application/json, got %s", ct)
	}
	// Empty store returns a zero-value snapshot JSON, not an error
	if w.Body.Len() == 0 {
		t.Error("expected non-empty body even for empty store")
	}
}

func TestHandleCluster_WithSnapshot(t *testing.T) {
	srv, st := newServer()
	st.SetSnapshot(&types.ClusterSnapshot{
		Timestamp: time.Now(),
		Pods:      []types.PodMetrics{{PodName: "api-server", Namespace: "default"}},
		Nodes:     []types.NodeMetrics{{NodeName: "node-1"}},
	})

	req := httptest.NewRequest(http.MethodGet, "/api/cluster", nil)
	w := httptest.NewRecorder()
	srv.handleCluster(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("want 200, got %d", w.Code)
	}

	var snap types.ClusterSnapshot
	if err := json.NewDecoder(w.Body).Decode(&snap); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if len(snap.Pods) != 1 || snap.Pods[0].PodName != "api-server" {
		t.Errorf("unexpected snapshot in response: %+v", snap)
	}
}

func TestHandleCluster_MethodNotAllowed(t *testing.T) {
	srv, _ := newServer()
	req := httptest.NewRequest(http.MethodPost, "/api/cluster", nil)
	w := httptest.NewRecorder()
	srv.handleCluster(w, req)

	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("want 405, got %d", w.Code)
	}
}

// ── /api/decisions ────────────────────────────────────────────────────────────

func TestHandleDecisions_Empty(t *testing.T) {
	srv, _ := newServer()
	req := httptest.NewRequest(http.MethodGet, "/api/decisions", nil)
	w := httptest.NewRecorder()
	srv.handleDecisions(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("want 200, got %d", w.Code)
	}

	var got []types.Decision
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
		t.Fatalf("failed to decode: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("want empty array, got %d elements", len(got))
	}
}

func TestHandleDecisions_ReturnsList(t *testing.T) {
	srv, st := newServer()
	addDecision(st, "id-1")
	addDecision(st, "id-2")

	req := httptest.NewRequest(http.MethodGet, "/api/decisions", nil)
	w := httptest.NewRecorder()
	srv.handleDecisions(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("want 200, got %d", w.Code)
	}

	var got []types.Decision
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
		t.Fatalf("failed to decode: %v", err)
	}
	if len(got) != 2 {
		t.Errorf("want 2 decisions, got %d", len(got))
	}
}

func TestHandleDecisions_MethodNotAllowed(t *testing.T) {
	srv, _ := newServer()
	req := httptest.NewRequest(http.MethodDelete, "/api/decisions", nil)
	w := httptest.NewRecorder()
	srv.handleDecisions(w, req)

	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("want 405, got %d", w.Code)
	}
}

// ── read-only guarantee ───────────────────────────────────────────────────────

// TestMutationRoutesRemoved locks in the read-only contract: the old
// approve/reject endpoints must not exist, and a decision must never become
// executable over HTTP. If someone re-adds a mutating route, this fails.
func TestMutationRoutesRemoved(t *testing.T) {
	srv, st := newServer()
	addDecision(st, "id-1")
	handler := srv.routes()

	for _, path := range []string{
		"/api/decisions/id-1/approve",
		"/api/decisions/id-1/reject",
	} {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		if w.Code != http.StatusNotFound {
			t.Errorf("POST %s: want 404 (route removed), got %d", path, w.Code)
		}
	}

	if d := st.GetDecisions()[0]; d.Executed || d.Status == types.StatusExecuted {
		t.Error("a decision must not be executable through the HTTP API anymore")
	}
}

// ── /api/audit (read-only) ────────────────────────────────────────────────────

// TestHandleAudit_ServesTrail proves the audit read endpoint returns the shared
// ring newest-first and stays GET-only.
func TestHandleAudit_ServesTrail(t *testing.T) {
	mem := audit.NewMemorySink(10)
	mem.Record(audit.Event{DecisionID: "1", Cluster: "a", Phase: audit.PhaseExecuting})
	mem.Record(audit.Event{DecisionID: "2", Cluster: "a", Phase: audit.PhaseExecuted})

	srv := &Server{store: store.New(), audit: mem, port: "0"}
	handler := srv.routes()

	req := httptest.NewRequest(http.MethodGet, "/api/audit", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
	var got []audit.Event
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got) != 2 || got[0].DecisionID != "2" {
		t.Errorf("want 2 events newest-first, got %+v", got)
	}

	// POST is rejected: the audit trail is read-only like the rest of the API.
	req = httptest.NewRequest(http.MethodPost, "/api/audit", nil)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /api/audit: want 405, got %d", w.Code)
	}
}

// TestHandleAudit_AbsentWhenNoReader confirms single-cluster/observe-only servers
// (no audit reader) don't expose the route at all.
func TestHandleAudit_AbsentWhenNoReader(t *testing.T) {
	srv := NewServer(store.New(), "0")
	req := httptest.NewRequest(http.MethodGet, "/api/audit", nil)
	w := httptest.NewRecorder()
	srv.routes().ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("audit route should be absent without a reader, got %d", w.Code)
	}
}

// ── CORS middleware ───────────────────────────────────────────────────────────

func TestCORSMiddleware_SetsHeaders(t *testing.T) {
	handler := corsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("CORS origin: want *, got %s", got)
	}
	if methods := w.Header().Get("Access-Control-Allow-Methods"); strings.Contains(methods, "POST") {
		t.Errorf("read-only API must not advertise POST, got %q", methods)
	}
}

func TestCORSMiddleware_PreflightReturns200(t *testing.T) {
	handler := corsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("inner handler should not be called for OPTIONS preflight")
	}))

	req := httptest.NewRequest(http.MethodOptions, "/api/decisions", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("preflight: want 200, got %d", w.Code)
	}
}

func TestNodeHealthFleetScopeAndReadOnly(t *testing.T) {
	server := &Server{
		order:   []string{"team/a", "team-b"},
		workers: map[string]*cluster.ClusterWorker{"team/a": nil, "team-b": nil},
		nodeHealth: map[string]*fleethealth.Observer{
			"team/a": fleethealth.New("team/a"), "team-b": fleethealth.New("team-b"), "unconfigured": fleethealth.New("unconfigured"),
		},
	}
	for _, tc := range []struct {
		method, path string
		status       int
		names        []string
	}{
		{http.MethodGet, "/api/node-health", http.StatusOK, []string{"team/a", "team-b"}},
		{http.MethodGet, "/api/node-health?cluster=team%2Fa", http.StatusOK, []string{"team/a"}},
		{http.MethodGet, "/api/node-health?cluster=unconfigured", http.StatusNotFound, nil},
		{http.MethodPost, "/api/node-health", http.StatusMethodNotAllowed, nil},
	} {
		w := httptest.NewRecorder()
		server.routes().ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.status {
			t.Fatalf("%s %s returned %d, want %d", tc.method, tc.path, w.Code, tc.status)
		}
		if len(tc.names) == 0 {
			continue
		}
		var reports []fleethealth.Snapshot
		if err := json.Unmarshal(w.Body.Bytes(), &reports); err != nil {
			t.Fatal(err)
		}
		if len(reports) != len(tc.names) {
			t.Fatalf("reports = %+v, want %v", reports, tc.names)
		}
		for i, name := range tc.names {
			if reports[i].Cluster != name {
				t.Fatalf("report %d is for %q, want %q", i, reports[i].Cluster, name)
			}
		}
	}
}
