//go:build e2e

// End-to-end tests against a real HAProxy (needs haproxy >= 3.1 with Lua on PATH, Linux).
// Run them in a container: docker build --target e2e .
package e2e

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kobblestoneio/obsidian/internal/app"
	"github.com/kobblestoneio/obsidian/internal/config"
	"github.com/kobblestoneio/obsidian/internal/haproxy"
)

// backend accepts connections, reads what the client sent and answers with its name followed by the
// first bytes it received (so tests can check that the handshake was forwarded untouched).
type backend struct {
	name string
	addr string
}

func startBackend(t *testing.T, name string) *backend {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serveBackend(t, ln, name)
	return &backend{name: name, addr: ln.Addr().String()}
}

func serveBackend(t *testing.T, ln net.Listener, name string) {
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				buf := make([]byte, 512)
				n, _ := c.Read(buf)
				fmt.Fprintf(c, "%s|%x", name, buf[:n])
			}()
		}
	}()
}

func varint(v int) []byte {
	var out []byte
	u := uint32(v)
	for {
		if u&^0x7F == 0 {
			return append(out, byte(u))
		}
		out = append(out, byte(u&0x7F|0x80))
		u >>= 7
	}
}

func handshake(host string, port uint16, state int) []byte {
	var body []byte
	body = append(body, varint(0)...)   // packet id
	body = append(body, varint(767)...) // protocol (1.21)
	body = append(body, varint(len(host))...)
	body = append(body, host...)
	body = binary.BigEndian.AppendUint16(body, port)
	body = append(body, varint(state)...)
	return append(varint(len(body)), body...)
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

type router struct {
	addr   string
	api    string
	runDir string
}

func (r *router) runtime() *haproxy.Runtime {
	return &haproxy.Runtime{Address: haproxy.Files{Dir: r.runDir}.RuntimeSocket()}
}

func startRouter(t *testing.T, cfg *config.Config) *router {
	t.Helper()
	cfg.Port = freePort(t)
	cfg.APIBinding = fmt.Sprintf("127.0.0.1:%d", freePort(t))
	cfg.MCRouterAPI = true // the older tests use the mc-router endpoints
	cfg.RunDir = t.TempDir()
	if cfg.HAProxyBin == "" {
		cfg.HAProxyBin = "haproxy"
	}
	if cfg.Mapping == nil {
		cfg.Mapping = map[string]string{}
	}
	for _, d := range []*time.Duration{&cfg.BackendDialTimeout, &cfg.HandshakeTimeout, &cfg.IdleTimeout} {
		if *d == 0 {
			*d = 2 * time.Second
		}
	}
	cfg.ShutdownTimeout = time.Second
	if cfg.MaxConnections == 0 {
		cfg.MaxConnections = 10000
	}
	if cfg.DNSFamily == "" {
		cfg.DNSFamily = "ipv4"
	}
	if cfg.DNSHold == 0 {
		cfg.DNSHold = 10 * time.Second
	}
	if cfg.DNSStale == 0 {
		cfg.DNSStale = time.Minute
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	go func() { done <- app.Run(ctx, cfg, log) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("router: %v", err)
		}
	})

	r := &router{addr: fmt.Sprintf("127.0.0.1:%d", cfg.Port), api: "http://" + cfg.APIBinding, runDir: cfg.RunDir}
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := http.Get(r.api + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return r
			}
		}
		select {
		case err := <-done:
			t.Fatalf("router exited: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("router did not become ready")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// connect sends the chunks (pausing between them) and returns everything the router sends back.
func (r *router) connect(t *testing.T, chunks ...[]byte) string {
	t.Helper()
	c, err := net.Dial("tcp", r.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	for i, chunk := range chunks {
		if i > 0 {
			time.Sleep(200 * time.Millisecond)
		}
		if _, err := c.Write(chunk); err != nil {
			return ""
		}
	}
	out, _ := io.ReadAll(c)
	return string(out)
}

// backendOf returns the name of the backend that answered, or "" when the router closed the connection.
func backendOf(reply string) string {
	name, _, _ := strings.Cut(reply, "|")
	return name
}

func (r *router) post(t *testing.T, path, body string) {
	t.Helper()
	resp, err := http.Post(r.api+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		t.Fatalf("POST %s: %s", path, resp.Status)
	}
}

// eventually retries until the reply comes from want (map updates are applied asynchronously).
func (r *router) eventually(t *testing.T, want string, data []byte) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := backendOf(r.connect(t, data))
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("got backend %q, want %q", got, want)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestRouting(t *testing.T) {
	a := startBackend(t, "a")
	b := startBackend(t, "b")
	r := startRouter(t, &config.Config{Mapping: map[string]string{
		"a.example": a.addr,
		"b.example": b.addr,
	}})

	hs := handshake("a.example", 25565, 2)
	reply := r.connect(t, append(hs, "login-start"...))
	if backendOf(reply) != "a" {
		t.Fatalf("reply = %q, want backend a", reply)
	}
	// The backend must see the client's bytes unchanged, handshake included.
	if want := fmt.Sprintf("a|%x", append(hs, "login-start"...)); reply != want {
		t.Errorf("forwarded data changed:\n got %s\nwant %s", reply, want)
	}

	cases := []struct {
		name string
		data [][]byte
		want string
	}{
		{"status ping", [][]byte{handshake("b.example", 25565, 1)}, "b"},
		{"case and trailing dot", [][]byte{handshake("B.Example.", 25565, 2)}, "b"},
		{"forge marker", [][]byte{handshake("a.example\x00FML3\x00", 25565, 2)}, "a"},
		{"split handshake", func() [][]byte {
			h := handshake("b.example", 25565, 2)
			return [][]byte{h[:1], h[1:7], h[7:]}
		}(), "b"},
		{"unknown host", [][]byte{handshake("c.example", 25565, 2)}, ""},
		{"not minecraft", [][]byte{[]byte("GET / HTTP/1.1\r\nHost: a.example\r\n\r\n")}, ""},
		{"legacy ping without default", [][]byte{{0xFE, 0x01}}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := backendOf(r.connect(t, tc.data...)); got != tc.want {
				t.Errorf("got backend %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTruncatedHandshakeTimesOut(t *testing.T) {
	a := startBackend(t, "a")
	r := startRouter(t, &config.Config{
		Mapping:          map[string]string{"a.example": a.addr},
		HandshakeTimeout: 500 * time.Millisecond,
	})
	start := time.Now()
	if got := backendOf(r.connect(t, handshake("a.example", 25565, 2)[:5])); got != "" {
		t.Errorf("got backend %q for a truncated handshake", got)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("connection was closed after %v, want about the handshake timeout", d)
	}
}

func TestRuntimeUpdates(t *testing.T) {
	a := startBackend(t, "a")
	b := startBackend(t, "b")
	def := startBackend(t, "default")
	r := startRouter(t, &config.Config{})

	if got := backendOf(r.connect(t, handshake("a.example", 25565, 2))); got != "" {
		t.Fatalf("got backend %q before any route exists", got)
	}

	r.post(t, "/routes", fmt.Sprintf(`{"serverAddress":"a.example","backend":%q}`, a.addr))
	r.eventually(t, "a", handshake("a.example", 25565, 2))

	r.post(t, "/routes", fmt.Sprintf(`{"serverAddress":"a.example","backend":%q}`, b.addr))
	r.eventually(t, "b", handshake("a.example", 25565, 2))

	r.post(t, "/defaultRoute", fmt.Sprintf(`{"backend":%q}`, def.addr))
	r.eventually(t, "default", handshake("unknown.example", 25565, 2))
	r.eventually(t, "default", []byte{0xFE, 0x01})

	req, _ := http.NewRequest(http.MethodDelete, r.api+"/routes/a.example", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE: %v %v", resp, err)
	}
	resp.Body.Close()
	r.eventually(t, "default", handshake("a.example", 25565, 2))

	resp, err = http.Get(r.api + "/routes")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.TrimSpace(string(body)) != "{}" {
		t.Errorf("GET /routes = %s", body)
	}
}

func TestProxyProtocol(t *testing.T) {
	a := startBackend(t, "a")
	r := startRouter(t, &config.Config{
		Mapping:              map[string]string{"a.example": a.addr},
		ReceiveProxyProtocol: true,
		UseProxyProtocol:     true,
		ClientsToDeny:        []string{"203.0.113.9"},
	})

	proxyHeader := func(src string) []byte {
		return []byte(fmt.Sprintf("PROXY TCP4 %s 127.0.0.1 40000 25565\r\n", src))
	}
	reply := r.connect(t, append(proxyHeader("198.51.100.7"), handshake("a.example", 25565, 2)...))
	if backendOf(reply) != "a" {
		t.Fatalf("reply = %q", reply)
	}
	// The backend receives a PROXY v2 header carrying the client address from the v1 header.
	_, hexData, _ := strings.Cut(reply, "|")
	var data []byte
	fmt.Sscanf(hexData, "%x", &data)
	v2sig := []byte("\r\n\r\n\x00\r\nQUIT\n")
	if !bytes.HasPrefix(data, v2sig) || !bytes.Contains(data, []byte{198, 51, 100, 7}) {
		t.Errorf("backend did not receive a PROXY v2 header for 198.51.100.7: %x", data)
	}

	// Allow/deny lists apply to the address from the PROXY header.
	if got := backendOf(r.connect(t, append(proxyHeader("203.0.113.9"), handshake("a.example", 25565, 2)...))); got != "" {
		t.Errorf("denied client reached backend %q", got)
	}
}

func TestNonMinecraftRejectedImmediately(t *testing.T) {
	a := startBackend(t, "a")
	r := startRouter(t, &config.Config{
		Mapping:          map[string]string{"a.example": a.addr},
		Default:          a.addr,
		HandshakeTimeout: 5 * time.Second,
	})
	start := time.Now()
	if got := backendOf(r.connect(t, []byte("GET / HTTP/1.1\r\n"))); got != "" {
		t.Errorf("HTTP request reached backend %q", got)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("rejected after %v, want immediately", d)
	}
}
