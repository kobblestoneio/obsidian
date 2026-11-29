# Webhooks

Webhooks send an HTTP `POST` with a JSON body when something happens: a player connects or disconnects, a
connection fails, or a route changes. HAProxy sends them itself, in the background, so a slow or unreachable
receiver never delays players.

Each webhook has a **format**:

- `obsidian`: Obsidian's own events and payload, described below.
- `mc-router`: the events and payload of [mc-router](https://github.com/itzg/mc-router)'s webhook, for
  receivers written for mc-router.

## Setting up webhooks

Webhooks can be created in four ways, and all of them can be combined.

**With the REST API** ([reference](api.md#webhooks)), while Obsidian runs:

```sh
curl -X PUT localhost:8080/api/v1/webhooks/stats -d '{
  "url": "https://hooks.example.com/minecraft",
  "events": ["connection.opened", "connection.closed"],
  "headers": {"Authorization": "Bearer secret"},
  "logins_only": true
}'
```

**From a file at startup**, with `--webhooks-file`. The file has the same body as `PUT /api/v1/webhooks`:

```json
{
  "webhooks": [
    { "id": "stats", "url": "https://hooks.example.com/minecraft", "logins_only": true }
  ]
}
```

**With mc-router's flags**, which create a webhook with the id `mc-router` in the `mc-router` format:

```sh
obsidian --webhook-url https://hooks.example.com/mc-router --webhook-require-user
```

**From a [provider](providers.md)**: the documents of `file` and `http` providers can contain webhooks next to
routes, in the same format. They are kept up to date like the routes, and survive restarts.

Like routes added through the API, webhooks added through the API are kept in memory: after a restart,
Obsidian starts again from the file, the flags and the providers. When several providers define a webhook with
the same id, the one listed first in the providers config wins.

### Webhook fields

| Field | Default | Description |
|---|---|---|
| `id` | | 1-64 lowercase letters, digits, `-` and `_` |
| `url` | | `http://` or `https://` URL that receives the events |
| `format` | `obsidian` | `obsidian` or `mc-router` |
| `events` | connection events | Events to send; see the lists below |
| `headers` | | Headers added to every request, for example for authentication |
| `timeout` | `10s` | Time a receiver has to answer each request |
| `logins_only` | `false` | Leave out connection events without a player, such as server list pings |

The hostname in the URL must be fully qualified, like backend names (see [DNS](configuration.md#dns)).
`https://` URLs are verified against the system's certificate authorities.

## Obsidian format

| Event | When |
|---|---|
| `connection.opened` | A connection reached its server |
| `connection.failed` | A connection could not reach a server: no route, the backend name could not be resolved, or the server did not accept the connection |
| `connection.closed` | A connection that reached its server ended |
| `route.created`, `route.updated`, `route.deleted` | A route was added, changed or removed |
| `default-route.set`, `default-route.deleted` | The default route was set or removed |
| `route.idle` | A route with the `sleep` option had no players for a while; see [Sleep and wake](sleep.md) |
| `route.wake` | A player joined a route with the `wake` option while its server was down; see [Sleep and wake](sleep.md) |

Without `events`, a webhook receives the three connection events.

A connection event:

```json
{
  "event": "connection.closed",
  "time": "2026-11-27T22:30:12.345678Z",
  "connection": {
    "id": "ad743bc3-8320-49f8-a9bb-a91cfd738991",
    "client": { "ip": "203.0.113.7", "port": 51234 },
    "hostname": "srv1.example.com",
    "intent": "login",
    "protocol": 767
  },
  "player": { "name": "Steve", "uuid": "069a79f4-44e9-4b47-8f5c-927e4e1a5dc3" },
  "route": { "hostname": "srv1.example.com", "default": false, "backend": "mc-srv1.minecraft.svc.cluster.local:25565" },
  "backend": { "ip": "10.43.25.168", "port": 25565 },
  "duration_ms": 3600000
}
```

- `connection.id` is the same for all events of one connection, so `connection.opened` and
  `connection.closed` can be matched.
- `connection.intent` is `login` for players joining, `status` for server list pings, `transfer` for
  transfers between servers, and `legacy-status` for pings from clients older than 1.7.
- `player` is only present for logins. `uuid` is missing when the client sent none (before 1.19.2).
- `route` is the route that matched; for the default route, `default` is `true` and `hostname` is missing.
- `backend` is the address Obsidian connected to, after DNS resolution.
- `duration_ms` is only in `connection.closed`.

`connection.failed` has no `duration_ms` and adds the reason:

```json
"failure": { "reason": "backend-unreachable", "message": "failed to connect to the backend" }
```

| `reason` | Meaning |
|---|---|
| `no-route` | No route for the hostname, and no default route |
| `dns-failure` | The backend name could not be resolved |
| `backend-unreachable` | The server did not accept the connection |

A route event:

```json
{
  "event": "route.created",
  "time": "2026-11-27T22:31:00.000000Z",
  "route": { "hostname": "srv2.example.com", "default": false, "backend": "10.0.0.6:25565" }
}
```

For `route.deleted` and `default-route.deleted`, `backend` is the backend the route had.

`route.idle` and `route.wake` are described with their payloads in [Sleep and wake](sleep.md). They exist only in
the `obsidian` format.

## mc-router format

The events, fields and statuses match mc-router's webhook.

| Event | When |
|---|---|
| `connect` | A connection was routed (`status`: `success`), had no route (`missing-backend`), or could not reach its server (`failed-backend-connection`) |
| `disconnect` | A connection that reached its server ended |
| `route-added`, `route-removed` | A route was added or changed, or removed |
| `default-route-set`, `default-route-removed` | The default route was set or removed |

Without `events`, a webhook receives `connect` and `disconnect`, as with mc-router.

```json
{
  "event": "connect",
  "timestamp": "2026-11-27T22:30:12.345678Z",
  "status": "success",
  "client": { "host": "203.0.113.7", "port": 51234 },
  "server": "srv1.example.com",
  "player": { "name": "Steve", "uuid": "069a79f4-44e9-4b47-8f5c-927e4e1a5dc3" },
  "backend": "mc-srv1.minecraft.svc.cluster.local:25565"
}
```

`error` is added for failed connections. The mc-router flags map to webhook fields:

| Flag | Field | Default |
|---|---|---|
| `--webhook-url` | `url` | |
| `--webhook-headers` | `headers`, as `key=value` pairs separated by commas | |
| `--webhook-require-user` | `logins_only` | `false` |
| `--webhook-timeout` | `timeout` | `30s` |
| `--webhook-events` | `events`, comma-separated | `connect,disconnect` |

## Delivery

- Every event is sent once, without retries. A receiver that is down misses the events of that time.
- Events are sent by four requests at a time. If receivers cannot keep up, up to 10,000 events wait; more
  are dropped and logged.
- A request counts as failed when it times out or the receiver answers with status 400 or higher. Failures
  are logged; the receiver's answer is not used otherwise.
- Events of one connection are sent in order of occurrence, but requests are concurrent, so they can
  arrive out of order. Use `time` (or `timestamp`) to order them.
- Route events are sent for changes made while Obsidian runs, not for the routes it starts with.

## Effect on players

Without webhooks, nothing changes for players. With a webhook that receives connection events, Obsidian
reads the player's name from the login packet, which clients send together with the handshake. With a
webhook that receives `connection.closed` or `disconnect`, HAProxy follows each connection until it ends,
which costs some extra CPU per connection.
