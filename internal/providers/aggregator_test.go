package providers

import (
	"maps"
	"testing"

	"github.com/kobblestoneio/obsidian/internal/routes"
	"github.com/kobblestoneio/obsidian/internal/webhooks"
)

func TestAggregatorPriority(t *testing.T) {
	table := routes.NewTable()
	a := &Aggregator{Table: table, Webhooks: webhooks.NewStore(), Order: []string{"api", "gitops", "k8s"}}

	a.Update("k8s", State{Routes: map[string]string{"srv1.example.com": "srv1.mc.svc.cluster.local", "srv2.example.com": "srv2.mc.svc.cluster.local"}})
	a.Update("gitops", State{Routes: map[string]string{"srv2.example.com": "10.0.0.6"}, Default: "10.0.0.7"})
	a.Update("api", State{Routes: map[string]string{"SRV1.example.com.": "10.0.0.5"}})

	got, fallback := table.Snapshot()
	want := map[string]string{"srv1.example.com": "10.0.0.5:25565", "srv2.example.com": "10.0.0.6:25565"}
	if !maps.Equal(got, want) {
		t.Fatalf("routes = %v, want %v", got, want)
	}
	if fallback != "10.0.0.7:25565" {
		t.Errorf("default = %q", fallback)
	}
	if p, _ := a.Source("srv1.example.com"); p != "api" {
		t.Errorf("source of srv1 = %q, want api", p)
	}
	if p, _ := a.Source("srv2.example.com"); p != "gitops" {
		t.Errorf("source of srv2 = %q, want file", p)
	}
	if p, _ := a.DefaultSource(); p != "gitops" {
		t.Errorf("default source = %q, want file", p)
	}

	// The API drops its route: kubernetes' route for srv1 takes over.
	a.Update("api", State{Routes: map[string]string{}})
	if b, _ := table.Get("srv1.example.com"); b != "srv1.mc.svc.cluster.local:25565" {
		t.Errorf("srv1 after api removal = %q", b)
	}
	if p, _ := a.Source("srv1.example.com"); p != "k8s" {
		t.Errorf("source of srv1 after api removal = %q", p)
	}
}

func TestAggregatorIgnoresInvalidEntries(t *testing.T) {
	table := routes.NewTable()
	a := &Aggregator{Table: table}
	a.Update("k8s", State{Routes: map[string]string{"srv1.example.com": "10.0.0.5", "bad host!": "10.0.0.6", "srv3.example.com": "10.0.0.7:99999"}})
	got, _ := table.Snapshot()
	if !maps.Equal(got, map[string]string{"srv1.example.com": "10.0.0.5:25565"}) {
		t.Errorf("routes = %v", got)
	}
}

func TestAggregatorSynced(t *testing.T) {
	a := &Aggregator{Table: routes.NewTable()}
	a.Expect("api", "k8s")
	a.Update("api", State{})
	if a.Synced() {
		t.Fatal("synced before kubernetes reported")
	}
	a.Update("k8s", State{})
	if !a.Synced() {
		t.Fatal("not synced after all providers reported")
	}
}

func TestAggregatorWebhooks(t *testing.T) {
	store := webhooks.NewStore()
	a := &Aggregator{Table: routes.NewTable(), Webhooks: store, Order: []string{"api", "gitops"}}
	a.Update("gitops", State{Webhooks: []webhooks.Webhook{{ID: "stats", URL: "https://file.example.com/hook"}}})
	a.Update("api", State{Webhooks: []webhooks.Webhook{{ID: "stats", URL: "https://api.example.com/hook"}, {ID: "audit", URL: "https://api.example.com/audit"}}})
	if w, _ := store.Get("stats"); w.URL != "https://api.example.com/hook" {
		t.Errorf("stats = %+v, want the api's", w)
	}
	if len(store.List()) != 2 {
		t.Errorf("webhooks = %+v", store.List())
	}
	if p, _ := a.WebhookSource("stats"); p != "api" {
		t.Errorf("source = %q", p)
	}
}

// TestAggregatorConfiguredOrder checks that priority comes from the configured order, not from the provider
// type: here a kubernetes provider outranks the api, and two file providers rank against each other.
func TestAggregatorConfiguredOrder(t *testing.T) {
	table := routes.NewTable()
	a := &Aggregator{Table: table, Order: []string{"cluster", "panel", "api", "fallback"}}
	a.Update("api", State{Routes: map[string]string{"srv1.example.com": "10.0.0.1", "srv2.example.com": "10.0.0.1"}})
	a.Update("fallback", State{Routes: map[string]string{"srv2.example.com": "10.0.0.4", "srv3.example.com": "10.0.0.4"}})
	a.Update("panel", State{Routes: map[string]string{"srv3.example.com": "10.0.0.3"}})
	a.Update("cluster", State{Routes: map[string]string{"srv1.example.com": "10.0.0.2"}})

	want := map[string]string{"srv1.example.com": "cluster", "srv2.example.com": "api", "srv3.example.com": "panel"}
	for host, source := range want {
		if got, _ := a.Source(host); got != source {
			t.Errorf("source of %s = %q, want %q", host, got, source)
		}
	}
}
