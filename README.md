# Obsidian

Obsidian is a router for Minecraft servers. Players connect to a single address, and Obsidian sends each one
to the right server based on the hostname they connected with: `srv1.example.com` reaches one server,
`srv2.example.com` another, all on port 25565.

Player traffic is handled entirely by [HAProxy](https://github.com/haproxy/haproxy), a proven, high-performance proxy.
Obsidian configures and manages it: you add and remove routes through a small REST API or command line flags,
and HAProxy picks them up instantly without dropping connected players.

```
                ┌──────────────────────────────┐  ┌─► srv1.example.com → 10.0.0.5
  Players ────► │           HAProxy            │ ─┼─► srv2.example.com → 10.0.0.6
  *.example.com │  hostname → route → forward  │  └─► srv3.example.com → 10.0.0.7
  203.0.113.10  └──────────────▲───────────────┘
                               │ route updates
                ┌──────────────┴───────────────┐
  Your tools ─► │           obsidian           │
  10.0.0.2:8080 │  manages HAProxy and routes  │
                └──────────────────────────────┘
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
- **Routes from where they live:** a file (such as a ConfigMap), a URL, Kubernetes Services, Docker
  containers or Kobblestone `Route`s, combined in a priority order you configure. Every replica reads the same routes, and they
  survive restarts.
- **Drop-in replacement for mc-router:** the same REST API and command line flags, next to Obsidian's own API.
- **Lightweight:** one small management process next to a single HAProxy process.
- **PROXY protocol** in both directions, client allow and deny lists, connection rate limiting.
- **Resilient DNS:** backends can be DNS names (for example Kubernetes Services); Obsidian keeps routing to
  the last known address if DNS fails briefly.
- **Webhooks** for player connections and route changes, sent by HAProxy in the background, in Obsidian's
  own format or mc-router's.
- **Sleep and wake:** webhooks when a server has been empty for a while and when a player wants to join a
  stopped one, while Obsidian holds the player until the server is up and answers the server list for it.
- **Prometheus metrics** per route (players online, logins, pings, traffic) and from HAProxy.

## Quick start

Run Obsidian with two routes:

```sh
docker run -p 25565:25565 -p 8080:8080 ghcr.io/kobblestoneio/obsidian:latest \
  --mapping "srv1.example.com=10.0.0.5:25565,srv2.example.com=10.0.0.6:25565" \
  --api-binding :8080
```

Use a version tag such as `ghcr.io/kobblestoneio/obsidian:0.3.0` instead of `latest` to stay on a release.

Point the hostnames' DNS records at the machine running Obsidian, and players can join with
`srv1.example.com` or `srv2.example.com`.

Add, list and remove routes while it runs:

```sh
curl -X PUT localhost:8080/api/v1/routes/srv3.example.com -d '{"backend": "10.0.0.7:25565"}'
curl localhost:8080/api/v1/routes
curl -X DELETE localhost:8080/api/v1/routes/srv3.example.com
```

## Where routes come from

Routes can also come from **providers** that Obsidian watches, next to or instead of the REST API. List them in
a file, in priority order:

```json
{
  "providers": [
    {"name": "api", "type": "api"},
    {"name": "gitops", "type": "file", "file": {"path": "/etc/obsidian/routes.json"}},
    {"name": "public", "type": "kubernetes", "kubernetes": {"instance": "public", "namespaces": ["minecraft"]}}
  ]
}
```

```sh
obsidian --providers-config /etc/obsidian/providers.json --api-binding :8080
```

With the `kubernetes` provider above, annotate a Service to route to it:

```yaml
metadata:
  annotations:
    public.obsidian.kobblestone.io/hostnames: srv1.example.com
```

The instance name (`public`) lets several Obsidian deployments watch the same Services, each with its own
hostnames. See [providers](docs/providers.md) for every provider type and setting.

## Kubernetes

Install Obsidian with its [Helm chart](https://github.com/kobblestoneio/charts/tree/main/charts/obsidian). With
routes in a values file:

```yaml
# values.yaml
routes:
  srv1.example.com: srv1.minecraft.svc.cluster.local:25565
  srv2.example.com: srv2.minecraft.svc.cluster.local:25565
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
- [Providers](docs/providers.md): routes from files, URLs, Kubernetes and Docker
- [REST API](docs/api.md): managing routes, compatibility with mc-router, the OpenAPI document
- [Webhooks](docs/webhooks.md): events, payloads and delivery
- [Sleep and wake](docs/sleep.md): stopping idle servers and starting them when a player joins, through webhooks
- [Metrics](docs/metrics.md): what `/metrics` reports
- [Architecture](docs/architecture.md): how routing, route updates and DNS work inside
- [Development](docs/development.md): building, testing and the roadmap

## License

[Apache License 2.0](LICENSE)
