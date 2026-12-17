package jamtiles

import (
	"math"
	"sort"
)

const earthCircumferenceM = 40075016.686

// Tile identifies one XYZ tile.
type Tile struct{ Z, X, Y int }

// tileRowLat is the latitude of tile-space fractional row y at zoom z.
func tileRowLat(z int, y float64) float64 {
	n := math.Pow(2, float64(z))
	return math.Atan(math.Sinh(math.Pi*(1-2*y/n))) * 180 / math.Pi
}

// metersPerUnit: ground metres of one tile-space unit at the tile's own
// latitude (Web Mercator).
func (t Tile) metersPerUnit(extent int) float64 {
	lat := tileRowLat(t.Z, float64(t.Y)+0.5)
	return earthCircumferenceM * math.Cos(lat*math.Pi/180) / math.Pow(2, float64(t.Z)) / float64(extent)
}

// PtF is a clipped (fractional) tile-space point.
type PtF struct{ X, Y float64 }

// clipPolyline clips a polyline to the rectangle [0,ext]x[0,ext] (Liang–Barsky
// per segment) and returns the surviving pieces: tiles carry a buffer, so the
// same road appears in neighbouring tiles — clipping to the tile's own box is
// what keeps lengths from being counted twice.
func clipPolyline(pts []Pt, ext float64) [][]PtF { return clipRect(pts, 0, 0, ext, ext) }

// clipRect clips a polyline to an arbitrary rectangle (see clipPolyline).
func clipRect(pts []Pt, minX, minY, maxX, maxY float64) [][]PtF {
	var out [][]PtF
	var cur []PtF
	flush := func() {
		if len(cur) > 1 {
			out = append(out, cur)
		}
		cur = nil
	}
	for i := 0; i+1 < len(pts); i++ {
		x0, y0 := float64(pts[i].X), float64(pts[i].Y)
		x1, y1 := float64(pts[i+1].X), float64(pts[i+1].Y)
		t0, t1 := 0.0, 1.0
		dx, dy := x1-x0, y1-y0
		ok := true
		for _, c := range [4][2]float64{{-dx, x0 - minX}, {dx, maxX - x0}, {-dy, y0 - minY}, {dy, maxY - y0}} {
			p, q := c[0], c[1]
			if p == 0 {
				if q < 0 {
					ok = false
					break
				}
				continue
			}
			r := q / p
			if p < 0 {
				if r > t1 {
					ok = false
					break
				}
				if r > t0 {
					t0 = r
				}
			} else {
				if r < t0 {
					ok = false
					break
				}
				if r < t1 {
					t1 = r
				}
			}
		}
		if !ok || t0 > t1 {
			flush()
			continue
		}
		a := PtF{x0 + t0*dx, y0 + t0*dy}
		b := PtF{x0 + t1*dx, y0 + t1*dy}
		if len(cur) == 0 || cur[len(cur)-1] != a {
			flush()
			cur = append(cur, a)
		}
		cur = append(cur, b)
		if t1 < 1 { // left the box
			flush()
		}
	}
	flush()
	return out
}

func lengthUnits(pieces [][]PtF) float64 {
	var l float64
	for _, p := range pieces {
		for i := 0; i+1 < len(p); i++ {
			l += math.Hypot(p[i+1].X-p[i].X, p[i+1].Y-p[i].Y)
		}
	}
	return l
}

// Children returns the 4 child tiles one zoom deeper.
func (t Tile) Children() [4]Tile {
	return [4]Tile{{t.Z + 1, 2 * t.X, 2 * t.Y}, {t.Z + 1, 2*t.X + 1, 2 * t.Y}, {t.Z + 1, 2 * t.X, 2*t.Y + 1}, {t.Z + 1, 2*t.X + 1, 2*t.Y + 1}}
}

// Ancestor returns the tile `up` zooms above t.
func (t Tile) Ancestor(up int) Tile { return Tile{t.Z - up, t.X >> uint(up), t.Y >> uint(up)} }

// lonLatToTileF converts to fractional tile coordinates at zoom z.
func lonLatToTileF(z int, lat, lng float64) (x, y float64) {
	n := math.Pow(2, float64(z))
	x = (lng + 180) / 360 * n
	y = (1 - math.Asinh(math.Tan(lat*math.Pi/180))/math.Pi) / 2 * n
	return
}

// CoverTiles returns every zoom-z tile that intersects any of the polygons
// (rings are [lat,lng], even-odd across all rings). Boundary tiles come from
// walking each edge in quarter-tile steps, interior tiles from a scanline fill
// at each tile row's centre — fast even for z17 over a whole province.
func CoverTiles(rings [][][2]float64, z int) map[Tile]struct{} {
	out := map[Tile]struct{}{}
	n := 1 << uint(z)
	clamp := func(v int) int {
		if v < 0 {
			return 0
		}
		if v >= n {
			return n - 1
		}
		return v
	}
	type pt struct{ x, y float64 }
	var polys [][]pt
	for _, r := range rings {
		if len(r) < 3 {
			continue
		}
		p := make([]pt, len(r))
		for i, c := range r {
			p[i].x, p[i].y = lonLatToTileF(z, c[0], c[1])
		}
		polys = append(polys, p)
	}
	minY, maxY := math.Inf(1), math.Inf(-1)
	for _, p := range polys {
		for i := range p {
			j := (i + 1) % len(p)
			dx, dy := p[j].x-p[i].x, p[j].y-p[i].y
			steps := int(math.Ceil(math.Max(math.Abs(dx), math.Abs(dy))*4)) + 1
			for s := 0; s <= steps; s++ {
				t := float64(s) / float64(steps)
				out[Tile{z, clamp(int(math.Floor(p[i].x + t*dx))), clamp(int(math.Floor(p[i].y + t*dy)))}] = struct{}{}
			}
			minY, maxY = math.Min(minY, p[i].y), math.Max(maxY, p[i].y)
		}
	}
	if len(polys) == 0 {
		return out
	}
	for row := clamp(int(math.Floor(minY))); row <= clamp(int(math.Floor(maxY))); row++ {
		yc := float64(row) + 0.5
		var xs []float64
		for _, p := range polys {
			for i := range p {
				j := (i + 1) % len(p)
				if (p[i].y > yc) != (p[j].y > yc) {
					xs = append(xs, p[i].x+(yc-p[i].y)/(p[j].y-p[i].y)*(p[j].x-p[i].x))
				}
			}
		}
		sortFloats(xs)
		for k := 0; k+1 < len(xs); k += 2 {
			for x := clamp(int(math.Ceil(xs[k] - 0.5))); x <= clamp(int(math.Floor(xs[k+1]-0.5))); x++ {
				out[Tile{z, x, row}] = struct{}{}
			}
		}
	}
	return out
}

func sortFloats(a []float64) { sort.Float64s(a) }
