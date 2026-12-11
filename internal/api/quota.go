package api

import (
	"net/http"
)

// GetAudiobookdbQuota handles POST /api/settings/audiobookdb/quota: a
// read-only, on-demand check of the active AudiobookDB key's daily quota.
//
// It asks the ACTIVE client (the saved/environment key, exactly what the
// catalog proxy sends) for its quota via the upstream control-plane
// endpoint. That endpoint is the single source of truth — the passive
// catalog-request status is left untouched, and no other upstream request
// is made as a fallback. With no active key the response is no_key and no
// upstream request is sent at all.
//
// The response carries only the quota reading (or its state); the key, its
// digest, and any upstream raw body stay server-side. The lookup is
// bounded by the client's quota deadline, so a hung upstream cannot pin
// the settings request.
func (h *Handler) GetAudiobookdbQuota(w http.ResponseWriter, r *http.Request) {
	client := h.getAudiobookDB()
	quota := client.GetQuota(r.Context())

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, quota)
}
