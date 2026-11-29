// Package routes holds the hostname -> backend table.
package routes

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
)

// DefaultPort is used for backends without a port.
const DefaultPort = "25565"

// Validation errors; returned errors wrap one of these.
var (
	ErrInvalidHost    = errors.New("invalid hostname")
	ErrInvalidBackend = errors.New("invalid backend")
)

// DuplicateHostError reports two routes for the same hostname.
type DuplicateHostError struct{ Host string }

func (e *DuplicateHostError) Error() string { return fmt.Sprintf("duplicate hostname %q", e.Host) }

// NormalizeHost lowercases a hostname and strips a trailing dot, the same way the Lua handshake parser
// does. Only DNS characters are allowed, which also keeps it safe to use in runtime API commands.
func NormalizeHost(host string) (string, error) {
	h := strings.TrimRight(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "" || len(h) > 253 {
		return "", fmt.Errorf("%w %q", ErrInvalidHost, host)
	}
	for _, c := range h {
		if !isHostChar(c) {
			return "", fmt.Errorf("%w %q", ErrInvalidHost, host)
		}
	}
	return h, nil
}

// NormalizeBackend validates "host[:port]" and adds the default port when it is missing.
func NormalizeBackend(backend string) (string, error) {
	b := strings.TrimSpace(backend)
	if b == "" {
		return "", fmt.Errorf("%w: empty", ErrInvalidBackend)
	}
	host, port, err := net.SplitHostPort(b)
	if err != nil {
		// No port (bare IPv6 addresses must be bracketed to carry one).
		host, port = strings.Trim(b, "[]"), DefaultPort
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("%w %q: port must be 1-65535", ErrInvalidBackend, backend)
	}
	if ip := net.ParseIP(host); ip != nil {
		return net.JoinHostPort(ip.String(), port), nil
	}
	if host == "" {
		return "", fmt.Errorf("%w %q", ErrInvalidBackend, backend)
	}
	for _, c := range host {
		if !isHostChar(c) && !(c >= 'A' && c <= 'Z') {
			return "", fmt.Errorf("%w %q", ErrInvalidBackend, backend)
		}
	}
	return net.JoinHostPort(host, port), nil
}

func isHostChar(c rune) bool {
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_'
}
