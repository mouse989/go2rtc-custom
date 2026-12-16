package traffic

// gis_flow_links.go — "dữ liệu Flow thật, đã lọc qua GIS" for the Thống kê
// page's Flow source.
//
// computeGisStats counts a Flow link toward a zone when the link's FIRST
// point falls inside it — one point decides for the whole link. The map
// used to draw only the GIS geometry the admin had drawn, so a link that
// runs A→B→C with only A–B inside the zone had its B–C part counted in the
// table yet drawn nowhere and listed nowhere (the outside-hotspot list
// excludes it too, by the same first-point rule).
//
// This builds the missing view: every Flow link that touches the layer's
// zones, with its REAL road geometry cut into pieces — inside a zone vs.
// outside every zone — so the map can draw the whole link and the page can
// list the stretches that lie outside the drawn GIS. The zone table's own
// numbers are untouched (still first-point matching); every piece of a link
// carries the link's own TTI (per-sub-segment TTI is a later step).

import (
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/AlexxIT/go2rtc/internal/gis"
	"github.com/AlexxIT/go2rtc/internal/trafficmetrics"
)

const (
	flowLinkMarginM = 500.0 // a link must come within this of some zone to be considered
	flowLinkStepM   = 20.0  // densify step used to decide inside/outside
	flowLinkMinRunM = 30.0  // an inside/outside flip shorter than this is absorbed (GPS/shape jitter)
	maxFlowLinks    = 2000
)

// GisFlowPiece is one stretch of a link: either inside one GIS zone
// (FeatureID set) or outside every zone of the layer.
type GisFlowPiece struct {
	Inside    bool         `json:"inside"`
	FeatureID string       `json:"featureId,omitempty"`
	LengthM   float64      `json:"lengthM"`
	Line      [][2]float64 `json:"line"` // [lng,lat], travel order
}

// GisFlowLink is one Flow road (a "result": named road or unnamed link)
// that touches the layer, with its stats over the range (same averaging as
// the zone table) and its real geometry cut by the GIS.
type GisFlowLink struct {
	Key            string  `json:"key"`
	Description    string  `json:"description"`
	RegionName     string  `json:"regionName"`
	ScanCount      int     `json:"scanCount"`
	CongestedCount int     `json:"congestedCount"`
	AvgTTI         float64 `json:"avgTti"`
	LOSLabel       string  `json:"losLabel"`
	LengthM        float64 `json:"lengthM"`
	LastSeenAt     string  `json:"lastSeenAt,omitempty"` // newest scan with tti >= minTTI
	// FirstLat/FirstLng identify an unnamed link (see computeFlowLinkTimeline).
	FirstLat float64 `json:"firstLat"`
	FirstLng float64 `json:"firstLng"`

	// FeatureID is the zone the zone table counts this link toward (its
	// first point's zone); "" when the first point is outside every zone.
	FeatureID string `json:"featureId,omitempty"`
	// ZoneIDs: every zone one of the link's inside pieces lies in.
	ZoneIDs []string `json:"zoneIds"`

	InsideM  float64        `json:"insideM"`
	OutsideM float64        `json:"outsideM"`
	Pieces   []GisFlowPiece `json:"pieces"`
}

// GisFlowLinksReport is computeGisFlowLinks' result.
type GisFlowLinksReport struct {
	LayerID   string        `json:"layerId"`
	LayerName string        `json:"layerName"`
	Links     []GisFlowLink `json:"links"`
	Truncated bool          `json:"truncated,omitempty"`
}

type flowLinkAgg struct {
	description, region  string
	scanCount, congested int
	ttiSum               float64
	latestAt             time.Time
	lastCongestedAt      time.Time
	scanID               int64
	lengthM              float64
	firstLat, firstLng   float64
	lastLat, lastLng     float64
}

// flowLinkKey identifies one Flow road section: region + name + first point
// (5 decimals ≈ 1 m). The name alone is NOT unique — the same street name is
// reused by physically different sections — so two same-named sections must
// never be merged into one link (their stats, geometry and charts would
// otherwise belong to whichever section happened to come first). An unnamed
// section is identified by region + first point.
func flowLinkKey(region, description string, firstLat, firstLng float64) string {
	if description != "" {
		return fmt.Sprintf("%s|%s|@%.5f,%.5f", region, description, firstLat, firstLng)
	}
	return fmt.Sprintf("%s|@%.5f,%.5f", region, firstLat, firstLng)
}

