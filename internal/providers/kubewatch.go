package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	watchTimeout = 5 * time.Minute
	retryDelay   = 5 * time.Second
	settleDelay  = 250 * time.Millisecond
)

// kubeWatch lists and watches one resource type in some namespaces and keeps the objects that matter. Run calls
// report with all kept objects once every namespace was listed, and after changes settle.
type kubeWatch[T any] struct {
	client        *KubeClient
	namespaces    []string // "" watches all namespaces
	labelSelector string
	// fieldSelector filters on the server, e.g. by a CRD's selectableFields. Objects that stop matching arrive
	// as DELETED events.
	fieldSelector string
	// path returns the API path of the resource in a namespace ("" for all namespaces).
	path func(ns string) string
	// convert turns an object into the value to keep; keep is false for objects that don't matter.
	convert func(raw json.RawMessage) (id string, v T, keep bool, err error)
	log     *slog.Logger

	mu      sync.Mutex
	items   map[string]T    // "namespace/name" -> value
	listed  map[string]bool // namespaces listed at least once
	changed chan struct{}
}

// run watches until ctx is cancelled. report is called from one goroutine at a time.
func (w *kubeWatch[T]) run(ctx context.Context, report func(map[string]T)) {
	w.items, w.listed, w.changed = map[string]T{}, map[string]bool{}, make(chan struct{}, 1)
	namespaces := w.namespaces
	if len(namespaces) == 0 {
		namespaces = []string{""}
	}
	var wg sync.WaitGroup
	for _, ns := range namespaces {
		wg.Go(func() { w.loop(ctx, ns) })
	}
	defer wg.Wait()

	// Report only after every namespace was listed once, so a restart never briefly drops routes; then report
	// changes after they settle, so a burst of events (e.g. a namespace being deleted) becomes one update.
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.changed:
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(settleDelay):
		}
		w.mu.Lock()
		ready := len(w.listed) == len(namespaces)
		items := maps.Clone(w.items)
		w.mu.Unlock()
		if ready {
			report(items)
		}
	}
}

func (w *kubeWatch[T]) notify() {
	select {
	case w.changed <- struct{}{}:
	default:
	}
}

// loop lists and watches one namespace until ctx is cancelled.
func (w *kubeWatch[T]) loop(ctx context.Context, ns string) {
	for ctx.Err() == nil {
		rv, err := w.list(ctx, ns)
		if err == nil {
			err = w.watch(ctx, ns, rv)
			if errors.Is(err, errWatchExpired) || err == nil {
				continue // list again: the resourceVersion is too old, or the watch timed out normally
			}
		}
		if ctx.Err() != nil {
			return
		}
		w.log.Error("watching failed, retrying", "path", w.path(ns), "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(retryDelay):
		}
	}
}

// list replaces the namespace's objects and returns the resourceVersion to watch from.
func (w *kubeWatch[T]) list(ctx context.Context, ns string) (string, error) {
	found := map[string]T{}
	cont, rv := "", ""
	for {
		q := w.selectors(url.Values{"limit": {"500"}})
		if cont != "" {
			q.Set("continue", cont)
		}
		var page struct {
			Metadata struct {
				ResourceVersion string `json:"resourceVersion"`
				Continue        string `json:"continue"`
			} `json:"metadata"`
			Items []json.RawMessage `json:"items"`
		}
		lctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := w.client.get(lctx, w.path(ns), q, func(body io.Reader) error { return json.NewDecoder(body).Decode(&page) })
		cancel()
		if err != nil {
			return "", err
		}
		for _, raw := range page.Items {
			id, v, keep, err := w.convert(raw)
			if err != nil {
				return "", err
			}
			if keep {
				found[id] = v
			}
		}
		rv, cont = page.Metadata.ResourceVersion, page.Metadata.Continue
		if cont == "" {
			break
		}
	}

	w.mu.Lock()
	for id := range w.items {
		if ns == "" || strings.HasPrefix(id, ns+"/") {
			delete(w.items, id)
		}
	}
	maps.Copy(w.items, found)
	w.listed[ns] = true
	w.mu.Unlock()
	w.notify()
	return rv, nil
}

// watch applies events from rv on until the watch ends.
func (w *kubeWatch[T]) watch(ctx context.Context, ns, rv string) error {
	q := w.selectors(url.Values{
		"watch":               {"1"},
		"resourceVersion":     {rv},
		"allowWatchBookmarks": {"true"},
		"timeoutSeconds":      {fmt.Sprint(int(watchTimeout.Seconds()))},
	})
	return w.client.get(ctx, w.path(ns), q, func(body io.Reader) error {
		dec := json.NewDecoder(body)
		for {
			var ev struct {
				Type   string          `json:"type"`
				Object json.RawMessage `json:"object"`
			}
			if err := dec.Decode(&ev); err != nil {
				if errors.Is(err, io.EOF) {
					return nil // the server closed the watch after timeoutSeconds
				}
				return err
			}
			switch ev.Type {
			case "ADDED", "MODIFIED", "DELETED":
				id, v, keep, err := w.convert(ev.Object)
				if err != nil {
					return err
				}
				w.mu.Lock()
				_, had := w.items[id]
				if keep && ev.Type != "DELETED" {
					w.items[id] = v
				} else {
					delete(w.items, id)
				}
				w.mu.Unlock()
				// Objects that don't matter cause no update, unless they just stopped mattering.
				if keep || had {
					w.notify()
				}
			case "BOOKMARK":
				// Only moves the resourceVersion on; a new watch starts from a fresh list anyway.
			case "ERROR":
				var st struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				}
				_ = json.Unmarshal(ev.Object, &st)
				if st.Code == http.StatusGone {
					return errWatchExpired
				}
				return fmt.Errorf("watch error %d: %s", st.Code, st.Message)
			}
		}
	})
}

func (w *kubeWatch[T]) selectors(q url.Values) url.Values {
	if w.labelSelector != "" {
		q.Set("labelSelector", w.labelSelector)
	}
	if w.fieldSelector != "" {
		q.Set("fieldSelector", w.fieldSelector)
	}
	return q
}

// objectMeta has the metadata fields the providers use.
type objectMeta struct {
	Name              string            `json:"name"`
	Namespace         string            `json:"namespace"`
	CreationTimestamp time.Time         `json:"creationTimestamp"`
	Annotations       map[string]string `json:"annotations"`
}

func (m objectMeta) id() string { return m.Namespace + "/" + m.Name }

// namespacedPath returns the API path of a resource: base + "/<plural>" for all namespaces, or
// base + "/namespaces/<ns>/<plural>".
func namespacedPath(base, plural string) func(string) string {
	return func(ns string) string {
		if ns == "" {
			return base + "/" + plural
		}
		return base + "/namespaces/" + url.PathEscape(ns) + "/" + plural
	}
}
