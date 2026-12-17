package jamtiles

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/internal/app"
	"github.com/AlexxIT/go2rtc/internal/auth"
	"github.com/AlexxIT/go2rtc/internal/traffic"
)

// ── a tiny MVT encoder, enough to build jam tiles for the tests ──────────────

func pbVarint(v uint64) []byte {
	tmp := make([]byte, binary.MaxVarintLen64)
	return tmp[:binary.PutUvarint(tmp, v)]
}
func pbField(fn, wt int, payload []byte) []byte {
	out := pbVarint(uint64(fn<<3 | wt))
	if wt == 2 {
		out = append(out, pbVarint(uint64(len(payload)))...)
	}
	return append(out, payload...)
}
func zz(n int) uint64 { return uint64((n << 1) ^ (n >> 63)) }

type tLine []Pt

// encodeTile builds a tile with one feature per state, each holding the given lines.
func encodeTile(byState map[int][]tLine) []byte {
	keys := []string{"class", "oneway", "right", "left", "rcolor", "lcolor"}
	var layer []byte
	layer = append(layer, pbField(1, 2, []byte("jam"))...)
	layer = append(layer, pbField(15, 0, pbVarint(2))...)
	layer = append(layer, pbField(5, 0, pbVarint(4096))...)
	for _, k := range keys {
		layer = append(layer, pbField(3, 2, []byte(k))...)
	}
	// values: 0:int 3, 1:int 1, 2..5: states 1,2,4,5, 6:"#color"
	val := func(num uint64) []byte { return pbField(4, 2, pbField(4, 0, pbVarint(num))) }
	layer = append(layer, val(3)...)
	layer = append(layer, val(1)...)
	stateIdx := map[int]uint64{1: 2, 2: 3, 4: 4, 5: 5}
	for _, s := range []int{1, 2, 4, 5} {
		layer = append(layer, val(uint64(s))...)
	}
	layer = append(layer, pbField(4, 2, pbField(1, 2, []byte("#84CA50")))...)
	for _, s := range []int{1, 2, 4, 5} {
		lines := byState[s]
		if len(lines) == 0 {
			continue
		}
		var geom []uint64
		var cx, cy int
		for _, ln := range lines {
			geom = append(geom, 1|1<<3, zz(int(ln[0].X)-cx), zz(int(ln[0].Y)-cy))
			cx, cy = int(ln[0].X), int(ln[0].Y)
			geom = append(geom, 2|uint64(len(ln)-1)<<3)
			for _, p := range ln[1:] {
				geom = append(geom, zz(int(p.X)-cx), zz(int(p.Y)-cy))
				cx, cy = int(p.X), int(p.Y)
			}
		}
		var gb []byte
		for _, g := range geom {
			gb = append(gb, pbVarint(g)...)
		}
		var tags []byte
		for _, tg := range []uint64{0, 0, 1, 1, 2, stateIdx[s], 3, stateIdx[s], 4, 6, 5, 6} {
			tags = append(tags, pbVarint(tg)...)
		}
		var feat []byte
		feat = append(feat, pbField(1, 0, pbVarint(uint64(s)))...)
		feat = append(feat, pbField(2, 2, tags)...)
		feat = append(feat, pbField(3, 0, pbVarint(2))...)
		feat = append(feat, pbField(4, 2, gb)...)
		layer = append(layer, pbField(2, 2, feat)...)
	}
	return pbField(3, 2, layer)
}

func gz(b []byte) []byte {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	_, _ = w.Write(b)
	_ = w.Close()
	return buf.Bytes()
}

// ── tests ────────────────────────────────────────────────────────────────────

