//go:build e2e && linux

package e2e

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/kobblestoneio/obsidian/internal/config"
)

// HAProxy sizes its socket tables for maxconn. Without an explicit limit it derives one from the open file
// limit, which is 1048576 in many containers, and the worker starts with ~75 MB instead of ~12 MB.
func TestWorkerMemoryWithHighFileLimit(t *testing.T) {
	var lim syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
		t.Fatal(err)
	}
	if lim.Max < 1<<20 {
		t.Skipf("file limit is %d; the test needs 1048576 to be meaningful", lim.Max)
	}
	startRouter(t, &config.Config{})

	var worst int
	procs, _ := filepath.Glob("/proc/[0-9]*/status")
	for _, p := range procs {
		b, err := os.ReadFile(p)
		if err != nil || !strings.Contains(string(b), "Name:\thaproxy") {
			continue
		}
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
	t.Logf("largest haproxy anonymous RSS: %d KB", worst)
	if worst > 40*1024 {
		t.Errorf("haproxy uses %d KB anonymous memory, want < 40 MB (is maxconn set?)", worst)
	}
}
