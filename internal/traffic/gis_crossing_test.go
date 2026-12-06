package traffic

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/internal/gis"
	"github.com/AlexxIT/go2rtc/internal/traveltime"
)

// flowRoad is one synthetic Flow result: a straight road through pts ([lat,lng]).
type flowRoad struct {
	name string
	frc  int
	pts  [][2]float64
}

// recordSyntheticFlowScan stores a scan whose raw_json carries real road
// geometry, in the same response format parseFlowResults reads.
func recordSyntheticFlowScan(t *testing.T, region string, at time.Time, roads []flowRoad) {
	t.Helper()
	type pt struct {
		Lat float64 `json:"lat"`
		Lng float64 `json:"lng"`
	}
	var results []map[string]any
	for _, r := range roads {
		var ps []pt
		for _, p := range r.pts {
			ps = append(ps, pt{p[0], p[1]})
		}
		results = append(results, map[string]any{
			"location": map[string]any{"description": r.name, "length": 1000,
				"shape": map[string]any{"links": []any{map[string]any{"points": ps, "length": 1000, "functionalClass": r.frc}}}},
			"currentFlow": map[string]any{"speed": 5, "freeFlow": 10, "jamFactor": 3, "confidence": 0.9, "traversability": "open"},
		})
	}
	raw, _ := json.Marshal(map[string]any{"sourceUpdated": at.Format(time.RFC3339), "results": results})
	parsed, src, err := parseFlowResults(raw)
	if err != nil || len(parsed) != len(roads) {
		t.Fatalf("parseFlowResults: %v (%d results)", err, len(parsed))
	}
	if err := recordFlowScan(region, at, src, len(raw), raw, parsed); err != nil {
		t.Fatal(err)
	}
}

func TestComputeCrossingRoadsFindsDirectionalRoadsThroughPolygon(t *testing.T) {
	resetFlowCaptureDB(t)
	ensureTravelTimeInit(t)
	ensureGisInit(t)
	setTestRegions(t, []Region{{Name: "R1", Enabled: true}, {Name: "R2", Enabled: true}})

	layer := &gis.Layer{Name: "crossing layer"}
	if err := gis.CreateLayer(layer); err != nil {
		t.Fatal(err)
	}
	zone := &gis.Feature{LayerID: layer.ID, Label: "Vùng Q", Kind: gis.FeatureKindPolygon,
		Line: [][2]float64{{106.700, 10.800}, {106.710, 10.800}, {106.710, 10.810}, {106.700, 10.810}}}
	if err := gis.CreateFeature(zone); err != nil {
		t.Fatal(err)
	}

	east := [][2]float64{{10.805, 106.695}, {10.805, 106.705}, {10.805, 106.715}}
	west := [][2]float64{{10.8051, 106.715}, {10.8051, 106.705}, {10.8051, 106.695}}
	north := [][2]float64{{10.795, 106.705}, {10.815, 106.705}}
	now := time.Now().UTC()
	recordSyntheticFlowScan(t, "R1", now, []flowRoad{
		{"Đường A", 2, east},
		{"Đường A", 2, west},
		{"Đường B", 3, north},
		{"Hẻm C", 5, [][2]float64{{10.803, 106.695}, {10.803, 106.715}}},   // filtered by maxFrc
		{"Đường D", 2, [][2]float64{{10.900, 106.900}, {10.910, 106.910}}}, // never enters the zone
	})
	// Region R2's bbox overlaps: the same eastbound stretch again — must not duplicate.
	recordSyntheticFlowScan(t, "R2", now, []flowRoad{{"Đường A", 2, east}})

	res, err := computeCrossingRoads(layer.ID, zone.ID, 300, true, 3)
	if err != nil {
		t.Fatalf("computeCrossingRoads: %v", err)
	}
	got := map[string]int{}
	for _, p := range res.Proposals {
		if p.GisFeatureID != zone.ID || p.GisLayerID != layer.ID {
			t.Errorf("proposal not linked to the zone: %+v", p)
		}
		key := strings.TrimPrefix(strings.SplitN(p.Name, " – hướng", 2)[0], "Vùng Q – ") + "/" + p.Direction
		got[key]++
		if p.LengthM < 1000 || p.LengthM > 1250 {
			t.Errorf("%s: length %.0f m, want ~1.1 km (zone width + margin)", p.Name, p.LengthM)
		}
	}
	want := map[string]int{
		"Đường A/" + traveltime.RouteDirForward: 1, // eastbound (bearing 90)
		"Đường A/" + traveltime.RouteDirReverse: 1, // westbound
		"Đường B/" + traveltime.RouteDirForward: 1, // northbound
		"Đường B/" + traveltime.RouteDirReverse: 1, // inferred opposite (bothDirections)
	}
	if len(got) != len(want) {
		t.Fatalf("proposals = %v, want %v", got, want)
	}
	for k, n := range want {
		if got[k] != n {
			t.Errorf("%s: %d proposals, want %d (all: %v)", k, got[k], n, got)
		}
	}

	// Only observed directions when bothDirections is off.
	res2, _ := computeCrossingRoads(layer.ID, zone.ID, 300, false, 3)
	if len(res2.Proposals) != 3 {
		t.Errorf("bothDirections=false: %d proposals, want 3", len(res2.Proposals))
	}
	// A non-polygon feature is rejected.
	seg := &gis.Feature{LayerID: layer.ID, Label: "tuyến", Kind: gis.FeatureKindSegment, Line: [][2]float64{{106.7, 10.8}, {106.71, 10.8}}, RadiusM: 50}
	if err := gis.CreateFeature(seg); err != nil {
		t.Fatal(err)
	}
	if _, err := computeCrossingRoads(layer.ID, seg.ID, 300, true, 3); err == nil {
		t.Error("a segment feature must be rejected")
	}
}
