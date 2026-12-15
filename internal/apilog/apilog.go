// Package apilog records every request to the HTTP API (GET, POST, PUT,
// DELETE …) — who called what, when, and what came back — for the admin-only
// "Log API" tab of the Log page.
//
// It is an http.Handler wrapper (Middleware) placed outside the auth
// middleware, so refused requests (401/403) are logged too. Only metadata is
// kept: never the request body, never credentials — the Authorization header,
// cookies and secret-looking query parameters (token, apikey, password …) are
// not stored (see authKind / redactQuery).
//
// Entries go to daily JSONL files (api_log/YYYY-MM-DD.jsonl, Vietnam day) via
// a buffered background writer, so a slow disk never slows a request; when the
// buffer is full an entry is dropped (and counted) rather than blocking.
// Files older than the retention window are deleted.
package apilog

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AlexxIT/go2rtc/internal/app"
	"github.com/rs/zerolog"
)

// Entry is one logged request.
type Entry struct {
	Time       string `json:"time"`            // RFC3339, Vietnam time
	Method     string `json:"method"`          // GET, POST, …
	Path       string `json:"path"`            // /api/…
	Query      string `json:"query,omitempty"` // secrets redacted
	Status     int    `json:"status"`
	DurationMs int64  `json:"ms"`
	Bytes      int64  `json:"bytes"`
	IP         string `json:"ip"`
	User       string `json:"user,omitempty"`   // logged-in username
	Actor      string `json:"actor,omitempty"`  // API-key integration name (open API, pushes)
	Auth       string `json:"auth,omitempty"`   // bearer | cookie | api_key | query_token | none
	Reason     string `json:"reason,omitempty"` // why a request was refused (expired token, no permission …)
	UA         string `json:"ua,omitempty"`
}

const (
	// RetentionDays is how many days of log files are kept.
	RetentionDays = 30
	// MaxRangeDays is the widest range one query may read.
	MaxRangeDays = 31
	queueSize    = 8192
	maxLine      = 1 << 20
)

