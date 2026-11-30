# API Reference

HTTP endpoints exposed by `clinic-health-monitor`. The server listens on
`MONITOR_HTTP_ADDR` (default `:8082`). There is no authentication; keep the
endpoint on an internal network.

## `GET /healthz`

**Description:** Liveness check for the monitor process. Public. It does not
check any configured target, the message gateway, or NapCat. A `200` only means
this process is running.

**Request:** No body, no parameters.

**Response `200 OK`**

```json
{ "status": "ok" }
```

**curl**

```bash
curl http://127.0.0.1:8082/healthz
```

Other methods return `405 Method Not Allowed`. Unknown paths return `404 Not
Found`.

## Outbound calls

Alert messages distinguish `DEGRADED` (service remains usable with a dependency
problem) from `DOWN` (unavailable). Consecutive unhealthy samples, including
mixed severities, reach the failure threshold before the initial notification.
Escalation requires consecutive down samples; down-to-degraded improvement uses the
recovery threshold. Full recovery uses `RECOVERED`. Existing HTTP-only targets
continue to use HTTP status codes and produce `DOWN` alerts.

The monitor does not accept alert requests over HTTP. It calls the configured
`message-gateway` endpoint itself; see `message-gateway/API.md` for that
account-scoped `send_private_msg_async` endpoint and its delivery semantics.
`MESSAGE_GATEWAY_URL` specifies the full account base URL, and the monitor
appends `/send_private_msg_async`.

### Backend infrastructure check

When `MONITOR_INFRASTRUCTURE_URL` is configured, a separate monitor sends `GET`
to that URL with `Authorization: Bearer <CLINIC_MONITOR_TOKEN>`. The token is
required only for that target, never sent to the frontend or ordinary backend
check, and must match the backend's startup configuration. Redirects are not
followed. Requests have `MONITOR_TIMEOUT` and a 4 KiB response-body limit.

The backend endpoint is `GET /internal/infrastructure`. See
`clinic-backend/API.md` for the authoritative response contract. The monitor
requires these fields (missing/null/unknown statuses are invalid):

| Field | Type | Meaning |
| --- | --- | --- |
| `postgres`, `sqlite`, `redis`, `rustfs` | object | Required component objects. |
| `<component>.status` | string | `up`, `down`, or `not_configured`. |
| `<component>.in_use` | boolean | Current selection, independently of connectivity. |
| `database_ready` | boolean | Active database reachable and operations admitted by its manager. |

| Condition | Monitor result |
| --- | --- |
| Active database ready; Redis/RustFS selected and up; configured databases up; PostgreSQL selected when configured | Healthy |
| Usable SQLite fallback, including PostgreSQL recovery before switching back | `DEGRADED` |
| Inactive configured database down while the active database is usable | `DEGRADED` |
| No ready/reachable active database, Redis/RustFS down or unconfigured | `DOWN` |
| Non-2xx, redirect, transport error, timeout, invalid JSON/schema | `DOWN` |

Only one database can be selected; a component cannot be selected while
`not_configured`. An optional database that is `not_configured` is ignored.
Reports return HTTP 200 even for dependency failures, so this target parses JSON
instead of using HTTP status alone. Unknown extra fields are discarded before
formatting alerts; raw HTTP error bodies are not included. Repeated alerts and
recovery use the existing thresholds and settings.

```bash
curl "$MONITOR_INFRASTRUCTURE_URL" \
  -H "Authorization: Bearer $CLINIC_MONITOR_TOKEN"
```
