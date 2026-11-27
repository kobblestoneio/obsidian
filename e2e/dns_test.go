//go:build e2e

package e2e

import (
	"encoding/binary"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kobblestoneio/obsidian/internal/config"
)

type dnsMode int

const (
	dnsAnswer   dnsMode = iota // answer from the records
	dnsServfail                // SERVFAIL for every query
	dnsNXDomain                // NXDOMAIN for every query
	dnsDrop                    // no answer at all (timeout)
)

// fakeDNS is a minimal UDP DNS server answering A queries from a mutable record set.
type fakeDNS struct {
	addr    string
	mu      sync.Mutex
	records map[string]string // lower-case name -> IPv4
	mode    dnsMode
	queries int
}

func startDNS(t *testing.T) *fakeDNS {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	d := &fakeDNS{addr: pc.LocalAddr().String(), records: map[string]string{}}
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if resp := d.answer(buf[:n]); resp != nil {
				_, _ = pc.WriteTo(resp, from)
			}
		}
	}()
	return d
}

func (d *fakeDNS) set(name, ip string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.records[name] = ip
}

func (d *fakeDNS) setMode(m dnsMode) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.mode = m
}

func (d *fakeDNS) queryCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.queries
}

func (d *fakeDNS) answer(q []byte) []byte {
	if len(q) < 12 || binary.BigEndian.Uint16(q[4:]) != 1 {
		return nil
	}
	// Question: labels, then type and class.
	var labels []string
	p := 12
	for p < len(q) && q[p] != 0 {
		l := int(q[p])
		if p+1+l > len(q) {
			return nil
		}
		labels = append(labels, string(q[p+1:p+1+l]))
		p += 1 + l
	}
	if p+5 > len(q) {
		return nil
	}
	qend := p + 5
	qtype := binary.BigEndian.Uint16(q[p+1:])
	name := strings.ToLower(strings.Join(labels, "."))

	d.mu.Lock()
	d.queries++
	mode, ip := d.mode, d.records[name]
	d.mu.Unlock()

	rcode := uint16(0)
	switch {
	case mode == dnsDrop:
		return nil
	case mode == dnsServfail:
		rcode = 2
	case mode == dnsNXDomain, ip == "":
		rcode = 3
	}
	var answer []byte
	if rcode == 0 && qtype == 1 {
		answer = append(answer, 0xC0, 12)   // pointer to the name in the question
		answer = append(answer, 0, 1, 0, 1) // type A, class IN
		answer = append(answer, 0, 0, 0, 5) // TTL 5s
		answer = append(answer, 0, 4)       // rdlength
		answer = append(answer, net.ParseIP(ip).To4()...)
	}
	resp := make([]byte, 12, 12+len(q)+len(answer))
	copy(resp, q[:2])                                  // id
	binary.BigEndian.PutUint16(resp[2:], 0x8180|rcode) // response, RD, RA
	binary.BigEndian.PutUint16(resp[4:], 1)            // qdcount
	if len(answer) > 0 {
		binary.BigEndian.PutUint16(resp[6:], 1) // ancount
	}
	resp = append(resp, q[12:qend]...)
	return append(resp, answer...)
}

// startBackendsOnPort starts one backend per loopback IP, all on the same port, so that only the
// resolved address decides which one a connection reaches.
func startBackendsOnPort(t *testing.T, ips ...string) int {
	t.Helper()
	for attempt := 0; attempt < 20; attempt++ {
		port := freePort(t)
		var lns []net.Listener
		ok := true
		for _, ip := range ips {
			ln, err := net.Listen("tcp", fmt.Sprintf("%s:%d", ip, port))
			if err != nil {
				ok = false
				break
			}
			lns = append(lns, ln)
		}
		if !ok {
			for _, ln := range lns {
				ln.Close()
			}
			continue
		}
		for i, ln := range lns {
			serveBackend(t, ln, ips[i])
		}
		return port
	}
	t.Fatal("no free port on all loopback addresses")
	return 0
}

func TestDNSBackends(t *testing.T) {
	dns := startDNS(t)
	port := startBackendsOnPort(t, "127.0.0.2", "127.0.0.3")
	dns.set("mc.test", "127.0.0.2")
	r := startRouter(t, &config.Config{
		Mapping: map[string]string{
			"a.example":       fmt.Sprintf("mc.test:%d", port),
			"missing.example": fmt.Sprintf("missing.test:%d", port),
		},
		DNSServers: []string{dns.addr},
		DNSHold:    time.Second,
		DNSStale:   3 * time.Second,
	})
	hs := handshake("a.example", 25565, 2)
	// A remembered DNS failure short-circuits lookups for the hold time; wait it out so the next connection
	// resolves again and the stale time starts from a fresh answer.
	freshAnswer := func() {
		t.Helper()
		time.Sleep(1100 * time.Millisecond)
		r.eventually(t, "127.0.0.3", hs)
	}

	if got := backendOf(r.connect(t, hs)); got != "127.0.0.2" {
		t.Fatalf("got backend %q, want 127.0.0.2", got)
	}

	t.Run("answers are cached", func(t *testing.T) {
		before := dns.queryCount()
		for i := 0; i < 5; i++ {
			r.connect(t, hs)
		}
		if q := dns.queryCount() - before; q > 1 {
			t.Errorf("%d DNS queries for 5 connections within hold valid", q)
		}
	})

	t.Run("address change is picked up", func(t *testing.T) {
		dns.set("mc.test", "127.0.0.3")
		r.eventually(t, "127.0.0.3", hs)
	})

	for _, tc := range []struct {
		name string
		mode dnsMode
	}{{"timeout", dnsDrop}, {"servfail", dnsServfail}, {"nxdomain", dnsNXDomain}} {
		t.Run("stale answer during "+tc.name, func(t *testing.T) {
			freshAnswer()
			dns.setMode(tc.mode)
			defer dns.setMode(dnsAnswer)
			time.Sleep(1500 * time.Millisecond) // past hold valid, within the stale time
			if got := backendOf(r.connect(t, hs)); got != "127.0.0.3" {
				t.Errorf("got backend %q while DNS fails, want the last known 127.0.0.3", got)
			}
			// The failure is remembered: further connections neither query nor wait for the resolver.
			before := dns.queryCount()
			start := time.Now()
			for i := 0; i < 5; i++ {
				if got := backendOf(r.connect(t, hs)); got != "127.0.0.3" {
					t.Fatalf("got backend %q after a failed lookup", got)
				}
			}
			if d := time.Since(start); d > 250*time.Millisecond {
				t.Errorf("5 connections took %v during the outage, want no resolver wait", d)
			}
			if q := dns.queryCount() - before; q > 0 {
				t.Errorf("%d DNS queries after a failed lookup, want none within hold valid", q)
			}
		})
	}

	t.Run("gone after stale time", func(t *testing.T) {
		freshAnswer()
		dns.setMode(dnsNXDomain)
		defer dns.setMode(dnsAnswer)
		deadline := time.Now().Add(10 * time.Second)
		for backendOf(r.connect(t, hs)) != "" {
			if time.Now().After(deadline) {
				t.Fatal("still routed 10s after the name disappeared (stale time 3s)")
			}
			time.Sleep(250 * time.Millisecond)
		}
	})

	t.Run("unresolvable name is rejected", func(t *testing.T) {
		start := time.Now()
		if got := backendOf(r.connect(t, handshake("missing.example", 25565, 2))); got != "" {
			t.Errorf("got backend %q for an unresolvable name", got)
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("rejected after %v", d)
		}
	})
}
