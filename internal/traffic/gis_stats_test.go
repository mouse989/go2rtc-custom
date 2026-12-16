package traffic

import (
	"fmt"
	"github.com/xuri/excelize/v2"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/internal/app"
	"github.com/AlexxIT/go2rtc/internal/gis"
)

// ensureGisInit initializes internal/gis's own data store exactly once for
// this whole test binary — same sync.Once + app.ConfigPath-pointed-at-a-
// temp-dir convention tti_suggest_test.go's own ensureTravelTimeInit
// already established for calling another package's Init() from a package
// that isn't it. computeGisStats calls gis.GetLayer/ListFeatures/
// MatchFeatureInLayer unconditionally, which read gis's own package-level
// store — never populated without this.
var gisInitOnce sync.Once

func ensureGisInit(t *testing.T) {
	t.Helper()
	gisInitOnce.Do(func() {
		dir, err := os.MkdirTemp("", "gis-stats-test-")
		if err != nil {
			t.Fatalf("mkdir temp dir: %v", err)
		}
		prevConfigPath := app.ConfigPath
		app.ConfigPath = filepath.Join(dir, "go2rtc.yaml")
		gis.Init()
		app.ConfigPath = prevConfigPath
	})
}

// TestComputeGisStatsIncludesZeroDataFeaturesAndAggregatesMatched covers
// the "Thống kê" page's own request: "mỗi hàng ... kể cả chưa có dữ liệu"
// — every feature in the chosen layer gets its own row, including one with
// zero matching scans, and a scan outside every feature's own radius must
// not be counted toward anything.
func TestComputeGisStatsIncludesZeroDataFeaturesAndAggregatesMatched(t *testing.T) {
	resetFlowCaptureDB(t)
	ensureGisInit(t)

	layer := &gis.Layer{Name: "28 điểm nguy cơ ùn tắc"}
	if err := gis.CreateLayer(layer); err != nil {
		t.Fatalf("CreateLayer: %v", err)
	}
	hot := &gis.Feature{LayerID: layer.ID, Label: "Ngã tư A", Kind: gis.FeatureKindPoint, Lat: 10.80, Lng: 106.70, RadiusM: 150}
	if err := gis.CreateFeature(hot); err != nil {
		t.Fatalf("CreateFeature(hot): %v", err)
	}
	quiet := &gis.Feature{LayerID: layer.ID, Label: "Ngã tư B (chưa có dữ liệu)", Kind: gis.FeatureKindPoint, Lat: 10.90, Lng: 106.90, RadiusM: 150}
	if err := gis.CreateFeature(quiet); err != nil {
		t.Fatalf("CreateFeature(quiet): %v", err)
	}

	base := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)
	// 3 scans landing inside "hot"'s own 150m radius — 2 congested (TTI
	// crosses the default threshold), 1 not.
	for i := 0; i < 2; i++ {
		seedFlowScan(t, "Quận X", "", base.Add(time.Duration(i)*5*time.Minute),
			2.0, 8.0, 8.5, 10.80001, 106.70001, 10.80101, 106.70101)
	}
	seedFlowScan(t, "Quận X", "", base.Add(2*5*time.Minute),
		7.5, 8.0, 2.0, 10.80001, 106.70001, 10.80101, 106.70101)
	// A scan FAR from both features — must not count toward either.
	seedFlowScan(t, "Quận X", "", base.Add(3*5*time.Minute),
		2.0, 8.0, 8.5, 20.0, 120.0, 20.01, 120.01)

	report, err := computeGisStats(layer.ID, base.Add(-time.Hour), base.Add(time.Hour), 0)
	if err != nil {
		t.Fatalf("computeGisStats: %v", err)
	}
	if report.LayerName != layer.Name {
		t.Errorf("LayerName = %q, want %q", report.LayerName, layer.Name)
	}
	if len(report.Areas) != 2 {
		t.Fatalf("expected 2 areas (one per feature), got %d: %+v", len(report.Areas), report.Areas)
	}

	var hotStat, quietStat *GisAreaStat
	for i := range report.Areas {
		switch report.Areas[i].FeatureID {
		case hot.ID:
			hotStat = &report.Areas[i]
		case quiet.ID:
			quietStat = &report.Areas[i]
		}
	}
	if hotStat == nil || quietStat == nil {
		t.Fatalf("expected both features present, got %+v", report.Areas)
	}

	if hotStat.ScanCount != 3 {
		t.Errorf("hot ScanCount = %d, want 3", hotStat.ScanCount)
	}
	if hotStat.CongestedCount != 2 {
		t.Errorf("hot CongestedCount = %d, want 2", hotStat.CongestedCount)
	}
	if hotStat.LOSLabel == "" {
		t.Error("hot LOSLabel must not be empty once it has matched scans")
	}
	if hotStat.LastSeenAt == "" {
		t.Error("hot LastSeenAt must be set once it has a congested scan")
	}

	// "chưa có dữ liệu" — must still appear as its own row, every stat zero.
	if quietStat.ScanCount != 0 || quietStat.CongestedCount != 0 {
		t.Errorf("quiet area should have zero scans, got %+v", quietStat)
	}
	if quietStat.LOSLabel != "" {
		t.Errorf("quiet area LOSLabel should be empty (no meaningful LOS with 0 scans), got %q", quietStat.LOSLabel)
	}
	if quietStat.LastSeenAt != "" {
		t.Errorf("quiet area LastSeenAt should be empty, got %q", quietStat.LastSeenAt)
	}
	// Geometry passed through even for a zero-data feature, so the page can
	// draw every zone without a second /api/gis/data round-trip.
	if quietStat.Lat != quiet.Lat || quietStat.Lng != quiet.Lng {
		t.Errorf("quiet area geometry = (%v,%v), want (%v,%v)", quietStat.Lat, quietStat.Lng, quiet.Lat, quiet.Lng)
	}
}

