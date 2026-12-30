# OpenEverest Audit Plugin

A generic plugin (spec [`003-generic-plugins`](https://github.com/openeverest/specs/blob/main/specs/003-generic-plugins.md)) that subscribes to the OpenEverest event stream, persists every captured event, and exposes a UI to browse, filter and search the audit log.

Built for compliance and operational forensics: who did what, when, to which resource.

---

## Status — MVP (Phase 1)

| Area | Phase 1 (this release) | Phase 2 | Phase 3 | Phase 4 |
| --- | --- | --- | --- | --- |
| Storage | SQLite or external PostgreSQL, versioned schema, opt-in retention | — | Cross-store migration | — |
| UI | Filter, search, JSON drawer | Saved views | MUI + theming | — |
| Operability | Health/readiness, metrics, structured logs, single replica | — | dashboards / alert bundles | — |
| Delivery | — | — | — | Webhook / Slack / S3 export |

The MVP is **deployable end-to-end**: a Helm chart installs the Plugin CR, the backend daemon consumes SSE events from the host and stores them in SQLite or PostgreSQL, and the React extension renders the audit log at `/plugins/plugin-audit` in the OpenEverest UI.

The audit log page shows the number of events over time, stacked by severity, above the event list. The time range is a preset (15 minutes to 30 days, or all) or a custom range; clicking a bar zooms into it. Events can be filtered by engine, kind, event reason, namespace, actor, severity, a database or object name, and free text. Each filter shows how many events have each value. The filters are kept in the page URL, so a view can be shared, and the matching events can be exported as CSV or JSON. The engine and the instance of backups and restores need an OpenEverest version whose events report them.

---

## Architecture

```
┌──────────────────┐    SSE /v1/events       ┌─────────────────────────────┐
│ OpenEverest host │ ──────────────────────▶ │ audit pod                   │
│ /v1/events       │                         │ ┌─────────────────────────┐ │
└──────────────────┘                         │ │ consumer (daemon)       │ │
        ▲                                    │ │  - cursor in meta table │ │
        │  /api/* (proxied, JWT injected)    │ └─────────┬───────────────┘ │
        │                                    │           ▼                 │
┌──────────────────┐                         │ ┌─────────────────────────┐ │
│ React extension  │ ──────────────────────▶ │ │ SQLite / PostgreSQL     │ │
│  /audit          │                         │ └─────────┬───────────────┘ │
└──────────────────┘                         │           ▲                 │
                                             │ ┌─────────┴───────────────┐ │
                                             │ │ REST: /api/events …     │ │
                                             │ └─────────────────────────┘ │
                                             └─────────────────────────────┘
```

Three plugin modes are enabled per spec 003 §10.4:
- **`daemon`** — long-running event consumer, single replica
- **`eventConsumer`** — subscribes to the configured event types
- **`requestHandler`** — exposes `/api/*` to the frontend bundle, proxied with a delegated token for the caller in `OpenEverest-Delegated-Token`

---

## Quick start

### Requirements

Charts newer than 0.2.1 need OpenEverest 2.0.0-rc.1 or later: they create an
`extensions.openeverest.io/v1` Plugin with `spec.access.workload`, and use the
OpenEverest 2 names (`OpenEverest-Delegated-Token`, `OPENEVEREST_URL`,
`--openeverest-*` design tokens). For older releases, see
[OpenEverest 2.0.0-alpha.2 and earlier](#openeverest-200-alpha2-and-earlier).

### Install from a release

Install into the namespace OpenEverest runs in: `openeverest-system` on fresh
installs, `everest-system` on installs migrated from v1.

```bash
helm install audit oci://ghcr.io/solanicaio/charts/audit \
  --namespace openeverest-system
```

To install it in another namespace, add
`--set openeverest.namespace=<namespace OpenEverest runs in>`; see
[Finding OpenEverest](#finding-openeverest).

### Install from source

```bash
# 1. Build the React bundle (writes backend/dist/main.js)
npm ci
npm run build

# 2. Build & push the container
docker build -t ghcr.io/<you>/plugin-audit:dev .
docker push ghcr.io/<you>/plugin-audit:dev

# 3. Install the chart
helm install audit charts/audit \
  --namespace openeverest-system \
  --set image.repository=ghcr.io/<you>/plugin-audit \
  --set image.tag=dev
```

The Plugin CR is created automatically; the OpenEverest controller will register the sidebar item and the page at `/plugins/plugin-audit`.

### Finding OpenEverest

The plugin finds OpenEverest the way the
[OpenEverest extension contract](https://github.com/openeverest/openeverest/blob/main/api/contract/ENVIRONMENT.md#extensions-finding-core)
says every extension does:

| Variable | Chart value | Holds | When unset |
| --- | --- | --- | --- |
| `OPENEVEREST_URL` | `openeverest.url` | Base URL of the OpenEverest API server, scheme included | `http://openeverest-server.<namespace>.svc:8080`, OpenEverest's default Service |
| `OPENEVEREST_NAMESPACE` | `openeverest.namespace` | Namespace OpenEverest runs in | The plugin's own namespace (`POD_NAMESPACE`, from the downward API) |

OpenEverest publishes nothing to discover: whoever installs the plugin says
where OpenEverest is, and Plugin Hub sets both values. Installed in
OpenEverest's namespace, the plugin needs neither. Installed anywhere else, set
`openeverest.namespace`, and `openeverest.url` too when OpenEverest's Service
has another name or port, or serves TLS. The backend exits at startup when it
knows no namespace, and its connection errors name the URL it used and the
value to set. It never reads the variables Kubernetes injects for other
Services: the chart turns them off (`enableServiceLinks: false`).

### Authentication

The chart gives the daemon a Kubernetes ServiceAccount and projects a
short-lived, pod-bound token for the OpenEverest workload-token audience. The
Plugin CR declares the ServiceAccount and the permissions the daemon needs.
The daemon exchanges the projected token for an OpenEverest workload JWT and
repeats that exchange before the JWT expires or the projected token rotates.

The projected token audience must match the OpenEverest server's
`WORKLOAD_TOKEN_AUDIENCE`. It defaults to
`openeverest-workload:<namespace>`, for OpenEverest in `openeverest.namespace`,
else in the release's namespace; set `auth.workloadTokenAudience` only when the
server uses another value. When the exchange is refused, the error names the
audience to use. Recording
login and logout events also requires the exact policy grant
`p, plugin:main/plugin-audit, platform-events, read, *`.

No OpenEverest user or credentials Secret is needed.

#### OpenEverest 2.0.0-alpha.2 and earlier

Use chart 0.2.1 on 2.0.0-alpha.2 and chart 0.2.0 on 2.0.0-alpha.1. These charts
read events as an OpenEverest user: create a Secret with `username` and
`password` keys, and add `--version <chart-version>` and
`--set auth.credentialsSecretName=<secret-name>` to the install command. Chart
0.2.0 also needs `--set image.repository=ghcr.io/solanicaio/plugin-audit`. The
policy that user needs is in
[`values.yaml`](https://github.com/solanicaio/plugin-audit/blob/v0.2.1/charts/audit/values.yaml).

### Store events in PostgreSQL

By default events are stored in SQLite on a PVC. To keep them in an existing PostgreSQL database instead, put its connection URI in a Secret and point the chart at it:

```bash
kubectl -n openeverest-system create secret generic audit-db \
  --from-literal=uri='postgres://audit:<password>@pg.example:5432/audit?sslmode=require'

helm install audit oci://ghcr.io/solanicaio/charts/audit \
  --namespace openeverest-system \
  --set storage.driver=postgres \
  --set storage.postgres.uriSecretName=audit-db
```

The tables are created on startup, so the database user needs to be able to create tables in it. The chart still provisions the SQLite PVC so switching back to SQLite from the UI remains persistent.

The Plugin is always named `plugin-audit`, whatever the release name, so only one release can be installed per cluster. Upgrading from a chart that named it after the release (e.g. `audit`) deletes the old Plugin and creates `plugin-audit`; the stored events are kept on the PVC.

### Configure storage from OpenEverest

Open **Settings → Audit Log** to switch between SQLite and PostgreSQL. PostgreSQL
credentials can come from a connection URI, an existing Secret in the plugin
namespace with an `uri` key, or a running PostgreSQL Instance managed by
OpenEverest. The connection is checked before the plugin Deployment rolls over.

Only users allowed to update the audit credentials Secret can change storage.
Switching storage does not copy audit rows between SQLite and PostgreSQL. The
consumer replays events that are still retained by OpenEverest into the selected
store, so events may appear again without being read from the previous store.

---

## Configuration

Key Helm values (see [`charts/audit/values.yaml`](charts/audit/values.yaml) for the full list):

| Value | Default | Description |
| --- | --- | --- |
| `plugin.eventTypes` | curated audit list | Event types to subscribe to; empty list = all |
| `plugin.namespaces` | `[]` | Optional namespace filter |
| `storage.driver` | `sqlite` | `sqlite` or `postgres` |
| `storage.postgres.uriSecretName` | `""` | Secret with the PostgreSQL connection URI under the key `uri` |
| `storage.persistence.enabled` | `true` | Provision a PVC for SQLite |
| `storage.persistence.size` | `5Gi` | PVC size |
| `storage.sqlite.path` | `/data/audit.db` | Database file path inside the pod |
| `retention.enabled` | `false` | Delete expired audit events on a bounded schedule |
| `retention.maxAge` | `2160h` | Maximum event age when retention is enabled |
| `retention.interval` | `24h` | Retention cleanup interval |
| `retention.batchSize` | `1000` | Rows deleted per batch |
| `retention.maxDeletesPerRun` | `100000` | Safety bound for one cleanup run |
| `openeverest.url` | `""` | OpenEverest API server URL (`OPENEVEREST_URL`); empty: `http://openeverest-server.<namespace>.svc:8080` |
| `openeverest.namespace` | `""` | Namespace OpenEverest runs in (`OPENEVEREST_NAMESPACE`); empty: the release's namespace |
| `compatibility.acknowledge.coreVersion` | `""` | OpenEverest release to run the plugin on although it isn't [compatible](https://openeverest.io/docs/next/extend/compatibility/) |
| `auth.workloadTokenAudience` | `openeverest-workload:<OpenEverest namespace>` | OpenEverest workload-token audience; override when the server uses a custom audience |
| `auth.credentialsSecretName` | `""` | Secret with `username` and `password`, used only on hosts without workload token exchange |
| `resources` | small | CPU/memory requests & limits |

Environment variables (also configurable directly on the Deployment):

| Var | Default | Purpose |
| --- | --- | --- |
| `PORT` | `8080` | HTTP listen port |
| `AUDIT_DB_DRIVER` | `sqlite` | `sqlite` or `postgres` |
| `AUDIT_DB_PATH` | `/data/audit.db` | SQLite path |
| `AUDIT_DB_URI` | — | PostgreSQL connection URI |
| `AUDIT_EVENT_TYPES` | (chart-driven) | CSV of event types |
| `AUDIT_NAMESPACES` | (chart-driven) | CSV of namespaces |
| `OPENEVEREST_URL` | `http://openeverest-server.<namespace>.svc:8080` | OpenEverest API server URL |
| `OPENEVEREST_NAMESPACE` | `POD_NAMESPACE` | Namespace OpenEverest runs in |
| `POD_NAMESPACE` | (downward API) | The plugin's namespace, OpenEverest's when `OPENEVEREST_NAMESPACE` is unset |
| `AUDIT_WORKLOAD_TOKEN_PATH` | `/var/run/secrets/openeverest/token` | Projected pod-bound ServiceAccount token |
| `AUDIT_RETENTION_ENABLED` | `false` | Enable destructive age-based retention |
| `AUDIT_RETENTION_MAX_AGE` | `2160h` | Retention cutoff age |
| `AUDIT_RETENTION_INTERVAL` | `24h` | Retention run interval |
| `AUDIT_RETENTION_BATCH_SIZE` | `1000` | Rows deleted per batch |
| `AUDIT_RETENTION_MAX_DELETES_PER_RUN` | `100000` | Maximum rows deleted per run |
| `OPENEVEREST_USERNAME`, `OPENEVEREST_PASSWORD` | — | Fallback login on hosts without workload token exchange |

The chart creates a ServiceAccount that may read Secrets in the release
namespace, persist the runtime storage ConfigMap and generated PostgreSQL
Secret, and patch only the audit Deployment. Runtime storage changes are
authorized again through the delegated OpenEverest token on every request.

The effective storage configuration is materialized in a durable ConfigMap
owned by the Deployment, so Helm upgrades do not silently revert either UI or
Helm-initialized storage choices. Helm values remain the initial configuration;
the settings API updates the durable value after installation. See
[operations.md](docs/operations.md) for health checks, metrics, alerts, and
degraded-storage recovery.
The operations guide also covers the one-time Helm field-ownership transfer
when upgrading an installation configured by the first runtime-settings
implementation.

---

## REST API (host-proxied)

All paths below are reached as `/api/...` from the host (the host strips that prefix when forwarding). Audit data is served on POST only, because the host proxies plugin GETs without authentication:

| Method | Path | Description |
| --- | --- | --- |
| POST | `/api/events/query` | List events, newest first. Body: the filter (below), `limit` (≤500) and `before` (the `next` token of the previous page). |
| POST | `/api/events/get` | Single event with its full envelope. Body: `{"id": 1}`. |
| POST | `/api/facets` | Values of kinds, reasons, namespaces, actors and providers, with event counts. Body: the filter; each facet ignores its own selection. |
| POST | `/api/stats` | Counts by dimension for a filter, plus the last event time. |
| POST | `/api/histogram` | Events over time, by severity. Body: the filter. The bucket size (`step`, seconds) is picked for at most 120 buckets. |
| POST | `/api/export` | Download the matching events (newest 10,000) as CSV or JSON. Body: the filter and `format` (`csv` or `json`). |
| GET | `/healthz` | Liveness. |
| GET | `/readyz` | Readiness; verifies the configured store is reachable. |
| GET | `/api/health` | Authenticated store and consumer health snapshot. |
| GET | `/metrics` | Prometheus metrics for requests, ingestion, consumer state, and database pool health. |

The filter is a JSON object with the optional fields `providers`, `kinds`, `reasons`, `namespaces`, `actors` (lists), `severities` (`Normal`, `Warning`), `name` (object or instance name contains), `search` (any text), and `since` / `until` (RFC 3339).

---

## Moving to a new OpenEverest release

The chart is stamped with the OpenEverest release the plugin is built against:
`openeverest.io/contract-version` in `charts/audit/Chart.yaml`, which the chart
also writes on the `Plugin`. Test the plugin on the new release, then update the
stamp. For a patch release, keep the stamp of its minor release.

---

## Local development

```bash
# Frontend (Vite lib mode → backend/dist/main.js)
npm ci
npm run dev          # rebuilds on change

# Backend
cd backend
touch dist/main.js dist/icon.png   # placeholders for go:embed
go run .
```

Point the running server at a real OpenEverest API with `OPENEVEREST_URL` and `OPENEVEREST_NAMESPACE` (outside a pod there is no `POD_NAMESPACE`), e.g. through `kubectl -n openeverest-system port-forward svc/openeverest-server 8081:8080`, and provide a token file via `AUDIT_WORKLOAD_TOKEN_PATH`.

---

## Roadmap

- **Phase 2** — saved filter views and audit policy presets.
- **Phase 3** — dashboards and alert-rule bundles.
- **Phase 4** — outbound delivery (webhook, Slack, S3) and alerting rules.

---

## License

[Apache-2.0](LICENSE)
