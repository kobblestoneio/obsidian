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
| `internal/providers` | Providers (api, file, http, kubernetes, docker, kobblestone), their config, and merging their routes |
| `internal/api` | REST API |
| `internal/config` | Flags and environment variables |
| `internal/cpulimit` | Reads the container's CPU limit |
| `e2e` | End-to-end tests |

See [architecture](architecture.md) for how the parts work together.

## Releasing

1. Add a section `## v<version>` to [CHANGELOG.md](../CHANGELOG.md) and merge it to `main`.
2. Push the tag: `git tag v0.1.0 && git push origin v0.1.0`.

The [release workflow](../.github/workflows/release.yaml) runs the end-to-end tests, pushes the image for amd64
and arm64 as `0.1.0`, `0.1` and `latest` (not for pre-releases such as `v0.2.0-rc.1`), and creates the GitHub
release with the changelog section as its notes. Then update `appVersion` of the
[Helm chart](https://github.com/kobblestoneio/charts/tree/main/charts/obsidian).

## Roadmap

- Status responses for unknown or sleeping servers (a server list entry instead of a closed connection)
- Starting backends when a player connects and stopping them when idle
