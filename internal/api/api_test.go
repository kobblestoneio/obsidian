package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kobblestoneio/obsidian/internal/router"
	"github.com/kobblestoneio/obsidian/internal/routes"
	"github.com/kobblestoneio/obsidian/internal/webhooks"
)

// fakeStatus reports every route of the table as applied, with the given connections.
type fakeStatus struct {
	table       *routes.Table
	connections map[string]int
	players     map[string]int
	connErr     error
	unknown     bool
}

func (f *fakeStatus) Applied() (map[string]string, string, bool) {
	if f.unknown {
		return nil, "", false
	}
	all, fallback := f.table.Snapshot()
	applied := map[string]string{}
	for h, b := range all {
		applied[h] = router.Encode(b)
	}
	if fallback != "" {
		fallback = router.Encode(fallback)
	}
	return applied, fallback, true
}

func (f *fakeStatus) Connections(context.Context) (map[string]int, error) {
	return f.connections, f.connErr
}

func (f *fakeStatus) Players(context.Context) (map[string]int, error) {
	return f.players, f.connErr
}

func newHandler(o Options) (http.Handler, *routes.Table, *fakeStatus) {
	if o.Table == nil {
		o.Table = routes.NewTable()
	}
	st := &fakeStatus{table: o.Table, connections: map[string]int{}}
	if o.Status == nil {
		o.Status = st
	}
	if o.Ready == nil {
		o.Ready = func() bool { return true }
	}
	return Handler(o), o.Table, st
}

func do(t *testing.T, h http.Handler, method, path, body string, header ...string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	h.ServeHTTP(rec, req)
	return rec
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("decoding %s: %v", rec.Body, err)
	}
	return v
}

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	return decode[errorBody](t, rec).Error.Code
}

