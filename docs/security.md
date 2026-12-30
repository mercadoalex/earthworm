# Earthworm security

The server and the agent authenticate every data path. This page says how to configure them, what each credential can do, and what is
not covered yet.

## What changed

Before, the server accepted unauthenticated writes (`/api/heartbeat`, `/api/ebpf/events`), served all data to anyone, allowed any
origin on the WebSocket, and had no body limits. Anyone with network access could inject fake heartbeats and kernel events, which
feed anomaly detection and, through the TitanOps module, remediation.

## Credentials and roles

Two roles that never overlap:

| Role | May do | Used by |
|---|---|---|
| `ingest` | `POST /api/heartbeat`, `POST /api/ebpf/events` | Agents |
| `read` | `GET /api/heartbeats`, `/api/network/topology`, `/api/replay`, `/api/predictions/accuracy`, and the WebSocket `/ws/heartbeats` | People and the dashboard |

`GET /healthz` is the only open route. It returns `ok` and nothing else.

A valid token of the wrong role gets `403`. A missing or unknown token gets `401`. The server stores only the SHA-256 of each
token.

## Configure the server

```bash
# one token per agent kind or person; keep the plain token secret, store only its hash
INGEST=$(python3 -c 'import secrets; print(secrets.token_hex(32))')
READ=$(python3 -c 'import secrets; print(secrets.token_hex(32))')
cat > tokens.json <<JSON
[
  {"id": "agents", "role": "ingest", "sha256": "$(printf %s "$INGEST" | sha256sum | cut -d' ' -f1)"},
  {"id": "dashboard", "role": "read", "sha256": "$(printf %s "$READ" | sha256sum | cut -d' ' -f1)"}
]
JSON
# macOS: use `shasum -a 256` instead of `sha256sum`

kubectl -n earthworm-system create secret generic earthworm-tokens --from-file=tokens.json=./tokens.json
printf %s "$INGEST" > agent-token.txt
kubectl -n earthworm-system create secret generic earthworm-agent-token --from-file=token=./agent-token.txt
```

| Variable | Meaning |
|---|---|
| `EARTHWORM_TOKENS_FILE` | Path of the JSON file above. Preferred. Mount it from a Secret |
| `EARTHWORM_TOKENS` | The same JSON inline. Used only if no file is set |
| `EARTHWORM_AUTH=disabled` | Turns authentication off. Accepted only if the server listens on a loopback address |
| `EARTHWORM_BIND_ADDR` | Host to listen on. Empty means all interfaces. Use `127.0.0.1` for local development |
| `EARTHWORM_CORS_ORIGINS` | Comma-separated browser origins that may call the API and open the WebSocket. Empty means same origin only. `*` must be set explicitly |

The server **refuses to start** with no credentials and no explicit `disabled`. With `disabled`, it refuses to start unless it is
bound to loopback.

Local development:

```bash
EARTHWORM_AUTH=disabled EARTHWORM_BIND_ADDR=127.0.0.1 go run ./src/server
```

## Configure the agent

| Variable or flag | Meaning |
|---|---|
| `EARTHWORM_AGENT_TOKEN_FILE` or `--token-file` | File holding the plain `ingest` token. An empty or missing file stops the agent |
| `EARTHWORM_SERVER_URL` or `--server-url` | Server URL. (The environment variable was documented but not read before) |

The agent does not follow redirects, so a redirect cannot carry the token to another address. It warns if the token would travel
over plain HTTP to a non-loopback host.

## WebSocket from a browser

A browser cannot set headers on a WebSocket. Send the token as a subprotocol:

```js
new WebSocket(url, ["earthworm.v1", "bearer." + token]);
```

The server answers with `earthworm.v1` only and never echoes the token. Non-browser clients can use the `Authorization` header. A
request that carries an `Origin` header must come from the server's own host or from `EARTHWORM_CORS_ORIGINS`.

## Providing the token to the dashboard

The dashboard (`src/heartbeat-visualizer`) needs a token with the `read` role. Enter it in the "Read token" field in the page header
and choose "Save token". The token is kept in `sessionStorage` only, so it is gone when the tab closes, and "Log out" removes it at
once. It is sent as `Authorization: Bearer <token>` on REST calls and as the `bearer.<token>` subprotocol on the WebSocket. It is never
placed in a URL and never logged. Do not give the dashboard an `ingest` token.

If the server answers 401 or 403 to a REST call, or 3 consecutive WebSocket attempts fail before opening (a rejected handshake and an
unreachable server look the same to a browser), the dashboard shows a message, stops reconnecting and asks for a token again. Earlier
failures back off exponentially. The token is only sent to the configured cluster hosts. Failed attempts count toward the per-IP rate limit, so the dashboard does not retry on its own. With
`EARTHWORM_AUTH=disabled` (loopback only) no token is needed.

## Limits

| Limit | Value |
|---|---|
| Heartbeat body | 64 KiB |
| Events body | 4 MiB, at most 1000 events per request |
| Failed attempts | 20 per minute per address, then `429`. Valid credentials are never throttled |

Failed attempts are logged (address, method, path and reason, never the token).

## Neutral events

Earthworm can emit the heartbeat gap alert as a neutral TitanOps event (see
[neutral-events.md](neutral-events.md)). Status: 🟡 built (code and tests, not run end to end).
The mode is `disabled` by default, so there is no new network egress. In `http` mode the
emitter needs an `https` URL (or loopback `http`) and a bearer token file, sends nothing
without a token, and does not follow redirects. Events carry `trust_level: unauthenticated`
in those modes. `grpc` mode uses mTLS and the core sets the trust level (see below). Free text is sanitized and an
event that still trips the secret screen is dropped.

