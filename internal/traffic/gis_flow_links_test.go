package traffic

import (
	"fmt"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/internal/gis"
)

// flowRawJSON builds a provider-shaped traffic/flow response with the given
// named roads, each a polyline of [lat,lng] points.
func flowRawJSON(roads map[string][][2]float64) []byte {
	s := `{"sourceUpdated":"x","results":[`
	first := true
	for name, pts := range roads {
		if !first {
			s += ","
		}
		first = false
		s += fmt.Sprintf(`{"location":{"description":%q,"length":1000,"shape":{"links":[{"length":1000,"points":[`, name)
		for i, p := range pts {
			if i > 0 {
				s += ","
			}
			s += fmt.Sprintf(`{"lat":%f,"lng":%f}`, p[0], p[1])
		}
		s += `]}]}},"currentFlow":{"speed":2,"freeFlow":8,"jamFactor":8.5}}`
	}
	return []byte(s + "]}")
}

func seedFlowLinkScan(t *testing.T, at time.Time, roads map[string][][2]float64) {
	t.Helper()
	raw := flowRawJSON(roads)
	results, _, err := parseFlowResults(raw)
	if err != nil {
		t.Fatalf("parseFlowResults: %v", err)
	}
	for i := range results { // recordFlowScan stores first/last from Links; add the TTI inputs
		results[i].SpeedMps, results[i].FreeFlowMps, results[i].JamFactor = 2, 8, 8.5
	}
	if err := recordFlowScan("Quận X", at, "", len(raw), raw, results); err != nil {
		t.Fatalf("recordFlowScan: %v", err)
	}
}

// The user's case: a road runs A→B→C, the GIS segment only covers A–B. The
// whole link is counted in the zone (first point inside), so the map must
// draw A–B inside AND B–C outside, and report the outside stretch.
func TestComputeGisFlowLinksSplitsLinkIntoInsideAndOutsideStretches(t *testing.T) {
	resetFlowCaptureDB(t)
	ensureGisInit(t)

	layer := &gis.Layer{Name: "Tuyến"}
	if err := gis.CreateLayer(layer); err != nil {
		t.Fatal(err)
	}
	// Zone: A(10.8000,106.700) → B(10.8000,106.710) ≈ 1.09 km, 40 m buffer.
	zone := &gis.Feature{LayerID: layer.ID, Label: "A-B", Kind: gis.FeatureKindSegment, RadiusM: 40,
		Line: [][2]float64{{106.700, 10.8000}, {106.710, 10.8000}}}
	if err := gis.CreateFeature(zone); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		seedFlowLinkScan(t, base.Add(time.Duration(i)*5*time.Minute), map[string][][2]float64{
			// A → B → C: C is 1.09 km past B, outside the zone.
			"Đường ABC": {{10.8000, 106.700}, {10.8000, 106.710}, {10.8000, 106.720}},
			// Far away — must not appear at all.
			"Đường Xa": {{10.9000, 106.900}, {10.9000, 106.910}},
		})
	}

	rep, err := computeGisFlowLinks(layer.ID, base.Add(-time.Hour), base.Add(time.Hour), 0)
	if err != nil {
		t.Fatalf("computeGisFlowLinks: %v", err)
	}
	if len(rep.Links) != 1 {
		t.Fatalf("want exactly 1 link (the far road must be dropped), got %d: %+v", len(rep.Links), rep.Links)
	}
	l := rep.Links[0]
	if l.Description != "Đường ABC" || l.ScanCount != 3 {
		t.Errorf("link = %q scans=%d", l.Description, l.ScanCount)
	}
	if l.FeatureID != zone.ID {
		t.Errorf("FeatureID = %q, want the zone (first point inside)", l.FeatureID)
	}
	if len(l.ZoneIDs) != 1 || l.ZoneIDs[0] != zone.ID {
		t.Errorf("ZoneIDs = %v", l.ZoneIDs)
	}
	if len(l.Pieces) != 2 || !l.Pieces[0].Inside || l.Pieces[1].Inside {
		t.Fatalf("want [inside, outside] pieces, got %+v", l.Pieces)
	}
	// inside ≈ A..B (+ the 40 m buffer past B) ≈ 1.1–1.15 km; outside ≈ the rest.
	if l.InsideM < 1050 || l.InsideM > 1200 {
		t.Errorf("InsideM = %v, want ≈ 1.1 km", l.InsideM)
	}
	if l.OutsideM < 1000 || l.OutsideM > 1150 {
		t.Errorf("OutsideM = %v, want ≈ 1.05 km (B–C beyond the buffer)", l.OutsideM)
	}
	// pieces touch: the inside piece ends where the outside one starts.
	in, out := l.Pieces[0].Line, l.Pieces[1].Line
	if in[len(in)-1] != out[0] {
		t.Errorf("pieces don't join: %v vs %v", in[len(in)-1], out[0])
	}
	if l.AvgTTI <= 0 || l.LOSLabel == "" {
		t.Errorf("stats missing: tti=%v los=%q", l.AvgTTI, l.LOSLabel)
	}
}

