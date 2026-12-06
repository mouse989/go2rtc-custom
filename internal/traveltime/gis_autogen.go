package traveltime

// gis_autogen.go — generate Routing routes from internal/gis geometry so
// an admin doesn't have to draw origin/waypoints/destination by hand for
// every zone ("thu thập tti tôi phải vẽ điểm đầu; giữa; cuối"). A drawn
// GIS line becomes one route per direction: its first point is the
// origin, its last the destination, and waypoints are placed every
// spacingM meters along it (gis.ResampleLine) — each consecutive pair is
// one routing call and one per-leg TTI (segment_capture_db.go).
//
// Generation is two-step: preview (nothing saved — proposals annotated
// with any existing route that already covers the same stretch) then
// commit (create the ones the admin kept, or link an existing route to
// the zone instead of creating a duplicate). Generated routes are plain
// Routes in the same store as manual ones (Source = RouteSourceGisAuto).

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"

	"github.com/AlexxIT/go2rtc/internal/gis"
)

// similarRouteRadiusM: an existing route whose origin AND destination are
// each within this distance of a proposal's own is treated as covering the
// same stretch in the same direction.
const similarRouteRadiusM = 150.0

// AutoRouteProposal is one route the generator would create.
type AutoRouteProposal struct {
	Name         string  `json:"name"`
	Origin       string  `json:"origin"`
	Destination  string  `json:"destination"`
	Waypoints    string  `json:"waypoints,omitempty"`
	Direction    string  `json:"direction"`
	GisLayerID   string  `json:"gisLayerId"`
	GisFeatureID string  `json:"gisFeatureId"`
	GisGeomHash  string  `json:"gisGeomHash"`
	LengthM      float64 `json:"lengthM"` // length of the drawn line this route follows
	LegCount     int     `json:"legCount"`

	// SimilarRouteID: an existing route (manual or not) running the same
	// stretch in the same direction — the UI offers linking it to the zone
	// instead of creating a duplicate. SimilarLinked: it's already linked
	// to this very zone.
	SimilarRouteID   string `json:"similarRouteId,omitempty"`
	SimilarRouteName string `json:"similarRouteName,omitempty"`
	SimilarLinked    bool   `json:"similarLinked,omitempty"`
	// GeneratedRouteID: an auto-generated route for this zone + direction
	// already exists; GeomChanged: it was generated from different
	// geometry/spacing ("hình dạng GIS đã thay đổi kể từ khi sinh tuyến").
	GeneratedRouteID string `json:"generatedRouteId,omitempty"`
	GeomChanged      bool   `json:"geomChanged,omitempty"`
}

// AutoGenSkipped explains why a feature produced no proposal.
type AutoGenSkipped struct {
	FeatureID string `json:"featureId"`
	Label     string `json:"label"`
	Reason    string `json:"reason"`
}

func fmtLatLng(p [2]float64) string { return fmt.Sprintf("%.6f,%.6f", p[1], p[0]) }

// geomHash fingerprints a line + spacing (direction-agnostic).
func geomHash(line [][2]float64, spacingM float64) string {
	var b strings.Builder
	for _, p := range line {
		fmt.Fprintf(&b, "%.6f,%.6f;", p[0], p[1])
	}
	fmt.Fprintf(&b, "s=%.0f", spacingM)
	sum := sha1.Sum([]byte(b.String()))
	return hex.EncodeToString(sum[:])[:12]
}

var compassVI = [...]string{"Bắc", "Đông Bắc", "Đông", "Đông Nam", "Nam", "Tây Nam", "Tây", "Tây Bắc"}

// compass8 returns the 8-way Vietnamese compass name for a bearing in degrees.
func compass8(bearingDeg float64) string {
	return compassVI[int(math.Mod(bearingDeg+22.5+360, 360)/45)%8]
}

// bearingDeg is the initial bearing from a to b ([lng,lat]), 0 = north.
func bearingDeg(a, b [2]float64) float64 {
	lat1, lat2 := a[1]*math.Pi/180, b[1]*math.Pi/180
	dLng := (b[0] - a[0]) * math.Pi / 180
	y := math.Sin(dLng) * math.Cos(lat2)
	x := math.Cos(lat1)*math.Sin(lat2) - math.Sin(lat1)*math.Cos(lat2)*math.Cos(dLng)
	return math.Mod(math.Atan2(y, x)*180/math.Pi+360, 360)
}

// directionLabel: "hướng Tây → Đông" for a route running from a to b.
func directionLabel(a, b [2]float64) string {
	brg := bearingDeg(a, b)
	return fmt.Sprintf("hướng %s → %s", compass8(brg+180), compass8(brg))
}