// TestComputeGisStatsMatchesPolygonFeature covers a "vùng" (polygon)
// feature in the chosen layer — RadiusM is 0 for this kind, so a scan must
// still match it via gis.MatchFeatureInLayer's point-in-polygon branch,
// not get silently skipped the way the old "RadiusM <= 0 → continue" gate
// would have skipped it before polygon support existed.
func TestComputeGisStatsMatchesPolygonFeature(t *testing.T) {
	resetFlowCaptureDB(t)
	ensureGisInit(t)

	layer := &gis.Layer{Name: "Vùng cấm"}
	if err := gis.CreateLayer(layer); err != nil {
		t.Fatalf("CreateLayer: %v", err)
	}
	ring := [][2]float64{{106.70, 10.80}, {106.71, 10.80}, {106.71, 10.81}, {106.70, 10.81}}
	poly := &gis.Feature{LayerID: layer.ID, Label: "Khu vực A", Kind: gis.FeatureKindPolygon, Line: ring}
	if err := gis.CreateFeature(poly); err != nil {
		t.Fatalf("CreateFeature(poly): %v", err)
	}

	base := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)
	seedFlowScan(t, "Quận X", "", base,
		7.5, 8.0, 2.0, 10.805, 106.705, 10.806, 106.706)

	report, err := computeGisStats(layer.ID, base.Add(-time.Hour), base.Add(time.Hour), 0)
	if err != nil {
		t.Fatalf("computeGisStats: %v", err)
	}
	if len(report.Areas) != 1 {
		t.Fatalf("expected 1 area, got %d: %+v", len(report.Areas), report.Areas)
	}
	area := report.Areas[0]
	if area.Kind != "polygon" {
		t.Errorf("Kind = %q, want %q", area.Kind, "polygon")
	}
	if area.RadiusM != 0 {
		t.Errorf("RadiusM = %v, want 0 for a polygon feature", area.RadiusM)
	}
	if area.ScanCount != 1 {
		t.Errorf("ScanCount = %d, want 1 — the scan inside the polygon must be matched", area.ScanCount)
	}
	if len(area.Line) != len(ring) {
		t.Errorf("Line length = %d, want %d (passed through unchanged)", len(area.Line), len(ring))
	}
}

