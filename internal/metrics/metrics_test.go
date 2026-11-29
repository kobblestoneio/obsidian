package metrics

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/kobblestoneio/obsidian/internal/haproxy"
	"github.com/kobblestoneio/obsidian/internal/router"
	"github.com/kobblestoneio/obsidian/internal/routes"
	"github.com/kobblestoneio/obsidian/internal/webhooks"
)

type fakeHAProxy struct{}

func (fakeHAProxy) RouteCounters(context.Context) (map[string]haproxy.RouteCounters, error) {
	return map[string]haproxy.RouteCounters{
		"a.example":             {Current: 2, Connections: 9, Logins: 4, StatusPings: 5, BytesReceived: 100, BytesSent: 2000},
		haproxy.NoRouteKey:      {Connections: 3},
		haproxy.DefaultRouteKey: {Connections: 1, StatusPings: 1},
	}, nil
}

func (fakeHAProxy) Players(context.Context) (map[string]int, error) {
	return map[string]int{"a.example": 1}, nil
}

func (fakeHAProxy) WebhookStats(context.Context) (map[string]haproxy.WebhookStats, int64, error) {
	return map[string]haproxy.WebhookStats{"stats": {Succeeded: 7, Failed: 1}}, 2, nil
}

var sampleLine = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*(\{[a-zA-Z_][a-zA-Z0-9_]*="(\\.|[^"\\])*"(,[a-zA-Z_][a-zA-Z0-9_]*="(\\.|[^"\\])*")*\})? -?[0-9.e+]+$`)

func TestHandler(t *testing.T) {
	table := routes.NewTable()
	_ = table.Set("a.example", "mc-a")
	_ = table.Set("b.example", "mc-b")
	_ = table.SetDefault("lobby")
	hooks := webhooks.NewStore()
	if _, _, err := hooks.Set(webhooks.Webhook{ID: "stats", URL: "http://x"}); err != nil {
		t.Fatal(err)
	}
	syncer := &router.Syncer{Table: table, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), RetryDelay: time.Second}
	h := Handler(Sources{
		Table: table, Syncer: syncer, Webhooks: hooks, HAProxy: fakeHAProxy{},
		Exporter: func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("# TYPE haproxy_process_nbthread gauge\nhaproxy_process_nbthread 1\n")), nil
		},
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	out := rec.Body.String()

	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if !strings.HasPrefix(line, "#") && !sampleLine.MatchString(line) {
			t.Errorf("invalid sample line: %q", line)
		}
	}
	for _, want := range []string{
		"obsidian_routes 2\n",
		"obsidian_default_route 1\n",
		`obsidian_route_connections{route="a.example"} 2` + "\n",
		`obsidian_route_connections{route="b.example"} 0` + "\n", // no table entry yet
		`obsidian_route_logins_total{route="a.example"} 4` + "\n",
		`obsidian_route_status_pings_total{route="@default"} 1` + "\n",
		`obsidian_route_sent_bytes_total{route="a.example"} 2000` + "\n",
		"obsidian_unrouted_connections_total 3\n",
		"obsidian_haproxy_up 1\n",
		`obsidian_webhook_requests_total{webhook="stats",result="success"} 7` + "\n",
		`obsidian_webhook_requests_total{webhook="stats",result="error"} 1` + "\n",
		"obsidian_webhook_queue_length 2\n",
		`obsidian_route_syncs_total{type="full",result="success"} 0` + "\n",
		"haproxy_process_nbthread 1\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics are missing %q", want)
		}
	}
	if strings.Contains(out, `route="@no-route"`) {
		t.Error("@no-route appears as a route label")
	}
	if rec.Header().Get("Content-Type") != "text/plain; version=0.0.4; charset=utf-8" {
		t.Errorf("content type = %q", rec.Header().Get("Content-Type"))
	}
}

func TestEscapeLabel(t *testing.T) {
	if got := escapeLabel("a\"b\\c\nd"); got != `a\"b\\c\nd` {
		t.Errorf("escapeLabel = %q", got)
	}
}
