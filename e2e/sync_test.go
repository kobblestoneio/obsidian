//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kobblestoneio/obsidian/internal/config"
	"github.com/kobblestoneio/obsidian/internal/haproxy"
	obsrouter "github.com/kobblestoneio/obsidian/internal/router"
)

// mapEntries returns HAProxy's entries of a map ("show map"), failing on duplicate keys.
func mapEntries(t *testing.T, rt *haproxy.Runtime, file string) map[string]string {
	t.Helper()
	out, err := rt.Exec(context.Background(), "show map "+file)
	if err != nil {
		t.Fatal(err)
	}
	entries := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line) // "<id> <key> <value>"
		if len(f) != 3 {
			continue
		}
		if _, dup := entries[f[1]]; dup {
			t.Errorf("duplicate map entry for %s", f[1])
		}
		entries[f[1]] = f[2]
	}
	return entries
}

func TestLargeRouteTable(t *testing.T) {
	const n = 10000
	a := startBackend(t, "a")
	b := startBackend(t, "b")
	mapping := map[string]string{"target.example": a.addr}
	for i := range n {
		mapping[fmt.Sprintf("server-%05d.example.com", i)] = a.addr
	}
	r := startRouter(t, &config.Config{Mapping: mapping})
	rt := r.runtime()
	routesMap := haproxy.Files{Dir: r.runDir}.RoutesMap()
	ctx := context.Background()

	entries := map[string]string{}
	for h, backend := range mapping {
		entries[h] = obsrouter.Encode(backend)
	}

	// The previous implementation: one connection per command.
	start := time.Now()
	out, err := rt.Exec(ctx, "prepare map "+routesMap)
	if err != nil {
		t.Fatal(err)
	}
	var version int
	fmt.Sscanf(strings.TrimSpace(out), "New version created: %d", &version)
	for h, v := range entries {
		if out, err := rt.Exec(ctx, fmt.Sprintf("add map @%d %s %s %s", version, routesMap, h, v)); err != nil || strings.TrimSpace(out) != "" {
			t.Fatalf("add map: %v %q", err, out)
		}
	}
	if _, err := rt.Exec(ctx, fmt.Sprintf("commit map @%d %s", version, routesMap)); err != nil {
		t.Fatal(err)
	}
	legacy := time.Since(start)

	start = time.Now()
	if err := rt.ReplaceMap(ctx, routesMap, entries); err != nil {
		t.Fatal(err)
	}
	full := time.Since(start)

	start = time.Now()
	c := haproxy.MapChanges{Set: map[string]string{"server-00042.example.com": obsrouter.Encode(b.addr)}}
	if err := rt.UpdateMap(ctx, routesMap, c); err != nil {
		t.Fatal(err)
	}
	single := time.Since(start)
	t.Logf("%d routes: full replace before %v, batched %v; one change %v", len(entries), legacy, full, single)

	if got := mapEntries(t, rt, routesMap); len(got) != n+1 || got["server-00042.example.com"] != obsrouter.Encode(b.addr) {
		t.Errorf("after the runtime changes HAProxy has %d entries, server-00042 = %q", len(got), got["server-00042.example.com"])
	}
	if single > 100*time.Millisecond {
		t.Errorf("a single change took %v", single)
	}
	if full >= legacy {
		t.Errorf("batched full replace (%v) is not faster than one connection per command (%v)", full, legacy)
	}
	// Undo the change made behind the syncer's back, so HAProxy matches its applied state again.
	c = haproxy.MapChanges{Set: map[string]string{"server-00042.example.com": obsrouter.Encode(a.addr)}}
	if err := rt.UpdateMap(ctx, routesMap, c); err != nil {
		t.Fatal(err)
	}

	// Through the API: the syncer sends the change only, and HAProxy ends up with exactly the table.
	r.post(t, "/routes", fmt.Sprintf(`{"serverAddress":"target.example","backend":%q}`, b.addr))
	r.eventually(t, "b", handshake("target.example", 25565, 2))
	got := mapEntries(t, rt, routesMap)
	for h, backend := range mapping {
		want := obsrouter.Encode(backend)
		if h == "target.example" {
			want = obsrouter.Encode(b.addr)
		}
		if got[h] != want {
			t.Errorf("HAProxy has %s = %q, want %q", h, got[h], want)
			break
		}
	}
	if len(got) != n+1 {
		t.Errorf("HAProxy has %d entries, want %d", len(got), n+1)
	}

	// A failing command inside a batch is detected.
	err = rt.UpdateMap(ctx, routesMap+".missing", haproxy.MapChanges{Add: map[string]string{"x.example": "ip/127.0.0.1/1"}})
	if err == nil {
		t.Error("update of a missing map succeeded")
	}
}
