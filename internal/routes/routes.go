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

// Table is a concurrency-safe route table. Changed() fires after every modification.
type Table struct {
	mu       sync.RWMutex
	routes   map[string]string
	fallback string
	changed  chan struct{}
}

func NewTable() *Table {
	return &Table{routes: map[string]string{}, changed: make(chan struct{}, 1)}
}

// Changed returns a channel that receives a value after the table changed. Changes are coalesced.
func (t *Table) Changed() <-chan struct{} { return t.changed }

func (t *Table) notify() {
	select {
	case t.changed <- struct{}{}:
	default:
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
	defer t.mu.Unlock()
	if t.routes[h] != b {
		t.routes[h] = b
		t.notify()
	}
	return nil
}

// Delete removes the route for host and reports whether it existed.
func (t *Table) Delete(host string) bool {
	h, err := NormalizeHost(host)
	if err != nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.routes[h]; !ok {
		return false
	}
	delete(t.routes, h)
	t.notify()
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
	defer t.mu.Unlock()
	if t.fallback != b {
		t.fallback = b
		t.notify()
	}
	return nil
}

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
		return "", fmt.Errorf("invalid hostname %q", host)
	}
	for _, c := range h {
		if !isHostChar(c) {
			return "", fmt.Errorf("invalid hostname %q", host)
		}
	}
	return h, nil
}

// NormalizeBackend validates "host[:port]" and adds the default port when it is missing.
func NormalizeBackend(backend string) (string, error) {
	b := strings.TrimSpace(backend)
	if b == "" {
		return "", errors.New("empty backend")
	}
	host, port, err := net.SplitHostPort(b)
	if err != nil {
		// No port (bare IPv6 addresses must be bracketed to carry one).
		host, port = strings.Trim(b, "[]"), DefaultPort
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("invalid port in backend %q", backend)
	}
	if ip := net.ParseIP(host); ip != nil {
		return net.JoinHostPort(ip.String(), port), nil
	}
	if host == "" {
		return "", fmt.Errorf("invalid backend %q", backend)
	}
	for _, c := range host {
		if !isHostChar(c) && !(c >= 'A' && c <= 'Z') {
			return "", fmt.Errorf("invalid backend %q", backend)
		}
	}
	return net.JoinHostPort(host, port), nil
}

func isHostChar(c rune) bool {
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_'
}
