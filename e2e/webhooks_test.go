//go:build e2e

package e2e

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kobblestoneio/obsidian/internal/config"
)

// receiver records webhook requests.
type receiver struct {
	url string
	mu  sync.Mutex
	got []received
}

type received struct {
	header http.Header
	body   map[string]any
	raw    string
}

func startReceiver(t *testing.T) *receiver {
	t.Helper()
	r := &receiver{}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		var body map[string]any
		if err := json.Unmarshal(b, &body); err != nil {
			t.Errorf("webhook body is not JSON: %v: %s", err, b)
		}
		r.mu.Lock()
		r.got = append(r.got, received{header: req.Header.Clone(), body: body, raw: string(b)})
		r.mu.Unlock()
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	r.url = "http://" + ln.Addr().String() + "/hook"
	return r
}

// wait returns the first request matching match, failing after a few seconds.
func (r *receiver) wait(t *testing.T, what string, match func(map[string]any) bool) received {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.mu.Lock()
		for _, g := range r.got {
			if match(g.body) {
				r.mu.Unlock()
				return g
			}
		}
		n := len(r.got)
		r.mu.Unlock()
		if time.Now().After(deadline) {
			r.mu.Lock()
			defer r.mu.Unlock()
			var all []string
			for _, g := range r.got {
				all = append(all, g.raw)
			}
			t.Fatalf("no webhook %s among %d received:\n%s", what, n, strings.Join(all, "\n"))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (r *receiver) count(match func(map[string]any) bool) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, g := range r.got {
		if match(g.body) {
			n++
		}
	}
	return n
}

// field reads a nested field: field(body, "player", "name").
func field(body map[string]any, path ...string) any {
	var v any = body
	for _, p := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[p]
	}
	return v
}

func is(body map[string]any, kv ...any) bool {
	for i := 0; i+1 < len(kv); i += 2 {
		path := strings.Split(kv[i].(string), ".")
		if fmt.Sprint(field(body, path...)) != fmt.Sprint(kv[i+1]) {
			return false
		}
	}
	return true
}

func handshakeVersion(host string, protocol, state int) []byte {
	var body []byte
	body = append(body, varint(0)...)
	body = append(body, varint(protocol)...)
	body = append(body, varint(len(host))...)
	body = append(body, host...)
	body = binary.BigEndian.AppendUint16(body, 25565)
	body = append(body, varint(state)...)
	return append(varint(len(body)), body...)
}

var steveUUID = []byte{0x06, 0x9a, 0x79, 0xf4, 0x44, 0xe9, 0x4b, 0x47, 0x8f, 0x5c, 0x92, 0x7e, 0x4e, 0x1a, 0x5d, 0xc3}

const steveUUIDString = "069a79f4-44e9-4b47-8f5c-927e4e1a5dc3"

// loginStart builds a Login Start packet in the layout of the protocol version.
func loginStart(name string, protocol int) []byte {
	body := append(varint(0), varint(len(name))...)
	body = append(body, name...)
	switch {
	case protocol >= 764:
		body = append(body, steveUUID...)
	case protocol == 760: // 1.19.2: no signature data, optional UUID
		body = append(body, 0, 1)
		body = append(body, steveUUID...)
	}
	return append(varint(len(body)), body...)
}

// join opens a login connection with a player and keeps it open until the returned function is called.
func (r *router) join(t *testing.T, host, player string, protocol int) func() {
	t.Helper()
	c, err := net.Dial("tcp", r.addr)
	if err != nil {
		t.Fatal(err)
	}
	pkt := handshakeVersion(host, protocol, 2)
	if player != "" {
		pkt = append(pkt, loginStart(player, protocol)...)
	}
	if _, err := c.Write(pkt); err != nil {
		t.Fatal(err)
	}
	return func() { c.Close() }
}

func closedPort(t *testing.T) string {
	return fmt.Sprintf("127.0.0.1:%d", freePort(t))
}

