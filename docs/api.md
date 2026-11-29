# REST API

The REST API manages routes while Obsidian runs. Enable it with `--api-binding`, for example `--api-binding :8080`,
and read [Security](#security) before making it reachable.

Changes take effect for new connections immediately. Players who are already connected stay on their server.

With [providers](providers.md) configured, the API shows the routes of all providers, and changes made through
it belong to the `api` provider. See [Routes from providers](#routes-from-providers).

Obsidian serves two APIs on the same address and the same routes:

- the **native API** under `/api/v1`, described here, and
- endpoints **compatible with mc-router** (`/routes`, `/defaultRoute`), for tools written for mc-router. See
  [below](#compatibility-with-mc-router).

The full specification is an OpenAPI document, served at `/api/v1/openapi.yaml`
([source](../internal/api/openapi.yaml)).

## Security

Whoever can use the API decides which server players are sent to. The API serves plain HTTP and is meant for
a trusted network. Never expose it to the internet.

### Restrict who can reach it

Limiting which clients can connect to the API port is the main protection:

- If only a process on the same machine or in the same pod uses the API, bind it to the loopback interface:
  `--api-binding 127.0.0.1:8080`.
- In Kubernetes, allow the API port only for the clients that manage routes, with a `NetworkPolicy`. For
  example, players reach port 25565 from anywhere, and only pods in the namespace `route-manager` reach the
  API:

  ```yaml
  apiVersion: networking.k8s.io/v1
  kind: NetworkPolicy
  metadata:
    name: obsidian
  spec:
    podSelector:
      matchLabels:
        app: obsidian
    policyTypes: [Ingress]
    ingress:
      - ports:
          - port: 25565
      - from:
          - namespaceSelector:
              matchLabels:
                kubernetes.io/metadata.name: route-manager
        ports:
          - port: 8080
  ```

  Add the metrics port (`--metrics-binding`) for your Prometheus if you use it.

### Token

A token adds a second layer: clients that can reach the port still need it. Every request except `/healthz`
and the OpenAPI document then has to send it:

```sh
curl -H "Authorization: Bearer $TOKEN" localhost:8080/api/v1/routes
```

- `--api-token-file` reads the token from a file, for example a mounted Kubernetes Secret, and picks up a
  changed file without a restart. If the file cannot be read, requests are rejected (`503`,
  `token_unavailable`) instead of being let through.
- `--api-token` sets it directly. Command line flags are visible in process lists and pod specs, so prefer
  the file or the environment variable `API_TOKEN` from a Secret.

Over plain HTTP the token is not encrypted: anyone who can read the traffic between the client and Obsidian
can read it too. It protects against clients that can reach the port, not against ones that can watch the
network.

The token also applies to the mc-router endpoints, and mc-router clients do not send one. When you use
them, leave the token unset and rely on restricting network access.

## Routes

A route sends players who connect with a hostname to a backend:

```json
{
  "hostname": "srv1.example.com",
  "backend": "mc-srv1.minecraft.svc.cluster.local:25565",
  "wake": {
    "hold": "25s",
    "motd": "Sleeping, join to wake it up",
    "message": "The server is starting, join again in a moment"
  },
  "source": "api",
  "status": { "applied": true, "connections": 3, "players": 2 }
}
```

- `hostname` is matched case-insensitively; a trailing dot is ignored.
- `backend` is `host[:port]`: an IP address or a fully qualified DNS name. The port defaults to 25565.
- `sleep` and `wake` are the route's options, described in [Sleep and wake](sleep.md). Both are optional;
  responses show them with their defaults filled in.
- `source` is read-only: the name of the [provider](providers.md) the route comes from, `api` for routes from
  the flags and the API.
- `status` is read-only:
  - `applied` is `true` once HAProxy routes new connections to this backend. The response to a change
    usually still shows `false`: Obsidian answers before HAProxy has picked the change up, which takes
    milliseconds;
  - `connections` is the number of connections through the route right now, server list pings included. It
    is `null` if HAProxy could not be asked;
  - `players` is the number of players online through the route: logins and transfers that reached the
    server. It is `null` if HAProxy could not be asked.

### List routes

```sh
curl localhost:8080/api/v1/routes
```

Returns `{"routes": [...]}`, sorted by hostname.

### Get a route

```sh
curl localhost:8080/api/v1/routes/srv1.example.com
```

Returns the route, or `404`.

### Create or replace a route

```sh
curl -X PUT localhost:8080/api/v1/routes/srv1.example.com -d '{"backend": "10.0.0.5:25565"}'
```

Returns the route with `201` if it was created, or `200` if it replaced an existing one. The
body can include `sleep` and `wake`; a route set without them has neither. Invalid options answer `400` with
the code `invalid_options`.

### Remove a route

```sh
curl -X DELETE localhost:8080/api/v1/routes/srv1.example.com
```

Returns `204`, or `404` if there is no such route. A route from another provider can't be removed here and
answers `409`.

### Replace all routes

```sh
curl -X PUT localhost:8080/api/v1/routes -d '{"routes": [
  {"hostname": "srv1.example.com", "backend": "10.0.0.5:25565"},
  {"hostname": "srv2.example.com", "backend": "10.0.0.6:25565"}
]}'
```

Sets the complete list of routes in one step: routes not in the request are removed. This suits tools that
know the full set of routes, such as an operator. Only the `api` provider's routes are replaced; routes from
other providers stay. The request is checked as a whole: if any route is
invalid, nothing changes. `{"routes": []}` removes all routes. Returns the new list.

## Default route

The default route receives players whose hostname has no route. Without one, those connections are closed.

```sh
curl localhost:8080/api/v1/default-route                                     # get (404 if none)
curl -X PUT localhost:8080/api/v1/default-route -d '{"backend": "10.0.0.7"}'  # set
curl -X DELETE localhost:8080/api/v1/default-route                           # remove
```

It has the same `source` and `status` as a route, and takes `sleep` and `wake` the same way. `connections`
and `players` count everyone who reached it, whatever hostname they used.

## Webhooks

Webhooks send events about connections and route changes to an HTTP receiver. See [Webhooks](webhooks.md) for
the events, payloads and delivery.

```sh
curl localhost:8080/api/v1/webhooks                                   # list
curl localhost:8080/api/v1/webhooks/stats                             # get one (404 if none)
curl -X PUT localhost:8080/api/v1/webhooks/stats -d '{"url": "https://hooks.example.com/minecraft"}'
curl -X DELETE localhost:8080/api/v1/webhooks/stats                   # remove
curl -X PUT localhost:8080/api/v1/webhooks -d '{"webhooks": [...]}'   # replace all
```

`PUT /api/v1/webhooks/{id}` returns the webhook with its defaults filled in, with `201` if it was created and
`200` if it replaced one. `PUT /api/v1/webhooks` replaces all webhooks in one step and is checked as a whole,
like the bulk replace of routes. Invalid webhooks are rejected with `invalid_webhook`.

`GET` returns webhooks including their header values, which may contain secrets: another reason to restrict
access to the API. It lists the webhooks of all providers; removing one from another provider answers `409`.

## Routes from providers

With several [providers](providers.md), reads show their merged result: every route, the default route and every
webhook, each with the `source` it comes from. When providers claim the same hostname, the one listed first in
the providers config wins, and reads show that one.

Changes through the API, including the mc-router compatible endpoints, go to the `api` provider:

- A `PUT` sets the `api` provider's entry. If `api` is listed before another provider, it overrides that
  provider's entry for the same hostname; if it is listed after, the other provider's entry stays in use.
- A `DELETE` of an entry that only another provider has answers `409` with the code `managed_by_provider`.
- Without the `api` provider in the providers config, the API is read-only: every change answers `405` with
  the code `read_only`.

## Errors

Errors are JSON with a machine-readable code:

```json
{ "error": { "code": "invalid_backend", "message": "invalid backend \"mc:0\": port must be 1-65535" } }
```

| Code | Status | Meaning |
|---|---|---|
| `invalid_request` | 400 | The body is not valid JSON, or a required field is missing |
| `invalid_hostname` | 400 | The hostname is not a valid DNS name |
| `invalid_backend` | 400 | The backend is not a valid `host[:port]` |
| `invalid_options` | 400 | `sleep` or `wake` is invalid, for example a hold above 60s |
| `duplicate_hostname` | 400 | A list contains the same hostname twice |
| `hostname_mismatch` | 400 | The hostname in the body differs from the one in the path |
| `invalid_webhook` | 400 | A webhook is invalid: id, URL, format, events, headers or timeout |
| `id_mismatch` | 400 | The webhook id in the body differs from the one in the path |
| `not_found` | 404 | The route or endpoint does not exist |
| `read_only` | 405 | The providers config has no `api` provider, so the API can't change anything |
| `managed_by_provider` | 409 | The entry comes from another provider and has to be changed there |
| `unauthorized` | 401 | The bearer token is missing or wrong |
| `token_unavailable` | 503 | Obsidian cannot read its token file; no request is allowed until it can |

## Metrics

`GET /metrics` serves Prometheus metrics: per route, about the route table and webhooks, and HAProxy's. See
[Metrics](metrics.md). It needs the token like the other endpoints.

## Health

`GET /healthz` returns `200` when Obsidian is ready to route players, and `503` while it is starting.

## Compatibility with mc-router

The endpoints below, their request and response bodies, and the command line flags match
[mc-router](https://github.com/itzg/mc-router), so tools that manage mc-router can manage Obsidian. They are
on by default; `--mc-router-api=false` turns them off.

| Endpoint | Body | Response |
|---|---|---|
| `GET /routes` | | `{"<hostname>": {"backend": "...", "scalingTarget": ""}}` |
| `POST /routes` | `{"serverAddress": "...", "backend": "..."}` | `201` |
| `DELETE /routes/{serverAddress}` | | `200`, or `404` |
| `GET /defaultRoute` | | `{"backend": "..."}` |
| `POST /defaultRoute` | `{"backend": "..."}` (empty removes it) | `200` |

Errors on these endpoints are plain text, as with mc-router. `scalingTarget` is always empty.

Not supported yet: automatic scaling of backends (`scalingTarget`, `--auto-scale-*`), webhooks, Kubernetes and
Docker service discovery, and wildcard routes.
