package jamtiles

import (
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/internal/app"
	"github.com/AlexxIT/go2rtc/internal/auth"
	"github.com/AlexxIT/go2rtc/internal/gis"
)

var gisOnce sync.Once

func ensureGis(t *testing.T) {
	t.Helper()
	gisOnce.Do(func() {
		dir, err := os.MkdirTemp("", "jamtiles-gis-")
		if err != nil {
			t.Fatal(err)
		}
		prev := app.ConfigPath
		app.ConfigPath = filepath.Join(dir, "go2rtc.yaml")
		gis.Init()
		app.ConfigPath = prev
	})
}

// A z15 tile near the centre of Ho Chi Minh City and the lon/lat of its centre.
var histTile = Tile{15, 26096, 15398}

func tileCenter() (lng, lat float64) {
	p := tileUnitsToLonLat(histTile, 2048, 2048, 4096)
	return p[0], p[1]
}

type fixObs struct {
	tile  Tile
	chg   bool
	lines map[int][]tLine // nil = fresh tile without any jam
}

type fixCycle struct {
	at   time.Time
	obs  []fixObs
	cy   cycleRow
	rows []obsRow
}

// writeFixture stores cycles through the real segment writer.
func writeFixture(t *testing.T, cycles []fixCycle) {
	t.Helper()
	for _, c := range cycles {
		seg, err := openSegment(dataDir(), 15, "week", c.at)
		if err != nil {
			t.Fatal(err)
		}
		var rows []obsRow
		for _, o := range c.obs {
			r := obsRow{X: o.tile.X, Y: o.tile.Y, Age: 60, ETag: "e", Chg: o.chg}
			if o.chg && o.lines != nil {
				ex, err := extractBody(o.tile, encodeTile(o.lines))
				if err != nil {
					t.Fatal(err)
				}
				r.L2, r.L4, r.L5, r.Geom = ex.LenM[2], ex.LenM[4], ex.LenM[5], ex.Blob
			}
			rows = append(rows, r)
		}
		cy := cycleRow{TS: c.at, Polled: len(rows), Fresh: len(rows)}
		if err := seg.writeCycle(cy, rows, nil); err != nil {
			t.Fatal(err)
		}
		seg.close()
	}
}

func setupHistory(t *testing.T) {
	t.Helper()
	ensureGis(t)
	oldCfg := app.ConfigPath
	app.ConfigPath = filepath.Join(t.TempDir(), "go2rtc.yaml")
	resetCollector(t)
	t.Cleanup(func() {
		app.ConfigPath = oldCfg
		resetCollector(t)
		statCacheMu.Lock()
		statCache = map[string]statCacheEntry{}
		statCacheMu.Unlock()
	})
	c := defaultConfig()
	c.DataDir = filepath.Join(t.TempDir(), "hist")
	if err := setCfg(c); err != nil {
		t.Fatal(err)
	}
}

// A horizontal state-4 line through the tile centre, edge to edge.
func jamLine(state int) map[int][]tLine {
	return map[int][]tLine{state: {{{0, 2048}, {4096, 2048}}}}
}

