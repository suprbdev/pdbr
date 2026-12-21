# Deployment

> **Status: as built.** Dockerfile, compose files, Makefile targets, CI and
> the release workflow described here exist and were exercised (`make
> docker-build`, `make compose-up`/`compose-down`, `act -n`).

## Docker image

The root `Dockerfile` is a multi-stage build (`golang:1.27-alpine` →
`gcr.io/distroless/static-debian12:nonroot`) producing a static binary
(~17 MB image), `ENTRYPOINT ["/pdbr"]`, default command `serve`, version
stamped with `--build-arg VERSION` (`-X main.version`). On `amd64`, both the
image and release archives are compiled with `GOAMD64=v3` (x86-64-v3: Intel
Haswell / AMD Excavator or newer); pass `--build-arg GOAMD64=v1` when building
for older x86-64 hardware:

```console
$ make docker-build                     # → pdbr:<git describe>, pdbr:dev on an untagged tree
$ docker run -e PDBR_DATABASE_URL=postgres://... -p 8080:8080 pdbr:dev
```

Released images are published multi-arch (`linux/amd64`, `linux/arm64`) to
`ghcr.io/suprbdev/pdbr` and `docker.io/suprbdev/pdbr` on every `v*` tag,
tagged `X.Y.Z`, `vX.Y.Z` and `X.Y`:

```console
$ docker run -e PDBR_DATABASE_URL=postgres://... -p 8080:8080 ghcr.io/suprbdev/pdbr:X.Y.Z
```

Any subcommand works as the container command:
`docker run ghcr.io/suprbdev/pdbr:X.Y.Z schema dump -o /out/schema.cache`.

Distroless has no shell, so run health checks from the orchestrator against
`GET /healthz` (liveness) and `GET /readyz` (readiness). Both return
`{"status":"ok"}` and live at the **root**, never under `server.base_path`:

```yaml
# kubernetes
livenessProbe:  { httpGet: { path: /healthz, port: 8080 } }
readinessProbe: { httpGet: { path: /readyz,  port: 8080 } }
```

`/healthz` only reports that the process is serving. `/readyz` also pings the
database pool, bounded by `server.readyz_timeout` (default `2s`); when the
ping fails or times out it answers `503` problem+json with code
`unavailable`, so an orchestrator stops routing to an instance that cannot
reach PostgreSQL without restarting it.

## Local stack (compose)

`compose.yaml` runs `postgis/postgis:18-3.7` initialised with the fixture
schema (`db/init/01-schema.sql`, regenerated from pdbcore with `make fixture`)
plus pdbr in watch mode without authentication, as the connection role
(`auth.mode: none`, `roles.switch: false`), and `errors.detail: dev`. It publishes
**no host ports**; put your mappings in a gitignored `compose.override.yaml`
(compose merges it automatically):

```yaml
# compose.override.yaml
services:
  db:
    ports: ["5432:5432"]
  pdbr:
    ports: ["8080:8080"]
```

```console
$ make dev            # build + docker compose up, foreground
$ make compose-up     # same, detached
$ make compose-down   # stop and remove volumes
```

The db service has a `pg_isready` healthcheck that gates pdbr's start; the
pdbr container itself has no compose healthcheck (distroless has no shell) —
probe `GET /healthz` from outside. `compose.test.yaml` is the e2e database
only (`make test-e2e`, project `pdbr-test`, host port 5433).

## Endpoints

