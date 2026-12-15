package config

import (
	"strings"
	"testing"
	"time"
)

func TestRetentionConfigDefaultsToDisabled(t *testing.T) {
	t.Setenv("AUDIT_RETENTION_ENABLED", "")
	t.Setenv("AUDIT_RETENTION_MAX_AGE", "")
	t.Setenv("AUDIT_RETENTION_INTERVAL", "")
	t.Setenv("AUDIT_RETENTION_BATCH_SIZE", "")
	t.Setenv("AUDIT_RETENTION_MAX_DELETES_PER_RUN", "")

	cfg, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}

	if cfg.RetentionEnabled {
		t.Fatal("retention is enabled by default")
	}
	if cfg.RetentionMaxAge != 90*24*time.Hour ||
		cfg.RetentionInterval != 24*time.Hour ||
		cfg.RetentionBatchSize != 1000 ||
		cfg.RetentionMaxDeletesPerRun != 100000 {
		t.Fatalf("unexpected retention defaults: %+v", cfg)
	}
}

func TestServiceTokenPathDefaultsToProjectedToken(t *testing.T) {
	t.Setenv("EVEREST_TOKEN_PATH", "")

	cfg, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ServiceTokenPath != "/var/run/secrets/everest/token" {
		t.Fatalf("ServiceTokenPath = %q", cfg.ServiceTokenPath)
	}
}

func TestRetentionConfigRejectsUnsafeOrInvalidValues(t *testing.T) {
	tests := []struct {
		name  string
		key   string
		value string
		match string
	}{
		{
			name:  "zero max age",
			key:   "AUDIT_RETENTION_ENABLED",
			value: "true",
		},
		{
			name:  "invalid enabled",
			key:   "AUDIT_RETENTION_ENABLED",
			value: "sometimes",
		},
		{
			name:  "invalid interval",
			key:   "AUDIT_RETENTION_INTERVAL",
			value: "tomorrow",
		},
		{
			name:  "zero batch",
			key:   "AUDIT_RETENTION_BATCH_SIZE",
			value: "0",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("AUDIT_RETENTION_MAX_AGE", "1h")
			t.Setenv("AUDIT_RETENTION_INTERVAL", "1h")
			t.Setenv("AUDIT_RETENTION_BATCH_SIZE", "10")
			t.Setenv("AUDIT_RETENTION_MAX_DELETES_PER_RUN", "100")
			t.Setenv(test.key, test.value)
			if test.name == "zero max age" {
				t.Setenv("AUDIT_RETENTION_MAX_AGE", "0s")
			}
			_, err := FromEnv()
			if err == nil {
				t.Fatal("invalid config accepted")
			}
			if test.match != "" && !strings.Contains(err.Error(), test.match) {
				t.Fatalf("error %q does not contain %q", err, test.match)
			}
		})
	}
}
