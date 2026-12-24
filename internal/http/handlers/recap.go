package handlers

import (
	"net/http"
	"strconv"
	"time"

	"github.com/bengobox/maskani-api/internal/http/httpx"
	"github.com/bengobox/maskani-api/internal/modules/reports"
)

// recapScope is the caller's property scope for the Year in Review, narrowed by property_id.
func recapScope(w http.ResponseWriter, r *http.Request) (reports.Scope, bool) {
	f, ok := scopeFilter(w, r)
	if !ok {
		return reports.Scope{}, false
	}
	return reports.Scope{PropertyID: f.PropertyID, IDs: f.Scope, All: f.AllProperties}, true
}

// GetRecap is GET /recap?year=&property_id=: the estate's Year in Review in the shared recap
// shape (collected, collection rate, best month, requests resolved, sales, occupancy, growth),
// or null when that year is not open yet. The figures are the dashboard's Insights over the
// recap's twelve months.
func (h *H) GetRecap(w http.ResponseWriter, r *http.Request) {
	sc, ok := recapScope(w, r)
	if !ok {
		return
	}
	tenantID := access(r).TenantID
	year := 0
	if raw := r.URL.Query().Get("year"); raw != "" {
		y, err := strconv.Atoi(raw)
		if err != nil || y < 2000 || y > 9999 {
			httpx.Fail(w, httpx.Invalid("invalid year"))
			return
		}
		year = y
	} else {
		st, _ := h.Recap.Settings(r.Context(), tenantID)
		if y, ok := st.LauncherYear(time.Now()); ok {
			year = y
		} else {
			year = st.CurrentYear(time.Now())
		}
	}
	out, err := h.Recap.Business(r.Context(), tenantID, sc, year)
	if err != nil {
		httpx.Fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

// GetRecapLauncher is GET /recap/launcher: the recap the dashboard banner promotes now, or null
// outside the season.
func (h *H) GetRecapLauncher(w http.ResponseWriter, r *http.Request) {
	sc, ok := recapScope(w, r)
	if !ok {
		return
	}
	out, err := h.Recap.Launcher(r.Context(), access(r).TenantID, sc)
	if err != nil {
		httpx.Fail(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

// RefreshRecap is POST /recap/refresh: drops the dashboard's cached figures so the next read is
// fresh (202). Insights caches for a minute only, so there is no cooldown here.
func (h *H) RefreshRecap(w http.ResponseWriter, r *http.Request) {
	h.Recap.Refresh(access(r).TenantID)
	httpx.JSON(w, http.StatusAccepted, map[string]string{"status": "computing"})
}
