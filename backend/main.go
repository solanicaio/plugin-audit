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
// The daemon logs in to the OpenEverest API as EVEREST_SERVICE_USER with
// POST /v1/auth/token.
package main

import (
	"context"
	"embed"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/openeverest/plugin-audit/backend/internal/api"
	"github.com/openeverest/plugin-audit/backend/internal/config"
	"github.com/openeverest/plugin-audit/backend/internal/consumer"
	"github.com/openeverest/plugin-audit/backend/internal/settings"
	"github.com/openeverest/plugin-audit/backend/internal/store"
)

//go:embed dist/main.js
var distFS embed.FS

//go:embed dist/icon.png
var iconData []byte

func main() {
	cfg := config.FromEnv()

	dsn, dbInfo := cfg.DBPath, cfg.DBDriver+" "+cfg.DBPath
	if cfg.DBDriver == "postgres" {
		// The URI holds the password, so it isn't logged.
		dsn, dbInfo = cfg.DBURI, cfg.DBDriver
	}
	st, err := store.Open(cfg.DBDriver, dsn)
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	defer st.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start the SSE event consumer in the background.
	cons := consumer.New(cfg, st)
	go cons.Run(ctx)

	mux := http.NewServeMux()
	runtimeSettings, settingsErr := settings.NewInCluster(cfg, cons.Token)
	if settingsErr != nil {
		log.Printf("runtime storage settings unavailable: %v", settingsErr)
	}
	api.Register(mux, st, distFS, iconData, settings.NewHandler(runtimeSettings, settingsErr))

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("plugin-audit listening on :%s (everest API: %s, db: %s)",
			cfg.Port, cfg.EverestAPIURL, dbInfo)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server error: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	log.Println("shutting down")

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	_ = srv.Shutdown(shutdownCtx)
	cancel()
}
