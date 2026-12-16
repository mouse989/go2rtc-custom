package traffic

// flowcapture_page_api.go — read-only API for www/flowcapture.html (the map
// view of Flow Capture research data). Separate from
// /api/traffic/flow-capture/* (admin-only, the Traffic Monitor tool's own
// embedded viewer in www/traffic.html) because this page is gated by its
// own grantable tab (auth.TabFlowCapture), not an admin-only role check —
// same "a page's own tab must gate its own API, not borrow a stricter
// gate from another page" principle internal/trafficinsight's API already
// follows. Both surfaces read the same underlying flow_capture_db.go
// functions; only the HTTP gate differs.

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/AlexxIT/go2rtc/internal/auth"
	"github.com/AlexxIT/go2rtc/internal/trafficmetrics"
	"github.com/AlexxIT/go2rtc/internal/traveltime"
)

func registerFlowCapturePageHandlers() {
	http.HandleFunc("/api/flowcapture/scans", handleFlowCapturePageScans)
	http.HandleFunc("/api/flowcapture/geometry", handleFlowCapturePageGeometry)
	http.HandleFunc("/api/flowcapture/latest", handleFlowCapturePageLatest)
	http.HandleFunc("/api/flowcapture/at", handleFlowCapturePageAt)
	http.HandleFunc("/api/flowcapture/roads", handleFlowCapturePageRoads)
	http.HandleFunc("/api/flowcapture/hourly-stats", handleFlowCapturePageHourlyStats)
	http.HandleFunc("/api/flowcapture/road-geometries", handleFlowCapturePageRoadGeometries)
	http.HandleFunc("/api/flowcapture/routes", handleFlowCapturePageRoutes)
}

// requireFlowCaptureViewer only checks the caller is authenticated — the
// real restriction (must hold TabFlowCapture, or be admin) already ran in
// internal/auth/middleware.go's tabExtraPaths[TabFlowCapture] before the
// request reaches here, same convention trafficinsight/api.go documents.
func requireFlowCaptureViewer(w http.ResponseWriter, r *http.Request) bool {
	_, ok := auth.UserFromContext(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return false
	}
	return true
}

// handleFlowCapturePageScans  GET /api/flowcapture/scans?limit=N
// Lists the most recent captured scans, newest first — same data
// handleFlowCaptureScans (admin-only) returns, under this page's own gate.
func handleFlowCapturePageScans(w http.ResponseWriter, r *http.Request) {
	if !requireFlowCaptureViewer(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	scans, err := listFlowScans(limit)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, scans)
}

// flowGeometrySubSegment/Link/Result mirror flowSubSegment/flowLink/
// flowResult (flow_capture_parse.go) with speeds pre-converted to km/h —
// the unit the map/legend actually renders in — so the frontend never has
// to know about the raw m/s fields. TTI/LOS/Anomaly are computed fresh
// here from this same reading's own speed/freeFlow/JF (internal/
// trafficmetrics) — independent of (but with the exact same formula as)
// the tti_raw/los_label/anomaly_flag columns flow_capture_db.go's
// recordFlowScan persists for SQL-based reporting: this endpoint always
// re-parses raw_json rather than reading those stored columns back, so it
// recomputes rather than reads them.
type flowGeometrySubSegment struct {
	LengthM        float64 `json:"lengthM"`
	SpeedKmh       float64 `json:"speedKmh"`
	FreeFlowKmh    float64 `json:"freeFlowKmh"`
	JamFactor      float64 `json:"jamFactor"`
	HasJamTendency bool    `json:"hasJamTendency"`
	JamTendency    float64 `json:"jamTendency,omitempty"`
	Confidence     float64 `json:"confidence"`
	Traversability string  `json:"traversability"`
	TTIFused       float64 `json:"ttiFused"`
	LOSLabel       string  `json:"losLabel"`
	LOSColor       string  `json:"losColor"`
	Anomaly        bool    `json:"anomaly"`
}

type flowGeometryLink struct {
	Points          [][2]float64 `json:"points"` // [lat,lng]
	LengthM         float64      `json:"lengthM"`
	FunctionalClass int          `json:"functionalClass"`
}

