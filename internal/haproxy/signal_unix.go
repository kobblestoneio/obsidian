//go:build unix

package haproxy

import (
	"os"
	"syscall"
)

func softStop(p *os.Process) error { return p.Signal(syscall.SIGUSR1) }
