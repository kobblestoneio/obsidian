package providers

import (
	"context"

	"github.com/kobblestoneio/obsidian/internal/routes"
	"github.com/kobblestoneio/obsidian/internal/webhooks"
)

// APIProvider reports the routes and webhooks managed through the command line flags and the REST API.
//
// Flags and API share one table, as before providers existed: the flags are its starting state, and the API
// (including the mc-router compatible endpoints) changes it. This keeps tools that pass static routes as flags
// and manage the rest through the API, like the Kobblestone operator, working unchanged.
type APIProvider struct {
	ProviderName string
	Table        *routes.Table
	Webhooks     *webhooks.Store
}

func (p *APIProvider) Name() string { return nameOr(p.ProviderName, TypeAPI) }
func (p *APIProvider) Type() string { return TypeAPI }

func (p *APIProvider) Run(ctx context.Context, update func(State)) error {
	report := func() {
		all, fallback := p.Table.Snapshot()
		opts, defOpts := p.Table.Options()
		s := State{Routes: all, Options: opts, Default: fallback, DefaultOptions: defOpts}
		if p.Webhooks != nil {
			s.Webhooks = p.Webhooks.List()
		}
		update(s)
	}
	var hooksChanged <-chan struct{}
	if p.Webhooks != nil {
		hooksChanged = p.Webhooks.Changed()
	}
	report()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-p.Table.Changed():
		case <-hooksChanged:
		}
		report()
	}
}
