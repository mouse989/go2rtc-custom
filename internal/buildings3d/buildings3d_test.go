package buildings3d

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/internal/auth"
	"github.com/AlexxIT/go2rtc/internal/traffic"
	"github.com/parquet-go/parquet-go"
)

type bbox64 struct {
	Xmin float64 `parquet:"xmin"`
	Xmax float64 `parquet:"xmax"`
	Ymin float64 `parquet:"ymin"`
	Ymax float64 `parquet:"ymax"`
}
type bbox32 struct {
	Xmin float32 `parquet:"xmin"`
	Xmax float32 `parquet:"xmax"`
	Ymin float32 `parquet:"ymin"`
	Ymax float32 `parquet:"ymax"`
}
type row64 struct {
	ID       string  `parquet:"id"`
	Height   float32 `parquet:"height"`
	Bbox     bbox64  `parquet:"bbox"`
	Geometry []byte  `parquet:"geometry"`
}
type row32 struct {
	ID       string  `parquet:"id"`
	Height   float64 `parquet:"height"`
	Bbox     bbox32  `parquet:"bbox"`
	Geometry []byte  `parquet:"geometry"`
}

// wkbPoly builds a little-endian polygon WKB (optionally with Z).
func wkbPoly(ring [][2]float64, z bool) []byte {
	var b bytes.Buffer
	b.WriteByte(1)
	t := uint32(3)
	if z {
		t = 1003
	}
	binary.Write(&b, binary.LittleEndian, t)
	binary.Write(&b, binary.LittleEndian, uint32(1))
	binary.Write(&b, binary.LittleEndian, uint32(len(ring)))
	for _, p := range ring {
		binary.Write(&b, binary.LittleEndian, p[0])
		binary.Write(&b, binary.LittleEndian, p[1])
		if z {
			binary.Write(&b, binary.LittleEndian, 5.0)
		}
	}
	return b.Bytes()
}

func wkbMulti(polys ...[]byte) []byte {
	var b bytes.Buffer
	b.WriteByte(1)
	binary.Write(&b, binary.LittleEndian, uint32(6))
	binary.Write(&b, binary.LittleEndian, uint32(len(polys)))
	for _, p := range polys {
		b.Write(p)
	}
	return b.Bytes()
}

func square(lng, lat, dx, dy float64) [][2]float64 {
	return [][2]float64{{lng, lat}, {lng + dx, lat}, {lng + dx, lat + dy}, {lng, lat + dy}, {lng, lat}}
}

type fx struct {
	id       string
	h        float64
	lng, lat float64
	dx, dy   float64
	z, multi bool
	noGeom   bool
}

// fixtures: sorted by longitude so row groups can be pruned.
func fixtures() []fx {
	var out []fx
	// far away (Cambodia) — pruned / filtered out
	for i := 0; i < 120; i++ {
		out = append(out, fx{id: "far" + string(rune('a'+i%26)) + string(rune('a'+i/26)), h: 10, lng: 105.5 + float64(i)*0.001, lat: 11.5, dx: 0.00015, dy: 0.00012})
	}
	// HCMC inside the default boxes
	for i := 0; i < 60; i++ {
		out = append(out, fx{id: "hcm" + string(rune('a'+i%26)) + string(rune('a'+i/26)), h: 8 + float64(i), lng: 106.70 + float64(i)*0.0004, lat: 10.775, dx: 0.00015, dy: 0.00012, z: i%2 == 0})
	}
	out = append(out,
		fx{id: "tiny", h: 20, lng: 106.7123, lat: 10.7751, dx: 0.00002, dy: 0.00002},   // ≈ 4 m² → dropped
		fx{id: "nohgt", h: 0.3, lng: 106.7133, lat: 10.7751, dx: 0.00015, dy: 0.00012}, // h < 0.8 → dropped
		fx{id: "tall", h: 900, lng: 106.7143, lat: 10.7751, dx: 0.00015, dy: 0.00012},  // clamped to 220
		fx{id: "multi", h: 15, lng: 106.7153, lat: 10.7751, dx: 0.00015, dy: 0.00012, multi: true},
		fx{id: "hcmaa", h: 99, lng: 106.7003, lat: 10.775, dx: 0.00015, dy: 0.00012}, // duplicate id of hcmaa → ignored
		fx{id: "nogeom", h: 12, lng: 106.7163, lat: 10.7751, dx: 0.00015, dy: 0.00012, noGeom: true},
	)
	return out
}

