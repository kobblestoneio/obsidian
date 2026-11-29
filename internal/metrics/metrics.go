// Package metrics serves obsidian's Prometheus metrics: its own (routes, route syncs, webhooks), the
// per-route counters HAProxy keeps in its route table, and HAProxy's exporter.
package metrics

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kobblestoneio/obsidian/internal/haproxy"
	"github.com/kobblestoneio/obsidian/internal/router"
	"github.com/kobblestoneio/obsidian/internal/routes"
	"github.com/kobblestoneio/obsidian/internal/webhooks"
)

// HAProxy is what the metrics need from HAProxy's runtime API.
type HAProxy interface {
	RouteCounters(ctx context.Context) (map[string]haproxy.RouteCounters, error)
	Players(ctx context.Context) (map[string]int, error)
	WebhookStats(ctx context.Context) (map[string]haproxy.WebhookStats, int64, error)
}

// Sources are the parts metrics are read from.
type Sources struct {
	Table    *routes.Table
	Syncer   *router.Syncer
	Webhooks *webhooks.Store
	HAProxy  HAProxy
	// Exporter fetches the output of HAProxy's Prometheus exporter; nil leaves it out.
	Exporter func(ctx context.Context) (io.ReadCloser, error)
}

// Handler serves the metrics in the Prometheus text format.
func Handler(s Sources) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		var b strings.Builder
		s.write(ctx, &b)
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = io.WriteString(w, b.String())
		if s.Exporter != nil {
			if body, err := s.Exporter(ctx); err == nil {
				_, _ = io.Copy(w, body)
				body.Close()
			}
		}
	})
}

func (s Sources) write(ctx context.Context, b *strings.Builder) {
	table, fallback := s.Table.Snapshot()
	hosts := make([]string, 0, len(table))
	for h := range table {
		hosts = append(hosts, h)
	}
	slices.Sort(hosts)

	family(b, "obsidian_routes", "gauge", "Configured routes.")
	sample(b, "obsidian_routes", nil, len(hosts))
	family(b, "obsidian_default_route", "gauge", "1 when a default route is configured.")
	sample(b, "obsidian_default_route", nil, boolValue(fallback != ""))

	stats := s.Syncer.Stats()
	family(b, "obsidian_route_syncs_total", "counter", "Syncs of the route table to HAProxy, by type (changes or full) and result.")
	for _, mode := range []string{"changes", "full"} {
		for _, result := range []string{"success", "error"} {
			sample(b, "obsidian_route_syncs_total", []string{"type", mode, "result", result}, stats.Syncs[[2]string{mode, result}])
		}
	}
	family(b, "obsidian_route_sync_in_sync", "gauge", "1 when HAProxy holds the current route table.")
	sample(b, "obsidian_route_sync_in_sync", nil, boolValue(s.Syncer.InSync()))
	if !stats.LastSuccess.IsZero() {
		family(b, "obsidian_route_sync_last_success_timestamp_seconds", "gauge", "Time HAProxy last confirmed a sync of the route table.")
		sample(b, "obsidian_route_sync_last_success_timestamp_seconds", nil, float64(stats.LastSuccess.UnixMilli())/1000)
	}

	counters, err := s.HAProxy.RouteCounters(ctx)
	family(b, "obsidian_haproxy_up", "gauge", "1 when HAProxy answered on its runtime socket for this scrape.")
	sample(b, "obsidian_haproxy_up", nil, boolValue(err == nil))
	if err == nil {
		writeRoutes(b, hosts, fallback != "", counters)
		if players, err := s.HAProxy.Players(ctx); err == nil {
			family(b, "obsidian_route_players", "gauge", "Players online per route: logins and transfers that reached their server.")
			for _, k := range routeKeys(hosts, fallback != "") {
				sample(b, "obsidian_route_players", []string{"route", k}, players[k])
			}
		}
	}

	hooks := s.Webhooks.List()
	family(b, "obsidian_webhooks", "gauge", "Configured webhooks.")
	sample(b, "obsidian_webhooks", nil, len(hooks))
	if hookStats, queue, err := s.HAProxy.WebhookStats(ctx); err == nil {
		family(b, "obsidian_webhook_queue_length", "gauge", "Webhook requests waiting to be sent.")
		sample(b, "obsidian_webhook_queue_length", nil, queue)
		family(b, "obsidian_webhook_requests_total", "counter", "Webhook requests by webhook and result; error includes timeouts and answers with status 400 or higher.")
		for _, h := range hooks {
			st := hookStats[h.ID]
			sample(b, "obsidian_webhook_requests_total", []string{"webhook", h.ID, "result", "success"}, st.Succeeded)
			sample(b, "obsidian_webhook_requests_total", []string{"webhook", h.ID, "result", "error"}, st.Failed)
		}
		family(b, "obsidian_webhook_dropped_events_total", "counter", "Webhook events not sent because the queue was full.")
		for _, h := range hooks {
			sample(b, "obsidian_webhook_dropped_events_total", []string{"webhook", h.ID}, hookStats[h.ID].Dropped)
		}
	}
}

