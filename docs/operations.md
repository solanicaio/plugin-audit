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
| HTTP 5xx errors | Sustained errors for 5 minutes, excluding planned rollouts |
| Database wait duration/count | Sustained growth or pool starvation |

The consumer reconnects during normal cursor expiration and network interruption.
Alert on sustained or accelerating reconnects, not a single reconnect.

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
