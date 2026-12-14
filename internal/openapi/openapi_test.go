package openapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/internal/app"
	"github.com/AlexxIT/go2rtc/internal/auth"
	"github.com/AlexxIT/go2rtc/internal/incidents"
	"github.com/AlexxIT/go2rtc/internal/traffic"
	"github.com/AlexxIT/go2rtc/internal/traveltime"
)

var (
	setupOnce sync.Once
	testDir   string
)

const testKey = "good-key"

func setup(t *testing.T) string {
	t.Helper()
	setupOnce.Do(func() {
		dir, err := os.MkdirTemp("", "openapi-test-")
		if err != nil {
			t.Fatal(err)
		}
		testDir = dir
		app.ConfigPath = filepath.Join(dir, "go2rtc.yaml")
		traffic.Init()
		traveltime.Init()
		incidents.Init()
		validateKey = func(path, key, ip string) (*auth.Integration, bool) {
			if key == testKey && strings.HasPrefix(path, Prefix) {
				return &auth.Integration{ID: "i1", Name: "Báo cáo tổng hợp"}, true
			}
			return nil, false
		}
	})
	return testDir
}

// call runs one request through the handler for path with the good key.
func call(t *testing.T, path, query string, headers map[string]string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	setup(t)
	var h http.HandlerFunc
	switch path {
	case "/ping":
		h = guard(handlePing)
	case "/incidents":
		h = guard(handleIncidents)
	case "/jam-points":
		h = guard(handleJamPoints)
	case "/tti-routes":
		h = guard(handleTTIRoutes)
	}
	req := httptest.NewRequest(http.MethodGet, Prefix+path+"?"+query, nil)
	req.RemoteAddr = "10.0.0.9:1234"
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h(rec, req)
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec, body
}

func key() map[string]string { return map[string]string{"X-API-Key": testKey} }

func ictTime(y, mo, d, h, mi int) time.Time {
	return time.Date(y, time.Month(mo), d, h, mi, 0, 0, vnLocation)
}

// ── auth ────────────────────────────────────────────────────────────

func TestAuthRequiresAValidKey(t *testing.T) {
	setup(t)
	rec, body := call(t, "/incidents", "live=1", nil)
	if rec.Code != 401 || body["error"].(map[string]any)["code"] != "missing_api_key" {
		t.Errorf("no key: %d %v", rec.Code, body)
	}
	rec, body = call(t, "/incidents", "live=1", map[string]string{"X-API-Key": "wrong"})
	if rec.Code != 401 || body["error"].(map[string]any)["code"] != "invalid_api_key" {
		t.Errorf("wrong key: %d %v", rec.Code, body)
	}
	if rec, _ = call(t, "/incidents", "live=1", map[string]string{"Authorization": "Bearer " + testKey}); rec.Code != 200 {
		t.Errorf("Bearer key rejected: %d", rec.Code)
	}
	if rec, _ = call(t, "/ping", "", key()); rec.Code != 200 {
		t.Errorf("ping: %d", rec.Code)
	}
	// non-GET
	setup(t)
	req := httptest.NewRequest(http.MethodPost, Prefix+"/incidents", nil)
	req.Header.Set("X-API-Key", testKey)
	rec2 := httptest.NewRecorder()
	guard(handleIncidents)(rec2, req)
	if rec2.Code != 405 {
		t.Errorf("POST: %d, want 405", rec2.Code)
	}
}

func TestPerKeyRateLimit(t *testing.T) {
	setup(t)
	rlMu.Lock()
	rlWindows = map[string]*rlWindow{}
	rlMu.Unlock()
	var last int
	for i := 0; i < rateLimitPerMin+5; i++ {
		rec, _ := call(t, "/ping", "", key())
		last = rec.Code
	}
	if last != 429 {
		t.Errorf("request #%d got %d, want 429", rateLimitPerMin+5, last)
	}
	rlMu.Lock()
	rlWindows = map[string]*rlWindow{}
	rlMu.Unlock()
}

// ── parameters ──────────────────────────────────────────────────────

