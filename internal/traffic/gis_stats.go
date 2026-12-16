package traffic

// gis_stats.go — www/thong-ke.html's own backend: same flow_segments scan
// tti_suggest.go's computeHotspots does over [from, to], but grouped by a
// FIXED set of admin-defined internal/gis Feature zones (e.g. "28 điểm
// nguy cơ ùn tắc giao thông" — see internal/gis's own package doc comment
// and proximity.go's MatchFeatureInLayer) instead of auto-discovered
// name/grid clusters.
//
// Every feature in the chosen layer gets its own row in the output,
// INCLUDING ones with zero matching scans in the window — this page
// reports on a complete, fixed set of already-known risk zones ("thống
// kê"), not candidate discovery (unlike computeHotspots, which only ever
// surfaces a group once it clears minScans/minCongestedCount). A reading
// whose own [lat,lng] falls outside every feature's own radius (or,
// for a polygon feature, outside its own ring boundary) in the chosen
// layer simply isn't counted toward any row — it's not part of this
// layer's zones at all.

import (
	"fmt"
	"sort"
	"time"

	"github.com/AlexxIT/go2rtc/internal/gis"
	"github.com/AlexxIT/go2rtc/internal/trafficmetrics"
)

// GisAreaStat is one zone (internal/gis Feature)'s own aggregated stats
// within the queried [from, to] window.
type GisAreaStat struct {
	FeatureID string  `json:"featureId"`
	Label     string  `json:"label"`
	Kind      string  `json:"kind"` // "point" | "segment" | "polygon" — see gis.FeatureKind
	RadiusM   float64 `json:"radiusM"`
	// Lat/Lng (point) or Line (segment/polygon — polygon's RadiusM is
	// always 0, its own ring already defines the area) — the feature's own
	// geometry, passed through so the page can draw it without a second
	// /api/gis/data round-trip just to recover each zone's own shape.
	Lat  float64      `json:"lat,omitempty"`
	Lng  float64      `json:"lng,omitempty"`
	Line [][2]float64 `json:"line,omitempty"`

	// ScanCount/CongestedCount count every Flow LINK reading separately: a
	// zone covering 5 links that are all congested in one scan adds 5.
	ScanCount      int `json:"scanCount"`
	CongestedCount int `json:"congestedCount"`
	// ZoneScanCount/ZoneCongestedCount count per collection cycle instead
	// (flowCycleIDs): a cycle in which the zone had any link reading counts
	// once, and counts as congested once when ANY of its links reached
	// minTTI — "nhiều link/điểm trong 1 lần scan chỉ đếm 1 lần".
	ZoneScanCount      int     `json:"zoneScanCount"`
	ZoneCongestedCount int     `json:"zoneCongestedCount"`
	AvgJamFactor       float64 `json:"avgJamFactor"`
	AvgTTI             float64 `json:"avgTti"`
	// LOSLabel is empty ("") when ScanCount == 0 — there is no meaningful
	// LOS band for a zone with zero captured readings in the window; the
	// frontend shows "—" rather than misclassifying 0 as band "A".
	LOSLabel   string `json:"losLabel"`
	LastSeenAt string `json:"lastSeenAt,omitempty"` // RFC3339, most recent CONGESTED scan (tti_fused >= minTTI)
}

// GisStatsReport is computeGisStats' full result.
type GisStatsReport struct {
	DataQuality HotspotDataQuality `json:"dataQuality"`
	LayerID     string             `json:"layerId"`
	LayerName   string             `json:"layerName"`
	Areas       []GisAreaStat      `json:"areas"`
}

// gisAreaAgg accumulates one feature's own stats while scanning rows —
// mirrors hotspotAgg's relevant fields (tti_suggest.go), minus anything
// tied to auto-clustering (description, merging, representative geometry)
// that has no meaning here: a GIS Feature's own identity and shape never
// change mid-scan, unlike an auto-discovered group's.
type gisAreaAgg struct {
	scanCount, congestedCount int
	cycles, congestedCycles   map[int]bool // collection cycle → seen / had a congested link
	jfSum, ttiSum             float64
	lastCongestedAt           time.Time
}

