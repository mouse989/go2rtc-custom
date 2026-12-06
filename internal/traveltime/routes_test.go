package traveltime

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/AlexxIT/go2rtc/internal/app"
	"github.com/AlexxIT/go2rtc/internal/gis"
)

func resetRoutesState(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	initRoutes(filepath.Join(dir, "travel_routes.json"))
	initRegions(filepath.Join(dir, "travel_route_regions.json"))
}

func TestCreateRouteKeepsRegionAndRoadType(t *testing.T) {
	resetRoutesState(t)
	if err := SetRegions([]string{"Quận 1"}); err != nil {
		t.Fatalf("SetRegions: %v", err)
	}

	created, err := createRoute(&Route{Name: "R1", Origin: "10,106", Destination: "11,107", Region: "Quận 1", RoadType: "Quốc lộ"})
	if err != nil {
		t.Fatalf("createRoute: %v", err)
	}
	if created.Region != "Quận 1" || created.RoadType != "Quốc lộ" {
		t.Fatalf("expected Region/RoadType preserved, got %+v", created)
	}

	list := ListRoutes()
	if len(list) != 1 || list[0].Region != "Quận 1" || list[0].RoadType != "Quốc lộ" {
		t.Fatalf("ListRoutes didn't reflect the created route's tags: %+v", list)
	}
}

func TestIsValidRegionAcceptsEmptyAndConfiguredOnly(t *testing.T) {
	resetRoutesState(t)
	if err := SetRegions([]string{"Quận 1", "TP. Thủ Đức"}); err != nil {
		t.Fatalf("SetRegions: %v", err)
	}

	if !IsValidRegion("") {
		t.Error("expected empty Region (chưa phân loại) to be valid")
	}
	if !IsValidRegion("Quận 1") {
		t.Error("expected a configured region to be valid")
	}
	if IsValidRegion("Quận 99") {
		t.Error("expected an unconfigured region to be invalid")
	}
}

func TestIsValidRoadTypeAcceptsEmptyAndFixedListOnly(t *testing.T) {
	resetRoutesState(t)
	if !IsValidRoadType("") {
		t.Error("expected empty RoadType (chưa phân loại) to be valid")
	}
	for _, rt := range RoadTypes {
		if !IsValidRoadType(rt) {
			t.Errorf("expected fixed road type %q to be valid", rt)
		}
	}
	if IsValidRoadType("Đường làng") {
		t.Error("expected an unlisted road type to be invalid")
	}
}

func TestSetRegionsTrimsDedupesAndDropsEmpty(t *testing.T) {
	resetRoutesState(t)
	if err := SetRegions([]string{" Quận 1 ", "Quận 1", "", "  ", "Quận 3"}); err != nil {
		t.Fatalf("SetRegions: %v", err)
	}
	got := ListRegions()
	want := []string{"Quận 1", "Quận 3"}
	if len(got) != len(want) {
		t.Fatalf("ListRegions = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ListRegions = %v, want %v", got, want)
		}
	}
}

func TestValidateRouteTagsRejectsUnknownRegionOrRoadType(t *testing.T) {
	resetRoutesState(t)
	if err := SetRegions([]string{"Quận 1"}); err != nil {
		t.Fatalf("SetRegions: %v", err)
	}

	if err := validateRouteTags(&Route{Region: "Quận 1", RoadType: "Quốc lộ"}); err != nil {
		t.Errorf("expected valid tags to pass, got %v", err)
	}
	if err := validateRouteTags(&Route{}); err != nil {
		t.Errorf("expected empty (chưa phân loại) tags to pass, got %v", err)
	}
	if err := validateRouteTags(&Route{Region: "Quận 99"}); err == nil {
		t.Error("expected an unconfigured region to be rejected")
	}
	if err := validateRouteTags(&Route{RoadType: "Đường làng"}); err == nil {
		t.Error("expected an unlisted road type to be rejected")
	}
}

