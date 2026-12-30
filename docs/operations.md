# Audit plugin operations

## Health endpoints

The plugin exposes three operational endpoints:

- `GET /healthz`: liveness. It is successful while the process can serve HTTP.
- `GET /readyz`: readiness. It opens/pings the configured SQLite or PostgreSQL store.
- `GET /api/health`: authenticated JSON with store readiness, consumer state,
  consumer failure, latest ingested event/cursor ages, and uptime.
- `GET /metrics`: authenticated Prometheus exposition.

When a configured store cannot be opened, the plugin intentionally stays alive
but unready. The Service publishes not-ready addresses so **Settings → Audit
Log** remains reachable and an operator can select SQLite or another PostgreSQL
source. Audit read/export endpoints return 503 until storage is healthy.

## Prometheus checks

Start with alerts on:

| Signal | Suggested alert |
| --- | --- |
| `plugin_audit_store_ready` | 0 for 2 minutes |
| Consumer cursor/event age | No update for longer than the expected event stream interval, after confirming the cluster has event activity |
| `plugin_audit_consumer_reconnects_total` rate | Sustained increase for 10 minutes |
| `plugin_audit_event_store_errors_total` increase | Any non-zero increase; page for repeated errors |
| `plugin_audit_events_stored_estimate` / database size | Alert before the volume or database quota is exhausted; PostgreSQL row count is planner-estimated |
| `plugin_audit_oldest_event_timestamp_seconds` | Detect retention that is not preserving the expected compliance window |
| HTTP 5xx errors | Sustained errors for 5 minutes, excluding planned rollouts |
| Database wait duration/count | Sustained growth or pool starvation |

The consumer reconnects during normal cursor expiration and network interruption.
Alert on sustained or accelerating reconnects, not a single reconnect.

## Schema compatibility

The store records its schema version in `schema_migrations`. The current
version is exposed by `/api/health` and `plugin_audit_schema_version`.

Migrations are ordered and run in a transaction. A failed migration rolls back
and keeps the version unrecorded, so the next startup retries it. A database
whose recorded version is newer than the binary is refused at startup with an
explicit downgrade warning.

Run database backup and restore procedures before testing a plugin version
upgrade. Downgrade the plugin only to a binary that supports the database's
recorded schema version. The newer binary never reverses schema migrations.

## Backup and restore

### SQLite

Stop the audit Deployment or use a SQLite-aware backup tool. A raw file copy
must include the WAL state; copying only a live `audit.db` while the WAL has
changes can produce an incomplete backup.

For an offline backup, scale the Deployment to zero, start a temporary Pod that
mounts `audit-data` at `/data`, copy the complete stopped `/data` directory,
and then delete the helper and restore the replica count. Copying the directory
includes any remaining `audit.db-wal` and `audit.db-shm` sidecars. The
commands use `openeverest-system`; use the namespace the plugin is installed in
(`everest-system` on installs migrated from v1):

```bash
kubectl -n openeverest-system scale deployment/audit --replicas=0
kubectl -n openeverest-system run audit-backup --image=busybox:1.37 \
  --restart=Never --overrides='{"spec":{"volumes":[{"name":"data","persistentVolumeClaim":{"claimName":"audit-data"}}],"containers":[{"name":"audit-backup","image":"busybox:1.37","command":["sh","-c","sleep 3600"],"volumeMounts":[{"name":"data","mountPath":"/data"}]}]}}'
kubectl -n openeverest-system wait --for=condition=Ready pod/audit-backup
mkdir -p ./audit-backup
kubectl -n openeverest-system cp audit-backup:/data ./audit-backup
kubectl -n openeverest-system delete pod/audit-backup
kubectl -n openeverest-system scale deployment/audit --replicas=1
```

Restore uses the same helper Pod while the Deployment is scaled to zero. Remove
`/data/audit.db`, `/data/audit.db-wal`, and `/data/audit.db-shm` first, then
copy the complete backed-up data directory into `/data`. Never leave stale
sidecars from another database next to a restored main file. Startup verifies
the schema version before serving requests.

### PostgreSQL

Back up only the audit database with a PostgreSQL-native logical backup:

```bash
pg_dump --format=custom --file=audit.dump "$POSTGRES_URI"
pg_restore --clean --if-exists --no-owner --single-transaction \
  --dbname="$TARGET_POSTGRES_URI" audit.dump
```

The restore target must be writable by the audit database user, and its
`schema_migrations` version must be supported by the binary. Retention is
independent of logical backup retention.

## Retention and maintenance

Retention is disabled by default. Enabling it through chart values deletes rows
older than `retention.maxAge`, in batches bounded by `batchSize` and
`maxDeletesPerRun`. Cleanup runs immediately on plugin startup and then at
`retention.interval`.

```yaml
retention:
  enabled: true
  maxAge: 2160h
  interval: 24h
  batchSize: 1000
  maxDeletesPerRun: 100000
```

Cleanup is destructive and is not a backup. Export any data required by a
compliance policy before enabling or shortening retention. On any delete error,
the current batch stops and no database maintenance runs. After a non-empty
cleanup:

- SQLite runs `wal_checkpoint(TRUNCATE)` and `VACUUM`.
- PostgreSQL runs `VACUUM (ANALYZE) events`.

The configured PostgreSQL user therefore must own the `events` relation or be
allowed to vacuum it. When retention is disabled, the plugin does not run
VACUUM; rely on normal PostgreSQL autovacuum.

Pending maintenance is stored atomically with a successful delete. If VACUUM
fails, the next scheduled run retries it even when no additional rows expire,
including after a plugin restart.

## Durable runtime storage

Helm values are initial defaults. At startup the plugin materializes the effective
choice in a ConfigMap named by `AUDIT_RUNTIME_CONFIG_MAP` (the default chart name
is `audit-storage`). This ConfigMap is owned by the audit Deployment and is not
managed by Helm, so a `helm upgrade` does not replace runtime choices. The first
upgrade from a release predating this ConfigMap preserves the old UI-managed
Deployment selection before materializing it.

When upgrading from the first runtime-settings implementation, Helm may report
a server-side apply ownership conflict for `AUDIT_DB_URI` because that older
implementation patched the Deployment directly. Perform that one upgrade with
Helm's `--force-conflicts` option to transfer the field to Helm. The new backend
does not patch storage environment fields, so later upgrades are ordinary
upgrades.

At startup the plugin resolves storage in this order:

1. durable runtime ConfigMap;
2. Helm-provided Deployment environment;
3. built-in SQLite defaults.

Connection URIs are stored in a Secret. The durable ConfigMap contains only the
driver, source, Secret name, and optional OpenEverest instance reference.

If a durable ConfigMap names a missing or invalid Secret, startup does **not**
silently fall back to the Helm value. It enters degraded mode for explicit
operator recovery.

## Credential and storage recovery

1. Open **Settings → Audit Log**.
2. Select SQLite or a valid PostgreSQL URI/Secret/instance.
3. Save. The connection is validated before the Deployment rolls.
4. Wait for `/readyz` and the consumer state to recover.

For break-glass recovery, delete `audit-storage` to return to Helm-provided
defaults and restart the audit Deployment. Deleting the ConfigMap discards the
runtime selection, not audit rows. Do not delete the PostgreSQL credentials or
database unless data loss is intended.

## Logs

HTTP access records contain level, component, method, route pattern, status, and
duration. They intentionally omit request bodies, authorization headers, Secret
data, and PostgreSQL connection strings. Do not log the durable Secret's `uri`
value in diagnostics.
