package providers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/kobblestoneio/obsidian/internal/routes"
	"github.com/kobblestoneio/obsidian/internal/webhooks"
)

// Config is the providers configuration (--providers-config), a JSON file:
//
//	{
//	  "providers": [
//	    {"name": "api", "type": "api"},
//	    {"name": "gitops", "type": "file", "file": {"path": "/etc/obsidian/routes.json"}},
//	    {"name": "panel", "type": "http", "http": {"url": "https://panel.example.com/obsidian.json", "interval": "30s"}},
//	    {"name": "public", "type": "kubernetes", "kubernetes": {"instance": "public", "namespaces": ["minecraft"]}},
//	    {"name": "events", "type": "kubernetes", "kubernetes": {"instance": "public", "namespaces": ["events"]}},
//	    {"name": "routes", "type": "kobblestone", "kobblestone": {"router": "my-router"}}
//	  ]
//	}
//
// The order is the priority: when providers claim the same hostname, default route or webhook id, the first one
// wins. A type can be configured several times, except api. Without the api provider, the REST API is read-only
// and the route flags (--mapping, --default, --webhook-*) are not allowed.
type Config struct {
	Providers []ProviderConfig `json:"providers"`
}

// ProviderConfig configures one provider. Only the block matching Type may be set.
type ProviderConfig struct {
	// Name identifies the provider in logs and the API's "source"; it defaults to the type when that
	// type is configured once.
	Name        string             `json:"name"`
	Type        string             `json:"type"`
	File        *FileConfig        `json:"file,omitempty"`
	HTTP        *HTTPConfig        `json:"http,omitempty"`
	Kubernetes  *KubernetesConfig  `json:"kubernetes,omitempty"`
	Docker      *DockerConfig      `json:"docker,omitempty"`
	Kobblestone *KobblestoneConfig `json:"kobblestone,omitempty"`
}

type FileConfig struct {
	Path     string   `json:"path"`
	Interval Duration `json:"interval"` // default 2s
}

type HTTPConfig struct {
	URL      string            `json:"url"`
	Interval Duration          `json:"interval"` // default 10s
	Headers  map[string]string `json:"headers"`
}

type KubernetesConfig struct {
	// Instance selects the annotations: "<instance>.obsidian.kobblestone.io/...". Default "default".
	Instance      string   `json:"instance"`
	Namespaces    []string `json:"namespaces"` // empty: all namespaces
	LabelSelector string   `json:"labelSelector"`
	ClusterDomain string   `json:"clusterDomain"` // default cluster.local
}

type DockerConfig struct {
	// Instance selects the labels: "<instance>.obsidian.kobblestone.io/...". Default "default".
	Instance string `json:"instance"`
	Socket   string `json:"socket"`  // default /var/run/docker.sock
	Network  string `json:"network"` // required for containers on several networks
}

type KobblestoneConfig struct {
	// Router is the name of the Kobblestone Router whose Routes (spec.parentRef.name) are routed.
	Router string `json:"router"`
	// Namespace of the Router and its Routes; default the pod's own namespace.
	Namespace string `json:"namespace"`
}

// Kubernetes object names: DNS subdomains, lowercase.
var objectNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)

// Duration is a time.Duration written as a string like "30s" in JSON.
type Duration time.Duration

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string like \"30s\"")
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	if v <= 0 {
		return fmt.Errorf("duration %q must be positive", s)
	}
	*d = Duration(v)
	return nil
}

// DefaultConfig is used without --providers-config: only the api provider, which is how Obsidian behaved
// before providers existed.
func DefaultConfig() Config {
	return Config{Providers: []ProviderConfig{{Name: TypeAPI, Type: TypeAPI}}}
}

// LoadConfig reads and validates a providers configuration file.
func LoadConfig(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("providers config: %w", err)
	}
	c, err := ParseConfig(b)
	if err != nil {
		return Config{}, fmt.Errorf("providers config %s: %w", path, err)
	}
	return c, nil
}

// ParseConfig parses and validates a providers configuration; unknown fields are an error.
func ParseConfig(b []byte) (Config, error) {
	var c Config
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return Config{}, err
	}
	if err := c.normalize(); err != nil {
		return Config{}, err
	}
	return c, nil
}

// normalize fills defaults and validates.
func (c *Config) normalize() error {
	if len(c.Providers) == 0 {
		return errors.New("no providers configured")
	}
	perType := map[string]int{}
	for _, p := range c.Providers {
		perType[p.Type]++
	}
	if perType[TypeAPI] > 1 {
		return errors.New("the api provider can be configured only once")
	}
	names := map[string]bool{}
	var errs []error
	for i := range c.Providers {
		p := &c.Providers[i]
		if p.Name == "" {
			if perType[p.Type] > 1 {
				errs = append(errs, fmt.Errorf("provider %d (%s): a name is required when a type is configured more than once", i+1, p.Type))
				continue
			}
			p.Name = p.Type
		}
		if err := p.normalize(); err != nil {
			errs = append(errs, fmt.Errorf("provider %q: %w", p.Name, err))
			continue
		}
		if names[p.Name] {
			errs = append(errs, fmt.Errorf("provider name %q is used more than once", p.Name))
		}
		names[p.Name] = true
	}
	return errors.Join(errs...)
}

