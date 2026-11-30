//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kobblestoneio/obsidian/internal/config"
)

// serveServer is a fake Minecraft server on ln: it answers every connection's first data with
// "<name>|", which is enough for Obsidian's status-ping probes, and then keeps it open, like a player
// connection.
func serveServer(t *testing.T, ln net.Listener, name string) {
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				buf := make([]byte, 512)
				if _, err := c.Read(buf); err != nil {
					return
				}
				fmt.Fprintf(c, "%s|", name)
				_, _ = io.Copy(io.Discard, c)
			}()
		}
	}()
}

func startServer(t *testing.T, name string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serveServer(t, ln, name)
	return ln.Addr().String()
}

// readPacket reads one Minecraft packet: id and payload.
func readPacket(t *testing.T, r *bufio.Reader) (int, []byte) {
	t.Helper()
	length, err := binary.ReadUvarint(r)
	if err != nil {
		t.Fatalf("reading packet length: %v", err)
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(r, body); err != nil {
		t.Fatalf("reading packet: %v", err)
	}
	id, n := binary.Uvarint(body)
	return int(id), body[n:]
}

// mcString decodes a VarInt-prefixed string.
func mcString(t *testing.T, b []byte) string {
	t.Helper()
	n, k := binary.Uvarint(b)
	if k <= 0 || int(n) > len(b)-k {
		t.Fatalf("bad string %x", b)
	}
	return string(b[k : k+int(n)])
}

func (r *router) put(t *testing.T, path, body string) {
	t.Helper()
	code, b := r.request(t, "PUT", path, body)
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("PUT %s = %d %s", path, code, b)
	}
}

