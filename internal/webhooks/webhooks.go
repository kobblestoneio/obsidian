// Package webhooks holds the configured webhooks and renders them for HAProxy, which sends them
// (internal/haproxy/webhooks.lua).
package webhooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Format is the payload format of a webhook.
type Format string

const (
	// FormatObsidian is obsidian's own payload (docs/webhooks.md).
	FormatObsidian Format = "obsidian"
	// FormatMCRouter is mc-router's payload, for receivers written for mc-router.
	FormatMCRouter Format = "mc-router"
)

// Events per format, in documentation order.
var (
	ObsidianEvents = []string{
		"connection.opened", "connection.failed", "connection.closed",
		"route.created", "route.updated", "route.deleted",
		"default-route.set", "default-route.deleted",
		"route.idle", "route.wake",
	}
	MCRouterEvents = []string{
		"connect", "disconnect", "route-added", "route-removed", "default-route-set", "default-route-removed",
	}
)

// Default events when a webhook lists none.
var (
	defaultObsidianEvents = []string{"connection.opened", "connection.failed", "connection.closed"}
	defaultMCRouterEvents = []string{"connect", "disconnect"} // mc-router's --webhook-events default
)

const (
	// DefaultTimeout applies to webhooks without a timeout.
	DefaultTimeout = 10 * time.Second
	// MCRouterID is the webhook created from the mc-router compatible --webhook-* flags.
	MCRouterID = "mc-router"
)

// Webhook is one receiver.
type Webhook struct {
	ID      string            `json:"id"`
	URL     string            `json:"url"`
	Format  Format            `json:"format"`
	Events  []string          `json:"events"`
	Headers map[string]string `json:"headers"`
	// Timeout for each request.
	Timeout Duration `json:"timeout"`
	// LoginsOnly leaves out connection events without a player (server list pings); mc-router's
	// --webhook-require-user.
	LoginsOnly bool `json:"logins_only"`
}

// Duration is a time.Duration that is a string ("10s") in JSON.
type Duration time.Duration

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("timeout must be a duration string such as \"10s\"")
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// ErrInvalid wraps every validation error.
var ErrInvalid = errors.New("invalid webhook")

var (
	idPattern         = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	headerNamePattern = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")
)

// Normalize fills in defaults and validates the webhook.
func (w *Webhook) Normalize() error {
	invalid := func(format string, args ...any) error {
		return fmt.Errorf("%w %q: %s", ErrInvalid, w.ID, fmt.Sprintf(format, args...))
	}
	if !idPattern.MatchString(w.ID) {
		return invalid("id must be 1-64 lowercase letters, digits, - or _, starting with a letter or digit")
	}
	u, err := url.Parse(w.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return invalid("url must be an http:// or https:// URL")
	}
	if strings.ContainsAny(w.URL, "\r\n") {
		return invalid("url must not contain line breaks")
	}

	if w.Format == "" {
		w.Format = FormatObsidian
	}
	var known, defaults []string
	switch w.Format {
	case FormatObsidian:
		known, defaults = ObsidianEvents, defaultObsidianEvents
	case FormatMCRouter:
		known, defaults = MCRouterEvents, defaultMCRouterEvents
	default:
		return invalid("format must be %q or %q", FormatObsidian, FormatMCRouter)
	}
	if len(w.Events) == 0 {
		w.Events = slices.Clone(defaults)
	}
	for _, e := range w.Events {
		if !slices.Contains(known, e) {
			return invalid("unknown event %q for format %s; known: %s", e, w.Format, strings.Join(known, ", "))
		}
	}
	slices.Sort(w.Events)
	w.Events = slices.Compact(w.Events)

	if w.Headers == nil {
		w.Headers = map[string]string{}
	}
	for name, value := range w.Headers {
		if !headerNamePattern.MatchString(name) {
			return invalid("invalid header name %q", name)
		}
		if strings.ContainsAny(value, "\r\n\x00") {
			return invalid("header %s must not contain line breaks", name)
		}
	}

	if w.Timeout == 0 {
		w.Timeout = Duration(DefaultTimeout)
	}
	if time.Duration(w.Timeout) < time.Millisecond || time.Duration(w.Timeout) > 5*time.Minute {
		return invalid("timeout must be between 1ms and 5m")
	}
	return nil
}

