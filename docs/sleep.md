# Sleep and wake

A server that nobody plays on can be stopped, and started again when a player wants to join. Obsidian does not
stop or start servers itself, because that depends on where they run. Instead it tells you when to, with
[webhooks](webhooks.md), and takes care of the players in the meantime. Two route options do this:

- **`sleep`**: when a route has had no player for a while, Obsidian sends a `route.idle` event. The receiver
  stops the server.
- **`wake`**: when a player joins a route whose server is down, Obsidian sends a `route.wake` event and keeps
  the player waiting until the server answers. The receiver starts the server.

The two options are independent and can be set on different Obsidian instances. Obsidian has to see every
player of a server to tell that it is idle, but only the connection a player makes to tell that its server is
down. A setup with several entry points, such as Kobblestone's, uses each option where it fits:

```
 players ─► Obsidian router (wake) ─┬─► Obsidian sidecar (sleep) ─► srv1
            several replicas        └─► Obsidian sidecar (sleep) ─► srv2
                    │                             │
                    └── route.wake ─► receiver ◄── route.idle
                                     (starts and stops servers)
```

A single Obsidian in front of a few servers can use both options on the same routes.

## Setting the options

Both options belong to a route, or to the default route, so they come from wherever the route comes from: the
[REST API](api.md), a [file or URL](providers.md#file), or the keys of the [Kubernetes and Docker
providers](providers.md#annotations). A route's options come from the provider whose route wins, together
with the backend.

```json
{
  "routes": {
    "srv1.example.com": {"backend": "10.0.0.5:25565", "wake": {}, "offline_motd": "srv1 is asleep"},
    "srv2.example.com": {"backend": "10.0.0.6:25565", "sleep": {"after": "15m"}, "wake": {}}
  },
  "default": {"backend": "localhost:25566", "sleep": {"after": "10m"}},
  "webhooks": [
    {"id": "power", "url": "https://hooks.example.com/power", "events": ["route.idle", "route.wake"]}
  ]
}
```

| Option | Default | Description |
|---|---|---|
| `sleep.after` | (required) | Time without players before `route.idle` is sent; 1s to 720h |
| `wake.hold` | `25s` | How long a joining player waits for the server; at most 60s |
| `wake.message` | `The server is starting, join again in a moment` | Disconnect message when the server did not come up in time |
| `offline_motd` | `--offline-motd` | Shown in the server list while the server is not up; see [Offline MOTD](#offline-motd) |

`"wake": {}` enables wake with its defaults. The texts are plain text of at most 256 characters, emoji included.
The REST API shows only the texts a route sets itself.

The webhooks only receive these events when they list them in `events`; the default events are the connection
events.

## Sleep

Obsidian counts the players online through each route with the `sleep` option: login and transfer connections
that reached their server. Server list pings don't count, so a server list refreshing in the background
doesn't keep a server awake. Every 5 seconds Obsidian checks the counts; once a route has had no player for
`sleep.after`, it sends:

```json
{
  "event": "route.idle",
  "time": "2026-11-29T10:15:00.000000Z",
  "route": { "default": true, "backend": "localhost:25566" },
  "idle_ms": 600000
}
```

- The time only starts once the server answers a server list ping. A server that takes minutes to start is not
  reported idle before the player who woke it could join.
- After `route.idle`, Obsidian waits for the server to answer again before it starts over. A server that was
  stopped is not reported again and again. One that keeps running, because the receiver decided against
  stopping it, is reported again after another `sleep.after`.
- The counts are per Obsidian instance: only players who connect through this instance count. Use `sleep` on
  an instance that every player of the server goes through, such as a single router or a sidecar in front of
  the server, not on one of several router replicas.

## Wake

For a route with the `wake` option, a connection that finds no player online through the route first checks
whether the server is up. It sends a server list ping to the backend, and reuses the answer for 5 seconds.
When players are online, the server is up and nothing is checked.

When the server doesn't answer:

- **Server list pings** are answered by Obsidian with the offline MOTD, while the server is down and while
  it starts. The player count is 0/0. The version is the one the server reported when Obsidian last saw it
  up, so clients and bots that detect the server's version from the server list can still join. Before
  Obsidian has seen the server up, it repeats the client's own version.
- **Players joining** cause a `route.wake` event and wait. Obsidian checks the server every second, and once
  it answers, the player is routed as usual and joins as if nothing happened. If `wake.hold` runs out first,
  the player is disconnected with `wake.message` and can join again.

```json
{
  "event": "route.wake",
  "time": "2026-11-29T10:20:00.000000Z",
  "connection": {
    "id": "5f0c3e7e-1d4b-4f53-9d0a-3c9a3b1b8e21",
    "client": { "ip": "203.0.113.10", "port": 51234 },
    "hostname": "srv1.example.com",
    "intent": "login",
    "protocol": 767
  },
  "player": { "name": "Steve", "uuid": "069a79f4-44e9-4b47-8f5c-927e4e1a5dc3" },
  "route": { "hostname": "srv1.example.com", "default": false, "backend": "10.0.0.5:25565" },
  "backend": { "ip": "10.0.0.5", "port": 25565 }
}
```

- `route.wake` is sent at most every 10 seconds per route, however many players join. Every router instance
  sends its own events, so receivers must not mind duplicates.
- The connection keeps its `connection.id` when it is routed after waiting, so `route.wake` and
  `connection.opened` can be matched.
- Connections Obsidian answers itself send no connection events: they never reach a server.

### Limits

- Minecraft clients give up on a login after about 30 seconds, so `wake.hold` is at most 60 seconds and
  25 seconds by default. Most servers take longer to start; their players join again after the message.
- A connection also ends when it is idle for `--idle-timeout`, waiting included. Holds are cut to just below
  it.
- To check the server, its address must resolve while it is down. A Kubernetes Service with a cluster IP does;
  a headless Service without endpoints and a stopped Docker container don't, and then players are disconnected
  with `wake.message` right away.
- Pre-1.7 server list pings carry no hostname and are routed as usual.
- With `--use-proxy-protocol`, the checks send a PROXY header with the `LOCAL` command.

## Offline MOTD

The offline MOTD is what the server list shows while a route's server is not up, whether it is stopped,
crashed, or still starting. It works with or without the `wake` option:

```json
{
  "routes": {
    "srv2.example.com": {"backend": "10.0.0.6:25565", "offline_motd": "srv2: back after maintenance"}
  }
}
```

A route's own `offline_motd` comes first, then `--offline-motd` for every route. Without either, only routes
with the `wake` option show one (`Sleeping, join to wake it up`), and other routes pass server list pings on to
their server as before.

For a route with an offline MOTD but without `wake`, server list pings work as described under
[Wake](#wake): Obsidian checks the server when no player is online, and answers the ping itself when the
server doesn't answer, with the server's last known version and 0/0 players. Players joining are routed as
usual: they are not held, no `route.wake` is sent, and their connection fails while the server is down.

Setting `--offline-motd` makes Obsidian check the server for server list pings of every route, which costs one
extra connection to the server per route and 5 seconds while server lists are open and nobody plays.

## Writing a receiver

A receiver gets `route.idle` and `route.wake` as HTTP `POST`s and stops or starts the server of the route. It
identifies the server by `route.hostname` (or `route.default`) and `route.backend`. Delivery is the same as for
all webhooks: one attempt per event, so a receiver that is down misses events. A missed `route.wake` is sent
again when the next player tries to join; a missed `route.idle` after another `sleep.after`.