type flowGeometryResult struct {
	// RegionName is the scan region this result came from — together with
	// Description it is the same (region, road) identity /api/flowcapture/roads
	// lists, so the page can map a clicked road back to that road.
	RegionName     string                   `json:"regionName,omitempty"`
	Description    string                   `json:"description"`
	LengthM        float64                  `json:"lengthM"`
	Links          []flowGeometryLink       `json:"links"`
	SpeedKmh       float64                  `json:"speedKmh"`
	FreeFlowKmh    float64                  `json:"freeFlowKmh"`
	JamFactor      float64                  `json:"jamFactor"`
	HasJamTendency bool                     `json:"hasJamTendency"`
	JamTendency    float64                  `json:"jamTendency,omitempty"`
	Confidence     float64                  `json:"confidence"`
	Traversability string                   `json:"traversability"`
	SubSegments    []flowGeometrySubSegment `json:"subSegments,omitempty"`
	TTIFused       float64                  `json:"ttiFused"`
	LOSLabel       string                   `json:"losLabel"`
	LOSColor       string                   `json:"losColor"`
	Anomaly        bool                     `json:"anomaly"`
	Bottleneck     bool                     `json:"bottleneck"`
}

type flowGeometryResponse struct {
	ScanID        int64                `json:"scanId"`
	RegionName    string               `json:"regionName"`
	ScannedAt     string               `json:"scannedAt"`
	SourceUpdated string               `json:"sourceUpdated"`
	Results       []flowGeometryResult `json:"results"`
}

// resultsToGeometry converts parsed flowResults (flow_capture_parse.go) to
// the km/h-converted shape the map actually renders, shared by
// handleFlowCapturePageGeometry and handleFlowCapturePageLatest.
func resultsToGeometry(parsed []flowResult) []flowGeometryResult {
	metricsCfg := trafficmetrics.GetConfig()
	out := make([]flowGeometryResult, 0, len(parsed))
	for _, fr := range parsed {
		m := metricsCfg.ComputeFlow(fr.SpeedMps, fr.FreeFlowMps, fr.JamFactor)
		gr := flowGeometryResult{
			Description: fr.Description, LengthM: fr.LengthM,
			SpeedKmh: fr.SpeedMps * 3.6, FreeFlowKmh: fr.FreeFlowMps * 3.6,
			JamFactor: fr.JamFactor, HasJamTendency: fr.HasJamTendency, JamTendency: fr.JamTendency,
			Confidence: fr.Confidence, Traversability: fr.Traversability,
			TTIFused: m.TTIFused,
			LOSLabel: m.LOS.Label, LOSColor: m.LOS.Color, Anomaly: m.Anomaly,
		}
		for _, lk := range fr.Links {
			gr.Links = append(gr.Links, flowGeometryLink{Points: lk.Points, LengthM: lk.LengthM, FunctionalClass: lk.FunctionalClass})
		}
		if len(fr.SubSegments) >= 2 {
			jfs := make([]float64, len(fr.SubSegments))
			for i, ss := range fr.SubSegments {
				jfs[i] = ss.JamFactor
			}
			gr.Bottleneck = trafficmetrics.DetectBottleneck(jfs, metricsCfg.BottleneckJFSpread)
		}
		for _, ss := range fr.SubSegments {
			sm := metricsCfg.ComputeFlow(ss.SpeedMps, ss.FreeFlowMps, ss.JamFactor)
			gr.SubSegments = append(gr.SubSegments, flowGeometrySubSegment{
				LengthM: ss.LengthM, SpeedKmh: ss.SpeedMps * 3.6, FreeFlowKmh: ss.FreeFlowMps * 3.6,
				JamFactor: ss.JamFactor, HasJamTendency: ss.HasJamTendency, JamTendency: ss.JamTendency,
				Confidence: ss.Confidence, Traversability: ss.Traversability,
				TTIFused: sm.TTIFused,
				LOSLabel: sm.LOS.Label, LOSColor: sm.LOS.Color, Anomaly: sm.Anomaly,
			})
		}
		out = append(out, gr)
	}
	return out
}

// withRegionName stamps every result with the region it was scanned in.
func withRegionName(rs []flowGeometryResult, region string) []flowGeometryResult {
	for i := range rs {
		rs[i].RegionName = region
	}
	return rs
}

