# CLI reference

```
pdbr serve                                run the API server
pdbr request METHOD PATH [flags]          one-off request, body to stdout
pdbr schema dump|check|print              schema cache + OpenAPI tools
pdbr config init|validate|example         configuration tools
pdbr plugins list                         registered and loaded plugins + hooks
pdbr plugins inspect DIR                  what a plugin asks for, and how to load it
pdbr tune [--goal G] [--db-cpus N] [--replicas N]   suggested server settings
pdbr completion bash|zsh|fish|powershell  shell completion script
pdbr --version                            print the version
```

All commands accept `--config` plus the config-path flags (`--database.url`,
`--server.base_path`, ...; full list in
[configuration.md](configuration.md#flags)).

## pdbr serve

Loads config, connects (or boots from `--schema.cache_path`), builds the API
and listens on `server.addr` until `SIGINT`/`SIGTERM`, then shuts down
gracefully (10s). An incomplete auth configuration (jwt mode without a
secret, headers mode without trusted proxies, an unreadable secret file) is
a startup error. Startup warnings (`roles.switch` off, empty
`roles.allowed`, suppressed bare aliases, skipped overloads) go to the log.

```console
$ pdbr serve
$ pdbr serve --database.url postgres://... --server.base_path "" --watch.enabled
```

## pdbr request

Runs a single request through the real handler in-process — no listener, no
HTTP client — and prints the result. Pipe-friendly.

```
pdbr request METHOD PATH [--body @file|-|'{json}'] [--header 'K: V']... [--accept text/csv] [--role NAME] [--claims '{json}'] [-i] [--print-sql]
```

- `PATH` may omit `server.base_path`: `/users?select=id` and
  `/users?select=id` are the same request. Everything after `?` is the
  query string, so quote it for the shell.
- `--body` takes inline JSON, `@file`, or `-` for stdin. Bodies are sent as
  `application/json`.
- `--header 'K: V'` is repeatable (`Prefer`, `If-Match`, `If-None-Match`,
  `Accept-Encoding`, ...). `--accept text/csv` is shorthand for
  `--header 'Accept: text/csv'`.
- By default the request runs as the **connection role**, without
  credentials: `pdbr request` forces `auth.mode: none` and
  `roles.switch: false` after loading the config and before validating it,
  so it works on a default config without a JWT secret. No role is switched
  and no claims are set, so row-level security policies for request roles
  do not apply.
- `--role NAME` runs the request as that role, as a server with
  `auth.mode: none`, `roles.switch: true` and `roles.anonymous: NAME` would:
  `SET LOCAL ROLE` inside the request's transaction. The connection role must
  be able to switch to it; `none`, `public`, `pg_*` roles and names outside
  `[A-Za-z0-9_]+` are refused before connecting. `roles.allowed` does not
  apply (it restricts roles taken from credentials).
- `--claims '{"user_id": 1}'` sets the request's claims, a JSON object,
  exposed to SQL exactly as for an authenticated request: one
  `claims.prefix` setting per claim (`current_setting('jwt.claims.user_id',
  true)`) and the whole object in `claims.json_setting` when that is set.
  With both flags, `pdbr request GET /posts --role app_user --claims
  '{"user_id": 1}'` reproduces what that user's token would see.
- `--role` and `--claims` do not change `--print-sql` output: the identity
  is applied by statements around the request's one statement, not in its
  text.
- Output: the status line goes to **stderr**, the body to **stdout**; `-i`
  also prints response headers (sorted by name) to stdout before the body,
  then a blank line (like `curl -i`). CSV bodies (`--accept text/csv`) are
  streamed verbatim (RFC 4180, CRLF line ends).

```console
$ pdbr request GET '/users?select=id,email,posts(title)&limit=2'
$ pdbr request GET /users/1 -i
$ pdbr request POST /users --body '{"email":"a@b.c"}'
$ pdbr request POST /users --body @user.json --header 'Prefer: return=minimal'
$ echo '{"title":"x","author_id":1}' | pdbr request POST /posts --body -
$ pdbr request PATCH /users/1 --body '{"full_name":"Ann"}' --header 'If-Match: W/"9f2c..."'
$ pdbr request DELETE /users/1
$ pdbr request GET /posts --role app_user --claims '{"user_id": 1}'
$ pdbr request GET '/rpc/search_posts?q=pg'
$ pdbr request GET '/posts?select=id,title' --accept text/csv > posts.csv
$ pdbr request GET /openapi.json > openapi.json
```

Exit codes: `0` on 2xx/3xx, `1` transport/config error (bad config, no
database, cache mismatch), `2` on any 4xx/5xx — the problem body is still
printed to stdout, so scripts can distinguish "down" from "bad request" and
still read the `code`.

### --print-sql

`--print-sql` prints the compiled statement and its parameter list instead of
executing it. Parsing, coercion and planning run exactly as they would for a
real request, so what you see is exactly what would run:

```console
$ pdbr request GET '/users?select=id,email&mood=eq.happy&limit=2' --print-sql
-- request: GET /users?select=id,email&mood=eq.happy&limit=2
SELECT coalesce(json_agg(...), '[]'::json) AS data FROM ...
-- args: ["happy",2]
```

The format is `-- request: METHOD PATH\n<SQL>\n-- args: [json]\n` — identical
to the golden files in `internal/compile/testdata`, so a `.sql` golden and
`--print-sql` output for the same request diff clean. Nothing is executed
(mutations and volatile RPCs are safe to inspect); combined with
`--schema.cache_path` it needs no database connection at all. Requests that
never reach the compiler (`/openapi.json`, `/healthz`, a `405`) print no
SQL and exit `2` with the problem body when applicable.

## pdbr schema

```console
$ pdbr schema dump -o schema.cache          # introspect + write versioned cache
$ pdbr schema check --cache schema.cache    # exit 1 on drift (CI gate)
$ pdbr schema print                         # OpenAPI 3.1 JSON to stdout
$ pdbr schema print --yaml                  # same document as YAML
$ pdbr schema print --contract public       # the document of one configured contract
```

`print --contract <name>` renders the OpenAPI document of a contract from
the `contracts` config list instead of the full API (see
[contracts.md](contracts.md)).

`dump` and `check` never serve requests, so like `pdbr request` they run as
the connection role without credentials (`auth.mode: none`,
`roles.switch: false` are forced before validation) and need no JWT
secret. `print` validates the configuration as `serve` would, since the
document reflects `auth.mode` (pass `--auth.mode=none` to print without a
secret, matching a server in that mode).

`dump` always introspects the live database (it ignores `schema.cache_path`)
and writes the gzipped catalog envelope. `check` loads the cache, introspects
live, and prints a line-per-difference report on drift:

```
schema drift detected: cache 3e1f0a9c2b7d != live 88ad41c0e5f2
  table public.users: column phone added (text)
  function public.search_posts changed
```

`print` emits the same document as `GET {base}/openapi.json` (see
[openapi.md](openapi.md); the e2e suite asserts the two are byte-identical);
with `--schema.cache_path` it needs no database. `--yaml` re-encodes the JSON
document as YAML in the same key order (`api.Document.YAML`), so JSON and
YAML always carry the same content in the same order.
Cache files are produced by pdbcore and interchangeable with pdbq — see
[caching.md](caching.md).

## pdbr config

```console
$ pdbr config init      # write a starter pdbr.yaml (refuses to overwrite)
$ pdbr config validate  # load defaults+file+env+flags, run every validation rule
$ pdbr config example   # print the annotated reference generated from struct tags
```

`example` needs no config or database; `make example-config` redirects it to
`examples/pdbr.example.yaml`. See
[configuration.md](configuration.md#validation-rules) for the checks
`validate` runs.

## pdbr plugins list

```console
$ pdbr plugins list
smart_comments       priority=50   enabled  hooks: catalog, inflection, api
advanced_filters     priority=150  enabled  hooks: api
postgis              priority=160  enabled  hooks: api
nested_mutations     priority=200  enabled  hooks: api, compile, request
```

With `plugins.disabled: [nested_mutations]` the last line reads
`nested_mutations     priority=200  disabled hooks: api, compile, request`.

Format: `%-20s priority=%-4d %-8s hooks: %s` — name, priority, `enabled` /
`disabled` (per `plugins.disabled`), then the hooks the plugin implements
(`catalog`, `inflection`, `api`, `compile`, `request`). Runs as the
connection role without credentials like `pdbr request`, so it needs no JWT
secret; an invalid configuration otherwise (an unknown name in
`plugins.disabled`, an unknown key) is reported. See [plugins.md](plugins.md).

## pdbr tune

Suggests values for the settings that depend on where pdbr runs and what it
is for, each with its current value, the reason and whether it rests on
something detected, given or assumed. It reads the configuration as `serve`
does, the CPU quota and memory limit of the container, `GOMAXPROCS`, `GOGC`
and `GOMEMLIMIT`, and from the database its version, `max_connections`, the
reserved connections, the login role's connection limit, the connections in
use, `shared_buffers`, `work_mem`, `max_parallel_workers_per_gather` and `jit`.
It writes no file and changes nothing in the database.

Run it where the server runs, so that it sees the same limits:

```console
$ docker exec pdbr pdbr tune --goal throughput --db-cpus 8 --replicas 2
$ kubectl exec deploy/pdbr -- pdbr tune --db-cpus 8 --replicas 3 --format json
```

| Flag | Default | Meaning |
|---|---|---|
| `--goal` | `balanced` | `balanced`: good speed with room to spare on the database; `throughput`: most requests per second, using more memory and connections; `latency`: fast single requests; `small`: least memory and fewest connections |
| `--db-cpus` | not given | CPU cores (vCPUs) of the database server, which PostgreSQL does not report over SQL. Without it the pool keeps its size unless the database's limits call for a smaller one |
| `--replicas` | 1 (assumed) | pdbr instances sharing the database |
| `--format` | `text` | `text`, or `json` for scripts |

It covers `database.max_conns`, `GOMAXPROCS`, `GOGC`, `GOMEMLIMIT` and `jit`.
The text output ends with the changes as a config snippet, environment
variables, and runtime parameters to add to the query string of
`database.url` (`?jit=off`), followed by warnings, for example a pool that
exceeds `max_connections` across the replicas.

The rules are estimates:

- The pool gets one connection per database CPU across all instances for
  `balanced`, 2 for `throughput`, 1.5 for `latency` and 0.5 for `small`, at
  least 2 per instance. It stays within `max_connections` less the reserved
  connections, those of other roles and a tenth (at least 3) for
  administration, shared by the instances and one more during a rolling
  update, and within the login role's connection limit.
- `GOMAXPROCS`: what the runtime and `serve` choose under a CPU quota;
  without one at most 8, and 2 for `small`.
- `GOGC` and `GOMEMLIMIT`: what `serve` sets under a memory limit of 128 MiB
  or more, `GOGC=100` for `small`.
- `jit`: off, as JIT compilation adds tens of milliseconds to short queries.

Check the result under real traffic with the pool metrics
(`pdbr_db_pool_empty_acquire_wait_seconds_total`, see
[deployment.md](deployment.md#resource-sizing)). Programs that embed pdbr
call `App.Tune`, which returns the same report (`pdbcore/tune`).

## Shell completions

`pdbr completion bash|zsh|fish|powershell` prints a completion script for the
given shell (cobra's generator). Flag values with a fixed vocabulary complete
too, on every subcommand that takes them: `--errors.detail` → `dev prod
strict`, `--log.level` → `debug info warn error`.

```console
# bash (requires bash-completion)
$ pdbr completion bash > /etc/bash_completion.d/pdbr
# zsh
$ pdbr completion zsh > "${fpath[1]}/_pdbr"
# fish
$ pdbr completion fish > ~/.config/fish/completions/pdbr.fish
```

Run `pdbr completion <shell> --help` for per-shell install notes.

## Scripting patterns

Bodies are plain JSON on stdout, so `jq` composes naturally:

```console
# emails of the first 100 users
$ pdbr request GET '/users?select=email' | jq -r '.[].email'

# walk every page with keyset cursors
$ cur=""; while :; do
    out=$(pdbr request GET "/posts?select=id&limit=100${cur:+&after=$cur}" -i)
    printf '%s\n' "$out" | sed '1,/^$/d' | jq -c '.[]'
    cur=$(printf '%s\n' "$out" | awk 'tolower($1)=="x-next-cursor:"{print $2}' | tr -d '\r')
    [ -n "$cur" ] || break
  done

# create from a JSON file, capture the new id
$ id=$(pdbr request POST /users --body @user.json | jq -r '.id')

# error code without parsing stderr
$ pdbr request GET /users/999999 | jq -r '.code'    # not_found (exit 2)

# CI: fail on drift, show the report
$ pdbr schema check --cache schema.cache || exit 1

# feed the OpenAPI document to a generator
$ pdbr schema print --schema.cache_path schema.cache > openapi.json
```

`--print-sql` in a `git diff`-style review:

```console
$ pdbr request GET '/users?select=*,posts(*)' --print-sql > /tmp/a.sql
$ pdbr request GET '/users?select=*,posts!inner(*)' --print-sql > /tmp/b.sql
$ diff /tmp/a.sql /tmp/b.sql
```

[Loaded plugins](plugins.md#loading-plugins-at-startup) follow the built-in ones, with
the parts they have, their version, grants and the hash of their `plugin.yaml`:

```console
tenant_guard         priority=300  enabled  hooks: tags, names, request; loaded: version="1.0.0" allow=tags,names,request sha256=…
```

## pdbr plugins inspect

```console
$ pdbr plugins inspect /plugins/tenant_guard
```

Prints what the plugin in that directory asks for (tags, kinds of names, claims,
headers, database settings) and the `plugins.load` entry that loads it. It does not
run the plugin and needs no configuration. The entry has the hash of the files as
they are, so check that they come from someone you trust first.