// TestComputeGisAreaTimelineBucketsBySlotAndByDay covers both of the
// "Thống kê" page's own click-through charts: the 48-slot time-of-day
// breakdown (summed across every day in range, each slot's own ByDay
// drill-down) AND the separate top-level per-calendar-day chart (Days) —
// see computeGisAreaTimeline's own doc comment.
func TestComputeGisAreaTimelineBucketsBySlotAndByDay(t *testing.T) {
	resetFlowCaptureDB(t)
	ensureGisInit(t)

	layer := &gis.Layer{Name: "Vùng cấm"}
	if err := gis.CreateLayer(layer); err != nil {
		t.Fatalf("CreateLayer: %v", err)
	}
	ring := [][2]float64{{106.70, 10.80}, {106.71, 10.80}, {106.71, 10.81}, {106.70, 10.81}}
	poly := &gis.Feature{LayerID: layer.ID, Label: "Khu vực A", Kind: gis.FeatureKindPolygon, Line: ring}
	if err := gis.CreateFeature(poly); err != nil {
		t.Fatalf("CreateFeature(poly): %v", err)
	}

	// local 08:00 day1 -> slot 16, congested.
	scan1 := time.Date(2026, 12, 5, 8, 0, 0, 0, vnLocation)
	// local 11:15 day1 -> slot 22, congested.
	scan2 := time.Date(2026, 12, 5, 11, 15, 0, 0, vnLocation)
	// local 08:00 day2 (SAME slot as scan1, different calendar day) -> slot 16, congested.
	scan3 := time.Date(2026, 12, 6, 8, 0, 0, 0, vnLocation)
	// local 09:00 day1 -> slot 18, NOT congested (near free-flow speed) — must still count toward ReadingCount/AvgTTI.
	scan4 := time.Date(2026, 12, 5, 9, 0, 0, 0, vnLocation)

	for _, s := range []time.Time{scan1, scan2, scan3} {
		seedFlowScan(t, "Quận X", "", s, 2.0, 8.0, 8.5, 10.805, 106.705, 10.806, 106.706)
	}
	seedFlowScan(t, "Quận X", "", scan4, 7.5, 8.0, 2.0, 10.805, 106.705, 10.806, 106.706)
	// Far outside the polygon entirely — must not count toward anything.
	seedFlowScan(t, "Quận X", "", time.Date(2026, 12, 5, 10, 0, 0, 0, vnLocation),
		2.0, 8.0, 8.5, 20.0, 120.0, 20.01, 120.01)

	from := scan1.Add(-2 * time.Hour)
	to := scan3.Add(2 * time.Hour)
	tl, err := computeGisAreaTimeline(layer.ID, poly.ID, from, to, 0)
	if err != nil {
		t.Fatalf("computeGisAreaTimeline: %v", err)
	}
	if tl.Label != poly.Label {
		t.Errorf("Label = %q, want %q", tl.Label, poly.Label)
	}
	if len(tl.Slots) != 48 {
		t.Fatalf("expected 48 slots, got %d", len(tl.Slots))
	}

	totalCount, totalReadings := 0, 0
	for _, s := range tl.Slots {
		totalCount += s.Count
		totalReadings += s.ReadingCount
	}
	if totalCount != 3 {
		t.Errorf("total slot Count = %d, want 3 (the outside-polygon scan must not count)", totalCount)
	}
	if totalReadings != 4 {
		t.Errorf("total slot ReadingCount = %d, want 4", totalReadings)
	}

	slot16, slot22, slot18 := tl.Slots[16], tl.Slots[22], tl.Slots[18]
	if slot16.Count != 2 {
		t.Errorf("slot16.Count = %d, want 2 (scan1 + scan3, same time-of-day different days)", slot16.Count)
	}
	if len(slot16.ByDay) != 2 {
		t.Fatalf("slot16.ByDay length = %d, want 2, got %+v", len(slot16.ByDay), slot16.ByDay)
	}
	if slot16.ByDay[0].Date != "2026-12-05" || slot16.ByDay[0].Count != 1 {
		t.Errorf("slot16.ByDay[0] = %+v, want date=2026-12-05 count=1", slot16.ByDay[0])
	}
	if slot16.ByDay[1].Date != "2026-12-06" || slot16.ByDay[1].Count != 1 {
		t.Errorf("slot16.ByDay[1] = %+v, want date=2026-12-06 count=1", slot16.ByDay[1])
	}
	if slot22.Count != 1 {
		t.Errorf("slot22.Count = %d, want 1 (scan2)", slot22.Count)
	}
	if slot18.Count != 0 || slot18.ReadingCount != 1 {
		t.Errorf("slot18 = %+v, want Count=0 ReadingCount=1 (scan4, below minTTI)", slot18)
	}
	if slot18.AvgTTI <= 0 {
		t.Error("slot18.AvgTTI should be > 0 even though it's below minTTI — it's a broader average, not gated by Count")
	}

	if len(tl.Days) != 2 {
		t.Fatalf("expected 2 days in range, got %d: %+v", len(tl.Days), tl.Days)
	}
	day1, day2 := tl.Days[0], tl.Days[1]
	if day1.Date != "2026-12-05" || day1.Count != 2 || day1.ReadingCount != 3 {
		t.Errorf("day1 = %+v, want date=2026-12-05 Count=2 ReadingCount=3", day1)
	}
	if day2.Date != "2026-12-06" || day2.Count != 1 || day2.ReadingCount != 1 {
		t.Errorf("day2 = %+v, want date=2026-12-06 Count=1 ReadingCount=1", day2)
	}
	if day1.Weekday == "" || day2.Weekday == "" {
		t.Error("expected non-empty Weekday for every day in range")
	}
}