func writeParquet(t *testing.T, path string, f32 bool) (rowGroups int) {
	t.Helper()
	fh, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	fs := fixtures()
	geom := func(x fx) []byte {
		if x.noGeom {
			return nil
		}
		r := square(x.lng, x.lat, x.dx, x.dy)
		if x.multi {
			small := square(x.lng+0.0005, x.lat, 0.00002, 0.00002)
			return wkbMulti(wkbPoly(small, false), wkbPoly(r, false))
		}
		return wkbPoly(r, x.z)
	}
	if f32 {
		w := parquet.NewGenericWriter[row32](fh, parquet.MaxRowsPerRowGroup(40))
		var rows []row32
		for _, x := range fs {
			rows = append(rows, row32{x.id, x.h, bbox32{float32(x.lng), float32(x.lng + x.dx), float32(x.lat), float32(x.lat + x.dy)}, geom(x)})
		}
		if _, err := w.Write(rows); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	} else {
		w := parquet.NewGenericWriter[row64](fh, parquet.MaxRowsPerRowGroup(40))
		var rows []row64
		for _, x := range fs {
			rows = append(rows, row64{x.id, float32(x.h), bbox64{x.lng, x.lng + x.dx, x.lat, x.lat + x.dy}, geom(x)})
		}
		if _, err := w.Write(rows); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	fi, _ := os.Stat(path)
	pf, err := parquet.OpenFile(fh, fi.Size())
	if err != nil {
		t.Fatal(err)
	}
	return len(pf.RowGroups())
}

func useDataDir(t *testing.T, c Config) {
	t.Helper()
	c.DataDir = t.TempDir()
	cfgMu.Lock()
	old := cfg
	cfg = c
	cfgMu.Unlock()
	t.Cleanup(func() {
		cfgMu.Lock()
		cfg = old
		cfgMu.Unlock()
		st.reload()
	})
	st.reload()
}

func checkBuilt(t *testing.T, label string) {
	t.Helper()
	info := st.status()
	if !info.Available {
		t.Fatalf("%s: dataset not available (job: %+v)", label, jobView())
	}
	// 60 HCMC + tall + multi = 62 (tiny, low, duplicate, no-geometry dropped; Cambodia outside the boxes)
	if info.Count != 62 {
		t.Errorf("%s: %d buildings, want 62", label, info.Count)
	}
	var h float64
	var a float64
	if err := st.db.QueryRow(`SELECT height, area_m2 FROM buildings_3d WHERE id = ?`, hash63("tall")).Scan(&h, &a); err != nil || h != 220 {
		t.Errorf("%s: tall height = %v (%v), want clamped to 220", label, h, err)
	}
	// the multipolygon keeps its LARGEST ring (≈ 15 × 13 m), not the 2 m one
	if err := st.db.QueryRow(`SELECT area_m2 FROM buildings_3d WHERE id = ?`, hash63("multi")).Scan(&a); err != nil || a < 100 {
		t.Errorf("%s: multi area = %v (%v), want the big ring", label, a, err)
	}
	if err := st.db.QueryRow(`SELECT height FROM buildings_3d WHERE id = ?`, hash63("hcmaa")).Scan(&h); err != nil || h != 8 {
		t.Errorf("%s: duplicate id must keep the first row (h=8), got %v (%v)", label, h, err)
	}
}

func TestBuildFromLocalParquet(t *testing.T) {
	for _, f32 := range []bool{false, true} {
		dir := t.TempDir()
		p := filepath.Join(dir, "gba.parquet")
		total := writeParquet(t, p, f32)
		if total < 4 {
			t.Fatalf("fixture has %d row groups, want several", total)
		}
		c := defaultConfig()
		c.SourceFile = p
		useDataDir(t, c)
		if err := build(context.Background(), getCfg(), dbPath()); err != nil {
			t.Fatalf("f32=%v: %v", f32, err)
		}
		st.reload()
		checkBuilt(t, map[bool]string{false: "float64 bbox", true: "float32 bbox"}[f32])
		if v := jobView(); v.RowGroups >= total {
			t.Errorf("row-group pruning did not skip anything: %d of %d", v.RowGroups, total)
		}
	}
}

func TestBuildFromHTTPRangeSource(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "gba.parquet")
	writeParquet(t, p, false)
	var ranged, full int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "" {
			full++
		} else {
			ranged++
		}
		f, _ := os.Open(p)
		defer f.Close()
		fi, _ := f.Stat()
		http.ServeContent(w, r, "gba.parquet", fi.ModTime(), f)
	}))
	defer ts.Close()
	c := defaultConfig()
	c.SourceURL = ts.URL + "/gba.parquet"
	useDataDir(t, c)
	if err := build(context.Background(), getCfg(), dbPath()); err != nil {
		t.Fatal(err)
	}
	st.reload()
	checkBuilt(t, "http")
	if ranged == 0 || full != 0 {
		t.Errorf("ranged=%d full=%d — the whole file must never be downloaded in one go", ranged, full)
	}
	// a server without Range support is reported clearly
	nr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("x")) }))
	defer nr.Close()
	c2 := getCfg()
	c2.SourceURL = nr.URL
	if err := build(context.Background(), c2, dbPath()+"2"); err == nil || !strings.Contains(err.Error(), "Range") {
		t.Errorf("no-range server: %v", err)
	}
}

