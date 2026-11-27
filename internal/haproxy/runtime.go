package haproxy

import (
	"context"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Runtime is a client for the HAProxy runtime API (stats socket).
type Runtime struct {
	Network string // "unix" (default) or "tcp"
	Address string
	Timeout time.Duration
}

// Exec runs one command and returns its output.
func (r *Runtime) Exec(ctx context.Context, command string) (string, error) {
	network := r.Network
	if network == "" {
		network = "unix"
	}
	timeout := r.Timeout
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var d net.Dialer
	conn, err := d.DialContext(ctx, network, r.Address)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if _, err := io.WriteString(conn, command+"\n"); err != nil {
		return "", err
	}
	out, err := io.ReadAll(conn)
	if err != nil {
		return "", fmt.Errorf("%s: %w", firstWord(command), err)
	}
	return string(out), nil
}

// ReplaceMap atomically replaces all entries of a map: the entries are added to a new version of the
// map, which then replaces the current one in a single step, so lookups never see a partial table.
func (r *Runtime) ReplaceMap(ctx context.Context, mapFile string, entries map[string]string) error {
	out, err := r.Exec(ctx, "prepare map "+mapFile)
	if err != nil {
		return err
	}
	version, err := parseVersion(out)
	if err != nil {
		return fmt.Errorf("prepare map %s: %w", mapFile, err)
	}

	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		cmd := fmt.Sprintf("add map @%d %s %s %s", version, mapFile, k, entries[k])
		if err := r.expectEmpty(ctx, cmd); err != nil {
			return err
		}
	}
	return r.expectEmpty(ctx, fmt.Sprintf("commit map @%d %s", version, mapFile))
}

func (r *Runtime) expectEmpty(ctx context.Context, cmd string) error {
	out, err := r.Exec(ctx, cmd)
	if err != nil {
		return err
	}
	if msg := strings.TrimSpace(out); msg != "" {
		return fmt.Errorf("%s: %s", cmd, msg)
	}
	return nil
}

// parseVersion reads the version from "New version created: 3".
func parseVersion(out string) (int, error) {
	out = strings.TrimSpace(out)
	const prefix = "New version created:"
	if !strings.HasPrefix(out, prefix) {
		return 0, fmt.Errorf("unexpected response %q", out)
	}
	return strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(out, prefix)))
}

func firstWord(s string) string {
	if i := strings.IndexByte(s, ' '); i > 0 {
		return s[:i]
	}
	return s
}
