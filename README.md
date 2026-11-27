# obsidian

obsidian is a router for Minecraft servers. Players connect to a single address, and obsidian sends each one
to the right server based on the hostname they connected with: `survival.example.com` reaches your survival
server, `creative.example.com` your creative server, all on port 25565.

Player traffic is handled entirely by [HAProxy](https://www.haproxy.org/), a proven, high-performance proxy.
obsidian configures and manages it: you add and remove routes through a small REST API or command line flags,
and HAProxy picks them up instantly without dropping connected players.

> **Status:** early development. Expect changes.

## Features

- **Hostname routing** for Java Edition 1.7 and newer, including server list pings and Forge/FML clients.
- **Live route changes** through a REST API, applied without restarts or dropped connections.
- **Drop-in for [mc-router](https://github.com/itzg/mc-router):** the same REST API and command line flags,
  so existing setups and tools keep working.
- **Lightweight:** about 12 MiB of memory, and less CPU than mc-router under load.
- **PROXY protocol** in both directions, client allow and deny lists, connection rate limiting.
- **Resilient DNS:** backends can be DNS names (for example Kubernetes Services); obsidian keeps routing to
  the last known address if DNS fails briefly.
- **Prometheus metrics** from HAProxy.

## Quick start

Run obsidian with two routes:

```sh
docker run -p 25565:25565 -p 8080:8080 ghcr.io/kobblestoneio/obsidian:latest \
  --mapping "survival.example.com=10.0.0.5:25565,creative.example.com=10.0.0.6:25565" \
  --api-binding :8080
```

Point the hostnames' DNS records at the machine running obsidian, and players can join with
`survival.example.com` or `creative.example.com`.

Add, list and remove routes while it runs:

```sh
curl -X POST localhost:8080/routes -d '{"serverAddress": "lobby.example.com", "backend": "10.0.0.7:25565"}'
curl localhost:8080/routes
curl -X DELETE localhost:8080/routes/lobby.example.com
```

## Common options

Every option is a command line flag or an environment variable (`--api-binding` or `API_BINDING`).

| Option | Description |
|---|---|
| `--mapping` | Routes as `hostname=backend`, separated by commas or newlines |
| `--default` | Server for players whose hostname has no route |
| `--api-binding` | Address for the REST API, for example `:8080` |
| `--metrics-binding` | Address for Prometheus metrics, for example `:8404` |
| `--receive-proxy-protocol` | Accept a PROXY protocol header, for example from a load balancer |
| `--use-proxy-protocol` | Send the player's real address to servers with the PROXY protocol |

See [configuration](docs/configuration.md) for all options.

## Documentation

- [Configuration](docs/configuration.md): all options, DNS and resource settings
- [REST API](docs/api.md): managing routes, compatibility with mc-router
- [Architecture](docs/architecture.md): how routing, route updates and DNS work inside
- [Development](docs/development.md): building, testing and the roadmap

## License

[Apache License 2.0](LICENSE)
