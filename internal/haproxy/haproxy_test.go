package haproxy

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRenderConfig(t *testing.T) {
	out, err := RenderConfig(Params{
		Listen: ":25565", RuntimeSocket: "/run/o/haproxy.sock", LuaFile: "/run/o/minecraft.lua",
		RoutesMap: "/run/o/routes.map", DefaultMap: "/run/o/default.map",
		ReceiveProxyProtocol: true, TrustedProxies: []string{"10.0.0.0/8", "127.0.0.1"},
		UseProxyProtocol: true, ClientsToDeny: []string{"192.168.0.0/16"}, ConnectionRateLimit: 20, MaxConnections: 10000, Threads: 2,
		DialTimeout: 1500 * time.Millisecond, HandshakeTimeout: 5 * time.Second,
		IdleTimeout: 2 * time.Minute, ShutdownTimeout: 30 * time.Second,
		DNSServers: []string{"10.96.0.10:53"}, DNSFamily: "ipv4", DNSHold: 10 * time.Second, DNSStale: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"timeout connect 1500ms",
		"timeout client 120s",
		"rate-limit sessions 20",
		"maxconn 10000",
		"nbthread 2",
		"tcp-request connection expect-proxy layer4 if { src 10.0.0.0/8 127.0.0.1 }",
		"tcp-request session reject if { src 192.168.0.0/16 }",
		"map_str(/run/o/routes.map)",
		"server dynamic 0.0.0.0:0 send-proxy-v2",
		"lua.minecraft_dns_before 10000 if { var(txn.mc_name) -m found }",
		"do-resolve(txn.mc_ip,dns,ipv4) var(txn.mc_name) if { var(txn.mc_name) -m found } !{ var(txn.mc_dns_stale) -m found }",
		"lua.minecraft_dns_after 60000 if",
		"nameserver ns0 10.96.0.10:53",
		"hold valid 10s",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("config is missing %q:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "frontend metrics_internal\n") {
		t.Error("config is missing the internal metrics frontend")
	}
	for _, unwanted := range []string{"parse-resolv-conf", "clients-to-allow", "reject unless { src", "frontend metrics\n"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("config unexpectedly contains %q", unwanted)
		}
	}
}

func TestWriteMap(t *testing.T) {
	p := filepath.Join(t.TempDir(), "routes.map")
	if err := WriteMap(p, map[string]string{"b.example": "10.0.0.2/25565", "a.example": "10.0.0.1/25565"}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if got := string(b); got != mapFileHeader+"a.example 10.0.0.1/25565\nb.example 10.0.0.2/25565\n" {
		t.Errorf("map = %q", got)
	}
}

// fakeRuntime answers like HAProxy's stats socket: one command per connection.
func fakeRuntime(t *testing.T, answer func(cmd string) string) (*Runtime, *[]string) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var cmds []string
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(c).ReadString('\n')
			cmd := strings.TrimSuffix(line, "\n")
			cmds = append(cmds, cmd)
			_, _ = c.Write([]byte(answer(cmd)))
			c.Close()
		}
	}()
	return &Runtime{Network: "tcp", Address: ln.Addr().String()}, &cmds
}