// ProposeRoute builds one route following a [lng,lat] line in the order
// given, labeled direction, annotated against the current route store
// (SimilarRouteID / GeneratedRouteID). hash fingerprints the source
// geometry (see geomHash). matchByEndpoints: see ProposeRoutesForLine.
func ProposeRoute(layerID, featureID, baseName string, line [][2]float64, spacingM float64, direction, hash string, matchByEndpoints bool) AutoRouteProposal {
	if spacingM <= 0 {
		spacingM = float64(getConfig().AutoWaypointSpacingM)
	}
	pts := gis.ResampleLine(line, spacingM)
	wps := make([]string, 0, len(pts))
	for _, p := range pts[1 : len(pts)-1] {
		wps = append(wps, fmtLatLng(p))
	}
	p := AutoRouteProposal{
		Name:        fmt.Sprintf("%s – %s", baseName, directionLabel(pts[0], pts[len(pts)-1])),
		Origin:      fmtLatLng(pts[0]),
		Destination: fmtLatLng(pts[len(pts)-1]),
		Waypoints:   strings.Join(wps, "|"),
		Direction:   direction, GisLayerID: layerID, GisFeatureID: featureID,
		GisGeomHash: hash, LengthM: math.Round(gis.LineLengthM(line)), LegCount: len(pts) - 1,
	}
	annotateExisting(&p, listRoutes(), matchByEndpoints)
	return p
}

// GeomHash is geomHash's exported form, for callers building their own
// lines (internal/traffic's polygon-zone crossing roads).
func GeomHash(line [][2]float64, spacingM float64) string {
	if spacingM <= 0 {
		spacingM = float64(getConfig().AutoWaypointSpacingM)
	}
	return geomHash(line, spacingM)
}

// ProposeRoutesForLine builds the route(s) following one drawn [lng,lat]
// line: forward (as drawn) and, when bothDirections, reverse — both
// carrying the same geometry fingerprint. matchByEndpoints is for callers
// (internal/traffic's polygon-zone suggestions) where one zone has several
// generated routes per direction (one per crossing road), so "already
// generated" must also mean "same stretch", not just same zone+direction.
func ProposeRoutesForLine(layerID, featureID, baseName string, line [][2]float64, spacingM float64, bothDirections, matchByEndpoints bool) []AutoRouteProposal {
	if len(line) < 2 {
		return nil
	}
	hash := GeomHash(line, spacingM)
	out := []AutoRouteProposal{ProposeRoute(layerID, featureID, baseName, line, spacingM, RouteDirForward, hash, matchByEndpoints)}
	if bothDirections {
		out = append(out, ProposeRoute(layerID, featureID, baseName, gis.ReverseLine(line), spacingM, RouteDirReverse, hash, matchByEndpoints))
	}
	return out
}

// annotateExisting marks a proposal that an existing route already covers.
func annotateExisting(p *AutoRouteProposal, routes []*Route, matchByEndpoints bool) {
	oLat, oLng := parseLatLng(p.Origin)
	dLat, dLng := parseLatLng(p.Destination)
	for _, r := range routes {
		roLat, roLng := parseLatLng(r.Origin)
		rdLat, rdLng := parseLatLng(r.Destination)
		near := gis.DistanceM(oLat, oLng, roLat, roLng) <= similarRouteRadiusM &&
			gis.DistanceM(dLat, dLng, rdLat, rdLng) <= similarRouteRadiusM
		if r.Source == RouteSourceGisAuto && r.GisFeatureID == p.GisFeatureID && r.Direction == p.Direction && (near || !matchByEndpoints) {
			p.GeneratedRouteID = r.ID
			p.GeomChanged = r.GisGeomHash != p.GisGeomHash
			continue
		}
		if !near {
			continue
		}
		linked := r.GisFeatureID == p.GisFeatureID
		// Prefer a route already linked to this zone over any other match.
		if p.SimilarRouteID == "" || (linked && !p.SimilarLinked) {
			p.SimilarRouteID, p.SimilarRouteName, p.SimilarLinked = r.ID, r.Name, linked
		}
	}
}

