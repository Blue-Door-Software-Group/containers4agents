# containers4agents

`containers4agents` (`c4a`) is a provider-agnostic control-plane service for ephemeral agent sandboxes.

It gives API clients a stable interface to:

- create isolated containers,
- execute bounded shell/Python commands,
- upload/download/manage workspace files,
- stop/resume/prune containers with explicit lifecycle semantics.

The current v1 implementation uses a hardened Docker provider behind an internal provider interface so runtime backends can be replaced later without changing the public API contract.

## Current Status

- authenticated v1 HTTP API,
- PostgreSQL + Ent-backed metadata state,
- Docker provider with lifecycle, exec, and file operations,
- idle-stop and retention-prune lifecycle timers,
- reconciliation worker with distributed leader election (Postgres advisory lock),
- idempotency support for mutating operations,
- structured logs + Prometheus metrics,
- distroless control-plane image + runtime image publish workflows.

## API Surface (v1)

All API routes below require:

`Authorization: Bearer <CONTAINERS4AGENTS_API_KEY>`

Core routes:

- `POST /v1/containers`
- `GET /v1/containers/{id}`
- `POST /v1/containers/{id}/stop`
- `POST /v1/containers/{id}/start`
- `POST /v1/containers/{id}/prune`
- `POST /v1/containers/{id}/exec`
- `GET /v1/containers/{id}/files/manifest`
- `PUT /v1/containers/{id}/files/{path...}`
- `GET /v1/containers/{id}/files/{path...}`
- `DELETE /v1/containers/{id}/files/{path...}`
- `GET /v1/images`

