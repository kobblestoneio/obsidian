package providers

import (
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/kobblestoneio/obsidian/internal/routes"
)

func TestDocumentRouteOptions(t *testing.T) {
	s, err := ParseDocument([]byte(`{
		"routes": {
			"srv1.example.com": "10.0.0.5:25565",
			"srv2.example.com": {"backend": "10.0.0.6", "wake": {"hold": "10s"}}
		},
		"default": {"backend": "localhost:25566", "sleep": {"after": "60s"}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if s.Routes["srv2.example.com"] != "10.0.0.6" || s.Options["srv2.example.com"].Wake.Hold != routes.Duration(10*time.Second) {
		t.Errorf("srv2 = %q %+v", s.Routes["srv2.example.com"], s.Options["srv2.example.com"])
	}
	if _, ok := s.Options["srv1.example.com"]; ok {
		t.Error("srv1 has options")
	}
	if s.Default != "localhost:25566" || s.DefaultOptions.Sleep.After != routes.Duration(time.Minute) {
		t.Errorf("default = %q %+v", s.Default, s.DefaultOptions)
	}
	// A plain default stays valid.
	if s, err := ParseDocument([]byte(`{"default": "10.0.0.7"}`)); err != nil || s.Default != "10.0.0.7" {
		t.Errorf("plain default: %q, %v", s.Default, err)
	}
	for _, bad := range []string{
		`{"routes": {"a.example.com": {"backend": "10.0.0.5", "sleeep": {}}}}`,
		`{"routes": {"a.example.com": {"backend": "10.0.0.5", "sleep": {}}}}`,
		`{"default": {"backend": "10.0.0.5", "wake": {"hold": "5m"}}}`,
		`{"routes": {"a.example.com": 5}}`,
	} {
		if _, err := ParseDocument([]byte(bad)); err == nil {
			t.Errorf("%s: no error", bad)
		}
	}
}

func TestDiscoveredOptions(t *testing.T) {
	keys := map[string]string{
		Key("x", KeyHostnames):  "srv1.example.com",
		Key("x", KeyDefault):    "true",
		Key("x", KeySleepAfter): "10m",
		Key("x", KeyWakeHold):   "20s",
	}
	s := discoveredState("x", []Discovered{{ID: "a", Host: "10.0.0.5", Keys: keys}}, slog.New(slog.DiscardHandler))
	o := s.Options["srv1.example.com"]
	if o.Sleep == nil || o.Sleep.After != routes.Duration(10*time.Minute) || o.Wake == nil || o.Wake.Hold != routes.Duration(20*time.Second) {
		t.Errorf("options = %+v", o)
	}
	if s.DefaultOptions.Wake == nil {
		t.Errorf("default options = %+v", s.DefaultOptions)
	}
	// wake: "true" alone enables it with the defaults; an invalid value skips the resource.
	keys = map[string]string{Key("x", KeyHostnames): "srv2.example.com", Key("x", KeyWake): "true"}
	s = discoveredState("x", []Discovered{{ID: "b", Host: "10.0.0.6", Keys: keys}}, slog.New(slog.DiscardHandler))
	if o := s.Options["srv2.example.com"]; o.Wake == nil || o.Wake.Hold != routes.Duration(routes.DefaultHold) {
		t.Errorf("wake: true = %+v", o)
	}
	keys[Key("x", KeySleepAfter)] = "soon"
	s = discoveredState("x", []Discovered{{ID: "b", Host: "10.0.0.6", Keys: keys}}, slog.New(slog.DiscardHandler))
	if len(s.Routes) != 0 {
		t.Errorf("resource with an invalid key routed: %v", s.Routes)
	}
}

func TestKobblestoneWake(t *testing.T) {
	p := &KobblestoneProvider{Router: "public"}
	obj := kobblestoneRouteObject("srv1", "public", "2026-11-28T10:00:00Z", "srv1.example.com", "srv1.minecraft.svc.cluster.local:25565")
	obj["status"].(map[string]any)["wake"] = map[string]any{"hold": "15s"}
	raw, _ := json.Marshal(obj)
	_, r, ok, err := p.convert(raw)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	s := p.state(map[string]kobblestoneRoute{"srv1": r})
	if o := s.Options["srv1.example.com"]; o.Wake == nil || o.Wake.Hold != routes.Duration(15*time.Second) {
		t.Errorf("options = %+v", o)
	}
	// A malformed wake keeps the route.
	obj["status"].(map[string]any)["wake"] = map[string]any{"hold": 15}
	raw, _ = json.Marshal(obj)
	_, r, ok, err = p.convert(raw)
	if err != nil || !ok || r.wake != nil || r.backend == "" {
		t.Errorf("malformed wake: %+v %v %v", r, ok, err)
	}
}

func TestAggregatorOptionsFollowWinner(t *testing.T) {
	table := routes.NewTable()
	a := &Aggregator{Table: table, Order: []string{"first", "second"}}
	sleep := routes.Options{Sleep: &routes.Sleep{After: routes.Duration(time.Minute)}}
	a.Update("second", State{
		Routes:  map[string]string{"srv1.example.com": "10.0.0.6"},
		Options: map[string]routes.Options{"srv1.example.com": sleep},
		Default: "10.0.0.8", DefaultOptions: sleep,
	})
	if _, o, _ := table.GetRoute("srv1.example.com"); o.Sleep == nil {
		t.Fatal("options of the only provider missing")
	}
	// The first provider wins srv1, without options: the second provider's options must not stick.
	a.Update("first", State{Routes: map[string]string{"srv1.example.com": "10.0.0.5"}})
	if b, o, _ := table.GetRoute("srv1.example.com"); b != "10.0.0.5:25565" || !o.IsZero() {
		t.Errorf("srv1 = %s %+v", b, o)
	}
	if _, o := table.GetDefault(); o.Sleep == nil {
		t.Error("default options missing")
	}
	// Invalid options are dropped, the route stays.
	a.Update("first", State{
		Routes:  map[string]string{"srv1.example.com": "10.0.0.5"},
		Options: map[string]routes.Options{"srv1.example.com": {Sleep: &routes.Sleep{}}},
	})
	if b, o, ok := table.GetRoute("srv1.example.com"); !ok || b == "" || !o.IsZero() {
		t.Errorf("srv1 with invalid options = %q %+v %v", b, o, ok)
	}
}
