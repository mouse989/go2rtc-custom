package traveltime

import (
	"math"
	"strings"
	"testing"

	"github.com/AlexxIT/go2rtc/internal/gis"
)

// eastGisLine is a ~1000 m east-going [lng,lat] line at lat 10.8.
func eastGisLine() [][2]float64 {
	degPerM := 1 / (111320.0 * math.Cos(10.8*math.Pi/180))
	return [][2]float64{{106.7, 10.8}, {106.7 + degPerM*400, 10.8}, {106.7 + degPerM*1000, 10.8}}
}

func TestProposeForLayerBuildsBothDirectionsAndSkipsNonLines(t *testing.T) {
	resetRoutesState(t)
	ensureGisInit(t)
	layer := &gis.Layer{Name: "autogen layer"}
	if err := gis.CreateLayer(layer); err != nil {
		t.Fatal(err)
	}
	seg := &gis.Feature{LayerID: layer.ID, Label: "Tuyến X", Kind: gis.FeatureKindSegment, Line: eastGisLine(), RadiusM: 50}
	pt := &gis.Feature{LayerID: layer.ID, Label: "Điểm Y", Kind: gis.FeatureKindPoint, Lat: 10.8, Lng: 106.7, RadiusM: 50}
	poly := &gis.Feature{LayerID: layer.ID, Label: "Vùng Z", Kind: gis.FeatureKindPolygon, Line: [][2]float64{{106.7, 10.8}, {106.71, 10.8}, {106.71, 10.81}}}
	for _, f := range []*gis.Feature{seg, pt, poly} {
		if err := gis.CreateFeature(f); err != nil {
			t.Fatal(err)
		}
	}

	props, skipped, err := proposeForLayer(layer.ID, nil, 300, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(props) != 2 || len(skipped) != 2 {
		t.Fatalf("expected 2 proposals + 2 skipped, got %d / %d", len(props), len(skipped))
	}
	fwd, rev := props[0], props[1]
	if fwd.Direction != RouteDirForward || rev.Direction != RouteDirReverse {
		t.Fatalf("directions = %s/%s", fwd.Direction, rev.Direction)
	}
	if fwd.Origin != rev.Destination || fwd.Destination != rev.Origin {
		t.Error("reverse must swap origin/destination")
	}
	if fwd.Origin != "10.800000,106.700000" {
		t.Errorf("forward origin = %s, want the line's first point", fwd.Origin)
	}
	if fwd.LegCount != 3 || len(strings.Split(fwd.Waypoints, "|")) != 2 {
		t.Errorf("1000 m at 300 m spacing → 3 legs / 2 waypoints, got %d legs, waypoints %q", fwd.LegCount, fwd.Waypoints)
	}
	if !strings.Contains(fwd.Name, "Tuyến X") || !strings.Contains(fwd.Name, "Tây → Đông") || !strings.Contains(rev.Name, "Đông → Tây") {
		t.Errorf("names = %q / %q", fwd.Name, rev.Name)
	}
	if fwd.GisFeatureID != seg.ID || fwd.GisGeomHash == "" || fwd.LengthM < 990 || fwd.LengthM > 1010 {
		t.Errorf("link/hash/length = %+v", fwd)
	}

	// Only one direction when asked.
	if one, _, _ := proposeForLayer(layer.ID, []string{seg.ID}, 300, false); len(one) != 1 {
		t.Errorf("bothDirections=false should give 1 proposal, got %d", len(one))
	}
}

func TestCommitAutoRoutesCreateThenDetectsGeneratedAndSimilar(t *testing.T) {
	resetRoutesState(t)
	ensureGisInit(t)
	layer := &gis.Layer{Name: "autogen commit layer"}
	if err := gis.CreateLayer(layer); err != nil {
		t.Fatal(err)
	}
	seg := &gis.Feature{LayerID: layer.ID, Label: "Tuyến C", Kind: gis.FeatureKindSegment, Line: eastGisLine(), RadiusM: 50}
	if err := gis.CreateFeature(seg); err != nil {
		t.Fatal(err)
	}

	props, _, _ := proposeForLayer(layer.ID, nil, 300, true)
	items := []AutoCommitItem{{Action: "create", AutoRouteProposal: props[0]}}

	// A manual route on the reverse stretch (endpoints a few meters off):
	// the reverse proposal should point at it, and committing "link"
	// attaches it to the zone without changing its own points or Source.
	manual, err := createRoute(&Route{Name: "Tuyến tay", Origin: "10.800010,106.709140", Destination: "10.800010,106.700010"})
	if err != nil {
		t.Fatal(err)
	}
	props2, _, _ := proposeForLayer(layer.ID, nil, 300, true)
	if props2[1].SimilarRouteID != manual.ID {
		t.Fatalf("reverse proposal should find the manual route as similar, got %+v", props2[1])
	}
	items = append(items, AutoCommitItem{Action: "link", RouteID: manual.ID, AutoRouteProposal: props2[1]})

	created, linked, err := commitAutoRoutes(items)
	if err != nil || created != 1 || linked != 1 {
		t.Fatalf("commit = %d created, %d linked, err %v", created, linked, err)
	}

	var auto *Route
	for _, r := range listRoutes() {
		if r.Source == RouteSourceGisAuto {
			auto = r
		}
		if r.ID == manual.ID && (r.GisFeatureID != seg.ID || r.Source != "" || r.Direction != RouteDirReverse || r.Origin != manual.Origin) {
			t.Errorf("linked manual route = %+v", r)
		}
	}
	if auto == nil || auto.GisFeatureID != seg.ID || auto.Direction != RouteDirForward || auto.GisGeomHash == "" {
		t.Fatalf("created auto route = %+v", auto)
	}

	// Re-preview: the forward direction is now "already generated", same geometry.
	props3, _, _ := proposeForLayer(layer.ID, nil, 300, true)
	if props3[0].GeneratedRouteID != auto.ID || props3[0].GeomChanged {
		t.Errorf("re-preview forward = %+v", props3[0])
	}
	if !props3[1].SimilarLinked {
		t.Errorf("reverse should now report the similar route as already linked to this zone: %+v", props3[1])
	}
	// Different spacing → different fingerprint → flagged as changed.
	if props4, _, _ := proposeForLayer(layer.ID, nil, 200, false); !props4[0].GeomChanged {
		t.Errorf("changing spacing should flag GeomChanged: %+v", props4[0])
	}

	if _, _, err := commitAutoRoutes([]AutoCommitItem{{Action: "create", AutoRouteProposal: AutoRouteProposal{Name: "x", Origin: "1,1", Destination: "2,2", GisLayerID: layer.ID, GisFeatureID: "nope"}}}); err == nil {
		t.Error("creating a route linked to a missing feature must fail")
	}
}

func TestCompass8(t *testing.T) {
	for brg, want := range map[float64]string{0: "Bắc", 90: "Đông", 180: "Nam", 270: "Tây", 359: "Bắc", 44: "Đông Bắc", 225: "Tây Nam"} {
		if got := compass8(brg); got != want {
			t.Errorf("compass8(%v) = %s, want %s", brg, got, want)
		}
	}
}
