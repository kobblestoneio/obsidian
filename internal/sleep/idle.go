package sleep

import (
	"context"
	"log/slog"
	"time"

	"github.com/kobblestoneio/obsidian/internal/haproxy"
	"github.com/kobblestoneio/obsidian/internal/routes"
)

// DefaultInterval is how often the Watcher looks at the players online.
const DefaultInterval = 5 * time.Second

// Watcher sends route.idle for routes with the sleep option that had no players for sleep.after.
//
// The timer of a route starts once its server answers a status ping, not when the route appears: a server that
// is still starting would otherwise be reported idle before the player who woke it could join. After route.idle
// the route waits for its server again, so a stopped server is not reported over and over, while one that keeps
// running (the receiver declined) is reported again after another sleep.after.
type Watcher struct {
	Table *routes.Table
	// Players returns the players online per route key (hostname or "@default"); haproxy.Runtime.Players.
	Players func(ctx context.Context) (map[string]int, error)
	// Ping reports whether the server of a route answers; host is the route's hostname, or "" for the default.
	Ping func(ctx context.Context, backend, host string) bool
	// Idle sends route.idle for the route key.
	Idle     func(ctx context.Context, key, backend string, idle time.Duration) error
	Interval time.Duration
	Now      func() time.Time
	Log      *slog.Logger

	states map[string]*idleState
}

type idleState struct {
	backend string
	ready   bool      // the server answered since the route appeared or since the last route.idle
	since   time.Time // start of the idle time; valid while ready
}

// Run checks the routes every Interval until ctx is cancelled.
func (w *Watcher) Run(ctx context.Context) {
	interval := w.Interval
	if interval == 0 {
		interval = DefaultInterval
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		w.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

type idleTarget struct {
	backend string
	after   time.Duration
}

func (w *Watcher) targets() map[string]idleTarget {
	all, fallback := w.Table.Snapshot()
	opts, defOpts := w.Table.Options()
	out := map[string]idleTarget{}
	for host, o := range opts {
		if b, ok := all[host]; ok && o.Sleep != nil {
			out[host] = idleTarget{b, time.Duration(o.Sleep.After)}
		}
	}
	if fallback != "" && defOpts.Sleep != nil {
		out[haproxy.DefaultRouteKey] = idleTarget{fallback, time.Duration(defOpts.Sleep.After)}
	}
	return out
}

// Tick checks every route with the sleep option once.
func (w *Watcher) Tick(ctx context.Context) {
	targets := w.targets()
	if len(targets) == 0 {
		w.states = nil
		return
	}
	players, err := w.Players(ctx)
	if err != nil {
		// Without the counts nothing can be told about idleness; never count an unknown state as idle.
		if ctx.Err() == nil {
			w.log().Warn("reading players online failed", "error", err)
		}
		return
	}
	if w.states == nil {
		w.states = map[string]*idleState{}
	}
	for key := range w.states {
		if _, ok := targets[key]; !ok {
			delete(w.states, key)
		}
	}
	for key, t := range targets {
		st := w.states[key]
		if st == nil || st.backend != t.backend {
			st = &idleState{backend: t.backend}
			w.states[key] = st
		}
		now := w.now()
		switch {
		case players[key] > 0:
			st.ready, st.since = true, now
		case !st.ready:
			host := key
			if key == haproxy.DefaultRouteKey {
				host = ""
			}
			if w.Ping(ctx, t.backend, host) {
				st.ready, st.since = true, w.now()
			}
		case now.Sub(st.since) >= t.after:
			idle := now.Sub(st.since)
			if err := w.Idle(ctx, key, t.backend, idle); err != nil {
				if ctx.Err() == nil {
					w.log().Warn("sending route.idle failed, retrying", "route", key, "error", err)
				}
				continue
			}
			w.log().Info("route idle", "route", key, "backend", t.backend, "idle", idle.Round(time.Second))
			st.ready = false
		}
	}
}

func (w *Watcher) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Watcher) log() *slog.Logger {
	if w.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return w.Log
}
