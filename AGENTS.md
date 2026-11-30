# Obsidian

Minecraft router: HAProxy carries all traffic, a Lua script inspects the handshake, and a Go wrapper manages
HAProxy (config, route maps, REST API, process). Part of `github.com/kobblestoneio/` (see the `kobblestone`
operator, which drives mc-router today and should be able to drive Obsidian the same way).

Shell: Windows; Git Bash and PowerShell are available. `gh` may not be installed. HAProxy does not run on
Windows: unit tests run anywhere, end-to-end tests need Linux (`docker build --target e2e .`).

## Layout

- `cmd/obsidian`: entry point. `internal/app` wires everything (also used by the e2e tests in-process).
- `internal/haproxy`: `minecraft.lua` (handshake and Login Start parser, embedded), `webhooks.lua` (webhooks:
  a filter for connection events, `obsidian event` / `obsidian webhooks reload` runtime commands, a queue and
  sender tasks using `core.httpclient`; its config is the Lua table `internal/webhooks.RenderLua` writes),
  `sleep.lua` (the `wake` and `offline_motd` options: `minecraft_wake_check` in the frontend,
  `minecraft_wake` in the backend probes the server with a status ping over `core.tcp()` and holds logins,
  the `minecraft_sleeping` service answers in place of a server that is down, `obsidian wake reload`; its
  config is the Lua table `internal/sleep.RenderWakeLua` writes), `haproxy.cfg.tmpl` (embedded), runtime API
  client (`UpdateMap` = changed entries only, `ReplaceMap` = atomic prepare/add/commit, both via
  `ExecBatch`: `;`-joined commands), process supervision.
- `internal/router`: encodes backends as `ip/<addr>/<port>` or `dns/<name>/<port>` and sends HAProxy the
  changed entries when the table changes. After any failed command the applied state counts as unknown and
  the next sync is a full `ReplaceMap`; `add map` is only used for keys HAProxy does not hold (it would add
  a duplicate). It does no DNS: HAProxy resolves names per connection (`do-resolve`), with the Lua
  fallback to the last good answer (`minecraft_dns_before/after`).
- `internal/providers`: where routes, the default route and webhooks come from. Each `Provider` reports its
  complete `State`; the `Aggregator` merges the states in the configured order (first wins) into the route
  table and webhook store the rest of Obsidian uses. `config.go` is `--providers-config` (JSON; without it,
  only the `api` provider). The `api` provider is the flags plus the REST API, sharing one table (the API's
  writes go there; reads show the merged table). `kubernetes.go` and `docker.go` talk to their APIs over plain
  HTTP (no client libraries); both read keys `<instance>.obsidian.kobblestone.io/{hostnames,port,default}`
  (`discovery.go`). `kubeclient.go` and `kubewatch.go` (list, then watch) are shared by `kubernetes.go` and
  `kobblestone.go`. The kobblestone provider selects Routes by `spec.parentRef.name` and routes
  `status.hostname` to `status.backend` (what the operator accepted and resolved); it must not read `Router`s,
  which only the operator manages.
- `internal/sleep`: the Go side of the route options `sleep`, `wake` and `offline_motd` (docs/sleep.md).
  `Watcher` reads the `players` stick table (logins and transfers that reached their server, `track-sc2` in the
  backend) and sends `route.idle` through `obsidian event route idle`; its timer starts only once the backend
  answers `Ping`. `WakeSync` writes the config for `sleep.lua`: routes with `wake`, and routes with an offline
  MOTD (their own or `--offline-motd`), with holds capped below `--idle-timeout` (HAProxy's client timeout runs
  while a login waits, and `tcp-request` rules can't change it).
- `internal/routes`: route table (`table.go`; each route has optional `Options`, `options.go`) and host/backend
  validation. Hostnames are restricted to DNS characters, which
  is what keeps them safe inside runtime API commands; keep it that way.
- `internal/metrics`: `/metrics` in the Prometheus text format, written by hand (no client library): Obsidian's
  metrics, the per-route stick table counters, then HAProxy's exporter read from its internal unix socket
  (`frontend metrics_internal`).
- `internal/webhooks`: webhook model, validation, store, and the config file for `webhooks.lua`. Payloads
  are built in Lua: the `mc-router` format must stay identical to mc-router's `WebhookNotifierPayload`.
- `internal/api`: REST API. `v1.go` is the native API (`/api/v1`, JSON errors, route status), `mcrouter.go`
  the mc-router compatible endpoints over the same table (bodies and plain-text errors as mc-router; keep
  them unchanged), `openapi.yaml` the embedded spec of `/api/v1` (update it with every API change).
  `internal/config`: flags + env.
- Route status: `applied` comes from the syncer's last confirmed state, `connections` from the frontend's
  stick table (`show table minecraft`), keyed by route hostname or `@default`.
- `e2e/`: build tag `e2e`, real HAProxy with fake Minecraft backends.
- Releases: `CHANGELOG.md` section `## v<version>`, then push tag `v<version>`; `.github/workflows/release.yaml`
  tests, pushes the multi-arch image and creates the GitHub release. The version is linked in as `main.version`
  (Docker build arg `VERSION`). The Helm chart lives in the `charts` repo (`charts/obsidian`).

## Design rules

- Nothing in Go touches player traffic. New data path features go into HAProxy config or Lua.
- HAProxy runs as one process without a master (`-db`, no `-W`), with explicit `maxconn` and `nbthread`
  (`internal/cpulimit`): its defaults size it for the node (file limit, all CPUs), not for the container.
  `e2e/memory_test.go` guards this.
- The map files in the run directory are written once at startup (HAProxy's initial maps) and go stale
  afterwards on purpose: nothing reads them again, since HAProxy is never reloaded and Obsidian exits with
  it. Current state: `GET /routes`, or `show map` on the runtime socket.
- Webhooks are sent by HAProxy (Lua), never by Go; Go only writes their config and passes route changes to
  Lua. Connection events come from the `minecraft_webhooks` filter: the response channel starts when the
  backend connection is established, and its end marks the disconnect only while the filter holds a data
  filter on it (`register_data_filter`), which is done only when some webhook wants close events.
- A provider that can't read its source keeps its last good state; never let a read error remove routes.
  `/healthz` stays not ready until every provider has reported once.
- Route changes must not reload HAProxy (runtime map updates only). A reload leaves old workers alive for as long as
  players stay connected. Changes to `haproxy.cfg` itself currently need a restart.
- The Lua script must never consume or modify client data; it only peeks and sets `txn.mc_*` variables. The
  one exception is `minecraft_sleeping` (`sleep.lua`), which replaces the server for connections that never
  reach one. Actions may wait (`core.msleep`) only within the inspect-delay of their section: the frontend's is
  the handshake timeout, so waiting for a server happens in the backend, whose delay covers `routes.MaxHold`.
- Route options travel with their route: the provider that wins a hostname (or the default route) also
  supplies its options; they are never merged across providers. Invalid options are dropped, the route kept.
- `do-resolve` ignores the resolvers' `hold nx/timeout/other` settings (those apply to servers only); stale
  answers come from the Lua cache. `e2e/dns_test.go` has a fake DNS server for testing this.
- Flag names follow mc-router where the feature exists there; the Kobblestone operator passes them
  (`Controller/RouterController.cs` in the `kobblestone` repo).
