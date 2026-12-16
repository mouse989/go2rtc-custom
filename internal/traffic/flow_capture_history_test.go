package traffic

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/internal/trafficmetrics"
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

func TestListFlowRoadsIdentifiesSectionByNameAndFirstPoint(t *testing.T) {
	resetFlowCaptureDB(t)

	base := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	seedFlowScan(t, "Quận 1", "Đường A", base, 2.0, 8.0, 8.5, 10.80, 106.70, 10.81, 106.71)
	// Same name, same region, DIFFERENT physical section (other first point).
	seedFlowScan(t, "Quận 1", "Đường A", base, 2.0, 8.0, 8.5, 11.00, 106.60, 11.01, 106.61)
	// Same section seen again in a later scan — still ONE entry.
	seedFlowScan(t, "Quận 1", "Đường A", base.Add(10*time.Minute), 2.0, 8.0, 8.5, 10.80, 106.70, 10.81, 106.71)
	// Unnamed section: identified by its first point alone.
	seedFlowScan(t, "Quận 1", "", base, 2.0, 8.0, 8.5, 10.82, 106.72, 10.83, 106.73)
	// Out of the queried range.
	seedFlowScan(t, "Quận 1", "Đường C (ngoài khoảng)", base.AddDate(0, 0, 10), 2.0, 8.0, 8.5, 10.84, 106.74, 10.85, 106.75)

	roads, err := listFlowRoads(base.Add(-time.Hour), base.Add(time.Hour), nil)
	if err != nil {
		t.Fatalf("listFlowRoads: %v", err)
	}
	if len(roads) != 3 {
		t.Fatalf("expected 3 sections (2 x Đường A + 1 unnamed), got %+v", roads)
	}
	named := 0
	for _, r := range roads {
		if r.Description == "Đường A" {
			named++
		}
		if r.Description == "Đường C (ngoài khoảng)" {
			t.Errorf("out-of-range road listed: %+v", r)
		}
		if r.LengthM <= 0 {
			t.Errorf("section without length: %+v", r)
		}
	}
	if named != 2 {
		t.Errorf("same-named sections must stay separate, got %d: %+v", named, roads)
	}

	if _, err := listFlowRoads(time.Time{}, base, nil); err == nil {
		t.Error("expected error for zero from, got nil")
	}
}

