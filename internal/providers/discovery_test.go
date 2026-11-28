package providers

import (
	"log/slog"
	"maps"
	"testing"
	"time"
)

func TestDiscoveredStateInstances(t *testing.T) {
	// One Service, read by two instances with different hostnames, and ignored by a third.
	svc := Discovered{
		ID:    "minecraft/srv1",
		Host:  "srv1.minecraft.svc.cluster.local",
		Ports: map[string]int{"minecraft": 25565, "rcon": 25575},
		Keys: map[string]string{
			"public.obsidian.kobblestone.io/hostnames":   "srv1.example.com, play.example.com",
			"internal.obsidian.kobblestone.io/hostnames": "srv1.lan",
			"internal.obsidian.kobblestone.io/default":   "true",
		},
	}
	log := slog.New(slog.DiscardHandler)

	pub := discoveredState("public", []Discovered{svc}, log)
	if !maps.Equal(pub.Routes, map[string]string{
		"srv1.example.com": "srv1.minecraft.svc.cluster.local:25565",
		"play.example.com": "srv1.minecraft.svc.cluster.local:25565",
	}) || pub.Default != "" {
		t.Errorf("public = %+v", pub)
	}
	internal := discoveredState("internal", []Discovered{svc}, log)
	if !maps.Equal(internal.Routes, map[string]string{"srv1.lan": "srv1.minecraft.svc.cluster.local:25565"}) ||
		internal.Default != "srv1.minecraft.svc.cluster.local:25565" {
		t.Errorf("internal = %+v", internal)
	}
	if other := discoveredState("other", []Discovered{svc}, log); len(other.Routes) != 0 || other.Default != "" {
		t.Errorf("other = %+v", other)
	}
}

func TestDiscoveredStatePorts(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	cases := []struct {
		name  string
		ports map[string]int
		port  string
		want  string // empty: resource ignored
	}{
		{"named minecraft", map[string]int{"minecraft": 30000, "rcon": 25575}, "", "h:30000"},
		{"only port", map[string]int{"game": 25566}, "", "h:25566"},
		{"no ports (docker)", nil, "", "h:25565"},
		{"number", map[string]int{"a": 1, "b": 2}, "25570", "h:25570"},
		{"port name", map[string]int{"a": 1, "game": 25571}, "game", "h:25571"},
		{"ambiguous", map[string]int{"a": 1, "b": 2}, "", ""},
		{"unknown name", map[string]int{"a": 1}, "nope", ""},
		{"out of range", nil, "70000", ""},
	}
	for _, c := range cases {
		keys := map[string]string{Key("x", KeyHostnames): "srv1.example.com"}
		if c.port != "" {
			keys[Key("x", KeyPort)] = c.port
		}
		s := discoveredState("x", []Discovered{{ID: c.name, Host: "h", Ports: c.ports, Keys: keys}}, log)
		if got := s.Routes["srv1.example.com"]; got != c.want {
			t.Errorf("%s: backend = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestDiscoveredStateOldestWins(t *testing.T) {
	keys := map[string]string{Key("x", KeyHostnames): "srv1.example.com", Key("x", KeyDefault): "true"}
	older := Discovered{ID: "b/older", Created: time.Unix(100, 0), Host: "older", Keys: keys}
	newer := Discovered{ID: "a/newer", Created: time.Unix(200, 0), Host: "newer", Keys: keys}
	for _, order := range [][]Discovered{{older, newer}, {newer, older}} {
		s := discoveredState("x", order, slog.New(slog.DiscardHandler))
		if s.Routes["srv1.example.com"] != "older:25565" || s.Default != "older:25565" {
			t.Errorf("state = %+v, want the older resource", s)
		}
	}
}

func TestValidateInstance(t *testing.T) {
	for _, ok := range []string{"default", "public", "eu-1", "a"} {
		if err := ValidateInstance(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "Public", "-a", "a-", "a.b", "a_b"} {
		if err := ValidateInstance(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}
