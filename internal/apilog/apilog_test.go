package apilog

import (
	"bufio"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	Start(d)
	if _, err := SetEnabled(true, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dir.Store(""); cfgPtr.Store(&Config{}) })
	return d
}

func serve(h http.Handler, method, target string, mod func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	req.RemoteAddr = "10.1.2.3:5555"
	if mod != nil {
		mod(req)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func today() string { return time.Now().In(vnLocation).Format("2006-01-02") }

func all(t *testing.T, f Filter) *Result {
	t.Helper()
	res, err := Query(f)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	return res
}

func TestRecordsMethodPathStatusSizeAndCaller(t *testing.T) {
	newDir(t)
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		SetUser(r.Context(), "hoa")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("hello"))
	}))
	serve(h, http.MethodPost, "/api/incidents?year=2026", func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer SECRET-TOKEN")
		r.Header.Set("User-Agent", "curl/8")
		r.Header.Set("X-Forwarded-For", "203.0.113.7, 10.0.0.1")
	})
	res := all(t, Filter{})
	if res.Total != 1 {
		t.Fatalf("total = %d", res.Total)
	}
	e := res.Entries[0]
	if e.Method != "POST" || e.Path != "/api/incidents" || e.Query != "year=2026" || e.Status != 201 || e.Bytes != 5 ||
		e.User != "hoa" || e.IP != "203.0.113.7" || e.Auth != "bearer" || e.UA != "curl/8" {
		t.Errorf("entry = %+v", e)
	}
	raw, _ := os.ReadFile(filepath.Join(logDir(), today()+".jsonl"))
	if strings.Contains(string(raw), "SECRET-TOKEN") {
		t.Error("the bearer token must never be written to the log")
	}
}

func TestSecretsInTheQueryAreRedacted(t *testing.T) {
	newDir(t)
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	serve(h, http.MethodGet, "/api/ws?src=cam1&token=abc123&ApiKey=k9&password=p", nil)
	e := all(t, Filter{}).Entries[0]
	if strings.Contains(e.Query, "abc123") || strings.Contains(e.Query, "k9") || strings.Contains(e.Query, "p&") ||
		!strings.Contains(e.Query, "src=cam1") || e.Auth != "query_token" {
		t.Errorf("query %q auth %q", e.Query, e.Auth)
	}
	if strings.Contains(e.Query, "password=p") {
		t.Errorf("password leaked: %q", e.Query)
	}
}

func TestWhatIsNotLogged(t *testing.T) {
	newDir(t)
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	serve(h, http.MethodGet, "/index.html", nil)      // not API
	serve(h, http.MethodGet, "/api/api-log", nil)     // the viewer itself
	serve(h, http.MethodGet, "/api/log", nil)         // server-log polling
	serve(h, http.MethodOptions, "/api/streams", nil) // CORS preflight
	serve(h, http.MethodHead, "/api/streams", nil)
	serve(h, http.MethodGet, "/api/streams", nil) // the only one
	skip := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { Skip(r.Context()) }))
	serve(skip, http.MethodGet, "/api/frame.jpeg", nil) // internal loopback
	if res := all(t, Filter{}); res.Total != 1 || res.Entries[0].Path != "/api/streams" {
		t.Errorf("logged %d entries: %+v", res.Total, res.Entries)
	}
}

func TestStatusDefaultsAndPanics(t *testing.T) {
	newDir(t)
	noWrite := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	serve(noWrite, http.MethodGet, "/api/a", nil)
	forbidden := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "no", 403) }))
	serve(forbidden, http.MethodGet, "/api/b", nil)
	boom := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { panic(http.ErrAbortHandler) }))
	func() {
		defer func() { _ = recover() }()
		serve(boom, http.MethodPost, "/api/c", nil)
	}()
	got := map[string]int{}
	for _, e := range all(t, Filter{}).Entries {
		got[e.Path] = e.Status
	}
	if got["/api/a"] != 200 || got["/api/b"] != 403 || got["/api/c"] != 500 {
		t.Errorf("statuses = %v", got)
	}
}

type hijackRecorder struct {
	*httptest.ResponseRecorder
	hijacked bool
}

