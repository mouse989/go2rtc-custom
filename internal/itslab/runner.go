package itslab

// One test runs at a time. Everything a test saves passes through scrub().

import (
	"archive/zip"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AlexxIT/go2rtc/internal/its"
)

// Check is one verdict shown to the user.
type Check struct {
	Name   string `json:"name"`
	Status string `json:"status"` // ok | warn | fail | skip
	Detail string `json:"detail,omitempty"`
}

// Job is one run of a template.
type Job struct {
	ID       string            `json:"id"`
	Template string            `json:"template"`
	Title    string            `json:"title"`
	Params   map[string]string `json:"params,omitempty"`
	Status   string            `json:"status"` // running | done | error | cancelled
	Started  string            `json:"started"`
	Finished string            `json:"finished,omitempty"`
	Progress string            `json:"progress,omitempty"`
	Checks   []Check           `json:"checks"`
	Steps    []its.Step        `json:"steps"`
	Files    []string          `json:"files"`
}

// Run is what a template works with.
type Run struct {
	ctx    context.Context
	job    *Job
	dir    string
	cfg    Config
	maskIP bool

	omniaPass, vdsPass string

	omnia                *its.Omnia
	omniaErr             error
	calendar             *its.Calendar
	calErr               error
	vds                  *its.NeoVDS
	vdsErr               error
	layer                *its.Layer
	zones                []vdsZone
	detailDone, detailOK bool
	secretsFn            []func() []string
}

var (
	jobMu     sync.Mutex
	current   *Job
	cancelRun context.CancelFunc
)

const maxSteps = 600

func running() *Job {
	jobMu.Lock()
	defer jobMu.Unlock()
	if current != nil && current.Status == "running" {
		return current
	}
	return nil
}

func resultsDir() string { return filepath.Join(baseDir(), "itslab_results") }

func (r *Run) update(f func(j *Job)) {
	jobMu.Lock()
	defer jobMu.Unlock()
	f(r.job)
}

func (r *Run) step(s its.Step) {
	s.Path, s.Error = r.scrub(s.Path), r.scrub(s.Error)
	r.update(func(j *Job) {
		if len(j.Steps) < maxSteps {
			j.Steps = append(j.Steps, s)
		}
	})
}

// Check records a verdict.
func (r *Run) Check(name, status, format string, args ...any) {
	detail := r.scrub(fmt.Sprintf(format, args...))
	r.update(func(j *Job) { j.Checks = append(j.Checks, Check{name, status, detail}) })
}

// Result records ok/fail from an error.
func (r *Run) Result(name string, err error, okFormat string, args ...any) bool {
	if err != nil {
		r.Check(name, "fail", "%s", err.Error())
		return false
	}
	r.Check(name, "ok", okFormat, args...)
	return true
}

// Progress shows what is happening now.
func (r *Run) Progress(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	r.update(func(j *Job) { j.Progress = s })
}

var (
	reJWT = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}`)
	// field names (in JSON or HTML) whose value is a secret or personal data
	reSecretJSON = regexp.MustCompile(`(?i)("(?:[a-z_]*password|access_token|refresh_token|id_token|token|secret|cookie|email|fullname|username|given_name|family_name|preferred_username|phone|responsible|contractor|servicerequestnotes|client_secret)"\s*:\s*)"(?:[^"\\]|\\.)*"`)
	reViewState  = regexp.MustCompile(`(?i)((?:__VIEWSTATE|__EVENTVALIDATION|ASP\.NET_SessionId|\.ASPXAUTH)[^=\n]{0,40}(?:value)?=\s*["']?)[A-Za-z0-9+/=_%-]{8,}`)
	reIPv4       = regexp.MustCompile(`\b((?:10|172|192)\.\d{1,3})\.\d{1,3}\.\d{1,3}\b`)
)

func (r *Run) scrub(s string) string {
	if s == "" {
		return s
	}
	for _, fn := range r.secretsFn {
		for _, v := range fn() {
			s = strings.ReplaceAll(s, v, "***")
		}
	}
	for _, v := range []string{r.omniaPass, r.vdsPass} {
		if len(v) >= 4 {
			s = strings.ReplaceAll(s, v, "***")
		}
	}
	// Account names are personal data too (whole words only).
	for _, v := range []string{r.cfg.OmniaUser, r.cfg.VDSUser} {
		if len(v) >= 4 {
			s = regexp.MustCompile(`\b`+regexp.QuoteMeta(v)+`\b`).ReplaceAllString(s, "***")
		}
	}
	s = reJWT.ReplaceAllString(s, "***")
	s = reSecretJSON.ReplaceAllString(s, `$1"***"`)
	s = reViewState.ReplaceAllString(s, `$1***`)
	if r.maskIP {
		s = reIPv4.ReplaceAllString(s, "$1.x.x")
	}
	return s
}

