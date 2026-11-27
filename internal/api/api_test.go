package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kobblestoneio/obsidian/internal/routes"
)

func do(t *testing.T, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

// The requests below are the ones the Kobblestone operator sends to mc-router (Services/RouterApi.cs).
func TestMcRouterCompatibleRoutes(t *testing.T) {
	table := routes.NewTable()
	h := Handler(table, func() bool { return true })

	if rec := do(t, h, "POST", "/routes", `{"serverAddress":"Play.Example.com","backend":"mc.default.svc:25565"}`); rec.Code != http.StatusCreated {
		t.Fatalf("POST /routes = %d %s", rec.Code, rec.Body)
	}
	rec := do(t, h, "GET", "/routes", "")
	if want := `{"play.example.com":{"backend":"mc.default.svc:25565","scalingTarget":""}}`; strings.TrimSpace(rec.Body.String()) != want {
		t.Errorf("GET /routes = %s", rec.Body)
	}
	if rec := do(t, h, "DELETE", "/routes/play.example.com", ""); rec.Code != http.StatusOK {
		t.Errorf("DELETE = %d", rec.Code)
	}
	if rec := do(t, h, "DELETE", "/routes/play.example.com", ""); rec.Code != http.StatusNotFound {
		t.Errorf("second DELETE = %d, want 404", rec.Code)
	}
	if rec := do(t, h, "POST", "/routes", `{"serverAddress":"bad host","backend":"mc"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("invalid host = %d, want 400", rec.Code)
	}
	if rec := do(t, h, "POST", "/defaultRoute", `{"backend":"lobby"}`); rec.Code != http.StatusOK {
		t.Errorf("POST /defaultRoute = %d", rec.Code)
	}
	if _, def := table.Snapshot(); def != "lobby:25565" {
		t.Errorf("default = %q", def)
	}
}

func TestHealthz(t *testing.T) {
	if rec := do(t, Handler(routes.NewTable(), func() bool { return false }), "GET", "/healthz", ""); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("healthz = %d, want 503", rec.Code)
	}
}
