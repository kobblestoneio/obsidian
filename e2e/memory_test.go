//go:build e2e && linux

package e2e

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/kobblestoneio/obsidian/internal/config"
)

// HAProxy sizes its socket tables for maxconn and starts one thread per CPU of the machine. Without explicit
// limits it derives maxconn from the open file limit (1048576 in many containers) and the worker starts with
// ~75 MB instead of ~8 MB. obsidian runs a single HAProxy process (no master) with threads from the CPU limit.
func TestHAProxyFootprint(t *testing.T) {
	var lim syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
		t.Fatal(err)
	}
	if lim.Max < 1<<20 {
		t.Skipf("file limit is %d; the test needs 1048576 to be meaningful", lim.Max)
	}
	r := startRouter(t, &config.Config{})

	var worst, count int
	procs, _ := filepath.Glob("/proc/[0-9]*/status")
	for _, p := range procs {
		b, err := os.ReadFile(p)
		if err != nil || !strings.Contains(string(b), "Name:\thaproxy") {
			continue
		}
		count++
		for _, line := range strings.Split(string(b), "\n") {
			if f := strings.Fields(line); len(f) >= 2 && f[0] == "RssAnon:" {
				kb, _ := strconv.Atoi(f[1])
				worst = max(worst, kb)
			}
		}
	}
	if worst == 0 {
		t.Fatal("no haproxy process found")
	}
	t.Logf("haproxy processes: %d, anonymous RSS: %d KB", count, worst)
	if count != 1 {
		t.Errorf("%d haproxy processes, want 1 (no master process)", count)
	}
	if worst > 20*1024 {
		t.Errorf("haproxy uses %d KB anonymous memory, want < 20 MB (are maxconn and nbthread set?)", worst)
	}

	// The build container has no CPU limit, so the automatic thread count is 1.
	info, err := r.runtime().Exec(context.Background(), "show info")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(info, "Nbthread: 1\n") {
		t.Errorf("want Nbthread: 1 without a CPU limit, show info:\n%s", info)
	}
}