func TestWindowParameterErrors(t *testing.T) {
	cases := []struct{ query, code string }{
		{"", "missing_parameter"},
		{"from=2026-03-01", "missing_parameter"},
		{"from=hôm+qua&to=2026-03-02", "invalid_time"},
		{"from=2026-03-05&to=2026-03-01", "invalid_range"},
		{"from=2026-01-01&to=2026-12-31&limit=1", ""}, // incidents allow a year — checked on jam-points below
		{"live=1&from=2026-03-01&to=2026-03-02", "bad_request"},
		{"live=1&limit=0", "invalid_limit"},
		{"live=1&offset=-1", "invalid_offset"},
	}
	for _, c := range cases {
		rec, body := call(t, "/incidents", c.query, key())
		if c.code == "" {
			if rec.Code != 200 {
				t.Errorf("%q: %d", c.query, rec.Code)
			}
			continue
		}
		if rec.Code != 400 || body["error"].(map[string]any)["code"] != c.code {
			t.Errorf("%q: %d %v, want 400 %s", c.query, rec.Code, body, c.code)
		}
	}
	rec, body := call(t, "/jam-points", "from=2026-01-01&to=2026-03-01", key())
	if rec.Code != 400 || body["error"].(map[string]any)["code"] != "range_too_large" {
		t.Errorf("jam-points 59-day range: %d %v", rec.Code, body)
	}
	if rec, _ := call(t, "/jam-points", "live=1&type=nope", key()); rec.Code != 400 {
		t.Errorf("bad type: %d", rec.Code)
	}
	if rec, _ := call(t, "/jam-points", "live=1&min_jf=11", key()); rec.Code != 400 {
		t.Errorf("bad min_jf: %d", rec.Code)
	}
}

func TestParseTime(t *testing.T) {
	from, _ := parseTime("2026-03-05", false)
	to, _ := parseTime("2026-03-05", true)
	if !from.Equal(ictTime(2026, 3, 5, 0, 0)) || to.Before(ictTime(2026, 3, 5, 23, 59)) || !to.Before(ictTime(2026, 3, 6, 0, 0)) {
		t.Errorf("date-only from/to: %v .. %v", from, to)
	}
	if got, err := parseTime("2026-03-05 14:30", false); err != nil || !got.Equal(ictTime(2026, 3, 5, 14, 30)) {
		t.Errorf("local datetime: %v %v", got, err)
	}
	if got, err := parseTime("2026-03-05T07:30:00Z", false); err != nil || !got.Equal(ictTime(2026, 3, 5, 14, 30)) {
		t.Errorf("RFC3339: %v %v", got, err)
	}
}

// ── incidents ───────────────────────────────────────────────────────

func mkIncident(t *testing.T, when time.Time, category, content string, coords bool) *incidents.Incident {
	t.Helper()
	in := &incidents.Incident{Time: when, Category: category, Content: content, Unit: "ĐỘI A", Severity: 2}
	if coords {
		in.Lat, in.Lng = 10.77, 106.7
	}
	if err := incidents.Create(in, "staff-member"); err != nil {
		t.Fatalf("Create: %v", err)
	}
	return in
}

func TestIncidentsRangeLiveAndPaging(t *testing.T) {
	setup(t)
	day := ictTime(2031, 5, 10, 9, 0) // a year no other test uses
	a := mkIncident(t, day, "Va chạm", "một", true)
	mkIncident(t, day.Add(time.Hour), "Đông xe", "hai", false)
	mkIncident(t, day.Add(2*time.Hour), "Va chạm", "ba", false)
	if _, err := incidents.EndIncident(2031, a.ID, "staff-member"); err != nil {
		t.Fatal(err)
	}

	rec, body := call(t, "/incidents", "from=2031-05-10&to=2031-05-10", key())
	if rec.Code != 200 || body["mode"] != "range" || body["total"].(float64) != 3 || body["count"].(float64) != 3 {
		t.Fatalf("range: %d %v", rec.Code, body)
	}
	data := body["data"].([]any)
	first := data[0].(map[string]any)
	if first["content"] != "một" || first["status"] != "resolved" || first["end_time"] == nil || first["lat"] == nil {
		t.Errorf("first (resolved, with coordinates): %v", first)
	}
	if _, has := first["created_by"]; has {
		t.Error("staff usernames must not be exposed")
	}
	if second := data[1].(map[string]any); second["status"] != "open" || second["lat"] != nil {
		t.Errorf("second (open, no coordinates): %v", second)
	}

	_, body = call(t, "/incidents", "from=2031-05-10&to=2031-05-10&category=Đông+xe", key())
	if body["total"].(float64) != 1 {
		t.Errorf("category filter: %v", body["total"])
	}
	_, body = call(t, "/incidents", "from=2031-05-10&to=2031-05-10&limit=2&offset=2", key())
	if body["total"].(float64) != 3 || body["count"].(float64) != 1 || body["limit"].(float64) != 2 {
		t.Errorf("paging: %v", body)
	}
	_, body = call(t, "/incidents", "from=2031-05-11&to=2031-05-12", key())
	if body["total"].(float64) != 0 || len(body["data"].([]any)) != 0 {
		t.Errorf("empty range: %v", body)
	}

	// live = everything still open, whatever its date
	_, body = call(t, "/incidents", "live=1", key())
	if body["mode"] != "live" || body["from"] != nil {
		t.Errorf("live envelope: %v", body)
	}
	for _, it := range body["data"].([]any) {
		if it.(map[string]any)["status"] != "open" {
			t.Errorf("live returned a resolved incident: %v", it)
		}
	}
	if body["total"].(float64) < 2 {
		t.Errorf("live should include the two open incidents: %v", body["total"])
	}
}