| Path | Purpose |
|---|---|
| `{base}/{table}`, `{base}/{table}/{pk}`, `{base}/{table}/by/...`, `{base}/{schema}/...` | the API ([quickstart.md](quickstart.md#what-gets-generated)) |
| `{base}/rpc/{fn}` | functions |
| `{base}/openapi.json` | OpenAPI 3.1 (`openapi.enabled`, on by default) |
| `GET /healthz`, `/readyz` | liveness/readiness (outside `base_path`) |
| `GET /metrics` | Prometheus metrics when `metrics.enabled` (`metrics.path`; on `metrics.addr` when set) — see [metrics.md](metrics.md) |
| `OPTIONS *` | CORS preflight when `server.cors_origins` is set |

Filters, `select=` and RPC arguments travel in the URL, so proxy, load
balancer and access logs along the path record them. Where that matters,
prefer `POST /rpc/{fn}` with a body for sensitive arguments and truncate query
strings in intermediary log formats.

## Production checklist

- PostgreSQL 14 or later: older servers are refused at introspection and on
  every pool connection.
- **Terminate TLS in front of pdbr.** The server speaks plain HTTP only —
  JWTs, claims and all data cross the wire in cleartext until a
  TLS-terminating reverse proxy, load balancer or ingress controller sits in
  front. Never expose the pdbr port directly to untrusted networks.
- `roles.switch: true` (the default) with a **non-superuser** connection
  role that has been granted the request roles (`GRANT anonymous, app_user
  TO pdbr_conn`). Set `roles.allowed` to the exact list a token may name; a
  role outside it → `403 role_not_allowed`. Set `roles.anonymous` only if
  unauthenticated requests should be served (they are `401 auth_required`
  otherwise).
- `auth.mode: jwt` with a strong secret in `auth.jwt.secret_file` (a mounted
  Docker/Kubernetes secret) or `auth.jwt.secret`, or a `auth.jwt.jwks_url`
  (or `headers` strictly behind a gateway that strips every inbound
  `X-Pdbr-Claim-*` header in any letter case, with
  `auth.headers.trusted_proxies` set to that gateway — required in headers
  mode — and `auth.headers.claims` listing the claims it sends; pdbr answers
  `401 invalid_token` to a claim header that is misspelt (an underscore,
  punctuation), repeated, a second spelling of another claim, outside
  `auth.headers.claims`, or sent by any other peer — see [rls.md](rls.md)).
- `errors.detail: prod` (default) — constraint violations pass through,
  internals do not. Use `strict` if constraint/column names in error
  messages are themselves sensitive (hides all database error messages;
  `code` remains).
- Decide on `openapi.enabled`. It is on by default because a REST API without
  its contract is hard to consume, but the document is a complete map of
  every exposed table, column, relation and function to unauthenticated
  callers. Set `openapi.enabled: false` and ship the document from
  `pdbr schema print` out-of-band if that map is sensitive. pdbq makes the
  same choice for its schema document (introspection and SDL, on by
  default, `server.introspection: false` to hide them).
- `server.cors_origins`: list exact origins; `*` is for public read APIs
  only.
- `server.compression: true` when no proxy compresses for you; leave it off
  behind one that does.
- Timeouts: `server.request_timeout` (30s) bounds the HTTP request,
  `database.statement_timeout` (25s) backstops runaway statements (`504
  pg:57014`). Set both to fit your workload; keep the statement timeout
  below the request timeout so a slow statement fails with a database error
  before the request is cut off.
- Resource limits: `database.max_conns` bounds the pool (see
  [Resource sizing](#resource-sizing)); each request uses
  at most one connection. `limits.max_page_size`, `limits.max_cost`,
  `limits.max_depth` and `limits.max_body_bytes` bound the cost of a
  single request.
- `server.read_only: true` for read replicas, maintenance windows and demos
  (every write → `405 read_only`).
- Boot from a schema cache (see [caching.md](caching.md)) so the runtime
  role needs no `pg_catalog` privileges and cold start skips introspection.
- Leave `watch.enabled` off — it installs an event trigger and re-introspects
  on DDL, both dev-time behaviours; it is refused alongside a cache anyway.
- Metrics: with `metrics.enabled`, set `metrics.addr` (e.g. `:9090`) to a
  port only the scraper reaches, so the unauthenticated endpoint stays off
  the public listener ([metrics.md](metrics.md#security)).
- Consider `server.etags: false` when column-level grants deny `SELECT` on
  an exposed column: the ETag hashes every exposed column in SQL and those
  resources would otherwise `403` (columns hidden with `@omit read` are not
  hashed).
- Keep `server.csv_escape_formulas` on (the default) when CSV exports may be
  opened in a spreadsheet; it neutralises formula cells planted through
  writable text columns.

## Reverse proxies

- **`server.base_path`** (default `""`, the root) is part of every route pdbr
  serves; a proxy that strips a prefix must strip the same one, or set
  `server.base_path` to match what pdbr actually receives. Health endpoints
  are at the root regardless.
- **`Link` and `Location` headers** are built from the request URL as pdbr
  sees it (path + query, relative). Cursor `Link` values reuse the incoming
  path, so a prefix-rewriting proxy should rewrite response `Link`/`Location`
  headers too, or leave the prefix intact.
- **`X-Forwarded-*`** headers are not interpreted. `auth.headers.trusted_proxies`
  is matched against the direct TCP peer address, so in `headers` auth mode
  the gateway that injects `X-Pdbr-Claim-*` must be the direct peer (or every
  hop in between must be trusted and pass the headers through unchanged).
  `X-Forwarded-Proto` / `X-Forwarded-Host` are irrelevant because pdbr emits
  relative `Link`/`Location` URLs and never redirects.
- **CORS**: either let pdbr answer preflight (`server.cors_origins`) or
  handle it entirely at the proxy — not both, to avoid duplicated headers.
- **Rate limiting**: pdbr has no built-in rate limiter; the per-request
  limits above bound one request, not many in parallel. Put `limit_req`
  (nginx), `local_ratelimit` (Envoy) or your gateway's budget in front,
  keyed by client IP at minimum (or by JWT subject when a gateway
  authenticates).

## Environment-variable examples

```console
PDBR_DATABASE_URL=postgres://pdbr_conn:***@db:5432/app
PDBR_DATABASE_MAX__CONNS=20
PDBR_SERVER_ADDR=:8080
PDBR_SERVER_BASE__PATH=/api
PDBR_OPENAPI_ENABLED=false
PDBR_SERVER_CORS__ORIGINS=https://app.example.com
PDBR_SERVER_COMPRESSION=true
PDBR_SCHEMA_CACHE__PATH=/etc/pdbr/schema.cache
PDBR_ROLES_ANONYMOUS=anonymous
PDBR_ROLES_ALLOWED=app_user
PDBR_AUTH_JWT_JWKS__URL=https://auth.example.com/.well-known/jwks.json
PDBR_AUTH_JWT_ISSUER=https://auth.example.com/
PDBR_AUTH_JWT_AUDIENCE=app
PDBR_ERRORS_DETAIL=prod
PDBR_LOG_FORMAT=json
```

The same as flags: `pdbr serve --schema.cache_path /etc/pdbr/schema.cache
--openapi.enabled=false --errors.detail prod`.

## Resource sizing

`pdbr tune` suggests values for the settings below from the container, the
configuration and the database, for a goal ([cli.md](cli.md#pdbr-tune)).

pdbr does no row marshaling in Go — PostgreSQL builds the response JSON and
Go streams one `jsonb` value (or encodes it as CSV) — so memory per request is
roughly the response size plus a small constant, and CPU is dominated by
parsing/compiling the request. A single instance with the default
`database.max_conns: 10` is bounded by the database, not the process; scale
horizontally behind the proxy and raise `max_conns` in step with the
database's connection budget (or put a pooler in front of the database).
The OpenAPI document and the router table are built once per catalog and
shared read-only across requests.

- **Connection pool (`database.max_conns`).** The pool, not the CPU of
  pdbr, limits most deployments: each running request holds a connection, and
  the default of 10 keeps at most 10 database cores busy per instance. Size it
  from the database:
  - Count connections across all replicas: the pool size times the number of
    pdbr instances. Aim for one to two per database core (vCPU). Beyond that,
    queries mostly wait for each other inside the database.
  - Stay below `max_connections` less its reserved connections and what other
    clients use. pdbr logs the pool size and those limits at startup, and warns
    when the pool is larger than the server or the login role allows.
  - Check under real traffic. `pdbr_db_pool_empty_acquire_wait_seconds_total`
    rising while the database has idle CPU means the pool is too small. A busy
    database means it is large enough: a larger pool then adds only
    contention.
- **`GOMAXPROCS` and container CPU limits.** In containers with a cgroup CPU
  quota (Kubernetes `limits.cpu`, Docker `--cpus`), Go 1.25+ sets `GOMAXPROCS`
  to the quota rounded up, but never below 2. At one CPU or less, `pdbr serve`
  therefore sets it to 1 itself and logs so: two busy threads would use up the
  quota early in each 100 ms period, and the kernel would stop the process for
  the rest. The value then stays until a restart, even if the quota is raised.
  Setting the `GOMAXPROCS` environment variable overrides both. A program
  embedding pdbr chooses its own (`maxprocs.FitQuota` of `pdbcore` does the
  same).
- **p99 far above the p50.** Check `nr_throttled` in the container's
  `/sys/fs/cgroup/cpu.stat` first (`container_cpu_cfs_throttled_periods_total`
  in Kubernetes metrics). If it grows under load, the process is waiting for
  its CPU quota, not for the database: raise the limit or add replicas.
- **Garbage collection and container memory limits.** With Go's default
  `GOGC=100` and a small live heap, garbage collection takes a large share of a
  small CPU limit, above all with large responses. Go does not read the
  container's memory limit either. When the container has one of 128 MiB or more
  (Kubernetes `limits.memory`, Docker `--memory`), `pdbr serve` therefore sets
  `GOMEMLIMIT` to that limit less a reserve, the larger of 20% and 64 MiB, and
  `GOGC` to 400, and logs so. The process then uses more memory than before, up
  to about the container's limit under heavy load; close to it, the collector
  runs more often instead. Without a memory limit nothing changes.
  - The `GOGC` and `GOMEMLIMIT` environment variables win, each for itself.
    `GOGC=100` gives back the default pace, for example when
    `requests.memory` is far below `limits.memory` and the node is short of
    memory. `GOMEMLIMIT=off` keeps both defaults.
  - Without a container limit, set both yourself: `GOMEMLIMIT=800MiB GOGC=400`.
    Do not raise `GOGC` alone, as nothing then bounds the heap.
  - A program embedding pdbr chooses its own (`memlimit.FitLimit` of `pdbcore`
    does the same).
- **Hosts without a CPU limit.** On high-core bare-metal hosts or containers
  without a CPU limit, leaving `GOMAXPROCS` unconstrained wastes CPU on Go
  scheduler spinning and can reduce throughput; set `GOMAXPROCS` to the
  concurrency budget each instance should occupy (typically 2–8, scaling
  horizontally).
- **CPU architecture (`GOAMD64`).** Prebuilt `amd64` release binaries and
  container images target `GOAMD64=v3` (AVX2, BMI1/2, FMA, LZCNT — 2013+
  x86-64 CPUs). Override with `make build GOAMD64=v1` or
  `docker build --build-arg GOAMD64=v1` when targeting older x86-64 hardware.
- **Profile-Guided Optimization (PGO).** Because live DB-backed REST traffic
  spends much of its CPU in socket I/O, `pgx` and GC, a generic profile does
  not help every workload equally and can slightly regress unrelated routes.
  If your deployment is CPU-bound on request parsing/compilation, build with a
  profile captured from your own steady-state traffic:
  1. Embed `pdbr.New(cfg).Serve(ctx)` with `net/http/pprof` on a private
     loopback port (the stock binary intentionally omits `/debug/pprof`).
  2. Warm up under representative traffic and realistic `GOMAXPROCS`, then
     capture a steady-state profile (`curl -o default.pgo
     'http://127.0.0.1:<pprof-port>/debug/pprof/profile?seconds=30'`),
     avoiding startup introspection noise.
  3. Rebuild with `-pgo=default.pgo` (or place `default.pgo` in `cmd/pdbr/` so
     `go build` picks it up automatically):
     ```console
     $ CGO_ENABLED=0 GOAMD64=v3 go build -trimpath -pgo=default.pgo \
         -ldflags="-s -w" -o bin/pdbr ./cmd/pdbr
     ```
  Do **not** combine `-pgo` with `-gcflags=all=-l=4`: stacking aggressive global
  inlining on top of PGO's hot-path budget causes over-inlining and regresses
  handler latency. Always benchmark the PGO binary against a baseline build on
  your target workload.

## Releasing

Releases are tags. `make release` (interactive) refuses a dirty tree, prompts
for `vX.Y.Z`, runs the tests and lint, creates an annotated tag and pushes it.
The `Release` workflow (`.github/workflows/release.yaml`) then, on the `v*` tag:

1. runs `go test -race ./...`;
2. cross-compiles `linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`
   and `windows/amd64` archives (`pdbr_X.Y.Z_<os>_<arch>.tar.gz` / `.zip`)
   with `-X main.version=vX.Y.Z`;
3. generates a CycloneDX SBOM (`pdbr_X.Y.Z_sbom.cdx.json`) and writes
   `checksums.txt` (sha256) over the archives and the SBOM;
4. signs `checksums.txt` with cosign (keyless, `checksums.txt.sigstore.json`) and
   attests build provenance for the files it lists;
5. creates the GitHub release with generated notes and the files attached;
6. builds the multi-arch image (`linux/amd64`, `linux/arm64`) with buildkit SBOM
   and provenance attestations, pushes it to `ghcr.io/suprbdev/pdbr` and
   `docker.io/suprbdev/pdbr` (tags `X.Y.Z`, `vX.Y.Z`, `X.Y`, and `X` from 1.0)
   and signs it with cosign (Docker Hub needs the `DOCKERHUB_USERNAME` /
   `DOCKERHUB_TOKEN` repository secrets).

Publishing, signing and attestation steps are skipped under
[act](https://github.com/nektos/act) (`if: ${{ !env.ACT }}`), so
`act -n -W .github/workflows/release.yaml` dry-runs the workflow locally.
`go install github.com/suprbdev/pdbr/cmd/pdbr@vX.Y.Z` builds report the module
version in `--version` too. Verification commands are in
[SECURITY.md](../SECURITY.md#verifying-releases).

Release order across the three repositories is pdbcore, then pdbq, then pdbr. To
pick up a new pdbcore release, run `go get github.com/suprbdev/pdbcore@vX.Y.Z`
and `go mod tidy`, regenerate goldens and `db/init/01-schema.sql` (`make
fixture`) if the fixture changed, run `make test test-e2e lint`, move the
"Unreleased" notes in `CHANGELOG.md` under the new version, then `make release`.
Verify the release lists 5 archives, the SBOM, `checksums.txt` and its bundle,
and that `docker run ghcr.io/suprbdev/pdbr:X.Y.Z --version` prints the tag.
