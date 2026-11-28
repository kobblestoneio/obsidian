package providers

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"time"
)

// FileProvider reads a Document from a file and rereads it when its content changes.
//
// It polls instead of using inotify: a ConfigMap update swaps a symlink in the mounted directory rather than
// writing the file, which inotify watches on the file itself miss, and polling a small file every few seconds
// costs nothing. It also needs no dependency.
type FileProvider struct {
	ProviderName string
	Path         string
	Interval     time.Duration // default 2s
	Log          *slog.Logger
}

func (p *FileProvider) Name() string { return nameOr(p.ProviderName, TypeFile) }
func (p *FileProvider) Type() string { return TypeFile }

func (p *FileProvider) Run(ctx context.Context, update func(State)) error {
	interval := p.Interval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	var last []byte
	var lastErr string
	check := func() {
		b, err := os.ReadFile(p.Path)
		if err == nil && last != nil && bytes.Equal(b, last) {
			return
		}
		var s State
		if err == nil {
			s, err = ParseDocument(b)
		}
		if err != nil {
			// Keep the last good state. Log each distinct error once, not on every poll.
			if err.Error() != lastErr {
				lastErr = err.Error()
				p.log().Error("reading routes file failed, keeping the last good state", "path", p.Path, "error", err)
			}
			return
		}
		last, lastErr = b, ""
		p.log().Info("routes file loaded", "path", p.Path, "routes", len(s.Routes), "webhooks", len(s.Webhooks))
		update(s)
	}
	check()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			check()
		}
	}
}

func (p *FileProvider) log() *slog.Logger {
	if p.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return p.Log
}
