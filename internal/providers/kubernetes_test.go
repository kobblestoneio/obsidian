package providers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAPIServer serves Service lists and watch streams. A watch stream sends every queued batch of events, as
// a real API server sends all events on one stream, until it sends an ERROR event or the client goes away.
type fakeAPIServer struct {
	mu      sync.Mutex
	list    []map[string]any
	watches chan []map[string]any
	lists   int
}

func service(ns, name string, annotations map[string]string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{
			"name": name, "namespace": ns, "resourceVersion": "1",
			"creationTimestamp": "2026-11-28T10:00:00Z", "annotations": annotations,
		},
		"spec": map[string]any{"ports": []map[string]any{{"name": "minecraft", "port": 25565}}},
	}
}

func (f *fakeAPIServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer test-token" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.URL.Query().Get("watch") == "" {
		f.mu.Lock()
		f.lists++
		body := map[string]any{"metadata": map[string]any{"resourceVersion": "10"}, "items": f.list}
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(body)
		return
	}
	w.WriteHeader(http.StatusOK)
	w.(http.Flusher).Flush()
	enc := json.NewEncoder(w)
	for {
		select {
		case events := <-f.watches:
			for _, ev := range events {
				_ = enc.Encode(ev)
				w.(http.Flusher).Flush()
				if ev["type"] == "ERROR" {
					return
				}
			}
		case <-r.Context().Done():
			return
		}
	}
}

func TestKubernetesProviderListAndWatch(t *testing.T) {
	f := &fakeAPIServer{watches: make(chan []map[string]any, 4)}
	f.list = []map[string]any{
		service("minecraft", "srv1", map[string]string{"public.obsidian.kobblestone.io/hostnames": "srv1.example.com"}),
		service("minecraft", "other", map[string]string{"internal.obsidian.kobblestone.io/hostnames": "other.lan"}),
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close) // after t.Context() is cancelled, which ends the open watch

	updates := make(chan State, 10)
	ctx := t.Context()
	p := &KubernetesProvider{
		Instance: "public",
		Kube:     KubeClient{Server: srv.URL, Client: srv.Client(), Token: func() (string, error) { return "test-token", nil }},
	}
	go func() { _ = p.Run(ctx, func(s State) { updates <- s }) }()
	next := func() State {
		select {
		case s := <-updates:
			return s
		case <-time.After(3 * time.Second):
			t.Fatal("no update")
			return State{}
		}
	}

	s := next()
	if len(s.Routes) != 1 || s.Routes["srv1.example.com"] != "srv1.minecraft.svc.cluster.local:25565" {
		t.Fatalf("after list = %+v", s)
	}

	// A new Service for this instance, and srv1 losing its annotation.
	f.watches <- []map[string]any{
		{"type": "ADDED", "object": service("minecraft", "srv2", map[string]string{"public.obsidian.kobblestone.io/hostnames": "srv2.example.com"})},
		{"type": "MODIFIED", "object": service("minecraft", "srv1", nil)},
	}
	s = next()
	if len(s.Routes) != 1 || s.Routes["srv2.example.com"] != "srv2.minecraft.svc.cluster.local:25565" {
		t.Fatalf("after watch = %+v", s)
	}

	// An expired watch makes the provider list again; the list still has srv1, so it comes back.
	f.watches <- []map[string]any{{"type": "ERROR", "object": map[string]any{"code": 410, "message": "too old resource version"}}}
	s = next()
	if _, ok := s.Routes["srv1.example.com"]; !ok || len(s.Routes) != 1 {
		t.Fatalf("after relist = %+v", s)
	}
	f.mu.Lock()
	lists := f.lists
	f.mu.Unlock()
	if lists != 2 {
		t.Errorf("lists = %d, want 2", lists)
	}
}

func TestKubernetesProviderForbidden(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer srv.Close()
	p := &KubernetesProvider{Instance: "x", Kube: KubeClient{Server: srv.URL, Client: srv.Client()}}
	w := &kubeWatch[Discovered]{
		client: &p.Kube, path: namespacedPath("/api/v1", "services"), convert: p.convert, log: p.log(),
		items: map[string]Discovered{}, listed: map[string]bool{}, changed: make(chan struct{}, 1),
	}
	_, err := w.list(context.Background(), "minecraft")
	if err == nil || !strings.Contains(err.Error(), "get, list and watch") {
		t.Errorf("err = %v", err)
	}
}
