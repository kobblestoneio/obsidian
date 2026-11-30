// Package providers collects routes and webhooks from configuration sources ("providers") and merges them into
// the route table and webhook store that HAProxy is synced from.
//
// Every provider reports its complete desired state; the Aggregator keeps the last state of each provider and
// recomputes the merged result whenever one changes. Providers never touch HAProxy or player traffic.
//
// Which providers run is configured (see Config): each has a unique name and one of these types, and a type
// can be configured any number of times, except api:
//
//   - api: routes and webhooks from the command line flags and the REST API (one mutable source, as before)
//   - file: a JSON file, reread when it changes (e.g. a mounted ConfigMap)
//   - http: a JSON document fetched from a URL at an interval (e.g. a hosting panel)
//   - kubernetes: Services annotated for an instance name
//   - docker: containers labeled for an instance name
//   - kobblestone: the Kobblestone Routes attached to a Router
//
// The order of the configured providers is their priority: when several claim the same hostname, the default
// route or a webhook id, the first one wins. A provider that fails to read its source keeps its last good
// state.
package providers

import (
	"context"
	"fmt"
	"regexp"

	"github.com/kobblestoneio/obsidian/internal/routes"
	"github.com/kobblestoneio/obsidian/internal/webhooks"
)

// Provider types.
const (
	TypeAPI         = "api"
	TypeFile        = "file"
	TypeHTTP        = "http"
	TypeKubernetes  = "kubernetes"
	TypeDocker      = "docker"
	TypeKobblestone = "kobblestone"
)

// State is the complete desired state of one provider.
type State struct {
	// Routes maps hostnames to backends ("host[:port]"). Both are validated by the Aggregator.
	Routes map[string]string
	// Options holds the options of routes that have any, keyed like Routes.
	Options map[string]routes.Options
	// Default is the backend for hostnames without a route; empty when the provider sets none.
	Default string
	// DefaultOptions are the options of the default route.
	DefaultOptions routes.Options
	// Webhooks to create. Providers without webhooks leave this nil.
	Webhooks []webhooks.Webhook
}

// Provider watches one configuration source.
type Provider interface {
	// Name is the provider's configured name, unique among the providers. Routes report it as their source.
	Name() string
	// Type is one of the provider types above.
	Type() string
	// Run reports the provider's state through update: once its source has been read, and again after every
	// change. It blocks until ctx is cancelled. Errors reading the source are logged by the provider, which
	// keeps retrying; Run returns an error only for misconfiguration it cannot recover from.
	Run(ctx context.Context, update func(State)) error
}

// nameOr returns the configured name, or the type for providers built without one (e.g. in tests).
func nameOr(name, typ string) string {
	if name != "" {
		return name
	}
	return typ
}

// AnnotationDomain is the suffix of the annotation and label keys that select resources for an instance:
// "<instance>.obsidian.kobblestone.io/<key>".
const AnnotationDomain = "obsidian.kobblestone.io"

// Keys of the annotations (Kubernetes) and labels (Docker) read by the discovery providers.
const (
	// KeyHostnames lists the hostnames routed to the resource, comma-separated.
	KeyHostnames = "hostnames"
	// KeyPort is the backend port: a number, or for Kubernetes also the name of a Service port.
	KeyPort = "port"
	// KeyDefault, set to "true", makes the resource the default route.
	KeyDefault = "default"
	// KeySleepAfter sets the routes' sleep.after option (a duration such as "10m").
	KeySleepAfter = "sleep-after"
	// KeyWake, set to "true", enables the wake option with its defaults; the wake-* keys enable it too.
	KeyWake        = "wake"
	KeyWakeHold    = "wake-hold"
	KeyWakeMessage = "wake-message"
	// KeyOfflineMOTD sets the routes' offline_motd option, with or without wake.
	KeyOfflineMOTD = "offline-motd"
)

// DNS label: also used for provider names, so they are safe in logs, metrics labels and the API.
var labelPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidateInstance checks that an instance name can be used as a DNS label in annotation keys.
func ValidateInstance(name string) error {
	if !labelPattern.MatchString(name) {
		return fmt.Errorf("invalid instance name %q: use 1-63 lowercase letters, digits and '-', starting and ending with a letter or digit", name)
	}
	return nil
}

// Key returns the annotation or label key for key on instance, e.g. "public.obsidian.kobblestone.io/hostnames".
func Key(instance, key string) string {
	return instance + "." + AnnotationDomain + "/" + key
}