// ── jam points ──────────────────────────────────────────────────────

func writeTrafficDay(t *testing.T, date string, scans []map[string]any) {
	t.Helper()
	dir := filepath.Join(setup(t), "traffic_data")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{"date": date, "scans": scans})
	if err := os.WriteFile(filepath.Join(dir, date+".json"), b, 0644); err != nil {
		t.Fatal(err)
	}
}

func scan(at time.Time, persistent, filtered []map[string]any) map[string]any {
	return map[string]any{"scannedAt": at.UTC().Format(time.RFC3339), "raw": []any{}, "filtered": filtered, "persistent": persistent}
}

func TestJamPointsRangeLiveAndTypes(t *testing.T) {
	setup(t)
	d1, d2 := ictTime(2030, 8, 3, 8, 0), ictTime(2030, 8, 4, 17, 30)
	writeTrafficDay(t, "2030-08-03", []map[string]any{scan(d1,
		[]map[string]any{{"lat": 10.8, "lng": 106.7, "jamFactor": 9.0, "label": "Ngã tư A", "area": "Q1", "region": "R"}, {"lat": 10.9, "lng": 106.8, "jamFactor": 3.0}},
		[]map[string]any{{"lat": 10.8, "lng": 106.7, "jamFactor": 9.0, "members": 4}})})
	writeTrafficDay(t, "2030-08-04", []map[string]any{scan(d2,
		[]map[string]any{{"lat": 10.8, "lng": 106.7, "jamFactor": 7.5, "label": "Ngã tư A"}}, nil)})

	rec, body := call(t, "/jam-points", "from=2030-08-03&to=2030-08-04", key())
	if rec.Code != 200 || body["total"].(float64) != 2 {
		t.Fatalf("range: %d %v", rec.Code, body)
	}
	scans := body["data"].([]any)
	s0 := scans[0].(map[string]any)
	if s0["scanned_at"] != d1.Format(time.RFC3339) || len(s0["points"].([]any)) != 2 {
		t.Errorf("first scan: %v", s0)
	}
	p0 := s0["points"].([]any)[0].(map[string]any)
	if p0["jam_factor"].(float64) != 9.0 || p0["label"] != "Ngã tư A" || p0["area"] != "Q1" {
		t.Errorf("point fields: %v", p0)
	}

	_, body = call(t, "/jam-points", "from=2030-08-03&to=2030-08-03&min_jf=5", key())
	if pts := body["data"].([]any)[0].(map[string]any)["points"].([]any); len(pts) != 1 {
		t.Errorf("min_jf=5 kept %d points, want 1", len(pts))
	}
	_, body = call(t, "/jam-points", "from=2030-08-03&to=2030-08-03&type=filtered", key())
	if pts := body["data"].([]any)[0].(map[string]any)["points"].([]any); len(pts) != 1 || pts[0].(map[string]any)["members"].(float64) != 4 {
		t.Errorf("filtered type: %v", pts)
	}
	_, body = call(t, "/jam-points", "from=2030-08-03&to=2030-08-04&limit=1&offset=1", key())
	if body["total"].(float64) != 2 || body["count"].(float64) != 1 ||
		body["data"].([]any)[0].(map[string]any)["scanned_at"] != d2.Format(time.RFC3339) {
		t.Errorf("paging over scans: %v", body)
	}

	// live: the monitor hasn't scanned in this process, so it is the newest stored scan
	_, body = call(t, "/jam-points", "live=1", key())
	live := body["data"].([]any)
	if body["mode"] != "live" || len(live) != 1 {
		t.Fatalf("live: %v", body)
	}
	if got := live[0].(map[string]any)["scanned_at"].(string); got < d2.Format(time.RFC3339) {
		t.Errorf("live scan %v is older than the newest stored one %v", got, d2.Format(time.RFC3339))
	}
}

// ── TTI routes ──────────────────────────────────────────────────────

func writeTravelDay(t *testing.T, date string, entries []traveltime.LogEntry) {
	t.Helper()
	dir := filepath.Join(setup(t), "travel_logs")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	for _, e := range entries {
		b, _ := json.Marshal(e)
		sb.Write(b)
		sb.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(dir, date+".jsonl"), []byte(sb.String()), 0644); err != nil {
		t.Fatal(err)
	}
}

