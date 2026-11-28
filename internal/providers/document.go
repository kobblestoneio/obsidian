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
//	  "routes": {"srv1.example.com": "10.0.0.5:25565", "srv2.example.com": "srv2.minecraft.svc.cluster.local"},
//	  "default": "10.0.0.7:25565",
//	  "webhooks": [{"id": "stats", "url": "https://hooks.example.com/minecraft"}]
//	}
//
// Every field is optional. Unknown fields are an error, so typos don't go unnoticed.
type Document struct {
	Routes   map[string]string  `json:"routes"`
	Default  string             `json:"default"`
	Webhooks []webhooks.Webhook `json:"webhooks"`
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
	seen := map[string]bool{}
	for host, backend := range d.Routes {
		h, err := routes.NormalizeHost(host)
		if err != nil {
			return State{}, err
		}
		if seen[h] {
			return State{}, &routes.DuplicateHostError{Host: h}
		}
		seen[h] = true
		if _, err := routes.NormalizeBackend(backend); err != nil {
			return State{}, fmt.Errorf("route %s: %w", host, err)
		}
	}
	if d.Default != "" {
		if _, err := routes.NormalizeBackend(d.Default); err != nil {
			return State{}, fmt.Errorf("default: %w", err)
		}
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
	if d.Routes == nil {
		d.Routes = map[string]string{}
	}
	return State{Routes: d.Routes, Default: d.Default, Webhooks: d.Webhooks}, nil
}
