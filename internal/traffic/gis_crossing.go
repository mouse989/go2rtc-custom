package traffic

// gis_crossing.go — for a polygon ("vùng") GIS zone, suggest the roads
// crossing it as Routing routes, so the zone's TTI can be collected
// without drawing each road by hand ("khu vực gồm nhiều tuyến cắt
// ngang"). Road geometry comes from the latest Flow Capture scan of every
// enabled region: each Flow result is one DIRECTIONAL road stretch (its
// link points run in travel direction) with a street name and road class,
// which is exactly what a route needs. Here Flow is only used to find the
// roads; the zone's TTI itself is then measured by Routing.

import (
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"

	"github.com/AlexxIT/go2rtc/internal/gis"
	"github.com/AlexxIT/go2rtc/internal/traveltime"
)

const (
	crossingDensifyM   = 20.0 // resolution for finding where a road enters/leaves the zone
	crossingMinLengthM = 80.0 // ignore pieces shorter than this (a corner clipped by the zone edge)
	crossingDedupM     = 30.0 // two pieces this close at both ends are the same stretch (overlapping region scans)
	crossingSameDirDeg = 60.0 // pieces of one road within this bearing difference are one direction
	crossingJoinGapM   = 5.0  // consecutive pieces closer than this are joined without a duplicate point
)

// crossingPiece is the part of one Flow result inside the zone, plus one
// densified point of margin on each side.
type crossingPiece struct {
	road    string
	line    [][2]float64 // [lng,lat], travel direction
	bearing float64
}

func bearingLngLat(a, b [2]float64) float64 {
	lat1, lat2 := a[1]*math.Pi/180, b[1]*math.Pi/180
	dLng := (b[0] - a[0]) * math.Pi / 180
	y := math.Sin(dLng) * math.Cos(lat2)
	x := math.Cos(lat1)*math.Sin(lat2) - math.Sin(lat1)*math.Cos(lat2)*math.Cos(dLng)
	return math.Mod(math.Atan2(y, x)*180/math.Pi+360, 360)
}

func angleDiff(a, b float64) float64 {
	d := math.Mod(math.Abs(a-b), 360)
	if d > 180 {
		d = 360 - d
	}
	return d
}

// crossingPieces clips one Flow result to the zone ring. maxFrc filters by
// road class (FunctionalClass 1 = most important); a result with no class
// info (0) is kept.
func crossingPieces(r flowResult, ring [][2]float64, maxFrc int) []crossingPiece {
	frc := 0
	var line [][2]float64
	for _, l := range r.Links {
		if l.FunctionalClass > 0 && (frc == 0 || l.FunctionalClass < frc) {
			frc = l.FunctionalClass
		}
		for _, p := range l.Points {
			pt := [2]float64{p[1], p[0]}
			if n := len(line); n == 0 || line[n-1] != pt {
				line = append(line, pt)
			}
		}
	}
	if len(line) < 2 || (maxFrc > 0 && frc > maxFrc) {
		return nil
	}

	dense := gis.ResampleLine(line, crossingDensifyM)
	var out []crossingPiece
	for i := 0; i < len(dense); {
		if !gis.PointInPolygon(dense[i][1], dense[i][0], ring) {
			i++
			continue
		}
		j := i
		for j+1 < len(dense) && gis.PointInPolygon(dense[j+1][1], dense[j+1][0], ring) {
			j++
		}
		from, to := i, j
		if from > 0 {
			from--
		}
		if to < len(dense)-1 {
			to++
		}
		piece := append([][2]float64(nil), dense[from:to+1]...)
		if len(piece) >= 2 && gis.LineLengthM(piece) >= crossingMinLengthM {
			out = append(out, crossingPiece{road: r.Description, line: piece, bearing: bearingLngLat(piece[0], piece[len(piece)-1])})
		}
		i = j + 1
	}
	return out
}

// mergeCrossingGroup joins one road-direction's pieces into a single line:
// near-duplicate pieces (the same stretch seen in two overlapping region
// scans) are dropped, the rest ordered along the direction of travel.
func mergeCrossingGroup(pieces []crossingPiece) [][2]float64 {
	var uniq []crossingPiece
	for _, p := range pieces {
		dup := false
		for _, u := range uniq {
			if gis.DistanceM(p.line[0][1], p.line[0][0], u.line[0][1], u.line[0][0]) <= crossingDedupM &&
				gis.DistanceM(p.line[len(p.line)-1][1], p.line[len(p.line)-1][0], u.line[len(u.line)-1][1], u.line[len(u.line)-1][0]) <= crossingDedupM {
				dup = true
				break
			}
		}
		if !dup {
			uniq = append(uniq, p)
		}
	}
	// Order by projection of each piece's start onto the travel direction.
	ref := uniq[0].line[0]
	brg := uniq[0].bearing * math.Pi / 180
	ux, uy := math.Sin(brg), math.Cos(brg)
	proj := func(p [2]float64) float64 {
		x := (p[0] - ref[0]) * 111320 * math.Cos(ref[1]*math.Pi/180)
		y := (p[1] - ref[1]) * 111320
		return x*ux + y*uy
	}
	sort.SliceStable(uniq, func(i, j int) bool { return proj(uniq[i].line[0]) < proj(uniq[j].line[0]) })

	var line [][2]float64
	for _, p := range uniq {
		pts := p.line
		if n := len(line); n > 0 && gis.DistanceM(line[n-1][1], line[n-1][0], pts[0][1], pts[0][0]) <= crossingJoinGapM {
			pts = pts[1:]
		}
		line = append(line, pts...)
	}
	return line
}

