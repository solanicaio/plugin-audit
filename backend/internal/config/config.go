package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/openeverest/plugin-audit/backend/internal/core"
)

// Config holds runtime configuration sourced from environment variables and
// projected files.
type Config struct {
	// Port is the HTTP port the backend listens on.
	Port string

	// Core is where OpenEverest is: its API server's URL (e.g.
	// http://openeverest-server.openeverest-system.svc:8080) and namespace.
	Core core.Location

	// ServiceTokenPath is where the chart projects the pod-bound ServiceAccount
	// token used to obtain a plugin workload token (spec 003 §10.4).
	ServiceTokenPath string

	// ServiceUser and ServicePassword are the credentials of an OpenEverest
	// user the daemon logs in as on hosts without workload token exchange
	// (OPENEVEREST_USERNAME and OPENEVEREST_PASSWORD).
	ServiceUser     string
	ServicePassword string

	// DBDriver is the storage driver: sqlite or postgres.
	DBDriver string

	// DBPath is the on-disk location of the SQLite database.
	DBPath string

	// DBURI is the connection URI of the PostgreSQL database.
	DBURI string

	// RuntimeNamespace and RuntimeDeployment identify the plugin workload when
	// storage settings are changed from the UI.
	RuntimeNamespace  string
	RuntimeDeployment string
	// RuntimeContainer is the container in RuntimeDeployment whose environment
	// is updated.
	RuntimeContainer string
	// RuntimeSecret is the Secret created for a URI or instance connection.
	RuntimeSecret string
	// RuntimeConfigMap is the non-Helm-managed desired storage state.
	RuntimeConfigMap string

	// Cluster is the OpenEverest cluster whose lifecycle events are recorded.
	Cluster string

	// Namespaces, Kinds and Reasons are optional comma-separated filters passed
	// to the events API. Empty means all.
	Namespaces string
	Kinds      string
	Reasons    string

	RetentionEnabled          bool
	RetentionMaxAge           time.Duration
	RetentionInterval         time.Duration
	RetentionBatchSize        int
	RetentionMaxDeletesPerRun int64
}

func FromEnv() (Config, error) {
	enabled, err := parseBool("AUDIT_RETENTION_ENABLED", "false")
	if err != nil {
		return Config{}, err
	}
	maxAge, err := parseDuration("AUDIT_RETENTION_MAX_AGE", "2160h")
	if err != nil {
		return Config{}, err
	}
	interval, err := parseDuration("AUDIT_RETENTION_INTERVAL", "24h")
	if err != nil {
		return Config{}, err
	}
	batchSize, err := parsePositiveInt("AUDIT_RETENTION_BATCH_SIZE", "1000")
	if err != nil {
		return Config{}, err
	}
	maxDeletes, err := parsePositiveInt64("AUDIT_RETENTION_MAX_DELETES_PER_RUN", "100000")
	if err != nil {
		return Config{}, err
	}
	loc, err := core.Locate(os.Getenv)
	if err != nil {
		return Config{}, err
	}
	cfg := Config{
		Port:             getenv("PORT", "8080"),
		Core:             loc,
		ServiceTokenPath: getenv("AUDIT_WORKLOAD_TOKEN_PATH", DefaultWorkloadTokenPath),
		ServiceUser:      os.Getenv("OPENEVEREST_USERNAME"),
		ServicePassword:  os.Getenv("OPENEVEREST_PASSWORD"),
		DBDriver:         getenv("AUDIT_DB_DRIVER", "sqlite"),
		DBPath:           getenv("AUDIT_DB_PATH", "/data/audit.db"),
		DBURI:            os.Getenv("AUDIT_DB_URI"),
		RuntimeNamespace: os.Getenv("AUDIT_RUNTIME_NAMESPACE"),
		RuntimeDeployment: os.Getenv(
			"AUDIT_RUNTIME_DEPLOYMENT",
		),
		RuntimeContainer:          getenv("AUDIT_RUNTIME_CONTAINER", "audit"),
		RuntimeSecret:             getenv("AUDIT_RUNTIME_SECRET", "audit-postgres"),
		RuntimeConfigMap:          getenv("AUDIT_RUNTIME_CONFIG_MAP", "audit-storage"),
		Cluster:                   getenv("AUDIT_CLUSTER", "main"),
		Namespaces:                os.Getenv("AUDIT_NAMESPACES"),
		Kinds:                     os.Getenv("AUDIT_KINDS"),
		Reasons:                   os.Getenv("AUDIT_REASONS"),
		RetentionEnabled:          enabled,
		RetentionMaxAge:           maxAge,
		RetentionInterval:         interval,
		RetentionBatchSize:        batchSize,
		RetentionMaxDeletesPerRun: maxDeletes,
	}
	if enabled && maxAge <= 0 {
		return Config{}, errors.New("AUDIT_RETENTION_MAX_AGE must be positive when retention is enabled")
	}
	if interval <= 0 {
		return Config{}, errors.New("AUDIT_RETENTION_INTERVAL must be positive")
	}
	return cfg, nil
}

// DefaultWorkloadTokenPath is where the chart projects the pod-bound
// ServiceAccount token, unless AUDIT_WORKLOAD_TOKEN_PATH says otherwise.
const DefaultWorkloadTokenPath = "/var/run/secrets/openeverest/token"

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func parseBool(key, def string) (bool, error) {
	raw := getenv(key, def)
	value, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s must be true or false: %w", key, err)
	}
	return value, nil
}

func parseDuration(key, def string) (time.Duration, error) {
	raw := getenv(key, def)
	value, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be a Go duration: %w", key, err)
	}
	return value, nil
}

func parsePositiveInt(key, def string) (int, error) {
	value, err := parsePositiveInt64(key, def)
	if err != nil {
		return 0, err
	}
	return int(value), nil
}

func parsePositiveInt64(key, def string) (int64, error) {
	raw := getenv(key, def)
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer", key)
	}
	return value, nil
}
