package jamtiles

// gisstats.go — statistics of the stored jam history per GIS feature (point with
// radius, segment corridor, polygon). The history is stored for the whole city;
// the GIS filter is applied here, at read time, so features added later can be
// analysed over everything already stored.
//
// Only cycles with LIVE data count: a cycle in which none of a feature's tiles
// was fresh is "no data", never "free-flowing".

import (
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/AlexxIT/go2rtc/internal/gis"
)

const (
	maxHistDays      = 31
	maxFeatureTiles  = 1000
	densifyStepM     = 4.0
	metersPerDegLat  = 110574.0
	metersPerDegLng0 = 111320.0
)

// featGeom is one GIS feature prepared for evaluation in local metres.
type featGeom struct {
	ID, Label, Kind string
	Lat, Lng        float64
	Line            [][2]float64 // [lng,lat] as stored (for drawing)
	RadiusM         float64
	kx, ky          float64
	lat0, lng0      float64
	pts             [][2]float64 // corridor centre line / polygon ring, local metres
	minX, minY      float64
	maxX, maxY      float64 // bbox incl. radius
	tiles           []Tile
}

func (f *featGeom) local(lng, lat float64) (float64, float64) {
	return (lng - f.lng0) * f.kx, (lat - f.lat0) * f.ky
}

// prepFeature builds the evaluation geometry; ok=false when the feature has no usable shape.
func prepFeature(ft *gis.Feature, zoom int) (*featGeom, bool) {
	f := &featGeom{ID: ft.ID, Label: ft.Label, Kind: string(ft.Kind), RadiusM: ft.RadiusM, Lat: ft.Lat, Lng: ft.Lng, Line: ft.Line}
	var lngs, lats []float64
	switch ft.Kind {
	case gis.FeatureKindPoint:
		if ft.RadiusM <= 0 {
			return nil, false
		}
		lngs, lats = []float64{ft.Lng}, []float64{ft.Lat}
	case gis.FeatureKindSegment:
		if len(ft.Line) < 2 || ft.RadiusM <= 0 {
			return nil, false
		}
		for _, p := range ft.Line {
			lngs, lats = append(lngs, p[0]), append(lats, p[1])
		}
	case gis.FeatureKindPolygon:
		if len(ft.Line) < 3 {
			return nil, false
		}
		for _, p := range ft.Line {
			lngs, lats = append(lngs, p[0]), append(lats, p[1])
		}
	default:
		return nil, false
	}
	f.lng0, f.lat0 = lngs[0], lats[0]
	f.ky = metersPerDegLat
	f.kx = metersPerDegLng0 * math.Cos(f.lat0*math.Pi/180)
	f.minX, f.minY, f.maxX, f.maxY = math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	for i := range lngs {
		x, y := f.local(lngs[i], lats[i])
		if ft.Kind != gis.FeatureKindPoint {
			f.pts = append(f.pts, [2]float64{x, y})
		}
		f.minX, f.maxX = math.Min(f.minX, x), math.Max(f.maxX, x)
		f.minY, f.maxY = math.Min(f.minY, y), math.Max(f.maxY, y)
	}
	if ft.Kind != gis.FeatureKindPolygon {
		f.minX, f.minY, f.maxX, f.maxY = f.minX-ft.RadiusM, f.minY-ft.RadiusM, f.maxX+ft.RadiusM, f.maxY+ft.RadiusM
	}
	// tiles covering the (radius-grown) bbox
	west, south := f.lng0+f.minX/f.kx, f.lat0+f.minY/f.ky
	east, north := f.lng0+f.maxX/f.kx, f.lat0+f.maxY/f.ky
	x0, y1 := lonLatToTileF(zoom, south, west)
	x1, y0 := lonLatToTileF(zoom, north, east)
	for x := int(math.Floor(x0)); x <= int(math.Floor(x1)); x++ {
		for y := int(math.Floor(y0)); y <= int(math.Floor(y1)); y++ {
			f.tiles = append(f.tiles, Tile{zoom, x, y})
			if len(f.tiles) > maxFeatureTiles {
				return nil, false
			}
		}
	}
	return f, true
}

func distToSeg(px, py, ax, ay, bx, by float64) float64 {
	dx, dy := bx-ax, by-ay
	l2 := dx*dx + dy*dy
	t := 0.0
	if l2 > 0 {
		t = math.Max(0, math.Min(1, ((px-ax)*dx+(py-ay)*dy)/l2))
	}
	return math.Hypot(px-(ax+t*dx), py-(ay+t*dy))
}

