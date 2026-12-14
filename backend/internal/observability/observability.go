package observability

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Runtime struct {
	started          time.Time
	driver           atomic.Value
	storeReady       atomic.Bool
	ingested         atomic.Uint64
	ingestErrors     atomic.Uint64
	reconnects       atomic.Uint64
	cursorUpdates    atomic.Uint64
	retentionRuns    atomic.Uint64
	retentionDeletes atomic.Uint64
	retentionErrors  atomic.Uint64
	capacityErrors   atomic.Uint64
	requests         sync.Map
	mu               sync.RWMutex
	storeError       string
	consumerState    string
	consumerError    string
	lastEventAt      time.Time
	lastCursorAt     time.Time
	probe            func() error
	pool             func() PoolStats
	capacityStats    CapacityStats
	capacityAt       time.Time
	schemaVersion    int
	retentionCutoff  time.Time
	lastRetention    time.Time
	lastDeleted      int64
}

type PoolStats struct {
	OpenConnections int
	InUse           int
	Idle            int
	MaxOpen         int
	WaitCount       int64
	WaitDuration    time.Duration
}

type CapacityStats struct {
	Rows          int64
	DatabaseBytes int64
	OldestEventAt *time.Time
	NewestEventAt *time.Time
}

type requestMetric struct {
	count  atomic.Uint64
	errors atomic.Uint64
	nanos  atomic.Uint64
}

type Snapshot struct {
	Store struct {
		Driver        string `json:"driver"`
		Ready         bool   `json:"ready"`
		SchemaVersion int    `json:"schemaVersion"`
		Error         string `json:"error,omitempty"`
	} `json:"store"`
	Consumer struct {
		State          string     `json:"state"`
		Error          string     `json:"error,omitempty"`
		LastEventAt    *time.Time `json:"lastEventAt,omitempty"`
		LastCursorAt   *time.Time `json:"lastCursorAt,omitempty"`
		LastEventAge   string     `json:"lastEventAge,omitempty"`
		LastCursorAge  string     `json:"lastCursorAge,omitempty"`
		EventsIngested uint64     `json:"eventsIngested"`
		Reconnects     uint64     `json:"reconnects"`
	} `json:"consumer"`
	Retention struct {
		LastRunAt *time.Time `json:"lastRunAt,omitempty"`
		CutoffAt  *time.Time `json:"cutoffAt,omitempty"`
		Deleted   int64      `json:"deleted"`
		Errors    uint64     `json:"errors"`
	} `json:"retention"`
	Uptime string `json:"uptime"`
}

func New(driver string) *Runtime {
	r := &Runtime{
		started:       time.Now().UTC(),
		consumerState: "starting",
	}
	r.driver.Store(driver)
	return r
}

func (r *Runtime) SetProbe(
	driver string,
	probe func() error,
	pool func() PoolStats,
) {
	r.driver.Store(driver)
	r.mu.Lock()
	r.probe = probe
	r.pool = pool
	r.mu.Unlock()
	if probe == nil {
		r.SetStoreReady(false, "storage is unavailable")
		return
	}
	r.SetStoreReady(true, "")
}

func (r *Runtime) SetStoreReady(ready bool, message string) {
	r.storeReady.Store(ready)
	r.mu.Lock()
	r.storeError = message
	r.mu.Unlock()
}

func (r *Runtime) SetSchemaVersion(version int) {
	r.mu.Lock()
	r.schemaVersion = version
	r.mu.Unlock()
}

func (r *Runtime) SetCapacity(stats CapacityStats, err error) {
	r.mu.Lock()
	if err == nil {
		r.capacityStats = stats
		r.capacityAt = time.Now().UTC()
	}
	r.mu.Unlock()
	if err != nil {
		r.capacityErrors.Add(1)
	}
}

func (r *Runtime) RetentionCompleted(at, cutoff time.Time, deleted int64, err error) {
	r.retentionRuns.Add(1)
	r.retentionDeletes.Add(uint64(deleted))
	r.mu.Lock()
	r.lastRetention = at
	r.retentionCutoff = cutoff
	r.lastDeleted = deleted
	r.mu.Unlock()
	if err != nil {
		r.retentionErrors.Add(1)
	}
}

