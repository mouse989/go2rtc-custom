package traffic

import (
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

func TestComputeGisStatsRejectsUnknownLayer(t *testing.T) {
	resetFlowCaptureDB(t)
	ensureGisInit(t)

	base := time.Now()
	if _, err := computeGisStats("no-such-layer", base.Add(-time.Hour), base, 0); err == nil {
		t.Error("expected an error for an unknown layer id, got nil")
	}
}
