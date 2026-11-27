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

// maxBatchLine bounds a ";"-joined command line. HAProxy reads a CLI line into one buffer (tune.bufsize,
// 16 KB by default), so batches stay well below that.
const maxBatchLine = 8 << 10

// ReplaceMap atomically replaces all entries of a map: the entries are added to a new version of the
// map, which then replaces the current one in a single step, so lookups never see a partial table. The
// version is only committed when every entry was added.
func (r *Runtime) ReplaceMap(ctx context.Context, mapFile string, entries map[string]string) error {
	out, err := r.Exec(ctx, "prepare map "+mapFile)
	if err != nil {
		return err
	}
	version, err := parseVersion(out)
	if err != nil {
		return fmt.Errorf("prepare map %s: %w", mapFile, err)
	}

	cmds := make([]string, 0, len(entries))
	for _, k := range sortedKeys(entries) {
		cmds = append(cmds, fmt.Sprintf("add map @%d %s %s %s", version, mapFile, k, entries[k]))
	}
	// Commit separately: HAProxy runs the rest of a batch after a failed command, so a commit in the same
	// batch could make an incomplete version live.
	if err := r.ExecBatch(ctx, cmds); err != nil {
		return err
	}
	return r.ExecBatch(ctx, []string{fmt.Sprintf("commit map @%d %s", version, mapFile)})
}

// MapChanges are the entries to change in a map, relative to what HAProxy holds.
type MapChanges struct {
	Add    map[string]string // keys HAProxy does not have
	Set    map[string]string // keys HAProxy has with another value
	Delete []string          // keys to remove
}

func (c MapChanges) Empty() bool { return len(c.Add) == 0 && len(c.Set) == 0 && len(c.Delete) == 0 }

// DiffMap computes the changes that turn the entries HAProxy holds (old) into the desired ones (new).
func DiffMap(old, new map[string]string) MapChanges {
	c := MapChanges{Add: map[string]string{}, Set: map[string]string{}}
	for k, v := range new {
		if ov, ok := old[k]; !ok {
			c.Add[k] = v
		} else if ov != v {
			c.Set[k] = v
		}
	}
	for k := range old {
		if _, ok := new[k]; !ok {
			c.Delete = append(c.Delete, k)
		}
	}
	slices.Sort(c.Delete)
	return c
}

// UpdateMap applies changes to the live map entry by entry. Each entry changes atomically, but the set
// of changes does not: if it fails, HAProxy may hold some of them, and the caller must not assume a
// known state (ReplaceMap restores one).
func (r *Runtime) UpdateMap(ctx context.Context, mapFile string, c MapChanges) error {
	var cmds []string
	for _, k := range c.Delete {
		cmds = append(cmds, fmt.Sprintf("del map %s %s", mapFile, k))
	}
	for _, k := range sortedKeys(c.Set) {
		cmds = append(cmds, fmt.Sprintf("set map %s %s %s", mapFile, k, c.Set[k]))
	}
	// "add map" adds another entry for an existing key instead of replacing it, so it is only used for
	// keys HAProxy does not hold.
	for _, k := range sortedKeys(c.Add) {
		cmds = append(cmds, fmt.Sprintf("add map %s %s %s", mapFile, k, c.Add[k]))
	}
	return r.ExecBatch(ctx, cmds)
}

// ExecBatch runs commands that print nothing on success. They are joined with ";" into as few lines (one
// connection each) as fit maxBatchLine. Any output is an error; the whole batch then counts as failed.
// Commands must not contain ";" or newlines (hostnames and backends are validated for that).
func (r *Runtime) ExecBatch(ctx context.Context, cmds []string) error {
	var line strings.Builder
	flush := func() error {
		if line.Len() == 0 {
			return nil
		}
		cmd := line.String()
		line.Reset()
		out, err := r.Exec(ctx, cmd)
		if err != nil {
			return err
		}
		if msg := strings.TrimSpace(out); msg != "" {
			return fmt.Errorf("%s: %s", firstCommand(cmd), msg)
		}
		return nil
	}
	for _, c := range cmds {
		if strings.ContainsAny(c, ";\n") {
			return fmt.Errorf("invalid runtime command %q", c)
		}
		if line.Len() > 0 && line.Len()+1+len(c) > maxBatchLine {
			if err := flush(); err != nil {
				return err
			}
		}
		if line.Len() > 0 {
			line.WriteByte(';')
		}
		line.WriteString(c)
	}
	return flush()
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func firstCommand(line string) string {
	if i := strings.IndexByte(line, ';'); i > 0 {
		return line[:i] + ";..."
	}
	return line
}

// RouteTable is the frontend's stick table with the current connections per route.
const RouteTable = "minecraft"

// DefaultRouteKey is the key of connections that went to the default route.
const DefaultRouteKey = "@default"

// Connections returns the current connections per route key (hostname, or DefaultRouteKey). Routes
// without connections may be missing.
func (r *Runtime) Connections(ctx context.Context) (map[string]int, error) {
	out, err := r.Exec(ctx, "show table "+RouteTable)
	if err != nil {
		return nil, err
	}
	return parseConnections(out)
}

// parseConnections reads "show table" output, one entry per line:
// "0x55d0c0: key=survival.example.com use=1 exp=599998 shard=0 conn_cur=1".
func parseConnections(out string) (map[string]int, error) {
	conns := map[string]int{}
	lines := strings.Split(out, "\n")
	if len(lines) == 0 || !strings.HasPrefix(lines[0], "# table: ") {
		return nil, fmt.Errorf("show table: unexpected response %q", firstLine(out))
	}
	for _, line := range lines[1:] {
		var key string
		cur := -1
		for _, f := range strings.Fields(line) {
			if v, ok := strings.CutPrefix(f, "key="); ok {
				key = v
			} else if v, ok := strings.CutPrefix(f, "conn_cur="); ok {
				if n, err := strconv.Atoi(v); err == nil {
					cur = n
				}
			}
		}
		if key != "" && cur >= 0 {
			conns[key] = cur
		}
	}
	return conns, nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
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
