package jamtiles

// history.go — read side of the stored Live Traffic history: list days/cycles,
// rebuild the jam picture of one cycle (replay), and walk one tile's fresh
// observations over a time range (used by the GIS statistics).

import (
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strconv"
	"time"
)

// hseg is one opened history file.
type hseg struct {
	name       string
	db         *sql.DB
	zoom       int
	start, end int64
}

func closeSegs(segs []*hseg) {
	for _, s := range segs {
		_ = s.db.Close()
	}
}

// openSegments opens the history files overlapping [from, to]. zoom 0 picks the
// zoom of the newest overlapping file; only files of that zoom are returned.
func openSegments(from, to time.Time, zoom int) ([]*hseg, int, error) {
	dir := dataDir()
	type cand struct {
		name       string
		zoom       int
		start, end int64
	}
	var cands []cand
	for _, name := range segmentNames(dir) {
		m := segNameRe.FindStringSubmatch(name)
		z, _ := strconv.Atoi(m[1])
		db, err := openDB(filepath.Join(dir, name+".db"), false)
		if err != nil {
			continue
		}
		var ps, pe string
		_ = db.QueryRow(`SELECT v FROM meta WHERE k='period_start'`).Scan(&ps)
		_ = db.QueryRow(`SELECT v FROM meta WHERE k='period_end'`).Scan(&pe)
		db.Close()
		s, _ := strconv.ParseInt(ps, 10, 64)
		e, _ := strconv.ParseInt(pe, 10, 64)
		if e > from.Unix() && s <= to.Unix() {
			cands = append(cands, cand{name, z, s, e})
		}
	}
	if len(cands) == 0 {
		return nil, 0, nil
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].start < cands[j].start })
	if zoom == 0 {
		zoom = cands[len(cands)-1].zoom
	}
	var out []*hseg
	for _, c := range cands {
		if c.zoom != zoom {
			continue
		}
		db, err := openDB(filepath.Join(dir, c.name+".db"), false)
		if err != nil {
			closeSegs(out)
			return nil, 0, err
		}
		out = append(out, &hseg{name: c.name, db: db, zoom: c.zoom, start: c.start, end: c.end})
	}
	return out, zoom, nil
}

// CycleRec is one collector cycle.
type CycleRec struct {
	TS     int64   `json:"ts"`
	Fresh  int     `json:"fresh"`
	Stale  int     `json:"stale"`
	Empty  int     `json:"empty"`
	Errors int     `json:"errors"`
	JamKm  float64 `json:"jamKm"`
	// Km2/Km4/Km5: km of road at each jam state (2 vàng, 4 đỏ, 5 đỏ sẫm) among the tiles
	// with live data this cycle — lets the page chart "only ≥ state X" without loading frames.
	Km2 float64 `json:"km2"`
	Km4 float64 `json:"km4"`
	Km5 float64 `json:"km5"`
	seg *hseg
	id  int64
}

func listCycles(segs []*hseg, fromU, toU int64) ([]CycleRec, error) {
	var out []CycleRec
	for _, s := range segs {
		first := len(out)
		rows, err := s.db.Query(`SELECT id, ts, fresh, stale, empty, errs, jam_m FROM cycle WHERE ts BETWEEN ? AND ? ORDER BY ts`, fromU, toU)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var c CycleRec
			var jam float64
			if err := rows.Scan(&c.id, &c.TS, &c.Fresh, &c.Stale, &c.Empty, &c.Errors, &jam); err != nil {
				rows.Close()
				return nil, err
			}
			c.JamKm, c.seg = jam/1000, s
			out = append(out, c)
		}
		rows.Close()
		if err := fillStateKm(s, out[first:]); err != nil {
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TS < out[j].TS })
	return out, nil
}

// fillStateKm sums obs.l2/l4/l5 per cycle (one grouped scan over the cycle-id range).
func fillStateKm(s *hseg, cs []CycleRec) error {
	if len(cs) == 0 {
		return nil
	}
	lo, hi := cs[0].id, cs[0].id
	idx := make(map[int64]int, len(cs))
	for i, c := range cs {
		idx[c.id] = i
		if c.id < lo {
			lo = c.id
		}
		if c.id > hi {
			hi = c.id
		}
	}
	rows, err := s.db.Query(`SELECT cycle_id, SUM(l2), SUM(l4), SUM(l5) FROM obs WHERE cycle_id BETWEEN ? AND ? GROUP BY cycle_id`, lo, hi)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var a, b, c float64
		if err := rows.Scan(&id, &a, &b, &c); err != nil {
			return err
		}
		if i, ok := idx[id]; ok {
			cs[i].Km2, cs[i].Km4, cs[i].Km5 = a/1000, b/1000, c/1000
		}
	}
	return rows.Err()
}