func TestComputeGisAreaTimelineRejectsUnknownFeatureOrLayer(t *testing.T) {
	resetFlowCaptureDB(t)
	ensureGisInit(t)

	layer := &gis.Layer{Name: "L1"}
	if err := gis.CreateLayer(layer); err != nil {
		t.Fatalf("CreateLayer: %v", err)
	}
	f := &gis.Feature{LayerID: layer.ID, Label: "F1", Kind: gis.FeatureKindPoint, Lat: 10.8, Lng: 106.7, RadiusM: 100}
	if err := gis.CreateFeature(f); err != nil {
		t.Fatalf("CreateFeature: %v", err)
	}
	other := &gis.Layer{Name: "L2"}
	if err := gis.CreateLayer(other); err != nil {
		t.Fatalf("CreateLayer(other): %v", err)
	}

	base := time.Now()
	if _, err := computeGisAreaTimeline("no-such-layer", f.ID, base.Add(-time.Hour), base, 0); err == nil {
		t.Error("expected an error for an unknown layer id")
	}
	if _, err := computeGisAreaTimeline(layer.ID, "no-such-feature", base.Add(-time.Hour), base, 0); err == nil {
		t.Error("expected an error for an unknown feature id")
	}
	if _, err := computeGisAreaTimeline(other.ID, f.ID, base.Add(-time.Hour), base, 0); err == nil {
		t.Error("expected an error when featureID doesn't belong to layerID")
	}
}

func TestComputeGisStatsRejectsUnknownLayer(t *testing.T) {
	resetFlowCaptureDB(t)
	ensureGisInit(t)

	base := time.Now()
	if _, err := computeGisStats("no-such-layer", base.Add(-time.Hour), base, 0); err == nil {
		t.Error("expected an error for an unknown layer id, got nil")
	}
}

