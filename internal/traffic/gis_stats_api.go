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
	http.HandleFunc("/api/thong-ke/gis-routing-stats", handleThongKeGisRoutingStats)
	http.HandleFunc("/api/thong-ke/gis-routing-timeline", handleThongKeGisRoutingTimeline)
	http.HandleFunc("/api/traffic/gis-crossing-roads", handleGisCrossingRoads)
	http.HandleFunc("/api/thong-ke/gis-routing-legs", handleThongKeGisRoutingLegs)
	http.HandleFunc("/api/thong-ke/gis-routing-leg-matrix", handleThongKeGisRoutingLegMatrix)
	http.HandleFunc("/api/thong-ke/gis-flow-links", handleThongKeGisFlowLinks)
	http.HandleFunc("/api/thong-ke/gis-outside-timeline", handleThongKeGisOutsideTimeline)
	http.HandleFunc("/api/thong-ke/gis-flow-link-timeline", handleThongKeGisFlowLinkTimeline)
	http.HandleFunc("/api/thong-ke/export", handleThongKeExport)
}

// handleThongKeGisFlowLinkTimeline  GET /api/thong-ke/gis-flow-link-timeline
//
//	?region=&description=(named road)&firstLat=&firstLng=(unnamed road)&from=&to=&minTti=
//
// Time-of-day + per-day charts for one Flow road drawn on the map (a link
// of /api/thong-ke/gis-flow-links), whole road, GIS-covered or not.
func handleThongKeGisFlowLinkTimeline(w http.ResponseWriter, r *http.Request) {
	if !thongKeGet(w, r) {
		return
	}
	from, to, err := parseHistoryRangeParams(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	minTTI, _ := strconv.ParseFloat(q.Get("minTti"), 64)
	firstLat, _ := strconv.ParseFloat(q.Get("firstLat"), 64)
	firstLng, _ := strconv.ParseFloat(q.Get("firstLng"), 64)
	tl, err := computeFlowLinkTimeline(q.Get("region"), q.Get("description"), firstLat, firstLng, from, to, minTTI)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, tl)
}

// handleThongKeGisOutsideTimeline  GET /api/thong-ke/gis-outside-timeline
//
//	?layerId=&region=&key=&gridRadiusM=&from=&to=&minTti=
//
// Time-of-day + per-day charts for one group of the outside-GIS hotspot
// list (region/key/gridRadiusM as that list returned/used them).
func handleThongKeGisOutsideTimeline(w http.ResponseWriter, r *http.Request) {
	if !thongKeGet(w, r) {
		return
	}
	from, to, err := parseHistoryRangeParams(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	if q.Get("layerId") == "" || q.Get("key") == "" {
		http.Error(w, "layerId and key are required", http.StatusBadRequest)
		return
	}
	minTTI, _ := strconv.ParseFloat(q.Get("minTti"), 64)
	gridRadiusM, _ := strconv.ParseFloat(q.Get("gridRadiusM"), 64)
	tl, err := computeGisOutsideTimeline(q.Get("layerId"), q.Get("region"), q.Get("key"), from, to, minTTI, gridRadiusM)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, tl)
}

// handleThongKeGisFlowLinks  GET /api/thong-ke/gis-flow-links
//
//	?layerId=&from=&to=&minTti=
//
// The real Flow link geometry of every link touching the layer's zones,
// cut into inside-a-zone / outside-every-zone pieces — see
// computeGisFlowLinks.
func handleThongKeGisFlowLinks(w http.ResponseWriter, r *http.Request) {
	if !thongKeGet(w, r) {
		return
	}
	from, to, err := parseHistoryRangeParams(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	if q.Get("layerId") == "" {
		http.Error(w, "layerId is required", http.StatusBadRequest)
		return
	}
	minTTI, _ := strconv.ParseFloat(q.Get("minTti"), 64)
	report, err := computeGisFlowLinks(q.Get("layerId"), from, to, minTTI)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, report)
}

