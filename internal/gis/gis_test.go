package gis

import (
	"math"
	"testing"
)

// setupTestStore resets the package-level store for one test, bypassing
// Init() (which needs app.GetLogger/app.ConfigPath wiring this package's
// tests don't set up) — same "reset globals + point dataDir at a temp dir"
// shape as internal/trafficflow's own test helpers.
func setupTestStore(t *testing.T) {
	mu.Lock()
	layers = map[string]*Layer{}
	features = map[string]*Feature{}
	dataDir = t.TempDir()
	mu.Unlock()
}

func TestCreateLayerAndUpdateDelete(t *testing.T) {
	setupTestStore(t)

	l := &Layer{Name: "28 điểm nguy cơ ùn tắc", Color: "#f59e0b", FlagsIncidentCongestionRisk: true}
	if err := CreateLayer(l); err != nil {
		t.Fatalf("CreateLayer: %v", err)
	}
	if l.ID == "" {
		t.Fatal("expected an ID to be assigned")
	}
	if l.CreatedAt.IsZero() || l.UpdatedAt.IsZero() {
		t.Fatal("expected CreatedAt/UpdatedAt to be set")
	}

	got, ok := GetLayer(l.ID)
	if !ok || got.Name != l.Name {
		t.Fatalf("GetLayer mismatch: %+v", got)
	}

	upd, err := UpdateLayer(l.ID, &Layer{Name: "renamed", Color: "#000000"})
	if err != nil {
		t.Fatalf("UpdateLayer: %v", err)
	}
	if upd.Name != "renamed" || upd.CreatedAt != l.CreatedAt {
		t.Fatalf("UpdateLayer should keep CreatedAt and apply new fields: %+v", upd)
	}

	if err := DeleteLayer(l.ID); err != nil {
		t.Fatalf("DeleteLayer: %v", err)
	}
	if _, ok := GetLayer(l.ID); ok {
		t.Fatal("expected layer to be gone after delete")
	}
}

func TestDeleteLayerCascadesFeatures(t *testing.T) {
	setupTestStore(t)

	l := &Layer{Name: "L1"}
	if err := CreateLayer(l); err != nil {
		t.Fatalf("CreateLayer: %v", err)
	}
	f := &Feature{LayerID: l.ID, Label: "P1", Kind: FeatureKindPoint, Lat: 10.0, Lng: 106.0, RadiusM: 100}
	if err := CreateFeature(f); err != nil {
		t.Fatalf("CreateFeature: %v", err)
	}

	if err := DeleteLayer(l.ID); err != nil {
		t.Fatalf("DeleteLayer: %v", err)
	}
	if _, ok := GetFeature(f.ID); ok {
		t.Fatal("expected feature to be deleted along with its layer")
	}
	if got := ListFeatures(l.ID); len(got) != 0 {
		t.Fatalf("expected no features left for deleted layer, got %d", len(got))
	}
}

func TestCreateFeatureRequiresExistingLayer(t *testing.T) {
	setupTestStore(t)

	f := &Feature{LayerID: "no-such-layer", Label: "P1", Kind: FeatureKindPoint, Lat: 10, Lng: 106, RadiusM: 50}
	if err := CreateFeature(f); err != errLayerNotFound {
		t.Fatalf("expected errLayerNotFound, got %v", err)
	}
}

func TestMatchNearPoint(t *testing.T) {
	setupTestStore(t)

	l := &Layer{Name: "28 điểm", FlagsIncidentCongestionRisk: true}
	if err := CreateLayer(l); err != nil {
		t.Fatalf("CreateLayer: %v", err)
	}
	// Ngã tư Hàng Xanh-ish coordinate, 150m radius.
	f := &Feature{LayerID: l.ID, Label: "Hàng Xanh", Kind: FeatureKindPoint, Lat: 10.8010, Lng: 106.7110, RadiusM: 150}
	if err := CreateFeature(f); err != nil {
		t.Fatalf("CreateFeature: %v", err)
	}

	// ~50m away (tiny lat offset) — should match.
	near := 10.8010 + 0.00045
	if !MatchesCongestionRisk(near, 106.7110) {
		t.Fatal("expected a point ~50m away to match within a 150m radius")
	}

	// ~1.1km away — should not match.
	far := 10.8010 + 0.01
	if MatchesCongestionRisk(far, 106.7110) {
		t.Fatal("expected a point ~1.1km away NOT to match within a 150m radius")
	}
}