// TestComputeGisOutsideHotspotsExcludesMatchedScansAndFindsTheRest covers
// "những điểm không nằm trong bộ lọc GIS, sẽ được thống kê thành từng
// nhóm ... tương tự trang Gợi ý tuyến cần theo dõi TTI" — scans that DO
// fall inside the layer's own feature zone must never surface here (they
// already have their own row via computeGisStats), while scans elsewhere
// group up exactly like computeHotspots would on its own.
func TestComputeGisOutsideHotspotsExcludesMatchedScansAndFindsTheRest(t *testing.T) {
	resetFlowCaptureDB(t)
	ensureGisInit(t)
	ensureTravelTimeInit(t)

	layer := &gis.Layer{Name: "28 điểm nguy cơ ùn tắc"}
	if err := gis.CreateLayer(layer); err != nil {
		t.Fatalf("CreateLayer: %v", err)
	}
	zone := &gis.Feature{LayerID: layer.ID, Label: "Ngã tư A", Kind: gis.FeatureKindPoint, Lat: 10.80, Lng: 106.70, RadiusM: 150}
	if err := gis.CreateFeature(zone); err != nil {
		t.Fatalf("CreateFeature(zone): %v", err)
	}

	base := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	// Inside the GIS zone — congested, must be EXCLUDED from the outside list.
	for i := 0; i < 5; i++ {
		seedFlowScan(t, "Quận X", "Đường Trong Vùng", base.Add(time.Duration(i)*5*time.Minute),
			2.0, 8.0, 8.5, 10.80001, 106.70001, 10.80101, 106.70101)
	}
	// Far outside the zone — a different, named road, congested — must
	// appear in the outside list, grouped like a normal tti-suggest hotspot.
	for i := 0; i < 4; i++ {
		seedFlowScan(t, "Quận X", "Đường Ngoài Vùng", base.Add(time.Duration(i)*5*time.Minute),
			2.0, 8.0, 8.5, 10.90, 106.90, 10.901, 106.901)
	}

	report, err := computeGisOutsideHotspots(layer.ID, base.Add(-time.Hour), base.Add(time.Hour), 0, 0, 0, 0, 0, false)
	if err != nil {
		t.Fatalf("computeGisOutsideHotspots: %v", err)
	}
	if len(report.Hotspots) != 1 {
		t.Fatalf("expected exactly 1 outside hotspot, got %d: %+v", len(report.Hotspots), report.Hotspots)
	}
	h := report.Hotspots[0]
	if h.Description != "Đường Ngoài Vùng" {
		t.Errorf("Description = %q, want %q", h.Description, "Đường Ngoài Vùng")
	}
	if h.ScanCount != 4 {
		t.Errorf("ScanCount = %d, want 4 (only the outside-zone scans)", h.ScanCount)
	}

	// Sanity check: the SAME window's computeGisStats must show the inside
	// scans counted on the zone's own row — confirming the two lists are
	// disjoint, not that the outside query simply saw no data at all.
	stats, err := computeGisStats(layer.ID, base.Add(-time.Hour), base.Add(time.Hour), 0)
	if err != nil {
		t.Fatalf("computeGisStats: %v", err)
	}
	if len(stats.Areas) != 1 || stats.Areas[0].ScanCount != 5 {
		t.Fatalf("expected the zone's own row to show ScanCount=5, got %+v", stats.Areas)
	}
}

func TestComputeGisOutsideHotspotsRejectsUnknownLayer(t *testing.T) {
	resetFlowCaptureDB(t)
	ensureGisInit(t)
	ensureTravelTimeInit(t)

	base := time.Now()
	if _, err := computeGisOutsideHotspots("no-such-layer", base.Add(-time.Hour), base, 0, 0, 0, 0, 0, false); err == nil {
		t.Error("expected an error for an unknown layer id, got nil")
	}
}

