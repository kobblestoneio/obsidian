# Development

## Requirements

- Go (see `go.mod` for the version)
- Docker, for the end-to-end tests and the image
- HAProxy 3.1 or newer built with Lua, to run Obsidian outside the image (HAProxy does not run on Windows)

## Building and testing

```sh
go test ./...                    # unit tests, on any OS
docker build --target e2e .      # end-to-end tests against the image's HAProxy
docker build -t obsidian .       # the image: haproxy:3.2-alpine plus obsidian
```

The end-to-end tests (`e2e/`, build tag `e2e`) run Obsidian in-process against a real HAProxy, with fake
Minecraft servers and a fake DNS server. They cover routing, handshake edge cases, PROXY protocol, route
updates through the API, DNS failures, memory use and a table of 10,000 routes.

## Layout

| Path | Contents |
|---|---|
| `cmd/obsidian` | Entry point |
| `internal/app` | Wires everything together; also used by the end-to-end tests |
| `internal/haproxy` | Lua handshake parser, HAProxy configuration template, runtime API client, process |
| `internal/router` | Keeps HAProxy's route maps in sync with the route table |
| `internal/routes` | Route table, hostname and backend validation |
| `internal/api` | REST API |
| `internal/config` | Flags and environment variables |
| `internal/cpulimit` | Reads the container's CPU limit |
| `e2e` | End-to-end tests |

See [architecture](architecture.md) for how the parts work together.

## Roadmap

- End-to-end tests in CI and published release images
- Status responses for unknown or sleeping servers (a server list entry instead of a closed connection)
- Starting backends when a player connects and stopping them when idle
- Kubernetes Service discovery and Docker labels
- Per-route metrics (connections and traffic by hostname)