func TestMCRouterWebhooks(t *testing.T) {
	rec := startReceiver(t)
	hold := startHoldingBackend(t)
	down := closedPort(t)
	r := startRouter(t, &config.Config{
		Mapping:        map[string]string{"ok.example": hold, "down.example": down},
		WebhookURL:     rec.url,
		WebhookHeaders: map[string]string{"X-Token": "abc"},
		WebhookEvents:  []string{"connect", "disconnect", "route-added", "route-removed", "default-route-set", "default-route-removed"},
		WebhookTimeout: 5 * time.Second,
	})

	leave := r.join(t, "ok.example", "Steve", 767)
	got := rec.wait(t, "connect/success", func(b map[string]any) bool {
		return is(b, "event", "connect", "status", "success", "server", "ok.example", "player.name", "Steve")
	})
	if !is(got.body, "player.uuid", steveUUIDString, "client.host", "127.0.0.1", "backend", hold) {
		t.Errorf("connect payload = %s", got.raw)
	}
	if got.header.Get("X-Token") != "abc" || got.header.Get("Content-Type") != "application/json" {
		t.Errorf("headers = %v", got.header)
	}
	if _, err := time.Parse(time.RFC3339Nano, fmt.Sprint(got.body["timestamp"])); err != nil {
		t.Errorf("timestamp: %v", err)
	}
	leave()
	rec.wait(t, "disconnect", func(b map[string]any) bool {
		return is(b, "event", "disconnect", "status", "success", "server", "ok.example", "player.name", "Steve", "backend", hold)
	})

	// 1.19.2 Login Start (signature flag, optional UUID).
	r.join(t, "ok.example", "Alex", 760)()
	rec.wait(t, "1.19.2 player", func(b map[string]any) bool {
		return is(b, "event", "connect", "player.name", "Alex", "player.uuid", steveUUIDString)
	})

	// A server list ping has no player.
	r.connect(t, handshake("ok.example", 25565, 1))
	rec.wait(t, "ping", func(b map[string]any) bool {
		return is(b, "event", "connect", "status", "success") && b["player"] == nil
	})

	r.join(t, "none.example", "Steve", 767)()
	rec.wait(t, "missing-backend", func(b map[string]any) bool {
		return is(b, "event", "connect", "status", "missing-backend", "server", "none.example", "error", "No backend found")
	})
	r.join(t, "down.example", "Steve", 767)()
	got = rec.wait(t, "failed-backend-connection", func(b map[string]any) bool {
		return is(b, "event", "connect", "status", "failed-backend-connection", "server", "down.example", "backend", down)
	})
	if got.body["error"] == nil {
		t.Errorf("failed connection without error: %s", got.raw)
	}

	// Route events, through the mc-router endpoints.
	r.post(t, "/routes", fmt.Sprintf(`{"serverAddress":"new.example","backend":%q}`, hold))
	rec.wait(t, "route-added", func(b map[string]any) bool {
		return is(b, "event", "route-added", "server", "new.example", "backend", hold)
	})
	r.request(t, "DELETE", "/routes/new.example", "")
	got = rec.wait(t, "route-removed", func(b map[string]any) bool { return is(b, "event", "route-removed", "server", "new.example") })
	if got.body["backend"] != nil {
		t.Errorf("route-removed carries a backend, mc-router sends none: %s", got.raw)
	}
	r.post(t, "/defaultRoute", fmt.Sprintf(`{"backend":%q}`, hold))
	rec.wait(t, "default-route-set", func(b map[string]any) bool { return is(b, "event", "default-route-set", "backend", hold, "server", "") })
	r.post(t, "/defaultRoute", `{"backend":""}`)
	rec.wait(t, "default-route-removed", func(b map[string]any) bool { return is(b, "event", "default-route-removed") })
}