// "Số lần xuất hiện theo khu vực": one collection cycle in which several
// links of the same GIS zone are congested counts ONCE per zone
// (ZoneCongestedCount), while the per-link count (CongestedCount) keeps
// counting every link. The cycle's regions are scanned seconds apart (one
// flow_scans row each) and must still fold into one cycle.
func TestComputeGisStatsCountsOncePerCyclePerZone(t *testing.T) {
	resetFlowCaptureDB(t)
	ensureGisInit(t)
	prevGap := flowCycleGap
	flowCycleGap = func() time.Duration { return 7*time.Minute + 30*time.Second }
	defer func() { flowCycleGap = prevGap }()

	layer := &gis.Layer{Name: "28 điểm"}
	if err := gis.CreateLayer(layer); err != nil {
		t.Fatalf("CreateLayer: %v", err)
	}
	zone := &gis.Feature{LayerID: layer.ID, Label: "Khu 1", Kind: gis.FeatureKindPoint, Lat: 10.80, Lng: 106.70, RadiusM: 150}
	if err := gis.CreateFeature(zone); err != nil {
		t.Fatalf("CreateFeature: %v", err)
	}

	in := func(at time.Time, region, road string, congested bool) {
		speed, jf := 7.5, 2.0
		if congested {
			speed, jf = 2.0, 8.5
		}
		seedFlowScan(t, region, road, at, speed, 8.0, jf, 10.80001, 106.70001, 10.80101, 106.70101)
	}
	base := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)
	// Cycle 1 (08:00): 3 links, all congested — two from region R1, one from R2 (20 s later).
	in(base, "R1", "Đường 1", true)
	in(base, "R1", "Đường 2", true)
	in(base.Add(20*time.Second), "R2", "Đường 3", true)
	// Cycle 2 (08:30): 3 links, only one congested.
	in(base.Add(30*time.Minute), "R1", "Đường 1", true)
	in(base.Add(30*time.Minute), "R1", "Đường 2", false)
	in(base.Add(30*time.Minute+20*time.Second), "R2", "Đường 3", false)
	// Cycle 3 (09:00): nothing congested.
	in(base.Add(time.Hour), "R1", "Đường 1", false)
	in(base.Add(time.Hour), "R1", "Đường 2", false)

	from, to := base.Add(-time.Hour), base.Add(2*time.Hour)
	stats, err := computeGisStats(layer.ID, from, to, 0)
	if err != nil {
		t.Fatalf("computeGisStats: %v", err)
	}
	a := stats.Areas[0]
	if a.ScanCount != 8 || a.CongestedCount != 4 {
		t.Errorf("per-link counts = %d scans / %d congested, want 8 / 4", a.ScanCount, a.CongestedCount)
	}
	if a.ZoneScanCount != 3 || a.ZoneCongestedCount != 2 {
		t.Errorf("per-zone counts = %d scans / %d congested, want 3 / 2", a.ZoneScanCount, a.ZoneCongestedCount)
	}

	tl, err := computeGisAreaTimeline(layer.ID, zone.ID, from, to, 0)
	if err != nil {
		t.Fatalf("computeGisAreaTimeline: %v", err)
	}
	// 08:00Z = 15:00 Vietnam → slot 30; 08:30Z = 15:30 → slot 31.
	if s := tl.Slots[30]; s.Count != 3 || s.ZoneCount != 1 {
		t.Errorf("slot 30 count/zoneCount = %d/%d, want 3/1", s.Count, s.ZoneCount)
	}
	if s := tl.Slots[31]; s.Count != 1 || s.ZoneCount != 1 {
		t.Errorf("slot 31 count/zoneCount = %d/%d, want 1/1", s.Count, s.ZoneCount)
	}
	if bd := tl.Slots[30].ByDay; len(bd) != 1 || bd[0].Count != 3 || bd[0].ZoneCount != 1 {
		t.Errorf("slot 30 byDay = %+v, want one day with 3/1", bd)
	}
	var day *GisAreaTimelineDay
	for i := range tl.Days {
		if tl.Days[i].Date == "2026-12-05" {
			day = &tl.Days[i]
		}
	}
	if day == nil || day.Count != 4 || day.ZoneCount != 2 {
		t.Errorf("day 2026-12-05 = %+v, want count 4 / zoneCount 2", day)
	}
}