func TestLensInsideCircleCorridorAndPolygon(t *testing.T) {
	ensureGis(t)
	lng, lat := tileCenter()
	pieces := func() []GeomPiece {
		ex, _ := extractBody(histTile, encodeTile(jamLine(4)))
		p, _ := DecodeGeom(ex.Blob)
		return p
	}()

	// Point with a 100 m radius at the centre of a road running through it: ≈ 200 m inside.
	pt, ok := prepFeature(&gis.Feature{ID: "p", Kind: gis.FeatureKindPoint, Lat: lat, Lng: lng, RadiusM: 100}, 15)
	if !ok {
		t.Fatal("point not prepared")
	}
	if got := pt.lensInside(histTile, pieces)[4]; math.Abs(got-200) > 6 {
		t.Errorf("point/circle: %.1f m inside, want ≈ 200", got)
	}
	// Point 500 m north of the road: nothing inside.
	far, _ := prepFeature(&gis.Feature{ID: "p2", Kind: gis.FeatureKindPoint, Lat: lat + 500/110574.0, Lng: lng, RadiusM: 100}, 15)
	if got := far.lensInside(histTile, pieces)[4]; got != 0 {
		t.Errorf("far point: %.1f m, want 0", got)
	}
	// Corridor (half-width 30 m) along 300 m of the road: ≈ 300 m (+ the two rounded ends' share).
	dLng := 300 / (metersPerDegLng0 * math.Cos(lat*math.Pi/180))
	seg, _ := prepFeature(&gis.Feature{ID: "s", Kind: gis.FeatureKindSegment, RadiusM: 30,
		Line: [][2]float64{{lng - dLng/2, lat}, {lng + dLng/2, lat}}}, 15)
	if got := seg.lensInside(histTile, pieces)[4]; math.Abs(got-360) > 14 { // 300 + 2×30 rounded caps
		t.Errorf("corridor: %.1f m, want ≈ 360", got)
	}
	// Polygon = a 400 m × 200 m box around the centre: 400 m of road inside.
	hx := 200 / (metersPerDegLng0 * math.Cos(lat*math.Pi/180))
	hy := 100 / metersPerDegLat
	poly, _ := prepFeature(&gis.Feature{ID: "g", Kind: gis.FeatureKindPolygon,
		Line: [][2]float64{{lng - hx, lat - hy}, {lng + hx, lat - hy}, {lng + hx, lat + hy}, {lng - hx, lat + hy}}}, 15)
	if got := poly.lensInside(histTile, pieces)[4]; math.Abs(got-400) > 8 {
		t.Errorf("polygon: %.1f m, want ≈ 400", got)
	}
	// A point feature with no radius cannot be evaluated.
	if _, ok := prepFeature(&gis.Feature{ID: "x", Kind: gis.FeatureKindPoint, Lat: lat, Lng: lng}, 15); ok {
		t.Error("a radius-less point must be rejected")
	}
}