func (p *ProviderConfig) normalize() error {
	if !labelPattern.MatchString(p.Name) {
		return errors.New("invalid name: use 1-63 lowercase letters, digits and '-', starting and ending with a letter or digit")
	}
	// Exactly the block of the provider's own type may be set.
	blocks := map[string]bool{
		TypeFile: p.File != nil, TypeHTTP: p.HTTP != nil, TypeKubernetes: p.Kubernetes != nil, TypeDocker: p.Docker != nil,
		TypeKobblestone: p.Kobblestone != nil,
	}
	for typ, set := range blocks {
		if set && typ != p.Type {
			return fmt.Errorf("a %s provider can't have a %q block", p.Type, typ)
		}
	}
	switch p.Type {
	case TypeAPI:
	case TypeFile:
		if p.File == nil || p.File.Path == "" {
			return errors.New(`file.path is required`)
		}
	case TypeHTTP:
		if p.HTTP == nil || !(strings.HasPrefix(p.HTTP.URL, "http://") || strings.HasPrefix(p.HTTP.URL, "https://")) {
			return errors.New(`http.url is required and must start with http:// or https://`)
		}
	case TypeKubernetes:
		if p.Kubernetes == nil {
			p.Kubernetes = &KubernetesConfig{}
		}
		if p.Kubernetes.Instance == "" {
			p.Kubernetes.Instance = "default"
		}
		if p.Kubernetes.ClusterDomain == "" {
			p.Kubernetes.ClusterDomain = "cluster.local"
		}
		return ValidateInstance(p.Kubernetes.Instance)
	case TypeDocker:
		if p.Docker == nil {
			p.Docker = &DockerConfig{}
		}
		if p.Docker.Instance == "" {
			p.Docker.Instance = "default"
		}
		return ValidateInstance(p.Docker.Instance)
	case TypeKobblestone:
		if p.Kobblestone == nil || p.Kobblestone.Router == "" {
			return errors.New("kobblestone.router is required")
		}
		if !objectNamePattern.MatchString(p.Kobblestone.Router) {
			return fmt.Errorf("invalid kobblestone.router %q: not a Kubernetes object name", p.Kobblestone.Router)
		}
		if ns := p.Kobblestone.Namespace; ns != "" && !labelPattern.MatchString(ns) {
			return fmt.Errorf("invalid kobblestone.namespace %q", ns)
		}
	case "":
		return errors.New("type is required")
	default:
		return fmt.Errorf("unknown type %q (want api, file, http, kubernetes, docker or kobblestone)", p.Type)
	}
	return nil
}

// Names returns the provider names in priority order.
func (c Config) Names() []string {
	names := make([]string, len(c.Providers))
	for i, p := range c.Providers {
		names[i] = p.Name
	}
	return names
}

// API returns the name of the api provider, and false when none is configured.
func (c Config) API() (string, bool) {
	for _, p := range c.Providers {
		if p.Type == TypeAPI {
			return p.Name, true
		}
	}
	return "", false
}

// Build creates the configured providers. The api provider manages apiTable and apiHooks, which hold the
// routes and webhooks from the flags and receive the REST API's changes.
func (c Config) Build(apiTable *routes.Table, apiHooks *webhooks.Store, log *slog.Logger) ([]Provider, error) {
	list := make([]Provider, 0, len(c.Providers))
	for _, pc := range c.Providers {
		l := log.With("provider", pc.Name)
		switch pc.Type {
		case TypeAPI:
			list = append(list, &APIProvider{ProviderName: pc.Name, Table: apiTable, Webhooks: apiHooks})
		case TypeFile:
			list = append(list, &FileProvider{ProviderName: pc.Name, Path: pc.File.Path, Interval: time.Duration(pc.File.Interval), Log: l})
		case TypeHTTP:
			list = append(list, &HTTPProvider{
				ProviderName: pc.Name, URL: pc.HTTP.URL, Interval: time.Duration(pc.HTTP.Interval), Headers: pc.HTTP.Headers, Log: l,
			})
		case TypeKubernetes:
			k := &KubernetesProvider{
				ProviderName:  pc.Name,
				Instance:      pc.Kubernetes.Instance,
				Namespaces:    pc.Kubernetes.Namespaces,
				LabelSelector: pc.Kubernetes.LabelSelector,
				ClusterDomain: pc.Kubernetes.ClusterDomain,
				Log:           l,
			}
			// Fail at startup, not later, when the pod has no service account token.
			if err := k.Kube.InCluster(); err != nil {
				return nil, fmt.Errorf("provider %q: %w", pc.Name, err)
			}
			list = append(list, k)
		case TypeKobblestone:
			k := &KobblestoneProvider{
				ProviderName: pc.Name, Router: pc.Kobblestone.Router, Namespace: pc.Kobblestone.Namespace, Log: l,
			}
			if err := k.Kube.InCluster(); err != nil {
				return nil, fmt.Errorf("provider %q: %w", pc.Name, err)
			}
			if k.Namespace == "" && k.Kube.Namespace == "" {
				return nil, fmt.Errorf("provider %q: set kobblestone.namespace, the pod's namespace is unknown", pc.Name)
			}
			list = append(list, k)
		case TypeDocker:
			list = append(list, &DockerProvider{
				ProviderName: pc.Name, Instance: pc.Docker.Instance, Socket: pc.Docker.Socket, Network: pc.Docker.Network, Log: l,
			})
		}
	}
	return list, nil
}