func TestSetRegionsPersistsAcrossInitRegions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "travel_route_regions.json")
	initRegions(path)
	if err := SetRegions([]string{"Quận 1"}); err != nil {
		t.Fatalf("SetRegions: %v", err)
	}

	// Simulate a restart: re-init from the same file.
	initRegions(path)
	got := ListRegions()
	if len(got) != 1 || got[0] != "Quận 1" {
		t.Fatalf("expected region list to persist across restart, got %v", got)
	}
}

var gisInitOnce sync.Once

// ensureGisInit initializes internal/gis's store once for this test binary
// (validateRouteLink looks features up there) — same temp-dir convention
// internal/traffic's own gis_stats_test.go uses.
func ensureGisInit(t *testing.T) {
	t.Helper()
	gisInitOnce.Do(func() {
		// os.MkdirTemp, not t.TempDir: the store outlives this one test.
		dir, err := os.MkdirTemp("", "traveltime-gis-test-")
		if err != nil {
			t.Fatal(err)
		}
		prev := app.ConfigPath
		app.ConfigPath = filepath.Join(dir, "go2rtc.yaml")
		gis.Init()
		app.ConfigPath = prev
	})
}

func TestMergeRouteLinkKeepsLinkWhenBodyOmitsIt(t *testing.T) {
	existing := &Route{ID: "r1", Source: RouteSourceGisAuto, GisLayerID: "L", GisFeatureID: "F", Direction: RouteDirReverse, GisGeomHash: "h"}

	// An older form that only knows name/origin/destination: link survives.
	upd := &Route{ID: "r1", Name: "renamed"}
	mergeRouteLink(upd, existing, routeLinkKeysPresent([]byte(`{"id":"r1","name":"renamed"}`)))
	if upd.Source != RouteSourceGisAuto || upd.GisLayerID != "L" || upd.GisFeatureID != "F" || upd.Direction != RouteDirReverse || upd.GisGeomHash != "h" {
		t.Fatalf("link fields should be preserved, got %+v", upd)
	}

	// Explicit empty values unlink the route.
	upd2 := &Route{ID: "r1"}
	mergeRouteLink(upd2, existing, routeLinkKeysPresent([]byte(`{"id":"r1","gisLayerId":"","gisFeatureId":""}`)))
	if upd2.GisLayerID != "" || upd2.GisFeatureID != "" {
		t.Fatalf("explicit empty link should clear it, got %+v", upd2)
	}
	if upd2.Source != RouteSourceGisAuto {
		t.Fatalf("keys not in the body must still be preserved, got %+v", upd2)
	}
}

func TestValidateRouteLink(t *testing.T) {
	ensureGisInit(t)
	layer := &gis.Layer{Name: "28 khu vực"}
	if err := gis.CreateLayer(layer); err != nil {
		t.Fatal(err)
	}
	feat := &gis.Feature{LayerID: layer.ID, Label: "Tuyến A", Kind: gis.FeatureKindSegment, Line: [][2]float64{{106.7, 10.8}, {106.71, 10.8}}, RadiusM: 50}
	if err := gis.CreateFeature(feat); err != nil {
		t.Fatal(err)
	}

	if err := validateRouteLink(&Route{}, nil); err != nil {
		t.Errorf("unlinked manual route must be valid: %v", err)
	}
	if err := validateRouteLink(&Route{GisLayerID: layer.ID, GisFeatureID: feat.ID, Direction: RouteDirForward, Source: RouteSourceGisAuto}, nil); err != nil {
		t.Errorf("valid link rejected: %v", err)
	}
	for name, rt := range map[string]*Route{
		"unknown source":    {Source: "robot"},
		"unknown direction": {Direction: "sideways"},
		"layer only":        {GisLayerID: layer.ID},
		"missing feature":   {GisLayerID: layer.ID, GisFeatureID: "nope"},
		"wrong layer":       {GisLayerID: "other", GisFeatureID: feat.ID},
	} {
		if err := validateRouteLink(rt, nil); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}

	// A link to a since-deleted feature must not block editing the route
	// when the link itself is unchanged.
	dangling := &Route{GisLayerID: layer.ID, GisFeatureID: "deleted"}
	if err := validateRouteLink(dangling, dangling); err != nil {
		t.Errorf("unchanged dangling link should pass on PUT: %v", err)
	}
}