func TestMatchNearSegment(t *testing.T) {
	setupTestStore(t)

	l := &Layer{Name: "Đoạn đường", FlagsIncidentCongestionRisk: true}
	if err := CreateLayer(l); err != nil {
		t.Fatalf("CreateLayer: %v", err)
	}
	// A short straight segment running east-west.
	line := [][2]float64{{106.700, 10.800}, {106.710, 10.800}}
	f := &Feature{LayerID: l.ID, Label: "QL13", Kind: FeatureKindSegment, Line: line, RadiusM: 100}
	if err := CreateFeature(f); err != nil {
		t.Fatalf("CreateFeature: %v", err)
	}

	// A point just off the segment's midpoint, well within 100m.
	if !MatchesCongestionRisk(10.8005, 106.705) {
		t.Fatal("expected a point ~55m from the segment to match within a 100m radius")
	}

	// A point far north of the segment.
	if MatchesCongestionRisk(10.820, 106.705) {
		t.Fatal("expected a point ~2.2km from the segment NOT to match within a 100m radius")
	}
}

func TestMatchesCongestionRiskIgnoresUnflaggedLayers(t *testing.T) {
	setupTestStore(t)

	l := &Layer{Name: "Đèn giao thông", FlagsIncidentCongestionRisk: false}
	if err := CreateLayer(l); err != nil {
		t.Fatalf("CreateLayer: %v", err)
	}
	f := &Feature{LayerID: l.ID, Label: "P1", Kind: FeatureKindPoint, Lat: 10.8, Lng: 106.7, RadiusM: 500}
	if err := CreateFeature(f); err != nil {
		t.Fatalf("CreateFeature: %v", err)
	}

	if MatchesCongestionRisk(10.8, 106.7) {
		t.Fatal("a feature in a non-congestion-flagged layer must not trigger the auto-tick")
	}
	// But MatchNear itself should still find it (it's layer-agnostic).
	if len(MatchNear(10.8, 106.7)) != 1 {
		t.Fatal("MatchNear should still report the feature regardless of the layer's flag")
	}
}

func TestCongestionRiskMatchReturnsFeatureDetails(t *testing.T) {
	setupTestStore(t)

	l := &Layer{Name: "28 điểm", FlagsIncidentCongestionRisk: true}
	if err := CreateLayer(l); err != nil {
		t.Fatalf("CreateLayer: %v", err)
	}
	f := &Feature{LayerID: l.ID, Label: "Hàng Xanh", Kind: FeatureKindPoint, Lat: 10.8010, Lng: 106.7110, RadiusM: 150}
	if err := CreateFeature(f); err != nil {
		t.Fatalf("CreateFeature: %v", err)
	}

	m, ok := CongestionRiskMatch(10.8010+0.00045, 106.7110)
	if !ok {
		t.Fatal("expected a match")
	}
	if m.Feature.Label != "Hàng Xanh" {
		t.Errorf("expected matched feature label %q, got %q", "Hàng Xanh", m.Feature.Label)
	}
	if m.Layer.ID != l.ID {
		t.Errorf("expected matched layer id %q, got %q", l.ID, m.Layer.ID)
	}
	if m.DistanceM <= 0 || m.DistanceM > 150 {
		t.Errorf("expected a distance in (0, 150], got %v", m.DistanceM)
	}

	if _, ok := CongestionRiskMatch(10.820, 106.705); ok {
		t.Fatal("expected no match far from the feature")
	}
}

