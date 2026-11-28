package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
)

// KubernetesProvider routes to Services annotated for this instance:
//
//	apiVersion: v1
//	kind: Service
//	metadata:
//	  name: srv1
//	  namespace: minecraft
//	  annotations:
//	    public.obsidian.kobblestone.io/hostnames: srv1.example.com,play.example.com
//	    internal.obsidian.kobblestone.io/hostnames: srv1.lan
//
// The instance "public" routes srv1.example.com and play.example.com, the instance "internal" srv1.lan, both to
// srv1.minecraft.svc.cluster.local. Several Obsidian deployments can watch the same Services this way, each
// reading only the keys under its own instance name.
//
// It needs RBAC to get, list and watch Services in the watched namespaces.
type KubernetesProvider struct {
	ProviderName string
	// Instance selects the annotations to read: "<instance>.obsidian.kobblestone.io/...".
	Instance string
	// Namespaces to watch; empty watches all namespaces (and needs a ClusterRole).
	Namespaces []string
	// LabelSelector limits the watched Services, which saves memory and traffic in large clusters.
	LabelSelector string
	// ClusterDomain of the backend names; default cluster.local.
	ClusterDomain string
	Log           *slog.Logger
	// Kube is the API client; InCluster configures it.
	Kube KubeClient
}

func (p *KubernetesProvider) Name() string { return nameOr(p.ProviderName, TypeKubernetes) }
func (p *KubernetesProvider) Type() string { return TypeKubernetes }

func (p *KubernetesProvider) Run(ctx context.Context, update func(State)) error {
	if err := ValidateInstance(p.Instance); err != nil {
		return err
	}
	if p.Kube.Server == "" {
		if err := p.Kube.InCluster(); err != nil {
			return err
		}
	}
	w := &kubeWatch[Discovered]{
		client:        &p.Kube,
		namespaces:    p.Namespaces,
		labelSelector: p.LabelSelector,
		path:          namespacedPath("/api/v1", "services"),
		convert:       p.convert,
		log:           p.log(),
	}
	var last *State
	w.run(ctx, func(items map[string]Discovered) {
		list := make([]Discovered, 0, len(items))
		for _, d := range items {
			list = append(list, d)
		}
		if s := discoveredState(p.Instance, list, p.log()); last == nil || !sameRoutes(*last, s) {
			last = &s
			update(s)
		}
	})
	return nil
}

// convert keeps Services with annotations for the instance.
func (p *KubernetesProvider) convert(raw json.RawMessage) (string, Discovered, bool, error) {
	var s struct {
		Metadata objectMeta `json:"metadata"`
		Spec     struct {
			Ports []struct {
				Name string `json:"name"`
				Port int    `json:"port"`
			} `json:"ports"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", Discovered{}, false, err
	}
	prefix := p.Instance + "." + AnnotationDomain + "/"
	keys := map[string]string{}
	for k, v := range s.Metadata.Annotations {
		if strings.HasPrefix(k, prefix) {
			keys[k] = v
		}
	}
	if len(keys) == 0 {
		return s.Metadata.id(), Discovered{}, false, nil
	}
	domain := p.ClusterDomain
	if domain == "" {
		domain = "cluster.local"
	}
	d := Discovered{
		ID:      s.Metadata.id(),
		Created: s.Metadata.CreationTimestamp,
		Host:    fmt.Sprintf("%s.%s.svc.%s", s.Metadata.Name, s.Metadata.Namespace, domain),
		Ports:   map[string]int{},
		Keys:    keys,
	}
	for _, port := range s.Spec.Ports {
		d.Ports[port.Name] = port.Port
	}
	return d.ID, d, true, nil
}

func (p *KubernetesProvider) log() *slog.Logger {
	if p.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return p.Log
}
