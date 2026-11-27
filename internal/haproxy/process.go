package haproxy

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// Check validates a configuration file with "haproxy -c".
func Check(ctx context.Context, bin, configFile string) error {
	out, err := exec.CommandContext(ctx, bin, "-c", "-q", "-f", configFile).CombinedOutput()
	if err != nil {
		return fmt.Errorf("haproxy -c: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Run starts HAProxy as a single process in the foreground and waits for it to exit. When ctx is
// cancelled, HAProxy gets a soft-stop: it stops accepting connections and waits for the open ones to
// close, at most for the configured hard-stop-after.
//
// There is no master process (-W): it exists for reloads and for supervising workers. obsidian never
// reloads (routes are runtime map swaps) and supervises HAProxy itself, so it would only cost memory.
func Run(ctx context.Context, bin string, files Files) error {
	cmd := exec.Command(bin, "-db", "-f", files.Config())
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start haproxy: %w", err)
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case err := <-done:
		if err == nil {
			err = fmt.Errorf("haproxy exited")
		}
		return fmt.Errorf("haproxy: %w", err)
	case <-ctx.Done():
		if err := softStop(cmd.Process); err != nil {
			_ = cmd.Process.Kill()
		}
		<-done
		return nil
	}
}
