//go:build !unix

package haproxy

import "os"

// HAProxy only runs on unix; this keeps the package building elsewhere (unit tests on Windows).
func softStop(p *os.Process) error { return p.Kill() }
