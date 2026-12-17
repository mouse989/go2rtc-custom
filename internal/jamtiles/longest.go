package jamtiles

// longest.go — the "đoạn ùn liền nhau dài nhất" length mode: per cycle, the jam segments inside
// a feature are joined into connected stretches (segments that share a vertex, also across tile
// borders) and only the longest stretch counts, instead of adding every jam line together.

import "math"

const (
	joinTolM = 4.0 // vertices closer than this are the same junction (tile borders round to ~1 m)
	lgChunk  = 24 * 3600
)

type jamEdge struct {
	ax, ay, bx, by float64 // local metres
	in             float64 // metres of this segment inside the feature
	state          int
}

// edges lists the segments of the pieces (state ≥ 2) that have a part inside the feature.
func (f *featGeom) edges(t Tile, pieces []GeomPiece) []jamEdge {
	var out []jamEdge
	for _, pc := range pieces {
		if pc.State < 2 || pc.State > 5 || len(pc.Pts) < 2 {
			continue
		}
		var px, py float64
		for i, p := range pc.Pts {
			ll := tileUnitsToLonLat(t, p.X, p.Y, 4096)
			x, y := f.local(ll[0], ll[1])
			if i > 0 {
				if in := f.segInsideLen(px, py, x, y); in > 0 {
					out = append(out, jamEdge{px, py, x, y, in, pc.State})
				}
			}
			px, py = x, y
		}
	}
	if out == nil {
		out = []jamEdge{}
	}
	return out
}

// joiner merges nearby vertices into junction nodes and tracks which are connected.
type joiner struct {
	xs, ys []float64
	parent []int
	grid   map[[2]int][]int
}

func newJoiner() *joiner { return &joiner{grid: map[[2]int][]int{}} }

func (j *joiner) find(i int) int {
	for j.parent[i] != i {
		j.parent[i] = j.parent[j.parent[i]]
		i = j.parent[i]
	}
	return i
}

// node returns the junction id for the point (reusing one within joinTolM).
func (j *joiner) node(x, y float64) int {
	cx, cy := int(math.Floor(x/joinTolM)), int(math.Floor(y/joinTolM))
	for dx := -1; dx <= 1; dx++ {
		for dy := -1; dy <= 1; dy++ {
			for _, id := range j.grid[[2]int{cx + dx, cy + dy}] {
				if math.Hypot(j.xs[id]-x, j.ys[id]-y) <= joinTolM {
					return id
				}
			}
		}
	}
	id := len(j.xs)
	j.xs, j.ys = append(j.xs, x), append(j.ys, y)
	j.parent = append(j.parent, id)
	j.grid[[2]int{cx, cy}] = append(j.grid[[2]int{cx, cy}], id)
	return id
}

// link joins the two points' nodes and returns the node of the first one.
func (j *joiner) link(ax, ay, bx, by float64) int {
	a, b := j.node(ax, ay), j.node(bx, by)
	if ra, rb := j.find(a), j.find(b); ra != rb {
		j.parent[ra] = rb
	}
	return a
}

// longestStretch returns the length (metres, inside the feature) of the longest connected
// stretch among the edges with state ≥ minState.
func longestStretch(groups [][]jamEdge, minState int) float64 {
	j := newJoiner()
	type ed struct {
		a int
		w float64
	}
	var eds []ed
	for _, g := range groups {
		for _, e := range g {
			if e.state < minState {
				continue
			}
			eds = append(eds, ed{j.link(e.ax, e.ay, e.bx, e.by), e.in})
		}
	}
	sum := map[int]float64{}
	var best float64
	for _, e := range eds {
		r := j.find(e.a)
		sum[r] += e.w
		if sum[r] > best {
			best = sum[r]
		}
	}
	return best
}

// longestPerCycle returns, per cycle timestamp with live data in the feature's tiles, the longest
// connected stretch at ≥ minState and at ≥ 2 (any non-green). Processed in one-day chunks so the
// edges held in memory stay bounded.
func longestPerCycle(f *featGeom, segs []*hseg, fromU, toU int64, minState int) (jam, all map[int64]float64, err error) {
	jam, all = map[int64]float64{}, map[int64]float64{}
	for cs := fromU; cs <= toU; cs += lgChunk {
		ce := cs + lgChunk - 1
		if ce > toU {
			ce = toU
		}
		byTS := map[int64][][]jamEdge{}
		for _, t := range f.tiles {
			var cur []jamEdge
			have := false
			if err = walkTile(segs, t.X, t.Y, cs, ce, func(o tileObs) {
				if !o.Same || !have {
					cur, have = f.edges(t, o.Pieces), true
				}
				byTS[o.TS] = append(byTS[o.TS], cur)
			}); err != nil {
				return nil, nil, err
			}
		}
		for ts, groups := range byTS {
			jam[ts] = longestStretch(groups, minState)
			if minState > 2 {
				all[ts] = longestStretch(groups, 2)
			} else {
				all[ts] = jam[ts]
			}
		}
	}
	return jam, all, nil
}