// proposeForLayer builds proposals for the line ("tuyến") features of a
// layer — every one, or only featureIDs when given. Points and polygons
// are reported as skipped: a point has no direction to follow, and a
// polygon zone's crossing roads come from internal/traffic's Flow-based
// suggestions instead.
func proposeForLayer(layerID string, featureIDs []string, spacingM float64, bothDirections bool) ([]AutoRouteProposal, []AutoGenSkipped, error) {
	if _, ok := gis.GetLayer(layerID); !ok {
		return nil, nil, fmt.Errorf("gis layer not found: %s", layerID)
	}
	want := map[string]bool{}
	for _, id := range featureIDs {
		want[id] = true
	}
	proposals := []AutoRouteProposal{}
	skipped := []AutoGenSkipped{}
	for _, f := range gis.ListFeatures(layerID) {
		if len(want) > 0 && !want[f.ID] {
			continue
		}
		label := f.Label
		if label == "" {
			label = "(chưa đặt tên)"
		}
		switch {
		case f.Kind == gis.FeatureKindSegment && len(f.Line) >= 2:
			proposals = append(proposals, ProposeRoutesForLine(layerID, f.ID, label, f.Line, spacingM, bothDirections, false)...)
		case f.Kind == gis.FeatureKindPolygon:
			skipped = append(skipped, AutoGenSkipped{f.ID, label, "Vùng — dùng \"Gợi ý trục cắt ngang vùng\" để chọn các tuyến đi qua vùng"})
		case f.Kind == gis.FeatureKindPoint:
			skipped = append(skipped, AutoGenSkipped{f.ID, label, "Điểm — không có hướng tuyến để sinh, cần vẽ dạng tuyến hoặc vùng"})
		default:
			skipped = append(skipped, AutoGenSkipped{f.ID, label, "Hình dạng không hợp lệ"})
		}
	}
	return proposals, skipped, nil
}

// AutoCommitItem is one accepted proposal: Action "create" adds it as a
// new auto-generated route; "link" instead attaches the existing route
// RouteID to the proposal's zone + direction (keeping that route's own
// points, name and Source).
type AutoCommitItem struct {
	Action  string `json:"action"`
	RouteID string `json:"routeId,omitempty"`
	AutoRouteProposal
}

// commitAutoRoutes applies items, stopping at the first invalid one
// (earlier items stay applied — each is an independent route save).
func commitAutoRoutes(items []AutoCommitItem) (created, linked int, err error) {
	for i, it := range items {
		switch it.Action {
		case "create":
			rt := Route{
				Name: strings.TrimSpace(it.Name), Origin: it.Origin, Destination: it.Destination, Waypoints: it.Waypoints,
				Source: RouteSourceGisAuto, GisLayerID: it.GisLayerID, GisFeatureID: it.GisFeatureID,
				Direction: it.Direction, GisGeomHash: it.GisGeomHash,
			}
			if rt.Name == "" || rt.Origin == "" || rt.Destination == "" {
				return created, linked, fmt.Errorf("item %d: name, origin and destination are required", i)
			}
			if err := validateRouteLink(&rt, nil); err != nil {
				return created, linked, fmt.Errorf("item %d: %w", i, err)
			}
			if _, err := createRoute(&rt); err != nil {
				return created, linked, err
			}
			created++
		case "link":
			r, ok := getRoute(it.RouteID)
			if !ok {
				return created, linked, fmt.Errorf("item %d: route %q not found", i, it.RouteID)
			}
			upd := *r
			upd.GisLayerID, upd.GisFeatureID, upd.Direction = it.GisLayerID, it.GisFeatureID, it.Direction
			if err := validateRouteLink(&upd, nil); err != nil {
				return created, linked, fmt.Errorf("item %d: %w", i, err)
			}
			if err := updateRoute(&upd); err != nil {
				return created, linked, err
			}
			linked++
		default:
			return created, linked, fmt.Errorf("item %d: unknown action %q", i, it.Action)
		}
	}
	return created, linked, nil
}

// POST /api/traveltime/gis-autogen/preview — admin only.
//
//	{"layerId":"", "featureIds":[], "spacingM":300, "bothDirections":true}
func handleGisAutogenPreview(w http.ResponseWriter, r *http.Request) {
	if !requireAdmin(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		LayerID        string   `json:"layerId"`
		FeatureIDs     []string `json:"featureIds"`
		SpacingM       float64  `json:"spacingM"`
		BothDirections bool     `json:"bothDirections"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.SpacingM < 0 || req.SpacingM > 0 && req.SpacingM < 50 {
		http.Error(w, "spacingM must be >= 50", http.StatusBadRequest)
		return
	}
	proposals, skipped, err := proposeForLayer(req.LayerID, req.FeatureIDs, req.SpacingM, req.BothDirections)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"proposals": proposals, "skipped": skipped})
}

// POST /api/traveltime/gis-autogen/commit — admin only.
//
//	{"items":[{"action":"create", ...proposal}, {"action":"link","routeId":"r_..", ...proposal}]}
func handleGisAutogenCommit(w http.ResponseWriter, r *http.Request) {
	if !requireAdmin(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Items []AutoCommitItem `json:"items"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	created, linked, err := commitAutoRoutes(req.Items)
	if err != nil {
		http.Error(w, fmt.Sprintf("%v (đã tạo %d, đã gắn %d trước khi lỗi)", err, created, linked), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]int{"created": created, "linked": linked})
}