func TestGisStatsCountsOnlyLiveCyclesAndCarriesUnchangedRows(t *testing.T) {
	setupHistory(t)
	lng, lat := tileCenter()
	layer := &gis.Layer{Name: "Điểm theo dõi"}
	if err := gis.CreateLayer(layer); err != nil {
		t.Fatal(err)
	}
	pt := &gis.Feature{LayerID: layer.ID, Label: "Nút A", Kind: gis.FeatureKindPoint, Lat: lat, Lng: lng, RadiusM: 100}
	if err := gis.CreateFeature(pt); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 17, 8, 0, 0, 0, vn)
	at := func(i int) time.Time { return base.Add(time.Duration(i) * 5 * time.Minute) }
	writeFixture(t, []fixCycle{
		{at: at(0), obs: []fixObs{{histTile, true, jamLine(4)}}}, // live, red 200 m
		{at: at(1), obs: []fixObs{{histTile, false, nil}}},       // unchanged → same red (carry)
		{at: at(2), obs: []fixObs{{histTile, true, nil}}},        // live, no jam (fresh tile without lines)
		{at: at(3), obs: nil},                                    // cycle ran, tile NOT live → no data
		{at: at(4), obs: []fixObs{{histTile, true, jamLine(2)}}}, // live, yellow only
		{at: at(5), obs: []fixObs{{histTile, true, jamLine(5)}}}, // live, dark red
	})
	from, to := base.Add(-time.Hour), base.Add(2*time.Hour)

	rep, err := computeGisStats(StatParams{LayerID: layer.ID, From: from, To: to, MinState: 4, MinLenM: 30})
	if err != nil {
		t.Fatal(err)
	}
	if rep.NoData || rep.Zoom != 15 || rep.Cycles != 6 || len(rep.Features) != 1 {
		t.Fatalf("report: %+v", rep)
	}
	f := rep.Features[0]
	if f.Cycles != 6 || f.Covered != 5 || f.Full != 5 || f.Tiles != 1 {
		t.Errorf("coverage: cycles=%d covered=%d full=%d tiles=%d, want 6/5/5/1 (the no-data cycle is not 'free flow')", f.Cycles, f.Covered, f.Full, f.Tiles)
	}
	// jammed (>= red): cycles 0 (red), 1 (carried red), 5 (dark red); not 2 (none) / 4 (yellow only).
	if f.Jammed != 3 || math.Abs(f.Rate-0.6) > 1e-9 {
		t.Errorf("jammed=%d rate=%.2f, want 3 / 0.60 (3 of 5 live cycles)", f.Jammed, f.Rate)
	}
	if math.Abs(f.AvgLenM-200) > 8 || f.WorstState != 5 || f.Worst2 != 1 || f.Worst4 != 2 || f.Worst5 != 1 {
		t.Errorf("sizes/worst: avg=%.1f worst=%d w2=%d w4=%d w5=%d", f.AvgLenM, f.WorstState, f.Worst2, f.Worst4, f.Worst5)
	}
	if f.LastJam == "" {
		t.Error("lastJam missing")
	}
	// Any non-green (>= yellow): one more cycle counts.
	rep2, _ := computeGisStats(StatParams{LayerID: layer.ID, From: from, To: to, MinState: 2, MinLenM: 30})
	if rep2.Features[0].Jammed != 4 {
		t.Errorf("MinState 2 → jammed %d, want 4", rep2.Features[0].Jammed)
	}
	// Severe only.
	rep5, _ := computeGisStats(StatParams{LayerID: layer.ID, From: from, To: to, MinState: 5, MinLenM: 30})
	if rep5.Features[0].Jammed != 1 {
		t.Errorf("MinState 5 → jammed %d, want 1", rep5.Features[0].Jammed)
	}
	// A min length above the 200 m of line removes every jam.
	repL, _ := computeGisStats(StatParams{LayerID: layer.ID, From: from, To: to, MinState: 4, MinLenM: 250})
	if repL.Features[0].Jammed != 0 {
		t.Errorf("MinLenM 250 → jammed %d, want 0", repL.Features[0].Jammed)
	}

	// Single-feature timeline: slots in Vietnam time (08:00–08:25 → slots 16 and 17), one day.
	one, err := computeGisStats(StatParams{LayerID: layer.ID, From: from, To: to, MinState: 4, MinLenM: 30, OnlyFeat: pt.ID})
	if err != nil || len(one.Features) != 1 || len(one.Features[0].Slots) != 48 {
		t.Fatalf("timeline: %v %+v", err, one)
	}
	// The jam recorded inside the feature, as drawable sub-segments: every cell was jammed in the
	// same 3 cycles (red, carried red, dark red); the yellow-only cycle is below the threshold.
	jl := one.Features[0].JamLines
	if jl == nil || len(jl.Features) < 15 {
		t.Fatalf("jamLines: %+v", jl)
	}
	var totM float64
	for _, ft := range jl.Features {
		pr := ft.Properties
		if pr["n"] != 3 || pr["n4"] != 2 || pr["n5"] != 1 || pr["n2"] != 0 || pr["s"] != 5 {
			t.Fatalf("cell props: %v", pr)
		}
		if st, _ := pr["st"].(float64); math.Abs(st-200) > 15 { // the whole 200 m line is one connected stretch
			t.Fatalf("stretch length through the cell = %v, want ≈200 m", pr["st"])
		}
		if ln, _ := pr["len"].(float64); ln < 5 || ln > 14 {
			t.Fatalf("cell length = %v m, want ≈9", pr["len"])
		}
		c := ft.Geometry["coordinates"].([][2]float64)
		totM += math.Hypot((c[1][0]-c[0][0])*metersPerDegLng0*math.Cos(lat*math.Pi/180), (c[1][1]-c[0][1])*metersPerDegLat)
	}
	if math.Abs(totM-200) > 15 {
		t.Errorf("jam line length inside the 100 m disc = %.1f m, want ≈ 200", totM)
	}
	// A bigger threshold than the data (state 5 only) keeps one cycle per cell.
	o5, _ := computeGisStats(StatParams{LayerID: layer.ID, From: from, To: to, MinState: 5, MinLenM: 30, OnlyFeat: pt.ID})
	if f5 := o5.Features[0].JamLines; f5 == nil || len(f5.Features) == 0 || f5.Features[0].Properties["n"] != 1 {
		t.Errorf("state-5-only jamLines: %+v", f5)
	}
	// Not requested for the all-features table.
	if rep.Features[0].JamLines != nil {
		t.Error("jamLines must only be returned for a single requested feature")
	}
	sl := one.Features[0].Slots
	if sl[16].Covered != 5 || sl[16].Jammed != 3 || sl[17].Covered != 0 {
		t.Errorf("slot 08:00 = %+v, slot 08:30 = %+v", sl[16], sl[17])
	}
	days := one.Features[0].Days
	if len(days) < 1 || days[0].Date != from.In(vn).Format("2006-01-02") {
		t.Errorf("days: %+v", days)
	}
	var dayJam int
	for _, d := range days {
		dayJam += d.Jammed
	}
	if dayJam != 3 {
		t.Errorf("per-day jammed total = %d, want 3", dayJam)
	}
	// Range above the cap and unknown layers are rejected.
	if _, err := computeGisStats(StatParams{LayerID: layer.ID, From: from, To: from.AddDate(0, 0, 40)}); err == nil {
		t.Error("a 40-day range must be rejected")
	}
	if _, err := computeGisStats(StatParams{LayerID: "nope", From: from, To: to}); err == nil {
		t.Error("unknown layer must be rejected")
	}
	// A feature whose tiles never had live data reports coverage 0, not a jam rate.
	farFeat := &gis.Feature{LayerID: layer.ID, Label: "Chỗ không có dữ liệu", Kind: gis.FeatureKindPoint, Lat: lat + 0.2, Lng: lng, RadiusM: 50}
	_ = gis.CreateFeature(farFeat)
	rep3, _ := computeGisStats(StatParams{LayerID: layer.ID, From: from, To: to, MinState: 4, MinLenM: 30})
	for _, ft := range rep3.Features {
		if ft.ID == farFeat.ID && (ft.Covered != 0 || ft.Jammed != 0 || ft.Rate != 0) {
			t.Errorf("uncovered feature: %+v", ft)
		}
	}
}

