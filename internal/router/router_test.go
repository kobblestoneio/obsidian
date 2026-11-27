package router

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kobblestoneio/obsidian/internal/haproxy"
	"github.com/kobblestoneio/obsidian/internal/routes"
)

func TestEncode(t *testing.T) {
	for in, want := range map[string]string{
		"10.0.0.1:25565":                       "ip/10.0.0.1/25565",
		"[fd00::1]:25566":                      "ip/fd00::1/25566",
		"[::ffff:10.0.0.1]:25565":              "ip/10.0.0.1/25565",
		"mc.minecraft.svc.cluster.local:25565": "dns/mc.minecraft.svc.cluster.local/25565",
	} {
		if got := Encode(in); got != want {
			t.Errorf("Encode(%q) = %q, want %q", in, got, want)
		}
	}
}

// fakeMaps behaves like HAProxy's maps, including "add map" creating a duplicate for an existing key
// (counted in dups), so tests can check what HAProxy would end up holding.
type fakeMaps struct {
	mu       sync.Mutex
	maps     map[string]map[string]string
	fail     bool
	replaces int
	updates  []haproxy.MapChanges
	dups     int
	set      chan struct{}
}

func (f *fakeMaps) ReplaceMap(_ context.Context, file string, entries map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return io.ErrUnexpectedEOF
	}
	f.replaces++
	f.maps[filepath.Base(file)] = maps.Clone(entries)
	f.notify()
	return nil
}

func (f *fakeMaps) UpdateMap(_ context.Context, file string, c haproxy.MapChanges) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.maps[filepath.Base(file)]
	if m == nil {
		m = map[string]string{}
		f.maps[filepath.Base(file)] = m
	}
	// A failing update applies part of the changes, like a batch that breaks off.
	for _, k := range c.Delete {
		delete(m, k)
		if f.fail {
			return io.ErrUnexpectedEOF
		}
	}
	if f.fail {
		return io.ErrUnexpectedEOF
	}
	for k, v := range c.Set {
		m[k] = v
	}
	for k, v := range c.Add {
		if _, ok := m[k]; ok {
			f.dups++
		}
		m[k] = v
	}
	f.updates = append(f.updates, c)
	f.notify()
	return nil
}

func (f *fakeMaps) notify() {
	select {
	case f.set <- struct{}{}:
	default:
	}
}

func (f *fakeMaps) get(name string) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.maps[name])
}

func newSyncer(t *testing.T) (*Syncer, *fakeMaps) {
	fm := &fakeMaps{maps: map[string]map[string]string{}, set: make(chan struct{}, 16)}
	return &Syncer{
		Table:      routes.NewTable(),
		Files:      haproxy.Files{Dir: t.TempDir()},
		Runtime:    fm,
		RetryDelay: 20 * time.Millisecond,
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	}, fm
}

func TestWriteFiles(t *testing.T) {
	s, _ := newSyncer(t)
	_ = s.Table.Set("a.example", "mc-a.ns.svc.cluster.local:25566")
	_ = s.Table.Set("b.example", "[fd00::2]:25565")
	_ = s.Table.SetDefault("10.0.0.9")
	if err := s.WriteFiles(); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(s.Files.RoutesMap())
	if got, want := mapEntries(b), "a.example dns/mc-a.ns.svc.cluster.local/25566\nb.example ip/fd00::2/25565\n"; got != want {
		t.Errorf("routes.map = %q, want %q", got, want)
	}
	b, _ = os.ReadFile(s.Files.DefaultMap())
	if got := mapEntries(b); got != "default ip/10.0.0.9/25565\n" {
		t.Errorf("default.map = %q", got)
	}
}

func TestRunRetriesFailedUpdates(t *testing.T) {
	s, fm := newSyncer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := s.WriteFiles(); err != nil {
		t.Fatal(err)
	}
	fm.fail = true // HAProxy not reachable yet
	go s.Run(ctx)
	_ = s.Table.Set("a.example", "mc-a:25565")
	time.Sleep(50 * time.Millisecond)

	fm.mu.Lock()
	fm.fail = false
	fm.mu.Unlock()
	deadline := time.After(2 * time.Second)
	for fm.get("routes.map")["a.example"] != "dns/mc-a/25565" {
		select {
		case <-fm.set:
		case <-deadline:
			t.Fatalf("route not applied after HAProxy came back, maps = %v", fm.get("routes.map"))
		}
	}
}