// A road that only passes THROUGH the zone (first point outside) is drawn
// with outside / inside / outside pieces, though the zone table (first-point
// rule) doesn't count it.
func TestComputeGisFlowLinksThroughRoadHasOutsideEnds(t *testing.T) {
	resetFlowCaptureDB(t)
	ensureGisInit(t)

	layer := &gis.Layer{Name: "Điểm"}
	if err := gis.CreateLayer(layer); err != nil {
		t.Fatal(err)
	}
	zone := &gis.Feature{LayerID: layer.ID, Label: "Ngã tư", Kind: gis.FeatureKindPoint, Lat: 10.8000, Lng: 106.710, RadiusM: 150}
	if err := gis.CreateFeature(zone); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	seedFlowLinkScan(t, base, map[string][][2]float64{
		"Đường Xuyên": {{10.8000, 106.700}, {10.8000, 106.720}},
	})
	rep, err := computeGisFlowLinks(layer.ID, base.Add(-time.Hour), base.Add(time.Hour), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Links) != 1 {
		t.Fatalf("want 1 link, got %d", len(rep.Links))
	}
	l := rep.Links[0]
	if l.FeatureID != "" {
		t.Errorf("FeatureID = %q, want empty (first point is outside; the table doesn't count it)", l.FeatureID)
	}
	if len(l.Pieces) != 3 || l.Pieces[0].Inside || !l.Pieces[1].Inside || l.Pieces[2].Inside {
		t.Fatalf("want [out, in, out], got %+v", l.Pieces)
	}
	if l.InsideM < 280 || l.InsideM > 320 {
		t.Errorf("InsideM = %v, want ≈ 300 m (the circle's diameter)", l.InsideM)
	}
}

func TestComputeGisFlowLinksRejectsUnknownLayer(t *testing.T) {
	resetFlowCaptureDB(t)
	ensureGisInit(t)
	now := time.Now()
	if _, err := computeGisFlowLinks("nope", now.Add(-time.Hour), now, 0); err == nil {
		t.Fatal("want an error for an unknown layer")
	}
}

// One Flow road drawn on the map charts all of its rows (inside and outside
// the GIS), and only its own — a named road by description, an unnamed one by
// its first point.
func TestComputeFlowLinkTimelineChartsOnlyThatRoad(t *testing.T) {
	resetFlowCaptureDB(t)
	base := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC) // 15:00 Vietnam → slot 30
	for i := 0; i < 3; i++ {
		at := base.Add(time.Duration(i) * 30 * time.Minute)
		seedFlowScan(t, "Quận X", "Đường A", at, 2.0, 8.0, 8.5, 10.80, 106.70, 10.81, 106.71)
		seedFlowScan(t, "Quận X", "Đường B", at, 2.0, 8.0, 8.5, 10.90, 106.90, 10.91, 106.91)
		seedFlowScan(t, "Quận X", "", at, 2.0, 8.0, 8.5, 10.95, 106.95, 10.96, 106.96)
		seedFlowScan(t, "Quận Y", "Đường A", at, 2.0, 8.0, 8.5, 10.80, 106.70, 10.81, 106.71) // other region
	}
	from, to := base.Add(-time.Hour), base.Add(24*time.Hour)
	sum := func(tl *HotspotTimeline) (n int) {
		for _, s := range tl.Slots {
			n += s.Count
		}
		return
	}

	named, err := computeFlowLinkTimeline("Quận X", "Đường A", 0, 0, from, to, 0)
	if err != nil {
		t.Fatal(err)
	}
	if sum(named) != 3 || len(named.Days) < 2 || named.Days[0].Count != 3 {
		t.Errorf("named road: %d congested rows, days %+v; want 3 (not the other roads / region)", sum(named), named.Days)
	}
	unnamed, err := computeFlowLinkTimeline("Quận X", "", 10.95, 106.95, from, to, 0)
	if err != nil {
		t.Fatal(err)
	}
	if sum(unnamed) != 3 {
		t.Errorf("unnamed road: %d congested rows, want 3", sum(unnamed))
	}
	if _, err := computeFlowLinkTimeline("", "Đường A", 0, 0, from, to, 0); err == nil {
		t.Error("want an error without a region")
	}
	if _, err := computeFlowLinkTimeline("Quận X", "", 0, 0, from, to, 0); err == nil {
		t.Error("want an error with neither a description nor a first point")
	}
}

