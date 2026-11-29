// Package haproxy renders the HAProxy configuration, manages its map files and talks to the runtime API.
package haproxy

import (
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/template"
	"time"
)

//go:embed minecraft.lua
var LuaScript []byte

//go:embed webhooks.lua
var WebhooksScript []byte

//go:embed sleep.lua
var SleepScript []byte

//go:embed haproxy.cfg.tmpl
var configTemplate string

var tmpl = template.Must(template.New("haproxy.cfg").Funcs(template.FuncMap{
	"join":     func(s []string) string { return strings.Join(s, " ") },
	"duration": formatDuration,
}).Parse(configTemplate))

// Params are the static settings rendered into haproxy.cfg. Routes are not part of it: they live in map
// files that are swapped at runtime, so route changes never need a reload.
type Params struct {
	Listen        string // bind address, e.g. ":25565"
	MetricsListen string // Prometheus exporter bind address; empty disables it

	RuntimeSocket  string
	LuaFile        string
	WebhooksScript string
	WebhooksConfig string
	SleepScript    string // sleep.lua: wake
	WakeConfig     string
	MetricsSocket  string // internal Prometheus exporter, read by obsidian's /metrics
	RoutesMap      string
	DefaultMap     string

	ReceiveProxyProtocol bool
	TrustedProxies       []string
	UseProxyProtocol     bool
	ClientsToAllow       []string
	ClientsToDeny        []string
	ConnectionRateLimit  int
	MaxConnections       int    // required: HAProxy's own default is derived from the file limit
	Threads              int    // required: HAProxy's own default is one thread per CPU of the node
	MaxRoutes            int    // size of the per-route connection table; 0 uses DefaultMaxRoutes
	PlayersTable         string // set by RenderConfig

	DNSServers []string // "ip:port"; empty uses the nameservers from /etc/resolv.conf
	DNSFamily  string   // "ipv4" or "ipv6": the address family preferred for backend names
	DNSHold    time.Duration
	DNSStale   time.Duration

	DialTimeout      time.Duration
	HandshakeTimeout time.Duration
	// WakeInspectDelay bounds how long a connection may wait in the backend for its server (the longest wake
	// hold, plus the probes); 0 uses DefaultWakeInspectDelay.
	WakeInspectDelay time.Duration
	IdleTimeout      time.Duration
	ShutdownTimeout  time.Duration
}

// Files lays out the generated files in a run directory.
type Files struct {
	Dir string
}

func (f Files) Config() string        { return filepath.Join(f.Dir, "haproxy.cfg") }
func (f Files) Lua() string           { return filepath.Join(f.Dir, "minecraft.lua") }
func (f Files) WebhooksLua() string   { return filepath.Join(f.Dir, "webhooks.lua") }
func (f Files) WebhooksConf() string  { return filepath.Join(f.Dir, "webhooks.conf.lua") }
func (f Files) SleepLua() string      { return filepath.Join(f.Dir, "sleep.lua") }
func (f Files) WakeConf() string      { return filepath.Join(f.Dir, "wake.conf.lua") }
func (f Files) RoutesMap() string     { return filepath.Join(f.Dir, "routes.map") }
func (f Files) DefaultMap() string    { return filepath.Join(f.Dir, "default.map") }
func (f Files) RuntimeSocket() string { return filepath.Join(f.Dir, "haproxy.sock") }
func (f Files) MetricsSocket() string { return filepath.Join(f.Dir, "metrics.sock") }

// DefaultMaxRoutes bounds the per-route connection table. Entries are allocated on use, so the size only
// caps how many routes get a connection count.
const DefaultMaxRoutes = 100000

// PlayersTable counts the players online per route (logins and transfers that reached their server), for the
// sleep option. Keyed like RouteTable.
const PlayersTable = "players"

// DefaultWakeInspectDelay covers routes.MaxHold (60s) and the probes after it.
const DefaultWakeInspectDelay = 70 * time.Second

// RenderConfig renders haproxy.cfg.
func RenderConfig(p Params) (string, error) {
	if p.MaxRoutes == 0 {
		p.MaxRoutes = DefaultMaxRoutes
	}
	if p.WakeInspectDelay == 0 {
		p.WakeInspectDelay = DefaultWakeInspectDelay
	}
	p.PlayersTable = PlayersTable
	var b strings.Builder
	if err := tmpl.Execute(&b, p); err != nil {
		return "", err
	}
	return b.String(), nil
}

// mapFileHeader marks map files as the startup state; HAProxy ignores "#" lines in map files.
const mapFileHeader = `# Written by obsidian at startup and loaded by HAProxy as its initial map.
# Not updated afterwards: route changes go to HAProxy through the runtime API.
# Current routes: obsidian's GET /routes, or "show map <file>" on the HAProxy runtime socket.
`

// WriteMap atomically writes a map file with one "key value" line per entry, sorted by key.
func WriteMap(path string, entries map[string]string) error {
	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var b strings.Builder
	b.WriteString(mapFileHeader)
	for _, k := range keys {
		fmt.Fprintf(&b, "%s %s\n", k, entries[k])
	}
	return WriteFileAtomic(path, []byte(b.String()))
}

// WriteFileAtomic writes data to a temporary file next to path and renames it into place.
func WriteFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// formatDuration renders a duration in HAProxy's time format (milliseconds, no fractions).
func formatDuration(d time.Duration) string {
	ms := d.Milliseconds()
	switch {
	case ms <= 0:
		return "0"
	case ms%1000 == 0:
		return fmt.Sprintf("%ds", ms/1000)
	default:
		return fmt.Sprintf("%dms", ms)
	}
}
