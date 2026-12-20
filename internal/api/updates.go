package api

import (
	"net/http"
	"strings"

	"github.com/bragibooks/bragibooks/internal/updates"
	"github.com/bragibooks/bragibooks/internal/version"
)

// currentVersion returns the stamped build version in comparable form
// (a leading "v" stripped, matching the Dockerfile's tag normalization).
func currentVersion() string {
	return strings.TrimPrefix(version.Version, "v")
}

// GetUpdates handles GET /api/updates. It reports the update-check state:
// whether checks are enabled, the running version, and — when a check has
// succeeded — the newest release and whether the running build is older.
// A failed or never-run check reports check_status pending/failed and NO
// release data, so the UI can never claim "up to date" from a failure.
func (h *Handler) GetUpdates(w http.ResponseWriter, r *http.Request) {
	if h.svc.Updates == nil {
		writeJSON(w, http.StatusOK, updates.Status{CheckStatus: updates.StatusPending})
		return
	}
	cfg := h.svc.Config.Config()
	st := h.svc.Updates.Status(
		currentVersion(),
		cfg.Server.UpdateCheckEnabled,
		h.svc.Config.UpdateCheckEnvManaged(),
	)
	writeJSON(w, http.StatusOK, st)
}

// CheckUpdatesNow handles POST /api/updates/check. It forces a fresh
// GitHub check (bypassing the 12h interval, honoring the 60s manual
// cooldown) and returns the resulting state. When update checks are
// disabled, no outbound request is made: the Settings promise is that
// turning them off makes zero outbound calls, so the manual check
// reports the disabled state instead of fetching.
func (h *Handler) CheckUpdatesNow(w http.ResponseWriter, r *http.Request) {
	if h.svc.Updates == nil {
		writeError(w, http.StatusServiceUnavailable, "update checks are not available")
		return
	}
	cfg := h.svc.Config.Config()
	enabled := cfg.Server.UpdateCheckEnabled
	envManaged := h.svc.Config.UpdateCheckEnvManaged()
	if !enabled {
		writeJSON(w, http.StatusOK, h.svc.Updates.Status(currentVersion(), false, envManaged))
		return
	}
	st := h.svc.Updates.CheckNow(currentVersion())
	st.EnvManaged = h.svc.Config.UpdateCheckEnvManaged()
	writeJSON(w, http.StatusOK, st)
}