func TestFrameAtRebuildsLinesFromCarriedGeometry(t *testing.T) {
	setupHistory(t)
	base := time.Date(2026, 12, 17, 9, 0, 0, 0, vn)
	writeFixture(t, []fixCycle{
		{at: base, obs: []fixObs{{histTile, true, jamLine(4)}, {Tile{15, 26097, 15398}, true, nil}}},
		{at: base.Add(5 * time.Minute), obs: []fixObs{{histTile, false, nil}}}, // unchanged
	})
	fr, err := frameAt(base.Add(6*time.Minute), true)
	if err != nil {
		t.Fatal(err)
	}
	if fr.CycleTS != base.Add(5*time.Minute).Unix() || fr.FreshTiles != 1 {
		t.Fatalf("frame: ts=%d fresh=%d", fr.CycleTS, fr.FreshTiles)
	}
	if len(fr.Lines.Features) != 1 || fr.Lines.Features[0].Properties["s"] != 4 || len(fr.Coverage.Features) != 1 {
		t.Fatalf("lines/coverage: %+v", fr)
	}
	coords := fr.Lines.Features[0].Geometry["coordinates"].([][][2]float64)
	lng, lat := tileCenter()
	if len(coords) != 1 || len(coords[0]) != 2 || math.Abs(coords[0][0][1]-lat) > 0.0001 || coords[0][0][0] >= lng || coords[0][1][0] <= lng {
		t.Errorf("line not where the tile is: %v (centre %.5f,%.5f)", coords, lng, lat)
	}
	if math.Abs(fr.JamKm*1000-1200) > 40 { // z15 tile ≈ 1.2 km wide
		t.Errorf("jam km = %.3f", fr.JamKm)
	}
	if math.Abs(fr.Km4*1000-1200) > 40 || fr.Km2 != 0 || fr.Km5 != 0 {
		t.Errorf("per-state km = %.3f/%.3f/%.3f, want only red ≈ 1.2", fr.Km2, fr.Km4, fr.Km5)
	}
	cs, err := listCycles(mustSegs(t, base), base.Add(-time.Hour).Unix(), base.Add(time.Hour).Unix())
	if err != nil || len(cs) == 0 {
		t.Fatalf("listCycles: %v %v", cs, err)
	}
	for _, c := range cs {
		if c.Km2 != 0 || c.Km5 != 0 || c.Km4 < 0 { // fixture only ever has red lines (the cycle row's own jam_m is not filled by the fixture)
			t.Errorf("cycle %d: km2/km4/km5 = %.4f/%.4f/%.4f", c.TS, c.Km2, c.Km4, c.Km5)
		}
	}
	if _, err := frameAt(base.Add(-48*time.Hour), false); err == nil {
		t.Error("a time with no data must error")
	}
}

