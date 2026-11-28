# Obsidian

Obsidian is a router for Minecraft servers. Players connect to a single address, and Obsidian sends each one
to the right server based on the hostname they connected with: `survival.example.com` reaches your survival
server, `creative.example.com` your creative server, all on port 25565.

Player traffic is handled entirely by [HAProxy](https://github.com/haproxy/haproxy), a proven, high-performance proxy.
Obsidian configures and manages it: you add and remove routes through a small REST API or command line flags,
and HAProxy picks them up instantly without dropping connected players.

```
                     ┌─────────────────────────────────────────┐      ┌─► survival server
  Players ─────────► │                 HAProxy                 │ ─────┼─► creative server
  (one address)      │  read hostname → find route → forward   │      └─► lobby server
                     └────────────────────▲────────────────────┘
                                          │ route updates
                     ┌────────────────────┴────────────────────┐
  You or your tools ►│                obsidian                 │
  (flags, REST API)  │    manages HAProxy, keeps routes live   │
                     └─────────────────────────────────────────┘
```

Obsidian can be a drop-in replacement for [mc-router](https://github.com/itzg/mc-router): it accepts the same
command line flags and REST API, so tools that manage mc-router can manage Obsidian. See
[what is not supported yet](docs/api.md#compatibility-with-mc-router).

> **Status:** early development (v0.x). Flags and the REST API may still change between minor versions; see the
> [changelog](CHANGELOG.md).

## Features

- **Hostname routing** for Java Edition 1.7 and newer, including server list pings and Forge/FML clients.
- **Live route changes** through a REST API, applied without restarts or dropped connections, with the
  number of connected players per route.
- **Drop-in replacement for mc-router:** the same REST API and command line flags, next to Obsidian's own API.
- **Lightweight:** one small management process next to a single HAProxy process.
- **PROXY protocol** in both directions, client allow and deny lists, connection rate limiting.
- **Resilient DNS:** backends can be DNS names (for example Kubernetes Services); Obsidian keeps routing to
  the last known address if DNS fails briefly.
- **Webhooks** for player connections and route changes, sent by HAProxy in the background, in Obsidian's
  own format or mc-router's.
- **Prometheus metrics** per route (players online, logins, pings, traffic) and from HAProxy.

## Quick start

Run Obsidian with two routes:

```sh
docker run -p 25565:25565 -p 8080:8080 ghcr.io/kobblestoneio/obsidian:latest \
  --mapping "survival.example.com=10.0.0.5:25565,creative.example.com=10.0.0.6:25565" \
  --api-binding :8080
```

Use a version tag such as `ghcr.io/kobblestoneio/obsidian:0.1.0` instead of `latest` to stay on a release.

Point the hostnames' DNS records at the machine running Obsidian, and players can join with
`survival.example.com` or `creative.example.com`.

Add, list and remove routes while it runs:

```sh
curl -X PUT localhost:8080/api/v1/routes/lobby.example.com -d '{"backend": "10.0.0.7:25565"}'
curl localhost:8080/api/v1/routes
curl -X DELETE localhost:8080/api/v1/routes/lobby.example.com
```

## Kubernetes

Install Obsidian with its [Helm chart](https://github.com/kobblestoneio/charts/tree/main/charts/obsidian). With
routes in a values file:

```yaml
# values.yaml
routes:
  survival.example.com: survival.minecraft.svc.cluster.local:25565
  creative.example.com: creative.minecraft.svc.cluster.local:25565
```

```sh
helm repo add kobblestone https://kobblestoneio.github.io/charts
helm install obsidian kobblestone/obsidian --namespace obsidian --create-namespace -f values.yaml
```

The [Kobblestone](https://kobblestone.io) operator can also run Obsidian for its `Router`s.

## Common options

Every option is a command line flag or an environment variable (`--api-binding` or `API_BINDING`).

| Option | Description |
|---|---|
| `--mapping` | Routes as `hostname=backend`, separated by commas or newlines |
| `--default` | Server for players whose hostname has no route |
| `--api-binding` | Address for the REST API and Prometheus metrics (`/metrics`), for example `:8080` |
| `--api-token-file` | File with a token the REST API requires (`Authorization: Bearer <token>`) |
| `--receive-proxy-protocol` | Accept a PROXY protocol header, for example from a load balancer |
| `--use-proxy-protocol` | Send the player's real address to servers with the PROXY protocol |

See [configuration](docs/configuration.md) for all options. The REST API is meant for a trusted network; see
[security](docs/api.md#security) before making it reachable.

## Documentation

- [Configuration](docs/configuration.md): all options, DNS and resource settings
- [REST API](docs/api.md): managing routes, compatibility with mc-router, the OpenAPI document
- [Webhooks](docs/webhooks.md): events, payloads and delivery
- [Metrics](docs/metrics.md): what `/metrics` reports
- [Architecture](docs/architecture.md): how routing, route updates and DNS work inside
- [Development](docs/development.md): building, testing and the roadmap

## License

[Apache License 2.0](LICENSE)