func (f *featGeom) insidePoint(x, y float64) bool {
	switch f.Kind {
	case string(gis.FeatureKindSegment):
		for i := 0; i+1 < len(f.pts); i++ {
			if distToSeg(x, y, f.pts[i][0], f.pts[i][1], f.pts[i+1][0], f.pts[i+1][1]) <= f.RadiusM {
				return true
			}
		}
		return false
	case string(gis.FeatureKindPolygon):
		in := false
		for i, j := 0, len(f.pts)-1; i < len(f.pts); j, i = i, i+1 {
			if (f.pts[i][1] > y) != (f.pts[j][1] > y) &&
				x < (f.pts[j][0]-f.pts[i][0])*(y-f.pts[i][1])/(f.pts[j][1]-f.pts[i][1])+f.pts[i][0] {
				in = !in
			}
		}
		return in
	}
	return false
}

// segInsideCircle: length of segment a→b inside the circle of radius r at the origin.
func segInsideCircle(ax, ay, bx, by, r float64) float64 {
	dx, dy := bx-ax, by-ay
	a := dx*dx + dy*dy
	if a == 0 {
		return 0
	}
	b := 2 * (ax*dx + ay*dy)
	c := ax*ax + ay*ay - r*r
	disc := b*b - 4*a*c
	if disc <= 0 {
		return 0
	}
	sq := math.Sqrt(disc)
	t0, t1 := math.Max(0, (-b-sq)/(2*a)), math.Min(1, (-b+sq)/(2*a))
	if t1 <= t0 {
		return 0
	}
	return (t1 - t0) * math.Sqrt(a)
}

// lensInside returns the metres of each jam state of `pieces` (tile t) inside the feature.
func (f *featGeom) lensInside(t Tile, pieces []GeomPiece) [6]float64 {
	var out [6]float64
	for _, pc := range pieces {
		if pc.State < 0 || pc.State > 5 || len(pc.Pts) < 2 {
			continue
		}
		pts := make([][2]float64, len(pc.Pts))
		for i, p := range pc.Pts {
			ll := tileUnitsToLonLat(t, p.X, p.Y, 4096)
			x, y := f.local(ll[0], ll[1])
			pts[i] = [2]float64{x, y}
		}
		for i := 0; i+1 < len(pts); i++ {
			ax, ay, bx, by := pts[i][0], pts[i][1], pts[i+1][0], pts[i+1][1]
			if math.Max(ax, bx) < f.minX || math.Min(ax, bx) > f.maxX || math.Max(ay, by) < f.minY || math.Min(ay, by) > f.maxY {
				continue
			}
			if f.Kind == string(gis.FeatureKindPoint) {
				out[pc.State] += segInsideCircle(ax-0, ay-0, bx-0, by-0, f.RadiusM)
				continue
			}
			l := math.Hypot(bx-ax, by-ay)
			n := int(math.Ceil(l / densifyStepM))
			if n < 1 {
				n = 1
			}
			for k := 0; k < n; k++ {
				u := (float64(k) + 0.5) / float64(n)
				if f.insidePoint(ax+u*(bx-ax), ay+u*(by-ay)) {
					out[pc.State] += l / float64(n)
				}
			}
		}
	}
	return out
}

// ── statistics ─────────────────────────────────────────────────────────

// StatParams selects what counts as "jammed".
type StatParams struct {
	LayerID  string
	From, To time.Time
	MinState int     // 2 = any non-green, 4 = jam and worse, 5 = severe only
	MinLenM  float64 // metres of such lines inside the feature for a cycle to count
	Zoom     int     // 0 = auto
	OnlyFeat string  // restrict to one feature ID
}

// FeatureStat is one feature's result.
type FeatureStat struct {
	ID         string       `json:"id"`
	Label      string       `json:"label"`
	Kind       string       `json:"kind"`
	Lat        float64      `json:"lat,omitempty"`
	Lng        float64      `json:"lng,omitempty"`
	Line       [][2]float64 `json:"line,omitempty"`
	RadiusM    float64      `json:"radiusM"`
	Tiles      int          `json:"tiles"`
	Cycles     int          `json:"cycles"`      // collector cycles in the range
	Covered    int          `json:"covered"`     // cycles with live data for at least one tile of the feature
	Full       int          `json:"fullCovered"` // …for ALL its tiles
	Jammed     int          `json:"jammed"`
	Rate       float64      `json:"rate"` // jammed / covered
	AvgLenM    float64      `json:"avgJamLenM"`
	MaxLenM    float64      `json:"maxJamLenM"`
	WorstState int          `json:"worstState"`
	Worst2     int          `json:"cyclesWorst2"`
	Worst4     int          `json:"cyclesWorst4"`
	Worst5     int          `json:"cyclesWorst5"`
	LastJam    string       `json:"lastJam,omitempty"`
	// Timeline (only when a single feature was requested)
	Slots []SlotStat `json:"slots,omitempty"`
	Days  []DayStat  `json:"days,omitempty"`
	// JamLines: the recorded jam (≥ MinState) inside the feature as short LineStrings with
	// properties n (cycles jammed), n2/n4/n5 (cycles by state), s (worst state), last (unix).
	JamLines          *geoCollection `json:"jamLines,omitempty"`
	JamLinesTruncated bool           `json:"jamLinesTruncated,omitempty"`
}