func TestHistoryHandlersAndLayerVisibility(t *testing.T) {
	setupHistory(t)
	lng, lat := tileCenter()
	layer := &gis.Layer{Name: "L"}
	_ = gis.CreateLayer(layer)
	_ = gis.CreateFeature(&gis.Feature{LayerID: layer.ID, Label: "A", Kind: gis.FeatureKindPoint, Lat: lat, Lng: lng, RadiusM: 80})
	base := time.Date(2026, 12, 17, 18, 0, 0, 0, vn)
	writeFixture(t, []fixCycle{{at: base, obs: []fixObs{{histTile, true, jamLine(4)}}}, {at: base.Add(5 * time.Minute), obs: []fixObs{{histTile, true, jamLine(5)}}}})

	call := func(h http.HandlerFunc, user *auth.User, url string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, url, nil)
		if user != nil {
			req = req.WithContext(auth.ContextWithUser(req.Context(), user))
		}
		w := httptest.NewRecorder()
		h(w, req)
		return w
	}
	viewer := &auth.User{Username: "v", Role: auth.RoleViewer}
	if w := call(handleHistOverview, nil, "/api/jamhist/overview"); w.Code != http.StatusUnauthorized {
		t.Errorf("anonymous: %d", w.Code)
	}
	w := call(handleHistOverview, viewer, "/api/jamhist/overview")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"date":"2026-12-17"`) || !strings.Contains(w.Body.String(), `"cycles":2`) {
		t.Errorf("overview: %d %s", w.Code, w.Body.String())
	}
	w = call(handleHistCycles, viewer, "/api/jamhist/cycles?date=2026-12-17")
	if w.Code != 200 || strings.Count(w.Body.String(), `"ts":`) != 2 {
		t.Errorf("cycles: %d %s", w.Code, w.Body.String())
	}
	if w := call(handleHistCycles, viewer, "/api/jamhist/cycles?date=bad"); w.Code != 400 {
		t.Errorf("bad date: %d", w.Code)
	}
	w = call(handleHistFrame, viewer, "/api/jamhist/frame?ts="+strconv.FormatInt(base.Add(7*time.Minute).Unix(), 10))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"s":5`) {
		t.Errorf("frame: %d %s", w.Code, w.Body.String())
	}
	q := "?layerId=" + layer.ID + "&from=" + strconv.FormatInt(base.Add(-time.Hour).Unix(), 10) + "&to=" + strconv.FormatInt(base.Add(time.Hour).Unix(), 10) + "&minState=4"
	w = call(handleHistGisStats, viewer, "/api/jamhist/gis-stats"+q)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"jammed":2`) {
		t.Errorf("gis-stats: %d %s", w.Code, w.Body.String())
	}
	// A user restricted to other layers may not read this one.
	restricted := &auth.User{Username: "r", Role: auth.RoleViewer, GisLayerIDs: []string{"other"}}
	if w := call(handleHistGisStats, restricted, "/api/jamhist/gis-stats"+q); w.Code != http.StatusForbidden {
		t.Errorf("restricted layer: %d", w.Code)
	}
	// Excel export.
	w = call(handleHistGisExport, viewer, "/api/jamhist/gis-stats/export"+q)
	if w.Code != 200 || !strings.Contains(w.Header().Get("Content-Type"), "spreadsheetml") || w.Body.Len() < 1000 || !strings.HasPrefix(w.Body.String(), "PK") {
		t.Errorf("export: %d %s %d bytes", w.Code, w.Header().Get("Content-Type"), w.Body.Len())
	}
}

func TestRotationForcesFullFetchInTheNewFile(t *testing.T) {
	f := &fakeVietMap{}
	setupCollector(t, f)
	old, oldNow := nowFn, nowFn
	defer func() { nowFn = old }()
	_ = oldNow
	wk1 := time.Date(2026, 12, 17, 10, 0, 0, 0, vn) // week 51
	wk2 := time.Date(2026, 12, 21, 10, 0, 0, 0, vn) // next Monday → week 52
	nowFn = func() time.Time { return wk1 }
	if err := runCycle(contextBackground()); err != nil {
		t.Fatal(err)
	}
	nowFn = func() time.Time { return wk1.Add(5 * time.Minute) }
	if err := runCycle(contextBackground()); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.notModif = 0
	f.mu.Unlock()
	nowFn = func() time.Time { return wk2 }
	if err := runCycle(contextBackground()); err != nil {
		t.Fatal(err)
	}
	if f.notModif != 0 {
		t.Errorf("first cycle of a new file got %d 304s — it would store 'unchanged' rows with no geometry to refer to", f.notModif)
	}
	segs := listSegments(dataDir())
	if len(segs) != 2 {
		t.Fatalf("segments: %+v", segs)
	}
	db := openSeg(t, "jt-z14-2026-W52")
	if n := count(t, db, `SELECT COUNT(*) FROM obs WHERE chg = 0`); n != 0 {
		t.Errorf("new file has %d unchanged rows in its first cycle", n)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM obs WHERE chg = 1 AND geom IS NOT NULL`); n == 0 {
		t.Error("new file has no full observations")
	}
}