Optional additions (all additive; a caller that sends none of them gets today's behaviour):

- `POST /v1/containers` takes an optional JSON body `{"image", "external_id", "if_exists"}`:
  - `image` names a registered image (`GET /v1/images`); omitted, the default image. An unknown name is `400 unknown_image`.
  - `external_id` is the caller's id for the container (`^[A-Za-z0-9._:-]{1,128}$`); omitted, a UUID. A live container with that id is `409 container_exists` (the existing container in the body), or `200` with it when `if_exists` is `"return"`. A pruned or failed container's id may be reused.
  - `lifecycle: "stop_only"`: the container is stopped when idle and never pruned by the reconciler (no retention deadline, never evicted for capacity). `storage: "persistent"`: `/workspace` is a named volume that outlives the container; creating it again under the same `external_id` mounts the same volume. Both need an image that allows them (`allow_stop_only`, `allow_persistent`), else `400 policy_not_allowed`.
  - The idempotency hash covers the body when there is one; without a body it is unchanged.
  - The response adds `image` and `network` (`none` or `egress`).
  - **Request images** (only when the policy has `request_images`): instead of `image`, a create may name `image_ref` (an image reference the policy's `allowed_refs` matches), with `profile` and `network` from the ones it allows (`none`, `egress`, or `egress_allowlist` with `egress_allowlist: ["github.com", "*.npmjs.org"]`), and `registry_auth: {"server", "username", "password"}` used for that pull only: never stored, logged, returned or part of the idempotency hash. Request images are always pulled, so the registry checks every use and a private image another caller pulled is never served from the cache. Without `image_ref`, `profile`, `network`, `egress_allowlist` and `registry_auth` are `400`: a caller still chooses an image, never a network. The response adds `image_ref` and `image_digest`.
  - `egress_allowlist` sandboxes sit on their own internal network (no route out); their only way out is a proxy container (`containers4agents egress-proxy`, from `C4A_EGRESS_PROXY_IMAGE`, normally this image) that allows only the listed hosts, on ports 80 and 443, never to private addresses. The sandbox gets `HTTP(S)_PROXY`. The proxy stops, starts and is pruned with its sandbox.
- `POST /v1/containers/{id}/prune?purge=true` also removes a persistent container's workspace volume (a plain prune keeps it).
- `POST /v1/containers/{id}/exec` takes an optional `env` object for that command only (names `^[A-Z_][A-Z0-9_]{0,63}$`, at most 64 entries and 64 KiB). It is never stored in the container or logged.

Unauthenticated operational routes:

- `GET /healthz`
- `GET /metrics`

Important file API detail:

- file paths are route segments, not query params;
- paths are workspace-relative (`hello.txt`, `dir/file.txt`);
- absolute paths like `/workspace/hello.txt` are rejected.

## Quick API Walkthrough

```bash
export C4A_BASE_URL="https://c4a.bdsg.io"
export C4A_API_KEY="c4a_your_key"
export C4A_AUTH_HEADER="Authorization: Bearer ${C4A_API_KEY}"
```

Create container:

```bash
CREATE_RESP="$(curl -sS -X POST "${C4A_BASE_URL}/v1/containers" \
  -H "${C4A_AUTH_HEADER}" \
  -H "Content-Type: application/json")"
echo "$CREATE_RESP" | jq
export C4A_CONTAINER_ID="$(printf '%s' "$CREATE_RESP" | jq -r '.id')"
```

Get status:

```bash
curl -sS "${C4A_BASE_URL}/v1/containers/${C4A_CONTAINER_ID}" \
  -H "${C4A_AUTH_HEADER}" | jq
```

Execute Python to create a file:

```bash
curl -sS -X POST "${C4A_BASE_URL}/v1/containers/${C4A_CONTAINER_ID}/exec" \
  -H "${C4A_AUTH_HEADER}" \
  -H "Content-Type: application/json" \
  -d '{
    "command": [
      "python",
      "-c",
      "from pathlib import Path; Path(\"/workspace/hello.txt\").write_text(\"hello from c4a\\n\", encoding=\"utf-8\"); print(\"wrote /workspace/hello.txt\")"
    ]
  }' | jq
```

List manifest:

```bash
curl -sS "${C4A_BASE_URL}/v1/containers/${C4A_CONTAINER_ID}/files/manifest" \
  -H "${C4A_AUTH_HEADER}" | jq
```

Download file:

```bash
curl -sS "${C4A_BASE_URL}/v1/containers/${C4A_CONTAINER_ID}/files/hello.txt" \
  -H "${C4A_AUTH_HEADER}" \
  -o hello.txt
cat hello.txt
```

## Configuration

Primary config is environment-driven via `internal/config/config.go`.

Common required settings:

- `CONTAINERS4AGENTS_API_KEY` (required when `DEV_MODE=false`)
- `C4A_DB_DSN` (Postgres DSN)
- `C4A_DB_DRIVER` (must be `postgres`)
- `C4A_DOCKER_IMAGE` (runtime image)

Common operational settings:

- `DEV_MODE`
- `AUTO_MIGRATE`
- `C4A_HTTP_LISTEN_ADDR`
- `C4A_LOG_LEVEL`
- `C4A_DOCKER_HOST`
- `C4A_DOCKER_IMAGE_PULL_POLICY` (`always` | `if-not-present` | `never`)
- `C4A_DOCKER_REGISTRY_SERVER`
- `C4A_DOCKER_REGISTRY_USERNAME`
- `C4A_DOCKER_REGISTRY_PASSWORD`
- `C4A_STARTUP_TIMEOUT`
- `C4A_SHUTDOWN_TIMEOUT`

Lifecycle and reconciliation settings:

- `C4A_RECONCILE_ENABLED`
- `C4A_RECONCILE_DISTRIBUTED`
- `C4A_RECONCILE_INTERVAL`
- `C4A_RECONCILE_LOCK_KEY`
- `C4A_RECONCILE_FOLLOWER_RETRY`
- `C4A_IDLE_STOP_TIMEOUT`
- `C4A_STOPPED_RETENTION_TIMEOUT`
- `C4A_IDEMPOTENCY_TTL`

Execution and file limits:

- `C4A_EXEC_TIMEOUT`
- `C4A_EXEC_MAX_STDOUT_BYTES`
- `C4A_EXEC_MAX_STDERR_BYTES`
- `C4A_FILE_MAX_UPLOAD_BYTES`
- `C4A_FILE_MAX_DOWNLOAD_BYTES`
- `C4A_WORKSPACE_DISK_QUOTA_BYTES`

### Resource Policy

Complex sandbox/capacity defaults are sourced from policy defaults with optional file override:

- `C4A_RESOURCE_POLICY_FILE` can point to a policy file.
- if unset, defaults are used.
- if set but invalid, startup fails fast.

## Local Development

Run service directly:

```bash
go run ./cmd/containers4agents
```

Build binary:

```bash
go build ./cmd/containers4agents
```

Run unit tests:

```bash
go test ./...
```

Run integration tests:

```bash
go test -tags integration ./internal/server
```

Integration tests require:

- Docker available,
- Postgres DSN via `C4A_TEST_DB_DSN`.

## Deployment

Control-plane image:

- `ghcr.io/blue-door-software-group/containers4agents`

Runtime image:

- `ghcr.io/blue-door-software-group/containers4agents-runtime`
- draw.io diagram CLI in the runtime image: `docs/DIAGRAM_TOOLS.md`

Tagging and publish workflow details:

- `docs/IMAGE_PUBLISH.md`
- `.github/workflows/publish-control-plane-ghcr.yml`
- `.github/workflows/publish-runtime-ghcr.yml`

## Security and Logging Notes

- API is key-authenticated; use TLS at the edge.
- Agent sandboxes have no network by default. An operator may register an image with `network: egress` (outbound only, on the dedicated `c4a-egress` bridge network); install the deny rules for it with `scripts/egress-firewall.sh` (metadata IPs, private ranges, control planes). Callers choose an image, never a network.
- Commands execute as unprivileged user under sandbox restrictions.
- Production logs are metadata-focused and avoid command/file content.
- `DEV_MODE=true` enables additional diagnostics and should not be used in production.

## Operational Endpoints

- `GET /healthz` for liveness
- `GET /metrics` for Prometheus scraping

## Non-Goals (v1)

- GPU workloads,
- runtime package installation from internet,
- per-tenant quota modeling,
- durable workspace backup/restore,
- model-provider-specific orchestration semantics.
