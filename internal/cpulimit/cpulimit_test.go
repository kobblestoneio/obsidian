package cpulimit

import (
	"os"
	"path/filepath"
	"testing"
)

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestThreads(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		cpus  int
		want  int
	}{
		{"no cgroup files", nil, 8, 1},
		{"v2 unlimited", map[string]string{"cpu.max": "max 100000\n"}, 8, 1},
		{"v2 half a CPU", map[string]string{"cpu.max": "50000 100000\n"}, 8, 1},
		{"v2 two CPUs", map[string]string{"cpu.max": "200000 100000\n"}, 8, 2},
		{"v2 1.5 CPUs rounds up", map[string]string{"cpu.max": "150000 100000\n"}, 8, 2},
		{"v2 more than the machine", map[string]string{"cpu.max": "1600000 100000\n"}, 4, 4},
		{"v1 unlimited", map[string]string{"cpu/cpu.cfs_quota_us": "-1\n", "cpu/cpu.cfs_period_us": "100000\n"}, 8, 1},
		{"v1 three CPUs", map[string]string{"cpu/cpu.cfs_quota_us": "300000\n", "cpu/cpu.cfs_period_us": "100000\n"}, 8, 3},
		{"garbage", map[string]string{"cpu.max": "abc\n"}, 8, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range tc.files {
				write(t, dir, name, content)
			}
			if got := threads(dir, tc.cpus); got != tc.want {
				t.Errorf("threads = %d, want %d", got, tc.want)
			}
		})
	}
}
