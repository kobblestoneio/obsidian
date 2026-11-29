package providers

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/kobblestoneio/obsidian/internal/routes"
)

// KobblestoneProvider routes the Kobblestone Routes (routes.kobblestone.io/v1alpha1) attached to a Router:
//
//	apiVersion: kobblestone.io/v1alpha1
//	kind: Route
//	metadata:
//	  name: srv1
//	  namespace: minecraft
//	spec:
//	  parentRef:
//	    name: my-router        <- selects the Route for the provider configured with router "my-router"
//	  hostname: srv1.example.com
//	  backendRef:
//	    kind: Server
//	    name: srv1
//	status:
//	  hostname: srv1.example.com                       <- routed hostname
//	  backend: srv1.minecraft.svc.cluster.local:25565  <- routed backend
//	  wake:                                            <- optional: the route's wake option, written by
//	    hold: 25s                                         the operator for Servers that hibernate
//
// A Route attaches to the Router of its spec.parentRef.name in its own namespace. The hostname and backend come
// from the status, which the Kobblestone operator writes once it has accepted the hostname for the Router and
// resolved the backend: the provider routes exactly what the operator accepted, and needs no knowledge of
// Servers, Networks or the Router's own configuration. Routes without both are not routed yet.
//
// It needs RBAC to get, list and watch routes.kobblestone.io in the namespace. It filters on the server by
// spec.parentRef.name, a selectable field of the Route CRD (Kubernetes 1.32 or newer, as Kobblestone requires).
type KobblestoneProvider struct {
	ProviderName string
	// Router is the name of the Kobblestone Router whose Routes are routed.
	Router string
	// Namespace of the Router and its Routes; default the pod's own namespace.
	Namespace string
	Log       *slog.Logger
	// Kube is the API client; InCluster configures it.
	Kube KubeClient
}

// kobblestoneRoute is what the provider keeps of a Route.
type kobblestoneRoute struct {
	id       string
	created  time.Time
	hostname string
	backend  string
	wake     *routes.Wake
}

func (p *KobblestoneProvider) Name() string { return nameOr(p.ProviderName, TypeKobblestone) }
func (p *KobblestoneProvider) Type() string { return TypeKobblestone }

func (p *KobblestoneProvider) Run(ctx context.Context, update func(State)) error {
	if p.Router == "" {
		return errors.New("kobblestone provider: no router configured")
	}
	if p.Kube.Server == "" {
		if err := p.Kube.InCluster(); err != nil {
			return err
		}
	}
	ns := cmp.Or(p.Namespace, p.Kube.Namespace)
	if ns == "" {
		return errors.New("kobblestone provider: no namespace configured, and the pod's namespace is unknown")
	}
	w := &kubeWatch[kobblestoneRoute]{
		client:     &p.Kube,
		namespaces: []string{ns},
		path:       namespacedPath("/apis/kobblestone.io/v1alpha1", "routes"),
		// The Route CRD declares spec.parentRef.name as a selectable field, so the API server sends only this
		// Router's Routes. convert checks the parent again, which keeps the provider correct either way.
		fieldSelector: "spec.parentRef.name=" + p.Router,
		convert:       p.convert,
		log:           p.log(),
	}
	var last *State
	w.run(ctx, func(items map[string]kobblestoneRoute) {
		if s := p.state(items); last == nil || !sameRoutes(*last, s) {
			last = &s
			update(s)
		}
	})
	return nil
}

// convert keeps the Routes attached to the Router.
func (p *KobblestoneProvider) convert(raw json.RawMessage) (string, kobblestoneRoute, bool, error) {
	var r struct {
		Metadata objectMeta `json:"metadata"`
		Spec     struct {
			ParentRef struct {
				Name string `json:"name"`
			} `json:"parentRef"`
		} `json:"spec"`
		Status struct {
			Hostname string          `json:"hostname"`
			Backend  string          `json:"backend"`
			Wake     json.RawMessage `json:"wake"`
		} `json:"status"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return "", kobblestoneRoute{}, false, err
	}
	id := r.Metadata.id()
	if r.Spec.ParentRef.Name != p.Router {
		return id, kobblestoneRoute{}, false, nil
	}
	// A malformed wake option only loses the option, not the route.
	var wake *routes.Wake
	if len(r.Status.Wake) > 0 && string(r.Status.Wake) != "null" {
		if err := json.Unmarshal(r.Status.Wake, &wake); err != nil {
			p.log().Warn("ignoring invalid status.wake", "route", id, "error", err)
			wake = nil
		}
	}
	return id, kobblestoneRoute{
		id:       id,
		created:  r.Metadata.CreationTimestamp,
		hostname: strings.TrimSpace(r.Status.Hostname),
		backend:  strings.TrimSpace(r.Status.Backend),
		wake:     wake,
	}, true, nil
}

// state builds the routes. When two Routes have the same hostname, the older one wins.
func (p *KobblestoneProvider) state(items map[string]kobblestoneRoute) State {
	list := make([]kobblestoneRoute, 0, len(items))
	for _, r := range items {
		list = append(list, r)
	}
	slices.SortFunc(list, func(a, b kobblestoneRoute) int {
		return cmp.Or(a.created.Compare(b.created), strings.Compare(a.id, b.id))
	})
	s := State{Routes: map[string]string{}, Options: map[string]routes.Options{}}
	owner := map[string]string{}
	for _, r := range list {
		if r.hostname == "" || r.backend == "" {
			continue // not accepted by the operator yet
		}
		key := strings.ToLower(strings.TrimRight(r.hostname, "."))
		if o, taken := owner[key]; taken {
			p.log().Warn("hostname claimed by several Routes, using the oldest", "hostname", r.hostname, "used", o, "ignored", r.id)
			continue
		}
		owner[key] = r.id
		s.Routes[r.hostname] = r.backend
		if r.wake != nil {
			s.Options[r.hostname] = routes.Options{Wake: r.wake}
		}
	}
	return s
}

func (p *KobblestoneProvider) log() *slog.Logger {
	if p.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return p.Log
}
