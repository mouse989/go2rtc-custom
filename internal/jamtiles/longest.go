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

// longestStretch returns the length (metres, inside the feature) of the longest connected
// stretch among the edges with state ≥ minState.
func longestStretch(groups [][]jamEdge, minState int) float64 {
	type node struct{ x, y float64 }
	var nodes []node
	var parent []int
	var find func(i int) int
	find = func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	grid := map[[2]int][]int{}
	nodeAt := func(x, y float64) int {
		cx, cy := int(math.Floor(x/joinTolM)), int(math.Floor(y/joinTolM))
		for dx := -1; dx <= 1; dx++ {
			for dy := -1; dy <= 1; dy++ {
				for _, id := range grid[[2]int{cx + dx, cy + dy}] {
					if math.Hypot(nodes[id].x-x, nodes[id].y-y) <= joinTolM {
						return id
					}
				}
			}
		}
		id := len(nodes)
		nodes = append(nodes, node{x, y})
		parent = append(parent, id)
		grid[[2]int{cx, cy}] = append(grid[[2]int{cx, cy}], id)
		return id
	}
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
			a, b := nodeAt(e.ax, e.ay), nodeAt(e.bx, e.by)
			if ra, rb := find(a), find(b); ra != rb {
				parent[ra] = rb
			}
			eds = append(eds, ed{a, e.in})
		}
	}
	sum := map[int]float64{}
	var best float64
	for _, e := range eds {
		r := find(e.a)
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
