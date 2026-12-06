package traveltime

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/AlexxIT/go2rtc/internal/auth"
	"github.com/AlexxIT/go2rtc/internal/gis"
)

func registerHandlers() {
	http.HandleFunc("/api/traveltime/config", handleConfig)
	http.HandleFunc("/api/traveltime/appearance", handleAppearance)
	http.HandleFunc("/api/traveltime/routes", handleRoutes)
	http.HandleFunc("/api/traveltime/routes/order", handleRoutesOrder)
	http.HandleFunc("/api/traveltime/route-regions", handleRouteRegions)
	http.HandleFunc("/api/traveltime/status", handleStatus)
	http.HandleFunc("/api/traveltime/scheduler/start", handleSchedulerStart)
	http.HandleFunc("/api/traveltime/scheduler/stop", handleSchedulerStop)
	http.HandleFunc("/api/traveltime/scheduler/run-now", handleSchedulerRunNow)
	http.HandleFunc("/api/traveltime/logs", handleLogs)
	http.HandleFunc("/api/traveltime/logs/dates", handleLogDates)
	http.HandleFunc("/api/traveltime/forecast", handleForecast)
	http.HandleFunc("/api/traveltime/holidays", handleHolidays)
	http.HandleFunc("/api/traveltime/holidays/preview", handleHolidayPreview)
	http.HandleFunc("/api/traveltime/gis-autogen/preview", handleGisAutogenPreview)
	http.HandleFunc("/api/traveltime/gis-autogen/commit", handleGisAutogenCommit)
	registerSegmentCaptureHandlers()
}

func requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	user, ok := auth.UserFromContext(r.Context())
	if !ok || user.Role != auth.RoleAdmin {
		http.Error(w, "admin only", http.StatusForbidden)
		return false
	}
	return true
}

// requireAdminOrTtiSuggest allows admin or a viewer holding
// auth.TabTtiSuggest — used by handleRoutes' GET (list, so
// tti-suggest.html's map can show which routes are already tracked) and
// POST (create a new route from that page's draw tool: "add thêm route
// mới vào module theo dõi TTi ... mà không cần vào phần config của menu
// TTi"), and by handleRouteRegions' GET (populate that same form's
// optional "Khu vực" select). Editing or deleting an EXISTING route
// (handleRoutes' PUT/DELETE) and editing the region list itself
// (handleRouteRegions' PUT) stay requireAdmin-only, unchanged — this tab
// can only add new routes, not touch ones it didn't create nor the
// region vocabulary itself.
func requireAdminOrTtiSuggest(w http.ResponseWriter, r *http.Request) bool {
	user, ok := auth.UserFromContext(r.Context())
	if !ok || !slices.Contains(user.EffectiveTabs(), auth.TabTtiSuggest) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return false
	}
	return true
}

