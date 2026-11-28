package api

import (
	"errors"
	"net/http"

	"github.com/kobblestoneio/obsidian/internal/webhooks"
)

// WebhookList is the body of GET and PUT /api/v1/webhooks.
type WebhookList struct {
	Webhooks []webhooks.Webhook `json:"webhooks"`
}

// registerWebhooks adds /api/v1/webhooks. Changes go to store (the api provider's webhooks), reads show merged.
func registerWebhooks(mux *http.ServeMux, store, merged *webhooks.Store, sources Sources) {
	mux.HandleFunc("GET /api/v1/webhooks", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, WebhookList{Webhooks: merged.List()})
	})

	mux.HandleFunc("PUT /api/v1/webhooks", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Webhooks []webhooks.Webhook `json:"webhooks"`
		}
		if err := readJSON(w, r, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON: "+err.Error())
			return
		}
		if req.Webhooks == nil {
			writeError(w, http.StatusBadRequest, "invalid_request", `missing "webhooks"; send "webhooks": [] to remove all webhooks`)
			return
		}
		list, err := store.ReplaceAll(req.Webhooks)
		if err != nil {
			writeWebhookError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, WebhookList{Webhooks: list})
	})

	mux.HandleFunc("GET /api/v1/webhooks/{id}", func(w http.ResponseWriter, r *http.Request) {
		hook, ok := merged.Get(r.PathValue("id"))
		if !ok {
			writeError(w, http.StatusNotFound, "not_found", "no webhook "+r.PathValue("id"))
			return
		}
		writeJSON(w, http.StatusOK, hook)
	})

	mux.HandleFunc("PUT /api/v1/webhooks/{id}", func(w http.ResponseWriter, r *http.Request) {
		var hook webhooks.Webhook
		if err := readJSON(w, r, &hook); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON: "+err.Error())
			return
		}
		id := r.PathValue("id")
		if hook.ID != "" && hook.ID != id {
			writeError(w, http.StatusBadRequest, "id_mismatch", "id in the body differs from the path; it can be left out")
			return
		}
		hook.ID = id
		stored, created, err := store.Set(hook)
		if err != nil {
			writeWebhookError(w, err)
			return
		}
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		writeJSON(w, status, stored)
	})

	mux.HandleFunc("DELETE /api/v1/webhooks/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !store.Delete(id) {
			if _, ok := merged.Get(id); ok {
				source := ""
				if sources != nil {
					source, _ = sources.WebhookSource(id)
				}
				managedElsewhere(w, "webhook "+id, source)
				return
			}
			writeError(w, http.StatusNotFound, "not_found", "no webhook "+id)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func writeWebhookError(w http.ResponseWriter, err error) {
	if errors.Is(err, webhooks.ErrInvalid) {
		writeError(w, http.StatusBadRequest, "invalid_webhook", err.Error())
		return
	}
	writeError(w, http.StatusInternalServerError, "internal", err.Error())
}
