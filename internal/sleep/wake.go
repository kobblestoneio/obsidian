package sleep

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/kobblestoneio/obsidian/internal/haproxy"
	"github.com/kobblestoneio/obsidian/internal/routes"
	"github.com/kobblestoneio/obsidian/internal/webhooks"
)

// RenderWakeLua renders the routes sleep.lua acts on as the Lua table it loads, keyed by route key (hostname or
// "@default"): routes with the wake option, and routes with an offline MOTD. Texts are written as Lua string
// literals, so configuration cannot inject code.
//
// A route's offline MOTD is its own, else the instance's (WakeDefaults.OfflineMOTD, --offline-motd); routes with
// the wake option fall back to routes.DefaultOfflineMOTD, others without one are left out. Holds are capped at
// MaxHold (when not 0): HAProxy's client timeout (--idle-timeout) also runs while a login waits, and tcp-request
// rules cannot change it.
func RenderWakeLua(t *routes.Table, d WakeDefaults) []byte {
	all, fallback := t.Snapshot()
	opts, defOpts := t.Options()
	entries := map[string]routes.Options{}
	for host := range all {
		entries[host] = opts[host]
	}
	if fallback != "" {
		entries[haproxy.DefaultRouteKey] = defOpts
	}
	var b strings.Builder
	b.WriteString("-- Written by obsidian; read by sleep.lua (\"obsidian wake reload\").\nreturn {\n  routes = {\n")
	for _, key := range slices.Sorted(maps.Keys(entries)) {
		o := entries[key]
		motd := cmp.Or(o.OfflineMOTD, d.OfflineMOTD)
		w := o.Wake
		if w == nil {
			if motd != "" {
				fmt.Fprintf(&b, "    [%s] = { wake = false, offline_motd = %s },\n", webhooks.LuaString(key),
					webhooks.LuaString(motd))
			}
			continue
		}
		hold := time.Duration(w.Hold)
		if d.MaxHold > 0 && hold > d.MaxHold {
			hold = d.MaxHold
		}
		fmt.Fprintf(&b, "    [%s] = { wake = true, hold = %d, offline_motd = %s, message = %s },\n",
			webhooks.LuaString(key), hold.Milliseconds(),
			webhooks.LuaString(cmp.Or(motd, routes.DefaultOfflineMOTD)),
			webhooks.LuaString(cmp.Or(w.Message, routes.DefaultMessage)))
	}
	b.WriteString("  },\n}\n")
	return []byte(b.String())
}

// WakeDefaults are the instance's settings for routes that leave them out.
type WakeDefaults struct {
	// OfflineMOTD is --offline-motd; empty gives only routes with the wake option an offline MOTD.
	OfflineMOTD string
	// MaxHold caps the routes' hold times; 0 means no cap.
	MaxHold time.Duration
}

// Executor runs a command on HAProxy's runtime socket.
type Executor interface {
	Exec(ctx context.Context, command string) (string, error)
}

// WakeSync writes the wake configuration and makes HAProxy read it again whenever it changes.
type WakeSync struct {
	Table    *routes.Table
	Path     string // haproxy.Files.WakeConf
	Runtime  Executor
	Log      *slog.Logger
	Defaults WakeDefaults

	changed <-chan struct{}
	written []byte
}

// WriteConfig writes the current configuration; HAProxy loads the file at startup. Call it before HAProxy
// starts, and before Run.
func (s *WakeSync) WriteConfig() error {
	s.changed = s.Table.Watch()
	conf := RenderWakeLua(s.Table, s.Defaults)
	if err := haproxy.WriteFileAtomic(s.Path, conf); err != nil {
		return err
	}
	s.written = conf
	return nil
}

// Run applies changes until ctx is cancelled; call it once HAProxy answers on its runtime socket.
func (s *WakeSync) Run(ctx context.Context) {
	var retry <-chan time.Time
	for {
		// Routes may have changed between WriteConfig and HAProxy's start.
		if err := s.apply(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			s.Log.Error("applying the wake config failed, retrying", "error", err)
			retry = time.After(time.Second)
		}
		select {
		case <-ctx.Done():
			return
		case <-s.changed:
		case <-retry:
		}
		retry = nil
	}
}

func (s *WakeSync) apply(ctx context.Context) error {
	conf := RenderWakeLua(s.Table, s.Defaults)
	if bytes.Equal(conf, s.written) {
		return nil
	}
	if err := haproxy.WriteFileAtomic(s.Path, conf); err != nil {
		return err
	}
	out, err := s.Runtime.Exec(ctx, "obsidian wake reload")
	if err != nil {
		return err
	}
	if out = strings.TrimSpace(out); !strings.HasPrefix(out, "ok") {
		return fmt.Errorf("haproxy: %s", out)
	}
	s.written = conf
	s.Log.Info("wake config applied", "result", out)
	return nil
}
