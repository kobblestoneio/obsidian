package router

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kobblestoneio/obsidian/internal/haproxy"
	"github.com/kobblestoneio/obsidian/internal/routes"
)

type fakeResolver struct {
	mu    sync.Mutex
	hosts map[string][]netip.Addr
}

func (f *fakeResolver) set(host string, addrs ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []netip.Addr
	for _, a := range addrs {
		out = append(out, netip.MustParseAddr(a))
	}
	f.hosts[host] = out
}

func (f *fakeResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a, ok := f.hosts[host]; ok {
		return a, nil
	}
	return nil, errors.New("no such host")
}

type fakeMaps struct {
	mu   sync.Mutex
	maps map[string]map[string]string
	set  chan struct{}
}

func (f *fakeMaps) ReplaceMap(_ context.Context, file string, entries map[string]string) error {
	f.mu.Lock()
	f.maps[filepath.Base(file)] = maps.Clone(entries)
	f.mu.Unlock()
	select {
	case f.set <- struct{}{}:
	default:
	}
	return nil
}

func (f *fakeMaps) get(name string) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.maps[name])
}

func newSyncer(t *testing.T) (*Syncer, *fakeResolver, *fakeMaps) {
	res := &fakeResolver{hosts: map[string][]netip.Addr{}}
	fm := &fakeMaps{maps: map[string]map[string]string{}, set: make(chan struct{}, 16)}
	return &Syncer{
		Table:      routes.NewTable(),
		Files:      haproxy.Files{Dir: t.TempDir()},
		Runtime:    fm,
		Resolver:   res,
		Refresh:    time.Hour,
		RetryDelay: 20 * time.Millisecond,
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	}, res, fm
}

func TestWriteFilesResolvesAndPrefersIPv4(t *testing.T) {
	s, res, _ := newSyncer(t)
	res.set("mc-a", "fd00::1", "10.0.0.1")
	_ = s.Table.Set("a.example", "mc-a:25566")
	_ = s.Table.Set("b.example", "[fd00::2]:25565")
	_ = s.Table.Set("c.example", "unresolvable")
	_ = s.Table.SetDefault("10.0.0.9")

	if err := s.WriteFiles(context.Background()); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(s.Files.RoutesMap())
	if got, want := string(b), "a.example 10.0.0.1/25566\nb.example fd00::2/25565\n"; got != want {
		t.Errorf("routes.map = %q, want %q", got, want)
	}
	b, _ = os.ReadFile(s.Files.DefaultMap())
	if got := string(b); got != "default 10.0.0.9/25565\n" {
		t.Errorf("default.map = %q", got)
	}
}

func TestRunAppliesChangesAndRetriesUnresolved(t *testing.T) {
	s, res, fm := newSyncer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := s.WriteFiles(ctx); err != nil {
		t.Fatal(err)
	}
	go s.Run(ctx)

	_ = s.Table.Set("a.example", "mc-a") // not resolvable yet
	time.Sleep(50 * time.Millisecond)
	if got := fm.get("routes.map"); len(got) != 0 {
		t.Fatalf("unresolved route applied: %v", got)
	}

	res.set("mc-a", "10.1.2.3") // e.g. the Service was created; picked up by the retry
	deadline := time.After(2 * time.Second)
	for fm.get("routes.map")["a.example"] != "10.1.2.3/25565" {
		select {
		case <-fm.set:
		case <-deadline:
			t.Fatalf("route not applied, maps = %v", fm.get("routes.map"))
		}
	}

	// A DNS failure keeps the last known address.
	res.mu.Lock()
	delete(res.hosts, "mc-a")
	res.mu.Unlock()
	_ = s.Table.Set("b.example", "10.0.0.2")
	for fm.get("routes.map")["b.example"] == "" {
		select {
		case <-fm.set:
		case <-deadline:
			t.Fatal("second route not applied")
		}
	}
	if got := fm.get("routes.map")["a.example"]; got != "10.1.2.3/25565" {
		t.Errorf("a.example = %q after DNS failure, want last known address", got)
	}
}
