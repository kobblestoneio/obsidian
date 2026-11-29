# Architecture

Obsidian has two parts: HAProxy, which carries all player traffic, and a Go program (`obsidian`) that manages
HAProxy. The Go program never touches player traffic.

```
             ┌──────────────────────────── HAProxy ───────────────────────────────┐
 client ───► │ frontend minecraft                                                 │ ───► backend server
             │  1. PROXY header (optional), allow/deny, rate limit                │
             │  2. lua.minecraft_handshake: peek the handshake, set txn.mc_host   │
             │  3. txn.mc_host ─map_str(routes.map)─► "dns/mc.ns.svc.../25565"    │
             │  4. do-resolve (cached), Lua fallback to the last good answer      │
             │  5. set-dst / set-dst-port, server 0.0.0.0:0 connects there        │
             └──────────────────────────────▲─────────────────────────────────────┘
                                            │ runtime API: set/add/del map entries
             ┌──────────────────────────────┴─────────────────────────────────────┐
             │ obsidian (Go): providers, REST API, config, HAProxy supervision    │
             └────────────────────────────────────────────────────────────────────┘
```

## Handshake inspection

A Lua action ([`internal/haproxy/minecraft.lua`](../internal/haproxy/minecraft.lua)) reads the first packet of
every connection, the Minecraft handshake, and takes the hostname from it. It only peeks at the buffered bytes,
so the backend receives the stream unchanged.

- Handshakes split over several TCP segments are handled: the action waits for more data, up to
  `--handshake-timeout`.
- The hostname is normalized: lowercase, without a trailing dot and without Forge/FML markers (`\0FML\0`).
- Pre-1.7 server list pings (`0xFE`) carry no hostname and go to the default route.
- Anything that is not a Minecraft handshake is rejected as soon as that is clear (the packet id after the
  length must be `0x00`), without waiting for the timeout.

## Providers

Routes, the default route and webhooks come from [providers](providers.md)
([`internal/providers`](../internal/providers)): the flags and REST API (`api`), files, URLs, Kubernetes,
Docker and Kobblestone `Route`s. Each provider reports its complete state whenever its source changes. An aggregator keeps the last state
of every provider, merges them in the configured order (the first provider claiming a hostname wins) and writes
the result into the route table and webhook store. Everything after that works the same no matter where a route
came from: the route table is synced to HAProxy as described below.

The REST API writes into a separate table, the `api` provider's, and reads the merged one.

Providers only talk to their sources, never to HAProxy. The Kubernetes and Docker providers use the Kubernetes
API (list, then watch) and the Docker Engine API (list containers, follow events) directly over HTTP, without
client libraries.

## Routes as HAProxy maps

Routes are not HAProxy backends. They are entries in an HAProxy map (`routes.map`) from hostname to
`ip/<address>/<port>` or `dns/<name>/<port>`. A single server line with the address `0.0.0.0:0` connects to the
destination that the frontend sets from the map entry (`set-dst` / `set-dst-port`).

Because routes are data, not configuration, adding, changing or removing a route never reloads HAProxy. A reload
would leave old worker processes running for as long as players stay connected to them.

### Route updates

Obsidian remembers what HAProxy holds (the last state HAProxy confirmed) and on each change sends only the
entries that differ, through the runtime API: `set map` for changed, `add map` for new and `del map` for removed
entries. `add map` is only used for hostnames HAProxy does not have, because it would add a second entry for an
existing one.

If any command fails, HAProxy's state counts as unknown, and the next sync replaces the whole map atomically:
`prepare map` creates a new version, `add map @<version>` fills it, and `commit map` makes it live in one step.
The commit is sent separately, only after every entry was added, so an incomplete version never goes live.

Commands are joined with `;` into lines of up to 8 KB, one connection each, so a change costs a few commands
regardless of how many routes there are.

Obsidian assumes it is the only one changing HAProxy's maps. Changes made directly through the runtime socket
are not detected.

### Map files

The map files in `--run-dir` are written once, when Obsidian starts, and HAProxy loads them as its initial
maps, so it routes correctly from the first connection on. They are not updated afterwards: nothing reads them
again, because HAProxy is never reloaded and Obsidian exits when HAProxy does. For the current routes, use
`GET /routes` or `show map` on the runtime socket.

## DNS

HAProxy resolves backend names itself, per connection, with `do-resolve` and a `resolvers` section (nameservers
from `/etc/resolv.conf` or `--dns-servers`). Answers are cached for `--dns-hold`, so address changes are picked
up within that time.

`do-resolve` fails as soon as DNS fails. A small Lua cache therefore keeps the last good answer per name and
uses it for up to `--dns-stale` while DNS times out or answers with SERVFAIL or NXDOMAIN. It also remembers a
failure for `--dns-hold`, so during an outage only one connection per hold period waits for the resolver.