func mustSegs(t *testing.T, at time.Time) []*hseg {
	t.Helper()
	segs, _, err := openSegments(at.Add(-time.Hour), at.Add(time.Hour), 0)
	if err != nil || len(segs) == 0 {
		t.Fatalf("openSegments: %v", err)
	}
	t.Cleanup(func() { closeSegs(segs) })
	return segs
}

func TestGisStatsEpisodesAndMinDuration(t *testing.T) {
	setupHistory(t)
	lng, lat := tileCenter()
	layer := &gis.Layer{Name: "Đợt ùn"}
	if err := gis.CreateLayer(layer); err != nil {
		t.Fatal(err)
	}
	pt := &gis.Feature{LayerID: layer.ID, Label: "Nút B", Kind: gis.FeatureKindPoint, Lat: lat, Lng: lng, RadiusM: 100}
	if err := gis.CreateFeature(pt); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 17, 8, 0, 0, 0, vn)
	at := func(i int) time.Time { return base.Add(time.Duration(i) * 5 * time.Minute) }
	jam := func(i int) fixCycle { return fixCycle{at: at(i), obs: []fixObs{{histTile, true, jamLine(4)}}} }
	writeFixture(t, []fixCycle{
		jam(0), jam(1), // episode 1: 10 min
		{at: at(2), obs: []fixObs{{histTile, true, nil}}}, // live, free → ends the run
		jam(3), jam(4), jam(5), // episode 2: 15 min
		{at: at(6), obs: nil}, // no live data → ends the run (unknown is not "still jammed")
		jam(7),                // episode 3: 5 min
		jam(20),               // collector was off for an hour → a separate 5 min episode
	})
	from, to := base.Add(-time.Hour), base.Add(3*time.Hour)
	run := func(minDur float64) FeatureStat {
		rep, err := computeGisStats(StatParams{LayerID: layer.ID, From: from, To: to, MinState: 4, MinLenM: 30, MinDurMin: minDur, OnlyFeat: pt.ID})
		if err != nil || len(rep.Features) != 1 {
			t.Fatalf("stats: %v %+v", err, rep)
		}
		return rep.Features[0]
	}
	f := run(0)
	if f.Episodes != 4 || f.Jammed != 7 || math.Abs(f.LongestMin-15) > 1e-6 || math.Abs(f.TotalMin-35) > 1e-6 {
		t.Errorf("no filter: episodes=%d jammed=%d longest=%.1f total=%.1f, want 4/7/15/35", f.Episodes, f.Jammed, f.LongestMin, f.TotalMin)
	}
	f = run(10)
	if f.Episodes != 2 || f.Jammed != 5 || math.Abs(f.TotalMin-25) > 1e-6 || len(f.EpisodeList) != 2 || f.EpisodeList[0].DurMin != 15 || f.EpisodeList[0].Cycles != 3 {
		t.Errorf(">=10 min: episodes=%d jammed=%d total=%.1f list=%+v", f.Episodes, f.Jammed, f.TotalMin, f.EpisodeList)
	}
	if want := at(3).Unix(); f.EpisodeList[0].StartTS != want {
		t.Errorf("longest episode starts %d, want %d", f.EpisodeList[0].StartTS, want)
	}
	f = run(15)
	if f.Episodes != 1 || f.Jammed != 3 || f.Rate <= 0 {
		t.Errorf(">=15 min: episodes=%d jammed=%d rate=%.2f", f.Episodes, f.Jammed, f.Rate)
	}
	for _, ft := range f.JamLines.Features { // lines only from the kept episode's cycles
		if ft.Properties["n"] != 3 {
			t.Fatalf(">=15 min: cell counted %v cycles, want 3", ft.Properties["n"])
		}
	}
	if sl := f.Slots[16]; sl.Jammed != 3 {
		t.Errorf("slot 08:00 jammed %d, want 3", sl.Jammed)
	}
	if f = run(30); f.Episodes != 0 || f.Jammed != 0 || f.LongestMin != 0 {
		t.Errorf(">=30 min must drop everything: %+v", f)
	}
}

