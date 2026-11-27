// Package api serves the management REST API. Its routes endpoints are compatible with mc-router's, so
// existing clients (such as the Kobblestone operator) can manage obsidian without changes.
package api

import (
	"encoding/json"
	"net/http"

	"github.com/kobblestoneio/obsidian/internal/routes"
)

// Route is the representation of a route in GET /routes.
type Route struct {
	Backend string `json:"backend"`
	// ScalingTarget is part of mc-router's model; obsidian does not scale backends (yet).
	ScalingTarget string `json:"scalingTarget"`
}

type createRoute struct {
	ServerAddress string `json:"serverAddress"`
	Backend       string `json:"backend"`
}

type defaultRoute struct {
	Backend string `json:"backend"`
}

// Handler returns the API handler. ready reports whether HAProxy is serving.
func Handler(table *routes.Table, ready func() bool) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /routes", func(w http.ResponseWriter, r *http.Request) {
		table, _ := table.Snapshot()
		out := make(map[string]Route, len(table))
		for host, backend := range table {
			out[host] = Route{Backend: backend}
		}
		writeJSON(w, http.StatusOK, out)
	})

	mux.HandleFunc("POST /routes", func(w http.ResponseWriter, r *http.Request) {
		var req createRoute
		if !readJSON(w, r, &req) {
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
		_, fallback := table.Snapshot()
		writeJSON(w, http.StatusOK, defaultRoute{Backend: fallback})
	})

	mux.HandleFunc("POST /defaultRoute", func(w http.ResponseWriter, r *http.Request) {
		var req defaultRoute
		if !readJSON(w, r, &req) {
			return
		}
		if err := table.SetDefault(req.Backend); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if !ready() {
			http.Error(w, "haproxy not ready", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})

	return mux
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	if err := dec.Decode(v); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