func (r *Run) write(name string, data []byte) {
	name = strings.Map(func(c rune) rune {
		if c == '.' || c == '-' || c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			return c
		}
		return '_'
	}, name)
	if err := os.WriteFile(filepath.Join(r.dir, name), data, 0600); err != nil {
		r.Check("Lưu file "+name, "fail", "%v", err)
		return
	}
	r.update(func(j *Job) {
		if !slices.Contains(j.Files, name) {
			j.Files = append(j.Files, name)
		}
	})
}

// SaveText saves a scrubbed text sample (large ones are cut).
func (r *Run) SaveText(name, text string) {
	if len(text) > 400_000 {
		text = text[:400_000] + "\n…(đã cắt bớt)"
	}
	r.write(name, []byte(r.scrub(text)))
}

// SaveRaw saves a server reply as a sample: JSON is indented and long arrays are shortened.
func (r *Run) SaveRaw(name string, raw []byte) {
	var v any
	if json.Unmarshal(raw, &v) == nil {
		r.SaveJSON(name, sample(v, 0))
		return
	}
	r.SaveText(name, string(raw))
}

// SaveJSON saves a value.
func (r *Run) SaveJSON(name string, v any) {
	b, err := json.MarshalIndent(v, "", " ")
	if err == nil {
		r.SaveText(name, string(b))
	}
}

// sample keeps the first 5 elements of long arrays so replies stay readable.
func sample(v any, depth int) any {
	switch x := v.(type) {
	case []any:
		if depth > 0 && len(x) > 0 {
			switch x[0].(type) {
			case float64, string:
				return x[:min(len(x), 60)] // a time series: keep the whole hour
			}
		}
		out := []any{}
		for i, e := range x {
			if i == 5 {
				out = append(out, fmt.Sprintf("…(còn %d phần tử)", len(x)-5))
				break
			}
			out = append(out, sample(e, depth+1))
		}
		return out
	case map[string]any:
		for k, e := range x {
			x[k] = sample(e, depth+1)
		}
		return x
	}
	return v
}

// SaveCSV writes a CSV that opens correctly in Excel (UTF-8 BOM, no formula injection).
func (r *Run) SaveCSV(name string, header []string, rows [][]string) {
	var b strings.Builder
	b.WriteString("\uFEFF")
	w := csv.NewWriter(&b)
	_ = w.Write(header)
	for _, row := range rows {
		out := make([]string, len(row))
		for i, c := range row {
			c = r.scrub(c)
			if c != "" && strings.ContainsRune("=+-@\t\r", rune(c[0])) && !isNumber(c) {
				c = "'" + c
			}
			out[i] = c
		}
		_ = w.Write(out)
	}
	w.Flush()
	r.write(name, []byte(b.String()))
}

var reNumber = regexp.MustCompile(`^-?\d+(\.\d+)?$`)

func isNumber(s string) bool { return reNumber.MatchString(s) }

// ---- HTTP ----

type runInput struct {
	Template string            `json:"template"`
	Params   map[string]string `json:"params"`
	MaskIP   bool              `json:"maskIp"`
}

// POST starts a run.
func handleRun(w http.ResponseWriter, req *http.Request) {
	switch req.Method {
	case http.MethodPost:
	case http.MethodDelete: // stop the current run
		jobMu.Lock()
		if cancelRun != nil {
			cancelRun()
		}
		jobMu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var in runInput
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 1<<16)).Decode(&in); err != nil {
		http.Error(w, "dữ liệu không hợp lệ", http.StatusBadRequest)
		return
	}
	job, err := start(in)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, errBusy) {
			code = http.StatusConflict
		}
		http.Error(w, err.Error(), code)
		return
	}
	writeJSON(w, map[string]string{"id": job.ID})
}

var errBusy = errors.New("đang có phép thử khác chạy")

func start(in runInput) (*Job, error) {
	t := findTemplate(in.Template)
	if t == nil {
		return nil, errors.New("không có mẫu này")
	}
	params := map[string]string{}
	for _, p := range t.Params {
		v := strings.TrimSpace(in.Params[p.Name])
		if v == "" {
			v = p.Default
		}
		if len(v) > 400 {
			return nil, errors.New("tham số quá dài")
		}
		params[p.Name] = v
	}

	jobMu.Lock()
	defer jobMu.Unlock()
	if current != nil && current.Status == "running" {
		return nil, errBusy
	}
	now := time.Now()
	job := &Job{ID: now.Format("20060102-150405.000") + "_" + t.ID, Template: t.ID, Title: t.Title,
		Params: params, Status: "running", Started: now.Format(time.RFC3339), Checks: []Check{}, Steps: []its.Step{}, Files: []string{}}
	dir := filepath.Join(resultsDir(), job.ID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, errors.New("không tạo được thư mục kết quả: " + err.Error())
	}
	mu.Lock()
	r := &Run{job: job, dir: dir, cfg: cfg, maskIP: in.MaskIP, omniaPass: omniaPass, vdsPass: vdsPass}
	mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Minute)
	r.ctx = ctx
	current, cancelRun = job, cancel

	go func() {
		defer cancel()
		status := "done"
		func() {
			defer func() {
				if e := recover(); e != nil {
					status = "error"
					r.Check("Lỗi chương trình", "fail", "%v\n%s", e, debug.Stack())
				}
			}()
			t.run(r)
		}()
		if errors.Is(ctx.Err(), context.Canceled) {
			status = "cancelled"
		}
		r.update(func(j *Job) {
			j.Status, j.Finished, j.Progress = status, time.Now().Format(time.RFC3339), ""
		})
		jobMu.Lock()
		b, err := json.MarshalIndent(job, "", " ")
		jobMu.Unlock()
		if err == nil {
			_ = os.WriteFile(filepath.Join(dir, "ket_qua.json"), b, 0600)
		}
		prune(50)
	}()
	return job, nil
}

