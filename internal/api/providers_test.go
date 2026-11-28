package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/kobblestoneio/obsidian/internal/providers"
	"github.com/kobblestoneio/obsidian/internal/routes"
	"github.com/kobblestoneio/obsidian/internal/webhooks"
)

// TestProviderRoutes checks the API over merged routes: reads show every provider's routes with their source,
// writes go to the api provider, and routes from other providers can't be removed through the API.
func TestProviderRoutes(t *testing.T) {
	apiTable, merged := routes.NewTable(), routes.NewTable()
	apiHooks, mergedHooks := webhooks.NewStore(), webhooks.NewStore()
	agg := &providers.Aggregator{Table: merged, Webhooks: mergedHooks, Order: []string{"api", "k8s"}}
	agg.Update("k8s", providers.State{
		Routes:   map[string]string{"srv2.example.com": "srv2.minecraft.svc.cluster.local"},
		Default:  "srv3.minecraft.svc.cluster.local",
		Webhooks: []webhooks.Webhook{{ID: "k8s", URL: "https://hooks.example.com/k8s"}},
	})
	// Feed the api provider's table into the aggregator, as the APIProvider does in the app.
	sync := func() {
		all, fallback := apiTable.Snapshot()
		agg.Update("api", providers.State{Routes: all, Default: fallback, Webhooks: apiHooks.List()})
	}
	sync()
	h, _, _ := newHandler(Options{
		Table: apiTable, Effective: merged, Sources: agg,
		Webhooks: apiHooks, EffectiveWebhooks: mergedHooks, MCRouter: true,
	})

	if rec := do(t, h, http.MethodPut, "/api/v1/routes/srv1.example.com", `{"backend": "10.0.0.5"}`); rec.Code != http.StatusCreated {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body)
	}
	sync()

	var list RouteList
	rec := do(t, h, http.MethodGet, "/api/v1/routes", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Routes) != 2 || list.Routes[0].Source != "api" || list.Routes[1].Hostname != "srv2.example.com" || list.Routes[1].Source != "k8s" {
		t.Errorf("routes = %+v", list.Routes)
	}

	if rec := do(t, h, http.MethodDelete, "/api/v1/routes/srv2.example.com", ""); rec.Code != http.StatusConflict {
		t.Errorf("DELETE kubernetes route = %d %s, want 409", rec.Code, rec.Body)
	}
	if rec := do(t, h, http.MethodDelete, "/api/v1/routes/nope.example.com", ""); rec.Code != http.StatusNotFound {
		t.Errorf("DELETE unknown route = %d, want 404", rec.Code)
	}
	if rec := do(t, h, http.MethodDelete, "/api/v1/default-route", ""); rec.Code != http.StatusConflict {
		t.Errorf("DELETE kubernetes default route = %d, want 409", rec.Code)
	}
	if rec := do(t, h, http.MethodDelete, "/api/v1/webhooks/k8s", ""); rec.Code != http.StatusConflict {
		t.Errorf("DELETE kubernetes webhook = %d, want 409", rec.Code)
	}

	var def DefaultRoute
	_ = json.Unmarshal(do(t, h, http.MethodGet, "/api/v1/default-route", "").Body.Bytes(), &def)
	if def.Backend != "srv3.minecraft.svc.cluster.local:25565" || def.Source != "k8s" {
		t.Errorf("default = %+v", def)
	}

	// mc-router's GET /routes also shows the merged routes.
	var mc map[string]mcRouterRoute
	_ = json.Unmarshal(do(t, h, http.MethodGet, "/routes", "").Body.Bytes(), &mc)
	if len(mc) != 2 {
		t.Errorf("mc-router routes = %+v", mc)
	}

	// The api provider is first in the order, so a route set through the API overrides kubernetes' route.
	do(t, h, http.MethodPut, "/api/v1/routes/srv2.example.com", `{"backend": "10.0.0.6"}`)
	sync()
	var rt Route
	_ = json.Unmarshal(do(t, h, http.MethodGet, "/api/v1/routes/srv2.example.com", "").Body.Bytes(), &rt)
	if rt.Backend != "10.0.0.6:25565" || rt.Source != "api" {
		t.Errorf("overridden route = %+v", rt)
	}
}

// TestReadOnly checks that without the api provider, reads work and every change is rejected.
func TestReadOnly(t *testing.T) {
	merged := routes.NewTable()
	_ = merged.Set("srv1.example.com", "10.0.0.5")
	h, _, _ := newHandler(Options{Effective: merged, ReadOnly: true, MCRouter: true, Webhooks: webhooks.NewStore()})

	if rec := do(t, h, http.MethodGet, "/api/v1/routes/srv1.example.com", ""); rec.Code != http.StatusOK {
		t.Errorf("GET = %d", rec.Code)
	}
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPut, "/api/v1/routes/srv2.example.com", `{"backend": "10.0.0.6"}`},
		{http.MethodPut, "/api/v1/routes", `{"routes": []}`},
		{http.MethodDelete, "/api/v1/routes/srv1.example.com", ""},
		{http.MethodPut, "/api/v1/default-route", `{"backend": "10.0.0.7"}`},
		{http.MethodPut, "/api/v1/webhooks/x", `{"url": "https://hooks.example.com/x"}`},
		{http.MethodPost, "/routes", `{"serverAddress": "srv2.example.com", "backend": "10.0.0.6"}`},
		{http.MethodDelete, "/routes/srv1.example.com", ""},
		{http.MethodPost, "/defaultRoute", `{"backend": "10.0.0.7"}`},
	} {
		if rec := do(t, h, c.method, c.path, c.body); rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s = %d, want 405", c.method, c.path, rec.Code)
		}
	}
	if b, _ := merged.Get("srv1.example.com"); b != "10.0.0.5:25565" {
		t.Errorf("route changed to %q", b)
	}
}
