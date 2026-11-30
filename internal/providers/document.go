package providers

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/kobblestoneio/obsidian/internal/routes"
	"github.com/kobblestoneio/obsidian/internal/webhooks"
)

// Document is the format read by the file and http providers:
//
//	{
//	  "routes": {
//	    "srv1.example.com": "10.0.0.5:25565",
//	    "srv2.example.com": {"backend": "srv2.minecraft.svc.cluster.local", "wake": {"hold": "25s"}}
//	  },
//	  "default": {"backend": "10.0.0.7:25565", "sleep": {"after": "10m"}},
//	  "webhooks": [{"id": "stats", "url": "https://hooks.example.com/minecraft"}]
//	}
//
// A route, and the default route, is either a backend or an object with the backend and the route's options.
// Every field is optional. Unknown fields are an error, so typos don't go unnoticed.
type Document struct {
	Routes   map[string]RouteValue `json:"routes"`
	Default  *RouteValue           `json:"default"`
	Webhooks []webhooks.Webhook    `json:"webhooks"`
}

// RouteValue is a route in a document: "host:port", or {"backend": "host:port", "sleep": ..., "wake": ...,
// "offline_motd": ...}.
type RouteValue struct {
	Backend string `json:"backend"`
	routes.Options
}

func (v *RouteValue) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*v = RouteValue{Backend: s}
		return nil
	}
	var obj struct {
		Backend string        `json:"backend"`
		Sleep   *routes.Sleep `json:"sleep"`
		Wake    *routes.Wake  `json:"wake"`
		Offline string        `json:"offline_motd"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&obj); err != nil {
		return fmt.Errorf("a route is a backend string or an object with backend, sleep, wake and offline_motd: %w", err)
	}
	*v = RouteValue{Backend: obj.Backend, Options: routes.Options{Sleep: obj.Sleep, Wake: obj.Wake, OfflineMOTD: obj.Offline}}
	return nil
}

// ParseDocument parses and validates a document. Unlike the discovery providers, a document is written as a
// whole, so any invalid entry rejects the whole document and the provider keeps its last good state.
func ParseDocument(b []byte) (State, error) {
	var d Document
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil {
		return State{}, err
	}
	s := State{Routes: map[string]string{}, Options: map[string]routes.Options{}, Webhooks: d.Webhooks}
	seen := map[string]bool{}
	for host, v := range d.Routes {
		h, err := routes.NormalizeHost(host)
		if err != nil {
			return State{}, err
		}
		if seen[h] {
			return State{}, &routes.DuplicateHostError{Host: h}
		}
		seen[h] = true
		if _, err := routes.NormalizeBackend(v.Backend); err != nil {
			return State{}, fmt.Errorf("route %s: %w", host, err)
		}
		if _, err := v.Options.Normalize(); err != nil {
			return State{}, fmt.Errorf("route %s: %w", host, err)
		}
		s.Routes[host] = v.Backend
		if !v.Options.IsZero() {
			s.Options[host] = v.Options
		}
	}
	if d.Default != nil && d.Default.Backend != "" {
		if _, err := routes.NormalizeBackend(d.Default.Backend); err != nil {
			return State{}, fmt.Errorf("default: %w", err)
		}
		if _, err := d.Default.Options.Normalize(); err != nil {
			return State{}, fmt.Errorf("default: %w", err)
		}
		s.Default, s.DefaultOptions = d.Default.Backend, d.Default.Options
	}
	ids := map[string]bool{}
	for i := range d.Webhooks {
		if err := d.Webhooks[i].Normalize(); err != nil {
			return State{}, fmt.Errorf("webhook %q: %w", d.Webhooks[i].ID, err)
		}
		if ids[d.Webhooks[i].ID] {
			return State{}, fmt.Errorf("duplicate webhook id %q", d.Webhooks[i].ID)
		}
		ids[d.Webhooks[i].ID] = true
	}
	return s, nil
}
