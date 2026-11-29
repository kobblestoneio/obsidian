package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kobblestoneio/obsidian/internal/haproxy"
	"github.com/kobblestoneio/obsidian/internal/router"
	"github.com/kobblestoneio/obsidian/internal/routes"
)

// Route is a route of the native API.
type Route struct {
	Hostname string `json:"hostname"`
	Backend  string `json:"backend"`
	// Sleep and Wake are the route's options.
	routes.Options
	// Source is the name of the provider the route comes from, as configured; ignored in requests.
	Source string       `json:"source,omitempty"`
	Status *RouteStatus `json:"status,omitempty"`
}

// RouteStatus is the read-only state of a route; ignored in requests.
type RouteStatus struct {
	// Applied reports whether HAProxy routes new connections to this backend yet.
	Applied bool `json:"applied"`
	// Connections is the number of open connections through the route; null when HAProxy could not be asked.
	Connections *int `json:"connections"`
	// Players is the number of players online through the route (logins and transfers that reached the
	// server); null when HAProxy could not be asked.
	Players *int `json:"players"`
}

// DefaultRoute is the backend for hostnames without a route.
type DefaultRoute struct {
	Backend string `json:"backend"`
	routes.Options
	Source string       `json:"source,omitempty"`
	Status *RouteStatus `json:"status,omitempty"`
}

// RouteList is the body of GET and PUT /api/v1/routes.
type RouteList struct {
	Routes []Route `json:"routes"`
}

type routeInput struct {
	Hostname string `json:"hostname"`
	Backend  string `json:"backend"`
	routes.Options
}

// v1 writes to the api provider's table and reads the merged table of all providers.
type v1 struct {
	table   *routes.Table
	merged  *routes.Table
	sources Sources
	apiName string
	status  Status
}

func registerV1(mux *http.ServeMux, o Options) {
	a := &v1{table: o.Table, merged: o.Effective, sources: o.Sources, apiName: o.APIProvider, status: o.Status}
	mux.HandleFunc("GET /api/v1/routes", a.listRoutes)
	mux.HandleFunc("PUT /api/v1/routes", a.replaceRoutes)
	mux.HandleFunc("GET /api/v1/routes/{hostname}", a.getRoute)
	mux.HandleFunc("PUT /api/v1/routes/{hostname}", a.putRoute)
	mux.HandleFunc("DELETE /api/v1/routes/{hostname}", a.deleteRoute)
	mux.HandleFunc("GET /api/v1/default-route", a.getDefault)
	mux.HandleFunc("PUT /api/v1/default-route", a.putDefault)
	mux.HandleFunc("DELETE /api/v1/default-route", a.deleteDefault)
	mux.HandleFunc("/api/v1/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "no such endpoint: "+r.Method+" "+r.URL.Path)
	})
}

// statusView snapshots what HAProxy holds and its connection counts, for building route statuses.
type statusView struct {
	applied     map[string]string
	fallback    string
	known       bool
	connections map[string]int // nil when unavailable
	players     map[string]int // nil when unavailable
}

func (a *v1) view(ctx context.Context) statusView {
	var v statusView
	v.applied, v.fallback, v.known = a.status.Applied()
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if c, err := a.status.Connections(ctx); err == nil {
		v.connections = c
	}
	if p, err := a.status.Players(ctx); err == nil {
		v.players = p
	}
	return v
}

func (v statusView) route(host, backend string) *RouteStatus {
	return &RouteStatus{
		Applied:     v.known && v.applied[host] == router.Encode(backend),
		Connections: count(v.connections, host),
		Players:     count(v.players, host),
	}
}

func (v statusView) defaultRoute(backend string) *RouteStatus {
	return &RouteStatus{
		Applied:     v.known && v.fallback == router.Encode(backend),
		Connections: count(v.connections, haproxy.DefaultRouteKey),
		Players:     count(v.players, haproxy.DefaultRouteKey),
	}
}

func count(m map[string]int, key string) *int {
	if m == nil {
		return nil
	}
	n := m[key]
	return &n
}

// source returns the provider of a merged route.
func (a *v1) source(host string) string {
	if a.sources == nil {
		return ""
	}
	p, _ := a.sources.Source(host)
	return p
}

func (a *v1) defaultSource() string {
	if a.sources == nil {
		return ""
	}
	p, _ := a.sources.DefaultSource()
	return p
}

// managedElsewhere answers 409 for an entry that exists, but not in the api provider, so the API can't remove it.
func managedElsewhere(w http.ResponseWriter, what, source string) {
	writeError(w, http.StatusConflict, "managed_by_provider", what+" is managed by the "+source+" provider; change it there")
}

func (a *v1) listRoutes(w http.ResponseWriter, r *http.Request) {
	all, _ := a.merged.Snapshot()
	opts, _ := a.merged.Options()
	v := a.view(r.Context())
	list := RouteList{Routes: make([]Route, 0, len(all))}
	for host, backend := range all {
		list.Routes = append(list.Routes, Route{Hostname: host, Backend: backend, Options: opts[host], Source: a.source(host), Status: v.route(host, backend)})
	}
	slices.SortFunc(list.Routes, func(x, y Route) int { return strings.Compare(x.Hostname, y.Hostname) })
	writeJSON(w, http.StatusOK, list)
}

