package gis

import (
	"testing"

	"github.com/AlexxIT/go2rtc/internal/auth"
)

func TestValidateFeatureReq(t *testing.T) {
	cases := []struct {
		name    string
		req     featureReq
		wantErr bool
	}{
		{"valid point", featureReq{Kind: FeatureKindPoint, Lat: 10, Lng: 106, RadiusM: 50}, false},
		{"point missing coords", featureReq{Kind: FeatureKindPoint, RadiusM: 50}, true},
		{"point missing radius", featureReq{Kind: FeatureKindPoint, Lat: 10, Lng: 106}, true},
		{"valid segment", featureReq{Kind: FeatureKindSegment, Line: [][2]float64{{106, 10}, {106.1, 10}}, RadiusM: 50}, false},
		{"segment too few points", featureReq{Kind: FeatureKindSegment, Line: [][2]float64{{106, 10}}, RadiusM: 50}, true},
		{"segment missing radius", featureReq{Kind: FeatureKindSegment, Line: [][2]float64{{106, 10}, {106.1, 10}}}, true},
		{"valid polygon no radius", featureReq{Kind: FeatureKindPolygon, Line: [][2]float64{{106, 10}, {106.1, 10}, {106.1, 10.1}}}, false},
		{"polygon too few points", featureReq{Kind: FeatureKindPolygon, Line: [][2]float64{{106, 10}, {106.1, 10}}}, true},
		{"unknown kind", featureReq{Kind: "circle"}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := validateFeatureReq(&c.req)
			if (got != "") != c.wantErr {
				t.Errorf("validateFeatureReq(%+v) = %q, wantErr=%v", c.req, got, c.wantErr)
			}
		})
	}
}

func TestUserCanSeeLayer(t *testing.T) {
	admin := &auth.User{Role: auth.RoleAdmin}
	unrestricted := &auth.User{Role: auth.RoleViewer, AllowMapGIS: true}
	restricted := &auth.User{Role: auth.RoleViewer, AllowMapGIS: true, GisLayerIDs: []string{"layer_a", "layer_b"}}

	if !userCanSeeLayer(admin, "layer_a") {
		t.Error("admin must see every layer, regardless of GisLayerIDs")
	}
	if !userCanSeeLayer(unrestricted, "layer_zzz") {
		t.Error("a viewer with no GisLayerIDs set must see every layer (default/original behavior)")
	}
	if !userCanSeeLayer(restricted, "layer_a") {
		t.Error("a restricted viewer must see a layer explicitly listed in GisLayerIDs")
	}
	if userCanSeeLayer(restricted, "layer_c") {
		t.Error("a restricted viewer must NOT see a layer not listed in GisLayerIDs")
	}
}
