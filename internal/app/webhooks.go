package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/kobblestoneio/obsidian/internal/config"
	"github.com/kobblestoneio/obsidian/internal/haproxy"
	"github.com/kobblestoneio/obsidian/internal/routes"
	"github.com/kobblestoneio/obsidian/internal/webhooks"
)

// initialWebhooks returns the webhooks from the mc-router compatible flags and --webhooks-file.
func initialWebhooks(cfg *config.Config) ([]webhooks.Webhook, error) {
	var list []webhooks.Webhook
	if cfg.WebhooksFile != "" {
		b, err := os.ReadFile(cfg.WebhooksFile)
		if err != nil {
			return nil, fmt.Errorf("webhooks file: %w", err)
		}
		var f struct {
			Webhooks []webhooks.Webhook `json:"webhooks"`
		}
		if err := json.Unmarshal(b, &f); err != nil {
			return nil, fmt.Errorf("webhooks file %s: %w", cfg.WebhooksFile, err)
		}
		list = f.Webhooks
	}
	if cfg.WebhookURL != "" {
		if slices.ContainsFunc(list, func(w webhooks.Webhook) bool { return w.ID == webhooks.MCRouterID }) {
			return nil, fmt.Errorf("webhooks file: id %q is taken by --webhook-url", webhooks.MCRouterID)
		}
		list = append(list, webhooks.Webhook{
			ID:         webhooks.MCRouterID,
			URL:        cfg.WebhookURL,
			Format:     webhooks.FormatMCRouter,
			Events:     cfg.WebhookEvents,
			Headers:    cfg.WebhookHeaders,
			Timeout:    webhooks.Duration(cfg.WebhookTimeout),
			LoginsOnly: cfg.WebhookRequireUser,
		})
	}
	return list, nil
}

// webhookSync writes the webhook config for HAProxy and makes it reload the file after every change.
type webhookSync struct {
	store   *webhooks.Store
	files   haproxy.Files
	runtime *haproxy.Runtime
	log     *slog.Logger
}

// writeConfig writes the current webhooks; HAProxy loads the file at startup.
func (w *webhookSync) writeConfig() error {
	return haproxy.WriteFileAtomic(w.files.WebhooksConf(), webhooks.RenderLua(w.store.List()))
}

func (w *webhookSync) run(ctx context.Context) {
	var retry <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.store.Changed():
		case <-retry:
		}
		retry = nil
		if err := w.reload(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			w.log.Error("applying webhooks failed, retrying", "error", err)
			retry = time.After(time.Second)
		}
	}
}

func (w *webhookSync) reload(ctx context.Context) error {
	if err := w.writeConfig(); err != nil {
		return err
	}
	out, err := w.runtime.Exec(ctx, "obsidian webhooks reload")
	if err != nil {
		return err
	}
	if out = strings.TrimSpace(out); !strings.HasPrefix(out, "ok") {
		return fmt.Errorf("haproxy: %s", out)
	}
	w.log.Info("webhooks applied", "webhooks", len(w.store.List()))
	return nil
}

// routeEvents forwards route table changes to HAProxy, which sends them to the webhooks that want them.
type routeEvents struct {
	ch      chan routes.Change
	store   *webhooks.Store
	runtime *haproxy.Runtime
	log     *slog.Logger
}

func newRouteEvents(store *webhooks.Store, runtime *haproxy.Runtime, log *slog.Logger) *routeEvents {
	return &routeEvents{ch: make(chan routes.Change, 1024), store: store, runtime: runtime, log: log}
}

// push queues a change without blocking; it is the route table's OnChange callback.
func (r *routeEvents) push(c routes.Change) {
	select {
	case r.ch <- c:
	default:
		r.log.Warn("route event dropped, too many pending", "host", c.Host, "action", c.Action)
	}
}

// routeEventNames are the webhook events that route changes produce, in both formats.
var routeEventNames = []string{
	"route.created", "route.updated", "route.deleted", "default-route.set", "default-route.deleted",
	"route-added", "route-removed", "default-route-set", "default-route-removed",
}

func (r *routeEvents) wanted() bool {
	for _, w := range r.store.List() {
		for _, e := range w.Events {
			if slices.Contains(routeEventNames, e) {
				return true
			}
		}
	}
	return false
}

// run sends the queued changes once HAProxy is ready; call it after waitReady.
func (r *routeEvents) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case c := <-r.ch:
			if !r.wanted() {
				continue
			}
			cmd := fmt.Sprintf("obsidian event route %s %s %s", c.Action, c.Host, c.Backend)
			if c.Default {
				cmd = fmt.Sprintf("obsidian event default-route %s %s", c.Action, c.Backend)
			}
			out, err := r.runtime.Exec(ctx, cmd)
			if err == nil && strings.TrimSpace(out) != "ok" {
				err = fmt.Errorf("haproxy: %s", strings.TrimSpace(out))
			}
			if err != nil && ctx.Err() == nil {
				r.log.Warn("route event not sent", "host", c.Host, "action", c.Action, "error", err)
			}
		}
	}
}

// sendIdle passes a route.idle event to HAProxy, which sends it to the webhooks that want it.
func sendIdle(ctx context.Context, runtime *haproxy.Runtime, key, backend string, idle time.Duration) error {
	out, err := runtime.Exec(ctx, fmt.Sprintf("obsidian event route idle %s %s %d", key, backend, idle.Milliseconds()))
	if err != nil {
		return err
	}
	if out = strings.TrimSpace(out); out != "ok" {
		return fmt.Errorf("haproxy: %s", out)
	}
	return nil
}