// zoneBox is a feature's bounding box in degrees, already grown by its own
// radius plus flowLinkMarginM.
type zoneBox struct{ minLat, maxLat, minLng, maxLng float64 }

func (b zoneBox) intersects(o zoneBox) bool {
	return b.minLat <= o.maxLat && o.minLat <= b.maxLat && b.minLng <= o.maxLng && o.minLng <= b.maxLng
}

func growBox(b zoneBox, meters float64) zoneBox {
	dLat := meters / 111320.0
	midLat := (b.minLat + b.maxLat) / 2
	dLng := meters / (111320.0 * math.Max(math.Cos(midLat*math.Pi/180), 0.01))
	return zoneBox{b.minLat - dLat, b.maxLat + dLat, b.minLng - dLng, b.maxLng + dLng}
}

func layerZoneBoxes(layerID string) []zoneBox {
	var out []zoneBox
	for _, f := range gis.ListFeatures(layerID) {
		b := zoneBox{math.Inf(1), math.Inf(-1), math.Inf(1), math.Inf(-1)}
		add := func(lat, lng float64) {
			b.minLat, b.maxLat = math.Min(b.minLat, lat), math.Max(b.maxLat, lat)
			b.minLng, b.maxLng = math.Min(b.minLng, lng), math.Max(b.maxLng, lng)
		}
		switch f.Kind {
		case gis.FeatureKindPoint:
			add(f.Lat, f.Lng)
		case gis.FeatureKindSegment, gis.FeatureKindPolygon:
			for _, p := range f.Line {
				add(p[1], p[0])
			}
		}
		if math.IsInf(b.minLat, 1) {
			continue
		}
		out = append(out, growBox(b, f.RadiusM+flowLinkMarginM))
	}
	return out
}

// flowLinkRun is a maximal stretch of densified points sharing one state.
type flowLinkRun struct {
	inside bool
	feat   string
	pts    [][2]float64
}

func (r *flowLinkRun) key() string { return fmt.Sprintf("%t|%s", r.inside, r.feat) }

// splitLineByGIS cuts line ([lng,lat], travel order) into pieces by which
// zone of the layer each stretch lies in (or none). The inside/outside
// decision is taken every flowLinkStepM along the line; flips shorter than
// flowLinkMinRunM are absorbed into the stretch before them.
func splitLineByGIS(layerID string, line [][2]float64) []GisFlowPiece {
	dense := gis.ResampleLine(line, flowLinkStepM)
	if len(dense) < 2 {
		return nil
	}
	type state struct {
		inside bool
		feat   string
	}
	states := make([]state, len(dense))
	for i, p := range dense {
		if f, _, ok := gis.MatchFeatureInLayer(layerID, p[1], p[0]); ok {
			states[i] = state{true, f.ID}
		}
	}

	// Runs, with the boundary placed at the midpoint between the two
	// differing samples so neighbouring pieces touch.
	var runs []*flowLinkRun
	cur := &flowLinkRun{inside: states[0].inside, feat: states[0].feat, pts: [][2]float64{dense[0]}}
	for i := 1; i < len(dense); i++ {
		if states[i] == (state{cur.inside, cur.feat}) {
			cur.pts = append(cur.pts, dense[i])
			continue
		}
		mid := [2]float64{(dense[i-1][0] + dense[i][0]) / 2, (dense[i-1][1] + dense[i][1]) / 2}
		cur.pts = append(cur.pts, mid)
		runs = append(runs, cur)
		cur = &flowLinkRun{inside: states[i].inside, feat: states[i].feat, pts: [][2]float64{mid, dense[i]}}
	}
	runs = append(runs, cur)

	var merged []*flowLinkRun
	for i, r := range runs {
		if n := len(merged); n > 0 {
			prev := merged[n-1]
			short := i < len(runs)-1 && gis.LineLengthM(r.pts) < flowLinkMinRunM
			if short || prev.key() == r.key() {
				prev.pts = append(prev.pts, r.pts[1:]...) // r.pts[0] is prev's last point already
				continue
			}
		}
		merged = append(merged, r)
	}

	pieces := make([]GisFlowPiece, 0, len(merged))
	for _, r := range merged {
		pieces = append(pieces, GisFlowPiece{Inside: r.inside, FeatureID: r.feat, LengthM: math.Round(gis.LineLengthM(r.pts)), Line: r.pts})
	}
	return pieces
}

