package jamtiles

// hotspots.go — "where was the jam inside this GIS feature": for one feature the
// recorded jam lines (≥ MinState) are cut into short sub-segments, each counted
// once per cycle, so the page can draw them on the map coloured by worst state
// or by how many cycles they were jammed.

import (
	"math"
	"sort"

	"github.com/AlexxIT/go2rtc/internal/gis"
)

const (
	hotCellUnits  = 32    // sub-segment length / dedupe cell in tile units (≈ 9 m at z15)
	maxHotLines   = 30000 // cap on drawn sub-segments (the most frequent are kept)
	hotMinSegFrac = 1e-9
)

type hotKey struct{ tx, ty, cx, cy int }

type hotSub struct {
	key   hotKey
	state int
	a, b  [2]float64 // lng,lat
}

type hotCell struct {
	a, b   [2]float64
	n      int
	n2     int
	n4     int
	n5     int
	worst  int
	lastTS int64
}

type hotAgg struct {
	cells map[hotKey]*hotCell
}

func newHotAgg() *hotAgg { return &hotAgg{cells: map[hotKey]*hotCell{}} }

// subSegs cuts the pieces of tile t into ≤hotCellUnits long sub-segments that lie
// inside the feature and have state ≥ minState; per cell only the heaviest state is kept.
func (f *featGeom) subSegs(t Tile, pieces []GeomPiece, minState int) []hotSub {
	best := map[hotKey]hotSub{}
	for _, pc := range pieces {
		if pc.State < minState || pc.State > 5 || len(pc.Pts) < 2 {
			continue
		}
		for i := 0; i+1 < len(pc.Pts); i++ {
			p, q := pc.Pts[i], pc.Pts[i+1]
			l := math.Hypot(q.X-p.X, q.Y-p.Y)
			if l < hotMinSegFrac {
				continue
			}
			n := int(math.Ceil(l / hotCellUnits))
			for k := 0; k < n; k++ {
				u0, u1 := float64(k)/float64(n), float64(k+1)/float64(n)
				ax, ay := p.X+u0*(q.X-p.X), p.Y+u0*(q.Y-p.Y)
				bx, by := p.X+u1*(q.X-p.X), p.Y+u1*(q.Y-p.Y)
				mx, my := (ax+bx)/2, (ay+by)/2
				ml := tileUnitsToLonLat(t, mx, my, 4096)
				x, y := f.local(ml[0], ml[1])
				if !f.insideAny(x, y) {
					continue
				}
				key := hotKey{t.X, t.Y, int(mx) / hotCellUnits, int(my) / hotCellUnits}
				if cur, ok := best[key]; ok && cur.state >= pc.State {
					continue
				}
				best[key] = hotSub{key: key, state: pc.State, a: tileUnitsToLonLat(t, ax, ay, 4096), b: tileUnitsToLonLat(t, bx, by, 4096)}
			}
		}
	}
	out := make([]hotSub, 0, len(best))
	for _, s := range best {
		out = append(out, s)
	}
	return out
}

// insideAny: like insidePoint but also handles a point feature (disc around the origin).
func (f *featGeom) insideAny(x, y float64) bool {
	if f.Kind == string(gis.FeatureKindPoint) {
		return math.Hypot(x, y) <= f.RadiusM
	}
	return f.insidePoint(x, y)
}

func (h *hotAgg) add(subs []hotSub, ts int64) {
	for _, s := range subs {
		c := h.cells[s.key]
		if c == nil {
			c = &hotCell{a: s.a, b: s.b}
			h.cells[s.key] = c
		}
		c.n++
		switch s.state {
		case 2:
			c.n2++
		case 4:
			c.n4++
		case 5:
			c.n5++
		}
		if s.state > c.worst {
			c.worst = s.state
		}
		if ts > c.lastTS {
			c.lastTS = ts
		}
	}
}

// collection returns the sub-segments as GeoJSON LineStrings (most frequent first, capped).
func (h *hotAgg) collection() (geoCollection, bool) {
	cells := make([]*hotCell, 0, len(h.cells))
	for _, c := range h.cells {
		cells = append(cells, c)
	}
	sort.Slice(cells, func(i, j int) bool { return cells[i].n > cells[j].n })
	truncated := false
	if len(cells) > maxHotLines {
		cells, truncated = cells[:maxHotLines], true
	}
	fc := newFC()
	for _, c := range cells {
		fc.Features = append(fc.Features, geoFeature{Type: "Feature",
			Geometry:   map[string]any{"type": "LineString", "coordinates": [][2]float64{c.a, c.b}},
			Properties: map[string]any{"n": c.n, "n2": c.n2, "n4": c.n4, "n5": c.n5, "s": c.worst, "last": c.lastTS}})
	}
	return fc, truncated
}
