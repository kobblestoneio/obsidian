// Package app wires the route table, HAProxy and the API together.
package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/kobblestoneio/obsidian/internal/api"
	"github.com/kobblestoneio/obsidian/internal/config"
	"github.com/kobblestoneio/obsidian/internal/cpulimit"
	"github.com/kobblestoneio/obsidian/internal/haproxy"
	"github.com/kobblestoneio/obsidian/internal/metrics"
	"github.com/kobblestoneio/obsidian/internal/providers"
	"github.com/kobblestoneio/obsidian/internal/router"
	"github.com/kobblestoneio/obsidian/internal/routes"
	"github.com/kobblestoneio/obsidian/internal/sleep"
	"github.com/kobblestoneio/obsidian/internal/webhooks"
)

// Run starts HAProxy and the management API and blocks until ctx is cancelled or HAProxy exits.
func Run(ctx context.Context, cfg *config.Config, log *slog.Logger) error {
	// The api provider: routes and webhooks from the flags, changed through the REST API.
	apiTable := routes.NewTable()
	for host, backend := range cfg.Mapping {
		if err := apiTable.Set(host, backend); err != nil {
			return fmt.Errorf("mapping: %w", err)
		}
	}
	if err := apiTable.SetDefault(cfg.Default); err != nil {
		return fmt.Errorf("default: %w", err)
	}
	apiHooks := webhooks.NewStore()
	initial, err := initialWebhooks(cfg)
	if err != nil {
		return err
	}
	if _, err := apiHooks.ReplaceAll(initial); err != nil {
		return err
	}

	pcfg := providers.DefaultConfig()
	if cfg.ProvidersConfig != "" {
		if pcfg, err = providers.LoadConfig(cfg.ProvidersConfig); err != nil {
			return err
		}
	}
	apiName, hasAPI := pcfg.API()
	if !hasAPI && (len(cfg.Mapping) > 0 || cfg.Default != "" || len(initial) > 0) {
		return errors.New("--mapping, --default and the webhook flags belong to the api provider, which the providers config does not include")
	}

	// The merged routes and webhooks of all providers, which HAProxy is synced from.
	table := routes.NewTable()
	hooks := webhooks.NewStore()
	agg := &providers.Aggregator{Table: table, Webhooks: hooks, Order: pcfg.Names(), Log: log.With("component", "providers")}
	list, err := pcfg.Build(apiTable, apiHooks, log)
	if err != nil {
		return err
	}
	agg.Expect(pcfg.Names()...)
	if hasAPI {
		// Apply the flags right away, so HAProxy starts with them in its map files as before.
		all, fallback := apiTable.Snapshot()
		agg.Update(apiName, providers.State{Routes: all, Default: fallback, Webhooks: apiHooks.List()})
	}
	log.Info("providers", "order", pcfg.Names())

	files := haproxy.Files{Dir: cfg.RunDir}
	if err := os.MkdirAll(files.Dir, 0o755); err != nil {
		return err
	}
	_ = os.Remove(files.RuntimeSocket()) // left over from a previous run
	p := params(cfg, files)
	if p.Threads == 0 {
		p.Threads = cpulimit.Threads()
	}
	rendered, err := haproxy.RenderConfig(p)
	if err != nil {
		return fmt.Errorf("render haproxy.cfg: %w", err)
	}
	if err := haproxy.WriteFileAtomic(files.Lua(), haproxy.LuaScript); err != nil {
		return err
	}
	if err := haproxy.WriteFileAtomic(files.WebhooksLua(), haproxy.WebhooksScript); err != nil {
		return err
	}
	if err := haproxy.WriteFileAtomic(files.SleepLua(), haproxy.SleepScript); err != nil {
		return err
	}
	if err := haproxy.WriteFileAtomic(files.Config(), []byte(rendered)); err != nil {
		return err
	}

	runtime := &haproxy.Runtime{Address: files.RuntimeSocket()}
	syncer := &router.Syncer{
		Table:      table,
		Files:      files,
		Runtime:    runtime,
		RetryDelay: time.Second,
		Log:        log.With("component", "router"),
	}
	if err := syncer.WriteFiles(); err != nil {
		return err
	}
	hookSync := &webhookSync{store: hooks, files: files, runtime: runtime, log: log.With("component", "webhooks")}
	if err := hookSync.writeConfig(); err != nil {
		return err
	}
	wakeSync := &sleep.WakeSync{
		Table: table, Path: files.WakeConf(), Runtime: runtime,
		Defaults: sleep.WakeDefaults{
			OfflineMOTD: cfg.OfflineMOTD,
			MaxHold:     cfg.IdleTimeout - time.Second,
		},
		Log: log.With("component", "wake")}
	if err := wakeSync.WriteConfig(); err != nil {
		return err
	}
	idle := &sleep.Watcher{
		Table:   table,
		Players: runtime.Players,
		Ping: func(ctx context.Context, backend, host string) bool {
			return sleep.Ping(ctx, backend, cmp.Or(host, "localhost"), cfg.UseProxyProtocol, 2*time.Second)
		},
		Idle: func(ctx context.Context, key, backend string, d time.Duration) error {
			return sendIdle(ctx, runtime, key, backend, d)
		},
		Log: log.With("component", "sleep"),
	}
	// Routes the providers report at startup are the starting state, not changes; only later ones become
	// webhook events.
	events := newRouteEvents(hooks, runtime, log.With("component", "webhooks"))
	table.OnChange(func(c routes.Change) {
		if agg.Synced() {
			events.push(c)
		}
	})
	if err := haproxy.Check(ctx, cfg.HAProxyBin, files.Config()); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	for _, p := range list {
		go func() {
			if err := p.Run(ctx, agg.Updater(p.Name())); err != nil {
				log.Error("provider failed", "provider", p.Name(), "error", err)
				cancel()
			}
		}()
	}

	go func() {
		// Routes posted before HAProxy is up are in the map files it loads; changes after that need the
		// runtime socket, so wait for it instead of failing the first update.
		if waitReady(ctx, runtime) {
			go hookSync.run(ctx)
			go wakeSync.Run(ctx)
			go idle.Run(ctx)
			go events.run(ctx)
			syncer.Run(ctx)
		}
	}()

	var srv *http.Server
	if cfg.APIBinding != "" {
		ready := func() bool {
			c, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			_, err := runtime.Exec(c, "show info")
			// Not ready until every provider delivered its routes, so a new pod gets no players before then.
			return err == nil && agg.Synced()
		}
		var token api.TokenSource
		switch {
		case cfg.APITokenFile != "":
			if token, err = api.FileToken(cfg.APITokenFile); err != nil {
				return err
			}
		case cfg.APIToken != "":
			token = api.StaticToken(cfg.APIToken)
		}
		handler := api.Handler(api.Options{
			Table:             apiTable,
			Effective:         table,
			Sources:           agg,
			APIProvider:       apiName,
			ReadOnly:          !hasAPI,
			Status:            status{syncer: syncer, runtime: runtime},
			Ready:             ready,
			Token:             token,
			Webhooks:          apiHooks,
			EffectiveWebhooks: hooks,
			Metrics: metrics.Handler(metrics.Sources{
				Table:    table,
				Syncer:   syncer,
				Webhooks: hooks,
				HAProxy:  runtime,
				Exporter: exporter(files.MetricsSocket()),
			}),
			Log:      log.With("component", "api").Error,
			MCRouter: cfg.MCRouterAPI,
		})
		srv = &http.Server{Addr: cfg.APIBinding, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
		ln, err := net.Listen("tcp", cfg.APIBinding)
		if err != nil {
			return fmt.Errorf("api: %w", err)
		}
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("api server failed", "error", err)
				cancel()
			}
		}()
		log.Info("api listening", "address", cfg.APIBinding, "authentication", token != nil, "mc_router_api", cfg.MCRouterAPI)
	}

	log.Info("starting haproxy", "port", cfg.Port, "threads", p.Threads, "max_connections", p.MaxConnections, "config", files.Config())
	err = haproxy.Run(ctx, cfg.HAProxyBin, files)
	cancel()
	if srv != nil {
		shutdownCtx, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		_ = srv.Shutdown(shutdownCtx)
	}
	return err
}

