# Architecture

obsidian has two parts: HAProxy, which carries all player traffic, and a Go program (`obsidian`) that manages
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
             │ obsidian (Go): REST API, flags/env, config, HAProxy supervision    │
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

## Routes as HAProxy maps

Routes are not HAProxy backends. They are entries in an HAProxy map (`routes.map`) from hostname to
`ip/<address>/<port>` or `dns/<name>/<port>`. A single server line with the address `0.0.0.0:0` connects to the
destination that the frontend sets from the map entry (`set-dst` / `set-dst-port`).

Because routes are data, not configuration, adding, changing or removing a route never reloads HAProxy. A reload
would leave old worker processes running for as long as players stay connected to them.

### Route updates

obsidian remembers what HAProxy holds (the last state HAProxy confirmed) and on each change sends only the
entries that differ, through the runtime API: `set map` for changed, `add map` for new and `del map` for removed
entries. `add map` is only used for hostnames HAProxy does not have, because it would add a second entry for an
existing one.

If any command fails, HAProxy's state counts as unknown, and the next sync replaces the whole map atomically:
`prepare map` creates a new version, `add map @<version>` fills it, and `commit map` makes it live in one step.
The commit is sent separately, only after every entry was added, so an incomplete version never goes live.

Commands are joined with `;` into lines of up to 8 KB, one connection each. With 10,000 routes, one change takes
about 0.4 ms and a full replace about 90 ms.

obsidian assumes it is the only one changing HAProxy's maps. Changes made directly through the runtime socket
are not detected.

### Map files

The map files in `--run-dir` are written once, when obsidian starts, and HAProxy loads them as its initial
maps, so it routes correctly from the first connection on. They are not updated afterwards: nothing reads them
again, because HAProxy is never reloaded and obsidian exits when HAProxy does. For the current routes, use
`GET /routes` or `show map` on the runtime socket.

## DNS

HAProxy resolves backend names itself, per connection, with `do-resolve` and a `resolvers` section (nameservers
from `/etc/resolv.conf` or `--dns-servers`). Answers are cached for `--dns-hold`, so address changes are picked
up within that time.

`do-resolve` fails as soon as DNS fails. A small Lua cache therefore keeps the last good answer per name and
uses it for up to `--dns-stale` while DNS times out or answers with SERVFAIL or NXDOMAIN. It also remembers a
failure for `--dns-hold`, so during an outage only one connection per hold period waits for the resolver.

`search` domains are not applied, so backend names must be fully qualified.

## Processes and resources

The container runs two processes: `obsidian` and a single HAProxy process.

- **No HAProxy master process.** HAProxy's master-worker mode exists for configuration reloads and for
  supervising workers. obsidian never reloads, and it supervises HAProxy itself: if HAProxy exits, obsidian
  exits too, and the container is restarted.
- **Explicit `maxconn`.** Without it, HAProxy derives its connection limit from the open file limit, which is
  1,048,576 in many containers, and reserves about 65 MB for socket tables up front. obsidian sets it to
  `--max-connections` (10,000 by default).
- **Explicit `nbthread`.** HAProxy's default is one thread per CPU it may run on, which in a container is
  every CPU of the node, because a CPU limit restricts CPU time, not which CPUs are used. obsidian uses the
  container's CPU limit instead, and 1 thread without a limit. Minecraft connections are long-lived and carry
  little traffic, so extra threads cost memory and coordination without helping until one core is busy.

Measured with simulated players (75 packets per second each), compared with mc-router 1.56.5:

| | obsidian | mc-router |
|---|---|---|
| Memory, idle | 10.9 MiB | 7.6 MiB |
| Memory, 200 connections | 16.1 MiB | 22.1 MiB |
| CPU, 20 connections | 92m | 176m |
| CPU, 200 connections | 572m | 1814m |

## Shutdown

On SIGTERM, obsidian soft-stops HAProxy: it stops accepting new connections and lets connected players
continue for up to `--shutdown-timeout`, then exits.