func (r *Runtime) CheckStore() (bool, string) {
	r.mu.RLock()
	probe, currentError := r.probe, r.storeError
	r.mu.RUnlock()
	if probe == nil {
		return false, currentError
	}
	if err := probe(); err != nil {
		const unavailable = "audit store is unreachable"
		r.SetStoreReady(false, unavailable)
		return false, unavailable
	}
	r.SetStoreReady(true, "")
	return true, ""
}

func (r *Runtime) Consumer(state, failure string) {
	r.mu.Lock()
	r.consumerState = state
	r.consumerError = ""
	if failure != "" {
		r.consumerError = "consumer is not connected"
	}
	r.mu.Unlock()
}

func (r *Runtime) EventIngested(at time.Time, err error) {
	if err != nil {
		r.ingestErrors.Add(1)
		return
	}
	r.ingested.Add(1)
	r.mu.Lock()
	r.lastEventAt = at
	r.mu.Unlock()
}

func (r *Runtime) CursorSaved(at time.Time) {
	r.cursorUpdates.Add(1)
	r.mu.Lock()
	r.lastCursorAt = at
	r.mu.Unlock()
}

func (r *Runtime) Reconnected() {
	r.reconnects.Add(1)
}

func (r *Runtime) Snapshot() Snapshot {
	now := time.Now().UTC()
	var out Snapshot
	out.Uptime = now.Sub(r.started).Round(time.Second).String()
	driver, _ := r.driver.Load().(string)
	out.Store.Driver = driver
	out.Store.Ready = r.storeReady.Load()
	r.mu.RLock()
	out.Store.Error = r.storeError
	out.Store.SchemaVersion = r.schemaVersion
	out.Consumer.State = r.consumerState
	out.Consumer.Error = r.consumerError
	lastEvent, lastCursor := r.lastEventAt, r.lastCursorAt
	lastRetention, retentionCutoff := r.lastRetention, r.retentionCutoff
	out.Retention.Deleted = r.lastDeleted
	r.mu.RUnlock()
	out.Consumer.EventsIngested = r.ingested.Load()
	out.Consumer.Reconnects = r.reconnects.Load()
	out.Retention.Errors = r.retentionErrors.Load()
	if !lastRetention.IsZero() {
		out.Retention.LastRunAt = &lastRetention
	}
	if !retentionCutoff.IsZero() {
		out.Retention.CutoffAt = &retentionCutoff
	}
	if !lastEvent.IsZero() {
		out.Consumer.LastEventAt = &lastEvent
		out.Consumer.LastEventAge = now.Sub(lastEvent).Round(time.Second).String()
	}
	if !lastCursor.IsZero() {
		out.Consumer.LastCursorAt = &lastCursor
		out.Consumer.LastCursorAge = now.Sub(lastCursor).Round(time.Second).String()
	}
	return out
}

func (r *Runtime) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		ready, failure := r.CheckStore()
		if !ready {
			http.Error(w, failure, http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(r.Snapshot())
	})
	mux.HandleFunc("GET /metrics", r.serveMetrics)
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(data)
}

func (r *Runtime) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		start := time.Now()
		writer := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(writer, req)
		status := writer.status
		if status == 0 {
			status = http.StatusOK
		}
		path := req.Pattern
		if path == "" {
			path = "unmatched"
		}
		key := req.Method + " " + path
		value, _ := r.requests.LoadOrStore(key, &requestMetric{})
		metric := value.(*requestMetric)
		metric.count.Add(1)
		metric.nanos.Add(uint64(time.Since(start).Nanoseconds()))
		if status >= 400 {
			metric.errors.Add(1)
		}
		log.Printf("level=info component=http method=%s path=%q status=%d duration=%s",
			req.Method, path, status, time.Since(start))
	})
}

