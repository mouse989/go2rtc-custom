package jamtiles

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeVietMap serves jam tiles whose freshness depends on the tile column:
//
//	x%3==0 → fresh (age 60) with a jam;  x%3==1 → stale (73 days);  x%3==2 → empty tile.
//
// It honours If-None-Match (ETag "e<x>-<y>-<gen>"), counting requests.
type fakeVietMap struct {
	mu       sync.Mutex
	hits     int
	status   int // forced status (0 = normal)
	gen      int // bump to make fresh tiles change
	notModif int
}

func (f *fakeVietMap) handler() http.HandlerFunc {
	jam := gz(encodeTile(map[int][]tLine{1: {{{0, 100}, {4096, 100}}}, 4: {{{100, 200}, {1100, 200}}}}))
	empty := gz(encodeTile(nil))
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.hits++
		status, gen := f.status, f.gen
		f.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
		x, y := parts[1], parts[2]
		xi := int(x[len(x)-1] - '0')
		etag := `W/"` + x + "-" + y + "-" + string(rune('a'+gen)) + `"`
		if r.Header.Get("If-None-Match") == etag {
			f.mu.Lock()
			f.notModif++
			f.mu.Unlock()
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		w.Header().Set("Content-Encoding", "gzip")
		switch xi % 3 {
		case 0:
			w.Header().Set("X-Tile-Age", "60")
			_, _ = w.Write(jam)
		case 1:
			w.Header().Set("X-Tile-Age", "6353095")
			_, _ = w.Write(jam)
		default:
			_, _ = w.Write(empty)
		}
	}
}

func resetCollector(t *testing.T) {
	t.Helper()
	closeCurrentSegment()
	col.mu.Lock()
	col.states, col.loaded, col.cycleNo, col.plan, col.planSig, col.st, col.bad = map[Tile]*tinfo{}, false, 0, nil, "", Status{}, 0
	col.mu.Unlock()
	cfgMu.Lock()
	cfg = defaultConfig()
	cfgMu.Unlock()
}

func setupCollector(t *testing.T, f *fakeVietMap) {
	t.Helper()
	setupSurvey(t, f.handler()) // fake upstream, key, temp ConfigPath
	resetCollector(t)
	t.Cleanup(func() { resetCollector(t) })
	c := defaultConfig()
	c.Zoom = 14
	c.DataDir = filepath.Join(t.TempDir(), "hist")
	c.Concurrency = 4
	if err := setCfg(c); err != nil {
		t.Fatal(err)
	}
	wardsProvider = squareWards(14, 13040, 13047, 7698, 7700) // x 13040..13047 (8 columns) × 3 rows = 24 tiles
}

