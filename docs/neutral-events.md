# Neutral events (titanops-events v0.2.0)

Earthworm can describe a heartbeat gap alert as a neutral TitanOps event
(`github.com/mercadoalex/titanops/shared/titanops-events` v0.2.0). The code is in
`src/neutral` (emitters) and `src/server/neutral_event.go` (mapping).

## Status

| Item | Status |
|---|---|
| Mapping of `Alert` to `earthworm.heartbeat.gap`, golden tests | 🟡 built (code and tests, not run end to end) |
| Emitters `disabled`, `dryrun`, `http`, `grpc` and the bounded queue | 🟡 built (code and tests, not run end to end) |
| Delivery to a TitanOps gateway | ⚪ planned (F3, gateway ingest endpoint) |
| `grpc` mode (mTLS agent channel, `channel_authenticated` set by the core) | 🟡 built and tested against the in-process reference server, not run against a real cluster (kind test pending) |
| Mapping of causal chains (`CausalChain`) | ⚪ planned (`OnNotReady` has no production caller yet) |

Nothing is wired end to end until F3. Events leave Earthworm with
`trust_level: unauthenticated`. The receiving side must not treat the content as
verified. The default mode is `disabled`: no new network call, no new goroutine, and the
Alert JSON, the WebSocket broadcast and the legacy webhook are unchanged.

## Configuration

| Variable | Default | Meaning |
|---|---|---|
| `TITANOPS_EVENTS_MODE` | `disabled` | `disabled`, `dryrun`, `http` or `grpc`. Any other value stops the server at start. |
| `TITANOPS_EVENTS_URL` | _(empty)_ | http mode only. `https`, or `http` only for `localhost`, `127.0.0.0/8` and `::1`. No credentials in the URL. |
| `TITANOPS_EVENTS_TOKEN_FILE` | _(empty)_ | http mode only. File with the bearer token. |
| `TITANOPS_EVENTS_GRPC_*` | _(empty)_ | grpc mode only: `ADDRESS`, `SERVER_NAME`, `CERT_FILE`, `KEY_FILE`, `CA_FILE`. See [security.md](security.md#grpc-mode-mtls-agent-channel). |
| `TITANOPS_EVENTS_FILE` | _(empty)_ | dryrun only. Append one CloudEvents JSON line per event to this file (mode 0600). Without it the lines go to the server log. |

HTTP emitter rules:

- The token is read from the file at every send, so rotation works. The file must be at most 4 KiB. The token is trimmed and must not be empty or contain control or space characters.
- No readable token means no request. The emitter never sends unauthenticated.
- Redirects are not followed. The request timeout is 5 s. The body is the structured CloudEvents JSON (`application/cloudevents+json`). The response body is read up to 4 KiB and discarded. A non-2xx status is an error.
- The token and the URL do not appear in errors or logs.
- The client ignores `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` on purpose, so the bearer token never goes through an environment-configured proxy. Behind a mandatory egress proxy the emitter fails with `send failed` errors; there is no proxy setting yet.

On SIGINT or SIGTERM (only when events are enabled) the server drains the queue, closes the dry-run file and exits with status 0. Events still in flight are bounded by the 5 s request timeout. A crash or SIGKILL loses queued events (at most 64).

In dryrun without `TITANOPS_EVENTS_FILE`, event JSON goes to the server log, so node and namespace names appear there. This is a local sink and no egress.

The alert path never waits for an emit. Events go through a queue of 64. When it is full
the event is dropped and counted. Failures are logged without the payload.

## Event

Type `earthworm.heartbeat.gap`, `schema_version` 1, ID UUIDv7, time = alert timestamp (UTC),
`source.module` `earthworm`, `source.instance` = host name when it is a valid DNS name,
`trust_level` `unauthenticated` (in `grpc` mode the mapper still sets both values, but the core ignores them and overwrites `source.module` and `trust_level` from the client certificate). Every event passes `events.Check` before it leaves.
An event older than one hour or more than five minutes in the future is refused by
`events.Check` and is not emitted.

### Severity mapping

| `Alert.Severity` | Platform severity |
|---|---|
| `warning` | `medium` |
| `critical` | `high` |
| anything else | conversion fails, no event |

### Subject

`node` = `NodeName`, `namespace` = `Namespace`. A value that is not a valid DNS name is
dropped without being echoed, and the field name goes into the evidence attribute
`subject_dropped`. With no valid field left, no event is made.

### Evidence

At most 9 items (limit 16).

| Kind | Attributes |
|---|---|
| `heartbeat_gap` (1) | `gap_seconds`, `alert_severity`, `kernel_events_total`, `kernel_events_included`, optional `subject_dropped` |
| `kernel_event` (up to 8, the most recent) | `event_type` (allowlist, else `other`), `pid`, `observed_at`, `comm` (sanitized, 16 bytes), plus per type: syscall `syscall_nr`, `latency_ns`, `slow_syscall`; process `exit_code`, `critical_exit`; network `net_event_type`, `rtt_us`; filesystem_io `io_op_type`, `io_latency_ns`, `slow_io`; memory_pressure `oom_sub_type`, `killed_comm`; dns_resolution `dns_latency_ns`, `response_code`, `timed_out`; cgroup_resource `memory_pressure`; network_audit `audit_protocol`, `audit_dst_port` |

File paths, domains, IP addresses and pod names from kernel events are not copied.
Free text (`comm`, `killed_comm`) has control and format characters removed and is cut
at a UTF-8 boundary. If the secret screen of `events.Check` still rejects a value, the
whole event is dropped (fail closed) and only the field and code are logged.

## Tests

`go test -race -count=1 ./src/neutral ./src/server`. Golden files are in
`src/server/testdata/` (regenerate with `UPDATE_GOLDEN=1`). The tests cover the
mapping, severity, subject sanitation, the secret screen, truncation, the guard
(`events.Check`, no `internal` trust), the queue, and the HTTP emitter (bearer header,
missing token file, URL rule, redirects, timeouts, non-2xx, token not in errors).