// handleFlowCapturePageGeometry  GET /api/flowcapture/geometry?scanId=N
// Re-parses one scan's raw_json (flow_capture_db.go stores it verbatim) and
// returns the FULL geometry every result/link/subSegment carries — not
// just the first/last point flow_segments' columns keep — so the map can
// draw every link's real polyline and split it at subSegment boundaries.
func handleFlowCapturePageGeometry(w http.ResponseWriter, r *http.Request) {
	if !requireFlowCaptureViewer(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	scanID, err := strconv.ParseInt(r.URL.Query().Get("scanId"), 10, 64)
	if err != nil {
		http.Error(w, "scanId is required", http.StatusBadRequest)
		return
	}
	meta, err := getFlowScan(scanID)
	if err != nil {
		http.Error(w, "scan not found", http.StatusNotFound)
		return
	}

	raw, err := rawFlowScanJSON(scanID)
	if err != nil {
		http.Error(w, "not found: "+err.Error(), http.StatusNotFound)
		return
	}
	parsed, _, err := parseFlowResults([]byte(raw))
	if err != nil {
		http.Error(w, "stored scan no longer parses: "+err.Error(), http.StatusInternalServerError)
		return
	}

	writeJSON(w, flowGeometryResponse{
		ScanID: scanID, RegionName: meta.RegionName, ScannedAt: meta.ScannedAt, SourceUpdated: meta.SourceUpdated,
		Results: withRegionName(resultsToGeometry(parsed), meta.RegionName),
	})
}

// flowLatestRegion is one region's own latest captured scan, in the
// combined /api/flowcapture/latest response.
type flowLatestRegion struct {
	ScanID        int64  `json:"scanId"`
	RegionName    string `json:"regionName"`
	ScannedAt     string `json:"scannedAt"`
	SourceUpdated string `json:"sourceUpdated"`
}

type flowLatestResponse struct {
	Regions []flowLatestRegion   `json:"regions"` // metadata per region, for the "as of" status line
	Results []flowGeometryResult `json:"results"` // every region's own latest results, concatenated
}

// handleFlowCapturePageLatest  GET /api/flowcapture/latest
// Combines every scanned region's own most recent capture into one
// response — regions are purely a bbox-scanning control (how the admin
// splits the area queried), not a meaningful way to split what the map
// shows, so the map always displays the latest data from every region
// together rather than making the viewer pick a region or a specific past
// scan. Call again (the page polls this) to pick up newly captured scans;
// each call reflects whatever is newest at that moment, replacing what was
// shown before — there is no history browsing here, see
// handleFlowCapturePageGeometry for that.
func handleFlowCapturePageLatest(w http.ResponseWriter, r *http.Request) {
	if !requireFlowCaptureViewer(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	scans, err := latestFlowScanPerRegion()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, buildFlowLatestResponse(scans))
}

// buildFlowLatestResponse turns a list of per-region scan summaries
// (latestFlowScanPerRegion or scanNearTimePerRegion — same shape either
// way) into the combined geometry response the map renders, shared by
// handleFlowCapturePageLatest (live) and handleFlowCapturePageAt
// (a specific past moment).
func buildFlowLatestResponse(scans []FlowScanSummary) flowLatestResponse {
	resp := flowLatestResponse{Regions: []flowLatestRegion{}, Results: []flowGeometryResult{}}
	for _, s := range scans {
		resp.Regions = append(resp.Regions, flowLatestRegion{
			ScanID: s.ID, RegionName: s.RegionName, ScannedAt: s.ScannedAt, SourceUpdated: s.SourceUpdated,
		})
		raw, err := rawFlowScanJSON(s.ID)
		if err != nil {
			continue // a region whose stored row can't be read is skipped, not fatal to the others
		}
		parsed, _, err := parseFlowResults([]byte(raw))
		if err != nil {
			continue
		}
		geo := resultsToGeometry(parsed)
		for i := range geo {
			geo[i].RegionName = s.RegionName
		}
		resp.Results = append(resp.Results, geo...)
	}
	return resp
}

// handleFlowCapturePageAt  GET /api/flowcapture/at?time=RFC3339
// Same combined shape as handleFlowCapturePageLatest, but "what every
// active region's capture showed at or before this moment" instead of
// "right now" — www/flowcapture.html's "🕐 Xem theo thời điểm" toggle.
func handleFlowCapturePageAt(w http.ResponseWriter, r *http.Request) {
	if !requireFlowCaptureViewer(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	target, err := time.Parse(time.RFC3339, r.URL.Query().Get("time"))
	if err != nil {
		http.Error(w, "invalid time (want RFC3339): "+err.Error(), http.StatusBadRequest)
		return
	}
	scans, err := scanNearTimePerRegion(target)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, buildFlowLatestResponse(scans))
}

// parseLevelsParam reads the optional ?levels=D,E,F filter (labels of the admin LOS table) (empty = none).
func parseLevelsParam(r *http.Request) []string {
	v := r.URL.Query().Get("levels")
	if v == "" {
		return nil
	}
	return normalizeLevels(strings.Split(v, ","))
}

// handleFlowCapturePageRoads  GET /api/flowcapture/roads?from=RFC3339&to=RFC3339[&levels=E,F]
// Distinct road sections seen in [from, to] — optionally only those that
// reached one of ?levels= (LOS letters) — www/flowcapture.html's road
// picker for the hourly-stats tool below. from/to are mandatory and
// capped at maxFlowHistoryRangeDays apart (validateHistoryRange,
// flow_capture_history.go) so this can never scan the whole, ever-growing
// flow_segments table.
func handleFlowCapturePageRoads(w http.ResponseWriter, r *http.Request) {
	if !requireFlowCaptureViewer(w, r) {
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
	roads, err := listFlowRoads(from, to, parseLevelsParam(r))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, roads)
}

// handleFlowCapturePageRoadGeometries  GET /api/flowcapture/road-geometries?from=&to=
// Polyline of every named road seen in [from, to] (not just the ones in
// the latest scan) — the map under the hourly-stats charts. Same
// from/to cap as /roads. See flow_road_geometry.go.
func handleFlowCapturePageRoadGeometries(w http.ResponseWriter, r *http.Request) {
	if !requireFlowCaptureViewer(w, r) {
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
	res, err := listFlowRoadGeometries(from, to, parseLevelsParam(r))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, res)
}

// handleFlowCapturePageHourlyStats  GET /api/flowcapture/hourly-stats
//
//	?region=&description=&lat=&lng=&from=RFC3339&to=RFC3339&levels=D,E,F
//
// "Vào giờ nào trong ngày tuyến này hay đạt mức ùn [levels] nhất?" —
// www/flowcapture.html's hourly LOS/TTI breakdown for one named road.
// levels defaults to D,E,F (every congested LOS tier per the official
// LOS A-F standard, see internal/trafficmetrics's defaultLOSLevels) when
// omitted.
func handleFlowCapturePageHourlyStats(w http.ResponseWriter, r *http.Request) {
	if !requireFlowCaptureViewer(w, r) {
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
	region := r.URL.Query().Get("region")
	description := r.URL.Query().Get("description")
	levels := congestedLevelLabels() // default: the configured levels from "D" upward
	if v := r.URL.Query().Get("levels"); v != "" {
		levels = strings.Split(v, ",")
	}

	// lat/lng = the section's first point (FlowRoadOption.FirstLat/Lng);
	// together with region+description they identify one physical section.
	var firstLat, firstLng *float64
	if v := r.URL.Query().Get("lat"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			http.Error(w, "invalid lat", http.StatusBadRequest)
			return
		}
		firstLat = &f
	}
	if v := r.URL.Query().Get("lng"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			http.Error(w, "invalid lng", http.StatusBadRequest)
			return
		}
		firstLng = &f
	}

	report, err := computeRoadHourlyStats(region, description, firstLat, firstLng, from, to, levels)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, report)
}