// The Thống kê "ngoài danh sách GIS" charts: a road that has rows both inside
// a GIS zone and outside it must chart ONLY its outside rows (exactly what the
// outside list counted), with a zero-filled per-day series.
func TestComputeGisOutsideTimelineChartsOnlyOutsideRows(t *testing.T) {
	resetFlowCaptureDB(t)
	ensureGisInit(t)
	prevGap := flowCycleGap
	flowCycleGap = func() time.Duration { return 7*time.Minute + 30*time.Second }
	defer func() { flowCycleGap = prevGap }()

	layer := &gis.Layer{Name: "28 điểm"}
	if err := gis.CreateLayer(layer); err != nil {
		t.Fatalf("CreateLayer: %v", err)
	}
	zone := &gis.Feature{LayerID: layer.ID, Label: "Khu 1", Kind: gis.FeatureKindPoint, Lat: 10.80, Lng: 106.70, RadiusM: 150}
	if err := gis.CreateFeature(zone); err != nil {
		t.Fatalf("CreateFeature: %v", err)
	}

	base := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC) // 15:00 Vietnam → slot 30
	for i := 0; i < 3; i++ {
		at := base.Add(time.Duration(i) * 30 * time.Minute)
		// the same road, first point INSIDE the zone — must not be charted
		seedFlowScan(t, "Quận X", "Đường Dài", at, 2.0, 8.0, 8.5, 10.80001, 106.70001, 10.80101, 106.70101)
		// the same road, first point far OUTSIDE — charted (2 links per scan)
		seedFlowScan(t, "Quận X", "Đường Dài", at, 2.0, 8.0, 8.5, 10.90, 106.90, 10.901, 106.901)
		seedFlowScan(t, "Quận X", "Đường Dài", at.Add(10*time.Second), 2.0, 8.0, 8.5, 10.9001, 106.9001, 10.9011, 106.9011)
	}

	from, to := base.Add(-time.Hour), base.Add(24*time.Hour)
	rep, err := computeGisOutsideHotspots(layer.ID, from, to, 0, 0, 0, 0, 0, false)
	if err != nil || len(rep.Hotspots) != 1 {
		t.Fatalf("outside hotspots = %+v, err %v; want exactly 1", rep, err)
	}
	h := rep.Hotspots[0]

	tl, err := computeGisOutsideTimeline(layer.ID, h.RegionName, h.Key, from, to, 0, 0)
	if err != nil {
		t.Fatalf("computeGisOutsideTimeline: %v", err)
	}
	total, zoneTotal := 0, 0
	for _, s := range tl.Slots {
		total += s.Count
		zoneTotal += s.ZoneCount
	}
	if total != h.CongestedCount || total != 6 {
		t.Errorf("charted %d congested rows, hotspot list says %d, want 6 (the inside rows must be excluded)", total, h.CongestedCount)
	}
	if zoneTotal != 3 {
		t.Errorf("per-cycle total = %d, want 3 (one per scan cycle)", zoneTotal)
	}
	if len(tl.Days) < 2 || tl.Days[0].Date != "2026-12-05" {
		t.Fatalf("days = %+v, want a zero-filled series starting 2026-12-05", tl.Days)
	}
	if tl.Days[0].Count != 6 || tl.Days[0].ZoneCount != 3 || tl.Days[0].ReadingCount != 6 {
		t.Errorf("day 1 = %+v, want count 6 / zoneCount 3 / readings 6", tl.Days[0])
	}
	if _, err := computeGisOutsideTimeline("nope", h.RegionName, h.Key, from, to, 0, 0); err == nil {
		t.Error("want an error for an unknown layer")
	}
}