func (h *hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h.hijacked = true
	c1, _ := net.Pipe()
	return c1, bufio.NewReadWriter(bufio.NewReader(c1), bufio.NewWriter(c1)), nil
}

// WebSocket and streaming handlers need Hijack/Flush to keep working through
// the wrapper; an upgraded (hijacked) connection is logged as 101 and a
// flushed stream as 200.
func TestStreamingInterfacesPassThrough(t *testing.T) {
	newDir(t)
	var flushed, hijackedOK bool
	stream := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
			flushed = true
		}
	}))
	serve(stream, http.MethodGet, "/api/stream.mjpeg", nil)

	ws := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hj, ok := w.(http.Hijacker); ok {
			if c, _, err := hj.Hijack(); err == nil {
				c.Close()
				hijackedOK = true
			}
		}
	}))
	rec := &hijackRecorder{ResponseRecorder: httptest.NewRecorder()}
	ws.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/ws?src=x", nil))

	if !flushed || !hijackedOK || !rec.hijacked {
		t.Fatalf("flush=%v hijack=%v underlying=%v", flushed, hijackedOK, rec.hijacked)
	}
	got := map[string]int{}
	for _, e := range all(t, Filter{}).Entries {
		got[e.Path] = e.Status
	}
	if got["/api/ws"] != 101 || got["/api/stream.mjpeg"] != 200 {
		t.Errorf("statuses = %v", got)
	}
}

func TestActorAndAuthKinds(t *testing.T) {
	newDir(t)
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "" {
			SetActor(r.Context(), "Báo cáo tổng hợp")
		}
	}))
	serve(h, http.MethodGet, "/api/open/v1/incidents", func(r *http.Request) { r.Header.Set("X-API-Key", "k") })
	serve(h, http.MethodGet, "/api/x", func(r *http.Request) { r.AddCookie(&http.Cookie{Name: "go2rtc_token", Value: "t"}) })
	serve(h, http.MethodGet, "/api/y", nil)
	kinds := map[string]Entry{}
	for _, e := range all(t, Filter{}).Entries {
		kinds[e.Path] = e
	}
	if e := kinds["/api/open/v1/incidents"]; e.Auth != "api_key" || e.Actor != "Báo cáo tổng hợp" {
		t.Errorf("api key entry = %+v", e)
	}
	if kinds["/api/x"].Auth != "cookie" || kinds["/api/y"].Auth != "none" {
		t.Errorf("auth kinds: %+v %+v", kinds["/api/x"], kinds["/api/y"])
	}
}

func TestQueryFilters(t *testing.T) {
	newDir(t)
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/missing":
			http.NotFound(w, r)
		case "/api/boom":
			http.Error(w, "x", 500)
		case "/api/moved":
			http.Redirect(w, r, "/api/x", 302)
		}
	}))
	for _, c := range []struct{ m, p string }{
		{"GET", "/api/streams"}, {"GET", "/api/missing"}, {"POST", "/api/incidents"}, {"POST", "/api/boom"},
		{"PUT", "/api/users"}, {"DELETE", "/api/users"}, {"GET", "/api/moved"},
	} {
		serve(h, c.m, c.p, nil)
	}
	count := func(f Filter) int { return all(t, f).Total }
	if n := count(Filter{}); n != 7 {
		t.Errorf("all = %d", n)
	}
	if n := count(Filter{Method: "GET"}); n != 3 {
		t.Errorf("GET = %d", n)
	}
	if n := count(Filter{Method: "POST"}); n != 2 {
		t.Errorf("POST = %d", n)
	}
	if n := count(Filter{Method: "WRITE"}); n != 4 {
		t.Errorf("WRITE = %d", n)
	}
	if n := count(Filter{Status: "4xx"}); n != 1 {
		t.Errorf("4xx = %d", n)
	}
	if n := count(Filter{Status: "error"}); n != 2 {
		t.Errorf("error = %d", n)
	}
	if n := count(Filter{Status: "3xx"}); n != 1 {
		t.Errorf("3xx = %d", n)
	}
	if n := count(Filter{Q: "USERS"}); n != 2 {
		t.Errorf("search USERS = %d", n)
	}
	res := all(t, Filter{Limit: 2})
	if len(res.Entries) != 2 || res.Total != 7 || !res.Truncated {
		t.Errorf("limit: %d entries total %d truncated %v", len(res.Entries), res.Total, res.Truncated)
	}
}

