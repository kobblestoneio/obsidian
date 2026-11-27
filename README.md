# obsidian

A Minecraft router built on HAProxy. Clients connect to one address and are routed to a backend server by the
hostname in their handshake, like [mc-router](https://github.com/itzg/mc-router). The difference: obsidian
never touches player traffic. HAProxy carries the complete data path, a small Lua script inspects the
handshake, and the Go wrapper only manages HAProxy.

> Status: early development (v0). Private repository.

## How it works

```
             ┌──────────────────────────── HAProxy ───────────────────────────────┐
 client ───► │ frontend minecraft                                                 │ ───► backend server
             │  1. PROXY header (optional), allow/deny, rate limit                │
             │  2. lua.minecraft_handshake: peek the handshake, set txn.mc_host   │
             │  3. txn.mc_host ─map_str(routes.map)─► "dns/mc.ns.svc.../25565"    │
             │  4. do-resolve (cached), Lua fallback to the last good answer      │
             │  5. set-dst / set-dst-port, server 0.0.0.0:0 connects there        │
             └──────────────────────────────▲─────────────────────────────────────┘
                                            │ runtime API: set/add/del map entries
             ┌──────────────────────────────┴─────────────────────────────────────┐
             │ obsidian (Go): REST API, flags/env, config, HAProxy supervision    │
             └────────────────────────────────────────────────────────────────────┘
```

- **Handshake inspection in Lua** ([`internal/haproxy/minecraft.lua`](internal/haproxy/minecraft.lua)). The
  action only peeks at the buffered bytes; the backend receives the stream unchanged. It handles handshakes
  split over several TCP segments, Forge `\0FML\0` markers, trailing dots and case, and pre-1.7 (`0xFE`) server
  list pings (which carry no hostname and go to the default route). Anything that is not a Minecraft handshake
  is rejected, as is a client that does not finish its handshake within `--handshake-timeout`.
- **Routes are HAProxy maps, not backends.** `routes.map` maps hostname to `ip/<address>/<port>` or
  `dns/<name>/<port>`; a single
  `server 0.0.0.0:0` connects to the destination set from the map. Route changes go through the runtime API
  as only the entries that changed (`set map` / `add map` / `del map`, batched into few connections): one
  change costs ~0.4 ms with 10,000 routes. Whenever HAProxy's state is not known for sure (after any failed
  command), the next sync atomically replaces the whole map instead (`prepare map` / `add map @ver` /
  `commit map`, ~90 ms for 10,000 routes). **Adding, changing or removing routes never reloads HAProxy**,
  so long-lived player connections are never left on old worker processes.
- **Backend names are resolved by HAProxy**, per connection, with `do-resolve` and a `resolvers` section
  (nameservers from `/etc/resolv.conf`, or `--dns-servers`). Answers are cached for `--dns-hold`, so address
  changes are picked up within that time. `do-resolve` itself fails as soon as DNS does, so a small Lua cache
  keeps using the last good answer for up to `--dns-stale` (DNS timeouts, SERVFAIL, NXDOMAIN), and remembers a
  failure for `--dns-hold`, so during an outage only one connection per hold period waits for the resolver.
  Connections that used a stale answer are logged with `dns_stale=1`.
  HAProxy does not apply `search` domains: use fully qualified names (`mc.minecraft.svc.cluster.local`, as the
  Kobblestone operator does) or Docker container names.
- **The Go wrapper** renders `haproxy.cfg`, validates it (`haproxy -c`), runs HAProxy as a single process
  (no master: obsidian never reloads and supervises HAProxy itself),
  validates routes and swaps the maps, and serves the REST API. On SIGTERM HAProxy gets a soft
  stop: it stops accepting and lets connections finish for up to `--shutdown-timeout`.

## mc-router compatibility

The REST API and flag names follow mc-router, so the Kobblestone operator can drive obsidian the same way:

| Endpoint | Body | Notes |
|---|---|---|
| `GET /routes` | | `{"<host>": {"backend": "<host:port>", "scalingTarget": ""}}` |
| `POST /routes` | `{"serverAddress": "...", "backend": "..."}` | `201 Created` |
| `DELETE /routes/{serverAddress}` | | `404` if the route does not exist |
| `GET` / `POST /defaultRoute` | `{"backend": "..."}` | empty backend removes it |
| `GET /healthz` | | `503` until HAProxy answers on its runtime socket |

Every flag can also be set by environment variable: upper case, `-` replaced by `_` (`--api-binding` →
`API_BINDING`). Command line flags win.

| Flag | Default | |
|---|---|---|
| `--port` | `25565` | Minecraft listener |
| `--api-binding` | (off) | REST API, e.g. `:8080` |
| `--metrics-binding` | (off) | HAProxy's Prometheus exporter at `/metrics`, e.g. `:8404` |
| `--mapping` | | `host=backend` pairs, separated by commas or newlines |
| `--default` | | backend for unknown hostnames |
| `--receive-proxy-protocol` | `false` | expect a PROXY v1/v2 header |
| `--trusted-proxies` | (all) | addresses/CIDRs that may send a PROXY header |
| `--use-proxy-protocol` | `false` | send PROXY v2 to backends |
| `--clients-to-allow` / `--clients-to-deny` | | addresses/CIDRs, matched against the real client address |
| `--connection-rate-limit` | `0` (unlimited) | new connections per second |
| `--threads` | `0` (automatic) | HAProxy threads; automatic = the container's CPU limit rounded up, 1 without a limit. HAProxy's own default (one per CPU of the node) wastes memory and adds cross-thread work for long-lived, low-rate Minecraft connections |
| `--max-connections` | `10000` | concurrent connections; HAProxy sizes its socket tables for this (~1 KB each) |
| `--backend-dial-timeout` | `5s` | also accepts plain seconds |
| `--handshake-timeout` | `5s` | |
| `--idle-timeout` | `2m` | |
| `--shutdown-timeout` | `30s` | |
| `--dns-servers` | `/etc/resolv.conf` | `ip[:port]`, comma-separated |
| `--dns-family` | `ipv4` | `ipv4` or `ipv6`: address family for backend names |
| `--dns-hold` | `10s` | how long a DNS answer is cached |
| `--dns-stale` | `1m` | how long the last answer is still used while DNS fails |
| `--haproxy-bin` / `--run-dir` | `haproxy` / `/run/obsidian` | |

Not implemented yet: auto scale up/down (`scalingTarget`, `--auto-scale-*`), webhooks, Kubernetes and Docker
service discovery, wildcard routes.

## Building and testing

```sh
go test ./...                    # unit tests, any OS
docker build --target e2e .      # end-to-end tests against the image's HAProxy (Linux container)
docker build -t obsidian .       # image: haproxy:3.2-alpine + obsidian
docker run -p 25565:25565 obsidian --mapping "play.example.com=10.0.0.5:25565" --api-binding :8080
```

HAProxy ≥ 3.1 built with Lua is required; the image uses 3.2 LTS.

## Roadmap

- End-to-end tests in CI, benchmarks against mc-router (connection setup latency, throughput, memory per
  connection).
- Status responses from Lua for unknown or sleeping servers (MOTD instead of a closed connection).
- Auto scale-up on connect (Lua `core.httpclient` → wrapper → Kubernetes) and scale-down on idle, compatible
  with the operator's `scalingTarget`.
- Kubernetes Service discovery (mc-router's `mc-router.itzg.me/externalServerName` annotation), Docker labels.
- Per-route metrics (connections and bytes by hostname) via a stick table keyed on `txn.mc_host`.
