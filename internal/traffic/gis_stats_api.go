package traffic

// gis_stats_api.go — read-only API for www/thong-ke.html (see gis_stats.go
// for the aggregation itself). The handler only checks "is there an
// authenticated user at all" — the real restriction (must hold
// auth.TabThongKe, or be admin) already ran in internal/auth/middleware.go's
// tabExtraPaths before the request reaches here, same "a page's own tab
// must gate its own API" precedent tti_suggest_api.go already follows.

import (
	"net/http"
	"strconv"

	"github.com/AlexxIT/go2rtc/internal/auth"
)

func registerGisStatsHandlers() {
	http.HandleFunc("/api/thong-ke/gis-stats", handleThongKeGisStats)
	http.HandleFunc("/api/thong-ke/gis-area-timeline", handleThongKeGisAreaTimeline)
	http.HandleFunc("/api/thong-ke/gis-outside-hotspots", handleThongKeGisOutsideHotspots)
}

// handleThongKeGisStats  GET /api/thong-ke/gis-stats
//
//	?layerId=&from=RFC3339&to=RFC3339&minTti=
//
// from/to are mandatory (computeGisStats/validateHistoryRange reject a
// missing or overly wide range), same as /api/tti-suggest/hotspots. layerId
// must name an existing internal/gis Layer; minTti is optional (falls back
// to defaultHotspotMinTTI).
func handleThongKeGisStats(w http.ResponseWriter, r *http.Request) {
	if _, ok := auth.UserFromContext(r.Context()); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	from, to, err := parseHistoryRangeParams(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	q := r.URL.Query()
	layerID := q.Get("layerId")
	if layerID == "" {
		http.Error(w, "layerId is required", http.StatusBadRequest)
		return
	}
	minTTI, _ := strconv.ParseFloat(q.Get("minTti"), 64)

	report, err := computeGisStats(layerID, from, to, minTTI)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, report)
}

// handleThongKeGisAreaTimeline  GET /api/thong-ke/gis-area-timeline
//
//	?layerId=&featureId=&from=RFC3339&to=RFC3339&minTti=
//
// Backs the "chi tiết theo khung giờ" + "chi tiết theo ngày" charts shown
// once a viewer clicks one area in the table or on the map — see
// computeGisAreaTimeline's own doc comment.
func handleThongKeGisAreaTimeline(w http.ResponseWriter, r *http.Request) {
	if _, ok := auth.UserFromContext(r.Context()); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	from, to, err := parseHistoryRangeParams(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	q := r.URL.Query()
	layerID := q.Get("layerId")
	featureID := q.Get("featureId")
	if layerID == "" || featureID == "" {
		http.Error(w, "layerId and featureId are required", http.StatusBadRequest)
		return
	}
	minTTI, _ := strconv.ParseFloat(q.Get("minTti"), 64)

	tl, err := computeGisAreaTimeline(layerID, featureID, from, to, minTTI)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, tl)
}

// handleThongKeGisOutsideHotspots  GET /api/thong-ke/gis-outside-hotspots
//
//	?layerId=&from=RFC3339&to=RFC3339&minTti=&minScans=&minOccurrences=&gridRadiusM=&limit=
//
// Same param names as /api/tti-suggest/hotspots (see handleTtiSuggestHotspots)
// — "tương tự trang Gợi ý tuyến cần theo dõi TTI" — plus layerId, which is
// mandatory here: this is the "điểm nóng ngoài danh sách GIS" list, so it
// always needs to know which GIS layer's own features to exclude from
// consideration (see computeGisOutsideHotspots).
func handleThongKeGisOutsideHotspots(w http.ResponseWriter, r *http.Request) {
	if _, ok := auth.UserFromContext(r.Context()); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	from, to, err := parseHistoryRangeParams(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	q := r.URL.Query()
	layerID := q.Get("layerId")
	if layerID == "" {
		http.Error(w, "layerId is required", http.StatusBadRequest)
		return
	}
	minTTI, _ := strconv.ParseFloat(q.Get("minTti"), 64)
	minScans, _ := strconv.Atoi(q.Get("minScans"))
	minCongestedCount, _ := strconv.Atoi(q.Get("minOccurrences"))
	gridRadiusM, _ := strconv.ParseFloat(q.Get("gridRadiusM"), 64)
	limit, _ := strconv.Atoi(q.Get("limit"))

	report, err := computeGisOutsideHotspots(layerID, from, to, minTTI, minScans, minCongestedCount, gridRadiusM, limit)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, report)
}