func requireLogin(w http.ResponseWriter, r *http.Request) bool {
	_, ok := auth.UserFromContext(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// ── Config ───────────────────────────────────────────────────────────────────

func handleConfig(w http.ResponseWriter, r *http.Request) {
	if !requireAdmin(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, getConfig())

	case http.MethodPut, http.MethodPost:
		body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		if err != nil {
			http.Error(w, "read error: "+err.Error(), http.StatusBadRequest)
			return
		}
		// Decode onto the CURRENT config, not a zero-value one — a caller
		// that only sends the 3 fields admin.html's basic Config card
		// edits (googleScriptUrl/intervalMin/concurrency) must not wipe
		// Running or Appearance (edited via separate endpoints/cards) back
		// to their zero value. Same "start from current, not from zero"
		// fix internal/auth/api_settings.go's settingsHandler already
		// applies to the exact same class of whole-object-PUT bug.
		newCfg := getConfig()
		if err := json.Unmarshal(body, &newCfg); err != nil {
			http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}
		if newCfg.IntervalMin <= 0 {
			newCfg.IntervalMin = 15
		}
		if newCfg.Concurrency <= 0 {
			newCfg.Concurrency = defaultCollectConcurrency
		}
		if newCfg.AutoWaypointSpacingM <= 0 {
			newCfg.AutoWaypointSpacingM = defaultAutoWaypointSpacingM
		}
		wasRunning := isRunning()

		cfgMu.Lock()
		cfg = newCfg
		cfgMu.Unlock()

		if err := saveConfig(); err != nil {
			http.Error(w, "save failed: "+err.Error(), http.StatusInternalServerError)
			return
		}

		if wasRunning && !newCfg.Running {
			stopScheduler()
		} else if !wasRunning && newCfg.Running {
			startScheduler()
		} else if wasRunning && newCfg.Running {
			// Interval may have changed — restart to apply new interval.
			stopScheduler()
			startScheduler()
		}

		writeJSON(w, getConfig())

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// ── Appearance ───────────────────────────────────────────────────────────────

// GET  /api/traveltime/appearance — any logged-in user (reads shared config)
// PUT  /api/traveltime/appearance — admin only (saves to traveltime.json)
func handleAppearance(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if !requireLogin(w, r) {
			return
		}
		cfgMu.RLock()
		a := cfg.Appearance
		cfgMu.RUnlock()
		writeJSON(w, a)

	case http.MethodPut, http.MethodPost:
		if !requireAdmin(w, r) {
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		if err != nil {
			http.Error(w, "read error: "+err.Error(), http.StatusBadRequest)
			return
		}
		var a TTIAppearance
		if err := json.Unmarshal(body, &a); err != nil {
			http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}
		if len(a.Tiers) == 0 {
			http.Error(w, "at least one tier required", http.StatusBadRequest)
			return
		}
		cfgMu.Lock()
		cfg.Appearance = a
		cfgMu.Unlock()
		if err := saveConfig(); err != nil {
			http.Error(w, "save failed: "+err.Error(), http.StatusInternalServerError)
			return
		}
		cfgMu.RLock()
		out := cfg.Appearance
		cfgMu.RUnlock()
		writeJSON(w, out)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// ── Routes ───────────────────────────────────────────────────────────────────

// validateRouteTags rejects a Region/RoadType that isn't "" and isn't
// currently in ListRegions()/RoadTypes — e.g. a client sending a region
// name that was since removed from the list, or a typo'd road type.
func validateRouteTags(rt *Route) error {
	if !IsValidRegion(rt.Region) {
		return fmt.Errorf("unknown region: %q", rt.Region)
	}
	if !IsValidRoadType(rt.RoadType) {
		return fmt.Errorf("unknown road type: %q", rt.RoadType)
	}
	return nil
}

// validateRouteLink checks the GIS-link fields: a known Source/Direction,
// and GisLayerID+GisFeatureID set together, naming a feature that really
// exists in that layer. prev (the stored route, on PUT) skips the
// existence check when the link is unchanged — otherwise a route whose
// GIS feature was deleted later could never be renamed/edited again.
func validateRouteLink(rt, prev *Route) error {
	if rt.Source != "" && rt.Source != RouteSourceGisAuto {
		return fmt.Errorf("unknown source: %q", rt.Source)
	}
	if rt.Direction != "" && rt.Direction != RouteDirForward && rt.Direction != RouteDirReverse {
		return fmt.Errorf("unknown direction: %q", rt.Direction)
	}
	if (rt.GisLayerID == "") != (rt.GisFeatureID == "") {
		return fmt.Errorf("gisLayerId and gisFeatureId must be set together")
	}
	unchanged := prev != nil && prev.GisFeatureID == rt.GisFeatureID && prev.GisLayerID == rt.GisLayerID
	if rt.GisFeatureID != "" && !unchanged {
		f, ok := gis.GetFeature(rt.GisFeatureID)
		if !ok || f.LayerID != rt.GisLayerID {
			return fmt.Errorf("gis feature %q not found in layer %q", rt.GisFeatureID, rt.GisLayerID)
		}
	}
	return nil
}

func handleRoutes(w http.ResponseWriter, r *http.Request) {
	// GET/POST: admin or a TabTtiSuggest holder (that page's own "draw a
	// route" tool). PUT/DELETE touch an EXISTING route and stay
	// admin-only — checked per-branch below, not with one gate up front,
	// precisely so TabTtiSuggest only ever reaches GET/POST here.
	switch r.Method {
	case http.MethodGet:
		if !requireAdminOrTtiSuggest(w, r) {
			return
		}
		list := listRoutes()
		if list == nil {
			list = []*Route{}
		}
		writeJSON(w, list)

	case http.MethodPost:
		if !requireAdminOrTtiSuggest(w, r) {
			return
		}
		var rt Route
		if err := json.NewDecoder(r.Body).Decode(&rt); err != nil {
			http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}
		if rt.Name == "" || rt.Origin == "" || rt.Destination == "" {
			http.Error(w, "name, origin and destination are required", http.StatusBadRequest)
			return
		}
		if err := validateRouteTags(&rt); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := validateRouteLink(&rt, nil); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		created, err := createRoute(&rt)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(created)

	case http.MethodPut:
		if !requireAdmin(w, r) {
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 256<<10))
		if err != nil {
			http.Error(w, "read error: "+err.Error(), http.StatusBadRequest)
			return
		}
		var rt Route
		if err := json.Unmarshal(body, &rt); err != nil {
			http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}
		if rt.ID == "" {
			http.Error(w, "id required", http.StatusBadRequest)
			return
		}
		if rt.Name == "" || rt.Origin == "" || rt.Destination == "" {
			http.Error(w, "name, origin and destination are required", http.StatusBadRequest)
			return
		}
		existing, ok := getRoute(rt.ID)
		if !ok {
			http.Error(w, fmt.Sprintf("route %q not found", rt.ID), http.StatusNotFound)
			return
		}
		mergeRouteLink(&rt, existing, routeLinkKeysPresent(body))
		if err := validateRouteTags(&rt); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := validateRouteLink(&rt, existing); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := updateRoute(&rt); err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)

	case http.MethodDelete:
		if !requireAdmin(w, r) {
			return
		}
		id := r.URL.Query().Get("id")
		if id == "" {
			http.Error(w, "id required", http.StatusBadRequest)
			return
		}
		if err := deleteRoute(id); err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// PUT /api/traveltime/routes/order — reorder routes in persistent storage.
func handleRoutesOrder(w http.ResponseWriter, r *http.Request) {
	if !requireAdmin(w, r) {
		return
	}
	if r.Method != http.MethodPut && r.Method != http.MethodPatch {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var ids []string
	if err := json.NewDecoder(r.Body).Decode(&ids); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := reorderRoutes(ids); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// GET/PUT /api/traveltime/route-regions — the admin-managed "khu vực" list
// routes can be tagged with (see regions.go). GET returns the current
// list; PUT replaces it wholesale (same convention as most of this
// codebase's other small admin lists — the client sends the full edited
// array, not individual add/remove calls).
func handleRouteRegions(w http.ResponseWriter, r *http.Request) {
	// GET: admin or TabTtiSuggest (populates that page's optional "Khu
	// vực" select). PUT edits the shared vocabulary itself and stays
	// admin-only.
	switch r.Method {
	case http.MethodGet:
		if !requireAdminOrTtiSuggest(w, r) {
			return
		}
		writeJSON(w, ListRegions())

	case http.MethodPut:
		if !requireAdmin(w, r) {
			return
		}
		var names []string
		if err := json.NewDecoder(r.Body).Decode(&names); err != nil {
			http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := SetRegions(names); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, ListRegions())

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// ── Scheduler ────────────────────────────────────────────────────────────────

func handleStatus(w http.ResponseWriter, r *http.Request) {
	if !requireAdmin(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, getSchedulerStatus())
}

func handleSchedulerStart(w http.ResponseWriter, r *http.Request) {
	if !requireAdmin(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		IntervalMin int `json:"intervalMin"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.IntervalMin > 0 {
		cfgMu.Lock()
		cfg.IntervalMin = body.IntervalMin
		cfgMu.Unlock()
	}
	cfgMu.Lock()
	cfg.Running = true
	cfgMu.Unlock()
	_ = saveConfig()

	if isRunning() {
		stopScheduler()
	}
	startScheduler()
	writeJSON(w, getSchedulerStatus())
}

func handleSchedulerStop(w http.ResponseWriter, r *http.Request) {
	if !requireAdmin(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	cfgMu.Lock()
	cfg.Running = false
	cfgMu.Unlock()
	_ = saveConfig()
	stopScheduler()
	writeJSON(w, getSchedulerStatus())
}

func handleSchedulerRunNow(w http.ResponseWriter, r *http.Request) {
	if !requireAdmin(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	RunNow()
	writeJSON(w, map[string]string{"message": "Đang thu thập..."})
}

// ── Logs ─────────────────────────────────────────────────────────────────────

func handleLogs(w http.ResponseWriter, r *http.Request) {
	if !requireAdmin(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	date := r.URL.Query().Get("date")
	limit := 500
	if ls := r.URL.Query().Get("limit"); ls != "" {
		if v, err := strconv.Atoi(ls); err == nil && v > 0 {
			limit = v
		}
	}
	entries, err := getLogs(date, limit)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, entries)
}

func handleLogDates(w http.ResponseWriter, r *http.Request) {
	if !requireAdmin(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	dates, err := listLogDates()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, dates)
}

// ── Holidays ─────────────────────────────────────────────────────────────────

// GET    /api/traveltime/holidays?year=2026   → list entries (year=0 = all)
// POST   /api/traveltime/holidays             → create/update (body: HolidayEntry JSON)
// DELETE /api/traveltime/holidays?id=xxx      → delete entry
func handleHolidays(w http.ResponseWriter, r *http.Request) {
	if !requireAdmin(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		year := 0
		if ys := r.URL.Query().Get("year"); ys != "" {
			if v, err := strconv.Atoi(ys); err == nil {
				year = v
			}
		}
		writeJSON(w, listHolidayEntries(year))

	case http.MethodPost:
		body, err := io.ReadAll(io.LimitReader(r.Body, 16<<10))
		if err != nil {
			http.Error(w, "read error: "+err.Error(), http.StatusBadRequest)
			return
		}
		var e HolidayEntry
		if err := json.Unmarshal(body, &e); err != nil {
			http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := upsertHolidayEntry(&e); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, e)

	case http.MethodDelete:
		id := r.URL.Query().Get("id")
		if id == "" {
			http.Error(w, "id required", http.StatusBadRequest)
			return
		}
		if err := deleteHolidayEntry(id); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// GET /api/traveltime/holidays/preview?date=2026-04-07
// Returns how the system classifies a given date (custom + hardcoded merged).
func handleHolidayPreview(w http.ResponseWriter, r *http.Request) {
	if !requireAdmin(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ds := r.URL.Query().Get("date")
	var d time.Time
	if ds == "" {
		d = time.Now().In(loc())
	} else {
		var err error
		d, err = time.ParseInLocation("2006-01-02", ds, loc())
		if err != nil {
			http.Error(w, "invalid date (expected YYYY-MM-DD)", http.StatusBadRequest)
			return
		}
	}
	kind, label := HolidayKind(d)
	kindStr := "none"
	switch kind {
	case hkTet:
		kindStr = "tet"
	case hkNational:
		kindStr = "national"
	case hkSchoolBreak:
		kindStr = "school_break"
	case hkPreHoliday:
		kindStr = "pre_holiday"
	}
	writeJSON(w, map[string]string{
		"date":  d.Format("2006-01-02"),
		"kind":  kindStr,
		"label": label,
	})
}