// computeGisStats answers www/thong-ke.html's own request: for every
// feature (zone) in layerID, how congested has it been across [from, to]?
// from/to are mandatory and range-checked by validateHistoryRange, same as
// computeHotspots — this reads the exact same ever-growing flow_segments
// table. minTTI <= 0 falls back to defaultHotspotMinTTI.
func computeGisStats(layerID string, from, to time.Time, minTTI float64) (*GisStatsReport, error) {
	if err := validateHistoryRange(from, to); err != nil {
		return nil, err
	}
	if minTTI <= 0 {
		minTTI = defaultHotspotMinTTI()
	}
	layer, ok := gis.GetLayer(layerID)
	if !ok {
		return nil, fmt.Errorf("gis layer not found: %s", layerID)
	}

	report := &GisStatsReport{LayerID: layerID, LayerName: layer.Name, Areas: []GisAreaStat{}}

	dq, err := computeHotspotDataQuality(from, to)
	if err != nil {
		return nil, err
	}
	report.DataQuality = dq

	if flowCaptureDB == nil {
		return report, nil
	}

	cycleOf, err := flowCycleIDs(from, to)
	if err != nil {
		return nil, err
	}
	fromStr, toStr := from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339)
	rows, err := flowCaptureDB.Query(`
		SELECT fsc.scanned_at, fs.jam_factor, fs.tti_fused, fs.first_lat, fs.first_lng
		FROM flow_segments fs
		JOIN flow_scans fsc ON fsc.id = fs.scan_id
		WHERE fsc.scanned_at >= ? AND fsc.scanned_at <= ? AND fs.sub_index = -1
		  AND fs.first_lat IS NOT NULL AND fs.first_lng IS NOT NULL
	`, fromStr, toStr)
	if err != nil {
		return nil, fmt.Errorf("query flow_segments: %w", err)
	}
	defer rows.Close()

	aggs := map[string]*gisAreaAgg{} // feature ID -> agg
	for rows.Next() {
		var scannedAtStr string
		var jamFactor, ttiFused, firstLat, firstLng float64
		if err := rows.Scan(&scannedAtStr, &jamFactor, &ttiFused, &firstLat, &firstLng); err != nil {
			return nil, fmt.Errorf("scan flow_segments row: %w", err)
		}
		feat, _, matched := gis.MatchFeatureInLayer(layerID, firstLat, firstLng)
		if !matched {
			continue // outside every zone in this layer
		}
		scannedAt, err := time.Parse(time.RFC3339, scannedAtStr)
		if err != nil {
			continue // malformed row — skip it rather than fail the whole report
		}
		a := aggs[feat.ID]
		if a == nil {
			a = &gisAreaAgg{cycles: map[int]bool{}, congestedCycles: map[int]bool{}}
			aggs[feat.ID] = a
		}
		a.scanCount++
		a.jfSum += jamFactor
		a.ttiSum += ttiFused
		cycle := cycleOf[scannedAtStr]
		a.cycles[cycle] = true
		if ttiFused >= minTTI {
			a.congestedCycles[cycle] = true
			a.congestedCount++
			if scannedAt.After(a.lastCongestedAt) {
				a.lastCongestedAt = scannedAt
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate flow_segments rows: %w", err)
	}

	losLevels := trafficmetrics.GetConfig().LOSLevels
	for _, f := range gis.ListFeatures(layerID) {
		stat := GisAreaStat{
			FeatureID: f.ID, Label: f.Label, Kind: string(f.Kind), RadiusM: f.RadiusM,
			Lat: f.Lat, Lng: f.Lng, Line: f.Line,
		}
		if a := aggs[f.ID]; a != nil && a.scanCount > 0 {
			avgTTI := a.ttiSum / float64(a.scanCount)
			stat.ScanCount = a.scanCount
			stat.CongestedCount = a.congestedCount
			stat.ZoneScanCount = len(a.cycles)
			stat.ZoneCongestedCount = len(a.congestedCycles)
			stat.AvgJamFactor = round2(a.jfSum / float64(a.scanCount))
			stat.AvgTTI = round2(avgTTI)
			stat.LOSLabel = trafficmetrics.ClassifyLOS(avgTTI, losLevels).Label
			if !a.lastCongestedAt.IsZero() {
				stat.LastSeenAt = a.lastCongestedAt.UTC().Format(time.RFC3339)
			}
		}
		report.Areas = append(report.Areas, stat)
	}

	return report, nil
}

// ── Điểm nóng NGOÀI danh sách GIS đã lọc ────────────────────────────────
// "tích chọn những điểm không nằm trong bộ lọc GIS, sẽ được thống kê
// thành từng nhóm có bán kính gộp chọn được, tương tự trang Gợi ý tuyến
// cần theo dõi TTI" — reuses tti_suggest.go's own hotspot-discovery
// algorithm VERBATIM (computeHotspotsFiltered: same per-row grouping,
// mergeNearbyGroups, ranking, geometry enrichment — every
// HotspotSuggestion field computeHotspots itself would produce), with
// one addition: a row whose own first_lat/first_lng already matches some
// feature in layerID (gis.MatchFeatureInLayer — the EXACT same test
// computeGisStats above uses to build that feature's own row) is excluded
// up front, so this list and computeGisStats' Areas list are always
// disjoint — no scan is ever double-counted between "trong danh sách GIS"
// and "ngoài danh sách GIS".
//
// Deliberately NOT restricted to wardIDs — the admin boundary filter is
// www/tti-suggest.html's own concept; this page filters by GIS layer
// instead, so wardIDs is always passed as nil here.
func computeGisOutsideHotspots(layerID string, from, to time.Time, minTTI float64, minScans, minCongestedCount int, gridRadiusM float64, limit int, withSections bool) (*HotspotReport, error) {
	if _, ok := gis.GetLayer(layerID); !ok {
		return nil, fmt.Errorf("gis layer not found: %s", layerID)
	}
	exclude := func(lat, lng float64) bool {
		_, _, matched := gis.MatchFeatureInLayer(layerID, lat, lng)
		return matched
	}
	return computeHotspotsOpts(hotspotOpts{from: from, to: to, minTTI: minTTI, minScans: minScans, minCongestedCount: minCongestedCount,
		gridRadiusM: gridRadiusM, limit: limit, exclude: exclude, withSections: withSections})
}

// computeGisOutsideTimeline backs the Thống kê charts for one group of the
// "điểm nóng ngoài danh sách GIS" list: the same time-of-day / per-day
// breakdown computeGisAreaTimeline gives a GIS zone, for the hotspot
// (region, key) that list produced. layerID/gridRadiusM must be the values
// the list was built with — the layer decides which rows were excluded as
// "inside GIS", the radius decides the grouping (see computeHotspotTimeline).
func computeGisOutsideTimeline(layerID, region, key string, from, to time.Time, minTTI, gridRadiusM float64) (*HotspotTimeline, error) {
	if _, ok := gis.GetLayer(layerID); !ok {
		return nil, fmt.Errorf("gis layer not found: %s", layerID)
	}
	exclude := func(lat, lng float64) bool {
		_, _, matched := gis.MatchFeatureInLayer(layerID, lat, lng)
		return matched
	}
	return computeHotspotTimelineFiltered(region, key, from, to, minTTI, gridRadiusM, exclude)
}

// ── Chi tiết theo khung giờ + theo ngày, cho 1 khu vực đã chọn ──────────
// "Khi click vào khu vực (trong bảng hoặc trong map) thì sẽ thể hiện chi
// tiết theo khung giờ (biểu đồ) giống như trang gợi ý theo dõi tti. Và bổ
// sung 1 biểu đồ thêm chi tiết theo ngày." — GisAreaTimelineSlot/ByDay below
// mirror tti_suggest.go's HotspotTimeline/HotspotTimelineSlot/ByDay exactly
// (same 48 Vietnam-local 30-minute buckets, same click-a-slot-to-see-days
// drill-down), just matched against ONE FIXED gis.Feature via
// gis.MatchFeatureInLayer instead of tti_suggest's own auto-clustering —
// so a reading counts toward this timeline under the exact same rule
// computeGisStats above already used to build that feature's own row.
// Days is the new, separate top-level chart: one entry per CALENDAR day in
// [from, to] (zero-filled — this is the page's own fixed date range, not
// candidate discovery, same reasoning as computeGisStats always emitting
// every feature), summarizing that whole day instead of one slot's own
// per-day drill-down.

// GisAreaTimelineDayCount is one calendar day's own count within a single
// 30-minute slot, for that slot's own drill-down once clicked — see
// tti_suggest.go's HotspotTimelineDayCount (identical shape).
type GisAreaTimelineDayCount struct {
	Date      string `json:"date"`
	Weekday   string `json:"weekday"`
	Count     int    `json:"count"`
	ZoneCount int    `json:"zoneCount"`
}

// GisAreaTimelineSlot is one 30-minute time-of-day bucket (0-47, Vietnam
// local time), summed across every day in [from, to] — see
// tti_suggest.go's HotspotTimelineSlot (identical shape/semantics).
type GisAreaTimelineSlot struct {
	Slot  int    `json:"slot"`
	Label string `json:"label"`
	Count int    `json:"count"`
	// ZoneCount is Count per collection cycle instead of per link (Flow
	// source; see GisAreaStat.ZoneCongestedCount): a cycle counts once
	// however many of the zone's links were congested in it.
	ZoneCount int                       `json:"zoneCount"`
	ByDay     []GisAreaTimelineDayCount `json:"byDay,omitempty"`

	AvgTTI       float64 `json:"avgTti"`
	ReadingCount int     `json:"readingCount"`

	avgTTISum float64 // scratch accumulator while building AvgTTI; never serialized
}

// GisAreaTimelineDay is one calendar day's own totals across the WHOLE
// [from, to] range — the page's separate "chi tiết theo ngày" chart, one
// bar per day (every day in range, even with zero readings), unlike
// GisAreaTimelineSlot.ByDay above which only ever lists days that had data
// within one already-selected 30-minute slot.
type GisAreaTimelineDay struct {
	Date    string `json:"date"`
	Weekday string `json:"weekday"`
	Count   int    `json:"count"` // số lần đạt mức ùn (TTI >= minTTI) trong ngày
	// ZoneCount: same, counted per collection cycle (see GisAreaTimelineSlot.ZoneCount).
	ZoneCount int `json:"zoneCount"`

	AvgTTI       float64 `json:"avgTti"` // TB trên MỌI lượt quét khớp trong ngày, không chỉ các lượt đạt mức ùn
	ReadingCount int     `json:"readingCount"`

	avgTTISum float64 // scratch accumulator; never serialized
}

// GisAreaTimeline is computeGisAreaTimeline's full result.
type GisAreaTimeline struct {
	FeatureID string  `json:"featureId"`
	Label     string  `json:"label"`
	From      string  `json:"from"`
	To        string  `json:"to"`
	MinTTI    float64 `json:"minTti"`

	Slots []GisAreaTimelineSlot `json:"slots"` // always 48, index == slot
	Days  []GisAreaTimelineDay  `json:"days"`  // one per calendar day in [from,to], ascending
}

// gisAreaTimelineEmptyDays returns one zero-filled GisAreaTimelineDay per
// Vietnam-local calendar day the [from,to] window covers, ascending —
// the fixed x-axis for the "chi tiết theo ngày" chart, filled in later by
// computeGisAreaTimeline as matching rows are found.
func gisAreaTimelineEmptyDays(from, to time.Time) []GisAreaTimelineDay {
	startLocal, endLocal := from.In(vnLocation), to.In(vnLocation)
	start := time.Date(startLocal.Year(), startLocal.Month(), startLocal.Day(), 0, 0, 0, 0, vnLocation)
	end := time.Date(endLocal.Year(), endLocal.Month(), endLocal.Day(), 0, 0, 0, 0, vnLocation)
	var days []GisAreaTimelineDay
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		days = append(days, GisAreaTimelineDay{Date: d.Format("2006-01-02"), Weekday: weekdayNamesVI[d.Weekday()]})
	}
	return days
}