// DayInfo is one calendar day (Vietnam time) with stored cycles.
type DayInfo struct {
	Date   string `json:"date"`
	Cycles int    `json:"cycles"`
}

// listDays returns the days that have cycles, oldest first, and the zoom used.
func listDays() ([]DayInfo, int, error) {
	segs, zoom, err := openSegments(time.Unix(0, 0), time.Now().AddDate(1, 0, 0), 0)
	if err != nil || len(segs) == 0 {
		return nil, 0, err
	}
	defer closeSegs(segs)
	counts := map[string]int{}
	for _, s := range segs {
		rows, err := s.db.Query(`SELECT ts FROM cycle`)
		if err != nil {
			return nil, 0, err
		}
		for rows.Next() {
			var ts int64
			if rows.Scan(&ts) == nil {
				counts[time.Unix(ts, 0).In(vn).Format("2006-01-02")]++
			}
		}
		rows.Close()
	}
	days := make([]DayInfo, 0, len(counts))
	for d, n := range counts {
		days = append(days, DayInfo{d, n})
	}
	sort.Slice(days, func(i, j int) bool { return days[i].Date < days[j].Date })
	return days, zoom, nil
}

// tileObs is what one fresh observation of a tile carries to the consumers.
type tileObs struct {
	TS         int64
	Age        int
	Pieces     []GeomPiece // resolved (carried forward over "unchanged" rows); nil = no jam
	L2, L4, L5 float64
	Same       bool // geometry identical to the previous observation of this tile
}

// walkTile calls fn, in time order, for every cycle in [fromU, toU] where tile (x,y)
// was observed fresh. A row marked "unchanged" (chg=0) carries the geometry of the
// last full row; the carry never crosses into another file.
func walkTile(segs []*hseg, x, y int, fromU, toU int64, fn func(o tileObs)) error {
	for _, s := range segs {
		var carry []GeomPiece
		var cl2, cl4, cl5 float64
		// the last full row before the range starts (if the range begins mid-way through an unchanged run)
		var pre []byte
		var pl2, pl4, pl5 float64
		err := s.db.QueryRow(`SELECT o.geom, o.l2, o.l4, o.l5 FROM obs o JOIN cycle c ON c.id = o.cycle_id
			WHERE o.x = ? AND o.y = ? AND o.chg = 1 AND c.ts < ? ORDER BY c.ts DESC LIMIT 1`, x, y, fromU).Scan(&pre, &pl2, &pl4, &pl5)
		if err == nil {
			carry, _ = DecodeGeom(pre)
			cl2, cl4, cl5 = pl2, pl4, pl5
		} else if err != sql.ErrNoRows {
			return err
		}
		rows, err := s.db.Query(`SELECT c.ts, o.age, o.chg, o.geom, o.l2, o.l4, o.l5 FROM obs o JOIN cycle c ON c.id = o.cycle_id
			WHERE o.x = ? AND o.y = ? AND c.ts BETWEEN ? AND ? ORDER BY c.ts`, x, y, fromU, toU)
		if err != nil {
			return err
		}
		for rows.Next() {
			var ts int64
			var age, chg int
			var geom []byte
			var l2, l4, l5 float64
			if err := rows.Scan(&ts, &age, &chg, &geom, &l2, &l4, &l5); err != nil {
				rows.Close()
				return err
			}
			same := chg == 0
			if chg == 1 {
				carry, _ = DecodeGeom(geom)
				cl2, cl4, cl5 = l2, l4, l5
			}
			fn(tileObs{TS: ts, Age: age, Pieces: carry, L2: cl2, L4: cl4, L5: cl5, Same: same})
		}
		rows.Close()
	}
	return nil
}

// ── replay frame ────────────────────────────────────────────────────────

type geoFeature struct {
	Type       string         `json:"type"`
	Geometry   map[string]any `json:"geometry"`
	Properties map[string]any `json:"properties"`
}