// GET /api/itslab/job[?id=] — live state of the current run, or a saved one.
func handleJob(w http.ResponseWriter, req *http.Request) {
	id := req.URL.Query().Get("id")
	jobMu.Lock()
	var b []byte
	if current != nil && (id == "" || id == current.ID) {
		b, _ = json.Marshal(current)
	}
	jobMu.Unlock()
	if b == nil && validID(id) {
		b, _ = os.ReadFile(filepath.Join(resultsDir(), id, "ket_qua.json"))
	}
	if b == nil {
		b = []byte("null")
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b)
}

var reID = regexp.MustCompile(`^\d{8}-\d{6}\.\d{3}_[a-z0-9_]+$`)
var reFile = regexp.MustCompile(`^[A-Za-z0-9_\-][A-Za-z0-9_.\-]*$`)

func validID(id string) bool { return reID.MatchString(id) }

func runIDs() []string {
	entries, err := os.ReadDir(resultsDir())
	if err != nil {
		return nil
	}
	var ids []string
	for _, e := range entries {
		if e.IsDir() && validID(e.Name()) {
			ids = append(ids, e.Name())
		}
	}
	slices.Sort(ids)
	slices.Reverse(ids)
	return ids
}

func prune(keep int) {
	if ids := runIDs(); len(ids) > keep {
		for _, id := range ids[keep:] {
			_ = os.RemoveAll(filepath.Join(resultsDir(), id))
		}
	}
}

// GET lists saved runs; DELETE removes them all.
func handleResults(w http.ResponseWriter, req *http.Request) {
	switch req.Method {
	case http.MethodGet:
		type row struct {
			ID     string `json:"id"`
			Title  string `json:"title"`
			Status string `json:"status"`
			OK     int    `json:"ok"`
			Warn   int    `json:"warn"`
			Fail   int    `json:"fail"`
		}
		out := []row{}
		for _, id := range runIDs() {
			v := row{ID: id}
			var j Job
			if b, err := os.ReadFile(filepath.Join(resultsDir(), id, "ket_qua.json")); err == nil && json.Unmarshal(b, &j) == nil {
				v.Title, v.Status = j.Title, j.Status
				for _, c := range j.Checks {
					switch c.Status {
					case "ok":
						v.OK++
					case "warn":
						v.Warn++
					case "fail":
						v.Fail++
					}
				}
			}
			out = append(out, v)
		}
		writeJSON(w, out)
	case http.MethodDelete:
		if running() != nil {
			http.Error(w, "đang có phép thử chạy", http.StatusConflict)
			return
		}
		for _, id := range runIDs() {
			_ = os.RemoveAll(filepath.Join(resultsDir(), id))
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// GET /api/itslab/file?id=&name= — view one saved file as text.
func handleFile(w http.ResponseWriter, req *http.Request) {
	id, name := req.URL.Query().Get("id"), req.URL.Query().Get("name")
	if !validID(id) || !reFile.MatchString(name) {
		http.Error(w, "không hợp lệ", http.StatusBadRequest)
		return
	}
	b, err := os.ReadFile(filepath.Join(resultsDir(), id, name))
	if err != nil {
		http.Error(w, "không thấy file", http.StatusNotFound)
		return
	}
	// Saved replies can contain HTML from other servers: always plain text.
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(b)
}

// GET /api/itslab/download?id=a&id=b (none = every run) — one zip to send back.
func handleDownload(w http.ResponseWriter, req *http.Request) {
	ids := req.URL.Query()["id"]
	if len(ids) == 0 {
		ids = runIDs()
	}
	for _, id := range ids {
		if !validID(id) {
			http.Error(w, "không hợp lệ", http.StatusBadRequest)
			return
		}
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="itslab_`+time.Now().Format("20060102-1504")+`.zip"`)
	z := zip.NewWriter(w)
	defer z.Close()
	for _, id := range ids {
		entries, err := os.ReadDir(filepath.Join(resultsDir(), id))
		if err != nil {
			continue
		}
		for _, e := range entries {
			f, err := os.Open(filepath.Join(resultsDir(), id, e.Name()))
			if err != nil {
				continue
			}
			h := &zip.FileHeader{Name: id + "/" + e.Name(), Method: zip.Deflate, Modified: time.Now()}
			if info, err := f.Stat(); err == nil {
				h.Modified = info.ModTime()
			}
			if dst, err := z.CreateHeader(h); err == nil {
				_, _ = io.Copy(dst, f)
			}
			_ = f.Close()
		}
	}
}