// SlotStat is one 30-minute slot of the day (Vietnam time).
type SlotStat struct {
	Slot    int     `json:"slot"`
	Label   string  `json:"label"`
	Covered int     `json:"covered"`
	Jammed  int     `json:"jammed"`
	AvgLenM float64 `json:"avgJamLenM"`
}

// DayStat is one calendar day.
type DayStat struct {
	Date    string  `json:"date"`
	Covered int     `json:"covered"`
	Jammed  int     `json:"jammed"`
	AvgLenM float64 `json:"avgJamLenM"`
}

// StatsReport is computeGisStats' result.
type StatsReport struct {
	LayerID    string        `json:"layerId"`
	LayerName  string        `json:"layerName"`
	Zoom       int           `json:"zoom"`
	Cycles     int           `json:"cycles"`
	From       string        `json:"from"`
	To         string        `json:"to"`
	MinState   int           `json:"minState"`
	MinLenM    float64       `json:"minLenM"`
	Features   []FeatureStat `json:"features"`
	NoData     bool          `json:"noData,omitempty"`
	Skipped    int           `json:"skippedFeatures,omitempty"` // no usable shape / too many tiles
	NoShapeIDs []string      `json:"-"`
}

type cycAgg struct {
	fresh      int
	l          [6]float64
	lastSample time.Time
}