// computeGisAreaTimeline answers "với MỘT khu vực GIS cụ thể (click từ
// bảng hoặc bản đồ ở trang Thống kê), nó hay ùn vào khung giờ nào trong
// ngày, và ngày nào trong khoảng đã chọn?" — same from/to window and
// minTTI threshold as the page's own filter/computeGisStats call, bucketed
// both by 30-minute time-of-day slot (Slots, summed across every day) and
// by calendar day (Days, summed across every slot of that day).
// featureID must belong to layerID — matching a row to featureID reuses
// gis.MatchFeatureInLayer exactly like computeGisStats, so this timeline's
// own totals always agree with that feature's row in the main table.
func computeGisAreaTimeline(layerID, featureID string, from, to time.Time, minTTI float64) (*GisAreaTimeline, error) {
	if err := validateHistoryRange(from, to); err != nil {
		return nil, err
	}
	if _, ok := gis.GetLayer(layerID); !ok {
		return nil, fmt.Errorf("gis layer not found: %s", layerID)
	}
	feature, ok := gis.GetFeature(featureID)
	if !ok || feature.LayerID != layerID {
		return nil, fmt.Errorf("gis feature not found in layer: %s", featureID)
	}
	if minTTI <= 0 {
		minTTI = defaultHotspotMinTTI()
	}

	tl := &GisAreaTimeline{
		FeatureID: featureID, Label: feature.Label,
		From: from.UTC().Format(time.RFC3339), To: to.UTC().Format(time.RFC3339),
		MinTTI: minTTI, Slots: make([]GisAreaTimelineSlot, 48),
	}
	for i := range tl.Slots {
		tl.Slots[i] = GisAreaTimelineSlot{Slot: i, Label: hotspotTimelineSlotLabel(i)}
	}
	tl.Days = gisAreaTimelineEmptyDays(from, to)
	if flowCaptureDB == nil {
		return tl, nil
	}

	cycleOf, err := flowCycleIDs(from, to)
	if err != nil {
		return nil, err
	}
	// congestedAt: collection cycle → earliest scan time among its
	// congested link rows; the cycle is bucketed (slot, day) by that time.
	congestedAt := map[int]time.Time{}
	fromStr, toStr := from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339)
	rows, err := flowCaptureDB.Query(`
		SELECT fsc.scanned_at, fs.tti_fused, fs.first_lat, fs.first_lng
		FROM flow_segments fs
		JOIN flow_scans fsc ON fsc.id = fs.scan_id
		WHERE fsc.scanned_at >= ? AND fsc.scanned_at <= ? AND fs.sub_index = -1
		  AND fs.first_lat IS NOT NULL AND fs.first_lng IS NOT NULL
	`, fromStr, toStr)
	if err != nil {
		return nil, fmt.Errorf("query flow_segments: %w", err)
	}
	defer rows.Close()

	dayIndex := make(map[string]int, len(tl.Days))
	for i, d := range tl.Days {
		dayIndex[d.Date] = i
	}
	dayCounts := make([]map[string]int, 48) // slot -> date -> count, for Slots[*].ByDay

	for rows.Next() {
		var scannedAtStr string
		var ttiFused, firstLat, firstLng float64
		if err := rows.Scan(&scannedAtStr, &ttiFused, &firstLat, &firstLng); err != nil {
			return nil, fmt.Errorf("scan timeline row: %w", err)
		}
		feat, _, matched := gis.MatchFeatureInLayer(layerID, firstLat, firstLng)
		if !matched || feat.ID != featureID {
			continue
		}
		scannedAt, err := time.Parse(time.RFC3339, scannedAtStr)
		if err != nil {
			continue // malformed row — skip rather than fail the whole report
		}
		local := scannedAt.In(vnLocation)
		slot := local.Hour()*2 + local.Minute()/30
		dateStr := local.Format("2006-01-02")

		tl.Slots[slot].avgTTISum += ttiFused
		tl.Slots[slot].ReadingCount++
		if di, ok := dayIndex[dateStr]; ok {
			tl.Days[di].avgTTISum += ttiFused
			tl.Days[di].ReadingCount++
		}

		if ttiFused < minTTI {
			continue
		}
		if cyc := cycleOf[scannedAtStr]; scannedAt.Before(congestedAt[cyc]) || congestedAt[cyc].IsZero() {
			congestedAt[cyc] = scannedAt
		}
		tl.Slots[slot].Count++
		if dayCounts[slot] == nil {
			dayCounts[slot] = map[string]int{}
		}
		dayCounts[slot][dateStr]++
		if di, ok := dayIndex[dateStr]; ok {
			tl.Days[di].Count++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate timeline rows: %w", err)
	}

	zoneDayCounts := make([]map[string]int, 48) // slot -> date -> congested cycles
	for _, at := range congestedAt {
		local := at.In(vnLocation)
		slot, dateStr := local.Hour()*2+local.Minute()/30, local.Format("2006-01-02")
		tl.Slots[slot].ZoneCount++
		if zoneDayCounts[slot] == nil {
			zoneDayCounts[slot] = map[string]int{}
		}
		zoneDayCounts[slot][dateStr]++
		if di, ok := dayIndex[dateStr]; ok {
			tl.Days[di].ZoneCount++
		}
	}

	for i := range tl.Slots {
		if tl.Slots[i].ReadingCount > 0 {
			tl.Slots[i].AvgTTI = round2(tl.Slots[i].avgTTISum / float64(tl.Slots[i].ReadingCount))
		}
	}
	for slot, counts := range dayCounts {
		if len(counts) == 0 {
			continue
		}
		dates := make([]string, 0, len(counts))
		for d := range counts {
			dates = append(dates, d)
		}
		sort.Strings(dates)
		byDay := make([]GisAreaTimelineDayCount, len(dates))
		for i, d := range dates {
			weekday := ""
			if t, err := time.ParseInLocation("2006-01-02", d, vnLocation); err == nil {
				weekday = weekdayNamesVI[t.Weekday()]
			}
			byDay[i] = GisAreaTimelineDayCount{Date: d, Weekday: weekday, Count: counts[d], ZoneCount: zoneDayCounts[slot][d]}
		}
		tl.Slots[slot].ByDay = byDay
	}
	for i := range tl.Days {
		if tl.Days[i].ReadingCount > 0 {
			tl.Days[i].AvgTTI = round2(tl.Days[i].avgTTISum / float64(tl.Days[i].ReadingCount))
		}
	}

	return tl, nil
}
