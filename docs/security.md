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
until the gateway authenticates the channel (⚪ planned, F3.8). Free text is sanitized and an
event that still trips the secret screen is dropped.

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