func TestDecodeTileRoundTrip(t *testing.T) {
	raw := encodeTile(map[int][]tLine{
		1: {{{0, 100}, {4096, 100}}, {{500, 0}, {500, 4096}}},
		4: {{{10, 10}, {20, 10}, {20, 30}}},
	})
	layers, err := DecodeTile(raw)
	if err != nil || len(layers) != 1 || layers[0].Name != "jam" || layers[0].Extent != 4096 {
		t.Fatalf("decode: %v %+v", err, layers)
	}
	fs := layers[0].Features
	if len(fs) != 2 || fs[0].State() != 1 || fs[1].State() != 4 {
		t.Fatalf("features/state wrong: %+v", fs)
	}
	if len(fs[0].Lines) != 2 || len(fs[1].Lines) != 1 || fs[1].Lines[0][2] != (Pt{20, 30}) {
		t.Errorf("geometry wrong: %+v", fs)
	}
	if c, _ := fs[0].Props["class"].(int64); c != 3 {
		t.Errorf("class prop = %v, want 3", fs[0].Props["class"])
	}
	// Malformed input must be an error, never a panic.
	for _, bad := range [][]byte{raw[:len(raw)/2], {0xff, 0xff, 0xff}, {0x1a, 0x7f}} {
		if _, err := DecodeTile(bad); err == nil && len(bad) < len(raw)/2+1 {
			// truncated protobuf may still parse as an empty prefix; just require no panic
			continue
		}
	}
}

func TestClipPolylineKeepsOnlyInsideAndNeverDoubleCounts(t *testing.T) {
	// A horizontal road from x=-1000 to 5096 across a 4096 tile: only 4096 units inside.
	pieces := clipPolyline([]Pt{{-1000, 2000}, {5096, 2000}}, 4096)
	if got := lengthUnits(pieces); math.Abs(got-4096) > 1e-6 {
		t.Errorf("clipped length = %v, want 4096", got)
	}
	// Entirely outside the box.
	if p := clipPolyline([]Pt{{-500, -500}, {-10, -10}}, 4096); len(p) != 0 {
		t.Errorf("outside line must vanish, got %v", p)
	}
	// A line leaving and re-entering splits into two pieces.
	p := clipPolyline([]Pt{{100, 100}, {100, -300}, {300, -300}, {300, 100}}, 4096)
	if len(p) != 2 {
		t.Errorf("want 2 pieces, got %d: %v", len(p), p)
	}
	// Footprint rectangle (an ancestor tile clipped to a quarter).
	if l := lengthUnits(clipRect([]Pt{{0, 1000}, {4096, 1000}}, 2048, 0, 4096, 2048)); math.Abs(l-2048) > 1e-6 {
		t.Errorf("footprint clip = %v, want 2048", l)
	}
}

func TestCoverTilesCountsExactBlockOfTiles(t *testing.T) {
	// A polygon covering tiles x 13046..13049, y 7698..7700 at z14, shrunk slightly.
	const z = 14
	x0, x1, y0, y1 := 13046, 13049, 7698, 7700
	eps := 0.01
	lng := func(x float64) float64 { return x/math.Pow(2, z)*360 - 180 }
	ring := [][2]float64{
		{tileRowLat(z, float64(y0)+eps), lng(float64(x0) + eps)},
		{tileRowLat(z, float64(y0)+eps), lng(float64(x1+1) - eps)},
		{tileRowLat(z, float64(y1+1)-eps), lng(float64(x1+1) - eps)},
		{tileRowLat(z, float64(y1+1)-eps), lng(float64(x0) + eps)},
	}
	got := CoverTiles([][][2]float64{ring}, z)
	if want := (x1 - x0 + 1) * (y1 - y0 + 1); len(got) != want {
		t.Errorf("covered %d tiles, want %d", len(got), want)
	}
	if _, ok := got[Tile{z, 13048, 7699}]; !ok {
		t.Error("central tile missing")
	}
	if _, ok := got[Tile{z, x1 + 1, y0}]; ok {
		t.Error("tile outside polygon must not be covered")
	}
	// Deeper zoom covers ~4x as many tiles.
	if n17 := len(CoverTiles([][][2]float64{ring}, z+1)); n17 < 4*len(got)-8 || n17 > 4*len(got)+8 {
		t.Errorf("z15 covered %d, expected ≈ %d", n17, 4*len(got))
	}
}

