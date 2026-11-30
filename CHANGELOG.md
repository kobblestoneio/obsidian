# Changelog

## v0.3.0-alpha2

A second pre-release of sleep and wake. Image: `ghcr.io/kobblestoneio/obsidian:0.3.0-alpha2` (amd64 and arm64).
It is not tagged `latest`.

- **Offline MOTD, per route and for the whole instance, with or without wake:** the route option
  `offline_motd` is shown in the server list while the route's server is not up (down, or still starting after
  a wake). Routes without their own use the new flag `--offline-motd`; without either, only routes with the
  `wake` option show one. Logins to routes without `wake` are routed as before. The key of the `kubernetes`
  and `docker` providers is `offline-motd`.
- Breaking for v0.3.0-alpha1 configurations: `wake.motd` and the key `wake-motd` are gone (use `offline_motd`
  and `offline-motd`), and `wake.message` is only the disconnect message, no longer the server list text after
  a wake. The REST API no longer fills in the texts a route leaves out.

## v0.3.0-alpha1

A pre-release to try sleep and wake. Image: `ghcr.io/kobblestoneio/obsidian:0.3.0-alpha1` (amd64 and arm64). It is
not tagged `latest`.

- **Sleep and wake:** two route options for stopping idle servers and starting them again, through webhooks.
  See [Sleep and wake](docs/sleep.md).
  - `sleep.after`: Obsidian counts the players online per route and sends `route.idle` when a route had none
    for that long. The time starts once the server answers a server list ping.
  - `wake`: a player joining a route whose server is down causes `route.wake` and waits until the server
    answers (`hold`, 25s by default, at most 60s), then joins as usual. Otherwise the player is disconnected
    with `message`. Server list pings are answered with `motd` while the server is down.
- Routes and the default route can have options wherever they come from: objects with `backend`, `sleep` and
  `wake` in provider documents and the REST API; the keys `sleep-after`, `wake`, `wake-hold`, `wake-motd` and
  `wake-message` for the `kubernetes` and `docker` providers; `status.wake` of Kobblestone Routes. Plain
  backend strings stay valid.
- REST API: route statuses show `players`, the players online through the route; invalid options answer
  `400` (`invalid_options`). Metrics: `obsidian_route_players`.
- Webhooks of the `mc-router` format stay unchanged; `route.idle` and `route.wake` exist only in the
  `obsidian` format.

## v0.2.0

Image: `ghcr.io/kobblestoneio/obsidian:0.2.0` (amd64 and arm64). Pre-released as `v0.2.0-alpha1`.

- **Providers:** routes, the default route and webhooks can come from configured sources next to or instead of
  the REST API. `--providers-config` names a JSON file that lists them; their order is their priority. Types:
  `api` (the flags and the REST API, as before), `file`, `http`, `kubernetes` (annotated Services), `docker`
  (labeled containers) and `kobblestone` (the Routes of a Kobblestone Router). Every type except `api` can be
  configured several times. See [providers](docs/providers.md).
- The `kubernetes` and `docker` providers read keys for an instance name,
  `<instance>.obsidian.kobblestone.io/{hostnames,port,default}`, so several Obsidian deployments can watch the
  same resources.
- A provider that can't read its source keeps its last good state. `/healthz` reports not ready until every
  provider has read its source once.
- REST API: routes, the default route and webhooks show their `source`. Removing an entry that comes from
  another provider answers `409` (`managed_by_provider`). Without the `api` provider, the API is read-only and
  changes answer `405` (`read_only`).
- Without `--providers-config`, Obsidian behaves as in v0.1.0.

## v0.1.0

The first release. Image: `ghcr.io/kobblestoneio/obsidian:0.1.0` (amd64 and arm64), based on HAProxy 3.2.

- Hostname routing for Java Edition 1.7 and newer, including server list pings and Forge/FML clients, with an
  optional default route for unknown hostnames.
- Route changes through a REST API (`/api/v1`, with an OpenAPI document at `/api/v1/openapi.yaml`), applied to
  HAProxy at runtime without reloads or dropped connections. Route status shows whether HAProxy holds a route and
  how many players are connected through it.
- mc-router compatibility: mc-router's command line flags, REST API (`/routes`, `/defaultRoute`) and webhook
  payloads, so tools that manage mc-router can manage Obsidian.
- Optional bearer token for the REST API, from a file that is reread when it changes.
- PROXY protocol v1/v2 from clients (with a list of trusted proxies) and v2 to backends, client allow and deny
  lists, and a connection rate limit.
- Backends as IP addresses or DNS names, resolved per connection, with the last known address used while DNS fails.
- Webhooks for player connects and disconnects and route changes, in Obsidian's own format or mc-router's, sent by
  HAProxy in the background.
- Prometheus metrics at `/metrics` on the API port: per route (players online, logins, pings, traffic), route syncs,
  webhooks, and HAProxy's own metrics.
- Graceful shutdown: on SIGTERM, connected players get `--shutdown-timeout` (30s) before they are disconnected.
- `obsidian --version`.
