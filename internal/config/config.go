// Package config parses obsidian's flags. Flag names follow mc-router's where the feature exists there,
// and every flag can also be set by an environment variable: the upper-cased name with "-" replaced by "_"
// (--api-binding -> API_BINDING). Command line flags take precedence.
package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/kobblestoneio/obsidian/internal/routes"
)

type Config struct {
	Port         int
	APIBinding   string
	APIToken     string
	APITokenFile string
	MCRouterAPI  bool

	// mc-router compatible webhook (--webhook-*), and obsidian's own (--webhooks-file).
	WebhookURL         string
	WebhookHeaders     map[string]string
	WebhookRequireUser bool
	WebhookTimeout     time.Duration
	WebhookEvents      []string
	WebhooksFile       string
	MetricsBinding     string

	Mapping map[string]string
	Default string

	// ProvidersConfig is the JSON file that configures the route providers (see internal/providers).
	ProvidersConfig string

	ReceiveProxyProtocol bool
	TrustedProxies       []string
	UseProxyProtocol     bool
	ClientsToAllow       []string
	ClientsToDeny        []string
	ConnectionRateLimit  int
	MaxConnections       int
	Threads              int

	BackendDialTimeout time.Duration
	HandshakeTimeout   time.Duration
	IdleTimeout        time.Duration
	ShutdownTimeout    time.Duration

	DNSServers []string
	DNSFamily  string
	DNSHold    time.Duration
	DNSStale   time.Duration

	// OfflineMOTD is the server list text of routes whose server is not up, for routes that set none themselves;
	// empty means only routes with the wake option get one (routes.DefaultOfflineMOTD).
	OfflineMOTD string

	HAProxyBin string
	RunDir     string
	Debug      bool
}

