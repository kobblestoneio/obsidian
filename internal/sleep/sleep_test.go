package sleep

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/kobblestoneio/obsidian/internal/routes"
)

type fakeIdle struct {
	now     time.Time
	players map[string]int
	up      map[string]bool
	sent    []string
	fail    error
}

func (f *fakeIdle) watcher(t *routes.Table) *Watcher {
	return &Watcher{
		Table:   t,
		Players: func(context.Context) (map[string]int, error) { return f.players, f.fail },
		Ping:    func(_ context.Context, backend, _ string) bool { return f.up[backend] },
		Idle: func(_ context.Context, key, _ string, _ time.Duration) error {
			f.sent = append(f.sent, key)
			return nil
		},
		Now: func() time.Time { return f.now },
	}
}

func sleepAfter(d time.Duration) routes.Options {
	return routes.Options{Sleep: &routes.Sleep{After: routes.Duration(d)}}
}

func TestWatcherWaitsForServerThenPlayers(t *testing.T) {
	table := routes.NewTable()
	if err := table.SetDefaultRoute("10.0.0.5:25565", sleepAfter(time.Minute)); err != nil {
		t.Fatal(err)
	}
	f := &fakeIdle{now: time.Unix(1000, 0), players: map[string]int{}, up: map[string]bool{}}
	w := f.watcher(table)
	ctx := context.Background()
	step := func(d time.Duration) {
		f.now = f.now.Add(d)
		w.Tick(ctx)
	}

	// The server is still starting: no timer yet, however long it takes.
	step(0)
	step(10 * time.Minute)
	if len(f.sent) != 0 {
		t.Fatalf("idle while the server was down: %v", f.sent)
	}
	f.up["10.0.0.5:25565"] = true
	step(time.Second) // timer starts
	step(30 * time.Second)
	f.players["@default"] = 1 // a player joins: timer restarts
	step(20 * time.Second)
	f.players["@default"] = 0
	step(59 * time.Second)
	if len(f.sent) != 0 {
		t.Fatalf("idle too early: %v", f.sent)
	}
	step(time.Second)
	if len(f.sent) != 1 || f.sent[0] != "@default" {
		t.Fatalf("sent %v, want one @default", f.sent)
	}

	// The receiver stopped the server: nothing more until it answers again.
	f.up["10.0.0.5:25565"] = false
	step(5 * time.Minute)
	if len(f.sent) != 1 {
		t.Fatalf("idle sent again for a stopped server: %v", f.sent)
	}
	// It was started again (or never stopped): a new full period.
	f.up["10.0.0.5:25565"] = true
	step(time.Second)
	step(59 * time.Second)
	if len(f.sent) != 1 {
		t.Fatalf("idle too early after the server came back: %v", f.sent)
	}
	step(time.Second)
	if len(f.sent) != 2 {
		t.Fatalf("sent %v, want a second idle", f.sent)
	}
}

func TestWatcherIgnoresUnknownCountsAndOtherRoutes(t *testing.T) {
	table := routes.NewTable()
	_ = table.SetRoute("srv1.example.com", "10.0.0.5", sleepAfter(time.Second))
	_ = table.Set("srv2.example.com", "10.0.0.6")
	f := &fakeIdle{now: time.Unix(1000, 0), players: map[string]int{}, up: map[string]bool{"10.0.0.5:25565": true, "10.0.0.6:25565": true}}
	w := f.watcher(table)
	w.Tick(context.Background())
	f.fail = errors.New("haproxy down")
	f.now = f.now.Add(time.Hour)
	w.Tick(context.Background())
	if len(f.sent) != 0 {
		t.Fatalf("idle without player counts: %v", f.sent)
	}
	f.fail = nil
	w.Tick(context.Background())
	if strings.Join(f.sent, ",") != "srv1.example.com" {
		t.Fatalf("sent %v, want only srv1.example.com", f.sent)
	}
	// Removing the option forgets the route.
	_ = table.Set("srv1.example.com", "10.0.0.5")
	w.Tick(context.Background())
	if len(w.states) != 0 {
		t.Errorf("states = %v", w.states)
	}
}

func TestRenderWakeLua(t *testing.T) {
	table := routes.NewTable()
	_ = table.SetRoute("srv1.example.com", "10.0.0.5", routes.Options{Wake: &routes.Wake{Message: "Back soon"}, OfflineMOTD: `Zzz "quoted" \ ⛏`})
	_ = table.SetRoute("srv2.example.com", "10.0.0.6", routes.Options{Wake: &routes.Wake{Hold: routes.Duration(50 * time.Second)}})
	_ = table.SetRoute("srv3.example.com", "10.0.0.7", routes.Options{OfflineMOTD: "Maintenance"})
	_ = table.SetRoute("srv4.example.com", "10.0.0.8", sleepAfter(time.Minute))
	_ = table.SetDefaultRoute("10.0.0.9", routes.Options{Wake: &routes.Wake{}})

	check := func(got string, want, absent []string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(got, w) {
				t.Errorf("missing %s in\n%s", w, got)
			}
		}
		for _, a := range absent {
			if strings.Contains(got, a) {
				t.Errorf("unexpected %s in\n%s", a, got)
			}
		}
	}

	// Without --offline-motd: wake routes fall back to the built-in text, plain routes are left out.
	check(string(RenderWakeLua(table, WakeDefaults{MaxHold: 30 * time.Second})), []string{
		`["@default"] = { wake = true, hold = 25000, offline_motd = "Sleeping, join to wake it up", message = "The server is starting, join again in a moment" },`,
		`["srv1.example.com"] = { wake = true, hold = 25000, offline_motd = "Zzz \"quoted\" \\ \226\155\143", message = "Back soon" },`,
		`["srv2.example.com"] = { wake = true, hold = 30000,`, // capped
		`["srv3.example.com"] = { wake = false, offline_motd = "Maintenance" },`,
	}, []string{"srv4"})

	// With it: every route without its own text uses it, plain routes included.
	check(string(RenderWakeLua(table, WakeDefaults{OfflineMOTD: "Down for now"})), []string{
		`["@default"] = { wake = true, hold = 25000, offline_motd = "Down for now",`,
		`["srv1.example.com"] = { wake = true, hold = 25000, offline_motd = "Zzz`,
		`["srv3.example.com"] = { wake = false, offline_motd = "Maintenance" },`,
		`["srv4.example.com"] = { wake = false, offline_motd = "Down for now" },`,
	}, nil)
}

func TestPing(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan []byte, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		buf := make([]byte, 256)
		n, _ := c.Read(buf)
		got <- buf[:n]
		_, _ = c.Write([]byte{1})
	}()
	if !Ping(context.Background(), ln.Addr().String(), "srv1.example.com", true, time.Second) {
		t.Fatal("ping failed")
	}
	b := <-got
	if !strings.HasPrefix(string(b), string(proxyLocal)) || !strings.Contains(string(b), "srv1.example.com") || !strings.HasSuffix(string(b), "\x01\x00") {
		t.Errorf("sent %q", b)
	}

	closed, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := closed.Addr().String()
	closed.Close()
	if Ping(context.Background(), addr, "x", false, time.Second) {
		t.Error("ping to a closed port succeeded")
	}
}