func TestReplaceMap(t *testing.T) {
	rt, cmds := fakeRuntime(t, func(cmd string) string {
		if strings.HasPrefix(cmd, "prepare map") {
			return "New version created: 7\n\n"
		}
		return "\n"
	})
	err := rt.ReplaceMap(context.Background(), "/m", map[string]string{"b": "2/1", "a": "1/1"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"prepare map /m", "add map @7 /m a 1/1;add map @7 /m b 2/1", "commit map @7 /m"}
	if strings.Join(*cmds, "|") != strings.Join(want, "|") {
		t.Errorf("commands = %q", *cmds)
	}
}

func TestReplaceMapDoesNotCommitAfterFailedAdd(t *testing.T) {
	rt, cmds := fakeRuntime(t, func(cmd string) string {
		if strings.HasPrefix(cmd, "prepare map") {
			return "New version created: 1\n"
		}
		return "Unknown map identifier. Please use #<id> or <file>.\n"
	})
	if err := rt.ReplaceMap(context.Background(), "/m", map[string]string{"a": "1/1"}); err == nil {
		t.Fatal("expected error")
	}
	for _, c := range *cmds {
		if strings.Contains(c, "commit") {
			t.Errorf("committed after a failed add: %q", c)
		}
	}
}

func TestUpdateMap(t *testing.T) {
	rt, cmds := fakeRuntime(t, func(string) string { return "\n" })
	c := DiffMap(
		map[string]string{"keep": "1", "change": "1", "gone": "1"},
		map[string]string{"keep": "1", "change": "2", "new": "3"},
	)
	if err := rt.UpdateMap(context.Background(), "/m", c); err != nil {
		t.Fatal(err)
	}
	want := "del map /m gone;set map /m change 2;add map /m new 3"
	if len(*cmds) != 1 || (*cmds)[0] != want {
		t.Errorf("commands = %q, want one line %q", *cmds, want)
	}
}

func TestExecBatchSplitsLongBatches(t *testing.T) {
	rt, lines := fakeRuntime(t, func(string) string { return "\n" })
	var cmds []string
	for i := range 2000 {
		cmds = append(cmds, fmt.Sprintf("add map /run/obsidian/routes.map server-%04d.example.com dns/mc-%04d.minecraft.svc.cluster.local/25565", i, i))
	}
	if err := rt.ExecBatch(context.Background(), cmds); err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, l := range *lines {
		if len(l) > maxBatchLine {
			t.Errorf("line of %d bytes exceeds %d", len(l), maxBatchLine)
		}
		total += strings.Count(l, ";") + 1
	}
	if total != len(cmds) {
		t.Errorf("%d commands sent, want %d", total, len(cmds))
	}
	t.Logf("%d commands in %d connections", len(cmds), len(*lines))
	if err := rt.ExecBatch(context.Background(), []string{"del map /m a;b"}); err == nil {
		t.Error("command with ';' accepted")
	}
}

func TestParseRouteTable(t *testing.T) {
	out := "# table: minecraft, type: string, size:100000, used:2\n" +
		"0x55d0c0e8: key=survival.example.com use=2 exp=86398974 shard=0 conn_cnt=7 conn_cur=2 bytes_in_cnt=512 bytes_out_cnt=4096 gpc0=3 gpc1=4 gpc2=0\n" +
		"0x55d0c1a0: key=@no-route use=0 exp=12000 shard=0 conn_cnt=5 conn_cur=0 bytes_in_cnt=0 bytes_out_cnt=0 gpc0=0 gpc1=0 gpc2=0\n\n"
	got, err := parseRouteTable(out)
	if err != nil {
		t.Fatal(err)
	}
	want := RouteCounters{Current: 2, Connections: 7, Logins: 3, StatusPings: 4, BytesReceived: 512, BytesSent: 4096}
	if len(got) != 2 || got["survival.example.com"] != want || got[NoRouteKey].Connections != 5 {
		t.Errorf("counters = %+v", got)
	}
	if _, err := parseRouteTable("Unknown command.\n"); err == nil {
		t.Error("unexpected response accepted")
	}
}

func TestParseWebhookStats(t *testing.T) {
	stats, queue, err := parseWebhookStats("queue 3\nwebhook stats 10 2 1\nwebhook mc-router 5 0 0\n")
	if err != nil {
		t.Fatal(err)
	}
	if queue != 3 || len(stats) != 2 || stats["stats"] != (WebhookStats{Succeeded: 10, Failed: 2, Dropped: 1}) {
		t.Errorf("stats = %+v, queue = %d", stats, queue)
	}
	if _, _, err := parseWebhookStats("Unknown command.\n"); err == nil {
		t.Error("unexpected response accepted")
	}
}
