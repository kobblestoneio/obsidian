// Package routes holds the hostname -> backend table.
package routes

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"strconv"
	"strings"
	"sync"
)

// DefaultPort is used for backends without a port.
const DefaultPort = "25565"

// Validation errors; returned errors wrap one of these.
var (
	ErrInvalidHost    = errors.New("invalid hostname")
	ErrInvalidBackend = errors.New("invalid backend")
)

// Table is a concurrency-safe route table. Changed() fires after every modification.
type Table struct {
	mu       sync.RWMutex
	routes   map[string]string
	fallback string
	changed  chan struct{}
	onChange func(Change)
}

// Change describes one modification of the table.
type Change struct {
	// Default is set for the default route; Host is empty then.
	Default bool
	// Action is "created", "updated" or "deleted" for routes, "set" or "deleted" for the default route.
	Action  string
	Host    string
	Backend string // the new backend; the removed one for deletions
}

func NewTable() *Table {
	return &Table{routes: map[string]string{}, changed: make(chan struct{}, 1)}
}

// OnChange registers fn to be called for every change, after the table is updated. Set it before the
// table is used; fn must not block.
func (t *Table) OnChange(fn func(Change)) { t.onChange = fn }

// Changed returns a channel that receives a value after the table changed. Changes are coalesced.
func (t *Table) Changed() <-chan struct{} { return t.changed }

func (t *Table) notify() {
	select {
	case t.changed <- struct{}{}:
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

// Set adds or replaces the route for host.
func (t *Table) Set(host, backend string) error {
	h, err := NormalizeHost(host)
	if err != nil {
		return err
	}
	b, err := NormalizeBackend(backend)
	if err != nil {
		return err
	}
	t.mu.Lock()
	old, existed := t.routes[h]
	if existed && old == b {
		t.mu.Unlock()
		return nil
	}
	t.routes[h] = b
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
	t.notify()
	t.mu.Unlock()
	t.report([]Change{{Action: "deleted", Host: h, Backend: old}})
	return true
}

// SetDefault sets the backend for clients whose hostname has no route. An empty backend removes it.
func (t *Table) SetDefault(backend string) error {
	b := ""
	if backend != "" {
		var err error
		if b, err = NormalizeBackend(backend); err != nil {
			return err
		}
	}
	t.mu.Lock()
	old := t.fallback
	if old == b {
		t.mu.Unlock()
		return nil
	}
	t.fallback = b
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
	h, err := NormalizeHost(host)
	if err != nil {
		return "", false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	b, ok := t.routes[h]
	return b, ok
}

// ReplaceAll replaces all routes in one step. Every route is validated first: on any error nothing
// changes. Hostnames that are equal after normalization are an error.
func (t *Table) ReplaceAll(routes map[string]string) error {
	next := make(map[string]string, len(routes))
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
	}
	t.mu.Lock()
	if maps.Equal(t.routes, next) {
		t.mu.Unlock()
		return nil
	}
	var changes []Change
	for h, b := range next {
		if old, ok := t.routes[h]; !ok {
			changes = append(changes, Change{Action: "created", Host: h, Backend: b})
		} else if old != b {
			changes = append(changes, Change{Action: "updated", Host: h, Backend: b})
		}
	}
	for h, old := range t.routes {
		if _, ok := next[h]; !ok {
			changes = append(changes, Change{Action: "deleted", Host: h, Backend: old})
		}
	}
	t.routes = next
	t.notify()
	t.mu.Unlock()
	t.report(changes)
	return nil
}

// DuplicateHostError reports two routes for the same hostname.
type DuplicateHostError struct{ Host string }

func (e *DuplicateHostError) Error() string { return fmt.Sprintf("duplicate hostname %q", e.Host) }

// Snapshot returns a copy of the routes and the default backend.
func (t *Table) Snapshot() (map[string]string, string) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return maps.Clone(t.routes), t.fallback
}

// NormalizeHost lowercases a hostname and strips a trailing dot, the same way the Lua handshake parser
// does. Only DNS characters are allowed, which also keeps it safe to use in runtime API commands.
func NormalizeHost(host string) (string, error) {
	h := strings.TrimRight(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "" || len(h) > 253 {
		return "", fmt.Errorf("%w %q", ErrInvalidHost, host)
	}
	for _, c := range h {
		if !isHostChar(c) {
			return "", fmt.Errorf("%w %q", ErrInvalidHost, host)
		}
	}
	return h, nil
}

// NormalizeBackend validates "host[:port]" and adds the default port when it is missing.
func NormalizeBackend(backend string) (string, error) {
	b := strings.TrimSpace(backend)
	if b == "" {
		return "", fmt.Errorf("%w: empty", ErrInvalidBackend)
	}
	host, port, err := net.SplitHostPort(b)
	if err != nil {
		// No port (bare IPv6 addresses must be bracketed to carry one).
		host, port = strings.Trim(b, "[]"), DefaultPort
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("%w %q: port must be 1-65535", ErrInvalidBackend, backend)
	}
	if ip := net.ParseIP(host); ip != nil {
		return net.JoinHostPort(ip.String(), port), nil
	}
	if host == "" {
		return "", fmt.Errorf("%w %q", ErrInvalidBackend, backend)
	}
	for _, c := range host {
		if !isHostChar(c) && !(c >= 'A' && c <= 'Z') {
			return "", fmt.Errorf("%w %q", ErrInvalidBackend, backend)
		}
	}
	return net.JoinHostPort(host, port), nil
}

func isHostChar(c rune) bool {
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_'
}
