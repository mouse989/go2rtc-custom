package traffic

import (
	"strings"
	"testing"
	"time"
)

func TestValidateHistoryRange(t *testing.T) {
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name     string
		from, to time.Time
		wantErr  bool
	}{
		{"zero from", time.Time{}, now, true},
		{"zero to", now, time.Time{}, true},
		{"to before from", now, now.Add(-time.Hour), true},
		{"span too wide", now, now.AddDate(0, 0, maxFlowHistoryRangeDays+1), true},
		{"valid 1 day", now, now.AddDate(0, 0, 1), false},
		{"valid exactly at cap", now, now.Add(maxFlowHistoryRangeDays * 24 * time.Hour), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validateHistoryRange(c.from, c.to)
			if (err != nil) != c.wantErr {
				t.Errorf("validateHistoryRange(%v, %v) err=%v, wantErr=%v", c.from, c.to, err, c.wantErr)
			}
		})
	}
}

func TestScanNearTimePerRegionPicksMostRecentAtOrBeforeTarget(t *testing.T) {
	resetFlowCaptureDB(t)
	setTestRegions(t, []Region{
		{Name: "Quận 1", Enabled: true},
		{Name: "Quận 3", Enabled: true},
	})

	t1 := time.Date(2026, 11, 20, 7, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)

	seedFlowScan(t, "Quận 1", "Đường A", t1, 2.0, 8.0, 8.5, 10.80, 106.70, 10.81, 106.71)
	seedFlowScan(t, "Quận 1", "Đường A", t2, 2.0, 8.0, 8.5, 10.80, 106.70, 10.81, 106.71)
	seedFlowScan(t, "Quận 1", "Đường A", t3, 2.0, 8.0, 8.5, 10.80, 106.70, 10.81, 106.71)
	seedFlowScan(t, "Quận 3", "Đường B", t2, 7.5, 8.0, 2.0, 10.90, 106.80, 10.91, 106.81)

	scans, err := scanNearTimePerRegion(t2)
	if err != nil {
		t.Fatalf("scanNearTimePerRegion: %v", err)
	}
	if len(scans) != 2 {
		t.Fatalf("expected 2 regions, got %d: %+v", len(scans), scans)
	}
	byRegion := map[string]FlowScanSummary{}
	for _, s := range scans {
		byRegion[s.RegionName] = s
	}
	wantQ1 := t2.Format(time.RFC3339)
	if byRegion["Quận 1"].ScannedAt != wantQ1 {
		t.Errorf("Quận 1 scannedAt = %q, want %q (not t3, which is after target)", byRegion["Quận 1"].ScannedAt, wantQ1)
	}
	if byRegion["Quận 3"].ScannedAt != wantQ1 {
		t.Errorf("Quận 3 scannedAt = %q, want %q", byRegion["Quận 3"].ScannedAt, wantQ1)
	}

	// Before any data exists at all: no rows for either region.
	before, err := scanNearTimePerRegion(t1.Add(-time.Hour))
	if err != nil {
		t.Fatalf("scanNearTimePerRegion (before any data): %v", err)
	}
	if len(before) != 0 {
		t.Errorf("expected no scans before any data exists, got %+v", before)
	}
}

func TestListFlowRoadsExcludesUnnamedAndOutOfRange(t *testing.T) {
	resetFlowCaptureDB(t)

	base := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	seedFlowScan(t, "Quận 1", "Đường A", base, 2.0, 8.0, 8.5, 10.80, 106.70, 10.81, 106.71)
	seedFlowScan(t, "Quận 1", "", base, 2.0, 8.0, 8.5, 10.82, 106.72, 10.83, 106.73) // unnamed — excluded
	seedFlowScan(t, "Quận 1", "Đường C (ngoài khoảng)", base.AddDate(0, 0, 10), 2.0, 8.0, 8.5, 10.84, 106.74, 10.85, 106.75)

	roads, err := listFlowRoads(base.Add(-time.Hour), base.Add(time.Hour))
	if err != nil {
		t.Fatalf("listFlowRoads: %v", err)
	}
	if len(roads) != 1 || roads[0].Description != "Đường A" {
		t.Fatalf("expected only Đường A in range, got %+v", roads)
	}

	if _, err := listFlowRoads(time.Time{}, base); err == nil {
		t.Error("expected error for zero from, got nil")
	}
}

