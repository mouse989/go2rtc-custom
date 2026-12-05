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

	ScanCount      int     `json:"scanCount"`
	CongestedCount int     `json:"congestedCount"`
	AvgJamFactor   float64 `json:"avgJamFactor"`
	AvgTTI         float64 `json:"avgTti"`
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
		minTTI = defaultHotspotMinTTI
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
			a = &gisAreaAgg{}
			aggs[feat.ID] = a
		}
		a.scanCount++
		a.jfSum += jamFactor
		a.ttiSum += ttiFused
		if ttiFused >= minTTI {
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