// waitFor waits until cond holds for the fake maps (called with the lock held).
func waitFor(t *testing.T, fm *fakeMaps, cond func() bool) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		fm.mu.Lock()
		ok := cond()
		fm.mu.Unlock()
		if ok {
			return
		}
		select {
		case <-fm.set:
		case <-time.After(10 * time.Millisecond):
		case <-deadline:
			t.Fatalf("condition not reached, maps = %v", fm.maps)
		}
	}
}

func TestRunSendsOnlyChanges(t *testing.T) {
	s, fm := newSyncer(t)
	for i := range 100 {
		_ = s.Table.Set(fmt.Sprintf("s%d.example", i), fmt.Sprintf("mc-%d", i))
	}
	if err := s.WriteFiles(); err != nil { // HAProxy starts with these files
		t.Fatal(err)
	}
	table, _ := s.Table.Snapshot()
	fm.maps["routes.map"] = map[string]string{}
	for h, b := range table {
		fm.maps["routes.map"][h] = Encode(b)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)

	_ = s.Table.Set("s1.example", "other")   // changed
	_ = s.Table.Set("new.example", "mc-new") // added
	s.Table.Delete("s2.example")             // removed
	_ = s.Table.SetDefault("lobby")          // default added
	waitFor(t, fm, func() bool {
		r := fm.maps["routes.map"]
		return r["new.example"] != "" && r["s1.example"] == "dns/other/25565" && r["s2.example"] == "" &&
			fm.maps["default.map"][DefaultKey] != ""
	})

	fm.mu.Lock()
	defer fm.mu.Unlock()
	if fm.replaces != 0 {
		t.Errorf("%d full replaces, want none while the state is known", fm.replaces)
	}
	// The files keep the startup state: changes only go through the runtime API.
	if b, _ := os.ReadFile(s.Files.RoutesMap()); !strings.Contains(string(b), "s2.example") || strings.Contains(string(b), "new.example") {
		t.Errorf("routes.map was rewritten after startup:\n%s", b)
	}
	sent := 0
	for _, u := range fm.updates {
		sent += len(u.Add) + len(u.Set) + len(u.Delete)
	}
	if sent > 4 {
		t.Errorf("%d entries sent for 4 changes", sent)
	}
	if fm.dups != 0 || len(fm.maps["routes.map"]) != 100 {
		t.Errorf("duplicates = %d, routes = %d, want 0 and 100", fm.dups, len(fm.maps["routes.map"]))
	}
}

func TestRunFallsBackToFullReplaceAfterFailedUpdate(t *testing.T) {
	s, fm := newSyncer(t)
	_ = s.Table.Set("a.example", "mc-a")
	_ = s.Table.Set("b.example", "mc-b")
	if err := s.WriteFiles(); err != nil {
		t.Fatal(err)
	}
	fm.maps["routes.map"] = map[string]string{"a.example": "dns/mc-a/25565", "b.example": "dns/mc-b/25565"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fm.fail = true // the update breaks off after deleting a.example
	go s.Run(ctx)
	s.Table.Delete("a.example")
	_ = s.Table.Set("c.example", "mc-c")
	time.Sleep(50 * time.Millisecond)
	fm.mu.Lock()
	fm.fail = false
	fm.mu.Unlock()

	want := map[string]string{"b.example": "dns/mc-b/25565", "c.example": "dns/mc-c/25565"}
	waitFor(t, fm, func() bool { return maps.Equal(fm.maps["routes.map"], want) })
	fm.mu.Lock()
	defer fm.mu.Unlock()
	if fm.replaces == 0 {
		t.Error("no full replace after a failed update")
	}
	if fm.dups != 0 {
		t.Errorf("%d duplicate entries", fm.dups)
	}
}

// mapEntries returns the entry lines of a map file, without comments.
func mapEntries(b []byte) string {
	var out strings.Builder
	for _, line := range strings.SplitAfter(string(b), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			out.WriteString(line)
		}
	}
	return out.String()
}