func (r *Runtime) serveMetrics(w http.ResponseWriter, _ *http.Request) {
	r.CheckStore()
	snapshot := r.Snapshot()
	ready := 0.0
	if snapshot.Store.Ready {
		ready = 1
	}
	lines := []string{
		"# HELP plugin_audit_info Build/runtime information for the audit plugin.",
		"# TYPE plugin_audit_info gauge",
		fmt.Sprintf("plugin_audit_info{storage_driver=%q} 1", snapshot.Store.Driver),
		"# HELP plugin_audit_store_ready Whether the configured audit store is reachable.",
		"# TYPE plugin_audit_store_ready gauge",
		fmt.Sprintf("plugin_audit_store_ready %g", ready),
		"# HELP plugin_audit_schema_version Current audit database schema version.",
		"# TYPE plugin_audit_schema_version gauge",
		fmt.Sprintf("plugin_audit_schema_version %d", snapshot.Store.SchemaVersion),
		"# HELP plugin_audit_events_ingested_total Events inserted into the audit store.",
		"# TYPE plugin_audit_events_ingested_total counter",
		fmt.Sprintf("plugin_audit_events_ingested_total %d", r.ingested.Load()),
		"# HELP plugin_audit_event_store_errors_total Event persistence failures.",
		"# TYPE plugin_audit_event_store_errors_total counter",
		fmt.Sprintf("plugin_audit_event_store_errors_total %d", r.ingestErrors.Load()),
		"# HELP plugin_audit_consumer_reconnects_total Consumer reconnect attempts.",
		"# TYPE plugin_audit_consumer_reconnects_total counter",
		fmt.Sprintf("plugin_audit_consumer_reconnects_total %d", r.reconnects.Load()),
		"# HELP plugin_audit_consumer_cursor_updates_total Cursor saves.",
		"# TYPE plugin_audit_consumer_cursor_updates_total counter",
		fmt.Sprintf("plugin_audit_consumer_cursor_updates_total %d", r.cursorUpdates.Load()),
		"# HELP plugin_audit_consumer_state Current event consumer state.",
		"# TYPE plugin_audit_consumer_state gauge",
		fmt.Sprintf("plugin_audit_consumer_state{state=%q} 1", snapshot.Consumer.State),
		"# HELP plugin_audit_retention_runs_total Retention cleanup runs.",
		"# TYPE plugin_audit_retention_runs_total counter",
		fmt.Sprintf("plugin_audit_retention_runs_total %d", r.retentionRuns.Load()),
		"# HELP plugin_audit_retention_deleted_events_total Events deleted by retention.",
		"# TYPE plugin_audit_retention_deleted_events_total counter",
		fmt.Sprintf("plugin_audit_retention_deleted_events_total %d", r.retentionDeletes.Load()),
		"# HELP plugin_audit_retention_errors_total Failed retention cleanup runs.",
		"# TYPE plugin_audit_retention_errors_total counter",
		fmt.Sprintf("plugin_audit_retention_errors_total %d", r.retentionErrors.Load()),
	}
	if snapshot.Retention.LastRunAt != nil {
		lines = append(lines,
			"# HELP plugin_audit_retention_last_run_timestamp_seconds Last retention cleanup time.",
			"# TYPE plugin_audit_retention_last_run_timestamp_seconds gauge",
			fmt.Sprintf("plugin_audit_retention_last_run_timestamp_seconds %d",
				snapshot.Retention.LastRunAt.Unix()))
	}
	r.mu.RLock()
	pool := r.pool
	r.mu.RUnlock()
	if pool != nil {
		stats := pool()
		lines = append(lines,
			"# HELP plugin_audit_db_open_connections Number of open database connections.",
			"# TYPE plugin_audit_db_open_connections gauge",
			fmt.Sprintf("plugin_audit_db_open_connections %d", stats.OpenConnections),
			"# HELP plugin_audit_db_in_use_connections Number of database connections in use.",
			"# TYPE plugin_audit_db_in_use_connections gauge",
			fmt.Sprintf("plugin_audit_db_in_use_connections %d", stats.InUse),
			"# HELP plugin_audit_db_idle_connections Number of idle database connections.",
			"# TYPE plugin_audit_db_idle_connections gauge",
			fmt.Sprintf("plugin_audit_db_idle_connections %d", stats.Idle),
			"# HELP plugin_audit_db_max_open_connections Configured maximum open connections.",
			"# TYPE plugin_audit_db_max_open_connections gauge",
			fmt.Sprintf("plugin_audit_db_max_open_connections %d", stats.MaxOpen),
			"# HELP plugin_audit_db_wait_count_total Connections blocked waiting for a database connection.",
			"# TYPE plugin_audit_db_wait_count_total counter",
			fmt.Sprintf("plugin_audit_db_wait_count_total %d", stats.WaitCount),
			"# HELP plugin_audit_db_wait_duration_seconds_total Time blocked waiting for database connections.",
			"# TYPE plugin_audit_db_wait_duration_seconds_total counter",
			fmt.Sprintf("plugin_audit_db_wait_duration_seconds_total %.9f", stats.WaitDuration.Seconds()),
		)
	}
	r.mu.RLock()
	capacity := r.capacityStats
	capacityAt := r.capacityAt
	r.mu.RUnlock()
	if !capacityAt.IsZero() {
		lines = append(lines,
			"# HELP plugin_audit_events_stored_estimate Current audit event row count (exact for SQLite, PostgreSQL estimate).",
			"# TYPE plugin_audit_events_stored_estimate gauge",
			fmt.Sprintf("plugin_audit_events_stored_estimate %d", capacity.Rows),
			"# HELP plugin_audit_database_bytes Current audit database size.",
			"# TYPE plugin_audit_database_bytes gauge",
			fmt.Sprintf("plugin_audit_database_bytes %d", capacity.DatabaseBytes),
		)
		if capacity.OldestEventAt != nil {
			lines = append(lines,
				"# HELP plugin_audit_oldest_event_timestamp_seconds Timestamp of the oldest retained event.",
				"# TYPE plugin_audit_oldest_event_timestamp_seconds gauge",
				fmt.Sprintf("plugin_audit_oldest_event_timestamp_seconds %d",
					capacity.OldestEventAt.Unix()))
		}
	}
	lines = append(lines,
		"# HELP plugin_audit_capacity_errors_total Failed capacity metric reads.",
		"# TYPE plugin_audit_capacity_errors_total counter",
		fmt.Sprintf("plugin_audit_capacity_errors_total %d", r.capacityErrors.Load()),
	)
	if snapshot.Consumer.LastEventAt != nil {
		lines = append(lines,
			"# HELP plugin_audit_consumer_last_event_timestamp_seconds Timestamp of the latest ingested event.",
			"# TYPE plugin_audit_consumer_last_event_timestamp_seconds gauge",
			fmt.Sprintf("plugin_audit_consumer_last_event_timestamp_seconds %d",
				snapshot.Consumer.LastEventAt.Unix()))
	}
	if snapshot.Consumer.LastCursorAt != nil {
		lines = append(lines,
			"# HELP plugin_audit_consumer_last_cursor_timestamp_seconds Timestamp of the latest cursor save.",
			"# TYPE plugin_audit_consumer_last_cursor_timestamp_seconds gauge",
			fmt.Sprintf("plugin_audit_consumer_last_cursor_timestamp_seconds %d",
				snapshot.Consumer.LastCursorAt.Unix()))
	}
	type requestLine struct {
		key    string
		metric *requestMetric
	}
	var requests []requestLine
	r.requests.Range(func(key, value any) bool {
		requests = append(requests, requestLine{key: key.(string), metric: value.(*requestMetric)})
		return true
	})
	sort.Slice(requests, func(i, j int) bool { return requests[i].key < requests[j].key })
	lines = append(lines,
		"# HELP plugin_audit_http_requests_total HTTP requests by method, route, and result.",
		"# TYPE plugin_audit_http_requests_total counter",
		"# HELP plugin_audit_http_request_errors_total HTTP error responses by method and route.",
		"# TYPE plugin_audit_http_request_errors_total counter",
		"# HELP plugin_audit_http_request_duration_seconds_sum Total HTTP request duration.",
		"# TYPE plugin_audit_http_request_duration_seconds_sum counter",
	)
	for _, item := range requests {
		method, path, _ := strings.Cut(item.key, " ")
		labels := fmt.Sprintf(`method=%q,path=%q`, method, path)
		lines = append(lines,
			fmt.Sprintf("plugin_audit_http_requests_total{%s} %d", labels, item.metric.count.Load()),
			fmt.Sprintf("plugin_audit_http_request_errors_total{%s} %d", labels, item.metric.errors.Load()),
			fmt.Sprintf("plugin_audit_http_request_duration_seconds_sum{%s} %.9f",
				labels, float64(item.metric.nanos.Load())/float64(time.Second)),
		)
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	_, _ = fmt.Fprintln(w, strings.Join(lines, "\n"))
}