// CrossingRoadsResult is the polygon-zone suggestion response — same
// shape the line-zone preview returns, so www/admin.html renders both
// with one table.
type CrossingRoadsResult struct {
	Proposals []traveltime.AutoRouteProposal `json:"proposals"`
	Skipped   []traveltime.AutoGenSkipped    `json:"skipped"`
	Note      string                         `json:"note,omitempty"`
}

// computeCrossingRoads suggests routes for the roads crossing a polygon
// zone. Each observed travel direction of a road becomes its own route
// (forward = heading in [0°,180°), reverse otherwise); bothDirections
// adds the opposite direction for a road Flow only reported one way.
func computeCrossingRoads(layerID, featureID string, spacingM float64, bothDirections bool, maxFrc int) (*CrossingRoadsResult, error) {
	f, ok := gis.GetFeature(featureID)
	if !ok || f.LayerID != layerID {
		return nil, fmt.Errorf("gis feature not found in layer: %s", featureID)
	}
	if f.Kind != gis.FeatureKindPolygon || len(f.Line) < 3 {
		return nil, fmt.Errorf("khu vực %q không phải dạng vùng", f.Label)
	}
	label := f.Label
	if label == "" {
		label = "(chưa đặt tên)"
	}
	res := &CrossingRoadsResult{Proposals: []traveltime.AutoRouteProposal{}, Skipped: []traveltime.AutoGenSkipped{}}

	scans, err := latestFlowScanPerRegion()
	if err != nil {
		return nil, err
	}
	// Group pieces: one group per (road, direction). Unnamed results are
	// never merged with each other — they may be entirely different roads.
	type group struct {
		road   string
		pieces []crossingPiece
	}
	var groups []*group
	latest := ""
	for _, sc := range scans {
		raw, err := rawFlowScanJSON(sc.ID)
		if err != nil {
			continue
		}
		results, _, err := parseFlowResults([]byte(raw))
		if err != nil {
			continue
		}
		if sc.ScannedAt > latest {
			latest = sc.ScannedAt
		}
		for _, r := range results {
			for _, p := range crossingPieces(r, f.Line, maxFrc) {
				var g *group
				if p.road != "" {
					for _, cand := range groups {
						if cand.road == p.road && angleDiff(cand.pieces[0].bearing, p.bearing) <= crossingSameDirDeg {
							g = cand
							break
						}
					}
				}
				if g == nil {
					g = &group{road: p.road}
					groups = append(groups, g)
				}
				g.pieces = append(g.pieces, p)
			}
		}
	}
	if len(scans) == 0 {
		res.Note = "Chưa có dữ liệu Flow Capture nào — cần bật quét traffic để tìm các đường đi qua vùng."
		return res, nil
	}
	res.Note = fmt.Sprintf("Tìm từ lượt quét Flow mới nhất của %d vùng quét (gần nhất lúc %s).", len(scans), latest)

	type roadLine struct {
		road string
		line [][2]float64
		dir  string
	}
	var lines []roadLine
	for _, g := range groups {
		line := mergeCrossingGroup(g.pieces)
		if len(line) < 2 {
			continue
		}
		dir := traveltime.RouteDirForward
		if bearingLngLat(line[0], line[len(line)-1]) >= 180 {
			dir = traveltime.RouteDirReverse
		}
		lines = append(lines, roadLine{g.road, line, dir})
	}
	if bothDirections {
		for _, rl := range lines {
			if rl.road == "" {
				continue
			}
			hasOpposite := false
			for _, o := range lines {
				if o.road == rl.road && o.dir != rl.dir {
					hasOpposite = true
					break
				}
			}
			if !hasOpposite {
				opp := traveltime.RouteDirReverse
				if rl.dir == traveltime.RouteDirReverse {
					opp = traveltime.RouteDirForward
				}
				lines = append(lines, roadLine{rl.road, gis.ReverseLine(rl.line), opp})
			}
		}
	}
	sort.SliceStable(lines, func(i, j int) bool {
		if lines[i].road != lines[j].road {
			return lines[i].road < lines[j].road
		}
		return lines[i].dir < lines[j].dir
	})

	for _, rl := range lines {
		road := rl.road
		if road == "" {
			road = "(đường chưa rõ tên)"
		}
		res.Proposals = append(res.Proposals, traveltime.ProposeRoute(layerID, featureID, label+" – "+road, rl.line, spacingM,
			rl.dir, traveltime.GeomHash(rl.line, spacingM), true))
	}
	if len(res.Proposals) == 0 {
		res.Note += " Không tìm thấy đường nào (theo cấp đường đã chọn) đi qua vùng này."
	}
	return res, nil
}

// handleGisCrossingRoads  GET /api/traffic/gis-crossing-roads — admin only.
//
//	?layerId=&featureId=&spacingM=300&both=1&maxFrc=3
func handleGisCrossingRoads(w http.ResponseWriter, r *http.Request) {
	if !requireTrafficAccess(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	spacingM, _ := strconv.ParseFloat(q.Get("spacingM"), 64)
	if spacingM > 0 && spacingM < 50 {
		http.Error(w, "spacingM must be >= 50", http.StatusBadRequest)
		return
	}
	maxFrc, _ := strconv.Atoi(q.Get("maxFrc"))
	res, err := computeCrossingRoads(q.Get("layerId"), q.Get("featureId"), spacingM, q.Get("both") == "1", maxFrc)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, res)
}