// The requests below are the ones the Kobblestone operator sends to mc-router (Services/RouterApi.cs).
func TestMcRouterCompatibleRoutes(t *testing.T) {
	h, table, _ := newHandler(Options{MCRouter: true})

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

func TestMcRouterAPICanBeDisabled(t *testing.T) {
	h, _, _ := newHandler(Options{MCRouter: false})
	if rec := do(t, h, "GET", "/routes", ""); rec.Code != http.StatusNotFound {
		t.Errorf("GET /routes = %d with the mc-router API disabled, want 404", rec.Code)
	}
	if rec := do(t, h, "GET", "/api/v1/routes", ""); rec.Code != http.StatusOK {
		t.Errorf("GET /api/v1/routes = %d", rec.Code)
	}
}

func TestV1Routes(t *testing.T) {
	h, _, st := newHandler(Options{})

	rec := do(t, h, "PUT", "/api/v1/routes/Survival.Example.com.", `{"backend":"10.0.0.5"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("PUT new route = %d %s", rec.Code, rec.Body)
	}
	route := decode[Route](t, rec)
	if route.Hostname != "survival.example.com" || route.Backend != "10.0.0.5:25565" || route.Status == nil || !route.Status.Applied {
		t.Errorf("created route = %+v", route)
	}
	if rec := do(t, h, "PUT", "/api/v1/routes/survival.example.com", `{"backend":"10.0.0.6"}`); rec.Code != http.StatusOK {
		t.Errorf("PUT existing route = %d, want 200", rec.Code)
	}

	st.connections["survival.example.com"] = 3
	route = decode[Route](t, do(t, h, "GET", "/api/v1/routes/survival.example.com", ""))
	if route.Backend != "10.0.0.6:25565" || route.Status.Connections == nil || *route.Status.Connections != 3 {
		t.Errorf("GET route = %+v %+v", route, route.Status)
	}

	// Without an answer from HAProxy the count is null; without a known applied state, applied is false.
	st.connErr = errors.New("socket gone")
	st.unknown = true
	route = decode[Route](t, do(t, h, "GET", "/api/v1/routes/survival.example.com", ""))
	if route.Status.Connections != nil || route.Status.Applied {
		t.Errorf("status without HAProxy = %+v", route.Status)
	}

	if rec := do(t, h, "DELETE", "/api/v1/routes/survival.example.com", ""); rec.Code != http.StatusNoContent {
		t.Errorf("DELETE = %d", rec.Code)
	}
	rec = do(t, h, "GET", "/api/v1/routes/survival.example.com", "")
	if rec.Code != http.StatusNotFound || errorCode(t, rec) != "not_found" {
		t.Errorf("GET deleted = %d %s", rec.Code, rec.Body)
	}
}

func TestV1ErrorCodes(t *testing.T) {
	h, _, _ := newHandler(Options{})
	for _, tc := range []struct {
		method, path, body string
		status             int
		code               string
	}{
		{"PUT", "/api/v1/routes/a.example", `{`, 400, "invalid_request"},
		{"PUT", "/api/v1/routes/bad%20host", `{"backend":"mc"}`, 400, "invalid_hostname"},
		{"PUT", "/api/v1/routes/a.example", `{"backend":"mc:0"}`, 400, "invalid_backend"},
		{"PUT", "/api/v1/routes/a.example", `{"hostname":"b.example","backend":"mc"}`, 400, "hostname_mismatch"},
		{"PUT", "/api/v1/routes", `{}`, 400, "invalid_request"},
		{"PUT", "/api/v1/routes", `{"routes":[{"hostname":"a.example","backend":"x"},{"hostname":"A.example.","backend":"y"}]}`, 400, "duplicate_hostname"},
		{"PUT", "/api/v1/default-route", `{"backend":""}`, 400, "invalid_backend"},
		{"GET", "/api/v1/default-route", ``, 404, "not_found"},
		{"DELETE", "/api/v1/default-route", ``, 404, "not_found"},
		{"GET", "/api/v1/nothing", ``, 404, "not_found"},
	} {
		rec := do(t, h, tc.method, tc.path, tc.body)
		if rec.Code != tc.status || rec.Header().Get("Content-Type") != "application/json" || errorCode(t, rec) != tc.code {
			t.Errorf("%s %s %s = %d %s, want %d %s", tc.method, tc.path, tc.body, rec.Code, rec.Body, tc.status, tc.code)
		}
	}
}

func TestV1ReplaceRoutes(t *testing.T) {
	h, table, _ := newHandler(Options{})
	_ = table.Set("old.example", "mc-old")

	rec := do(t, h, "PUT", "/api/v1/routes", `{"routes":[
		{"hostname":"b.example","backend":"mc-b"},
		{"hostname":"a.example","backend":"mc-a:25566"}
	]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/v1/routes = %d %s", rec.Code, rec.Body)
	}
	list := decode[RouteList](t, rec)
	if len(list.Routes) != 2 || list.Routes[0].Hostname != "a.example" || list.Routes[1].Backend != "mc-b:25565" {
		t.Errorf("routes = %+v", list.Routes)
	}
	if _, ok := table.Get("old.example"); ok {
		t.Error("old.example survived a full replace")
	}

	// An invalid entry rejects the whole request.
	rec = do(t, h, "PUT", "/api/v1/routes", `{"routes":[{"hostname":"c.example","backend":"mc-c"},{"hostname":"d.example","backend":"mc:0"}]}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("invalid replace = %d", rec.Code)
	}
	if all, _ := table.Snapshot(); len(all) != 2 || all["c.example"] != "" {
		t.Errorf("table changed by a rejected replace: %v", all)
	}

	if rec := do(t, h, "PUT", "/api/v1/routes", `{"routes":[]}`); rec.Code != http.StatusOK {
		t.Errorf("empty replace = %d", rec.Code)
	}
	if all, _ := table.Snapshot(); len(all) != 0 {
		t.Errorf("routes left after an empty replace: %v", all)
	}
}

func TestV1DefaultRoute(t *testing.T) {
	h, table, st := newHandler(Options{})
	if rec := do(t, h, "PUT", "/api/v1/default-route", `{"backend":"lobby"}`); rec.Code != http.StatusCreated {
		t.Fatalf("PUT default = %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "PUT", "/api/v1/default-route", `{"backend":"lobby2"}`); rec.Code != http.StatusOK {
		t.Errorf("PUT default again = %d, want 200", rec.Code)
	}
	st.connections["@default"] = 2
	def := decode[DefaultRoute](t, do(t, h, "GET", "/api/v1/default-route", ""))
	if def.Backend != "lobby2:25565" || !def.Status.Applied || *def.Status.Connections != 2 {
		t.Errorf("default = %+v %+v", def, def.Status)
	}
	if rec := do(t, h, "DELETE", "/api/v1/default-route", ""); rec.Code != http.StatusNoContent {
		t.Errorf("DELETE default = %d", rec.Code)
	}
	if _, fallback := table.Snapshot(); fallback != "" {
		t.Errorf("default left: %q", fallback)
	}
}

func TestAuthentication(t *testing.T) {
	h, _, _ := newHandler(Options{Token: StaticToken("s3cret"), MCRouter: true})
	for _, path := range []string{"/api/v1/routes", "/routes"} {
		rec := do(t, h, "GET", path, "")
		if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("GET %s without token = %d", path, rec.Code)
		}
		if rec := do(t, h, "GET", path, "", "Authorization", "Bearer wrong"); rec.Code != http.StatusUnauthorized {
			t.Errorf("GET %s with a wrong token = %d", path, rec.Code)
		}
		if rec := do(t, h, "GET", path, "", "Authorization", "Bearer s3cret"); rec.Code != http.StatusOK {
			t.Errorf("GET %s with the token = %d", path, rec.Code)
		}
	}
	for _, path := range []string{"/healthz", "/api/v1/openapi.yaml"} {
		if rec := do(t, h, "GET", path, ""); rec.Code != http.StatusOK {
			t.Errorf("GET %s without token = %d, want 200", path, rec.Code)
		}
	}
}

func TestHealthz(t *testing.T) {
	h, _, _ := newHandler(Options{Ready: func() bool { return false }})
	if rec := do(t, h, "GET", "/healthz", ""); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("healthz = %d, want 503", rec.Code)
	}
}

func TestOpenAPIDocument(t *testing.T) {
	h, _, _ := newHandler(Options{})
	rec := do(t, h, "GET", "/api/v1/openapi.yaml", "")
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), "openapi: 3.1.0") {
		t.Errorf("openapi.yaml = %d %.40s", rec.Code, rec.Body)
	}
	// Every native endpoint is documented.
	for _, path := range []string{"/api/v1/routes:", "/api/v1/routes/{hostname}:", "/api/v1/default-route:", "/api/v1/webhooks:", "/api/v1/webhooks/{id}:", "/healthz:"} {
		if !strings.Contains(rec.Body.String(), "\n  "+path+"\n") {
			t.Errorf("openapi.yaml does not document %s", path)
		}
	}
}

func TestWebhooksAPI(t *testing.T) {
	store := webhooks.NewStore()
	h, _, _ := newHandler(Options{Webhooks: store})

	rec := do(t, h, "PUT", "/api/v1/webhooks/stats", `{"url":"http://hooks.example.com/x","logins_only":true}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body)
	}
	got := decode[webhooks.Webhook](t, rec)
	if got.ID != "stats" || got.Format != webhooks.FormatObsidian || len(got.Events) != 3 || !got.LoginsOnly {
		t.Errorf("created = %+v", got)
	}
	if rec := do(t, h, "PUT", "/api/v1/webhooks/stats", `{"url":"http://hooks.example.com/y","timeout":"2s"}`); rec.Code != http.StatusOK {
		t.Errorf("replace = %d", rec.Code)
	}
	if w, _ := store.Get("stats"); w.URL != "http://hooks.example.com/y" || w.LoginsOnly {
		t.Errorf("replaced = %+v", w)
	}
	for _, tc := range []struct{ body, code string }{
		{`{"url":"http://x","format":"slack"}`, "invalid_webhook"},
		{`{"url":"http://x","events":["connect"]}`, "invalid_webhook"},
		{`{"id":"other","url":"http://x"}`, "id_mismatch"},
		{`{"url":"http://x","timeout":5}`, "invalid_request"},
	} {
		rec := do(t, h, "PUT", "/api/v1/webhooks/stats", tc.body)
		if rec.Code != http.StatusBadRequest || errorCode(t, rec) != tc.code {
			t.Errorf("PUT %s = %d %s, want %s", tc.body, rec.Code, rec.Body, tc.code)
		}
	}
	list := decode[WebhookList](t, do(t, h, "PUT", "/api/v1/webhooks", `{"webhooks":[{"id":"a","url":"http://a"},{"id":"b","url":"http://b","format":"mc-router"}]}`))
	if len(list.Webhooks) != 2 || list.Webhooks[1].Format != webhooks.FormatMCRouter {
		t.Errorf("bulk = %+v", list)
	}
	if rec := do(t, h, "DELETE", "/api/v1/webhooks/a", ""); rec.Code != http.StatusNoContent {
		t.Errorf("DELETE = %d", rec.Code)
	}
	if rec := do(t, h, "GET", "/api/v1/webhooks/a", ""); rec.Code != http.StatusNotFound {
		t.Errorf("GET deleted = %d", rec.Code)
	}
}

func TestV1RouteOptions(t *testing.T) {
	h, table, st := newHandler(Options{})
	st.players = map[string]int{"srv1.example.com": 2}
	rec := do(t, h, "PUT", "/api/v1/routes/srv1.example.com", `{"backend": "10.0.0.5", "wake": {"hold": "10s"}, "sleep": {"after": "15m"}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body)
	}
	got := decode[Route](t, rec)
	if got.Wake == nil || got.Wake.Hold != routes.Duration(10*time.Second) || got.Wake.MOTD != routes.DefaultMOTD || got.Sleep == nil {
		t.Errorf("PUT response = %+v", got)
	}
	if got.Status.Players == nil || *got.Status.Players != 2 {
		t.Errorf("players = %v", got.Status.Players)
	}
	if _, o, _ := table.GetRoute("srv1.example.com"); o.Sleep == nil || o.Wake == nil {
		t.Errorf("table options = %+v", o)
	}
	rec = do(t, h, "GET", "/api/v1/routes", "")
	if list := decode[RouteList](t, rec); len(list.Routes) != 1 || list.Routes[0].Wake == nil {
		t.Errorf("GET routes = %s", rec.Body)
	}

	rec = do(t, h, "PUT", "/api/v1/routes/srv1.example.com", `{"backend": "10.0.0.5", "wake": {"hold": "10m"}}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_options") {
		t.Errorf("invalid hold = %d %s", rec.Code, rec.Body)
	}

	rec = do(t, h, "PUT", "/api/v1/default-route", `{"backend": "localhost:25566", "sleep": {"after": "60s"}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("PUT default = %d %s", rec.Code, rec.Body)
	}
	rec = do(t, h, "GET", "/api/v1/default-route", "")
	if d := decode[DefaultRoute](t, rec); d.Sleep == nil || d.Sleep.After != routes.Duration(time.Minute) {
		t.Errorf("GET default = %s", rec.Body)
	}

	rec = do(t, h, "PUT", "/api/v1/routes", `{"routes": [{"hostname": "srv2.example.com", "backend": "10.0.0.6", "wake": {}}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT routes = %d %s", rec.Code, rec.Body)
	}
	if _, o, _ := table.GetRoute("srv2.example.com"); o.Wake == nil {
		t.Errorf("srv2 options = %+v", o)
	}
}