func TestRangesAcrossDaysTornLinesAndRetention(t *testing.T) {
	d := newDir(t)
	now := time.Now().In(vnLocation)
	write := func(day time.Time, lines ...string) {
		if err := os.WriteFile(filepath.Join(d, day.Format("2006-01-02")+".jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	e := func(day time.Time, path string) string {
		return `{"time":"` + day.Format(time.RFC3339) + `","method":"GET","path":"` + path + `","status":200,"ms":1,"bytes":0,"ip":"1.1.1.1"}`
	}
	y1, y2 := now.AddDate(0, 0, -1), now.AddDate(0, 0, -2)
	write(y2, e(y2, "/api/old"))
	write(y1, e(y1, "/api/yesterday"), `{"time":"2026-01`) // torn last line
	res := all(t, Filter{From: y2.Format("2006-01-02"), To: y1.Format("2006-01-02")})
	if res.Total != 2 || res.Entries[0].Path != "/api/yesterday" || res.Entries[1].Path != "/api/old" {
		t.Errorf("two days, newest first: %+v", res.Entries)
	}

	// invalid ranges
	for _, f := range []Filter{{From: "bad"}, {From: "2026-03-05", To: "2026-03-01"}, {From: "2026-01-01", To: "2026-03-01"}} {
		if _, err := Query(f); err == nil {
			t.Errorf("Query(%+v) should fail", f)
		}
	}

	// retention
	oldDay := now.AddDate(0, 0, -(RetentionDays + 3))
	write(oldDay, e(oldDay, "/api/ancient"))
	cleanup(time.Now())
	if _, err := os.Stat(filepath.Join(d, oldDay.Format("2006-01-02")+".jsonl")); !os.IsNotExist(err) {
		t.Error("a file older than the retention window should be deleted")
	}
	if _, err := os.Stat(filepath.Join(d, y1.Format("2006-01-02")+".jsonl")); err != nil {
		t.Error("recent files must be kept")
	}
}

// Logging is OFF until an admin turns it on; the setting survives a restart,
// can expire by itself, and old entries stay readable while it is off.
func TestOnOffSettingDefaultOffPersistsAndExpires(t *testing.T) {
	d := t.TempDir()
	Start(d)
	t.Cleanup(func() { dir.Store(""); cfgPtr.Store(&Config{}) })
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))

	if st := GetStatus(); st.Enabled || st.Active {
		t.Fatalf("fresh install must start OFF: %+v", st)
	}
	serve(h, http.MethodGet, "/api/while-off", nil)
	if all(t, Filter{}).Total != 0 {
		t.Error("nothing may be logged while off")
	}

	st, err := SetEnabled(true, 0)
	if err != nil || !st.Active || st.Until != "" {
		t.Fatalf("turn on: %+v %v", st, err)
	}
	serve(h, http.MethodGet, "/api/while-on", nil)

	// a restart reads the saved setting back
	cfgPtr.Store(&Config{})
	Start(d)
	if !GetStatus().Active {
		t.Error("the setting should survive a restart")
	}

	// turning off keeps what was logged
	if _, err := SetEnabled(false, 0); err != nil {
		t.Fatal(err)
	}
	serve(h, http.MethodGet, "/api/after-off", nil)
	res := all(t, Filter{})
	if res.Total != 1 || res.Entries[0].Path != "/api/while-on" {
		t.Errorf("entries after turning off: %+v", res.Entries)
	}

	// auto-off
	st, err = SetEnabled(true, 30)
	if err != nil || !st.Active || st.Until == "" {
		t.Fatalf("turn on for 30 minutes: %+v %v", st, err)
	}
	now := time.Now()
	c := currentConfig()
	if !activeAt(c, now.Add(29*time.Minute)) || activeAt(c, now.Add(31*time.Minute)) {
		t.Errorf("auto-off boundary wrong for until=%s", c.Until)
	}
	if _, err := SetEnabled(true, -1); err == nil {
		t.Error("negative minutes must be rejected")
	}
}
