package routes

import (
	"fmt"
	"maps"
	"sync"
)

// Table is a concurrency-safe route table: hostname -> backend, each route with optional Options, plus the
// default route. Changed() fires after every modification.
type Table struct {
	mu       sync.RWMutex
	routes   map[string]string
	options  map[string]Options // only routes that have options
	fallback string
	defOpts  Options
	changed  chan struct{}
	watchers []chan struct{}
	onChange func(Change)
}

// Change describes one modification of the table.
type Change struct {
	// Default is set for the default route; Host is empty then.
	Default bool
	// Action is "created", "updated" or "deleted" for routes, "set" or "deleted" for the default route.
	// A change of only the options is "updated" (or "set") with the same backend.
	Action  string
	Host    string
	Backend string // the new backend; the removed one for deletions
}

func NewTable() *Table {
	return &Table{routes: map[string]string{}, options: map[string]Options{}, changed: make(chan struct{}, 1)}
}

// OnChange registers fn to be called for every change, after the table is updated. Set it before the
// table is used; fn must not block.
func (t *Table) OnChange(fn func(Change)) { t.onChange = fn }

// Changed returns a channel that receives a value after the table changed. Changes are coalesced. It is
// meant for one consumer; others use Watch.
func (t *Table) Changed() <-chan struct{} { return t.changed }

// Watch returns a new channel that, like Changed, receives a value after the table changed. Call it once
// per consumer.
func (t *Table) Watch() <-chan struct{} {
	ch := make(chan struct{}, 1)
	t.mu.Lock()
	t.watchers = append(t.watchers, ch)
	t.mu.Unlock()
	return ch
}

// notify must be called with t.mu held.
func (t *Table) notify() {
	signal(t.changed)
	for _, ch := range t.watchers {
		signal(ch)
	}
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (t *Table) report(changes []Change) {
	if t.onChange == nil {
		return
	}
	for _, c := range changes {
		t.onChange(c)
	}
}

// Set adds or replaces the route for host, without options.
func (t *Table) Set(host, backend string) error { return t.SetRoute(host, backend, Options{}) }

// SetRoute adds or replaces the route for host, with its options.
func (t *Table) SetRoute(host, backend string, opts Options) error {
	h, err := NormalizeHost(host)
	if err != nil {
		return err
	}
	b, err := NormalizeBackend(backend)
	if err != nil {
		return err
	}
	if opts, err = opts.Normalize(); err != nil {
		return err
	}
	t.mu.Lock()
	old, existed := t.routes[h]
	if existed && old == b && t.options[h].Equal(opts) {
		t.mu.Unlock()
		return nil
	}
	t.routes[h] = b
	if opts.IsZero() {
		delete(t.options, h)
	} else {
		t.options[h] = opts
	}
	t.notify()
	t.mu.Unlock()
	action := "created"
	if existed {
		action = "updated"
	}
	t.report([]Change{{Action: action, Host: h, Backend: b}})
	return nil
}

// Delete removes the route for host and reports whether it existed.
func (t *Table) Delete(host string) bool {
	h, err := NormalizeHost(host)
	if err != nil {
		return false
	}
	t.mu.Lock()
	old, ok := t.routes[h]
	if !ok {
		t.mu.Unlock()
		return false
	}
	delete(t.routes, h)
	delete(t.options, h)
	t.notify()
	t.mu.Unlock()
	t.report([]Change{{Action: "deleted", Host: h, Backend: old}})
	return true
}

// SetDefault sets the backend for clients whose hostname has no route, without options. An empty backend
// removes it.
func (t *Table) SetDefault(backend string) error { return t.SetDefaultRoute(backend, Options{}) }

// SetDefaultRoute sets the default route with its options. An empty backend removes it and its options.
func (t *Table) SetDefaultRoute(backend string, opts Options) error {
	b := ""
	if backend != "" {
		var err error
		if b, err = NormalizeBackend(backend); err != nil {
			return err
		}
		if opts, err = opts.Normalize(); err != nil {
			return err
		}
	} else {
		opts = Options{}
	}
	t.mu.Lock()
	old := t.fallback
	if old == b && t.defOpts.Equal(opts) {
		t.mu.Unlock()
		return nil
	}
	t.fallback, t.defOpts = b, opts
	t.notify()
	t.mu.Unlock()
	if b == "" {
		t.report([]Change{{Default: true, Action: "deleted", Backend: old}})
	} else {
		t.report([]Change{{Default: true, Action: "set", Backend: b}})
	}
	return nil
}

// Get returns the backend for host.
func (t *Table) Get(host string) (string, bool) {
	b, _, ok := t.GetRoute(host)
	return b, ok
}

// GetRoute returns the backend and options for host.
func (t *Table) GetRoute(host string) (string, Options, bool) {
	h, err := NormalizeHost(host)
	if err != nil {
		return "", Options{}, false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	b, ok := t.routes[h]
	return b, t.options[h].Clone(), ok
}

// GetDefault returns the default backend (empty when there is none) and its options.
func (t *Table) GetDefault() (string, Options) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.fallback, t.defOpts.Clone()
}

// ReplaceAll replaces all routes in one step, without options. See ReplaceRoutes.
func (t *Table) ReplaceAll(routes map[string]string) error { return t.ReplaceRoutes(routes, nil) }

// ReplaceRoutes replaces all routes and their options in one step. opts is keyed like routes; entries for
// hostnames without a route are ignored. Everything is validated first: on any error nothing changes.
// Hostnames that are equal after normalization are an error.
func (t *Table) ReplaceRoutes(routes map[string]string, opts map[string]Options) error {
	next := make(map[string]string, len(routes))
	nextOpts := map[string]Options{}
	for host, backend := range routes {
		h, err := NormalizeHost(host)
		if err != nil {
			return err
		}
		b, err := NormalizeBackend(backend)
		if err != nil {
			return err
		}
		if _, dup := next[h]; dup {
			return &DuplicateHostError{Host: h}
		}
		next[h] = b
		if o, ok := opts[host]; ok && !o.IsZero() {
			if o, err = o.Normalize(); err != nil {
				return fmt.Errorf("route %s: %w", h, err)
			}
			nextOpts[h] = o
		}
	}
	t.mu.Lock()
	if maps.Equal(t.routes, next) && maps.EqualFunc(t.options, nextOpts, Options.Equal) {
		t.mu.Unlock()
		return nil
	}
	var changes []Change
	for h, b := range next {
		if old, ok := t.routes[h]; !ok {
			changes = append(changes, Change{Action: "created", Host: h, Backend: b})
		} else if old != b || !t.options[h].Equal(nextOpts[h]) {
			changes = append(changes, Change{Action: "updated", Host: h, Backend: b})
		}
	}
	for h, old := range t.routes {
		if _, ok := next[h]; !ok {
			changes = append(changes, Change{Action: "deleted", Host: h, Backend: old})
		}
	}
	t.routes, t.options = next, nextOpts
	t.notify()
	t.mu.Unlock()
	t.report(changes)
	return nil
}

// Snapshot returns a copy of the routes and the default backend.
func (t *Table) Snapshot() (map[string]string, string) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return maps.Clone(t.routes), t.fallback
}

// Options returns a copy of the options of the routes that have any, and those of the default route.
func (t *Table) Options() (map[string]Options, Options) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make(map[string]Options, len(t.options))
	for h, o := range t.options {
		out[h] = o.Clone()
	}
	return out, t.defOpts.Clone()
}
