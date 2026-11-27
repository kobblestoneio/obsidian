# obsidian

Minecraft router: HAProxy carries all traffic, a Lua script inspects the handshake, and a Go wrapper manages
HAProxy (config, route maps, REST API, process). Part of `github.com/kobblestoneio/` (see the `kobblestone`
operator, which drives mc-router today and should be able to drive obsidian the same way).

Shell: Windows; Git Bash and PowerShell are available. `gh` may not be installed. HAProxy does not run on
Windows: unit tests run anywhere, end-to-end tests need Linux (`docker build --target e2e .`).

## Layout

- `cmd/obsidian`: entry point. `internal/app` wires everything (also used by the e2e tests in-process).
- `internal/haproxy`: `minecraft.lua` (handshake parser, embedded), `haproxy.cfg.tmpl` (embedded), runtime API
  client (`ReplaceMap` = prepare/add/commit), process supervision.
- `internal/router`: encodes backends as `ip/<addr>/<port>` or `dns/<name>/<port>` and swaps HAProxy's maps
  when the table changes. It does no DNS: HAProxy resolves names per connection (`do-resolve`), with the Lua
  fallback to the last good answer (`minecraft_dns_before/after`).
- `internal/routes`: route table and host/backend validation. Hostnames are restricted to DNS characters, which
  is what keeps them safe inside runtime API commands; keep it that way.
- `internal/api`: REST API, compatible with mc-router's routes endpoints. `internal/config`: flags + env.
- `e2e/`: build tag `e2e`, real HAProxy with fake Minecraft backends.

## Design rules

- Nothing in Go touches player traffic. New data path features go into HAProxy config or Lua.
- HAProxy runs as one process without a master (`-db`, no `-W`), with explicit `maxconn` and `nbthread`
  (`internal/cpulimit`): its defaults size it for the node (file limit, all CPUs), not for the container.
  `e2e/memory_test.go` guards this.
- Route changes must not reload HAProxy (map swaps only). A reload leaves old workers alive for as long as
  players stay connected. Changes to `haproxy.cfg` itself currently need a restart.
- The Lua script must never consume or modify client data; it only peeks and sets `txn.mc_*` variables.
- `do-resolve` ignores the resolvers' `hold nx/timeout/other` settings (those apply to servers only); stale
  answers come from the Lua cache. `e2e/dns_test.go` has a fake DNS server for testing this.
- Flag names follow mc-router where the feature exists there; the Kobblestone operator passes them
  (`Controller/RouterController.cs` in the `kobblestone` repo).
