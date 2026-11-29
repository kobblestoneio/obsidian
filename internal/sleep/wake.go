package sleep

import (
	"bytes"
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

// RenderWakeLua renders the routes with the wake option as the Lua table sleep.lua loads, keyed by route key
// (hostname or "@default"). Texts are written as Lua string literals, so configuration cannot inject code.
//
// Holds are capped at maxHold (when not 0): HAProxy's client timeout (--idle-timeout) also runs while a login
// waits, and tcp-request rules cannot change it.
func RenderWakeLua(t *routes.Table, maxHold time.Duration) []byte {
	all, fallback := t.Snapshot()
	opts, defOpts := t.Options()
	wake := map[string]*routes.Wake{}
	for host, o := range opts {
		if _, ok := all[host]; ok && o.Wake != nil {
			wake[host] = o.Wake
		}
	}
	if fallback != "" && defOpts.Wake != nil {
		wake[haproxy.DefaultRouteKey] = defOpts.Wake
	}
	var b strings.Builder
	b.WriteString("-- Written by obsidian; read by sleep.lua (\"obsidian wake reload\").\nreturn {\n  routes = {\n")
	for _, key := range slices.Sorted(maps.Keys(wake)) {
		w := wake[key]
		hold := time.Duration(w.Hold)
		if maxHold > 0 && hold > maxHold {
			hold = maxHold
		}
		fmt.Fprintf(&b, "    [%s] = { hold = %d, motd = %s, message = %s },\n", webhooks.LuaString(key),
			hold.Milliseconds(), webhooks.LuaString(w.MOTD), webhooks.LuaString(w.Message))
	}
	b.WriteString("  },\n}\n")
	return []byte(b.String())
}

// Executor runs a command on HAProxy's runtime socket.
type Executor interface {
	Exec(ctx context.Context, command string) (string, error)
}

// WakeSync writes the wake configuration and makes HAProxy read it again whenever it changes.
type WakeSync struct {
	Table   *routes.Table
	Path    string // haproxy.Files.WakeConf
	Runtime Executor
	Log     *slog.Logger
	// MaxHold caps the routes' hold times; see RenderWakeLua.
	MaxHold time.Duration

	changed <-chan struct{}
	written []byte
}

// WriteConfig writes the current configuration; HAProxy loads the file at startup. Call it before HAProxy
// starts, and before Run.
func (s *WakeSync) WriteConfig() error {
	s.changed = s.Table.Watch()
	conf := RenderWakeLua(s.Table, s.MaxHold)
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
	conf := RenderWakeLua(s.Table, s.MaxHold)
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