### `grpc` mode (mTLS agent channel)

`TITANOPS_EVENTS_MODE=grpc` sends events over the titanops agent channel (see `docs/agent-channel.md` in the
[titanops repository](https://github.com/mercadoalex/titanops)). It uses the reference client
`shared/titanops-agentchannel/client`. The emitter lives in the server only (`AlertDispatcher.Dispatch`). The agent emits nothing
and gets no certificate.

| Variable | Meaning |
|---|---|
| `TITANOPS_EVENTS_GRPC_ADDRESS` | Core `host:port`, no scheme. Required. |
| `TITANOPS_EVENTS_GRPC_SERVER_NAME` | Name the core server certificate must match. Required, not empty. |
| `TITANOPS_EVENTS_GRPC_CERT_FILE` | Client certificate (PEM). Required. |
| `TITANOPS_EVENTS_GRPC_KEY_FILE` | Client private key (PEM). Required. |
| `TITANOPS_EVENTS_GRPC_CA_FILE` | CA that signed the core server certificate. Required. |

- **Identity comes only from the client certificate.** Earthworm sends no token. The mapper still puts `source.module` and `trust_level` in the event, but the core ignores both.
  The core maps the URI SAN `spiffe://<trust-domain>/ns/<namespace>/sa/<serviceaccount>` to a module and sets `source.module`
  and `trust_level` itself. Whatever Earthworm puts in those fields is ignored.
- **Kubernetes identity.** The server pod runs as service account `earthworm` in `earthworm-system`, so the SAN is
  `spiffe://<trust-domain>/ns/earthworm-system/sa/earthworm`. The agent DaemonSet shares the service account but does not
  mount the Secret. On the core, set `TITANOPS_INGEST_GRPC_IDENTITIES=earthworm-system/earthworm=earthworm` (format
  `namespace/serviceaccount=module`, no trust domain) and the trust domain in `TITANOPS_INGEST_GRPC_TRUST_DOMAIN`.
- **TLS 1.3 only.** The client refuses a server that offers 1.2 or lower.
- **Server verification.** The server certificate must chain to the CA file and match the server name. There is no
  `InsecureSkipVerify` and no plaintext fallback.
- **Reload.** The certificate and key files are read again for every new connection, so a renewed Secret needs no restart.
- **Fail closed at start.** A missing variable or an unusable file stops the startup. The message names the variable and never
  prints values or paths.
- **Proxy.** The client is created with `DisableProxy`: `HTTPS_PROXY`, `HTTP_PROXY` and `NO_PROXY` are ignored and the
  connection goes straight to the core.
- **Queue and drops.** Queue of 64, one worker, non-blocking. When the queue is full the event is dropped and counted.
- **Retry.** At most 3 attempts per event with the same event id. The wait between attempts uses full jitter: the delay before
  jitter starts at 500 ms and doubles up to a cap of 5 s, and the sleep is uniform in [0, delay). Only stream errors and
  `RATE_LIMITED`, `OVERLOADED` and `UNAVAILABLE` are retried. `Accepted` and `DUPLICATE` count as success. The per-event
  deadline is 30 s.
- **Permanent rejects.** Any other reason code is sent once, never retried, logged as the code only. The per-code count is kept in memory (`GRPC.Rejects()`) but is not exposed as a metric; read the log lines.
- **Reconnect gate.** After a stream error, new events fail fast without touching the network. The gate uses equal jitter: the
  delay before jitter starts at 1 s and doubles up to a cap of 60 s. The exponent counts failed attempts, not events, so one
  event that fails all 3 attempts leaves the gate at 4 s before jitter. The gate stays closed for a time uniform in
  [delay/2, delay), so 2 to 4 s in that case. It resets on success.
- **Drain.** On SIGINT or SIGTERM the server waits at most 5 s (`CloseTimeout`) for the queue, then cancels the send in flight
  and drops the rest.
- **Startup log.** The server logs `mTLS agent channel configured`. That means configured, not authenticated: nothing has
  been handshaked at that point.

Chart: `server.titanopsEvents.grpc.*` (off by default; the Secret needs `tls.crt`, `tls.key` and `ca.crt`). See
[`examples/earthworm-client-certificate.yaml`](examples/earthworm-client-certificate.yaml) for the client `Certificate`, the
RBAC warning for the issuer and the egress NetworkPolicy note. The default render of the chart and `deploy/earthworm.yaml` are
unchanged: no volume, no variables, no new Role.

Status: 🟡 built and tested against the in-process reference server (`titanops-agentchannel`), not run against a real
cluster. The kind test is pending.

## Not covered yet

- **TLS.** Traffic is plain HTTP inside the cluster. Tokens are visible to anything that can observe the network. The
  platform plan moves agent traffic to mutual TLS (TitanOps ADR 0004).
- **The dashboard.** The bundled UI does not send a token yet, so with authentication on it cannot read data. A separate change adds token
  entry to the UI. Until then, use a client that sets the header.
- **Capabilities.** The agent asks for `CAP_BPF`, `CAP_SYS_ADMIN` and `CAP_PERFMON` and mounts `/proc` and the cgroup tree. Whether
  `CAP_SYS_ADMIN` is needed on kernels 5.8 and later has not been tested.
- **Kubelet.** The agent resolves cgroups through the kubelet read-only port (`10255`), which is unauthenticated and deprecated.
- **The shared ServiceAccount** of the agent and server holds cluster-wide read access to nodes, pods, namespaces and leases. It
  should be split.
- **Images** use `:latest` tags. Pin them by digest.
- A compiled binary named `agent` is committed at the repository root. It should be removed from version control.
