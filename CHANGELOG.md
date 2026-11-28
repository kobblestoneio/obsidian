# Changelog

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
