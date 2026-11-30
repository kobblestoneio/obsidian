package config

import (
	"io"
	"slices"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestParseEnvAndFlags(t *testing.T) {
	c, err := Parse([]string{"--port", "25570", "--backend-dial-timeout", "3"}, env(map[string]string{
		"PORT":            "1",
		"MAPPING":         "a.example=mc-a:25566,\nb.example=mc-b",
		"API_BINDING":     ":8080",
		"CLIENTS_TO_DENY": "10.0.0.0/8, 192.168.1.5",
		"IDLE_TIMEOUT":    "90s",
		"DNS_SERVERS":     "10.96.0.10, [fd00::a]:5353",
	}), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.Threads != 0 {
		t.Errorf("threads default = %d, want 0 (automatic)", c.Threads)
	}
	if c.MaxConnections != 10000 {
		t.Errorf("max-connections default = %d", c.MaxConnections)
	}
	if c.Port != 25570 {
		t.Errorf("flag should win over env, port = %d", c.Port)
	}
	if c.BackendDialTimeout != 3*time.Second || c.IdleTimeout != 90*time.Second || c.HandshakeTimeout != 5*time.Second {
		t.Errorf("durations: %v %v %v", c.BackendDialTimeout, c.IdleTimeout, c.HandshakeTimeout)
	}
	if c.Mapping["a.example"] != "mc-a:25566" || c.Mapping["b.example"] != "mc-b" || len(c.Mapping) != 2 {
		t.Errorf("mapping = %v", c.Mapping)
	}
	if !slices.Equal(c.ClientsToDeny, []string{"10.0.0.0/8", "192.168.1.5"}) {
		t.Errorf("clients-to-deny = %v", c.ClientsToDeny)
	}
	if !slices.Equal(c.DNSServers, []string{"10.96.0.10:53", "[fd00::a]:5353"}) || c.DNSFamily != "ipv4" {
		t.Errorf("dns-servers = %v, dns-family = %q", c.DNSServers, c.DNSFamily)
	}
}

func TestParseRejectsInvalid(t *testing.T) {
	for _, args := range [][]string{
		{"--mapping", "nohost"},
		{"--trusted-proxies", "not-an-ip"},
		{"--port", "0"},
		{"--max-connections", "0"},
		{"--threads", "-1"},
		{"--api-token", "a", "--api-token-file", "/run/secrets/token"},
		{"--dns-servers", "dns.example"},
		{"--dns-family", "any"},
		{"extra"},
	} {
		if _, err := Parse(args, env(nil), io.Discard); err == nil {
			t.Errorf("Parse(%v) succeeded", args)
		}
	}
}

func TestOfflineMOTD(t *testing.T) {
	c, err := Parse(nil, env(map[string]string{"OFFLINE_MOTD": " 💤 Zzz "}), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.OfflineMOTD != "💤 Zzz" {
		t.Errorf("offline MOTD = %q", c.OfflineMOTD)
	}
	// Off by default: only routes with the wake option get one then.
	if c, err := Parse(nil, env(nil), io.Discard); err != nil || c.OfflineMOTD != "" {
		t.Errorf("default = %q, %v", c.OfflineMOTD, err)
	}
	for _, args := range [][]string{{"--offline-motd", "\xff"}, {"--offline-motd", strings.Repeat("x", 300)}} {
		if _, err := Parse(args, env(nil), io.Discard); err == nil {
			t.Errorf("%q accepted", args)
		}
	}
}