// "Tối thiểu (m)" is the SUM of the jam lines inside the feature, wherever they are: two jammed
// stretches at opposite ends of a long segment, with free road between, are added together.
func TestMinLenSumsDisjointJamPiecesInsideOneFeature(t *testing.T) {
	setupHistory(t)
	w := tileUnitsToLonLat(histTile, 0, 2048, 4096)
	e := tileUnitsToLonLat(histTile, 4096, 2048, 4096)
	layer := &gis.Layer{Name: "Tuyến dài"}
	if err := gis.CreateLayer(layer); err != nil {
		t.Fatal(err)
	}
	seg := &gis.Feature{LayerID: layer.ID, Label: "Đầu–cuối", Kind: gis.FeatureKindSegment, Line: [][2]float64{w, e}, RadiusM: 25}
	if err := gis.CreateFeature(seg); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 17, 8, 0, 0, 0, vn)
	two := map[int][]tLine{4: {{{0, 2048}, {512, 2048}}, {{3584, 2048}, {4096, 2048}}}} // ≈ 150 m at each end
	writeFixture(t, []fixCycle{{at: base, obs: []fixObs{{histTile, true, two}}}})
	run := func(minLen float64) FeatureStat {
		rep, err := computeGisStats(StatParams{LayerID: layer.ID, From: base.Add(-time.Hour), To: base.Add(time.Hour), MinState: 4, MinLenM: minLen})
		if err != nil || len(rep.Features) != 1 {
			t.Fatalf("stats: %v", err)
		}
		return rep.Features[0]
	}
	f := run(250) // each end alone (~150 m) is below 250 m, together (~300 m) they are not
	if f.Jammed != 1 || math.Abs(f.MaxLenM-300) > 20 {
		t.Errorf("min 250 m: jammed=%d maxLen=%.1f, want jammed with ≈300 m (the two ends are added)", f.Jammed, f.MaxLenM)
	}
	if f = run(350); f.Jammed != 0 {
		t.Errorf("min 350 m: jammed=%d, want 0", f.Jammed)
	}
}