// parseHistoryRangeParams reads from/to (RFC3339, both required) off the
// request's query string — the raw time.Time values, NOT yet range-
// validated (listFlowRoads/computeRoadHourlyStats each call
// validateHistoryRange themselves, so the cap is enforced in exactly one
// place regardless of caller).
func parseHistoryRangeParams(r *http.Request) (from, to time.Time, err error) {
	fromStr := r.URL.Query().Get("from")
	toStr := r.URL.Query().Get("to")
	if fromStr == "" || toStr == "" {
		return time.Time{}, time.Time{}, fmt.Errorf("from and to are required (RFC3339)")
	}
	from, err = time.Parse(time.RFC3339, fromStr)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("invalid from: %w", err)
	}
	to, err = time.Parse(time.RFC3339, toStr)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("invalid to: %w", err)
	}
	return from, to, nil
}

// handleFlowCapturePageRoutes  GET /api/flowcapture/routes
// "Phương án B": TTI per leg of each tracked travel-time route, collected
// by having the admin add waypoints (see internal/traveltime/collector.go's
// RouteLegStat/segment_capture_db.go) — the Flow Capture map's own "tuyến
// TTI đang theo dõi" layer, separate from (and overlaid on top of) the
// ambient traffic/flow data above. A thin passthrough onto
// traveltime.LatestRouteSegments(), same principle as the flow_capture_db.go
// passthroughs above: this page's own tab gates it, not the stricter
// Travel Time admin tool.
func handleFlowCapturePageRoutes(w http.ResponseWriter, r *http.Request) {
	if !requireFlowCaptureViewer(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	routes, err := traveltime.LatestRouteSegments()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, routes)
}
