package router

import (
	"context"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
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

type fakeMaps struct {
	mu   sync.Mutex
	maps map[string]map[string]string
	fail bool
	set  chan struct{}
}

func (f *fakeMaps) ReplaceMap(_ context.Context, file string, entries map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return io.ErrUnexpectedEOF
	}
	f.maps[filepath.Base(file)] = maps.Clone(entries)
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
	if got, want := string(b), "a.example dns/mc-a.ns.svc.cluster.local/25566\nb.example ip/fd00::2/25565\n"; got != want {
		t.Errorf("routes.map = %q, want %q", got, want)
	}
	b, _ = os.ReadFile(s.Files.DefaultMap())
	if got := string(b); got != "default ip/10.0.0.9/25565\n" {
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
