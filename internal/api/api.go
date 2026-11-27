// Package api serves the management REST API: the native API under /api/v1, and optionally endpoints
// compatible with mc-router's API, so tools written for mc-router can manage obsidian.
package api

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"net/http"

	"github.com/kobblestoneio/obsidian/internal/routes"
	"github.com/kobblestoneio/obsidian/internal/webhooks"
)

//go:embed openapi.yaml
var openAPISpec []byte

// Status reports what HAProxy currently does with the routes.
type Status interface {
	// Applied returns the encoded map entries HAProxy holds (router.Encode) and whether that is known.
	Applied() (routes map[string]string, fallback string, known bool)
	// Connections returns the current connections per route key (hostname, or "@default").
	Connections(ctx context.Context) (map[string]int, error)
}

// Options configure the API handler.
type Options struct {
	Table  *routes.Table
	Status Status
	// Ready reports whether HAProxy is serving (GET /healthz).
	Ready func() bool
	// Token, when set, is required as "Authorization: Bearer <token>" on every endpoint except
	// /healthz and the OpenAPI document.
	Token TokenSource
	// Log receives errors of the token source; may be nil.
	Log func(msg string, args ...any)
	// MCRouter enables the mc-router compatible endpoints (/routes, /defaultRoute).
	MCRouter bool
	// Webhooks enables /api/v1/webhooks; may be nil.
	Webhooks *webhooks.Store
	// Metrics serves GET /metrics (Prometheus); may be nil.
	Metrics http.Handler
}

// Handler returns the API handler.
func Handler(o Options) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if !o.Ready() {
			http.Error(w, "haproxy not ready", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /api/v1/openapi.yaml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = w.Write(openAPISpec)
	})

	if o.Metrics != nil {
		mux.Handle("GET /metrics", o.Metrics)
	}
	if o.Webhooks != nil {
		registerWebhooks(mux, o.Webhooks)
	}
	registerV1(mux, o)
	if o.MCRouter {
		registerMCRouter(mux, o.Table)
	}
	return authenticate(o.Token, o.Log, mux)
}

func authenticate(token TokenSource, log func(string, ...any), next http.Handler) http.Handler {
	if token == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/api/v1/openapi.yaml" {
			next.ServeHTTP(w, r)
			return
		}
		t, err := token()
		if err != nil {
			// Fail closed: without a readable token, nothing is allowed.
			if log != nil {
				log("api token unavailable", "error", err)
			}
			writeError(w, http.StatusServiceUnavailable, "token_unavailable", "the API token could not be read")
			return
		}
		want := []byte("Bearer " + t)
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="obsidian"`)
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// readJSON decodes a request body of at most 1 MiB (enough for tens of thousands of routes).
func readJSON(w http.ResponseWriter, r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(v)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// errorBody is the error response of the native API.
type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, errorBody{Error: errorDetail{Code: code, Message: message}})
}