func TestLongestStretchModeDoesNotAddSeparatePieces(t *testing.T) {
	setupHistory(t)
	w := tileUnitsToLonLat(histTile, 0, 2048, 4096)
	e := tileUnitsToLonLat(Tile{histTile.Z, histTile.X + 1, histTile.Y}, 4096, 2048, 4096) // two tiles wide
	layer := &gis.Layer{Name: "Hai ô"}
	if err := gis.CreateLayer(layer); err != nil {
		t.Fatal(err)
	}
	seg := &gis.Feature{LayerID: layer.ID, Label: "Tuyến qua biên ô", Kind: gis.FeatureKindSegment, Line: [][2]float64{w, e}, RadiusM: 25}
	if err := gis.CreateFeature(seg); err != nil {
		t.Fatal(err)
	}
	right := Tile{histTile.Z, histTile.X + 1, histTile.Y}
	base := time.Date(2026, 12, 17, 8, 0, 0, 0, vn)
	at := func(i int) time.Time { return base.Add(time.Duration(i) * 5 * time.Minute) }
	writeFixture(t, []fixCycle{
		// 0: two pieces that do not touch (~150 m each, the 2nd is in the other tile)
		{at: at(0), obs: []fixObs{{histTile, true, map[int][]tLine{4: {{{0, 2048}, {512, 2048}}}}}, {right, true, map[int][]tLine{4: {{{3584, 2048}, {4096, 2048}}}}}}},
		// 1: one stretch crossing the tile border (~150 m on each side of it)
		{at: at(1), obs: []fixObs{{histTile, true, map[int][]tLine{4: {{{3584, 2048}, {4096, 2048}}}}}, {right, true, map[int][]tLine{4: {{{0, 2048}, {512, 2048}}}}}}},
		// 2: a red and a yellow stretch touching each other
		{at: at(2), obs: []fixObs{{histTile, true, map[int][]tLine{4: {{{3584, 2048}, {4096, 2048}}}}}, {right, true, map[int][]tLine{2: {{{0, 2048}, {512, 2048}}}}}}},
	})
	run := func(mode string, state int, minLen float64) FeatureStat {
		rep, err := computeGisStats(StatParams{LayerID: layer.ID, From: base.Add(-time.Hour), To: base.Add(time.Hour), MinState: state, MinLenM: minLen, LenMode: mode, OnlyFeat: seg.ID})
		if err != nil || len(rep.Features) != 1 {
			t.Fatalf("stats: %v", err)
		}
		return rep.Features[0]
	}
	// sum mode: all three cycles reach 250 m at ≥ red? cycle 2 has only 150 m of red → 2 of 3.
	if f := run("sum", 4, 250); f.Jammed != 2 {
		t.Errorf("sum, red, 250 m: jammed=%d want 2 (cycles 0 and 1)", f.Jammed)
	}
	// longest mode: cycle 0 is two separate 150 m pieces → below 250; cycle 1 is one 300 m stretch.
	f := run("longest", 4, 250)
	if f.Jammed != 1 || math.Abs(f.MaxLenM-300) > 25 {
		t.Errorf("longest, red, 250 m: jammed=%d maxLen=%.1f, want 1 / ≈300 (only the connected one)", f.Jammed, f.MaxLenM)
	}
	if f = run("longest", 4, 100); f.Jammed != 3 || math.Abs(f.MaxLenM-300) > 25 {
		t.Errorf("longest, red, 100 m: jammed=%d maxLen=%.1f, want 3", f.Jammed, f.MaxLenM)
	}
	// ≥ yellow: the red+yellow neighbours of cycle 2 form one ≈300 m stretch.
	if f = run("longest", 2, 250); f.Jammed != 2 {
		t.Errorf("longest, yellow+, 250 m: jammed=%d want 2 (cycles 1 and 2)", f.Jammed)
	}
}