func TestBuildCancelledKeepsExistingData(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "gba.parquet")
	writeParquet(t, p, false)
	c := defaultConfig()
	c.SourceFile = p
	useDataDir(t, c)
	if err := build(context.Background(), getCfg(), dbPath()); err != nil {
		t.Fatal(err)
	}
	st.reload()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := build(ctx, getCfg(), dbPath()); err == nil {
		t.Fatal("cancelled build must fail")
	}
	st.reload()
	if !st.status().Available || st.status().Count != 62 {
		t.Errorf("a cancelled rebuild must not touch the installed dataset: %+v", st.status())
	}
	if _, err := os.Stat(dbPath() + ".tmp"); err == nil {
		t.Error("temporary file left behind")
	}
}

func TestWKBParsing(t *testing.T) {
	r := square(106.7, 10.77, 0.0002, 0.0001)
	for name, b := range map[string][]byte{"2d": wkbPoly(r, false), "z": wkbPoly(r, true), "multi": wkbMulti(wkbPoly(r, true))} {
		rings, err := outerRings(b)
		if err != nil || len(rings) != 1 || len(rings[0]) != 5 || math.Abs(rings[0][2].lng-106.7002) > 1e-9 {
			t.Errorf("%s: %v %v", name, rings, err)
		}
	}
	if _, err := outerRings(wkbPoly(r, false)[:20]); err == nil {
		t.Error("truncated WKB must error")
	}
	if a := ringAreaM2([]pt{{106.7, 10.77}, {106.7002, 10.77}, {106.7002, 10.7701}, {106.7, 10.7701}}); math.Abs(a-242) > 8 {
		t.Errorf("area = %.1f m², want ≈ 242 (≈ 21.9 m × 11.1 m)", a)
	}
}

func call(h http.HandlerFunc, u *auth.User, method, url string, hdr ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, url, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	if u != nil {
		req = req.WithContext(auth.ContextWithUser(req.Context(), u))
	}
	w := httptest.NewRecorder()
	h(w, req)
	return w
}

