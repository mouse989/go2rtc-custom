package traffic

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/internal/gis"
	"github.com/AlexxIT/go2rtc/internal/traveltime"
)

// writeTravelLogDay writes one day's travel-time log fixture. Each test must
// use its own date: traveltime caches closed past days in memory forever.
func writeTravelLogDay(t *testing.T, date string, entries []traveltime.LogEntry) {
	t.Helper()
	dir := filepath.Join(ttTestDir, "travel_logs")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(dir, date+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	for _, e := range entries {
		if err := enc.Encode(e); err != nil {
			t.Fatal(err)
		}
	}
}

func logEntry(routeID string, at time.Time, dur, base int) traveltime.LogEntry {
	return traveltime.LogEntry{
		Timestamp: at.UTC().Format(time.RFC3339Nano), RouteID: routeID,
		DurationSec: dur, BaseSec: base, LengthM: 1000,
		TTI: float64(dur) / float64(base),
	}
}

func TestComputeGisRoutingStatsAggregatesZoneFromLinkedRoutes(t *testing.T) {
	ensureTravelTimeInit(t)
	ensureGisInit(t)

	layer := &gis.Layer{Name: "28 khu vực UTGT (routing)"}
	if err := gis.CreateLayer(layer); err != nil {
		t.Fatal(err)
	}
	zoneA := &gis.Feature{LayerID: layer.ID, Label: "Tuyến A", Kind: gis.FeatureKindSegment,
		Line: [][2]float64{{106.70, 10.80}, {106.71, 10.80}}, RadiusM: 50}
	zoneB := &gis.Feature{LayerID: layer.ID, Label: "Tuyến B (chưa có tuyến)", Kind: gis.FeatureKindSegment,
		Line: [][2]float64{{106.80, 10.90}, {106.81, 10.90}}, RadiusM: 50}
	for _, f := range []*gis.Feature{zoneA, zoneB} {
		if err := gis.CreateFeature(f); err != nil {
			t.Fatal(err)
		}
	}

	mk := func(name, dir string, linked bool) *traveltime.Route {
		r := &traveltime.Route{Name: name, Origin: "10.8,106.7", Destination: "10.8,106.71", Direction: dir}
		if linked {
			r.GisLayerID, r.GisFeatureID, r.Source = layer.ID, zoneA.ID, traveltime.RouteSourceGisAuto
		}
		created, err := traveltime.CreateRoute(r)
		if err != nil {
			t.Fatal(err)
		}
		return created
	}
	r1 := mk("A thuận", traveltime.RouteDirForward, true)
	r2 := mk("A ngược", traveltime.RouteDirReverse, true)
	r3 := mk("Không thuộc khu vực", "", false)

	c1 := time.Date(2026, 3, 10, 8, 0, 0, 0, vnLocation)
	c2 := time.Date(2026, 3, 10, 8, 10, 0, 0, vnLocation)
	writeTravelLogDay(t, "2026-03-10", []traveltime.LogEntry{
		logEntry(r1.ID, c1, 120, 100), // 1.2
		logEntry(r2.ID, c1, 300, 100), // 3.0 → zone cycle 420/200 = 2.1, congested
		logEntry(r3.ID, c1, 900, 100), // unlinked — ignored
		logEntry(r1.ID, c2, 100, 100),
		logEntry(r2.ID, c2, 100, 100), // zone cycle 1.0
	})

	from := time.Date(2026, 3, 10, 0, 0, 0, 0, vnLocation)
	to := time.Date(2026, 3, 10, 23, 59, 59, 0, vnLocation)
	report, err := computeGisRoutingStats(layer.ID, from, to, 0)
	if err != nil {
		t.Fatalf("computeGisRoutingStats: %v", err)
	}
	if len(report.Areas) != 2 {
		t.Fatalf("expected 2 areas, got %d", len(report.Areas))
	}
	var a, b *GisRoutingAreaStat
	for i := range report.Areas {
		switch report.Areas[i].FeatureID {
		case zoneA.ID:
			a = &report.Areas[i]
		case zoneB.ID:
			b = &report.Areas[i]
		}
	}
	if a.RouteCount != 2 || a.CycleCount != 2 || a.CongestedCount != 1 {
		t.Errorf("zone A counts = routes %d cycles %d congested %d, want 2/2/1", a.RouteCount, a.CycleCount, a.CongestedCount)
	}
	if a.TTI != 1.55 { // (120+300+100+100)/(4×100)
		t.Errorf("zone A TTI = %v, want 1.55 (ratio of sums)", a.TTI)
	}
	if a.LOSLabel == "" || a.LastSeenAt == "" || a.AvgDurationSec != 310 {
		t.Errorf("zone A LOS/lastSeen/avgDuration = %q/%q/%v", a.LOSLabel, a.LastSeenAt, a.AvgDurationSec)
	}
	routeTTI := map[string]float64{}
	for _, rs := range a.Routes {
		routeTTI[rs.RouteID] = rs.TTI
	}
	if routeTTI[r1.ID] != 1.1 || routeTTI[r2.ID] != 2.0 {
		t.Errorf("component route TTIs = %v, want r1 1.1 / r2 2.0", routeTTI)
	}
	if b.RouteCount != 0 || b.LOSLabel != "" || b.CycleCount != 0 {
		t.Errorf("zone without routes should be empty, got %+v", b)
	}

	// Zone timeline: both cycles land in slot 16 (08:00-08:30).
	tl, err := computeGisRoutingTimeline(layer.ID, zoneA.ID, "", -1, from, to, 0)
	if err != nil {
		t.Fatalf("computeGisRoutingTimeline: %v", err)
	}
	s := tl.Slots[16]
	if s.ReadingCount != 2 || s.Count != 1 || s.AvgTTI != 1.55 || len(s.ByDay) != 1 {
		t.Errorf("slot 16 = %+v, want 2 readings / 1 congested / TTI 1.55", s)
	}
	if len(tl.Days) != 1 || tl.Days[0].Count != 1 || tl.Days[0].AvgTTI != 1.55 {
		t.Errorf("days = %+v", tl.Days)
	}

	// Single component route.
	tl1, err := computeGisRoutingTimeline(layer.ID, zoneA.ID, r1.ID, -1, from, to, 0)
	if err != nil {
		t.Fatalf("route timeline: %v", err)
	}
	if tl1.Label != r1.Name || tl1.Slots[16].AvgTTI != 1.1 || tl1.Slots[16].Count != 0 {
		t.Errorf("route timeline = label %q slot16 %+v", tl1.Label, tl1.Slots[16])
	}
	if _, err := computeGisRoutingTimeline(layer.ID, zoneA.ID, r3.ID, -1, from, to, 0); err == nil {
		t.Error("a route not linked to the zone must be rejected")
	}
}