// TestMatchFeatureInLayerPicksProportionallyClosestOnOverlap covers the
// "Thống kê" page's own need (internal/traffic's gis_stats.go): a reading
// must land in exactly ONE feature even when two features in the SAME
// layer have overlapping radii — the smaller zone wins when the point
// sits proportionally closer to ITS OWN center, not just whichever
// feature's raw (unscaled) distance happens to be smaller.
func TestMatchFeatureInLayerPicksProportionallyClosestOnOverlap(t *testing.T) {
	setupTestStore(t)

	l := &Layer{Name: "28 điểm nguy cơ ùn tắc"}
	if err := CreateLayer(l); err != nil {
		t.Fatalf("CreateLayer: %v", err)
	}
	// Small zone (radius 100m) and a much bigger, overlapping zone (radius
	// 1000m) centered 300m away — a point 60m from the small zone's own
	// center (60% of its radius) is actually CLOSER in raw meters to the
	// small zone, but let's also confirm the proportional math: 60m is
	// 60% of 100m (small) vs. (300-60)=240m is 24% of 1000m (big) — so the
	// big zone should actually win here, proving this isn't just "nearest
	// raw distance".
	small := &Feature{LayerID: l.ID, Label: "Nhỏ", Kind: FeatureKindPoint, Lat: 10.800, Lng: 106.700, RadiusM: 100}
	if err := CreateFeature(small); err != nil {
		t.Fatalf("CreateFeature(small): %v", err)
	}
	bigLat := 10.800 + 300.0/111320.0 // ~300m north of "small"
	big := &Feature{LayerID: l.ID, Label: "Lớn", Kind: FeatureKindPoint, Lat: bigLat, Lng: 106.700, RadiusM: 1000}
	if err := CreateFeature(big); err != nil {
		t.Fatalf("CreateFeature(big): %v", err)
	}

	queryLat := 10.800 + 60.0/111320.0 // 60m north of "small" — inside both circles
	f, dist, ok := MatchFeatureInLayer(l.ID, queryLat, 106.700)
	if !ok {
		t.Fatal("expected a match")
	}
	if f.Label != "Lớn" {
		t.Errorf("expected the proportionally-closer big zone to win, got %q (dist=%v)", f.Label, dist)
	}

	// Far outside both radii entirely.
	if _, _, ok := MatchFeatureInLayer(l.ID, 10.900, 106.900); ok {
		t.Error("expected no match far from either feature")
	}

	// A different layer never matches, even at the exact same point.
	other := &Layer{Name: "Lớp khác"}
	if err := CreateLayer(other); err != nil {
		t.Fatalf("CreateLayer(other): %v", err)
	}
	if _, _, ok := MatchFeatureInLayer(other.ID, 10.800, 106.700); ok {
		t.Error("expected no match in an unrelated layer with no features")
	}
}

// squareRing returns a simple axis-aligned square ring (open, [lng,lat]
// pairs) centered at (centerLat,centerLng), halfSizeM on each side.
func squareRing(centerLat, centerLng, halfSizeM float64) [][2]float64 {
	dLat := halfSizeM / 111320.0
	dLng := halfSizeM / (111320.0 * math.Cos(centerLat*math.Pi/180))
	return [][2]float64{
		{centerLng - dLng, centerLat - dLat},
		{centerLng + dLng, centerLat - dLat},
		{centerLng + dLng, centerLat + dLat},
		{centerLng - dLng, centerLat + dLat},
	}
}

func TestMatchNearPolygon(t *testing.T) {
	setupTestStore(t)

	l := &Layer{Name: "Vùng cấm", FlagsIncidentCongestionRisk: true}
	if err := CreateLayer(l); err != nil {
		t.Fatalf("CreateLayer: %v", err)
	}
	ring := squareRing(10.800, 106.700, 200) // ~400m square
	f := &Feature{LayerID: l.ID, Label: "Khu vực A", Kind: FeatureKindPolygon, Line: ring}
	if err := CreateFeature(f); err != nil {
		t.Fatalf("CreateFeature: %v", err)
	}

	if !MatchesCongestionRisk(10.800, 106.700) {
		t.Fatal("expected the polygon's own center to match")
	}
	if MatchesCongestionRisk(10.900, 106.900) {
		t.Fatal("expected a point far outside the polygon NOT to match")
	}

	m, ok := CongestionRiskMatch(10.800, 106.700)
	if !ok {
		t.Fatal("expected a CongestionRiskMatch")
	}
	if m.DistanceM != 0 {
		t.Errorf("expected DistanceM=0 for a polygon match, got %v", m.DistanceM)
	}
	if m.Feature.Kind != FeatureKindPolygon {
		t.Errorf("expected matched feature kind polygon, got %s", m.Feature.Kind)
	}
}