// Parse parses args (without the program name), falling back to getenv for flags not given.
func Parse(args []string, getenv func(string) string, output io.Writer) (*Config, error) {
	c := &Config{
		Mapping:            map[string]string{},
		BackendDialTimeout: 5 * time.Second,
		HandshakeTimeout:   5 * time.Second,
		IdleTimeout:        2 * time.Minute,
		ShutdownTimeout:    30 * time.Second,
		DNSFamily:          "ipv4",
		DNSHold:            10 * time.Second,
		DNSStale:           time.Minute,
		WebhookHeaders:     map[string]string{},
		WebhookTimeout:     30 * time.Second,
		WebhookEvents:      []string{"connect", "disconnect"},
	}
	fs := flag.NewFlagSet("obsidian", flag.ContinueOnError)
	fs.SetOutput(output)

	fs.IntVar(&c.Port, "port", 25565, "Port to accept Minecraft connections on")
	fs.StringVar(&c.APIBinding, "api-binding", "", "Address for the REST API, e.g. :8080 (disabled when empty)")
	fs.StringVar(&c.APIToken, "api-token", "", "Bearer token required by the REST API (no authentication when empty)")
	fs.StringVar(&c.APITokenFile, "api-token-file", "", "File with the bearer token, reread when it changes (e.g. a mounted Secret)")
	fs.BoolVar(&c.MCRouterAPI, "mc-router-api", true, "Serve the mc-router compatible endpoints (/routes, /defaultRoute)")

	fs.StringVar(&c.WebhookURL, "webhook-url", "", "mc-router compatible webhook: URL that receives connection and route events")
	fs.Var(headersValue(c.WebhookHeaders), "webhook-headers", "mc-router compatible webhook: headers as key=value, comma-separated")
	fs.BoolVar(&c.WebhookRequireUser, "webhook-require-user", false, "mc-router compatible webhook: only connection events with a player (no server list pings)")
	fs.Var((*durationValue)(&c.WebhookTimeout), "webhook-timeout", "mc-router compatible webhook: timeout per request")
	fs.Var((*listValue)(&c.WebhookEvents), "webhook-events", "mc-router compatible webhook: events, comma-separated (connect, disconnect, route-added, route-removed, default-route-set, default-route-removed)")
	fs.StringVar(&c.WebhooksFile, "webhooks-file", "", "JSON file with webhooks to create at startup: {\"webhooks\": [...]}, as PUT /api/v1/webhooks")
	fs.StringVar(&c.MetricsBinding, "metrics-binding", "", "Address for HAProxy's Prometheus exporter at /metrics, e.g. :8404 (disabled when empty)")

	fs.Var(mappingValue(c.Mapping), "mapping", "Routes as host=backend, separated by commas or newlines")
	fs.StringVar(&c.Default, "default", "", "Backend for clients whose hostname has no route")

	fs.StringVar(&c.ProvidersConfig, "providers-config", "", "JSON file that configures where routes come from (api, file, http, kubernetes, docker, kobblestone providers); default: only the api provider")

	fs.BoolVar(&c.ReceiveProxyProtocol, "receive-proxy-protocol", false, "Expect a PROXY protocol header from (trusted) clients")
	fs.Var((*cidrList)(&c.TrustedProxies), "trusted-proxies", "Addresses/CIDRs allowed to send a PROXY header (all when empty)")
	fs.BoolVar(&c.UseProxyProtocol, "use-proxy-protocol", false, "Send a PROXY protocol v2 header to backends")
	fs.Var((*cidrList)(&c.ClientsToAllow), "clients-to-allow", "Only accept clients from these addresses/CIDRs")
	fs.Var((*cidrList)(&c.ClientsToDeny), "clients-to-deny", "Reject clients from these addresses/CIDRs")
	fs.IntVar(&c.ConnectionRateLimit, "connection-rate-limit", 0, "Maximum new connections per second (0 = unlimited)")
	// Without a limit HAProxy derives one from the open file limit (often 1048576 in containers) and sizes
	// its per-socket tables for it, which costs ~65 MB of memory up front.
	fs.IntVar(&c.MaxConnections, "max-connections", 10000, "Maximum concurrent connections")
	fs.IntVar(&c.Threads, "threads", 0, "HAProxy threads; 0 = derived from the container's CPU limit (1 without a limit)")

	fs.Var((*durationValue)(&c.BackendDialTimeout), "backend-dial-timeout", "Timeout for connecting to a backend")
	fs.Var((*durationValue)(&c.HandshakeTimeout), "handshake-timeout", "Time a client has to send its handshake")
	fs.Var((*durationValue)(&c.IdleTimeout), "idle-timeout", "Close connections without traffic for this long")
	fs.Var((*durationValue)(&c.ShutdownTimeout), "shutdown-timeout", "Time open connections get to finish on shutdown")
	fs.Var((*nameserverList)(&c.DNSServers), "dns-servers", "DNS servers (ip[:port], comma-separated) for backend names; default: /etc/resolv.conf")
	fs.StringVar(&c.DNSFamily, "dns-family", c.DNSFamily, "Address family for backend names: ipv4 or ipv6")
	fs.Var((*durationValue)(&c.DNSHold), "dns-hold", "How long a DNS answer for a backend name is cached")
	fs.Var((*durationValue)(&c.DNSStale), "dns-stale", "How long the last DNS answer is still used while resolution fails")

	fs.StringVar(&c.OfflineMOTD, "offline-motd", "", "Server list text while a route's server is not up (down or starting), for routes that set none; empty: only routes with the wake option show one")

	fs.StringVar(&c.HAProxyBin, "haproxy-bin", "haproxy", "HAProxy executable")
	fs.StringVar(&c.RunDir, "run-dir", "/run/obsidian", "Directory for the generated configuration and sockets")
	fs.BoolVar(&c.Debug, "debug", false, "Verbose logging")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}

	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	var errs []error
	fs.VisitAll(func(f *flag.Flag) {
		if given[f.Name] {
			return
		}
		env := strings.ToUpper(strings.ReplaceAll(f.Name, "-", "_"))
		if v := getenv(env); v != "" {
			if err := fs.Set(f.Name, v); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", env, err))
			}
		}
	})
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	if c.DNSFamily != "ipv4" && c.DNSFamily != "ipv6" {
		return nil, fmt.Errorf("invalid dns-family %q, expected ipv4 or ipv6", c.DNSFamily)
	}
	if c.APIToken != "" && c.APITokenFile != "" {
		return nil, errors.New("set either api-token or api-token-file, not both")
	}
	if c.Threads < 0 {
		return nil, fmt.Errorf("invalid threads %d", c.Threads)
	}
	if c.MaxConnections < 1 {
		return nil, fmt.Errorf("invalid max-connections %d", c.MaxConnections)
	}
	if c.Port < 1 || c.Port > 65535 {
		return nil, fmt.Errorf("invalid port %d", c.Port)
	}
	c.OfflineMOTD = strings.TrimSpace(c.OfflineMOTD)
	if err := routes.ValidateText("offline-motd", c.OfflineMOTD); err != nil {
		return nil, err
	}
	return c, nil
}