// writeRoutes writes the per-route counters of HAProxy's route table. Routes are labelled with their
// hostname, the default route with "@default". Counters start again when a route has had no connection for a
// day (its table entry expires).
func writeRoutes(b *strings.Builder, hosts []string, hasDefault bool, counters map[string]haproxy.RouteCounters) {
	keys := routeKeys(hosts, hasDefault)
	type metric struct {
		name, kind, help string
		value            func(haproxy.RouteCounters) int64
	}
	for _, m := range []metric{
		{"obsidian_route_connections", "gauge", "Open connections per route.", func(c haproxy.RouteCounters) int64 { return c.Current }},
		{"obsidian_route_connections_total", "counter", "Connections per route.", func(c haproxy.RouteCounters) int64 { return c.Connections }},
		{"obsidian_route_logins_total", "counter", "Login connections (players joining) per route.", func(c haproxy.RouteCounters) int64 { return c.Logins }},
		{"obsidian_route_status_pings_total", "counter", "Server list pings per route.", func(c haproxy.RouteCounters) int64 { return c.StatusPings }},
		{"obsidian_route_transfers_total", "counter", "Transfers from other servers per route.", func(c haproxy.RouteCounters) int64 { return c.Transfers }},
		{"obsidian_route_received_bytes_total", "counter", "Bytes received from players per route.", func(c haproxy.RouteCounters) int64 { return c.BytesReceived }},
		{"obsidian_route_sent_bytes_total", "counter", "Bytes sent to players per route.", func(c haproxy.RouteCounters) int64 { return c.BytesSent }},
	} {
		family(b, m.name, m.kind, m.help)
		for _, k := range keys {
			sample(b, m.name, []string{"route", k}, m.value(counters[k]))
		}
	}
	family(b, "obsidian_unrouted_connections_total", "counter", "Minecraft connections without a route (and no default route).")
	sample(b, "obsidian_unrouted_connections_total", nil, counters[haproxy.NoRouteKey].Connections)
}

func routeKeys(hosts []string, hasDefault bool) []string {
	keys := slices.Clone(hosts)
	if hasDefault {
		keys = append(keys, haproxy.DefaultRouteKey)
	}
	return keys
}

func family(b *strings.Builder, name, kind, help string) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
}

// sample writes one sample; labels are name/value pairs.
func sample(b *strings.Builder, name string, labels []string, value any) {
	b.WriteString(name)
	if len(labels) > 0 {
		b.WriteByte('{')
		for i := 0; i+1 < len(labels); i += 2 {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(b, "%s=\"%s\"", labels[i], escapeLabel(labels[i+1]))
		}
		b.WriteByte('}')
	}
	if f, ok := value.(float64); ok {
		fmt.Fprintf(b, " %s\n", strconv.FormatFloat(f, 'f', -1, 64))
		return
	}
	fmt.Fprintf(b, " %v\n", value)
}

func escapeLabel(v string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
}

func boolValue(v bool) int {
	if v {
		return 1
	}
	return 0
}