func TestTileAPIAndPermissions(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "gba.parquet")
	writeParquet(t, p, false)
	c := defaultConfig()
	c.SourceFile = p
	useDataDir(t, c)
	if err := build(context.Background(), getCfg(), dbPath()); err != nil {
		t.Fatal(err)
	}
	st.reload()

	admin := &auth.User{Username: "a", Role: auth.RoleAdmin}
	with3D := &auth.User{Username: "v", Role: auth.RoleViewer, AllowMap3D: true}
	without := &auth.User{Username: "w", Role: auth.RoleViewer}

	// z15 tile containing 106.70 / 10.775
	n := math.Pow(2, 15)
	x := int((106.70 + 180) / 360 * n)
	lat := 10.775 * math.Pi / 180
	y := int((1 - math.Log(math.Tan(lat)+1/math.Cos(lat))/math.Pi) / 2 * n)
	url := "/api/buildings3d/tile?z=15&x=" + itoa(x) + "&y=" + itoa(y)

	if w := call(handleTile, nil, "GET", url); w.Code != http.StatusUnauthorized {
		t.Errorf("anonymous: %d", w.Code)
	}
	if w := call(handleTile, without, "GET", url); w.Code != http.StatusForbidden {
		t.Errorf("no allow_map_3d: %d", w.Code)
	}
	w := call(handleTile, with3D, "GET", url)
	if w.Code != 200 || w.Header().Get("Cache-Control") == "" {
		t.Fatalf("tile: %d %s", w.Code, w.Body.String())
	}
	var tl struct {
		B         [][]json.RawMessage `json:"b"`
		N         int                 `json:"n"`
		Truncated bool                `json:"truncated"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &tl); err != nil || tl.N < 10 || tl.N != len(tl.B) || tl.Truncated {
		t.Fatalf("tile body: %v n=%d len=%d", err, tl.N, len(tl.B))
	}
	var id int64
	var h float64
	var ring []float64
	_ = json.Unmarshal(tl.B[0][0], &id)
	_ = json.Unmarshal(tl.B[0][1], &h)
	if err := json.Unmarshal(tl.B[0][2], &ring); err != nil || len(ring) < 6 || len(ring)%2 != 0 || h < 2.5 {
		t.Errorf("first building: id=%d h=%v ring=%v err=%v", id, h, ring, err)
	}
	// gzip variant is the same document
	gzw := call(handleTile, admin, "GET", url, "Accept-Encoding", "gzip")
	if gzw.Header().Get("Content-Encoding") != "gzip" {
		t.Fatal("no gzip")
	}
	zr, err := gzip.NewReader(gzw.Body)
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := io.ReadAll(zr)
	if !bytes.Equal(plain, w.Body.Bytes()) {
		t.Error("gzip body differs from the plain one")
	}
	// minArea hides small footprints (all fixtures are ≈ 220 m² → 120 keeps them, a tile far away has none)
	if w := call(handleTile, with3D, "GET", url+"&minArea=120"); w.Code != 200 {
		t.Errorf("minArea: %d", w.Code)
	}
	if w := call(handleTile, with3D, "GET", "/api/buildings3d/tile?z=15&x=1&y=1"); w.Code != 200 || !strings.Contains(w.Body.String(), `"n":0`) {
		t.Errorf("empty tile: %d %s", w.Code, w.Body.String())
	}
	if w := call(handleTile, with3D, "GET", "/api/buildings3d/tile?z=9&x=1&y=1"); w.Code != 400 {
		t.Errorf("bad zoom: %d", w.Code)
	}
	// status
	sw := call(handleStatus, with3D, "GET", "/api/buildings3d/status")
	if sw.Code != 200 || !strings.Contains(sw.Body.String(), `"available":true`) {
		t.Errorf("status: %d %s", sw.Code, sw.Body.String())
	}
	// admin-only endpoints
	if w := call(handleBuild, with3D, "POST", "/api/buildings3d/build?confirm=1"); w.Code != http.StatusForbidden {
		t.Errorf("build as viewer: %d", w.Code)
	}
	if w := call(handleConfig, with3D, "GET", "/api/buildings3d/config"); w.Code != http.StatusForbidden {
		t.Errorf("config as viewer: %d", w.Code)
	}
	if w := call(handleBuild, admin, "POST", "/api/buildings3d/build"); w.Code != 400 {
		t.Errorf("build without confirm: %d", w.Code)
	}
	if w := call(handleData, admin, "DELETE", "/api/buildings3d/data"); w.Code != http.StatusNoContent || st.status().Available {
		t.Errorf("delete data: %d available=%v", w.Code, st.status().Available)
	}
	if w := call(handleTile, with3D, "GET", url); w.Code != http.StatusNotFound {
		t.Errorf("tile without dataset: %d", w.Code)
	}
}

func TestStartBuildJobLifecycle(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "gba.parquet")
	writeParquet(t, p, false)
	c := defaultConfig()
	c.SourceFile = p
	useDataDir(t, c)
	if err := startBuild(); err != nil {
		t.Fatal(err)
	}
	if err := startBuild(); err == nil {
		t.Error("a second build must be refused while one runs")
	}
	deadline := time.Now().Add(20 * time.Second)
	for jobView().Running && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if v := jobView(); v.Running || v.Error != "" || v.Phase != "hoàn tất" || v.Buildings != 62 {
		t.Fatalf("job: %+v", v)
	}
	if !st.status().Available {
		t.Error("the store must reopen the new file after a build")
	}
}

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }

func TestWholeCityKeepsOnlyWhatIsInsideTheWardOutlines(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "gba.parquet")
	writeParquet(t, p, false)
	c := defaultConfig()
	c.SourceFile = p
	c.WholeCity = true
	c.Boxes = []Box{{"không dùng", 0, 0, 1, 1}} // ignored in whole-city mode
	useDataDir(t, c)

	old := wardsProvider
	t.Cleanup(func() { wardsProvider = old })

	// no outlines imported → a clear error, nothing written
	wardsProvider = func() []traffic.WardPolygon { return nil }
	if err := build(context.Background(), getCfg(), dbPath()); err == nil || !strings.Contains(err.Error(), "ranh phường") {
		t.Fatalf("no wards: %v", err)
	}
	if _, err := os.Stat(dbPath()); err == nil {
		t.Fatal("a failed build must leave no dataset behind")
	}

	// two wards (an L-shape would also do): together they cover lng 106.6999–106.7121, lat 10.774–10.776
	ring := func(w, s, e, n float64) [][2]float64 { return [][2]float64{{w, s}, {e, s}, {e, n}, {w, n}, {w, s}} }
	wardsProvider = func() []traffic.WardPolygon {
		return []traffic.WardPolygon{
			{ID: "a", Name: "A", Rings: [][][2]float64{ring(106.6999, 10.774, 106.7060, 10.776)}},
			{ID: "b", Name: "B", Rings: [][][2]float64{ring(106.7060, 10.774, 106.7121, 10.776)}},
		}
	}
	if err := build(context.Background(), getCfg(), dbPath()); err != nil {
		t.Fatal(err)
	}
	st.reload()
	// hcm i has its centre at lng 106.700 + i·0.0004 + 0.000075 → i = 0…30 inside; the duplicate id, the
	// tiny / low ones and everything east of 106.7121 (tall, multi, nogeom) or in Cambodia are out.
	if info := st.status(); !info.Available || info.Count != 31 {
		t.Fatalf("whole-city build kept %d buildings, want 31 (%+v)", info.Count, info)
	}
	if info := st.status(); !strings.Contains(info.Source, "địa giới TP.HCM") {
		t.Errorf("source label: %q", info.Source)
	}
	// the build endpoint refuses up-front when no outlines exist
	wardsProvider = func() []traffic.WardPolygon { return nil }
	admin := &auth.User{Username: "a", Role: auth.RoleAdmin}
	if w := call(handleBuild, admin, "POST", "/api/buildings3d/build?confirm=1"); w.Code != http.StatusConflict {
		t.Errorf("build without wards: %d", w.Code)
	}
}