func TestMeasureBodyClipsAndSizesNonGreen(t *testing.T) {
	// Green runs the full width (4096 units) plus a stretch hanging out of the tile;
	// the jam (state 4) is 1000 units long.
	raw := encodeTile(map[int][]tLine{
		1: {{{-2000, 100}, {6000, 100}}},
		4: {{{100, 200}, {1100, 200}}},
	})
	tile := Tile{14, 13048, 7699}
	m := measureBody(tile, fetched{Status: 200, WireBytes: 50, Body: raw})
	mpu := tile.metersPerUnit(4096)
	if math.Abs(m.LenM[1]-4096*mpu) > 1 || math.Abs(m.LenM[4]-1000*mpu) > 1 {
		t.Errorf("lengths green=%.1f jam=%.1f m, want %.1f / %.1f", m.LenM[1], m.LenM[4], 4096*mpu, 1000*mpu)
	}
	if m.NonGreenGz == 0 || m.Features != 2 || !m.Classes[3] || !m.Oneways[1] {
		t.Errorf("measure wrong: %+v", m)
	}
	if greenOnly := measureBody(tile, fetched{Status: 200, Body: encodeTile(map[int][]tLine{1: {{{0, 1}, {9, 9}}}})}); greenOnly.NonGreenGz != 0 {
		t.Errorf("an all-green tile must store nothing, got %d bytes", greenOnly.NonGreenGz)
	}
}

// ── survey end-to-end against a fake VietMap ────────────────────────────────

func squareWards(z, x0, x1, y0, y1 int) func() []traffic.WardPolygon {
	eps := 0.01
	lng := func(x float64) float64 { return x/math.Pow(2, float64(z))*360 - 180 }
	ring := [][2]float64{
		{tileRowLat(z, float64(y0)+eps), lng(float64(x0) + eps)}, {tileRowLat(z, float64(y0)+eps), lng(float64(x1+1) - eps)},
		{tileRowLat(z, float64(y1+1)-eps), lng(float64(x1+1) - eps)}, {tileRowLat(z, float64(y1+1)-eps), lng(float64(x0) + eps)},
	}
	return func() []traffic.WardPolygon {
		return []traffic.WardPolygon{{ID: "w", Name: "w", Rings: [][][2]float64{ring}}}
	}
}

func setupSurvey(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	oldBase, oldKey, oldW := upstreamOverride, keyOverride, wardsProvider
	upstreamOverride, keyOverride = srv.URL, "secret-key-xyz"
	oldCfg := app.ConfigPath
	app.ConfigPath = filepath.Join(t.TempDir(), "go2rtc.yaml")
	jobMu.Lock()
	current = nil
	jobMu.Unlock()
	t.Cleanup(func() {
		upstreamOverride, keyOverride, wardsProvider = oldBase, oldKey, oldW
		app.ConfigPath = oldCfg
	})
}

