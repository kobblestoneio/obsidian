package providers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func kobblestoneRouteObject(name, parent, created, hostname, backend string) map[string]any {
	status := map[string]any{}
	if hostname != "" {
		status["hostname"] = hostname
		status["routerName"] = "ignored-by-the-provider"
	}
	if backend != "" {
		status["backend"] = backend
	}
	return map[string]any{
		"apiVersion": "kobblestone.io/v1alpha1",
		"kind":       "Route",
		"metadata":   map[string]any{"name": name, "namespace": "minecraft", "resourceVersion": "1", "creationTimestamp": created},
		"spec":       map[string]any{"parentRef": map[string]any{"name": parent}, "hostname": hostname, "backendRef": map[string]any{"name": name}},
		"status":     status,
	}
}

func TestKobblestoneProvider(t *testing.T) {
	f := &fakeAPIServer{watches: make(chan []map[string]any, 4)}
	f.list = []map[string]any{
		kobblestoneRouteObject("srv1", "public", "2026-11-28T10:00:00Z", "srv1.example.com", "srv1.minecraft.svc.cluster.local:25565"),
		kobblestoneRouteObject("other", "internal", "2026-11-28T10:00:00Z", "other.lan", "other.minecraft.svc.cluster.local:25565"),
		// Not accepted by the operator yet: no status.
		kobblestoneRouteObject("pending", "public", "2026-11-28T10:00:00Z", "", ""),
		// Same hostname as srv1, but newer: srv1 keeps it.
		kobblestoneRouteObject("dup", "public", "2026-11-28T11:00:00Z", "srv1.example.com", "dup.minecraft.svc.cluster.local:25565"),
	}
	var mu sync.Mutex
	var paths, selectors []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		selectors = append(selectors, r.URL.Query().Get("fieldSelector"))
		mu.Unlock()
		f.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	updates := make(chan State, 10)
	p := &KobblestoneProvider{
		Router: "public", Namespace: "minecraft",
		Kube: KubeClient{Server: srv.URL, Client: srv.Client(), Token: func() (string, error) { return "test-token", nil }},
	}
	go func() { _ = p.Run(t.Context(), func(s State) { updates <- s }) }()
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
		t.Fatalf("after list = %+v", s.Routes)
	}
	mu.Lock()
	if paths[0] != "/apis/kobblestone.io/v1alpha1/namespaces/minecraft/routes" {
		t.Errorf("path = %q", paths[0])
	}
	for i, sel := range selectors { // the list and the watch
		if sel != "spec.parentRef.name=public" {
			t.Errorf("request %d: fieldSelector = %q", i, sel)
		}
	}
	mu.Unlock()

	// The operator accepts "pending"; srv1 moves to another Router.
	f.watches <- []map[string]any{
		{"type": "MODIFIED", "object": kobblestoneRouteObject("pending", "public", "2026-11-28T10:00:00Z", "srv2.example.com", "srv2.minecraft.svc.cluster.local:25565")},
		{"type": "MODIFIED", "object": kobblestoneRouteObject("srv1", "internal", "2026-11-28T10:00:00Z", "srv1.example.com", "srv1.minecraft.svc.cluster.local:25565")},
	}
	s = next()
	want := map[string]string{
		"srv2.example.com": "srv2.minecraft.svc.cluster.local:25565",
		"srv1.example.com": "dup.minecraft.svc.cluster.local:25565", // dup takes over the hostname
	}
	if len(s.Routes) != len(want) || s.Routes["srv1.example.com"] != want["srv1.example.com"] || s.Routes["srv2.example.com"] != want["srv2.example.com"] {
		t.Fatalf("after watch = %+v, want %+v", s.Routes, want)
	}
}

func TestKobblestoneProviderMissingCRD(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	p := &KobblestoneProvider{Router: "r", Kube: KubeClient{Server: srv.URL, Client: srv.Client()}}
	w := &kubeWatch[kobblestoneRoute]{
		client: &p.Kube, path: namespacedPath("/apis/kobblestone.io/v1alpha1", "routes"), convert: p.convert, log: p.log(),
		items: map[string]kobblestoneRoute{}, listed: map[string]bool{}, changed: make(chan struct{}, 1),
	}
	if _, err := w.list(t.Context(), "minecraft"); err == nil || !strings.Contains(err.Error(), "CRD installed") {
		t.Errorf("err = %v", err)
	}
}