func (a *v1) replaceRoutes(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Routes []routeInput `json:"routes"`
	}
	if err := readJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON: "+err.Error())
		return
	}
	if req.Routes == nil {
		writeError(w, http.StatusBadRequest, "invalid_request", `missing "routes"; send "routes": [] to remove all routes`)
		return
	}
	next := make(map[string]string, len(req.Routes))
	nextOpts := map[string]routes.Options{}
	for _, rt := range req.Routes {
		host, err := routes.NormalizeHost(rt.Hostname)
		if err != nil {
			writeTableError(w, err)
			return
		}
		if _, dup := next[host]; dup {
			writeTableError(w, &routes.DuplicateHostError{Host: host})
			return
		}
		next[host] = rt.Backend
		nextOpts[host] = rt.Options
	}
	if err := a.table.ReplaceRoutes(next, nextOpts); err != nil {
		writeTableError(w, err)
		return
	}
	a.listRoutes(w, r)
}

func (a *v1) getRoute(w http.ResponseWriter, r *http.Request) {
	host, ok := a.hostname(w, r)
	if !ok {
		return
	}
	backend, opts, found := a.merged.GetRoute(host)
	if !found {
		writeError(w, http.StatusNotFound, "not_found", "no route for "+host)
		return
	}
	writeJSON(w, http.StatusOK, Route{Hostname: host, Backend: backend, Options: opts, Source: a.source(host), Status: a.view(r.Context()).route(host, backend)})
}

func (a *v1) putRoute(w http.ResponseWriter, r *http.Request) {
	host, ok := a.hostname(w, r)
	if !ok {
		return
	}
	var req routeInput
	if err := readJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON: "+err.Error())
		return
	}
	if req.Hostname != "" {
		if h, err := routes.NormalizeHost(req.Hostname); err != nil || h != host {
			writeError(w, http.StatusBadRequest, "hostname_mismatch", "hostname in the body differs from the path; it can be left out")
			return
		}
	}
	// The api provider has the highest priority, so a route set here overrides one from another provider.
	_, existed := a.table.Get(host)
	if err := a.table.SetRoute(host, req.Backend, req.Options); err != nil {
		writeTableError(w, err)
		return
	}
	backend, opts, _ := a.table.GetRoute(host)
	status := http.StatusOK
	if !existed {
		status = http.StatusCreated
	}
	writeJSON(w, status, Route{Hostname: host, Backend: backend, Options: opts, Source: a.apiName, Status: a.view(r.Context()).route(host, backend)})
}

func (a *v1) deleteRoute(w http.ResponseWriter, r *http.Request) {
	host, ok := a.hostname(w, r)
	if !ok {
		return
	}
	if !a.table.Delete(host) {
		if _, found := a.merged.Get(host); found {
			managedElsewhere(w, "route "+host, a.source(host))
			return
		}
		writeError(w, http.StatusNotFound, "not_found", "no route for "+host)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *v1) getDefault(w http.ResponseWriter, r *http.Request) {
	fallback, opts := a.merged.GetDefault()
	if fallback == "" {
		writeError(w, http.StatusNotFound, "not_found", "no default route")
		return
	}
	writeJSON(w, http.StatusOK, DefaultRoute{Backend: fallback, Options: opts, Source: a.defaultSource(), Status: a.view(r.Context()).defaultRoute(fallback)})
}

func (a *v1) putDefault(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Backend string `json:"backend"`
		routes.Options
	}
	if err := readJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON: "+err.Error())
		return
	}
	if req.Backend == "" {
		writeError(w, http.StatusBadRequest, "invalid_backend", "backend is required; use DELETE to remove the default route")
		return
	}
	_, before := a.table.Snapshot()
	if err := a.table.SetDefaultRoute(req.Backend, req.Options); err != nil {
		writeTableError(w, err)
		return
	}
	fallback, opts := a.table.GetDefault()
	status := http.StatusOK
	if before == "" {
		status = http.StatusCreated
	}
	writeJSON(w, status, DefaultRoute{Backend: fallback, Options: opts, Source: a.apiName, Status: a.view(r.Context()).defaultRoute(fallback)})
}

func (a *v1) deleteDefault(w http.ResponseWriter, r *http.Request) {
	if _, fallback := a.table.Snapshot(); fallback == "" {
		if _, merged := a.merged.Snapshot(); merged != "" {
			managedElsewhere(w, "the default route", a.defaultSource())
			return
		}
		writeError(w, http.StatusNotFound, "not_found", "no default route")
		return
	}
	_ = a.table.SetDefault("")
	w.WriteHeader(http.StatusNoContent)
}

// hostname reads and normalizes the {hostname} path value.
func (a *v1) hostname(w http.ResponseWriter, r *http.Request) (string, bool) {
	host, err := routes.NormalizeHost(r.PathValue("hostname"))
	if err != nil {
		writeTableError(w, err)
		return "", false
	}
	return host, true
}

func writeTableError(w http.ResponseWriter, err error) {
	var dup *routes.DuplicateHostError
	switch {
	case errors.As(err, &dup):
		writeError(w, http.StatusBadRequest, "duplicate_hostname", err.Error())
	case errors.Is(err, routes.ErrInvalidHost):
		writeError(w, http.StatusBadRequest, "invalid_hostname", err.Error())
	case errors.Is(err, routes.ErrInvalidBackend):
		writeError(w, http.StatusBadRequest, "invalid_backend", err.Error())
	case errors.Is(err, routes.ErrInvalidOptions):
		writeError(w, http.StatusBadRequest, "invalid_options", err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
	}
}
