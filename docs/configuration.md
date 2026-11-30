# Configuration

Obsidian is configured with command line flags. Every flag can also be set by an environment variable: the flag
name in upper case with `-` replaced by `_` (`--api-binding` → `API_BINDING`). When both are set, the flag wins.

Durations accept Go syntax (`5s`, `1m30s`) or a plain number of seconds (`5`).

## Routing

| Flag | Default | Description |
|---|---|---|
| `--port` | `25565` | Port players connect to |
| `--providers-config` | | JSON file that lists the [providers](providers.md) routes come from, in priority order. Default: only the `api` provider |
| `--mapping` | | Routes as `hostname=backend`, separated by commas or newlines. A backend is `host[:port]`; the port defaults to 25565 |
| `--default` | | Backend for players whose hostname has no route. Without it, those connections are closed |
| `--api-binding` | (off) | Address of the [REST API](api.md), for example `:8080` |
| `--api-token-file` | | File with the token the REST API requires as `Authorization: Bearer <token>`, reread when it changes. See [security](api.md#security) |
| `--api-token` | | The token directly. Flags are visible in process lists; prefer the file or `API_TOKEN` from a secret |
| `--mc-router-api` | `true` | Serve the [mc-router compatible endpoints](api.md#compatibility-with-mc-router) next to `/api/v1` |

Hostnames are matched case-insensitively; a trailing dot and Forge/FML markers are ignored. Routes added through
the REST API are kept in memory: after a restart Obsidian starts from `--mapping` and `--default` again. For routes
that survive restarts and are the same on every replica, use a [provider](providers.md) such as a file.

`--mapping`, `--default` and the webhook flags belong to the `api` provider. They can't be used with a providers
config that leaves it out.

## Networking and security

| Flag | Default | Description |
|---|---|---|
| `--receive-proxy-protocol` | `false` | Expect a PROXY protocol header (v1 or v2) from clients, for example from a load balancer |
| `--trusted-proxies` | (all) | Addresses or CIDRs allowed to send a PROXY header, comma-separated |
| `--use-proxy-protocol` | `false` | Send a PROXY protocol v2 header to backends, so servers see the player's real address |
| `--clients-to-allow` | | Only accept players from these addresses or CIDRs |
| `--clients-to-deny` | | Reject players from these addresses or CIDRs |
| `--connection-rate-limit` | `0` (unlimited) | Maximum new connections per second |
| `--backend-dial-timeout` | `5s` | Time allowed for connecting to a backend |
| `--handshake-timeout` | `5s` | Time a client has to send its handshake |
| `--idle-timeout` | `2m` | Close connections without any traffic for this long. Players waiting for a [waking](sleep.md) server count as idle too |

Allow and deny lists apply to the player's real address, also when it arrives in a PROXY header.

## DNS

Backends can be IP addresses or DNS names. Names are resolved when a player connects, and answers are cached.

| Flag | Default | Description |
|---|---|---|
| `--dns-servers` | from `/etc/resolv.conf` | DNS servers as `ip[:port]`, comma-separated |
| `--dns-family` | `ipv4` | Address family for backend names: `ipv4` or `ipv6` |
| `--dns-hold` | `10s` | How long a DNS answer is cached. Address changes take effect within this time |
| `--dns-stale` | `1m` | How long the last known address is still used while DNS fails or the name is gone |

Use fully qualified names. Search domains from `/etc/resolv.conf` are not applied, so in Kubernetes write
`my-server.my-namespace.svc.cluster.local` instead of `my-server`. Docker container names work as they are.

## Resources

| Flag | Default | Description |
|---|---|---|
| `--threads` | `0` (automatic) | Worker threads. Automatic uses the container's CPU limit, rounded up, and 1 without a limit |
| `--max-connections` | `10000` | Maximum concurrent connections. Memory for this many is reserved up front |

Give the container a CPU limit (or set `--threads`) when one CPU core is not enough for your players.

## Webhooks

See [Webhooks](webhooks.md).

| Flag | Default | Description |
|---|---|---|
| `--webhooks-file` | | JSON file with webhooks to create at startup, `{"webhooks": [...]}` |
| `--webhook-url` | | mc-router compatible webhook: URL that receives events (creates the webhook `mc-router`) |
| `--webhook-headers` | | Its headers, as `key=value` pairs separated by commas |
| `--webhook-require-user` | `false` | Only send connection events with a player, not server list pings |
| `--webhook-timeout` | `30s` | Timeout per request |
| `--webhook-events` | `connect,disconnect` | Events, comma-separated: `connect`, `disconnect`, `route-added`, `route-removed`, `default-route-set`, `default-route-removed` |

## Sleep, wake and offline MOTD

See [Sleep and wake](sleep.md).

| Flag | Default | Description |
|---|---|---|
| `--offline-motd` | | Server list text while a route's server is not up (down or starting), for every route that sets none; see [Offline MOTD](sleep.md#offline-motd). Without it, only routes with the `wake` option show one |

## Metrics, shutdown and internals

| Flag | Default | Description |
|---|---|---|
| `--metrics-binding` | (off) | Address of HAProxy's own Prometheus exporter at `/metrics`, for example `:8404`. Obsidian's [metrics](metrics.md), which include HAProxy's, are always at `/metrics` on the API address |
| `--shutdown-timeout` | `30s` | On SIGTERM, time connected players get before they are disconnected. Keep it below your orchestrator's grace period |
| `--haproxy-bin` | `haproxy` | HAProxy executable |
| `--run-dir` | `/run/obsidian` | Directory for the generated HAProxy configuration and sockets |
| `--debug` | `false` | Verbose logging |

## Logs

Obsidian logs to stderr. HAProxy logs one line per connection to stdout, for example:

```
10.42.0.108:34893 [27/Nov/2026:20:02:17.954] minecraft host=srv1.example.com state=2 protocol=767 backend=dns/mc.example.svc.cluster.local/25565 ip=10.43.25.168 dns_stale=- 5/4/16 41/119 -- 1/1
```

`state` is 1 for a server list ping and 2 for a login. `dns_stale=1` marks a connection that used the last
known address because DNS failed.
