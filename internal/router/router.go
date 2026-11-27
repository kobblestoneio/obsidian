// Package router keeps HAProxy's route maps in sync with the route table.
package router

import (
	"context"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/kobblestoneio/obsidian/internal/haproxy"
	"github.com/kobblestoneio/obsidian/internal/routes"
)

// DefaultKey is the key of the single entry in the default map.
const DefaultKey = "default"

// MapUpdater changes HAProxy maps at runtime.
type MapUpdater interface {
	// ReplaceMap atomically replaces all entries.
	ReplaceMap(ctx context.Context, mapFile string, entries map[string]string) error
	// UpdateMap applies changes relative to the current entries; on error the state is unknown.
	UpdateMap(ctx context.Context, mapFile string, c haproxy.MapChanges) error
}

// Syncer writes the route table into HAProxy's maps. Backends are not resolved here: HAProxy resolves
// DNS names itself when a client connects (do-resolve), so a map entry is only an encoded backend.
type Syncer struct {
	Table      *routes.Table
	Files      haproxy.Files
	Runtime    MapUpdater
	RetryDelay time.Duration
	Log        *slog.Logger

	// applied is what HAProxy holds; nil when unknown (after a failed update), which makes the next
	// update a full replace. Written by the sync loop, read by Applied.
	mu      sync.Mutex
	applied *state
	stats   SyncStats
}

// SyncStats count the syncs to HAProxy, for metrics.
type SyncStats struct {
	// Syncs per type ("changes" or "full") and result ("success" or "error").
	Syncs map[[2]string]int64
	// LastSuccess is the time HAProxy last confirmed the route table; zero before the first sync.
	LastSuccess time.Time
}

// Stats returns a copy of the sync counters.
func (s *Syncer) Stats() SyncStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return SyncStats{Syncs: maps.Clone(s.stats.Syncs), LastSuccess: s.stats.LastSuccess}
}

func (s *Syncer) record(mode string, err error) {
	result := "success"
	if err != nil {
		result = "error"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stats.Syncs == nil {
		s.stats.Syncs = map[[2]string]int64{}
	}
	s.stats.Syncs[[2]string{mode, result}]++
	if err == nil {
		s.stats.LastSuccess = time.Now()
	}
}

// InSync reports whether HAProxy is known to hold the current route table.
func (s *Syncer) InSync() bool {
	return s.desired().equal(s.getApplied())
}

// Applied returns the encoded entries HAProxy holds (see Encode) and whether that state is known.
func (s *Syncer) Applied() (routes map[string]string, fallback string, known bool) {
	st := s.getApplied()
	if st == nil {
		return nil, "", false
	}
	return maps.Clone(st.routes), st.fallback[DefaultKey], true
}

func (s *Syncer) getApplied() *state {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applied
}

func (s *Syncer) setApplied(st *state) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applied = st
}

type state struct {
	routes   map[string]string
	fallback map[string]string
}

func (s *state) equal(o *state) bool {
	return o != nil && maps.Equal(s.routes, o.routes) && maps.Equal(s.fallback, o.fallback)
}

// WriteFiles writes the map files for the current table. Call it once, before HAProxy starts: HAProxy loads
// them as its initial maps, so it serves the routes from the first connection on. Later changes only go
// through the runtime API; the files are not rewritten, because nothing reads them again (HAProxy is never
// reloaded, and when it exits obsidian exits and starts over from its flags).
func (s *Syncer) WriteFiles() error {
	st := s.desired()
	if err := s.writeFiles(st); err != nil {
		return err
	}
	s.setApplied(st)
	return nil
}

// Run applies table changes until ctx is cancelled.
func (s *Syncer) Run(ctx context.Context) {
	var retry <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.Table.Changed():
		case <-retry:
		}
		retry = nil
		if err := s.apply(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			s.Log.Error("applying routes failed, retrying", "error", err)
			retry = time.After(s.RetryDelay)
		}
	}
}

func (s *Syncer) apply(ctx context.Context) error {
	st := s.desired()
	prev := s.getApplied()
	if st.equal(prev) {
		return nil
	}
	s.setApplied(nil) // unknown until HAProxy confirmed every change
	mode, changed, err := "changes", 0, error(nil)
	if prev != nil {
		changed, err = s.update(ctx, prev, st)
	} else {
		mode, changed, err = "full", len(st.routes)+len(st.fallback), s.replace(ctx, st)
	}
	s.record(mode, err)
	if err != nil {
		return err
	}
	s.setApplied(st)
	s.Log.Info("routes applied", "sync", mode, "changed", changed, "routes", len(st.routes), "default", st.fallback[DefaultKey])
	return nil
}

// update sends only the entries that differ from what HAProxy holds.
func (s *Syncer) update(ctx context.Context, prev, st *state) (int, error) {
	changed := 0
	for _, m := range []struct {
		file     string
		old, new map[string]string
	}{
		{s.Files.RoutesMap(), prev.routes, st.routes},
		{s.Files.DefaultMap(), prev.fallback, st.fallback},
	} {
		c := haproxy.DiffMap(m.old, m.new)
		if c.Empty() {
			continue
		}
		if err := s.Runtime.UpdateMap(ctx, m.file, c); err != nil {
			return 0, err
		}
		changed += len(c.Add) + len(c.Set) + len(c.Delete)
	}
	return changed, nil
}

// replace atomically replaces both maps; used whenever HAProxy's state is not known.
func (s *Syncer) replace(ctx context.Context, st *state) error {
	if err := s.Runtime.ReplaceMap(ctx, s.Files.RoutesMap(), st.routes); err != nil {
		return err
	}
	return s.Runtime.ReplaceMap(ctx, s.Files.DefaultMap(), st.fallback)
}

func (s *Syncer) writeFiles(st *state) error {
	if err := haproxy.WriteMap(s.Files.RoutesMap(), st.routes); err != nil {
		return err
	}
	return haproxy.WriteMap(s.Files.DefaultMap(), st.fallback)
}

func (s *Syncer) desired() *state {
	table, fallback := s.Table.Snapshot()
	st := &state{routes: make(map[string]string, len(table)), fallback: map[string]string{}}
	for host, backend := range table {
		st.routes[host] = Encode(backend)
	}
	if fallback != "" {
		st.fallback[DefaultKey] = Encode(fallback)
	}
	return st
}

// Encode turns a normalized backend ("host:port") into the map value the frontend expects:
// "ip/<address>/<port>" for addresses, "dns/<name>/<port>" for names HAProxy has to resolve.
func Encode(backend string) string {
	host, port, err := net.SplitHostPort(backend)
	if err != nil {
		// routes.NormalizeBackend always produces host:port.
		panic("router: backend without port: " + backend)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return "ip/" + addr.Unmap().String() + "/" + port
	}
	return "dns/" + host + "/" + port
}