func TestObsidianWebhooks(t *testing.T) {
	rec := startReceiver(t)
	hold := startHoldingBackend(t)
	r := startRouter(t, &config.Config{Mapping: map[string]string{"ok.example": hold}})

	code, body := r.request(t, "PUT", "/api/v1/webhooks/stats", fmt.Sprintf(`{
		"url": %q, "logins_only": true, "headers": {"Authorization": "Bearer xyz", "X-Odd": "q\"uote\\back ü"},
		"events": ["connection.opened", "connection.failed", "connection.closed", "route.created", "default-route.set"]}`, rec.url))
	if code != http.StatusCreated {
		t.Fatalf("PUT webhook = %d %s", code, body)
	}

	// The webhook is applied asynchronously: join until the first event arrives.
	deadline := time.Now().Add(5 * time.Second)
	for rec.count(func(b map[string]any) bool { return is(b, "event", "connection.opened") }) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no connection.opened after adding the webhook")
		}
		r.join(t, "ok.example", "Steve", 767)()
		time.Sleep(100 * time.Millisecond)
	}

	leave := r.join(t, "ok.example", "Notch", 767)
	opened := rec.wait(t, "connection.opened", func(b map[string]any) bool {
		return is(b, "event", "connection.opened", "player.name", "Notch")
	})
	if !is(opened.body, "connection.hostname", "ok.example", "connection.intent", "login", "connection.protocol", 767,
		"connection.client.ip", "127.0.0.1", "route.hostname", "ok.example", "route.default", false, "route.backend", hold,
		"backend.ip", "127.0.0.1", "player.uuid", steveUUIDString) {
		t.Errorf("connection.opened = %s", opened.raw)
	}
	if odd := opened.header.Get("X-Odd"); odd != `q"uote\back ü` {
		t.Errorf("X-Odd header = %q, want it unchanged", odd)
	}
	if opened.header.Get("Authorization") != "Bearer xyz" {
		t.Errorf("headers = %v", opened.header)
	}
	id := fmt.Sprint(field(opened.body, "connection", "id"))
	time.Sleep(300 * time.Millisecond)
	leave()
	closed := rec.wait(t, "connection.closed", func(b map[string]any) bool {
		return is(b, "event", "connection.closed", "connection.id", id)
	})
	if d, _ := closed.body["duration_ms"].(float64); d < 300 {
		t.Errorf("duration_ms = %v, want >= 300: %s", closed.body["duration_ms"], closed.raw)
	}

	// logins_only: no events for server list pings.
	before := rec.count(func(map[string]any) bool { return true })
	r.connect(t, handshake("ok.example", 25565, 1))
	time.Sleep(300 * time.Millisecond)
	if n := rec.count(func(map[string]any) bool { return true }); n != before {
		t.Errorf("%d webhook(s) for a server list ping with logins_only", n-before)
	}

	r.join(t, "none.example", "Steve", 767)()
	failed := rec.wait(t, "connection.failed", func(b map[string]any) bool {
		return is(b, "event", "connection.failed", "failure.reason", "no-route", "connection.hostname", "none.example")
	})
	// No route matched and there is no default route: the event names no route.
	if failed.body["route"] != nil || failed.body["backend"] != nil {
		t.Errorf("no-route failure names a route or backend: %s", failed.raw)
	}

	r.request(t, "PUT", "/api/v1/routes/new.example", fmt.Sprintf(`{"backend":%q}`, hold))
	rec.wait(t, "route.created", func(b map[string]any) bool {
		return is(b, "event", "route.created", "route.hostname", "new.example", "route.backend", hold)
	})
	r.request(t, "PUT", "/api/v1/default-route", fmt.Sprintf(`{"backend":%q}`, hold))
	rec.wait(t, "default-route.set", func(b map[string]any) bool {
		return is(b, "event", "default-route.set", "route.default", true, "route.backend", hold)
	})

	// Removing the webhook stops the events.
	if code, _ := r.request(t, "DELETE", "/api/v1/webhooks/stats", ""); code != http.StatusNoContent {
		t.Errorf("DELETE webhook = %d", code)
	}
	time.Sleep(500 * time.Millisecond)
	before = rec.count(func(map[string]any) bool { return true })
	r.join(t, "ok.example", "Steve", 767)()
	time.Sleep(300 * time.Millisecond)
	if n := rec.count(func(map[string]any) bool { return true }); n != before {
		t.Errorf("%d webhook(s) after deleting the webhook", n-before)
	}
}