// Two physically different sections can share a street name: they must be two
// links (own stats, own geometry) and their charts must not mix.
func TestSameNamedSectionsStayDistinctLinksAndTimelines(t *testing.T) {
	resetFlowCaptureDB(t)
	ensureGisInit(t)

	layer := &gis.Layer{Name: "Điểm"}
	if err := gis.CreateLayer(layer); err != nil {
		t.Fatal(err)
	}
	for i, lat := range []float64{10.8000, 10.8500} {
		f := &gis.Feature{LayerID: layer.ID, Label: fmt.Sprintf("Z%d", i), Kind: gis.FeatureKindPoint, Lat: lat, Lng: 106.700, RadiusM: 300}
		if err := gis.CreateFeature(f); err != nil {
			t.Fatal(err)
		}
	}
	base := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		raw := []byte(`{"sourceUpdated":"x","results":[` +
			`{"location":{"description":"Đường Trùng","length":1000,"shape":{"links":[{"length":1000,"points":[{"lat":10.8000,"lng":106.700},{"lat":10.8000,"lng":106.710}]}]}},"currentFlow":{"speed":2,"freeFlow":8,"jamFactor":8.5}},` +
			`{"location":{"description":"Đường Trùng","length":1000,"shape":{"links":[{"length":1000,"points":[{"lat":10.8500,"lng":106.700},{"lat":10.8500,"lng":106.710}]}]}},"currentFlow":{"speed":2,"freeFlow":8,"jamFactor":8.5}}]}`)
		results, _, err := parseFlowResults(raw)
		if err != nil {
			t.Fatal(err)
		}
		for k := range results {
			results[k].SpeedMps, results[k].FreeFlowMps, results[k].JamFactor = 2, 8, 8.5
		}
		if err := recordFlowScan("Quận X", base.Add(time.Duration(i)*5*time.Minute), "", len(raw), raw, results); err != nil {
			t.Fatal(err)
		}
	}
	from, to := base.Add(-time.Hour), base.Add(time.Hour)

	rep, err := computeGisFlowLinks(layer.ID, from, to, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Links) != 2 {
		t.Fatalf("2 same-named sections must be 2 links, got %d: %+v", len(rep.Links), rep.Links)
	}
	for _, l := range rep.Links {
		if l.ScanCount != 3 {
			t.Errorf("link at %.4f: ScanCount=%d, want 3 (its own readings only)", l.FirstLat, l.ScanCount)
		}
		if len(l.Pieces) == 0 || len(l.Pieces[0].Line) < 2 {
			t.Fatalf("link at %.4f has no geometry", l.FirstLat)
		}
		// Own geometry: the drawn line starts at THIS link's first point, not at the other section's.
		if d := l.Pieces[0].Line[0][1] - l.FirstLat; d > 0.0002 || d < -0.0002 {
			t.Errorf("link at %.4f was drawn with the other section's geometry (line lat %.4f)", l.FirstLat, l.Pieces[0].Line[0][1])
		}
	}

	sum := func(tl *HotspotTimeline) (n int) {
		for _, s := range tl.Slots {
			n += s.Count
		}
		return
	}
	one, err := computeFlowLinkTimeline("Quận X", "Đường Trùng", 10.8000, 106.700, from, to, 0)
	if err != nil || sum(one) != 3 {
		t.Errorf("chart of one section: err=%v rows=%d, want 3 (not the other same-named section)", err, sum(one))
	}
	legacy, _ := computeFlowLinkTimeline("Quận X", "Đường Trùng", 0, 0, from, to, 0)
	if sum(legacy) != 6 {
		t.Errorf("name-only request merges both sections: rows=%d, want 6", sum(legacy))
	}
}
