package traffic

// flow_capture_history.go — www/flowcapture.html's "xem theo thời điểm" and
// "thống kê giờ ùn tắc theo tuyến đường" features: browsing a past moment
// (scanNearTimePerRegion, flow_capture_db.go) and, for one named road,
// which hour of day it most often reaches a chosen LOS severity.
//
// Both the road list and the hourly stats REQUIRE an explicit from/to
// range, capped at maxFlowHistoryRangeDays — flow_capture.db keeps every
// scan forever by default (FlowCaptureRetentionDays, 0 = no cleanup), so
// an unbounded query here would scan the whole, ever-growing
// flow_segments table (one row per captured road PER SCAN, the biggest
// table this package writes) instead of the small flow_scans table
// scanNearTimePerRegion is limited to. validateHistoryRange is the one
// place that cap is enforced, called from every handler in this file.

import (
	"database/sql"
	"fmt"
	"math"
	"time"
)

// maxFlowHistoryRangeDays bounds how wide a from/to window
// listFlowRoads/computeRoadHourlyStats will accept — about 2 months,
// generous enough for "so sánh tháng trước" while still keeping a single
// query's row count bounded regardless of how long flow_capture.db has
// been running.
const maxFlowHistoryRangeDays = 62

func validateHistoryRange(from, to time.Time) error {
	if from.IsZero() || to.IsZero() {
		return fmt.Errorf("from and to are required")
	}
	if to.Before(from) {
		return fmt.Errorf("to must not be before from")
	}
	if to.Sub(from) > maxFlowHistoryRangeDays*24*time.Hour {
		return fmt.Errorf("khoảng thời gian tối đa %d ngày", maxFlowHistoryRangeDays)
	}
	return nil
}

// FlowRoadOption is one road section seen at least once in a queried range
// — www/flowcapture.html's road picker for the hourly-stats tool.
//
// A section's identity is (region, description, first point): the
// description is NOT unique (the same street name is reused by physically
// different sections — e.g. 2 "Duong Pham Ngoc Thach" sections 25 km
// apart — and some sections have no name at all), so the first point of
// the first link is part of the key. Coordinates are matched rounded to
// 5 decimals (~1 m), the precision the source API gives.
type FlowRoadOption struct {
	RegionName  string  `json:"regionName"`
	Description string  `json:"description"` // "" for an unnamed section
	FirstLat    float64 `json:"firstLat"`
	FirstLng    float64 `json:"firstLng"`
	LastLat     float64 `json:"lastLat"`
	LastLng     float64 `json:"lastLng"`
	LengthM     float64 `json:"lengthM"`
}

// roundCoord rounds a coordinate to the 5-decimal precision used as part
// of a road section's identity.
func roundCoord(v float64) float64 { return math.Round(v*1e5) / 1e5 }

// listFlowRoads returns every distinct road section (region, description,
// first point) with a known first point seen within [from, to]. Unnamed
// sections are included (description == ""): the first point alone
// identifies them.
func listFlowRoads(from, to time.Time) ([]FlowRoadOption, error) {
	if err := validateHistoryRange(from, to); err != nil {
		return nil, err
	}
	if flowCaptureDB == nil {
		return []FlowRoadOption{}, nil
	}
	// Bare columns next to MAX(fs.id) come from that same (latest) row.
	rows, err := flowCaptureDB.Query(`
		SELECT fsc.region_name, fs.description,
		       ROUND(fs.first_lat, 5), ROUND(fs.first_lng, 5),
		       fs.last_lat, fs.last_lng, fs.length_m, MAX(fs.id)
		FROM flow_segments fs
		JOIN flow_scans fsc ON fsc.id = fs.scan_id
		WHERE fsc.scanned_at >= ? AND fsc.scanned_at <= ? AND fs.sub_index = -1
		  AND fs.first_lat IS NOT NULL AND fs.first_lng IS NOT NULL
		GROUP BY fsc.region_name, fs.description, ROUND(fs.first_lat, 5), ROUND(fs.first_lng, 5)
		ORDER BY fsc.region_name, fs.description, ROUND(fs.first_lat, 5), ROUND(fs.first_lng, 5)
	`, from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, fmt.Errorf("query flow_segments: %w", err)
	}
	defer rows.Close()
	out := []FlowRoadOption{}
	for rows.Next() {
		var o FlowRoadOption
		var lastLat, lastLng sql.NullFloat64
		var maxID int64
		if err := rows.Scan(&o.RegionName, &o.Description, &o.FirstLat, &o.FirstLng, &lastLat, &lastLng, &o.LengthM, &maxID); err != nil {
			return nil, fmt.Errorf("scan road row: %w", err)
		}
		o.LastLat, o.LastLng = roundCoord(lastLat.Float64), roundCoord(lastLng.Float64)
		o.LengthM = math.Round(o.LengthM)
		out = append(out, o)
	}
	return out, rows.Err()
}

// hourlyStatsSlotMin is the width of one time-of-day bucket in the road
// statistics (30 minutes → 48 slots per day).
const (
	hourlyStatsSlotMin = 30
	hourlyStatsSlots   = 24 * 60 / hourlyStatsSlotMin
)

// SlotLOSStats is one 30-minute time-of-day slot's (Vietnam local time,
// slot 0 = 00:00-00:29 … slot 47 = 23:30-23:59) own aggregate over the
// queried range, for one road.
type SlotLOSStats struct {
	Slot       int     `json:"slot"`
	Label      string  `json:"label"` // "HH:MM" of the slot's start
	Count      int     `json:"count"`
	AvgTTI     float64 `json:"avgTti"`
	MaxTTI     float64 `json:"maxTti"`
	WorstCount int     `json:"worstCount"` // readings whose los_label was one of the requested levels
	WorstRate  float64 `json:"worstRate"`  // worstCount / count
}

