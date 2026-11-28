package providers

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseDocument(t *testing.T) {
	s, err := ParseDocument([]byte(`{"routes": {"srv1.example.com": "10.0.0.5"}, "default": "10.0.0.7:25565",
		"webhooks": [{"id": "stats", "url": "https://hooks.example.com/x"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if s.Routes["srv1.example.com"] != "10.0.0.5" || s.Default != "10.0.0.7:25565" || len(s.Webhooks) != 1 {
		t.Errorf("state = %+v", s)
	}

	for name, doc := range map[string]string{
		"unknown field":     `{"route": {}}`,
		"invalid host":      `{"routes": {"bad host": "10.0.0.5"}}`,
		"invalid backend":   `{"routes": {"srv1.example.com": "10.0.0.5:0"}}`,
		"duplicate host":    `{"routes": {"srv1.example.com": "10.0.0.5", "SRV1.example.com": "10.0.0.6"}}`,
		"invalid default":   `{"default": ":"}`,
		"invalid webhook":   `{"webhooks": [{"id": "x", "url": "ftp://x"}]}`,
		"duplicate webhook": `{"webhooks": [{"id": "x", "url": "https://a.example.com"}, {"id": "x", "url": "https://b.example.com"}]}`,
		"not json":          `routes: {}`,
	} {
		if _, err := ParseDocument([]byte(doc)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestFileProviderKeepsLastGoodState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.json")
	write := func(s string) {
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"routes": {"srv1.example.com": "10.0.0.5"}}`)

	updates := make(chan State, 10)
	ctx := t.Context()
	p := &FileProvider{Path: path, Interval: 10 * time.Millisecond}
	go func() { _ = p.Run(ctx, func(s State) { updates <- s }) }()

	next := func() State {
		select {
		case s := <-updates:
			return s
		case <-time.After(2 * time.Second):
			t.Fatal("no update")
			return State{}
		}
	}
	if s := next(); s.Routes["srv1.example.com"] != "10.0.0.5" {
		t.Fatalf("first = %+v", s)
	}

	write(`{"routes": {"srv1.example.com": "not a backend:x"}}`) // broken: no update
	time.Sleep(100 * time.Millisecond)
	select {
	case s := <-updates:
		t.Fatalf("broken file produced an update: %+v", s)
	default:
	}

	write(`{"routes": {"srv2.example.com": "10.0.0.6"}}`)
	if s := next(); s.Routes["srv2.example.com"] != "10.0.0.6" || len(s.Routes) != 1 {
		t.Fatalf("after fix = %+v", s)
	}
}