// Store is a concurrency-safe set of webhooks by id. Changed() fires after every modification.
type Store struct {
	mu      sync.RWMutex
	hooks   map[string]Webhook
	changed chan struct{}
}

func NewStore() *Store {
	return &Store{hooks: map[string]Webhook{}, changed: make(chan struct{}, 1)}
}

// Changed returns a channel that receives a value after the store changed. Changes are coalesced.
func (s *Store) Changed() <-chan struct{} { return s.changed }

func (s *Store) notify() {
	select {
	case s.changed <- struct{}{}:
	default:
	}
}

// Set validates and stores a webhook; it reports whether the id was new.
func (s *Store) Set(w Webhook) (Webhook, bool, error) {
	if err := w.Normalize(); err != nil {
		return Webhook{}, false, err
	}
	w = clone(w)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, existed := s.hooks[w.ID]
	s.hooks[w.ID] = w
	s.notify()
	return clone(w), !existed, nil
}

// ReplaceAll replaces all webhooks in one step. All are validated first; on any error nothing changes.
func (s *Store) ReplaceAll(list []Webhook) ([]Webhook, error) {
	next := make(map[string]Webhook, len(list))
	for _, w := range list {
		if err := w.Normalize(); err != nil {
			return nil, err
		}
		if _, dup := next[w.ID]; dup {
			return nil, fmt.Errorf("%w %q: duplicate id", ErrInvalid, w.ID)
		}
		next[w.ID] = clone(w)
	}
	s.mu.Lock()
	s.hooks = next
	s.notify()
	s.mu.Unlock()
	return s.List(), nil
}

func (s *Store) Get(id string) (Webhook, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	w, ok := s.hooks[id]
	return clone(w), ok
}

// Delete removes a webhook and reports whether it existed.
func (s *Store) Delete(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.hooks[id]; !ok {
		return false
	}
	delete(s.hooks, id)
	s.notify()
	return true
}

// List returns all webhooks sorted by id.
func (s *Store) List() []Webhook {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Webhook, 0, len(s.hooks))
	for _, w := range s.hooks {
		out = append(out, clone(w))
	}
	slices.SortFunc(out, func(a, b Webhook) int { return strings.Compare(a.ID, b.ID) })
	return out
}

func clone(w Webhook) Webhook {
	w.Events = slices.Clone(w.Events)
	w.Headers = maps.Clone(w.Headers)
	return w
}

// RenderLua renders the webhooks as the Lua table that webhooks.lua loads. Every value is written as a
// Lua string literal (luaString), so configuration cannot inject code.
func RenderLua(list []Webhook) []byte {
	var b strings.Builder
	b.WriteString("-- Written by obsidian; read by webhooks.lua (\"obsidian webhooks reload\").\nreturn {\n  webhooks = {\n")
	for _, w := range list {
		fmt.Fprintf(&b, "    {\n      id = %s,\n      url = %s,\n      format = %s,\n", luaString(w.ID), luaString(w.URL), luaString(string(w.Format)))
		b.WriteString("      events = {")
		for _, e := range w.Events {
			fmt.Fprintf(&b, " [%s] = true,", luaString(e))
		}
		b.WriteString(" },\n      headers = {")
		for _, name := range slices.Sorted(maps.Keys(w.Headers)) {
			fmt.Fprintf(&b, " { %s, %s },", luaString(strings.ToLower(name)), luaString(w.Headers[name]))
		}
		fmt.Fprintf(&b, " },\n      timeout = %d,\n      logins_only = %t,\n    },\n", time.Duration(w.Timeout).Milliseconds(), w.LoginsOnly)
	}
	b.WriteString("  },\n}\n")
	return []byte(b.String())
}

// LuaString quotes s as a Lua string literal, for other config files read by HAProxy's Lua scripts.
func LuaString(s string) string { return luaString(s) }

// luaString quotes s as a Lua string literal. Bytes outside printable ASCII are written as decimal
// escapes, which Lua reads back byte for byte.
func luaString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c < 0x20 || c >= 0x7f:
			fmt.Fprintf(&b, "\\%03d", c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}