// RoadHourlyReport is computeRoadHourlyStats' full result: a 48-entry
// (always all 48 half-hour slots, zero-filled where there's no data)
// breakdown plus the single worst slot for quick display.
type RoadHourlyReport struct {
	RegionName  string         `json:"regionName"`
	Description string         `json:"description"`
	FirstLat    *float64       `json:"firstLat,omitempty"`
	FirstLng    *float64       `json:"firstLng,omitempty"`
	From        string         `json:"from"`
	To          string         `json:"to"`
	Levels      []string       `json:"levels"`
	SlotMinutes int            `json:"slotMinutes"`
	Slots       []SlotLOSStats `json:"slots"`    // always len 48, index == slot
	PeakSlot    int            `json:"peakSlot"` // -1 when no data at all in range
}

// computeRoadHourlyStats answers "vào khung 30 phút nào trong ngày tuyến này hay đạt
// mức ùn [levels] nhất?" for one road section over [from, to]. A section
// is identified by (region, description, first point) — see FlowRoadOption;
// firstLat/firstLng nil falls back to matching by name alone (then a name
// is required), which merges every same-named section. levels is e.g. {"D","E","F"} or {"E","F"} — a reading
// "counts" toward WorstCount/WorstRate when its own los_label is in that
// set; PeakSlot is the slot with the highest WorstRate (ties broken by
// AvgTTI), among slots that have at least one reading.
func computeRoadHourlyStats(region, description string, firstLat, firstLng *float64, from, to time.Time, levels []string) (*RoadHourlyReport, error) {
	if err := validateHistoryRange(from, to); err != nil {
		return nil, err
	}
	if (firstLat == nil) != (firstLng == nil) {
		return nil, fmt.Errorf("lat and lng must be given together")
	}
	if firstLat == nil && description == "" {
		return nil, fmt.Errorf("description (or lat+lng) is required")
	}
	wantLevel := map[string]bool{}
	for _, l := range levels {
		wantLevel[l] = true
	}

	report := &RoadHourlyReport{
		RegionName: region, Description: description,
		From: from.UTC().Format(time.RFC3339), To: to.UTC().Format(time.RFC3339),
		Levels: levels, SlotMinutes: hourlyStatsSlotMin, Slots: make([]SlotLOSStats, hourlyStatsSlots), PeakSlot: -1,
	}
	for i := range report.Slots {
		report.Slots[i].Slot = i
		m := i * hourlyStatsSlotMin
		report.Slots[i].Label = fmt.Sprintf("%02d:%02d", m/60, m%60)
	}
	if flowCaptureDB == nil {
		return report, nil
	}

	q := `
		SELECT fsc.scanned_at, fs.tti_fused, fs.los_label
		FROM flow_segments fs
		JOIN flow_scans fsc ON fsc.id = fs.scan_id
		WHERE fsc.scanned_at >= ? AND fsc.scanned_at <= ? AND fs.sub_index = -1
		  AND fsc.region_name = ? AND fs.description = ?`
	args := []any{from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339), region, description}
	if firstLat != nil {
		q += ` AND ROUND(fs.first_lat, 5) = ? AND ROUND(fs.first_lng, 5) = ?`
		args = append(args, roundCoord(*firstLat), roundCoord(*firstLng))
		la, ln := roundCoord(*firstLat), roundCoord(*firstLng)
		report.FirstLat, report.FirstLng = &la, &ln
	}
	rows, err := flowCaptureDB.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("query flow_segments: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var scannedAtStr, losLabel string
		var ttiFused float64
		if err := rows.Scan(&scannedAtStr, &ttiFused, &losLabel); err != nil {
			return nil, fmt.Errorf("scan hourly row: %w", err)
		}
		scannedAt, err := time.Parse(time.RFC3339, scannedAtStr)
		if err != nil {
			continue // malformed row — skip rather than fail the whole report
		}
		local := scannedAt.In(vnLocation)
		hs := &report.Slots[(local.Hour()*60+local.Minute())/hourlyStatsSlotMin]
		hs.Count++
		hs.AvgTTI += ttiFused // running sum for now, divided below once Count is final
		if ttiFused > hs.MaxTTI {
			hs.MaxTTI = ttiFused
		}
		if wantLevel[losLabel] {
			hs.WorstCount++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate hourly rows: %w", err)
	}

	for h := range report.Slots {
		hs := &report.Slots[h]
		if hs.Count > 0 {
			hs.AvgTTI = round2(hs.AvgTTI / float64(hs.Count))
			hs.WorstRate = round2(float64(hs.WorstCount) / float64(hs.Count))
		}
		hs.MaxTTI = round2(hs.MaxTTI)
	}
	// Pick the slot with the highest WorstRate, among slots that actually
	// have data; ties go to the higher AvgTTI. A separate pass, after
	// every slot's AvgTTI/WorstRate above is already finalized, so the
	// comparison never reads a not-yet-divided running sum.
	for h := range report.Slots {
		hs := &report.Slots[h]
		if hs.Count == 0 {
			continue
		}
		if report.PeakSlot < 0 {
			report.PeakSlot = h
			continue
		}
		best := &report.Slots[report.PeakSlot]
		if hs.WorstRate > best.WorstRate || (hs.WorstRate == best.WorstRate && hs.AvgTTI > best.AvgTTI) {
			report.PeakSlot = h
		}
	}
	return report, nil
}