var (
	log        zerolog.Logger
	vnLocation = loadVN()
	dir        atomic.Value // string; empty = logging off
	queue      chan Entry
	flushReq   chan chan struct{}
	started    sync.Once
	dropped    atomic.Int64
	fileRe     = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}\.jsonl$`)

	// Paths never logged: the log viewers poll themselves, which would fill
	// the log with the act of reading it.
	skipPaths = map[string]bool{"/api/api-log": true, "/api/api-log/config": true, "/api/log": true}
)

func loadVN() *time.Location {
	if l, err := time.LoadLocation("Asia/Ho_Chi_Minh"); err == nil {
		return l
	}
	return time.FixedZone("ICT", 7*3600)
}

// Init prepares <config dir>/api_log. Logging itself starts OFF and is switched
// on by an admin (Admin → Settings, or the Log page's "Log API" tab), because
// it produces a lot of data and is only needed while debugging.
func Init() {
	log = app.GetLogger("apilog")
	Start(filepath.Join(filepath.Dir(app.ConfigPath), "api_log"))
	if st := GetStatus(); st.Active {
		log.Info().Str("until", st.Until).Msg("[apilog] API request logging is ON (restored from its saved setting)")
	} else {
		log.Info().Msg("[apilog] API request logging is OFF — an admin can turn it on when debugging")
	}
}

// Start uses directory d (created if missing) for the log files and the saved
// on/off setting, and loads that setting. Safe to call again with another
// directory (tests); the writer goroutine starts once.
func Start(d string) {
	if err := os.MkdirAll(d, 0755); err != nil {
		log.Error().Err(err).Msg("[apilog] cannot create log dir — API request logging is unavailable")
		return
	}
	started.Do(func() { // channels exist before logging is switched on
		queue = make(chan Entry, queueSize)
		flushReq = make(chan chan struct{})
		go writer()
	})
	dir.Store(d)
	loadConfig()
	cleanup(time.Now())
}

// ── on/off setting ──────────────────────────────────────────────────

// Config is the saved setting.
type Config struct {
	Enabled bool   `json:"enabled"`
	Until   string `json:"until,omitempty"` // RFC3339: switches itself off at this time
}

// Status is Config plus whether logging is effectively on right now.
type Status struct {
	Enabled bool   `json:"enabled"` // saved switch
	Until   string `json:"until"`   // "" = no auto-off
	Active  bool   `json:"active"`  // enabled and not yet expired
}

var cfgPtr atomic.Pointer[Config]

func currentConfig() Config {
	if c := cfgPtr.Load(); c != nil {
		return *c
	}
	return Config{}
}

func activeAt(c Config, now time.Time) bool {
	if !c.Enabled {
		return false
	}
	if c.Until == "" {
		return true
	}
	t, err := time.Parse(time.RFC3339, c.Until)
	return err != nil || now.Before(t)
}

// active reports whether requests are being logged right now.
func active() bool { return activeAt(currentConfig(), time.Now()) }

func configPath() string { return filepath.Join(logDir(), "config.json") }

func loadConfig() {
	c := Config{}
	if data, err := os.ReadFile(configPath()); err == nil {
		_ = json.Unmarshal(data, &c)
	}
	cfgPtr.Store(&c)
}

// GetStatus returns the saved setting and whether it is currently in effect.
func GetStatus() Status {
	c := currentConfig()
	return Status{Enabled: c.Enabled, Until: c.Until, Active: activeAt(c, time.Now())}
}

// SetEnabled switches logging on or off. When turning on, forMinutes > 0 makes
// it switch itself off after that long (so debugging logging is not left on).
func SetEnabled(enabled bool, forMinutes int) (Status, error) {
	if logDir() == "" {
		return Status{}, errors.New("API request logging is unavailable (log directory could not be created)")
	}
	if forMinutes < 0 || forMinutes > 7*24*60 {
		return Status{}, errors.New("minutes must be between 0 and 10080")
	}
	c := Config{Enabled: enabled}
	if enabled && forMinutes > 0 {
		c.Until = time.Now().In(vnLocation).Add(time.Duration(forMinutes) * time.Minute).Format(time.RFC3339)
	}
	data, _ := json.MarshalIndent(c, "", "  ")
	tmp := configPath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return Status{}, err
	}
	if err := os.Rename(tmp, configPath()); err != nil {
		return Status{}, err
	}
	cfgPtr.Store(&c)
	log.Info().Bool("enabled", enabled).Str("until", c.Until).Msg("[apilog] API request logging setting changed")
	return GetStatus(), nil
}

func logDir() string {
	d, _ := dir.Load().(string)
	return d
}

func dayFile(d string, t time.Time) string {
	return filepath.Join(d, t.In(vnLocation).Format("2006-01-02")+".jsonl")
}

// ── background writer ───────────────────────────────────────────────

func writer() {
	var batch []Entry
	tick := time.NewTicker(time.Second)
	clean := time.NewTicker(6 * time.Hour)
	defer tick.Stop()
	defer clean.Stop()
	flush := func() {
		if len(batch) > 0 {
			writeBatch(batch)
			batch = batch[:0]
		}
		if n := dropped.Swap(0); n > 0 {
			log.Warn().Int64("dropped", n).Msg("[apilog] log queue was full — entries dropped")
		}
	}
	for {
		select {
		case e := <-queue:
			batch = append(batch, e)
			if len(batch) >= 512 {
				flush()
			}
		case <-tick.C:
			flush()
		case <-clean.C:
			cleanup(time.Now())
		case done := <-flushReq:
			for { // drain what is already queued
				select {
				case e := <-queue:
					batch = append(batch, e)
					continue
				default:
				}
				break
			}
			flush()
			close(done)
		}
	}
}

func writeBatch(batch []Entry) {
	d := logDir()
	if d == "" {
		return
	}
	byFile := map[string]*bytes.Buffer{}
	for _, e := range batch {
		t, err := time.Parse(time.RFC3339, e.Time)
		if err != nil {
			t = time.Now()
		}
		name := dayFile(d, t)
		buf := byFile[name]
		if buf == nil {
			buf = &bytes.Buffer{}
			byFile[name] = buf
		}
		line, err := json.Marshal(e)
		if err != nil {
			continue
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	for name, buf := range byFile {
		f, err := os.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		if err != nil {
			log.Error().Err(err).Str("file", name).Msg("[apilog] cannot open log file")
			continue
		}
		if _, err := f.Write(buf.Bytes()); err != nil {
			log.Error().Err(err).Str("file", name).Msg("[apilog] cannot write log file")
		}
		_ = f.Close()
	}
}

// Flush writes everything queued so far to disk (tests, shutdown).
func Flush() {
	if flushReq == nil {
		return
	}
	done := make(chan struct{})
	flushReq <- done
	<-done
}

// cleanup deletes day files older than RetentionDays.
func cleanup(now time.Time) {
	d := logDir()
	entries, err := os.ReadDir(d)
	if err != nil {
		return
	}
	cutoff := now.In(vnLocation).AddDate(0, 0, -RetentionDays).Format("2006-01-02")
	for _, e := range entries {
		if !e.IsDir() && fileRe.MatchString(e.Name()) && strings.TrimSuffix(e.Name(), ".jsonl") < cutoff {
			_ = os.Remove(filepath.Join(d, e.Name()))
		}
	}
}

func record(e Entry) {
	select {
	case queue <- e:
	default:
		dropped.Add(1)
	}
}

// ── middleware ──────────────────────────────────────────────────────

type ctxKey struct{}

// Recorder lets code further down the handler chain say who the caller was.
type Recorder struct {
	mu        sync.Mutex
	user, act string
	reason    string
	skip      bool
	hijacked  bool
}

func fromContext(ctx context.Context) *Recorder {
	r, _ := ctx.Value(ctxKey{}).(*Recorder)
	return r
}

// SetUser records the authenticated username of the request in ctx.
func SetUser(ctx context.Context, user string) {
	if r := fromContext(ctx); r != nil {
		r.mu.Lock()
		r.user = user
		r.mu.Unlock()
	}
}

// SetReason records why the request was refused (shown in the log).
func SetReason(ctx context.Context, reason string) {
	if r := fromContext(ctx); r != nil {
		r.mu.Lock()
		r.reason = reason
		r.mu.Unlock()
	}
}

// SetActor records a non-user caller, e.g. the name of the API-key integration.
func SetActor(ctx context.Context, actor string) {
	if r := fromContext(ctx); r != nil {
		r.mu.Lock()
		r.act = actor
		r.mu.Unlock()
	}
}

// Skip drops the request in ctx from the log (internal loopback traffic).
func Skip(ctx context.Context) {
	if r := fromContext(ctx); r != nil {
		r.mu.Lock()
		r.skip = true
		r.mu.Unlock()
	}
}

// recWriter captures the status and size of a response while keeping the
// optional interfaces streaming/WebSocket handlers rely on.
type recWriter struct {
	http.ResponseWriter
	rec    *Recorder
	status int
	bytes  int64
}

func (w *recWriter) WriteHeader(code int) {
	if w.status == 0 && (code >= 200 || code == http.StatusSwitchingProtocols) {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *recWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

func (w *recWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		if w.status == 0 {
			w.status = http.StatusOK
		}
		f.Flush()
	}
}

func (w *recWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("apilog: underlying ResponseWriter is not a Hijacker")
	}
	conn, rw, err := h.Hijack()
	if err == nil {
		w.rec.mu.Lock()
		w.rec.hijacked = true
		w.rec.mu.Unlock()
	}
	return conn, rw, err
}

// Unwrap lets http.ResponseController reach the real writer.
func (w *recWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func shouldLog(r *http.Request) bool {
	if !active() {
		return false
	}
	p := r.URL.Path
	if p != "/api" && !strings.HasPrefix(p, "/api/") {
		return false
	}
	if r.Method == http.MethodOptions || r.Method == http.MethodHead || skipPaths[p] {
		return false
	}
	return true
}

// Middleware logs every API request passing through next.
func Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !shouldLog(r) {
			next.ServeHTTP(w, r)
			return
		}
		rec := &Recorder{}
		rw := &recWriter{ResponseWriter: w, rec: rec}
		start := time.Now()
		r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, rec))
		finished := false
		defer func() {
			rec.mu.Lock()
			skip, user, actor, reason, hijacked := rec.skip, rec.user, rec.act, rec.reason, rec.hijacked
			rec.mu.Unlock()
			if skip {
				return
			}
			status := rw.status
			switch {
			case hijacked && status == 0:
				status = http.StatusSwitchingProtocols
			case !finished && status == 0: // the handler panicked before answering
				status = http.StatusInternalServerError
			case status == 0:
				status = http.StatusOK
			}
			record(Entry{
				Time: start.In(vnLocation).Format(time.RFC3339), Method: r.Method, Path: r.URL.Path,
				Query: redactQuery(r.URL.Query()), Status: status, DurationMs: time.Since(start).Milliseconds(),
				Bytes: rw.bytes, IP: remoteIP(r), User: user, Actor: actor, Reason: reason, Auth: authKind(r), UA: trunc(r.UserAgent(), 160),
			})
		}()
		next.ServeHTTP(rw, r)
		finished = true
	})
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// remoteIP is the caller's address: the proxy-supplied X-Forwarded-For when
// present (https-proxy rebuilds it from the real connection), else the peer.
func remoteIP(r *http.Request) string {
	if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
		if i := strings.IndexByte(fwd, ','); i > 0 {
			return strings.TrimSpace(fwd[:i])
		}
		return strings.TrimSpace(fwd)
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// authKind says HOW the caller authenticated — never the credential itself.
func authKind(r *http.Request) string {
	switch {
	case strings.HasPrefix(r.Header.Get("Authorization"), "Bearer "):
		return "bearer"
	case r.Header.Get("X-API-Key") != "":
		return "api_key"
	}
	if _, err := r.Cookie("go2rtc_token"); err == nil {
		return "cookie"
	}
	if r.URL.Query().Get("token") != "" {
		return "query_token"
	}
	return "none"
}

var sensitiveParams = map[string]bool{
	"token": true, "access_token": true, "apikey": true, "api_key": true, "key": true, "password": true,
	"pass": true, "pwd": true, "secret": true, "authorization": true, "signature": true, "sig": true,
}

// redactQuery re-encodes the query (keys sorted) with secret-looking values
// shown as *** — written literally, not percent-encoded, so it reads plainly.
func redactQuery(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		for _, v := range q[k] {
			if sensitiveParams[strings.ToLower(k)] {
				v = "***"
			} else {
				v = url.QueryEscape(v)
			}
			parts = append(parts, url.QueryEscape(k)+"="+v)
		}
	}
	return trunc(strings.Join(parts, "&"), 400)
}

// ── query ───────────────────────────────────────────────────────────

// Filter narrows Query.
type Filter struct {
	From, To string // YYYY-MM-DD (Vietnam); empty = today
	Method   string // "" = all; GET/POST/PUT/PATCH/DELETE; "WRITE" = anything but GET
	Status   string // "" = all; 2xx 3xx 4xx 5xx; "error" = 4xx+5xx
	Q        string // substring over path, query, user, actor, ip, user-agent
	Limit    int    // newest entries returned (default 1000, max 10000)
}

// Result is Query's answer: the newest Limit matches plus the total matched.
type Result struct {
	Entries   []Entry `json:"entries"` // newest first
	Total     int     `json:"total"`
	Limit     int     `json:"limit"`
	Truncated bool    `json:"truncated"`
}

func (f Filter) match(e Entry, q string) bool {
	switch f.Method {
	case "":
	case "WRITE":
		if e.Method == http.MethodGet {
			return false
		}
	default:
		if e.Method != f.Method {
			return false
		}
	}
	switch f.Status {
	case "":
	case "error":
		if e.Status < 400 {
			return false
		}
	default:
		if len(f.Status) != 3 || f.Status[1:] != "xx" || e.Status/100 != int(f.Status[0]-'0') {
			return false
		}
	}
	if q == "" {
		return true
	}
	hay := strings.ToLower(e.Path + " " + e.Query + " " + e.User + " " + e.Actor + " " + e.Reason + " " + e.IP + " " + e.UA + " " + e.Method)
	return strings.Contains(hay, q)
}

// Query reads the log files of [From, To] and returns the newest matches.
func Query(f Filter) (*Result, error) {
	d := logDir()
	if d == "" {
		return nil, errors.New("API request logging is not enabled")
	}
	today := time.Now().In(vnLocation).Format("2006-01-02")
	if f.From == "" {
		f.From = today
	}
	if f.To == "" {
		f.To = f.From
	}
	from, err := time.ParseInLocation("2006-01-02", f.From, vnLocation)
	if err != nil {
		return nil, fmt.Errorf("invalid from date %q (use YYYY-MM-DD)", f.From)
	}
	to, err := time.ParseInLocation("2006-01-02", f.To, vnLocation)
	if err != nil {
		return nil, fmt.Errorf("invalid to date %q (use YYYY-MM-DD)", f.To)
	}
	if to.Before(from) {
		return nil, errors.New("to must not be before from")
	}
	if to.Sub(from) > time.Duration(MaxRangeDays-1)*24*time.Hour {
		return nil, fmt.Errorf("the range may span at most %d days", MaxRangeDays)
	}
	if f.Limit <= 0 {
		f.Limit = 1000
	}
	if f.Limit > 10000 {
		f.Limit = 10000
	}
	Flush() // include what is still buffered
	q := strings.ToLower(strings.TrimSpace(f.Q))

	res := &Result{Entries: []Entry{}, Limit: f.Limit}
	for day := to; !day.Before(from); day = day.AddDate(0, 0, -1) { // newest day first
		matches, err := readDay(filepath.Join(d, day.Format("2006-01-02")+".jsonl"), f, q)
		if err != nil {
			return nil, err
		}
		res.Total += len(matches)
		for i := len(matches) - 1; i >= 0 && len(res.Entries) < f.Limit; i-- {
			res.Entries = append(res.Entries, matches[i])
		}
	}
	res.Truncated = res.Total > len(res.Entries)
	sort.SliceStable(res.Entries, func(i, j int) bool { return res.Entries[i].Time > res.Entries[j].Time })
	return res, nil
}

func readDay(path string, f Filter, q string) ([]Entry, error) {
	fh, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer fh.Close()
	var out []Entry
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 64<<10), maxLine)
	for sc.Scan() {
		var e Entry
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue // a torn last line must not hide the rest
		}
		if f.match(e, q) {
			out = append(out, e)
		}
	}
	return out, sc.Err()
}