// handleThongKeGisRoutingLegs  GET /api/thong-ke/gis-routing-legs
//
//	?layerId=&featureId=(optional; omitted = whole layer, for the map)&from=&to=&minTti=
func handleThongKeGisRoutingLegs(w http.ResponseWriter, r *http.Request) {
	if !thongKeGet(w, r) {
		return
	}
	from, to, err := parseHistoryRangeParams(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	if q.Get("layerId") == "" {
		http.Error(w, "layerId is required", http.StatusBadRequest)
		return
	}
	minTTI, _ := strconv.ParseFloat(q.Get("minTti"), 64)
	legs, err := computeGisRoutingLegs(q.Get("layerId"), q.Get("featureId"), from, to, minTTI)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if legs == nil {
		legs = []*GisLegStat{}
	}
	writeJSON(w, map[string]any{"legs": legs})
}

// handleThongKeGisRoutingLegMatrix  GET /api/thong-ke/gis-routing-leg-matrix
//
//	?layerId=&featureId=&from=&to=&minTti=
func handleThongKeGisRoutingLegMatrix(w http.ResponseWriter, r *http.Request) {
	if !thongKeGet(w, r) {
		return
	}
	from, to, err := parseHistoryRangeParams(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	if q.Get("layerId") == "" || q.Get("featureId") == "" {
		http.Error(w, "layerId and featureId are required", http.StatusBadRequest)
		return
	}
	minTTI, _ := strconv.ParseFloat(q.Get("minTti"), 64)
	m, err := computeGisRoutingLegMatrix(q.Get("layerId"), q.Get("featureId"), from, to, minTTI)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if m.Legs == nil {
		m.Legs = []GisLegMatrixRow{}
	}
	writeJSON(w, m)
}

// handleThongKeGisRoutingStats  GET /api/thong-ke/gis-routing-stats
//
//	?layerId=&from=RFC3339&to=RFC3339&minTti=
//
// Zone TTI/LOS from Routing travel times — see computeGisRoutingStats.
func handleThongKeGisRoutingStats(w http.ResponseWriter, r *http.Request) {
	if !thongKeGet(w, r) {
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
	report, err := computeGisRoutingStats(layerID, from, to, minTTI)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, report)
}

// handleThongKeGisRoutingTimeline  GET /api/thong-ke/gis-routing-timeline
//
//	?layerId=&featureId=&routeId=(optional)&legIndex=(optional, needs routeId)&from=RFC3339&to=RFC3339&minTti=
func handleThongKeGisRoutingTimeline(w http.ResponseWriter, r *http.Request) {
	if !thongKeGet(w, r) {
		return
	}
	from, to, err := parseHistoryRangeParams(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	layerID, featureID := q.Get("layerId"), q.Get("featureId")
	if layerID == "" || featureID == "" {
		http.Error(w, "layerId and featureId are required", http.StatusBadRequest)
		return
	}
	minTTI, _ := strconv.ParseFloat(q.Get("minTti"), 64)
	legIndex := -1
	if v := q.Get("legIndex"); v != "" {
		if legIndex, err = strconv.Atoi(v); err != nil || legIndex < 0 {
			http.Error(w, "invalid legIndex", http.StatusBadRequest)
			return
		}
	}
	tl, err := computeGisRoutingTimeline(layerID, featureID, q.Get("routeId"), legIndex, from, to, minTTI)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, tl)
}

// thongKeGet is the shared "authenticated GET" gate for this page's
// endpoints — TabThongKe itself is enforced by internal/auth's
// tabExtraPaths before the request gets here.
func thongKeGet(w http.ResponseWriter, r *http.Request) bool {
	if _, ok := auth.UserFromContext(r.Context()); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return false
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	return true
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
	limit := parseHotspotLimit(q.Get("limit"))

	report, err := computeGisOutsideHotspots(layerID, from, to, minTTI, minScans, minCongestedCount, gridRadiusM, limit, q.Get("segments") == "1")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, report)
}