type geoCollection struct {
	Type     string       `json:"type"`
	Features []geoFeature `json:"features"`
}

func newFC() geoCollection { return geoCollection{Type: "FeatureCollection", Features: []geoFeature{}} }

func round5(v float64) float64 { return math.Round(v*1e5) / 1e5 }

// tileUnitsToLonLat converts a point in tile units to [lng, lat].
func tileUnitsToLonLat(t Tile, u, v float64, extent float64) [2]float64 {
	n := math.Pow(2, float64(t.Z))
	lng := (float64(t.X)+u/extent)/n*360 - 180
	lat := math.Atan(math.Sinh(math.Pi*(1-2*(float64(t.Y)+v/extent)/n))) * 180 / math.Pi
	return [2]float64{round5(lng), round5(lat)}
}

// Frame is the jam picture of one cycle.
type Frame struct {
	CycleTS    int64         `json:"cycleTs"`
	FreshTiles int           `json:"freshTiles"`
	JamKm      float64       `json:"jamKm"`
	Km2        float64       `json:"km2"`
	Km4        float64       `json:"km4"`
	Km5        float64       `json:"km5"`
	Lines      geoCollection `json:"lines"`    // one MultiLineString per (tile, state); properties.s = 2|4|5
	Coverage   geoCollection `json:"coverage"` // rectangles of the tiles that had live data (optional)
}

// frameAt returns the last cycle at or before ts (within the same file period).
func frameAt(ts time.Time, withCoverage bool) (*Frame, error) {
	segs, zoom, err := openSegments(ts.AddDate(0, 0, -1), ts.Add(time.Hour), 0)
	if err != nil {
		return nil, err
	}
	if len(segs) == 0 {
		return nil, fmt.Errorf("chưa có dữ liệu lịch sử")
	}
	defer closeSegs(segs)
	cycles, err := listCycles(segs, ts.AddDate(0, 0, -1).Unix(), ts.Unix())
	if err != nil {
		return nil, err
	}
	if len(cycles) == 0 {
		return nil, fmt.Errorf("không có vòng thu thập nào trước thời điểm này trong 24 giờ")
	}
	cy := cycles[len(cycles)-1]
	fr := &Frame{CycleTS: cy.TS, Lines: newFC(), Coverage: newFC()}
	rows, err := cy.seg.db.Query(`SELECT x, y FROM obs WHERE cycle_id = ?`, cy.id)
	if err != nil {
		return nil, err
	}
	var tiles []Tile
	for rows.Next() {
		var x, y int
		if rows.Scan(&x, &y) == nil {
			tiles = append(tiles, Tile{zoom, x, y})
		}
	}
	rows.Close()
	var jamM float64
	for _, t := range tiles {
		fr.FreshTiles++
		if withCoverage {
			a, b := tileUnitsToLonLat(t, 0, 0, 4096), tileUnitsToLonLat(t, 4096, 4096, 4096)
			fr.Coverage.Features = append(fr.Coverage.Features, geoFeature{Type: "Feature",
				Geometry:   map[string]any{"type": "Polygon", "coordinates": [][][2]float64{{{a[0], a[1]}, {b[0], a[1]}, {b[0], b[1]}, {a[0], b[1]}, {a[0], a[1]}}}},
				Properties: map[string]any{"fresh": 1}})
		}
		var pieces []GeomPiece
		_ = walkTile([]*hseg{cy.seg}, t.X, t.Y, cy.TS, cy.TS, func(o tileObs) {
			pieces = o.Pieces
			jamM += o.L2 + o.L4 + o.L5
			fr.Km2 += o.L2 / 1000
			fr.Km4 += o.L4 / 1000
			fr.Km5 += o.L5 / 1000
		})
		byState := map[int][][][2]float64{}
		for _, pc := range pieces {
			line := make([][2]float64, 0, len(pc.Pts))
			for _, p := range pc.Pts {
				line = append(line, tileUnitsToLonLat(t, p.X, p.Y, 4096))
			}
			byState[pc.State] = append(byState[pc.State], line)
		}
		for st, lines := range byState {
			fr.Lines.Features = append(fr.Lines.Features, geoFeature{Type: "Feature",
				Geometry:   map[string]any{"type": "MultiLineString", "coordinates": lines},
				Properties: map[string]any{"s": st}})
		}
	}
	fr.JamKm = jamM / 1000
	return fr, nil
}
