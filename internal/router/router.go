// Package router keeps HAProxy's route maps in sync with the route table.
package router

import (
	"context"
	"fmt"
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

// Resolver looks up backend hostnames.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Syncer resolves backends to addresses and writes the result into HAProxy's maps. HAProxy connects to
// addresses only, so DNS names are resolved here and re-resolved every Refresh.
type Syncer struct {
	Table      *routes.Table
	Files      haproxy.Files
	Runtime    MapUpdater
	Resolver   Resolver
	Refresh    time.Duration
	RetryDelay time.Duration
	Log        *slog.Logger

	resolved   map[string]string // backend -> last known "ip/port"
	applied    *state
	unresolved bool // a backend has no address yet

}

type state struct {
	routes   map[string]string
	fallback map[string]string
}

func (s *state) equal(o *state) bool {
	return o != nil && maps.Equal(s.routes, o.routes) && maps.Equal(s.fallback, o.fallback)
}

// WriteFiles resolves the current table and writes the map files. Call it before HAProxy starts, so it
// loads the routes with its configuration.
func (s *Syncer) WriteFiles(ctx context.Context) error {
	st := s.desired(ctx)
	if err := s.writeFiles(st); err != nil {
		return err
	}
	s.applied = st
	return nil
}

// Run applies table changes and DNS refreshes until ctx is cancelled.
func (s *Syncer) Run(ctx context.Context) {
	refresh := time.NewTicker(s.Refresh)
	defer refresh.Stop()
	var retry <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.Table.Changed():
		case <-refresh.C:
		case <-retry:
		}
		retry = nil
		err := s.apply(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			s.Log.Error("applying routes failed, retrying", "error", err)
		}
		if err != nil || s.unresolved {
			retry = time.After(s.RetryDelay)
		}
	}
}

func (s *Syncer) apply(ctx context.Context) error {
	st := s.desired(ctx)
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

func (s *Syncer) desired(ctx context.Context) *state {
	table, fallback := s.Table.Snapshot()
	if s.resolved == nil {
		s.resolved = map[string]string{}
	}
	resolved := map[string]string{}
	s.unresolved = false
	lookup := func(backend string) (string, bool) {
		if v, ok := resolved[backend]; ok {
			return v, v != ""
		}
		v, err := s.resolve(ctx, backend)
		if err != nil {
			// Keep routing to the last known address while DNS is unavailable.
			v = s.resolved[backend]
			s.unresolved = s.unresolved || v == ""
			s.Log.Warn("resolving backend failed", "backend", backend, "error", err, "using", v)
		}
		resolved[backend] = v
		return v, v != ""
	}

	st := &state{routes: map[string]string{}, fallback: map[string]string{}}
	for host, backend := range table {
		if addr, ok := lookup(backend); ok {
			st.routes[host] = addr
		}
	}
	if fallback != "" {
		if addr, ok := lookup(fallback); ok {
			st.fallback[DefaultKey] = addr
		}
	}
	// Forget backends that are no longer referenced.
	for k, v := range resolved {
		if v == "" {
			delete(resolved, k)
		}
	}
	s.resolved = resolved
	return st
}

// resolve turns "host:port" into "ip/port", preferring IPv4.
func (s *Syncer) resolve(ctx context.Context, backend string) (string, error) {
	host, port, err := net.SplitHostPort(backend)
	if err != nil {
		return "", err
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.String() + "/" + port, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := s.Resolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return "", err
	}
	if len(addrs) == 0 {
		return "", fmt.Errorf("no addresses for %s", host)
	}
	best := addrs[0]
	for _, a := range addrs {
		if a.Unmap().Is4() {
			best = a
			break
		}
	}
	return best.Unmap().String() + "/" + port, nil
}