func computeGisStats(p StatParams) (*StatsReport, error) {
	if p.To.Before(p.From) {
		return nil, fmt.Errorf("to must not be before from")
	}
	if p.To.Sub(p.From) > maxHistDays*24*time.Hour {
		return nil, fmt.Errorf("khoảng thời gian tối đa %d ngày", maxHistDays)
	}
	if p.MinState != 2 && p.MinState != 4 && p.MinState != 5 {
		p.MinState = 4
	}
	if p.MinLenM <= 0 {
		p.MinLenM = 30
	}
	layer, ok := gis.GetLayer(p.LayerID)
	if !ok {
		return nil, fmt.Errorf("gis layer not found: %s", p.LayerID)
	}
	rep := &StatsReport{LayerID: p.LayerID, LayerName: layer.Name, From: p.From.Format(time.RFC3339), To: p.To.Format(time.RFC3339),
		MinState: p.MinState, MinLenM: p.MinLenM, Features: []FeatureStat{}}
	segs, zoom, err := openSegments(p.From, p.To, p.Zoom)
	if err != nil {
		return nil, err
	}
	if len(segs) == 0 {
		rep.NoData = true
		return rep, nil
	}
	defer closeSegs(segs)
	rep.Zoom = zoom
	fromU, toU := p.From.Unix(), p.To.Unix()
	cycles, err := listCycles(segs, fromU, toU)
	if err != nil {
		return nil, err
	}
	rep.Cycles = len(cycles)
	if len(cycles) == 0 {
		rep.NoData = true
		return rep, nil
	}

	var feats []*featGeom
	for _, ft := range gis.ListFeatures(p.LayerID) {
		if p.OnlyFeat != "" && ft.ID != p.OnlyFeat {
			continue
		}
		if fg, ok := prepFeature(ft, zoom); ok {
			feats = append(feats, fg)
		} else {
			rep.Skipped++
		}
	}
	// tile → features touching it
	byTile := map[Tile][]int{}
	for i, f := range feats {
		for _, t := range f.tiles {
			byTile[t] = append(byTile[t], i)
		}
	}
	// per feature: cycle ts → aggregated live tiles + jam lengths
	agg := make([]map[int64]*cycAgg, len(feats))
	for i := range agg {
		agg[i] = map[int64]*cycAgg{}
	}
	var hot *hotAgg
	if p.OnlyFeat != "" && len(feats) == 1 {
		hot = newHotAgg()
	}
	tiles := make([]Tile, 0, len(byTile))
	for t := range byTile {
		tiles = append(tiles, t)
	}
	sort.Slice(tiles, func(i, j int) bool {
		if tiles[i].X != tiles[j].X {
			return tiles[i].X < tiles[j].X
		}
		return tiles[i].Y < tiles[j].Y
	})
	for _, t := range tiles {
		idx := byTile[t]
		var lastLens map[int][6]float64
		var lastSubs []hotSub
		err := walkTile(segs, t.X, t.Y, fromU, toU, func(o tileObs) {
			if !o.Same || lastLens == nil { // geometry changed → evaluate every feature on this tile
				lastLens = map[int][6]float64{}
				for _, fi := range idx {
					lastLens[fi] = feats[fi].lensInside(t, o.Pieces)
				}
				if hot != nil {
					lastSubs = feats[0].subSegs(t, o.Pieces, p.MinState)
				}
			}
			if hot != nil {
				hot.add(lastSubs, o.TS)
			}
			for _, fi := range idx {
				a := agg[fi][o.TS]
				if a == nil {
					a = &cycAgg{}
					agg[fi][o.TS] = a
				}
				a.fresh++
				l := lastLens[fi]
				for s := range l {
					a.l[s] += l[s]
				}
			}
		})
		if err != nil {
			return nil, err
		}
	}

	for fi, f := range feats {
		st := FeatureStat{ID: f.ID, Label: f.Label, Kind: f.Kind, Lat: f.Lat, Lng: f.Lng, Line: f.Line, RadiusM: f.RadiusM,
			Tiles: len(f.tiles), Cycles: len(cycles)}
		var lenSum float64
		var slotCov, slotJam [48]int
		var slotLen [48]float64
		dayCov, dayJam := map[string]int{}, map[string]int{}
		dayLen := map[string]float64{}
		var lastJam int64
		for _, cy := range cycles {
			a := agg[fi][cy.TS]
			if a == nil || a.fresh == 0 {
				continue
			}
			st.Covered++
			if a.fresh >= len(f.tiles) {
				st.Full++
			}
			lt := time.Unix(cy.TS, 0).In(vn)
			slot := (lt.Hour()*60 + lt.Minute()) / 30
			day := lt.Format("2006-01-02")
			slotCov[slot]++
			dayCov[day]++
			var atLeast float64
			for s := p.MinState; s <= 5; s++ {
				atLeast += a.l[s]
			}
			// worst = the heaviest state present (>= 1 m) in a cycle with at least MinLenM of
			// non-green line; jammed = at least MinLenM of lines at MinState or worse.
			worst := 0
			if a.l[2]+a.l[4]+a.l[5] >= p.MinLenM {
				for _, s := range []int{5, 4, 2} {
					if a.l[s] >= 1 {
						worst = s
						break
					}
				}
			}
			if atLeast >= p.MinLenM {
				st.Jammed++
				lenSum += atLeast
				st.MaxLenM = math.Max(st.MaxLenM, atLeast)
				slotJam[slot]++
				slotLen[slot] += atLeast
				dayJam[day]++
				dayLen[day] += atLeast
				if cy.TS > lastJam {
					lastJam = cy.TS
				}
			}
			switch worst {
			case 2:
				st.Worst2++
			case 4:
				st.Worst4++
			case 5:
				st.Worst5++
			}
			if worst > st.WorstState {
				st.WorstState = worst
			}
		}
		if st.Covered > 0 {
			st.Rate = float64(st.Jammed) / float64(st.Covered)
		}
		if st.Jammed > 0 {
			st.AvgLenM = lenSum / float64(st.Jammed)
		}
		if lastJam > 0 {
			st.LastJam = time.Unix(lastJam, 0).In(vn).Format(time.RFC3339)
		}
		if hot != nil {
			fc, trunc := hot.collection()
			st.JamLines, st.JamLinesTruncated = &fc, trunc
		}
		if p.OnlyFeat != "" {
			for i := 0; i < 48; i++ {
				ss := SlotStat{Slot: i, Label: fmt.Sprintf("%02d:%02d", i/2, (i%2)*30), Covered: slotCov[i], Jammed: slotJam[i]}
				if slotJam[i] > 0 {
					ss.AvgLenM = slotLen[i] / float64(slotJam[i])
				}
				st.Slots = append(st.Slots, ss)
			}
			for d := p.From.In(vn); !d.After(p.To.In(vn)); d = d.AddDate(0, 0, 1) {
				key := d.Format("2006-01-02")
				ds := DayStat{Date: key, Covered: dayCov[key], Jammed: dayJam[key]}
				if dayJam[key] > 0 {
					ds.AvgLenM = dayLen[key] / float64(dayJam[key])
				}
				st.Days = append(st.Days, ds)
			}
		}
		rep.Features = append(rep.Features, st)
	}
	return rep, nil
}
