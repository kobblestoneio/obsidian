# Metrics

Obsidian serves Prometheus metrics at `/metrics` on the [REST API](api.md) address (`--api-binding`). The
response contains Obsidian's own metrics, described below, followed by the metrics of
[HAProxy's Prometheus exporter](https://github.com/haproxy/haproxy/tree/master/addons/promex) (`haproxy_*`:
process, frontends, backend, DNS resolvers).

```yaml
scrape_configs:
  - job_name: obsidian
    static_configs:
      - targets: ["obsidian.example.svc.cluster.local:8080"]
    # With --api-token or --api-token-file:
    # authorization:
    #   credentials_file: /etc/prometheus/obsidian-token
```

`--metrics-binding` additionally exposes HAProxy's exporter alone on its own address, without Obsidian's
metrics and without authentication.

## Routes

Counted by HAProxy per route. `route` is the route's hostname, or `@default` for the default route.

| Metric | Type | Description |
|---|---|---|
| `obsidian_route_connections` | gauge | Open connections |
| `obsidian_route_players` | gauge | Players online: logins and transfers that reached their server |
| `obsidian_route_connections_total` | counter | Connections |
| `obsidian_route_logins_total` | counter | Logins (players joining) |
| `obsidian_route_status_pings_total` | counter | Server list pings |
| `obsidian_route_transfers_total` | counter | Transfers from other servers |
| `obsidian_route_received_bytes_total` | counter | Bytes received from players |
| `obsidian_route_sent_bytes_total` | counter | Bytes sent to players |
| `obsidian_unrouted_connections_total` | counter | Minecraft connections without a route, while there is no default route |

Every configured route is listed, with zeros before its first connection. The counters of a route start
from zero again when it has had no connection for a day, and after a restart.

## Route table

| Metric | Type | Description |
|---|---|---|
| `obsidian_routes` | gauge | Configured routes |
| `obsidian_default_route` | gauge | `1` when a default route is configured |
| `obsidian_route_sync_in_sync` | gauge | `1` when HAProxy holds the current routes |
| `obsidian_route_syncs_total{type, result}` | counter | Updates of HAProxy's routes; `type` is `changes` or `full`, `result` is `success` or `error` |
| `obsidian_route_sync_last_success_timestamp_seconds` | gauge | Time of the last successful update (missing before the first one) |
| `obsidian_haproxy_up` | gauge | `1` when HAProxy answered for this scrape; without it, the route metrics are missing |

## Webhooks

| Metric | Type | Description |
|---|---|---|
| `obsidian_webhooks` | gauge | Configured webhooks |
| `obsidian_webhook_requests_total{webhook, result}` | counter | Requests per webhook; `result` is `success` or `error` (timeouts, failed connections, status 400 and higher) |
| `obsidian_webhook_dropped_events_total{webhook}` | counter | Events not sent because too many were waiting |
| `obsidian_webhook_queue_length` | gauge | Requests waiting to be sent |

## Example queries

```promql
# Players online per server
sum by (route) (obsidian_route_players)

# Logins per hour
sum by (route) (increase(obsidian_route_logins_total[1h]))

# Webhook error ratio over 15 minutes
sum by (webhook) (rate(obsidian_webhook_requests_total{result="error"}[15m]))
  / sum by (webhook) (rate(obsidian_webhook_requests_total[15m]))
```

`obsidian_route_connections` counts server list pings that are in progress too; they last milliseconds.