// mappingValue parses "host=backend" pairs. Backends are validated later by the route table.
type mappingValue map[string]string

func (m mappingValue) String() string { return "" }

func (m mappingValue) Set(s string) error {
	for _, entry := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' }) {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		host, backend, ok := strings.Cut(entry, "=")
		if !ok || strings.TrimSpace(host) == "" || strings.TrimSpace(backend) == "" {
			return fmt.Errorf("invalid mapping %q, expected host=backend", entry)
		}
		m[strings.TrimSpace(host)] = strings.TrimSpace(backend)
	}
	return nil
}

// headersValue parses "key=value" pairs separated by commas.
type headersValue map[string]string

func (h headersValue) String() string { return "" }

func (h headersValue) Set(s string) error {
	for _, entry := range strings.Split(s, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		k, v, ok := strings.Cut(entry, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return fmt.Errorf("invalid header %q, expected key=value", entry)
		}
		h[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return nil
}

// listValue parses a comma-separated list; setting it replaces the default.
type listValue []string

func (l *listValue) String() string { return strings.Join(*l, ",") }

func (l *listValue) Set(s string) error {
	*l = nil
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			*l = append(*l, part)
		}
	}
	return nil
}

// cidrList parses comma-separated addresses and CIDRs.
type cidrList []string

func (l *cidrList) String() string { return strings.Join(*l, ",") }

func (l *cidrList) Set(s string) error {
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if p, err := netip.ParsePrefix(part); err == nil {
			*l = append(*l, p.Masked().String())
		} else if a, err := netip.ParseAddr(part); err == nil {
			*l = append(*l, a.String())
		} else {
			return fmt.Errorf("invalid address or CIDR %q", part)
		}
	}
	return nil
}

// nameserverList parses comma-separated "ip[:port]" (port 53 when missing).
type nameserverList []string

func (l *nameserverList) String() string { return strings.Join(*l, ",") }

func (l *nameserverList) Set(s string) error {
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if ap, err := netip.ParseAddrPort(part); err == nil {
			*l = append(*l, ap.String())
		} else if a, err := netip.ParseAddr(strings.Trim(part, "[]")); err == nil {
			*l = append(*l, netip.AddrPortFrom(a, 53).String())
		} else {
			return fmt.Errorf("invalid DNS server %q, expected ip[:port]", part)
		}
	}
	return nil
}

// durationValue accepts Go durations ("5s", "1m30s") and plain numbers as seconds.
type durationValue time.Duration

func (d *durationValue) String() string { return time.Duration(*d).String() }

func (d *durationValue) Set(s string) error {
	if n, err := strconv.Atoi(s); err == nil {
		*d = durationValue(time.Duration(n) * time.Second)
		return nil
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = durationValue(v)
	return nil
}
