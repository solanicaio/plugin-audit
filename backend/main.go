// Plugin-audit backend.
//
// Operates in three modes simultaneously (see spec 003 §6.2 / §10):
//
//  1. Event consumer — lists and then watches the lifecycle events of a
//     cluster (GET /v1/clusters/{cluster}/events) and persists them into
//     SQLite or PostgreSQL.
//  2. Request handler — serves POST /api/events/query, /api/events/get,
//     /api/facets and /api/stats so the UI can browse the audit log.
//  3. Bundle host — serves /main.js and /icon.png for the frontend.
//
// The daemon exchanges a projected ServiceAccount token for an OpenEverest
// workload token. Legacy hosts can still use OPENEVEREST_USERNAME and
// OPENEVEREST_PASSWORD.
//
// It finds OpenEverest through OPENEVEREST_URL and OPENEVEREST_NAMESPACE, else
// core's default Service in its own namespace (see internal/core).
package main

import (
	"context"
	"embed"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/openeverest/plugin-audit/backend/internal/api"
	"github.com/openeverest/plugin-audit/backend/internal/config"
	"github.com/openeverest/plugin-audit/backend/internal/consumer"
	"github.com/openeverest/plugin-audit/backend/internal/observability"
	"github.com/openeverest/plugin-audit/backend/internal/retention"
	"github.com/openeverest/plugin-audit/backend/internal/settings"
	"github.com/openeverest/plugin-audit/backend/internal/store"
)

//go:embed dist/main.js
var distFS embed.FS

//go:embed dist/icon.png
var iconData []byte

func main() {
	cfg, err := config.FromEnv()
	if err != nil {
		log.Fatalf("level=fatal component=config error=%q", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runtimeSettings, settingsErr := settings.NewInCluster(cfg, nil)
	var startupStoreErr error
	if settingsErr != nil {
		log.Printf("level=warn component=settings state=unavailable error=%q", settingsErr)
	} else {
		resolved, err := runtimeSettings.Resolve(ctx, cfg)
		cfg = resolved
		if err != nil {
			startupStoreErr = err
			log.Printf("level=error component=settings action=resolve_storage error=%q", err)
		}
	}

	observer := observability.New(cfg.DBDriver)
	dsn, dbInfo := cfg.DBPath, cfg.DBDriver+" "+cfg.DBPath
	if cfg.DBDriver == "postgres" {
		// The URI holds the password, so it isn't logged.
		dsn, dbInfo = cfg.DBURI, cfg.DBDriver
	}
	var st store.Store
	storeErr := startupStoreErr
	if storeErr == nil {
		st, storeErr = store.Open(cfg.DBDriver, dsn)
	}
	if storeErr == nil {
		schemaCtx, schemaCancel := context.WithTimeout(ctx, 5*time.Second)
		version, versionErr := st.SchemaVersion(schemaCtx)
		schemaCancel()
		if versionErr != nil {
			_ = st.Close()
			st = nil
			storeErr = fmt.Errorf("read schema version: %w", versionErr)
		} else {
			observer.SetSchemaVersion(version)
		}
	}
	if storeErr != nil {
		log.Printf("level=error component=store state=unavailable recovery=true error=%q",
			storeErr)
		observer.SetProbe(cfg.DBDriver, nil, nil)
	} else {
		observer.SetProbe(cfg.DBDriver, func() error {
			probeCtx, probeCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer probeCancel()
			return st.Ping(probeCtx)
		}, func() observability.PoolStats {
			stats := st.PoolStats()
			return observability.PoolStats{
				OpenConnections: stats.OpenConnections,
				InUse:           stats.InUse,
				Idle:            stats.Idle,
				MaxOpen:         stats.MaxOpen,
				WaitCount:       stats.WaitCount,
				WaitDuration:    stats.WaitDuration,
			}
		})
		go sampleCapacity(ctx, st, observer)
		defer st.Close()
	}

	cons := consumer.New(cfg, st)
	cons.Observe(observer)
	if st != nil {
		go cons.Run(ctx)
		policy := retention.Policy{
			Enabled:          cfg.RetentionEnabled,
			MaxAge:           cfg.RetentionMaxAge,
			Interval:         cfg.RetentionInterval,
			BatchSize:        cfg.RetentionBatchSize,
			MaxDeletesPerRun: cfg.RetentionMaxDeletesPerRun,
		}
		if err := policy.Validate(); err != nil {
			observer.SetStoreReady(false, err.Error())
			log.Printf("level=error component=retention state=unavailable error=%q", err)
		} else if policy.Enabled {
			go retention.Run(ctx, st, policy, time.Now, func(
				result retention.Result,
				err error,
			) {
				at := time.Now().UTC()
				observer.RetentionCompleted(at, result.Before, result.Deleted, err)
				if err != nil {
					log.Printf("level=error component=retention error=%q deleted=%d cutoff=%s",
						err, result.Deleted, result.Before.Format(time.RFC3339))
					return
				}
				log.Printf("level=info component=retention deleted=%d cutoff=%s",
					result.Deleted, result.Before.Format(time.RFC3339))
			})
		}
	} else {
		observer.Consumer("unavailable", storeErr.Error())
	}
	if runtimeSettings != nil {
		runtimeSettings.SetServiceToken(cons.Token)
	}

	mux := http.NewServeMux()
	observer.Register(mux)
	api.Register(mux, st, distFS, iconData, settings.NewHandler(runtimeSettings, settingsErr))

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           observer.Middleware(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("level=info component=server action=listen port=%s openeverest_url=%q openeverest_namespace=%q db=%q",
			cfg.Port, cfg.Core.URL, cfg.Core.Namespace, dbInfo)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("level=fatal component=server error=%q", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	log.Printf("level=info component=server action=shutdown")

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	_ = srv.Shutdown(shutdownCtx)
	cancel()
}

func sampleCapacity(
	ctx context.Context,
	st store.Store,
	observer *observability.Runtime,
) {
	sample := func() {
		probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		stats, err := st.Capacity(probeCtx)
		observer.SetCapacity(observability.CapacityStats{
			Rows:          stats.Rows,
			DatabaseBytes: stats.DatabaseBytes,
			OldestEventAt: stats.OldestEventAt,
			NewestEventAt: stats.NewestEventAt,
		}, err)
	}
	sample()
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sample()
		}
	}
}
