// Package router keeps HAProxy's route maps in sync with the route table.
package router

import (
	"context"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"time"

	"github.com/kobblestoneio/obsidian/internal/haproxy"
	"github.com/kobblestoneio/obsidian/internal/routes"
)

// DefaultKey is the key of the single entry in the default map.
const DefaultKey = "default"

// MapUpdater swaps the contents of an HAProxy map at runtime.
type MapUpdater interface {
	ReplaceMap(ctx context.Context, mapFile string, entries map[string]string) error
}

// Syncer writes the route table into HAProxy's maps. Backends are not resolved here: HAProxy resolves
// DNS names itself when a client connects (do-resolve), so a map entry is only an encoded backend.
type Syncer struct {
	Table      *routes.Table
	Files      haproxy.Files
	Runtime    MapUpdater
	RetryDelay time.Duration
	Log        *slog.Logger

	applied *state
}

type state struct {
	routes   map[string]string
	fallback map[string]string
}

func (s *state) equal(o *state) bool {
	return o != nil && maps.Equal(s.routes, o.routes) && maps.Equal(s.fallback, o.fallback)
}

// WriteFiles writes the map files for the current table. Call it before HAProxy starts, so it loads the
// routes with its configuration.
func (s *Syncer) WriteFiles() error {
	st := s.desired()
	if err := s.writeFiles(st); err != nil {
		return err
	}
	s.applied = st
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
	if st.equal(s.applied) {
		return nil
	}
	// The files are written first, so a restart of HAProxy also picks up the new state.
	if err := s.writeFiles(st); err != nil {
		return err
	}
	if err := s.Runtime.ReplaceMap(ctx, s.Files.RoutesMap(), st.routes); err != nil {
		return err
	}
	if err := s.Runtime.ReplaceMap(ctx, s.Files.DefaultMap(), st.fallback); err != nil {
		return err
	}
	s.Log.Info("routes applied", "routes", len(st.routes), "default", st.fallback[DefaultKey])
	s.applied = st
	return nil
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