`search` domains are not applied, so backend names must be fully qualified.

## Webhooks

Webhooks are sent by HAProxy, not by the Go program
([`internal/haproxy/webhooks.lua`](../internal/haproxy/webhooks.lua)):

- A Lua filter on the frontend follows each connection. The response channel starts when the backend
  connection is established (`connection.opened`), and a connection that got no destination or never reached
  its backend is a `connection.failed`. To see the end of a connection (`connection.closed`), the filter keeps
  analysing the response channel until it closes; it does that only while a webhook wants close events.
- The handshake action reads the player from the Login Start packet that follows a login handshake, while a
  webhook wants connection events.
- Route changes happen in the Go program, which passes them to Lua with a command on the runtime socket
  (`obsidian event ...`).
- `route.idle` comes from the Go program too (see [Sleep and wake](#sleep-and-wake)); `route.wake` from
  `sleep.lua`.
- Events go into a queue. Background tasks take them out and send them with HAProxy's HTTP client, so a
  connection never waits for a receiver.
- The Go program writes the webhook configuration to a file in `--run-dir` and asks Lua to read it again
  (`obsidian webhooks reload`) when webhooks change.

## Sleep and wake

The route options `sleep` and `wake` ([Sleep and wake](sleep.md)) are split between the two parts like
everything else: the Go program decides when a route is idle, and HAProxy handles the players.

**Sleep.** A second stick table, `players`, counts the logins and transfers that go on to their server
(`track-sc2` in the backend, keyed by route like the frontend's table). Every 5 seconds the Go program reads it
(`show table players`) and keeps a timer per route with the `sleep` option. The timer starts once the backend
answers a server list ping from the Go program, and starts over after each `route.idle`, which goes to Lua as
`obsidian event route idle ...` like route changes.

**Wake.** The routes with the `wake` option are a Lua table in `--run-dir`, written by the Go program and read
again with `obsidian wake reload` ([`internal/haproxy/sleep.lua`](../internal/haproxy/sleep.lua)):

1. In the frontend, `minecraft_wake_check` marks connections of such routes. They go on to the backend even
   when their backend name did not resolve, because a stopped server may have no address.
2. In the backend, `minecraft_wake` runs for marked connections without a player online through the route
   (`table_conn_cur(players)`). It checks the server with a server list ping over `core.tcp()`. If the server
   answers, the connection goes on as usual.
3. Otherwise it sets `txn.mc_sleep` for pings, or queues `route.wake` and waits for logins. It sleeps and
   checks the server again every second, and while it waits, the client's data stays in the buffer
   untouched. When the server answers in time, the connection goes on and reaches it as if it had never
   waited.
4. `use-service lua.minecraft_sleeping` answers connections with `txn.mc_sleep` in place of the server: a
   status response and pong for pings, with the version the last successful probe read from the server, and a
   Login Disconnect for logins. This is the only Lua code that reads
   the client's packets, because these connections never reach a server.

The wait happens in the backend because `tcp-request inspect-delay` limits how long `tcp-request content`
actions may yield, and the frontend's delay is the handshake timeout. The backend has its own delay, long
enough for the longest hold. HAProxy's client timeout (`--idle-timeout`) runs during the wait as well and can't
be changed in `tcp-request` rules, so holds are capped just below it. Connections through `core.tcp()` are
retried three times by HAProxy, with a turnaround of the connect timeout, so the probe uses a connect timeout
of 250 ms: a stopped server costs about a second per check.

## Processes and resources

The container runs two processes: `obsidian` and a single HAProxy process.

- **No HAProxy master process.** HAProxy's master-worker mode exists for configuration reloads and for
  supervising workers. Obsidian never reloads, and it supervises HAProxy itself: if HAProxy exits, Obsidian
  exits too, and the container is restarted.
- **Explicit `maxconn`.** Without it, HAProxy derives its connection limit from the open file limit, which is
  1,048,576 in many containers, and reserves memory for that many sockets up front. Obsidian sets it to
  `--max-connections` (10,000 by default).
- **Explicit `nbthread`.** HAProxy's default is one thread per CPU it may run on, which in a container is
  every CPU of the node, because a CPU limit restricts CPU time, not which CPUs are used. Obsidian uses the
  container's CPU limit instead, and 1 thread without a limit. Minecraft connections are long-lived and carry
  little traffic, so extra threads cost memory and coordination without helping until one core is busy.

## Shutdown

On SIGTERM, Obsidian soft-stops HAProxy: it stops accepting new connections and lets connected players
continue for up to `--shutdown-timeout`, then exits.
