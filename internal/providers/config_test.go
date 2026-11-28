package providers

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseConfig(t *testing.T) {
	c, err := ParseConfig([]byte(`{"providers": [
		{"type": "kubernetes", "name": "public-mc", "kubernetes": {"instance": "public", "namespaces": ["minecraft"]}},
		{"type": "kubernetes", "name": "public-events", "kubernetes": {"instance": "public", "namespaces": ["events"]}},
		{"type": "api"},
		{"type": "file", "name": "gitops", "file": {"path": "/etc/obsidian/routes.json", "interval": "5s"}},
		{"type": "docker"},
		{"type": "kobblestone", "name": "routes", "kobblestone": {"router": "home-router"}}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Names(); !slices.Equal(got, []string{"public-mc", "public-events", "api", "gitops", "docker", "routes"}) {
		t.Errorf("names = %v", got)
	}
	if name, ok := c.API(); !ok || name != "api" {
		t.Errorf("api = %q %v", name, ok)
	}
	if k := c.Providers[0].Kubernetes; k.ClusterDomain != "cluster.local" || k.Instance != "public" {
		t.Errorf("kubernetes defaults = %+v", k)
	}
	if d := c.Providers[4].Docker; d.Instance != "default" {
		t.Errorf("docker defaults = %+v", d)
	}
	if c.Providers[3].File.Interval != Duration(5*time.Second) {
		t.Errorf("file interval = %v", c.Providers[3].File.Interval)
	}
}

func TestParseConfigErrors(t *testing.T) {
	for want, doc := range map[string]string{
		"no providers":                    `{"providers": []}`,
		"only once":                       `{"providers": [{"type": "api"}, {"type": "api", "name": "api2"}]}`,
		"a name is required":              `{"providers": [{"type": "file", "file": {"path": "a"}}, {"type": "file", "file": {"path": "b"}}]}`,
		"used more than once":             `{"providers": [{"type": "api", "name": "x"}, {"type": "docker", "name": "x"}]}`,
		"unknown type":                    `{"providers": [{"type": "consul"}]}`,
		"type is required":                `{"providers": [{"name": "x"}]}`,
		"file.path is required":           `{"providers": [{"type": "file"}]}`,
		"http.url is required":            `{"providers": [{"type": "http", "http": {"url": "ftp://x"}}]}`,
		`can't have a "kubernetes" block`: `{"providers": [{"type": "docker", "kubernetes": {}}]}`,
		"invalid instance name":           `{"providers": [{"type": "kubernetes", "kubernetes": {"instance": "Public"}}]}`,
		"invalid name":                    `{"providers": [{"type": "api", "name": "My API"}]}`,
		"unknown field":                   `{"providers": [{"type": "api", "priority": 1}]}`,
		"must be positive":                `{"providers": [{"type": "file", "file": {"path": "a", "interval": "0s"}}]}`,
		"kobblestone.router is required":  `{"providers": [{"type": "kobblestone"}]}`,
		"invalid kobblestone.router":      `{"providers": [{"type": "kobblestone", "kobblestone": {"router": "My_Router"}}]}`,
	} {
		_, err := ParseConfig([]byte(doc))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v", want, err)
		}
	}
}

func TestDefaultConfig(t *testing.T) {
	c := DefaultConfig()
	if name, ok := c.API(); !ok || name != "api" || len(c.Providers) != 1 {
		t.Errorf("default config = %+v", c)
	}
}