// TestMatchFeatureInLayerPolygonOverlapPrefersSmallerArea mirrors the
// circle/segment overlap test above, but for two overlapping polygons in
// the same layer — the smaller (more specific) one must win.
func TestMatchFeatureInLayerPolygonOverlapPrefersSmallerArea(t *testing.T) {
	setupTestStore(t)

	l := &Layer{Name: "28 điểm nguy cơ ùn tắc"}
	if err := CreateLayer(l); err != nil {
		t.Fatalf("CreateLayer: %v", err)
	}
	small := &Feature{LayerID: l.ID, Label: "Nhỏ", Kind: FeatureKindPolygon, Line: squareRing(10.800, 106.700, 50)}
	if err := CreateFeature(small); err != nil {
		t.Fatalf("CreateFeature(small): %v", err)
	}
	big := &Feature{LayerID: l.ID, Label: "Lớn", Kind: FeatureKindPolygon, Line: squareRing(10.800, 106.700, 2000)}
	if err := CreateFeature(big); err != nil {
		t.Fatalf("CreateFeature(big): %v", err)
	}

	f, dist, ok := MatchFeatureInLayer(l.ID, 10.800, 106.700)
	if !ok {
		t.Fatal("expected a match")
	}
	if f.Label != "Nhỏ" {
		t.Errorf("expected the smaller (more specific) polygon to win, got %q", f.Label)
	}
	if dist != 0 {
		t.Errorf("expected distanceM=0 for a polygon match, got %v", dist)
	}

	// Outside the small polygon but still inside the big one — big wins by
	// elimination (only remaining candidate).
	outsideSmallInsideBig := 10.800 + 500.0/111320.0
	f2, _, ok2 := MatchFeatureInLayer(l.ID, outsideSmallInsideBig, 106.700)
	if !ok2 || f2.Label != "Lớn" {
		t.Errorf("expected the big polygon to match a point outside the small one, got %+v", f2)
	}
}

// TestMatchFeatureInLayerMixedKindsPolygonAndPoint covers a layer mixing a
// point (circle) feature and a polygon feature, to make sure the frac
// comparison across kinds doesn't panic or misbehave — just whichever
// actually contains the point.
func TestMatchFeatureInLayerMixedKindsPolygonAndPoint(t *testing.T) {
	setupTestStore(t)

	l := &Layer{Name: "Hỗn hợp"}
	if err := CreateLayer(l); err != nil {
		t.Fatalf("CreateLayer: %v", err)
	}
	pt := &Feature{LayerID: l.ID, Label: "Điểm", Kind: FeatureKindPoint, Lat: 10.900, Lng: 106.900, RadiusM: 100}
	if err := CreateFeature(pt); err != nil {
		t.Fatalf("CreateFeature(pt): %v", err)
	}
	poly := &Feature{LayerID: l.ID, Label: "Vùng", Kind: FeatureKindPolygon, Line: squareRing(10.800, 106.700, 100)}
	if err := CreateFeature(poly); err != nil {
		t.Fatalf("CreateFeature(poly): %v", err)
	}

	if f, _, ok := MatchFeatureInLayer(l.ID, 10.800, 106.700); !ok || f.Label != "Vùng" {
		t.Errorf("expected the polygon to match at its own center, got %+v (ok=%v)", f, ok)
	}
	if f, _, ok := MatchFeatureInLayer(l.ID, 10.900, 106.900); !ok || f.Label != "Điểm" {
		t.Errorf("expected the point to match at its own center, got %+v (ok=%v)", f, ok)
	}
	if _, _, ok := MatchFeatureInLayer(l.ID, 10.850, 106.850); ok {
		t.Error("expected no match between the two unrelated features")
	}
}

func TestPointInRingTooFewPointsNeverMatches(t *testing.T) {
	if pointInRing(0, 0, [][2]float64{{0, 0}, {1, 1}}) {
		t.Error("a 2-point ring must never report a match (needs >= 3)")
	}
}