// computeGisFlowLinks returns every Flow link of [from, to] that touches
// the layer's zones, with real geometry cut by the GIS. A link is included
// when at least one stretch of it lies inside a zone — links entirely
// outside every zone are the outside-hotspot list's job.
func computeGisFlowLinks(layerID string, from, to time.Time, minTTI float64) (*GisFlowLinksReport, error) {
	if err := validateHistoryRange(from, to); err != nil {
		return nil, err
	}
	layer, ok := gis.GetLayer(layerID)
	if !ok {
		return nil, fmt.Errorf("gis layer not found: %s", layerID)
	}
	if minTTI <= 0 {
		minTTI = defaultHotspotMinTTI()
	}
	report := &GisFlowLinksReport{LayerID: layerID, LayerName: layer.Name, Links: []GisFlowLink{}}
	if flowCaptureDB == nil {
		return report, nil
	}
	boxes := layerZoneBoxes(layerID)
	if len(boxes) == 0 {
		return report, nil
	}

	fromStr, toStr := from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339)
	rows, err := flowCaptureDB.Query(`
		SELECT fsc.region_name, fsc.scanned_at, fs.description, fs.length_m, fs.tti_fused,
		       fs.first_lat, fs.first_lng, fs.last_lat, fs.last_lng, fs.scan_id
		FROM flow_segments fs
		JOIN flow_scans fsc ON fsc.id = fs.scan_id
		WHERE fsc.scanned_at >= ? AND fsc.scanned_at <= ? AND fs.sub_index = -1
		  AND fs.first_lat IS NOT NULL AND fs.last_lat IS NOT NULL
	`, fromStr, toStr)
	if err != nil {
		return nil, fmt.Errorf("query flow_segments: %w", err)
	}
	defer rows.Close()

	aggs := map[string]*flowLinkAgg{}
	for rows.Next() {
		var region, scannedAtStr, desc string
		var lengthM, tti, fLat, fLng, lLat, lLng float64
		var scanID int64
		if err := rows.Scan(&region, &scannedAtStr, &desc, &lengthM, &tti, &fLat, &fLng, &lLat, &lLng, &scanID); err != nil {
			return nil, fmt.Errorf("scan flow_segments row: %w", err)
		}
		at, err := time.Parse(time.RFC3339, scannedAtStr)
		if err != nil {
			continue
		}
		key := flowLinkKey(region, desc, fLat, fLng)
		a := aggs[key]
		if a == nil {
			a = &flowLinkAgg{description: desc, region: region}
			aggs[key] = a
		}
		a.scanCount++
		a.ttiSum += tti
		if tti >= minTTI {
			a.congested++
			if at.After(a.lastCongestedAt) {
				a.lastCongestedAt = at
			}
		}
		if at.After(a.latestAt) { // the newest scan's shape is the current one
			a.latestAt = at
			a.scanID, a.lengthM = scanID, lengthM
			a.firstLat, a.firstLng, a.lastLat, a.lastLng = fLat, fLng, lLat, lLng
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate flow_segments rows: %w", err)
	}

	// Cheap pre-filter before any raw_json is parsed: no point of a link
	// can be farther from its first point than the link is long, so a link
	// whose first point is farther than that from every zone box can't
	// touch the layer.
	keys := make([]string, 0, len(aggs))
	for k, a := range aggs {
		reach := growBox(zoneBox{a.firstLat, a.firstLat, a.firstLng, a.firstLng}, math.Max(a.lengthM, flowLinkMarginM)+flowLinkMarginM)
		for _, b := range boxes {
			if reach.intersects(b) {
				keys = append(keys, k)
				break
			}
		}
	}
	sort.Strings(keys)

	losLevels := trafficmetrics.GetConfig().LOSLevels
	parsedByScan := map[int64][]flowResult{}
	for _, k := range keys {
		a := aggs[k]
		results, cached := parsedByScan[a.scanID]
		if !cached {
			if raw, err := rawFlowScanJSON(a.scanID); err == nil {
				if parsed, _, err := parseFlowResults([]byte(raw)); err == nil {
					results = parsed
				}
			}
			parsedByScan[a.scanID] = results
		}
		match := findMatchingFlowResult(results, a.description, a.firstLat, a.firstLng)
		if match == nil {
			continue
		}
		var line [][2]float64
		for _, p := range flattenFlowResultPoints(match) { // [lat,lng] → [lng,lat]
			pt := [2]float64{p[1], p[0]}
			if n := len(line); n == 0 || line[n-1] != pt {
				line = append(line, pt)
			}
		}
		if len(line) < 2 {
			continue
		}
		pieces := splitLineByGIS(layerID, line)
		link := GisFlowLink{
			Key: k, Description: a.description, RegionName: a.region, FirstLat: a.firstLat, FirstLng: a.firstLng,
			ScanCount: a.scanCount, CongestedCount: a.congested,
			AvgTTI: round2(a.ttiSum / float64(a.scanCount)), LengthM: math.Round(gis.LineLengthM(line)),
			Pieces: pieces, ZoneIDs: []string{},
		}
		link.LOSLabel = trafficmetrics.ClassifyLOS(a.ttiSum/float64(a.scanCount), losLevels).Label
		if !a.lastCongestedAt.IsZero() {
			link.LastSeenAt = a.lastCongestedAt.UTC().Format(time.RFC3339)
		}
		if f, _, ok := gis.MatchFeatureInLayer(layerID, a.firstLat, a.firstLng); ok {
			link.FeatureID = f.ID
		}
		seenZone := map[string]bool{}
		for _, p := range pieces {
			if p.Inside {
				link.InsideM += p.LengthM
				if !seenZone[p.FeatureID] {
					seenZone[p.FeatureID] = true
					link.ZoneIDs = append(link.ZoneIDs, p.FeatureID)
				}
			} else {
				link.OutsideM += p.LengthM
			}
		}
		if link.InsideM <= 0 {
			continue // doesn't touch any zone
		}
		report.Links = append(report.Links, link)
	}

	sort.SliceStable(report.Links, func(i, j int) bool { return report.Links[i].CongestedCount > report.Links[j].CongestedCount })
	if len(report.Links) > maxFlowLinks {
		report.Links, report.Truncated = report.Links[:maxFlowLinks], true
	}
	return report, nil
}

