//go:build e2e

package e2e

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kobblestoneio/obsidian/internal/config"
)

// metricValue returns the value of one sample from the metrics text, or -1.
func metricValue(metrics, sample string) float64 {
	for _, line := range strings.Split(metrics, "\n") {
		if v, ok := strings.CutPrefix(line, sample+" "); ok {
			f, err := strconv.ParseFloat(v, 64)
			if err == nil {
				return f
			}
		}
	}
	return -1
}

func TestMetrics(t *testing.T) {
	rec := startReceiver(t)
	hold := startHoldingBackend(t)
	r := startRouter(t, &config.Config{
		Mapping:       map[string]string{"ok.example": hold},
		WebhookURL:    rec.url,
		WebhookEvents: []string{"connect"},
	})

	r.join(t, "ok.example", "Steve", 767)()         // login
	r.connect(t, handshake("ok.example", 25565, 1)) // status ping
	r.join(t, "none.example", "Steve", 767)()       // no route
	rec.wait(t, "missing-backend webhook", func(b map[string]any) bool { return is(b, "status", "missing-backend") })

	var metrics string
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, body := r.request(t, "GET", "/metrics", "")
		metrics = string(body)
		if metricValue(metrics, `obsidian_route_connections_total{route="ok.example"}`) == 2 &&
			metricValue(metrics, `obsidian_webhook_requests_total{webhook="mc-router",result="success"}`) >= 3 {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	for sample, want := range map[string]float64{
		"obsidian_routes":                                                       1,
		"obsidian_haproxy_up":                                                   1,
		"obsidian_route_sync_in_sync":                                           1,
		`obsidian_route_connections_total{route="ok.example"}`:                  2,
		`obsidian_route_logins_total{route="ok.example"}`:                       1,
		`obsidian_route_status_pings_total{route="ok.example"}`:                 1,
		`obsidian_route_transfers_total{route="ok.example"}`:                    0,
		`obsidian_route_connections{route="ok.example"}`:                        0,
		"obsidian_unrouted_connections_total":                                   1,
		"obsidian_webhooks":                                                     1,
		`obsidian_webhook_requests_total{webhook="mc-router",result="success"}`: 3,
		`obsidian_webhook_requests_total{webhook="mc-router",result="error"}`:   0,
		"obsidian_webhook_queue_length":                                         0,
		`haproxy_frontend_connections_total{proxy="minecraft"}`:                 3,
	} {
		if got := metricValue(metrics, sample); got != want {
			t.Errorf("%s = %v, want %v", sample, got, want)
		}
	}
	if got := metricValue(metrics, `obsidian_route_received_bytes_total{route="ok.example"}`); got <= 0 {
		t.Errorf("received bytes = %v, want > 0", got)
	}
	if !strings.Contains(metrics, "# TYPE haproxy_process_nbthread gauge") {
		t.Error("HAProxy exporter output missing")
	}
	if t.Failed() {
		t.Logf("metrics:\n%s", grepObsidian(metrics))
	}
}

func grepObsidian(metrics string) string {
	var out []string
	for _, line := range strings.Split(metrics, "\n") {
		if strings.HasPrefix(line, "obsidian_") {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}
