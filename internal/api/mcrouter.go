package api

import (
	"net/http"

	"github.com/kobblestoneio/obsidian/internal/routes"
)

// mcRouterRoute is a route in mc-router's GET /routes.
type mcRouterRoute struct {
	Backend string `json:"backend"`
	// ScalingTarget is part of mc-router's model; obsidian does not scale backends.
	ScalingTarget string `json:"scalingTarget"`
}

type mcRouterCreateRoute struct {
	ServerAddress string `json:"serverAddress"`
	Backend       string `json:"backend"`
}

type mcRouterDefaultRoute struct {
	Backend string `json:"backend"`
}

// registerMCRouter adds the endpoints compatible with mc-router's API. Like the native API, they change the api
// provider's table and read the merged one. They keep mc-router's request and response bodies, and answer
// errors in plain text.
func registerMCRouter(mux *http.ServeMux, table, merged *routes.Table) {
	mux.HandleFunc("GET /routes", func(w http.ResponseWriter, r *http.Request) {
		all, _ := merged.Snapshot()
		out := make(map[string]mcRouterRoute, len(all))
		for host, backend := range all {
			out[host] = mcRouterRoute{Backend: backend}
		}
		writeJSON(w, http.StatusOK, out)
	})

	mux.HandleFunc("POST /routes", func(w http.ResponseWriter, r *http.Request) {
		var req mcRouterCreateRoute
		if err := readJSON(w, r, &req); err != nil {
			http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := table.Set(req.ServerAddress, req.Backend); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
	})

	mux.HandleFunc("DELETE /routes/{serverAddress}", func(w http.ResponseWriter, r *http.Request) {
		if !table.Delete(r.PathValue("serverAddress")) {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("GET /defaultRoute", func(w http.ResponseWriter, r *http.Request) {
		_, fallback := merged.Snapshot()
		writeJSON(w, http.StatusOK, mcRouterDefaultRoute{Backend: fallback})
	})

	mux.HandleFunc("POST /defaultRoute", func(w http.ResponseWriter, r *http.Request) {
		var req mcRouterDefaultRoute
		if err := readJSON(w, r, &req); err != nil {
			http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := table.SetDefault(req.Backend); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
}