// flowLinkMatchM: how close two first points must be to be the same section.
const flowLinkMatchM = 5.0

// computeFlowLinkTimeline charts ONE Flow road — every row of it in the
// region, whether or not a GIS zone covers it — by time of day and by day.
// A section matches by description AND first point (an unnamed one by its
// first point alone) — the same identity computeGisFlowLinks gave it, see
// flowLinkKey. Only when no first point is given (0,0) does a named road fall
// back to matching by name alone, merging every same-named section.
func computeFlowLinkTimeline(region, description string, firstLat, firstLng float64, from, to time.Time, minTTI float64) (*HotspotTimeline, error) {
	if region == "" {
		return nil, fmt.Errorf("region is required")
	}
	if description == "" && firstLat == 0 && firstLng == 0 {
		return nil, fmt.Errorf("description or first point is required")
	}
	havePoint := firstLat != 0 || firstLng != 0
	accept := func(desc string, lat, lng float64) bool {
		if desc != description {
			return false
		}
		if !havePoint { // legacy name-only request
			return true
		}
		return haversine(lat, lng, firstLat, firstLng) <= flowLinkMatchM
	}
	tl, err := hotspotTimelineCore(region, flowLinkKey(region, description, firstLat, firstLng), from, to, minTTI, 0, nil, accept)
	return tl, err
}
