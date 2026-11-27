# REST API

The REST API manages routes while obsidian runs. Enable it with `--api-binding`, for example `--api-binding :8080`.
It has no authentication, so do not expose it publicly.

Changes take effect for new connections within milliseconds. Players who are already connected stay on
their server.

## Routes

### List routes

```sh
curl localhost:8080/routes
```

```json
{"survival.example.com": {"backend": "10.0.0.5:25565", "scalingTarget": ""}}
```

`scalingTarget` exists for compatibility with mc-router and is always empty.

### Add or change a route

```sh
curl -X POST localhost:8080/routes \
  -d '{"serverAddress": "survival.example.com", "backend": "10.0.0.5:25565"}'
```

Returns `201 Created`, or `400` for an invalid hostname or backend. Posting an existing hostname replaces its
backend. The port of the backend defaults to 25565.

### Remove a route

```sh
curl -X DELETE localhost:8080/routes/survival.example.com
```

Returns `200`, or `404` if there is no such route.

## Default route

The default route receives players whose hostname has no route.

```sh
curl localhost:8080/defaultRoute                                     # {"backend": "..."}
curl -X POST localhost:8080/defaultRoute -d '{"backend": "10.0.0.7"}'  # set
curl -X POST localhost:8080/defaultRoute -d '{"backend": ""}'          # remove
```

## Health

`GET /healthz` returns `200` when obsidian is ready to route players, and `503` while it is starting.

## Compatibility with mc-router

The routes endpoints, their request and response bodies, and the command line flags match
[mc-router](https://github.com/itzg/mc-router), so tools that manage mc-router can manage obsidian.

Not supported yet: automatic scaling of backends (`scalingTarget`, `--auto-scale-*`), webhooks, Kubernetes and
Docker service discovery, and wildcard routes.