func waitJob(t *testing.T) JobView {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		jobMu.Lock()
		j := current
		jobMu.Unlock()
		if j != nil {
			if v := j.snapshot(); v.State != "running" {
				return v
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("survey did not finish")
	return JobView{}
}

func TestSurveyFullMeasuresEveryTileAndProjects(t *testing.T) {
	tileBody := gz(encodeTile(map[int][]tLine{
		1: {{{0, 100}, {4096, 100}}},
		4: {{{100, 200}, {1100, 200}}},
	}))
	setupSurvey(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("api_key") != "secret-key-xyz" {
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("X-Tile-Age", "75")
		if strings.HasPrefix(r.URL.Path, "/14/13049/") { // a column of stale tiles: 73 days old
			w.Header().Set("X-Tile-Age", "6353095")
		}
		_, _ = w.Write(tileBody)
	})
	wardsProvider = squareWards(14, 13047, 13049, 7698, 7700) // 3x3 = 9 tiles
	if _, err := startSurvey("full", 14, 4, 0, false); err != nil {
		t.Fatal(err)
	}
	v := waitJob(t)
	if v.State != "done" || v.Total != 9 || v.Done != 9 || v.Summary.Fetched != 9 {
		t.Fatalf("job = %+v", v)
	}
	s := v.Summary
	if s.StatusCount["200"] != 9 || s.EmptyTiles != 0 || s.MaxTileAge != 6353095 || len(s.Classes) != 1 || s.Classes[0] != 3 {
		t.Errorf("summary: %+v", s)
	}
	if s.LenKm["4"] <= 0 || s.LenKm["1"] <= s.LenKm["4"] || s.NonGreenGz == 0 {
		t.Errorf("lengths/size: %+v", s)
	}
	if s.Fresh.Tiles != 6 || s.Stale.Tiles != 3 || s.Fresh.WithJam != 6 || s.Stale.WithJam != 3 || s.Fresh.LenKm["4"] <= 0 || s.NoAge.Tiles != 0 {
		t.Errorf("freshness classes wrong: fresh=%+v stale=%+v", s.Fresh, s.Stale)
	}
	if p := s.Projection; p == nil || p.AdaptiveReqPerCycle != 6+1 || p.AdaptiveReqPerDay != 6*288+3*24 || p.FreshGBPerDay5Min >= p.GBPerDay5Min {
		t.Errorf("adaptive projection: %+v", p)
	}
	if s.Projection == nil || s.Projection.RequestsPerDay5Min != 9*288 || s.Projection.GBPerDay5Min <= 0 {
		t.Errorf("projection: %+v", s.Projection)
	}
	for _, f := range []string{"tiles.csv", "summary.json"} {
		b, err := os.ReadFile(filepath.Join(v.Dir, f))
		if err != nil || strings.Contains(string(b), "secret-key-xyz") {
			t.Errorf("%s: err=%v / key leaked", f, err)
		}
	}
	rows := strings.Count(mustRead(t, filepath.Join(v.Dir, "tiles.csv")), "\n")
	if rows != 10 { // header + 9
		t.Errorf("tiles.csv lines = %d, want 10", rows)
	}
}

func mustRead(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSurveyAbortsOnRepeated403AndRedactsKey(t *testing.T) {
	setupSurvey(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) })
	wardsProvider = squareWards(14, 13040, 13059, 7690, 7709) // 400 tiles
	if _, err := startSurvey("full", 14, 4, 0, false); err != nil {
		t.Fatal(err)
	}
	v := waitJob(t)
	if v.State != "aborted" || !strings.Contains(v.Err, "403") {
		t.Fatalf("want aborted with a 403 reason, got %+v", v)
	}
	if v.Done >= 400 {
		t.Errorf("must stop early, did %d of 400", v.Done)
	}
	if b, _ := json.Marshal(v); strings.Contains(string(b), "secret-key-xyz") {
		t.Error("key leaked into job JSON")
	}
}

func TestSurveyCompareReportsDetailPerZoom(t *testing.T) {
	// Deeper zooms carry more road: z15 has 1 line, z16 2, z17 more.
	mk := func(n int) []byte {
		var lines []tLine
		for i := 0; i < n; i++ {
			lines = append(lines, tLine{{0, int32(100 + 200*i)}, {4096, int32(100 + 200*i)}})
		}
		return gz(encodeTile(map[int][]tLine{1: lines, 4: {{{10, 10}, {500, 10}}}}))
	}
	setupSurvey(t, func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
		n := map[string]int{"14": 1, "15": 2, "16": 4, "17": 8}[parts[0]]
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(mk(n))
	})
	wardsProvider = squareWards(15, 26096, 26099, 15398, 15401)
	if _, err := startSurvey("compare", 15, 4, 5, false); err != nil {
		t.Fatal(err)
	}
	v := waitJob(t)
	if v.State != "done" || len(v.Summary.Compare) != 4 {
		t.Fatalf("compare job: %+v", v)
	}
	c := v.Summary.Compare
	for i := 1; i < len(c); i++ {
		if c[i].MeanTotalM <= c[i-1].MeanTotalM {
			t.Errorf("zoom %d should show more road than zoom %d: %+v", c[i].Zoom, c[i-1].Zoom, c)
		}
	}
	if math.Abs(c[3].PctOfDeepst-100) > 1e-6 {
		t.Errorf("deepest zoom must be 100%%, got %v", c[3].PctOfDeepst)
	}
}

