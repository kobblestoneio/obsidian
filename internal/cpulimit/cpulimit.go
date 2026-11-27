// Package cpulimit reads the container's CPU limit (cgroup CPU quota).
//
// HAProxy sizes itself by the CPUs it may run on, which in a container are all of the node's CPUs: a
// Kubernetes CPU limit is a quota on CPU time, not a CPU set. The quota is what says how much CPU the
// router may really use.
package cpulimit

import (
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Threads returns the number of HAProxy threads for the container: the CPU limit rounded up, 1 when there
// is no limit, and never more than the CPUs available.
func Threads() int {
	return threads("/sys/fs/cgroup", runtime.NumCPU())
}

func threads(root string, cpus int) int {
	limit, ok := Limit(root)
	if !ok {
		return 1
	}
	return max(1, min(int(math.Ceil(limit)), cpus))
}

// Limit returns the CPU limit in CPUs under the cgroup filesystem root, and false when there is none.
func Limit(root string) (float64, bool) {
	// cgroup v2: "<quota> <period>" or "max <period>".
	if b, err := os.ReadFile(filepath.Join(root, "cpu.max")); err == nil {
		f := strings.Fields(string(b))
		if len(f) == 2 && f[0] != "max" {
			return ratio(f[0], f[1])
		}
		return 0, false
	}
	// cgroup v1: quota is -1 without a limit.
	quota, err1 := os.ReadFile(filepath.Join(root, "cpu", "cpu.cfs_quota_us"))
	period, err2 := os.ReadFile(filepath.Join(root, "cpu", "cpu.cfs_period_us"))
	if err1 != nil || err2 != nil {
		return 0, false
	}
	return ratio(strings.TrimSpace(string(quota)), strings.TrimSpace(string(period)))
}

func ratio(quota, period string) (float64, bool) {
	q, err1 := strconv.ParseFloat(quota, 64)
	p, err2 := strconv.ParseFloat(period, 64)
	if err1 != nil || err2 != nil || q <= 0 || p <= 0 {
		return 0, false
	}
	return q / p, true
}
