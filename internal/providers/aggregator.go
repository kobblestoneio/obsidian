package providers

import (
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/kobblestoneio/obsidian/internal/routes"
	"github.com/kobblestoneio/obsidian/internal/webhooks"
)

// Aggregator merges the states of all providers into a route table and a webhook store.
type Aggregator struct {
	// Table and Webhooks receive the merged result. Webhooks may be nil.
	Table    *routes.Table
	Webhooks *webhooks.Store
	// Order lists the provider names by priority, highest first: the configured order of the providers.
	// Providers not in it come last, by name.
	Order []string
	Log   *slog.Logger

	synced atomic.Bool

	mu        sync.Mutex
	expected  map[string]bool // providers that have to report once before the result counts as complete
	states    map[string]State
	sources   map[string]string // hostname -> provider
	hookSrc   map[string]string // webhook id -> provider
	defSource string
}

// Expect registers the providers that run, so Synced reports whether all of them have reported their state.
func (a *Aggregator) Expect(names ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.expected == nil {
		a.expected = map[string]bool{}
	}
	for _, n := range names {
		a.expected[n] = true
	}
}

// Synced reports whether every expected provider has reported its state at least once, and that state has
// been applied. Until then, routes may be missing, so the instance should not count as ready, and route
// changes are the starting state rather than events. Safe to call from the table's OnChange callback.
func (a *Aggregator) Synced() bool { return a.synced.Load() }

// checkSynced updates synced after an apply. Must be called with a.mu held.
func (a *Aggregator) checkSynced() {
	if a.synced.Load() {
		return
	}
	for n := range a.expected {
		if _, ok := a.states[n]; !ok {
			return
		}
	}
	a.synced.Store(true)
}

// Updater returns the update function to pass to provider.Run.
func (a *Aggregator) Updater(provider string) func(State) {
	return func(s State) { a.Update(provider, s) }
}

// Update replaces the state of provider and applies the merged result.
func (a *Aggregator) Update(provider string, s State) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.states == nil {
		a.states = map[string]State{}
	}
	a.states[provider] = a.validate(provider, s)
	a.apply()
	a.checkSynced()
}

// validate drops entries that would make the whole merged table invalid, so one bad entry (say, a Service with
// a malformed annotation) does not block every other route.
func (a *Aggregator) validate(provider string, s State) State {
	out := State{Routes: make(map[string]string, len(s.Routes)), Options: map[string]routes.Options{}}
	for host, backend := range s.Routes {
		h, err := routes.NormalizeHost(host)
		if err == nil {
			_, err = routes.NormalizeBackend(backend)
		}
		if err != nil {
			a.logger().Warn("ignoring invalid route", "provider", provider, "hostname", host, "backend", backend, "error", err)
			continue
		}
		if _, dup := out.Routes[h]; dup {
			a.logger().Warn("ignoring duplicate route", "provider", provider, "hostname", h)
			continue
		}
		out.Routes[h] = backend
		if o, ok := s.Options[host]; ok && !o.IsZero() {
			out.Options[h] = a.options(provider, h, o)
		}
	}
	if s.Default != "" {
		if _, err := routes.NormalizeBackend(s.Default); err != nil {
			a.logger().Warn("ignoring invalid default route", "provider", provider, "backend", s.Default, "error", err)
		} else {
			out.Default = s.Default
			out.DefaultOptions = a.options(provider, "default route", s.DefaultOptions)
		}
	}
	for _, w := range s.Webhooks {
		if err := w.Normalize(); err != nil {
			a.logger().Warn("ignoring invalid webhook", "provider", provider, "id", w.ID, "error", err)
			continue
		}
		out.Webhooks = append(out.Webhooks, w)
	}
	return out
}

// options validates the options of one route. Invalid options are dropped but the route is kept: routing
// players without sleep or wake beats not routing them.
func (a *Aggregator) options(provider, route string, o routes.Options) routes.Options {
	n, err := o.Normalize()
	if err != nil {
		a.logger().Warn("ignoring invalid route options", "provider", provider, "route", route, "error", err)
		return routes.Options{}
	}
	return n
}

// apply merges the states by provider priority and writes the result. A hostname, the default route or a
// webhook id claimed by several providers goes to the first of them in Order. Must be called with a.mu held.
func (a *Aggregator) apply() {
	merged := map[string]string{}
	mergedOpts := map[string]routes.Options{}
	sources := map[string]string{}
	fallback, defSource := "", ""
	var defOpts routes.Options
	var hooks []webhooks.Webhook
	hookSrc := map[string]string{}

	for _, p := range a.order() {
		s := a.states[p]
		for host, backend := range s.Routes {
			h, _ := routes.NormalizeHost(host)
			if _, taken := merged[h]; !taken {
				// A route's options belong to it: they come from the provider that wins the hostname.
				merged[h], sources[h] = backend, p
				if o, ok := s.Options[h]; ok {
					mergedOpts[h] = o
				}
			}
		}
		if fallback == "" && s.Default != "" {
			fallback, defSource, defOpts = s.Default, p, s.DefaultOptions
		}
		for _, w := range s.Webhooks {
			if _, taken := hookSrc[w.ID]; !taken {
				hooks, hookSrc[w.ID] = append(hooks, w), p
			}
		}
	}

	// Entries were validated in Update, so these only fail on bugs.
	if err := a.Table.ReplaceRoutes(merged, mergedOpts); err != nil {
		a.logger().Error("applying merged routes failed", "error", err)
		return
	}
	if err := a.Table.SetDefaultRoute(fallback, defOpts); err != nil {
		a.logger().Error("applying merged default route failed", "error", err)
	}
	if a.Webhooks != nil {
		if _, err := a.Webhooks.ReplaceAll(hooks); err != nil {
			a.logger().Error("applying merged webhooks failed", "error", err)
		}
	}
	a.sources, a.hookSrc, a.defSource = sources, hookSrc, defSource
}

// order returns the providers that reported a state, by priority. Names not in Order sort last, by name.
func (a *Aggregator) order() []string {
	names := slices.Collect(maps.Keys(a.states))
	rank := func(n string) int {
		if i := slices.Index(a.Order, n); i >= 0 {
			return i
		}
		return len(a.Order)
	}
	slices.SortFunc(names, func(x, y string) int {
		if d := rank(x) - rank(y); d != 0 {
			return d
		}
		if x < y {
			return -1
		}
		return 1
	})
	return names
}

func (a *Aggregator) logger() *slog.Logger {
	if a.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return a.Log
}

// Source returns the provider a hostname's route comes from.
func (a *Aggregator) Source(hostname string) (string, bool) {
	h, err := routes.NormalizeHost(hostname)
	if err != nil {
		return "", false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	p, ok := a.sources[h]
	return p, ok
}

// DefaultSource returns the provider the default route comes from.
func (a *Aggregator) DefaultSource() (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.defSource, a.defSource != ""
}

// WebhookSource returns the provider a webhook comes from.
func (a *Aggregator) WebhookSource(id string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	p, ok := a.hookSrc[id]
	return p, ok
}