func openSeg(t *testing.T, name string) *sql.DB {
	t.Helper()
	db, err := openDB(filepath.Join(dataDir(), name+".db"), false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func count(t *testing.T, db *sql.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCycleStoresOnlyFreshTilesAndAdaptivelyRepolls(t *testing.T) {
	f := &fakeVietMap{}
	setupCollector(t, f)
	cfg := getCfg()
	cfg.StaleRecheckCycles = 4
	_ = setCfg(cfg)

	if err := runCycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.hits != 24 {
		t.Fatalf("first cycle must poll every tile once, got %d requests", f.hits)
	}
	st := snapshotStatus()
	// columns 13040..13047 → x%3: 0,1,2,0,1,2,0,1 → fresh cols: 3 (x%3==0 is by LAST DIGIT here: 0,3,6 mod ... )
	seg := openSeg(t, "jt-z14-"+func() string { id, _, _ := periodOf(time.Now(), "week"); return id }())
	var fresh, stale, empty int
	for x := 13040; x <= 13047; x++ {
		switch (x % 10) % 3 {
		case 0:
			fresh += 3
		case 1:
			stale += 3
		default:
			empty += 3
		}
	}
	if st.LastCycle == nil || st.LastCycle.Fresh != fresh || st.LastCycle.Stale != stale || st.LastCycle.Empty != empty || st.LastCycle.Errors != 0 {
		t.Fatalf("cycle view %+v, want fresh=%d stale=%d empty=%d", st.LastCycle, fresh, stale, empty)
	}
	// Only fresh tiles get observation rows; every tile got a class row once.
	if n := count(t, seg, `SELECT COUNT(*) FROM obs`); n != fresh {
		t.Errorf("obs rows = %d, want %d (fresh only)", n, fresh)
	}
	if n := count(t, seg, `SELECT COUNT(*) FROM tstate`); n != 24 {
		t.Errorf("tstate rows = %d, want 24", n)
	}
	if n := count(t, seg, `SELECT COUNT(*) FROM obs WHERE geom IS NOT NULL AND l4 > 0`); n != fresh {
		t.Errorf("fresh obs with geometry+jam = %d, want %d", n, fresh)
	}

	// Cycle 2: fresh tiles polled (304 now → age grows, still fresh); stale/empty only 1 in 4.
	f.mu.Lock()
	f.hits = 0
	f.mu.Unlock()
	if err := runCycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.hits >= 24 || f.hits < fresh {
		t.Errorf("cycle 2 requests = %d, want >= %d fresh and < 24 (stale/empty are re-polled only every 4th cycle)", f.hits, fresh)
	}
	if f.notModif < fresh {
		t.Errorf("fresh tiles must be revalidated with If-None-Match: %d 304s, want >= %d", f.notModif, fresh)
	}
	if n := count(t, seg, `SELECT COUNT(*) FROM obs WHERE chg = 0 AND geom IS NULL`); n != fresh {
		t.Errorf("unchanged (304) observations = %d, want %d", n, fresh)
	}
	if n := count(t, seg, `SELECT COUNT(*) FROM tstate`); n != 24 {
		t.Errorf("class rows must be written only on change, got %d", n)
	}

	// New content for fresh tiles → full fetch again, flagged as changed.
	f.mu.Lock()
	f.gen = 1
	f.mu.Unlock()
	if err := runCycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := count(t, seg, `SELECT COUNT(*) FROM obs WHERE chg = 1`); n != 2*fresh {
		t.Errorf("changed observations = %d, want %d", n, 2*fresh)
	}
	if n := count(t, seg, `SELECT COUNT(*) FROM cycle`); n != 3 {
		t.Errorf("cycles = %d, want 3", n)
	}
}

func TestFreshTileTurnsStaleWhenEtagStopsChanging(t *testing.T) {
	f := &fakeVietMap{}
	setupCollector(t, f)
	cfg := getCfg()
	cfg.FreshMaxAgeSec = 120
	_ = setCfg(cfg)
	if err := runCycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Pretend 3 minutes passed since the content was fetched: a 304 then means the tile is
	// now 60s + 180s old → no longer live.
	col.mu.Lock()
	for _, in := range col.states {
		in.fetchedAt = in.fetchedAt.Add(-3 * time.Minute)
	}
	col.mu.Unlock()
	if err := runCycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := snapshotStatus(); st.KnownFresh != 0 || st.LastCycle.Stale == 0 {
		t.Errorf("tiles must turn stale, got %+v / %+v", st, st.LastCycle)
	}
	id, _, _ := periodOf(time.Now(), "week")
	seg := openSeg(t, "jt-z14-"+id)
	if n := count(t, seg, `SELECT COUNT(*) FROM tstate WHERE class = ? AND age > 120`, clsStale); n == 0 {
		t.Error("fresh→stale transitions must be recorded")
	}
}

func TestCollectorSwitchesItselfOffOnForbidden(t *testing.T) {
	f := &fakeVietMap{status: http.StatusForbidden}
	setupCollector(t, f)
	cfg := getCfg()
	cfg.Enabled = true
	_ = setCfg(cfg)
	err := runCycle(context.Background())
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("want a 403 error, got %v", err)
	}
	if getCfg().Enabled {
		t.Error("the collector must switch itself off after repeated 403")
	}
	if st := snapshotStatus(); !strings.Contains(st.Blocked, "403") || f.hits > 10 {
		t.Errorf("blocked=%q hits=%d (must stop early)", st.Blocked, f.hits)
	}
	b, _ := os.ReadFile(configPath())
	if strings.Contains(string(b), `"enabled": true`) {
		t.Error("jamtiles.json must persist enabled=false")
	}
}

func TestSegmentPeriods(t *testing.T) {
	cases := []struct {
		at       time.Time
		rot, id  string
		startDay string
	}{
		{time.Date(2026, 12, 17, 10, 0, 0, 0, vn), "week", "2026-W51", "2026-12-14"}, // Thursday → Monday 14
		{time.Date(2026, 12, 14, 0, 0, 0, 0, vn), "week", "2026-W51", "2026-12-14"},
		{time.Date(2026, 12, 13, 23, 59, 0, 0, vn), "week", "2026-W50", "2026-12-07"}, // Sunday still W50
		{time.Date(2027, 1, 1, 8, 0, 0, 0, vn), "week", "2026-W53", "2026-12-28"},     // ISO year boundary
		{time.Date(2026, 12, 31, 23, 0, 0, 0, vn), "month", "2026-12", "2026-12-01"},
		{time.Date(2027, 1, 1, 0, 0, 0, 0, vn), "month", "2027-01", "2027-01-01"},
	}
	for _, c := range cases {
		id, start, end := periodOf(c.at, c.rot)
		if id != c.id || start.Format("2006-01-02") != c.startDay || !end.After(c.at) || !start.Before(c.at.Add(time.Second)) {
			t.Errorf("periodOf(%v,%s) = %s %s..%s, want %s from %s", c.at, c.rot, id, start, end, c.id, c.startDay)
		}
		if got, ok := periodEndOf(segName(15, id)); !ok || !got.Equal(end) {
			t.Errorf("periodEndOf(%s) = %v %v, want %v", id, got, ok, end)
		}
	}
	// A cycle crossing midnight into the next week opens a new file.
	if a, _, _ := periodOf(time.Date(2026, 12, 13, 23, 55, 0, 0, vn), "week"); a == "2026-W51" {
		t.Error("Sunday evening belongs to the old week")
	}
}

func TestExportImportRoundTripAndGuards(t *testing.T) {
	f := &fakeVietMap{}
	setupCollector(t, f)
	if err := runCycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	id, _, _ := periodOf(time.Now(), "week")
	name := "jt-z14-" + id
	dir := dataDir()

	// Download while the collector holds the file: a consistent copy.
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/jamtiles/segments/download?name="+name, nil)
	handleSegmentDownload(w, adminReq(req))
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/gzip" || w.Body.Len() < 100 {
		t.Fatalf("download: %d %s %d bytes", w.Code, w.Header().Get("Content-Type"), w.Body.Len())
	}
	backup := append([]byte(nil), w.Body.Bytes()...)
	if left, _ := filepath.Glob(filepath.Join(dir, ".export-*")); len(left) != 0 {
		t.Errorf("temporary export files left behind: %v", left)
	}
	// Names that are not segment names are rejected (no path traversal).
	for _, bad := range []string{"../../etc/passwd", "jt-z15-2026-W51.db", "x"} {
		w := httptest.NewRecorder()
		handleSegmentDownload(w, adminReq(httptest.NewRequest(http.MethodGet, "/api/jamtiles/segments/download?name="+bad, nil)))
		if w.Code == http.StatusOK {
			t.Errorf("name %q must be rejected", bad)
		}
	}

	// The active file cannot be deleted or replaced by an upload.
	w = httptest.NewRecorder()
	handleSegments(w, adminReq(httptest.NewRequest(http.MethodDelete, "/api/jamtiles/segments?name="+name, nil)))
	if w.Code != http.StatusConflict {
		t.Errorf("deleting the active file: %d", w.Code)
	}
	if _, err := importSegment(dir, bytes.NewReader(backup), true); err == nil || !strings.Contains(err.Error(), "đang được ghi") {
		t.Errorf("uploading over the active file must fail, got %v", err)
	}

	// Stop writing, move the file away (simulating a backup copied elsewhere), then restore it.
	closeCurrentSegment()
	if err := removeSegmentFiles(dir, name); err != nil {
		t.Fatal(err)
	}
	if len(listSegments(dir)) != 0 {
		t.Fatal("segment should be gone")
	}
	got, err := importSegment(dir, bytes.NewReader(backup), false)
	if err != nil || got != name {
		t.Fatalf("restore: %q %v", got, err)
	}
	segs := listSegments(dir)
	if len(segs) != 1 || segs[0].Cycles != 1 || segs[0].Zoom != 14 || segs[0].Rotation != "week" {
		t.Errorf("restored segment info: %+v", segs)
	}
	db := openSeg(t, name)
	if count(t, db, `SELECT COUNT(*) FROM obs`) == 0 {
		t.Error("restored file lost its observations")
	}
	// Restoring again needs replace=1.
	if _, err := importSegment(dir, bytes.NewReader(backup), false); err == nil || !strings.Contains(err.Error(), "replace=1") {
		t.Errorf("duplicate restore must ask for replace, got %v", err)
	}
	if _, err := importSegment(dir, bytes.NewReader(backup), true); err != nil {
		t.Errorf("replace=1 restore: %v", err)
	}
	// Garbage and foreign databases are refused.
	if _, err := importSegment(dir, strings.NewReader("this is not sqlite"), false); err == nil {
		t.Error("garbage upload must be rejected")
	}
	other := filepath.Join(t.TempDir(), "other.db")
	odb, _ := openDB(other, false)
	_, _ = odb.Exec(`CREATE TABLE foo(x)`)
	odb.Close()
	ob, _ := os.ReadFile(other)
	if _, err := importSegment(dir, bytes.NewReader(ob), false); err == nil {
		t.Error("a foreign sqlite file must be rejected")
	}
	// A raw (non-gzip) .db is accepted too.
	rawDB := filepath.Join(dir, name+".db")
	rb, _ := os.ReadFile(rawDB)
	_ = removeSegmentFiles(dir, name)
	if _, err := importSegment(dir, bytes.NewReader(rb), false); err != nil {
		t.Errorf("raw .db restore: %v", err)
	}
}

func adminReq(r *http.Request) *http.Request {
	return r.WithContext(adminCtxForTest(r.Context()))
}

func TestRetentionRemovesOnlyOldInactiveFiles(t *testing.T) {
	f := &fakeVietMap{}
	setupCollector(t, f)
	dir := dataDir()
	if err := runCycle(context.Background()); err != nil { // current file (active)
		t.Fatal(err)
	}
	old := time.Date(2026, 1, 5, 12, 0, 0, 0, vn)
	for _, ts := range []time.Time{old, old.AddDate(0, 0, 30)} {
		s, err := openSegment(dir, 14, "week", ts)
		if err != nil {
			t.Fatal(err)
		}
		s.close()
	}
	if got := len(listSegments(dir)); got != 3 {
		t.Fatalf("setup: %d segments", got)
	}
	// RetentionDays 0 = keep everything.
	if d := sweepRetention(time.Now()); len(d) != 0 {
		t.Errorf("retention 0 must keep all, deleted %v", d)
	}
	cfg := getCfg()
	cfg.RetentionDays = 90
	_ = setCfg(cfg)
	deleted := sweepRetention(time.Now())
	if len(deleted) != 2 {
		t.Fatalf("deleted %v, want the 2 old files", deleted)
	}
	segs := listSegments(dir)
	if len(segs) != 1 || !segs[0].Active {
		t.Errorf("the active file must survive: %+v", segs)
	}
}

func TestConfigValidationAndPersistence(t *testing.T) {
	f := &fakeVietMap{}
	setupCollector(t, f)
	bad := []func(c *Config){
		func(c *Config) { c.IntervalSec = 60 },
		func(c *Config) { c.Zoom = 9 },
		func(c *Config) { c.Concurrency = 99 },
		func(c *Config) { c.Rotation = "day" },
		func(c *Config) { c.RetentionDays = 3 },
		func(c *Config) { c.StaleRecheckCycles = 0 },
	}
	for i, mut := range bad {
		c := getCfg()
		mut(&c)
		if err := setCfg(c); err == nil {
			t.Errorf("case %d: invalid config accepted", i)
		}
	}
	c := getCfg()
	c.Rotation, c.IntervalSec, c.Zoom = "month", 600, 15
	if err := setCfg(c); err != nil {
		t.Fatal(err)
	}
	cfgMu.Lock()
	cfg = defaultConfig()
	cfgMu.Unlock()
	loadConfig()
	if got := getCfg(); got.Rotation != "month" || got.IntervalSec != 600 || got.Zoom != 15 || got.Enabled {
		t.Errorf("reload: %+v", got)
	}
	// A corrupt file falls back to the defaults (collector OFF).
	_ = os.WriteFile(configPath(), []byte("{not json"), 0o644)
	loadConfig()
	if got := getCfg(); got.Enabled || got.Rotation != "week" {
		t.Errorf("corrupt config must fall back to defaults: %+v", got)
	}
}

func TestGeometryBlobRoundTrips(t *testing.T) {
	raw := encodeTile(map[int][]tLine{4: {{{10, 10}, {20, 10}, {20, 30}}}, 5: {{{500, 600}, {700, 650}}}})
	ex, err := extractBody(Tile{15, 26096, 15398}, raw)
	if err != nil || ex.Blob == nil {
		t.Fatalf("extract: %v", err)
	}
	pieces, err := DecodeGeom(ex.Blob)
	if err != nil || len(pieces) != 2 || pieces[0].State != 4 || len(pieces[0].Pts) != 3 || pieces[1].State != 5 {
		t.Fatalf("decode: %v %+v", err, pieces)
	}
	if pieces[0].Pts[2] != (PtF{20, 30}) || pieces[1].Pts[1] != (PtF{700, 650}) {
		t.Errorf("points changed in the round trip: %+v", pieces)
	}
	if ex2, _ := extractBody(Tile{15, 1, 1}, encodeTile(map[int][]tLine{1: {{{0, 1}, {9, 9}}}})); ex2.Blob != nil {
		t.Error("an all-green tile must produce no geometry")
	}
}