func TestWakeHoldsLoginUntilServerAnswers(t *testing.T) {
	rec := startReceiver(t)
	addr := closedPort(t)
	r := startRouter(t, &config.Config{IdleTimeout: 30 * time.Second})
	r.put(t, "/api/v1/webhooks/wake", `{"url": "`+rec.url+`", "events": ["route.wake", "connection.opened"]}`)
	r.put(t, "/api/v1/routes/srv1.example.com", `{"backend": "`+addr+`", "wake": {"hold": "15s"}}`)
	time.Sleep(500 * time.Millisecond) // webhook and wake config reach HAProxy

	c, err := net.Dial("tcp", r.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	start := time.Now()
	if _, err := c.Write(append(handshakeVersion("srv1.example.com", 767, 2), loginStart("Steve", 767)...)); err != nil {
		t.Fatal(err)
	}
	wake := rec.wait(t, "route.wake", func(b map[string]any) bool { return is(b, "event", "route.wake") })
	if !is(wake.body, "player.name", "Steve", "route.hostname", "srv1.example.com", "connection.intent", "login") {
		t.Errorf("route.wake payload = %s", wake.raw)
	}

	// The server comes up a few seconds later; the held player then reaches it.
	time.Sleep(3 * time.Second)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	serveServer(t, ln, "srv1")
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	got := make([]byte, 5)
	if _, err := io.ReadFull(c, got); err != nil || string(got) != "srv1|" {
		t.Fatalf("held login got %q, %v", got, err)
	}
	if held := time.Since(start); held < 3*time.Second {
		t.Errorf("login was not held: answered after %s", held)
	}
	opened := rec.wait(t, "connection.opened", func(b map[string]any) bool { return is(b, "event", "connection.opened") })
	if field(opened.body, "connection", "id") != field(wake.body, "connection", "id") {
		t.Errorf("route.wake and connection.opened have different connection ids:\n%s\n%s", wake.raw, opened.raw)
	}

	// With the player online, more players are routed without probing.
	if reply := r.connect(t, handshake("srv1.example.com", 25565, 2)); !strings.HasPrefix(reply, "srv1|") {
		t.Errorf("second login got %q", reply)
	}
	if n := rec.count(func(b map[string]any) bool { return is(b, "event", "route.wake") }); n != 1 {
		t.Errorf("%d route.wake events, want 1", n)
	}
}

func TestWakeDisconnectsAfterHold(t *testing.T) {
	rec := startReceiver(t)
	r := startRouter(t, &config.Config{IdleTimeout: 30 * time.Second})
	r.put(t, "/api/v1/webhooks/wake", `{"url": "`+rec.url+`", "events": ["route.wake", "connection.opened", "connection.failed"]}`)
	r.put(t, "/api/v1/routes/srv1.example.com", `{"backend": "`+closedPort(t)+`", "wake": {"hold": "2s", "message": "Starting srv1 ⛏, come back soon"}}`)
	time.Sleep(500 * time.Millisecond)

	c, err := net.Dial("tcp", r.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	start := time.Now()
	if _, err := c.Write(append(handshakeVersion("srv1.example.com", 767, 2), loginStart("Steve", 767)...)); err != nil {
		t.Fatal(err)
	}
	id, payload := readPacket(t, bufio.NewReader(c))
	if id != 0 {
		t.Fatalf("got packet %d, want Login Disconnect (0)", id)
	}
	var reason struct{ Text string }
	if err := json.Unmarshal([]byte(mcString(t, payload)), &reason); err != nil || reason.Text != "Starting srv1 ⛏, come back soon" {
		t.Errorf("disconnect reason %q, %v", mcString(t, payload), err)
	}
	if held := time.Since(start); held < 2*time.Second {
		t.Errorf("disconnected after %s, before the hold time", held)
	}
	rec.wait(t, "route.wake", func(b map[string]any) bool { return is(b, "event", "route.wake") })
	time.Sleep(300 * time.Millisecond)
	if n := rec.count(func(b map[string]any) bool { return !is(b, "event", "route.wake") }); n != 0 {
		t.Errorf("%d connection events for a connection Obsidian answered itself", n)
	}
}

func TestWakeStatusPing(t *testing.T) {
	r := startRouter(t, &config.Config{})
	r.put(t, "/api/v1/routes/srv1.example.com", `{"backend": "`+closedPort(t)+`", "wake": {}}`)
	time.Sleep(500 * time.Millisecond)

	c, err := net.Dial("tcp", r.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	ping := append(handshakeVersion("srv1.example.com", 769, 1), 1, 0) // handshake + status request
	if _, err := c.Write(ping); err != nil {
		t.Fatal(err)
	}
	rd := bufio.NewReader(c)
	id, payload := readPacket(t, rd)
	if id != 0 {
		t.Fatalf("got packet %d, want Status Response (0)", id)
	}
	var status struct {
		Version struct {
			Protocol int
		}
		Description struct{ Text string }
	}
	if err := json.Unmarshal([]byte(mcString(t, payload)), &status); err != nil {
		t.Fatalf("status %q: %v", mcString(t, payload), err)
	}
	if status.Description.Text != "Sleeping, join to wake it up" || status.Version.Protocol != 769 {
		t.Errorf("status = %+v", status)
	}
	// Ping (id 1) with a payload; the answer is the same packet.
	pingPkt := []byte{9, 1, 1, 2, 3, 4, 5, 6, 7, 8}
	if _, err := c.Write(pingPkt); err != nil {
		t.Fatal(err)
	}
	id, payload = readPacket(t, rd)
	if id != 1 || !bytes.Equal(payload, pingPkt[2:]) {
		t.Errorf("pong = %d %x", id, payload)
	}
}

func TestSleepSendsIdle(t *testing.T) {
	rec := startReceiver(t)
	server := startServer(t, "srv1")
	r := startRouter(t, &config.Config{IdleTimeout: 30 * time.Second})
	r.put(t, "/api/v1/webhooks/idle", `{"url": "`+rec.url+`", "events": ["route.idle"]}`)

	// A player is online from the start: no route.idle while they play.
	r.put(t, "/api/v1/default-route", `{"backend": "`+server+`", "sleep": {"after": "1s"}}`)
	r.eventuallyDefaultApplied(t)
	leave := r.join(t, "anything.example.com", "Steve", 767)
	deadline := time.Now().Add(5 * time.Second)
	for {
		code, body := r.request(t, "GET", "/api/v1/default-route", "")
		var d struct {
			Status struct{ Players *int }
		}
		_ = json.Unmarshal(body, &d)
		if code == http.StatusOK && d.Status.Players != nil && *d.Status.Players == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("players never became 1: %d %s", code, body)
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(7 * time.Second) // more than one check interval
	if n := rec.count(func(map[string]any) bool { return true }); n != 0 {
		t.Fatalf("%d webhooks while a player was online", n)
	}

	leave()
	start := time.Now()
	var idle received
	for {
		if rec.count(func(b map[string]any) bool { return is(b, "event", "route.idle") }) > 0 {
			idle = rec.wait(t, "route.idle", func(b map[string]any) bool { return is(b, "event", "route.idle") })
			break
		}
		if time.Since(start) > 12*time.Second {
			t.Fatal("no route.idle after the player left")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !is(idle.body, "route.default", true, "route.backend", server) || field(idle.body, "idle_ms") == nil {
		t.Errorf("route.idle payload = %s", idle.raw)
	}
}

// eventuallyDefaultApplied waits until HAProxy routes to the default route.
func (r *router) eventuallyDefaultApplied(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, body := r.request(t, "GET", "/api/v1/default-route", "")
		var d struct{ Status struct{ Applied bool } }
		if json.Unmarshal(body, &d) == nil && d.Status.Applied {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("default route not applied: %s", body)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestWakeStatusRepeatsServerVersion: while the server is down, the server list shows the version the
// server reported when it was last seen up, so clients that auto-detect the version (sending protocol -1)
// can still log in and wake it.
func TestWakeStatusRepeatsServerVersion(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	status := `{"version":{"name":"Paper 1.21.4","protocol":769},"players":{"max":20,"online":0},"description":{"text":"up"}}`
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				buf := make([]byte, 512)
				if _, err := c.Read(buf); err != nil {
					return
				}
				body := append(varint(0), varint(len(status))...)
				body = append(body, status...)
				_, _ = c.Write(append(varint(len(body)), body...))
			}()
		}
	}()
	r := startRouter(t, &config.Config{})
	r.put(t, "/api/v1/routes/srv1.example.com", `{"backend": "`+ln.Addr().String()+`", "wake": {}}`)
	time.Sleep(500 * time.Millisecond)

	ping := func() (string, int) {
		c, err := net.Dial("tcp", r.addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := c.Write(append(handshakeVersion("srv1.example.com", -1, 1), 1, 0)); err != nil {
			t.Fatal(err)
		}
		_, payload := readPacket(t, bufio.NewReader(c))
		var s struct {
			Version struct {
				Name     string
				Protocol int
			}
		}
		if err := json.Unmarshal([]byte(mcString(t, payload)), &s); err != nil {
			t.Fatalf("status %q: %v", mcString(t, payload), err)
		}
		return s.Version.Name, s.Version.Protocol
	}
	// Up: the server answers (and the probe before it records its version).
	if name, _ := ping(); name != "Paper 1.21.4" {
		t.Fatalf("server up: version %q", name)
	}
	ln.Close()
	time.Sleep(5500 * time.Millisecond) // the probe result expires
	if name, protocol := ping(); name != "Paper 1.21.4" || protocol != 769 {
		t.Errorf("server down: version %q %d, want the server's", name, protocol)
	}
}

// TestOfflineMOTD: while a route's server is not up (down, or starting after a wake), the server list shows the
// route's offline MOTD, else the instance's, with or without the wake option. Logins to routes without the wake
// option are routed as usual.
func TestOfflineMOTD(t *testing.T) {
	up := startServer(t, "srv4")
	r := startRouter(t, &config.Config{IdleTimeout: 30 * time.Second, OfflineMOTD: "Everything is asleep"})
	r.put(t, "/api/v1/routes/srv1.example.com", `{"backend": "`+closedPort(t)+`", "wake": {"hold": "1s"}, "offline_motd": "srv1 is down"}`)
	r.put(t, "/api/v1/routes/srv2.example.com", `{"backend": "`+closedPort(t)+`", "offline_motd": "srv2: maintenance"}`)
	r.put(t, "/api/v1/routes/srv3.example.com", `{"backend": "`+closedPort(t)+`"}`)
	r.put(t, "/api/v1/routes/srv4.example.com", `{"backend": "`+up+`"}`)
	time.Sleep(500 * time.Millisecond)

	motd := func(host string) string {
		t.Helper()
		c, err := net.Dial("tcp", r.addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := c.Write(append(handshakeVersion(host, 769, 1), 1, 0)); err != nil {
			t.Fatal(err)
		}
		_, payload := readPacket(t, bufio.NewReader(c))
		var s struct{ Description struct{ Text string } }
		if err := json.Unmarshal([]byte(mcString(t, payload)), &s); err != nil {
			t.Fatalf("status %q: %v", mcString(t, payload), err)
		}
		return s.Description.Text
	}
	for host, want := range map[string]string{
		"srv1.example.com": "srv1 is down",         // wake, own text
		"srv2.example.com": "srv2: maintenance",    // no wake, own text
		"srv3.example.com": "Everything is asleep", // no options: --offline-motd
	} {
		if got := motd(host); got != want {
			t.Errorf("%s: offline MOTD = %q, want %q", host, got, want)
		}
	}
	// A server that is up answers its pings itself.
	if reply := r.connect(t, append(handshakeVersion("srv4.example.com", 769, 1), 1, 0)); !strings.HasPrefix(reply, "srv4|") {
		t.Errorf("srv4 (up) answered %q", reply)
	}
	// Without the wake option, a login is not held or answered by Obsidian: the connection just fails, as before.
	if reply := r.connect(t, append(handshakeVersion("srv2.example.com", 769, 2), loginStart("Steve", 769)...)); reply != "" {
		t.Errorf("login to srv2 got %q", reply)
	}
	// After a wake the server is starting, which the list shows the same way.
	r.connect(t, append(handshakeVersion("srv1.example.com", 769, 2), loginStart("Steve", 769)...))
	if got := motd("srv1.example.com"); got != "srv1 is down" {
		t.Errorf("offline MOTD after a wake = %q", got)
	}
}