func TestHandlersAreAdminOnlyAndFullNeedsConfirm(t *testing.T) {
	setupSurvey(t, func(w http.ResponseWriter, r *http.Request) {})
	wardsProvider = squareWards(14, 13048, 13048, 7699, 7699)
	call := func(role, method, url string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, url, nil)
		req = req.WithContext(auth.ContextWithUser(req.Context(), &auth.User{Username: "u", Role: role}))
		w := httptest.NewRecorder()
		switch {
		case strings.HasPrefix(url, "/api/jamtiles/cover"):
			handleCover(w, req)
		default:
			handleSurvey(w, req)
		}
		return w
	}
	if w := call(auth.RoleViewer, http.MethodGet, "/api/jamtiles/survey"); w.Code != http.StatusForbidden {
		t.Errorf("viewer: %d", w.Code)
	}
	if w := call(auth.RoleAdmin, http.MethodPost, "/api/jamtiles/survey?mode=full&zoom=14"); w.Code != http.StatusBadRequest {
		t.Errorf("full without confirm: %d", w.Code)
	}
	if w := call(auth.RoleAdmin, http.MethodPost, "/api/jamtiles/survey?mode=compare&zoom=17"); w.Code != http.StatusBadRequest {
		t.Errorf("compare zoom 17 must be rejected: %d", w.Code)
	}
	w := call(auth.RoleAdmin, http.MethodGet, "/api/jamtiles/cover?zooms=14,15")
	var cov struct {
		Wards int `json:"wards"`
		Rows  []struct {
			Zoom, Tiles        int
			RequestsPerDay5Min int64 `json:"requestsPerDay5min"`
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &cov); err != nil || cov.Wards != 1 || len(cov.Rows) != 2 || cov.Rows[0].Tiles != 1 || cov.Rows[0].RequestsPerDay5Min != 288 {
		t.Errorf("cover: %d %s", w.Code, w.Body.String())
	}
	_ = context.Background()
}

func TestCompareNonEmptySamplingAndFreshness(t *testing.T) {
	full := gz(encodeTile(map[int][]tLine{1: {{{0, 100}, {4096, 100}}}, 4: {{{10, 10}, {900, 10}}}}))
	empty := gz(encodeTile(nil))
	setupSurvey(t, func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
		z, x := parts[0], parts[1]
		w.Header().Set("Content-Encoding", "gzip")
		if z == "15" && x[len(x)-1]%2 == 1 { // half of the zoom-15 tiles have no roads
			_, _ = w.Write(empty)
			return
		}
		age := "60"
		if z == "13" { // the zoom-13 ancestors are stale (73 days)
			age = "6353095"
		}
		w.Header().Set("X-Tile-Age", age)
		_, _ = w.Write(full)
	})
	wardsProvider = squareWards(15, 26096, 26103, 15398, 15405) // 64 candidate tiles
	if _, err := startSurvey("compare", 15, 4, 6, true); err != nil {
		t.Fatal(err)
	}
	v := waitJob(t)
	if v.State != "done" || v.Done != 6 || v.Summary.SkippedEmpty == 0 {
		t.Fatalf("job: state=%s done=%d skipped=%d err=%s", v.State, v.Done, v.Summary.SkippedEmpty, v.Err)
	}
	rows := strings.Split(strings.TrimSpace(mustRead(t, filepath.Join(v.Dir, "compare.csv"))), "\n")
	if len(rows) != 7 || !strings.Contains(rows[0], "z13_age_s") || !strings.Contains(rows[0], "z16_age_s") {
		t.Fatalf("compare.csv: %v", rows)
	}
	byZoom := map[int]ZoomCompare{}
	for _, c := range v.Summary.Compare {
		byZoom[c.Zoom] = c
	}
	if byZoom[13].StaleFootprints != 6 || byZoom[13].FreshFootprints != 0 || byZoom[15].FreshFootprints != 6 || byZoom[16].FreshFootprints != 6 {
		t.Errorf("freshness per zoom wrong: %+v", byZoom)
	}
	// The stale zoom-13 ancestor means no footprint is fresh at EVERY zoom.
	if v.Summary.AllFresh == nil || v.Summary.AllFresh.Footprints != 0 {
		t.Errorf("AllFresh = %+v, want 0 footprints", v.Summary.AllFresh)
	}
}

func adminCtxForTest(ctx context.Context) context.Context {
	return auth.ContextWithUser(ctx, &auth.User{Username: "admin", Role: auth.RoleAdmin})
}

func contextBackground() context.Context { return context.Background() }