// exporter returns a function that fetches HAProxy's Prometheus exporter from its internal socket.
func exporter(socket string) func(context.Context) (io.ReadCloser, error) {
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socket)
			},
		},
	}
	return func(ctx context.Context) (io.ReadCloser, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://haproxy/metrics", nil)
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, fmt.Errorf("haproxy exporter: %s", resp.Status)
		}
		return resp.Body, nil
	}
}

// status answers the API's questions about HAProxy's state.
type status struct {
	syncer  *router.Syncer
	runtime *haproxy.Runtime
}

func (s status) Applied() (map[string]string, string, bool) { return s.syncer.Applied() }

func (s status) Connections(ctx context.Context) (map[string]int, error) {
	return s.runtime.Connections(ctx)
}

func (s status) Players(ctx context.Context) (map[string]int, error) { return s.runtime.Players(ctx) }

// waitReady polls the runtime API until HAProxy answers. It returns false when ctx is cancelled.
func waitReady(ctx context.Context, runtime *haproxy.Runtime) bool {
	for {
		c, cancel := context.WithTimeout(ctx, time.Second)
		_, err := runtime.Exec(c, "show info")
		cancel()
		if err == nil {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func params(cfg *config.Config, files haproxy.Files) haproxy.Params {
	return haproxy.Params{
		Listen:               fmt.Sprintf(":%d", cfg.Port),
		MetricsListen:        cfg.MetricsBinding,
		RuntimeSocket:        files.RuntimeSocket(),
		LuaFile:              files.Lua(),
		MetricsSocket:        files.MetricsSocket(),
		WebhooksScript:       files.WebhooksLua(),
		WebhooksConfig:       files.WebhooksConf(),
		SleepScript:          files.SleepLua(),
		WakeConfig:           files.WakeConf(),
		RoutesMap:            files.RoutesMap(),
		DefaultMap:           files.DefaultMap(),
		ReceiveProxyProtocol: cfg.ReceiveProxyProtocol,
		TrustedProxies:       cfg.TrustedProxies,
		UseProxyProtocol:     cfg.UseProxyProtocol,
		ClientsToAllow:       cfg.ClientsToAllow,
		ClientsToDeny:        cfg.ClientsToDeny,
		ConnectionRateLimit:  cfg.ConnectionRateLimit,
		MaxConnections:       cfg.MaxConnections,
		Threads:              cfg.Threads,
		DNSServers:           cfg.DNSServers,
		DNSFamily:            cfg.DNSFamily,
		DNSHold:              cfg.DNSHold,
		DNSStale:             cfg.DNSStale,
		DialTimeout:          cfg.BackendDialTimeout,
		HandshakeTimeout:     cfg.HandshakeTimeout,
		IdleTimeout:          cfg.IdleTimeout,
		ShutdownTimeout:      cfg.ShutdownTimeout,
	}
}