// Two sections that share a name are analysed separately when the first
// point is given, and merged only in the legacy name-only mode.
func TestComputeRoadHourlyStatsSeparatesSameNamedSections(t *testing.T) {
	resetFlowCaptureDB(t)
	base := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC) // 07:00 VN
	// section 1: congested; section 2 (other place, same name): free flowing
	seedFlowScan(t, "Quận 1", "Đường A", base, 1.0, 8.0, 9.5, 10.80, 106.70, 10.81, 106.71)
	seedFlowScan(t, "Quận 1", "Đường A", base, 7.5, 8.0, 2.0, 11.00, 106.60, 11.01, 106.61)
	from, to := base.Add(-time.Hour), base.Add(time.Hour)
	lv := []string{"D", "E", "F"}

	lat1, lng1 := 10.80, 106.70
	r1, err := computeRoadHourlyStats("Quận 1", "Đường A", &lat1, &lng1, from, to, lv)
	if err != nil {
		t.Fatal(err)
	}
	if r1.Slots[14].Count != 1 || r1.Slots[14].WorstCount != 1 {
		t.Errorf("section 1 slot 07:00 = %+v, want Count=1 WorstCount=1", r1.Slots[14])
	}
	lat2, lng2 := 11.00, 106.60
	r2, _ := computeRoadHourlyStats("Quận 1", "Đường A", &lat2, &lng2, from, to, lv)
	if r2.Slots[14].Count != 1 || r2.Slots[14].WorstCount != 0 {
		t.Errorf("section 2 slot 07:00 = %+v, want Count=1 WorstCount=0", r2.Slots[14])
	}
	// Unnamed section selectable by its first point.
	seedFlowScan(t, "Quận 1", "", base, 1.0, 8.0, 9.5, 10.90, 106.80, 10.91, 106.81)
	lat3, lng3 := 10.90, 106.80
	r3, err := computeRoadHourlyStats("Quận 1", "", &lat3, &lng3, from, to, lv)
	if err != nil || r3.Slots[14].Count != 1 {
		t.Errorf("unnamed section: err=%v slot=%+v", err, r3.Slots[14])
	}
	// Legacy name-only mode merges both same-named sections.
	rAll, _ := computeRoadHourlyStats("Quận 1", "Đường A", nil, nil, from, to, lv)
	if rAll.Slots[14].Count != 2 {
		t.Errorf("name-only mode Count = %d, want 2", rAll.Slots[14].Count)
	}
	// lat without lng is rejected.
	if _, err := computeRoadHourlyStats("Quận 1", "Đường A", &lat1, nil, from, to, lv); err == nil {
		t.Error("expected error when only lat is given")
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

	report, err := computeRoadHourlyStats("Quận 1", "Đường A", nil, nil, from, to, []string{"D", "E", "F"})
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
	// Whole-range totals (what the TTI suggestion page also reports).
	tot := report.Total
	if tot.Count != 3 || tot.WorstCount != 2 || tot.MaxTTI < s14.MaxTTI || tot.MaxTTI < s15.MaxTTI {
		t.Errorf("Total = %+v, want Count=3 WorstCount=2 and MaxTTI >= every slot's", tot)
	}
	wantAvg := round2((s14.AvgTTI + s15.AvgTTI + report.Slots[28].AvgTTI) / 3)
	if d := tot.AvgTTI - wantAvg; d > 0.02 || d < -0.02 {
		t.Errorf("Total.AvgTTI = %v, want ≈ %v (mean over all 3 readings)", tot.AvgTTI, wantAvg)
	}
	s28 := report.Slots[28] // 14:00 VN-local
	if s28.Count != 1 || s28.WorstCount != 0 {
		t.Errorf("slot 14:00: Count=%d WorstCount=%d, want 1/0 (free-flowing)", s28.Count, s28.WorstCount)
	}

	// Out-of-range validation still enforced here too.
	if _, err := computeRoadHourlyStats("Quận 1", "Đường A", nil, nil, to, from, []string{"D"}); err == nil {
		t.Error("expected error for to-before-from, got nil")
	}
	if _, err := computeRoadHourlyStats("Quận 1", "", nil, nil, from, to, []string{"D"}); err == nil {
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

	var recordAt func(region string, at time.Time, name, shiftLat string)
	record := func(region string, at time.Time, name string) { recordAt(region, at, name, "") }
	recordAt = func(region string, at time.Time, name, shiftLat string) {
		raw := strings.ReplaceAll(realSampleJSON, "Duong Nguyen Thi Thap", name)
		if shiftLat != "" { // move the named road's first point → a different physical section
			raw = strings.ReplaceAll(raw, "10.73097", shiftLat)
		}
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
	record("Q3", base.Add(2*time.Hour), "Đường Cũ")                  // same name, other region
	recordAt("Q1", base.Add(30*time.Minute), "Đường Cũ", "10.55555") // same name+region, other place

	res, err := listFlowRoadGeometries(base.Add(-time.Hour), base.Add(3*time.Hour), nil)
	if err != nil {
		t.Fatalf("listFlowRoadGeometries: %v", err)
	}
	got := map[string]int{}
	for _, r := range res.Roads {
		got[fmt.Sprintf("%s|%s|%.5f", r.RegionName, r.Description, r.FirstLat)] = len(r.Points)
	}
	for _, k := range []string{"Q1|Đường Cũ|10.73097", "Q1|Đường Cũ|10.55555", "Q1|Đường Mới|10.73097", "Q3|Đường Cũ|10.73097"} {
		if got[k] < 2 {
			t.Errorf("section %q has no geometry: %+v", k, got)
		}
	}
	if res.Missing != 0 || res.Partial {
		t.Errorf("Missing=%d Partial=%v, want 0/false", res.Missing, res.Partial)
	}
	// Second call is served from cache and gives the same answer: 4 named
	// sections + the sample's unnamed one in each of the 2 regions.
	res2, err := listFlowRoadGeometries(base.Add(-time.Hour), base.Add(3*time.Hour), nil)
	if err != nil || len(res2.Roads) != 6 {
		t.Fatalf("cached call: err=%v roads=%d", err, len(res2.Roads))
	}
	if _, err := listFlowRoadGeometries(time.Time{}, base, nil); err == nil {
		t.Error("expected range validation error")
	}
}

// "Mức ùn tính" filters the road list (and the map's geometries) to the
// sections that reached one of the chosen LOS levels in the range.
func TestListFlowRoadsFiltersByLevels(t *testing.T) {
	resetFlowCaptureDB(t)
	roadGeomMu.Lock()
	roadGeomCache = map[string][][2]float64{}
	roadGeomMu.Unlock()

	base := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ { // congested 3 times
		seedFlowScan(t, "Quận 1", "Đường Ùn", base.Add(time.Duration(i)*5*time.Minute), 1.0, 8.0, 9.5, 10.80, 106.70, 10.81, 106.71)
	}
	seedFlowScan(t, "Quận 1", "Đường Thoáng", base, 7.5, 8.0, 2.0, 10.90, 106.80, 10.91, 106.81)
	from, to := base.Add(-time.Hour), base.Add(time.Hour)

	all, err := listFlowRoads(from, to, nil)
	if err != nil || len(all) != 2 {
		t.Fatalf("no filter: err=%v roads=%+v", err, all)
	}
	for _, r := range all {
		if r.LevelCount != r.ScanCount {
			t.Errorf("no filter: LevelCount %d should equal ScanCount %d", r.LevelCount, r.ScanCount)
		}
	}
	got, err := listFlowRoads(from, to, []string{"d", "E", "f", "zz"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Description != "Đường Ùn" || got[0].ScanCount != 3 || got[0].LevelCount != 3 {
		t.Fatalf("D/E/F filter: want only Đường Ùn with 3/3, got %+v", got)
	}
	geo, err := listFlowRoadGeometries(from, to, []string{"D", "E", "F"})
	// The seeded scans carry no raw geometry ("{}"), so the congested road is
	// reported Missing — but the free-flowing one must not be considered at all.
	if err != nil || geo.Missing != 1 || geo.Partial || len(geo.Roads) != 0 {
		t.Fatalf("geometry filter: want Missing=1 (only Đường Ùn considered), got err=%v %+v", err, geo)
	}
}

// The LOS ↔ TTI thresholds come from the admin's LOS table: changing a level's
// boundary (or renaming levels) must change what "mức F" means for the Flow
// statistics filter, the hourly stats and the default minimum TTI.
func TestFlowLevelFilterFollowsAdminLOSConfig(t *testing.T) {
	resetFlowCaptureDB(t)
	base := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	// TTI of these readings under the default formula is what it is; read it back.
	seedFlowScan(t, "Quận 1", "Đường X", base, 1.0, 8.0, 9.5, 10.80, 106.70, 10.81, 106.71)
	var tti float64
	if err := flowCaptureDB.QueryRow(`SELECT tti_fused FROM flow_segments WHERE sub_index = -1`).Scan(&tti); err != nil || tti < 2 {
		t.Fatalf("seed TTI = %v (err %v), want a clearly congested value", tti, err)
	}
	from, to := base.Add(-time.Hour), base.Add(time.Hour)
	mk := func(fMin float64) trafficmetrics.Config {
		c := trafficmetrics.GetConfig()
		c.LOSLevels = []trafficmetrics.LOSLevel{
			{Label: "A", TTIMin: 1.0, Color: "#00E676"}, {Label: "B", TTIMin: 1.5, Color: "#64DD17"},
			{Label: "D", TTIMin: 2.0, Color: "#FFC107"}, {Label: "F", TTIMin: fMin, Color: "#D50000"},
		}
		return c
	}

	// F starts above this reading → it is not an F reading.
	restore := trafficmetrics.SetConfigForTest(mk(tti + 1))
	roads, err := listFlowRoads(from, to, []string{"F"})
	if err != nil || len(roads) != 0 {
		t.Fatalf("F boundary above the reading: want no roads, got %+v (err %v)", roads, err)
	}
	rep, err := computeRoadHourlyStats("Quận 1", "Đường X", nil, nil, from, to, []string{"F"})
	if err != nil || rep.Total.WorstCount != 0 {
		t.Fatalf("hourly: want WorstCount 0, got %+v (err %v)", rep, err)
	}
	// …but it IS a D reading (between D and F boundaries).
	if roads, _ := listFlowRoads(from, to, []string{"D"}); len(roads) != 1 {
		t.Errorf("D band should contain the reading, got %+v", roads)
	}
	restore()

	// F boundary moved BELOW the reading → now an F reading, with no rescan.
	restore = trafficmetrics.SetConfigForTest(mk(tti - 0.5))
	defer restore()
	if roads, _ := listFlowRoads(from, to, []string{"F"}); len(roads) != 1 {
		t.Fatalf("F boundary below the reading: want 1 road, got %+v", roads)
	}
	rep, _ = computeRoadHourlyStats("Quận 1", "Đường X", nil, nil, from, to, []string{"F"})
	if rep.Total.WorstCount != 1 || len(rep.LevelBands) != 1 || rep.LevelBands[0].Label != "F" || rep.LevelBands[0].TTIMax != nil {
		t.Errorf("hourly under moved boundary: %+v", rep)
	}
	// Level "E" does not exist in this table → dropped; nothing valid → error.
	if _, err := computeRoadHourlyStats("Quận 1", "Đường X", nil, nil, from, to, []string{"E"}); err == nil {
		t.Error("expected error for a level missing from the admin table")
	}
	// Default minimum TTI = the configured "D" boundary (2.0 here), not a constant.
	if got := defaultHotspotMinTTI(); got != 2.0 {
		t.Errorf("defaultHotspotMinTTI = %v, want 2.0 (configured D)", got)
	}
	if got := congestedLevelLabels(); len(got) != 2 || got[0] != "D" || got[1] != "F" {
		t.Errorf("congestedLevelLabels = %v, want [D F]", got)
	}
}