// "Xuất Excel": the workbook has the table's columns, numbers as numbers, and
// the table's own sort order.
func TestBuildStatsExportFlowMatchesTable(t *testing.T) {
	resetFlowCaptureDB(t)
	ensureGisInit(t)
	prevGap := flowCycleGap
	flowCycleGap = func() time.Duration { return 7*time.Minute + 30*time.Second }
	defer func() { flowCycleGap = prevGap }()

	layer := &gis.Layer{Name: "28 điểm"}
	if err := gis.CreateLayer(layer); err != nil {
		t.Fatal(err)
	}
	for i, lat := range []float64{10.80, 10.90} {
		if err := gis.CreateFeature(&gis.Feature{LayerID: layer.ID, Label: fmt.Sprintf("Khu %d", i+1), Kind: gis.FeatureKindPoint, Lat: lat, Lng: 106.70, RadiusM: 150}); err != nil {
			t.Fatal(err)
		}
	}
	base := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)
	// Khu 1: 1 congested link in 1 cycle; Khu 2: 2 congested links in each of 2 cycles.
	seedFlowScan(t, "R", "Đường 1", base, 2.0, 8.0, 8.5, 10.80001, 106.70001, 10.80101, 106.70101)
	for c := 0; c < 2; c++ {
		at := base.Add(time.Duration(c) * 30 * time.Minute)
		seedFlowScan(t, "R", "Đường 2", at, 2.0, 8.0, 8.5, 10.90001, 106.70001, 10.90101, 106.70101)
		seedFlowScan(t, "R", "Đường 3", at, 2.0, 8.0, 8.5, 10.90002, 106.70002, 10.90102, 106.70102)
	}
	from, to := base.Add(-time.Hour), base.Add(2*time.Hour)

	f, err := buildStatsExport(false, layer.ID, from, to, 0, "zoneCongestedCount", true)
	if err != nil {
		t.Fatalf("buildStatsExport: %v", err)
	}
	defer f.Close()
	rows, err := f.GetRows("Thống kê")
	if err != nil {
		t.Fatal(err)
	}
	// rows: title, (min TTI line absent when 0 → blank), blank, header, data…
	var data [][]string
	for i, r := range rows {
		if len(r) > 0 && r[0] == "Tên khu vực" {
			data = rows[i+1:]
			if got := r[1]; got != "Số lần ùn (theo khu vực)" {
				t.Errorf("header col 2 = %q", got)
			}
		}
	}
	if len(data) != 2 {
		t.Fatalf("want 2 data rows, got %d: %v", len(data), rows)
	}
	if data[0][0] != "Khu 2" || data[0][1] != "2" || data[0][2] != "4" {
		t.Errorf("first row (sorted by zone count desc) = %v, want Khu 2 / 2 / 4", data[0])
	}
	if data[1][0] != "Khu 1" || data[1][1] != "1" || data[1][2] != "1" {
		t.Errorf("second row = %v, want Khu 1 / 1 / 1", data[1])
	}
	// numbers are real numbers, not "5 lần" text
	if v, _ := f.GetCellType("Thống kê", "B5"); v != excelize.CellTypeNumber && v != excelize.CellTypeUnset {
		t.Errorf("B5 type = %v, want a number", v)
	}
	if _, err := buildStatsExport(false, "nope", from, to, 0, "", true); err == nil {
		t.Error("want an error for an unknown layer")
	}
}

func TestBuildStatsExportRoutingListsZonesWithoutRoutes(t *testing.T) {
	ensureGisInit(t)
	ensureTravelTimeInit(t)
	layer := &gis.Layer{Name: "Tuyến"}
	if err := gis.CreateLayer(layer); err != nil {
		t.Fatal(err)
	}
	if err := gis.CreateFeature(&gis.Feature{LayerID: layer.ID, Label: "Khu chưa gắn tuyến", Kind: gis.FeatureKindPoint, Lat: 10.8, Lng: 106.7, RadiusM: 100}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	f, err := buildStatsExport(true, layer.ID, now.Add(-24*time.Hour), now, 0, "tti", true)
	if err != nil {
		t.Fatalf("buildStatsExport: %v", err)
	}
	defer f.Close()
	rows, _ := f.GetRows("Thống kê")
	found := false
	for _, r := range rows {
		if len(r) > 1 && r[0] == "Khu chưa gắn tuyến" && r[1] == "0" {
			found = true
		}
	}
	if !found {
		t.Errorf("zone without routes missing from export: %v", rows)
	}
}
