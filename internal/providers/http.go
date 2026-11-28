package providers

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"
)

// HTTPProvider fetches a Document from a URL at an interval, for systems that know which servers exist, such
// as hosting panels. Like a file, the document is validated as a whole, and failures keep the last good state.
type HTTPProvider struct {
	ProviderName string
	URL          string
	Interval     time.Duration     // default 10s
	Headers      map[string]string // e.g. Authorization
	Client       *http.Client      // default: 10s timeout
	Log          *slog.Logger
}

const maxDocumentSize = 8 << 20

func (p *HTTPProvider) Name() string { return nameOr(p.ProviderName, TypeHTTP) }
func (p *HTTPProvider) Type() string { return TypeHTTP }

func (p *HTTPProvider) Run(ctx context.Context, update func(State)) error {
	interval := p.Interval
	if interval <= 0 {
		interval = 10 * time.Second
	}
	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	var last []byte
	var lastErr string
	check := func() {
		b, err := p.fetch(ctx, client)
		if err == nil && last != nil && bytes.Equal(b, last) {
			return
		}
		var s State
		if err == nil {
			s, err = ParseDocument(b)
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if err.Error() != lastErr {
				lastErr = err.Error()
				p.log().Error("fetching routes failed, keeping the last good state", "url", p.URL, "error", err)
			}
			return
		}
		last, lastErr = b, ""
		p.log().Info("routes fetched", "url", p.URL, "routes", len(s.Routes), "webhooks", len(s.Webhooks))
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

func (p *HTTPProvider) fetch(ctx context.Context, client *http.Client) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.URL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	for k, v := range p.Headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s", resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxDocumentSize+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxDocumentSize {
		return nil, fmt.Errorf("document larger than %d bytes", maxDocumentSize)
	}
	return b, nil
}

func (p *HTTPProvider) log() *slog.Logger {
	if p.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return p.Log
}