func entry(at time.Time, id, name string, tti float64) traveltime.LogEntry {
	return traveltime.LogEntry{Timestamp: at.UTC().Format(time.RFC3339Nano), RouteID: id, RouteName: name,
		LengthM: 4170, DurationSec: int(tti * 600), BaseSec: 600, DelaySec: int(tti*600) - 600, TTI: tti}
}

func TestTTIRoutesRangeFilterAndLive(t *testing.T) {
	setup(t)
	writeTravelDay(t, "2030-09-01", []traveltime.LogEntry{
		entry(ictTime(2030, 9, 1, 8, 0), "r1", "Trường Chinh", 1.2),
		entry(ictTime(2030, 9, 1, 8, 15), "r1", "Trường Chinh", 2.1),
		entry(ictTime(2030, 9, 1, 8, 0), "r2", "Đỗ Mười", 3.6),
	})
	writeTravelDay(t, "2030-09-02", []traveltime.LogEntry{entry(ictTime(2030, 9, 2, 8, 0), "r1", "Trường Chinh", 1.0)})

	rec, body := call(t, "/tti-routes", "from=2030-09-01&to=2030-09-02", key())
	if rec.Code != 200 || body["total"].(float64) != 4 {
		t.Fatalf("range: %d %v", rec.Code, body)
	}
	data := body["data"].([]any)
	var m map[string]any
	for _, it := range data {
		if it.(map[string]any)["tti"].(float64) == 2.1 {
			m = it.(map[string]any)
		}
	}
	if m == nil || m["route_id"] != "r1" || m["los"] == "" || m["delay_sec"].(float64) != 660 {
		t.Errorf("measurement: %v", m)
	}
	if ts := data[0].(map[string]any)["timestamp"].(string); !strings.HasSuffix(ts, "+07:00") {
		t.Errorf("timestamps are in Vietnam time, got %s", ts)
	}
	_, body = call(t, "/tti-routes", "from=2030-09-01&to=2030-09-02&route_id=r2", key())
	if body["total"].(float64) != 1 {
		t.Errorf("route filter: %v", body["total"])
	}
	_, body = call(t, "/tti-routes", "from=2030-09-01&to=2030-09-01&limit=2", key())
	if body["total"].(float64) != 3 || body["count"].(float64) != 2 {
		t.Errorf("paging: %v", body)
	}
	_, body = call(t, "/tti-routes", "from=2030-09-03&to=2030-09-04", key())
	if body["total"].(float64) != 0 {
		t.Errorf("empty: %v", body["total"])
	}
	if _, ok := body["routes"]; !ok {
		t.Error("routes metadata missing")
	}

	// live: each route's latest measurement, looking back a few days
	today := time.Now().In(vnLocation)
	writeTravelDay(t, today.Format("2006-01-02"), []traveltime.LogEntry{
		entry(today.Add(-30*time.Minute), "live1", "Tuyến live", 1.4),
		entry(today.Add(-10*time.Minute), "live1", "Tuyến live", 1.8),
	})
	_, body = call(t, "/tti-routes", "live=1", key())
	var got *map[string]any
	for _, it := range body["data"].([]any) {
		mm := it.(map[string]any)
		if mm["route_id"] == "live1" {
			got = &mm
		}
	}
	if body["mode"] != "live" || got == nil || (*got)["tti"].(float64) != 1.8 {
		t.Errorf("live latest measurement: %v", body)
	}
	_, body = call(t, "/tti-routes", "live=1&route_id=live1", key())
	if body["total"].(float64) != 1 {
		t.Errorf("live + route filter: %v", body["total"])
	}
}

func TestErrorBodiesAreJSON(t *testing.T) {
	rec, _ := call(t, "/incidents", "", key())
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("content type %q", ct)
	}
}

func TestDocsEndpointServesTheEmbeddedGuide(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, DocsPath, nil)
	rec := httptest.NewRecorder()
	handleDocs(rec, req)
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/markdown") ||
		!strings.Contains(rec.Body.String(), "/api/open/v1/incidents") {
		t.Fatalf("view: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if rec.Header().Get("Content-Disposition") != "" {
		t.Error("viewing must not force a download")
	}

	rec = httptest.NewRecorder()
	handleDocs(rec, httptest.NewRequest(http.MethodGet, DocsPath+"?download=1", nil))
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, `attachment; filename="open-api.md"`) {
		t.Errorf("download header = %q", cd)
	}

	rec = httptest.NewRecorder()
	handleDocs(rec, httptest.NewRequest(http.MethodPost, DocsPath, nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST = %d", rec.Code)
	}
}