func TestComputeRoadHourlyStatsFindsPeakSlotAndRespectsLevels(t *testing.T) {
	resetFlowCaptureDB(t)

	from := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)

	// 7h VN-local (00:00 UTC): congested (LOS reaches D/E/F range).
	seedFlowScan(t, "Quận 1", "Đường A", time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC),
		2.0, 8.0, 8.5, 10.80, 106.70, 10.81, 106.71)
	// 14h VN-local (07:00 UTC): free-flowing, never congested.
	seedFlowScan(t, "Quận 1", "Đường A", time.Date(2026, 11, 20, 7, 0, 0, 0, time.UTC),
		7.5, 8.0, 2.0, 10.80, 106.70, 10.81, 106.71)
	// A second, worse reading at 07:30 VN-local (00:30 UTC) — the NEXT
	// 30-minute slot, so it must not be merged into 07:00's slot.
	seedFlowScan(t, "Quận 1", "Đường A", time.Date(2026, 11, 20, 0, 30, 0, 0, time.UTC),
		1.0, 8.0, 9.5, 10.80, 106.70, 10.81, 106.71)

	report, err := computeRoadHourlyStats("Quận 1", "Đường A", from, to, []string{"D", "E", "F"})
	if err != nil {
		t.Fatalf("computeRoadHourlyStats: %v", err)
	}
	if len(report.Slots) != 48 || report.SlotMinutes != 30 {
		t.Fatalf("expected 48 half-hour slots, got %d (step %d)", len(report.Slots), report.SlotMinutes)
	}
	if report.Slots[14].Label != "07:00" || report.Slots[15].Label != "07:30" || report.Slots[47].Label != "23:30" {
		t.Errorf("bad slot labels: %q %q %q", report.Slots[14].Label, report.Slots[15].Label, report.Slots[47].Label)
	}
	s14, s15 := report.Slots[14], report.Slots[15]
	if s14.Count != 1 || s14.WorstCount != 1 || s14.WorstRate != 1.0 {
		t.Errorf("slot 07:00: %+v, want Count=1 WorstCount=1 WorstRate=1", s14)
	}
	if s15.Count != 1 || s15.WorstCount != 1 || s15.WorstRate != 1.0 {
		t.Errorf("slot 07:30: %+v, want Count=1 WorstCount=1 WorstRate=1", s15)
	}
	// Equal rates → the higher AvgTTI (the slower 07:30 reading) is the peak.
	if report.PeakSlot != 15 {
		t.Errorf("PeakSlot = %d, want 15 (07:30, same rate as 07:00 but higher TTI)", report.PeakSlot)
	}
	s28 := report.Slots[28] // 14:00 VN-local
	if s28.Count != 1 || s28.WorstCount != 0 {
		t.Errorf("slot 14:00: Count=%d WorstCount=%d, want 1/0 (free-flowing)", s28.Count, s28.WorstCount)
	}

	// Out-of-range validation still enforced here too.
	if _, err := computeRoadHourlyStats("Quận 1", "Đường A", to, from, []string{"D"}); err == nil {
		t.Error("expected error for to-before-from, got nil")
	}
	if _, err := computeRoadHourlyStats("Quận 1", "", from, to, []string{"D"}); err == nil {
		t.Error("expected error for empty description, got nil")
	}
}

// The hourly-stats map matches a clicked road back to the (region,
// description) pair /api/flowcapture/roads lists — so every geometry
// result must carry its own region name.
func TestBuildFlowLatestResponseStampsRegionName(t *testing.T) {
	resetFlowCaptureDB(t)
	setTestRegions(t, []Region{
		{Name: "Quận 1", Enabled: true},
		{Name: "Quận 3", Enabled: true},
	})
	base := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	for _, region := range []string{"Quận 1", "Quận 3"} {
		results, _, err := parseFlowResults([]byte(realSampleJSON))
		if err != nil {
			t.Fatalf("parseFlowResults: %v", err)
		}
		if err := recordFlowScan(region, base, "", 0, []byte(realSampleJSON), results); err != nil {
			t.Fatalf("recordFlowScan: %v", err)
		}
	}

	scans, err := latestFlowScanPerRegion()
	if err != nil {
		t.Fatalf("latestFlowScanPerRegion: %v", err)
	}
	resp := buildFlowLatestResponse(scans)
	if len(resp.Results) != 4 {
		t.Fatalf("expected 2 results from each of 2 regions, got %d", len(resp.Results))
	}
	perRegion := map[string]int{}
	for _, r := range resp.Results {
		if r.RegionName == "" {
			t.Fatalf("result %q has no regionName", r.Description)
		}
		perRegion[r.RegionName]++
	}
	if perRegion["Quận 1"] != 2 || perRegion["Quận 3"] != 2 {
		t.Fatalf("regionName not stamped per source region: %+v", perRegion)
	}
}

// A road seen earlier in the range but absent from the NEWEST scan must
// still get geometry (the map used to draw only the latest scan, so most
// roads in the picker had no line to click).
func TestListFlowRoadGeometriesCoversRoadsOutsideLatestScan(t *testing.T) {
	resetFlowCaptureDB(t)
	roadGeomMu.Lock()
	roadGeomCache = map[string][][2]float64{}
	roadGeomMu.Unlock()

	record := func(region string, at time.Time, name string) {
		raw := strings.ReplaceAll(realSampleJSON, "Duong Nguyen Thi Thap", name)
		results, _, err := parseFlowResults([]byte(raw))
		if err != nil {
			t.Fatalf("parseFlowResults: %v", err)
		}
		if err := recordFlowScan(region, at, "", 0, []byte(raw), results); err != nil {
			t.Fatalf("recordFlowScan: %v", err)
		}
	}
	base := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	record("Q1", base, "Đường Cũ")
	record("Q1", base.Add(time.Hour), "Đường Mới")
	record("Q3", base.Add(2*time.Hour), "Đường Cũ") // same name, other region

	res, err := listFlowRoadGeometries(base.Add(-time.Hour), base.Add(3*time.Hour))
	if err != nil {
		t.Fatalf("listFlowRoadGeometries: %v", err)
	}
	got := map[string]int{}
	for _, r := range res.Roads {
		got[r.RegionName+"|"+r.Description] = len(r.Points)
	}
	for _, k := range []string{"Q1|Đường Cũ", "Q1|Đường Mới", "Q3|Đường Cũ"} {
		if got[k] < 2 {
			t.Errorf("road %q has no geometry: %+v", k, got)
		}
	}
	if res.Missing != 0 || res.Partial {
		t.Errorf("Missing=%d Partial=%v, want 0/false", res.Missing, res.Partial)
	}
	// Second call is served from cache and gives the same answer.
	res2, err := listFlowRoadGeometries(base.Add(-time.Hour), base.Add(3*time.Hour))
	if err != nil || len(res2.Roads) != 3 {
		t.Fatalf("cached call: err=%v roads=%d", err, len(res2.Roads))
	}
	if _, err := listFlowRoadGeometries(time.Time{}, base); err == nil {
		t.Error("expected range validation error")
	}
}
