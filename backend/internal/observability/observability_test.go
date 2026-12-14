package observability

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHealthEndpointsDistinguishLivenessAndReadiness(t *testing.T) {
	runtime := New("postgres")
	runtime.SetProbe("postgres", nil, nil)
	mux := http.NewServeMux()
	runtime.Register(mux)

	live := httptest.NewRecorder()
	mux.ServeHTTP(live, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if live.Code != http.StatusOK {
		t.Fatalf("liveness status = %d, want 200", live.Code)
	}

	ready := httptest.NewRecorder()
	mux.ServeHTTP(ready, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if ready.Code != http.StatusServiceUnavailable {
		t.Fatalf("readiness status = %d, want 503", ready.Code)
	}
}

func TestReadinessRunsStoreProbe(t *testing.T) {
	runtime := New("postgres")
	runtime.SetProbe("postgres", func() error {
		return errors.New("database offline")
	}, nil)
	mux := http.NewServeMux()
	runtime.Register(mux)

	ready := httptest.NewRecorder()
	mux.ServeHTTP(ready, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if ready.Code != http.StatusServiceUnavailable {
		t.Fatalf("readiness status = %d, want 503", ready.Code)
	}
	if !strings.Contains(ready.Body.String(), "audit store is unreachable") {
		t.Fatalf("readiness response does not explain failure: %q", ready.Body.String())
	}
}

func TestMetricsDescribeStoreConsumerAndRequests(t *testing.T) {
	runtime := New("postgres")
	runtime.SetProbe("postgres", func() error { return nil }, func() PoolStats {
		return PoolStats{
			OpenConnections: 3, InUse: 1, Idle: 2,
			MaxOpen: 4, WaitCount: 2, WaitDuration: time.Second,
		}
	})
	runtime.SetSchemaVersion(1)
	now := time.Now().UTC()
	runtime.SetCapacity(CapacityStats{
		Rows:          42,
		DatabaseBytes: 1024,
		OldestEventAt: &now,
	}, nil)
	runtime.Consumer("streaming", "")
	runtime.EventIngested(time.Now().UTC(), nil)
	runtime.CursorSaved(time.Now().UTC())
	runtime.RetentionCompleted(now, now.Add(-time.Hour), 7, nil)

	mux := http.NewServeMux()
	runtime.Register(mux)
	mux.HandleFunc("GET /example", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	handler := runtime.Middleware(mux)
	handler.ServeHTTP(
		httptest.NewRecorder(),
		httptest.NewRequest(http.MethodGet, "/example", nil),
	)
	handler.ServeHTTP(
		httptest.NewRecorder(),
		httptest.NewRequest(http.MethodGet, "/missing", nil),
	)

	metrics := httptest.NewRecorder()
	mux.ServeHTTP(metrics, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := metrics.Body.String()
	for _, metric := range []string{
		"plugin_audit_store_ready 1",
		"plugin_audit_events_ingested_total 1",
		"plugin_audit_consumer_cursor_updates_total 1",
		"plugin_audit_db_open_connections 3",
		"plugin_audit_schema_version 1",
		"plugin_audit_events_stored_estimate 42",
		"plugin_audit_database_bytes 1024",
		"plugin_audit_retention_deleted_events_total 7",
		`plugin_audit_http_requests_total{method="GET",path="GET /example"} 1`,
		`plugin_audit_http_request_errors_total{method="GET",path="unmatched"} 1`,
	} {
		if !strings.Contains(body, metric) {
			t.Errorf("metrics missing %q", metric)
		}
	}
}

func TestSnapshotDoesNotExposeStoreCredentials(t *testing.T) {
	runtime := New("postgres")
	runtime.SetProbe("postgres", func() error {
		return errors.New("postgres://audit:password@db/audit connect failed")
	}, nil)
	runtime.CheckStore()
	serialized := runtime.Snapshot()
	if strings.Contains(serialized.Store.Error, "postgres://") {
		t.Fatalf("snapshot exposes a connection URI: %+v", serialized)
	}

}

func TestSnapshotSanitizesConsumerFailure(t *testing.T) {
	runtime := New("postgres")
	runtime.Consumer("backoff", `event without a name: {"actor":"sensitive"}`)
	snapshot := runtime.Snapshot()
	if strings.Contains(snapshot.Consumer.Error, "sensitive") {
		t.Fatalf("snapshot exposes a consumer payload: %+v", snapshot)
	}
	if snapshot.Consumer.Error != "consumer is not connected" {
		t.Fatalf("unexpected sanitized consumer error: %q", snapshot.Consumer.Error)
	}
}
