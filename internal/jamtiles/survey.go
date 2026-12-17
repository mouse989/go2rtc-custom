package jamtiles

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AlexxIT/go2rtc/internal/app"
	"github.com/AlexxIT/go2rtc/internal/auth"
	"github.com/AlexxIT/go2rtc/internal/traffic"
)

const (
	maxConcurrency     = 32
	defaultConcurrency = 12
	maxSample          = 400
	abortAfterBadCodes = 3 // 401/403/429 seen this many times → stop at once
	maxSurveyRuns      = 10
)

// Summary is the survey result shown in the admin page and saved as summary.json.
type Summary struct {
	Mode        string             `json:"mode"`
	Zoom        int                `json:"zoom"`
	Tiles       int                `json:"tiles"` // planned
	Fetched     int                `json:"fetched"`
	StatusCount map[string]int     `json:"statusCount"`
	Errors      int                `json:"errors"`
	EmptyTiles  int                `json:"emptyTiles"` // HTTP 200 without a single feature
	LenKm       map[string]float64 `json:"lenKm"`      // by state, all tiles (clipped, no double counting)
	WireBytes   int64              `json:"wireBytes"`
	Decoded     int64              `json:"decodedBytes"`
	NonGreenGz  int64              `json:"nonGreenGzBytes"`
	WireP50     int                `json:"wireP50"`
	WireP95     int                `json:"wireP95"`
	NGP50       int                `json:"nonGreenGzP50"`
	NGP95       int                `json:"nonGreenGzP95"`
	ElapsedSec  float64            `json:"elapsedSec"`
	ReqPerSec   float64            `json:"reqPerSec"`
	Classes     []int              `json:"classesSeen"`
	Oneways     []int              `json:"onewaysSeen"`
	MaxTileAge  int                `json:"maxTileAgeSec"`
	// Freshness (X-Tile-Age): a tile whose content is hours/days old carries NO live
	// data — its green is "unknown", not "free-flowing", and any jam in it is frozen.
	Fresh   TileClass `json:"fresh"` // age 1..freshMaxAgeSec
	Stale   TileClass `json:"stale"` // age > staleMinAgeSec
	NoAge   TileClass `json:"noAge"` // non-empty tile without an age header
	AgeP50F int       `json:"freshAgeP50Sec"`
	// Projection: what a 5-minute (288/day) non-green-only history would cost,
	// assuming the NonGreen bytes per tile measured here (plus ~16 B/tile of row overhead).
	Projection *Projection `json:"projection,omitempty"`
	// Compare mode only.
	Compare      []ZoomCompare `json:"compare,omitempty"`
	AllFresh     *AllFresh     `json:"allFresh,omitempty"`
	SkippedEmpty int           `json:"skippedEmptySamples,omitempty"`
}

// TileClass counts the non-empty tiles of one freshness class.
type TileClass struct {
	Tiles      int                `json:"tiles"`
	WithJam    int                `json:"withJam"` // tiles holding any state 2/4/5 line
	LenKm      map[string]float64 `json:"lenKm"`
	NonGreenGz int64              `json:"nonGreenGzBytes"`
}

const (
	freshMaxAgeSec = 600  // content at most 10 minutes old = live
	staleMinAgeSec = 1800 // older than 30 minutes = not live
)

type Projection struct {
	RequestsPerDay5Min int64   `json:"requestsPerDay5min"`
	GBPerDay5Min       float64 `json:"gbPerDay5min"`
	GB90Days           float64 `json:"gb90days"`
	CycleSecondsNow    float64 `json:"cycleSecondsNow"` // wall time of THIS run for one full pass
	// Adaptive polling: fresh tiles every 5 min, everything else (empty / stale)
	// every 12th cycle (hourly) just to notice when it turns live.
	AdaptiveReqPerCycle int     `json:"adaptiveRequestsPerCycle"`
	AdaptiveReqPerDay   int64   `json:"adaptiveRequestsPerDay"`
	AdaptiveCycleSec    float64 `json:"adaptiveCycleSeconds"`
	// Storage counts ONLY fresh tiles' non-green lines (stale ones are discarded).
	FreshGBPerDay5Min float64 `json:"freshGbPerDay5min"`
}

// ZoomCompare: mean over the sampled footprints of the road length each zoom
// shows over the same ground.
type ZoomCompare struct {
	Zoom        int     `json:"zoom"`
	MeanTotalM  float64 `json:"meanTotalM"`
	MeanJamM    float64 `json:"meanNonGreenM"`
	MeanWire    float64 `json:"meanWireBytesPerFootprint"`
	PctOfDeepst float64 `json:"pctOfDeepestTotal"`
	// Freshness of the zoom's tile(s) over the sampled footprints (age header):
	FreshFootprints int     `json:"freshFootprints"`
	StaleFootprints int     `json:"staleFootprints"`
	MeanJamFreshM   float64 `json:"meanNonGreenFreshM"` // mean non-green length, only footprints fresh at this zoom
}

// AllFresh: footprints whose tiles are fresh at EVERY compared zoom — the only
// fair place to compare the zooms' jam states with each other.
type AllFresh struct {
	Footprints    int                `json:"footprints"`
	MeanNonGreenM map[string]float64 `json:"meanNonGreenM"` // by zoom
}

// JobView is the JSON shape of a survey job.
type JobView struct {
	ID          string  `json:"id"`
	Mode        string  `json:"mode"`
	Zoom        int     `json:"zoom"`
	Concurrency int     `json:"concurrency"`
	State       string  `json:"state"` // running | done | aborted | failed
	Total       int     `json:"total"`
	Done        int     `json:"done"`
	Err         string  `json:"error,omitempty"`
	Dir         string  `json:"dir"`
	Started     string  `json:"started"`
	Summary     Summary `json:"summary"`
}

// Job is the (single) running or last survey.
type Job struct {
	mu sync.Mutex
	JobView
	cancel context.CancelFunc
}

var (
	jobMu   sync.Mutex
	current *Job

	// wardsProvider is a var so tests can supply polygons.
	wardsProvider = traffic.WardPolygons
)

func surveyRoot() string {
	if app.ConfigPath != "" {
		return filepath.Join(filepath.Dir(app.ConfigPath), "jamtiles_survey")
	}
	return "jamtiles_survey"
}

func (j *Job) snapshot() JobView {
	j.mu.Lock()
	defer j.mu.Unlock()
	v := j.JobView
	// Summary maps/slices are only appended to under acc.mu — copy the maps so
	// the JSON encoder never races with a worker.
	v.Summary.StatusCount = copyMapInt(v.Summary.StatusCount)
	v.Summary.LenKm = copyMapF(v.Summary.LenKm)
	return v
}

func copyMapInt(m map[string]int) map[string]int {
	if m == nil {
		return nil
	}
	o := make(map[string]int, len(m))
	for k, v := range m {
		o[k] = v
	}
	return o
}

func copyMapF(m map[string]float64) map[string]float64 {
	if m == nil {
		return nil
	}
	o := make(map[string]float64, len(m))
	for k, v := range m {
		o[k] = v
	}
	return o
}

func pct(sorted []int, p float64) int {
	if len(sorted) == 0 {
		return 0
	}
	i := int(float64(len(sorted)-1) * p)
	return sorted[i]
}

// plannedTiles: the zoom-z tiles that intersect any imported ward.
func plannedTiles(z int) ([]Tile, int) {
	wards := wardsProvider()
	set := map[Tile]struct{}{}
	for _, w := range wards {
		for t := range CoverTiles(w.Rings, z) {
			set[t] = struct{}{}
		}
	}
	tiles := make([]Tile, 0, len(set))
	for t := range set {
		tiles = append(tiles, t)
	}
	sort.Slice(tiles, func(i, k int) bool {
		if tiles[i].Y != tiles[k].Y {
			return tiles[i].Y < tiles[k].Y
		}
		return tiles[i].X < tiles[k].X
	})
	return tiles, len(wards)
}

type accumulator struct {
	mu       *sync.Mutex // the job's own mutex: Summary is read by status polls
	sum      *Summary
	wires    []int
	ngs      []int
	classes  map[int]bool
	oneways  map[int]bool
	csvRows  [][]string
	badCodes int32
	freshAge []int
}

func newAcc(j *Job) *accumulator {
	j.mu.Lock()
	j.Summary.StatusCount = map[string]int{}
	j.Summary.LenKm = map[string]float64{}
	j.Summary.Fresh.LenKm, j.Summary.Stale.LenKm, j.Summary.NoAge.LenKm = map[string]float64{}, map[string]float64{}, map[string]float64{}
	j.mu.Unlock()
	return &accumulator{mu: &j.mu, sum: &j.Summary, classes: map[int]bool{}, oneways: map[int]bool{}}
}

func (a *accumulator) add(m Measure) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.sum
	s.Fetched++
	key := strconv.Itoa(m.Status)
	if m.Status == 0 {
		key = "error"
	}
	s.StatusCount[key]++
	if m.Err != "" {
		s.Errors++
	}
	if m.Status == http.StatusOK && m.Err == "" {
		if m.Features == 0 {
			s.EmptyTiles++
		}
		for st, l := range m.LenM {
			if l > 0 {
				s.LenKm[strconv.Itoa(st)] += l / 1000
			}
		}
		s.WireBytes += int64(m.WireBytes)
		s.Decoded += int64(m.DecodedBytes)
		s.NonGreenGz += int64(m.NonGreenGz)
		a.wires = append(a.wires, m.WireBytes)
		a.ngs = append(a.ngs, m.NonGreenGz)
		for c := range m.Classes {
			a.classes[c] = true
		}
		for c := range m.Oneways {
			a.oneways[c] = true
		}
		if m.TileAgeSec > s.MaxTileAge {
			s.MaxTileAge = m.TileAgeSec
		}
		if m.Features > 0 {
			var c *TileClass
			switch {
			case m.TileAgeSec <= 0:
				c = &s.NoAge
			case m.TileAgeSec <= freshMaxAgeSec:
				c = &s.Fresh
				a.freshAge = append(a.freshAge, m.TileAgeSec)
			case m.TileAgeSec >= staleMinAgeSec:
				c = &s.Stale
			}
			if c != nil {
				c.Tiles++
				if m.NonGreenGz > 0 {
					c.WithJam++
				}
				c.NonGreenGz += int64(m.NonGreenGz)
				for st, l := range m.LenM {
					if l > 0 {
						c.LenKm[strconv.Itoa(st)] += l / 1000
					}
				}
			}
		}
	}
	a.csvRows = append(a.csvRows, []string{
		fmt.Sprintf("%d/%d/%d", m.Tile.Z, m.Tile.X, m.Tile.Y), strconv.Itoa(m.Status), strconv.Itoa(m.WireBytes), strconv.Itoa(m.DecodedBytes),
		strconv.Itoa(m.Features), fmt.Sprintf("%.0f", m.LenM[1]), fmt.Sprintf("%.0f", m.LenM[2]), fmt.Sprintf("%.0f", m.LenM[4]), fmt.Sprintf("%.0f", m.LenM[5]),
		strconv.Itoa(m.NonGreenGz), strconv.Itoa(m.TileAgeSec), m.Err,
	})
}

func (a *accumulator) finish(elapsed time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.sum
	sort.Ints(a.wires)
	sort.Ints(a.ngs)
	s.WireP50, s.WireP95 = pct(a.wires, .5), pct(a.wires, .95)
	s.NGP50, s.NGP95 = pct(a.ngs, .5), pct(a.ngs, .95)
	sort.Ints(a.freshAge)
	s.AgeP50F = pct(a.freshAge, .5)
	for c := range a.classes {
		s.Classes = append(s.Classes, c)
	}
	for c := range a.oneways {
		s.Oneways = append(s.Oneways, c)
	}
	sort.Ints(s.Classes)
	sort.Ints(s.Oneways)
	s.ElapsedSec = elapsed.Seconds()
	if s.ElapsedSec > 0 {
		s.ReqPerSec = float64(s.Fetched) / s.ElapsedSec
	}
}

func (a *accumulator) trackAuthLimit(f fetched, abort func(string)) {
	if f.AuthOrLimit && atomic.AddInt32(&a.badCodes, 1) >= abortAfterBadCodes {
		abort(fmt.Sprintf("dừng: VietMap trả HTTP %d nhiều lần (401 = khóa, 403 = IP chưa được cấp quyền, 429 = bị giới hạn tốc độ)", f.Status))
	}
}

func runWorkers(ctx context.Context, n, conc int, do func(i int)) {
	idx := int32(-1)
	var wg sync.WaitGroup
	for w := 0; w < conc; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				i := int(atomic.AddInt32(&idx, 1))
				if i >= n {
					return
				}
				do(i)
			}
		}()
	}
	wg.Wait()
}

func startSurvey(mode string, zoom, conc, sample int, onlyNonEmpty bool) (*JobView, error) {
	jobMu.Lock()
	defer jobMu.Unlock()
	if current != nil {
		current.mu.Lock()
		running := current.State == "running"
		current.mu.Unlock()
		if running {
			return nil, fmt.Errorf("đang có một lần đo chạy — chờ xong hoặc bấm Dừng")
		}
	}
	if _, key := creds(); key == "" {
		return nil, fmt.Errorf("chưa cấu hình VietMap Live Traffic API Key")
	}
	if conc <= 0 {
		conc = defaultConcurrency
	}
	if conc > maxConcurrency {
		conc = maxConcurrency
	}
	ctx, cancel := context.WithCancel(context.Background())
	name := time.Now().Format("20060102-150405")
	dir := filepath.Join(surveyRoot(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		cancel()
		return nil, err
	}
	absDir, _ := filepath.Abs(dir)
	j := &Job{JobView: JobView{ID: name, Mode: mode, Zoom: zoom, Concurrency: conc, State: "running", Dir: absDir, Started: time.Now().Format(time.RFC3339)}, cancel: cancel}
	j.Summary.Mode, j.Summary.Zoom = mode, zoom
	current = j
	pruneRuns()
	switch mode {
	case "full":
		tiles, _ := plannedTiles(zoom)
		if len(tiles) == 0 {
			cancel()
			j.State, j.Err = "failed", "chưa có ranh phường/xã (nhập KML ở trang Gợi ý tuyến TTI)"
			v := j.snapshot()
			return &v, nil
		}
		j.Total, j.Summary.Tiles = len(tiles), len(tiles)
		go runFull(ctx, j, tiles)
	case "compare":
		tiles, _ := plannedTiles(zoom)
		if len(tiles) == 0 {
			cancel()
			j.State, j.Err = "failed", "chưa có ranh phường/xã (nhập KML ở trang Gợi ý tuyến TTI)"
			v := j.snapshot()
			return &v, nil
		}
		if sample <= 0 || sample > maxSample {
			sample = 100
		}
		if sample > len(tiles) {
			sample = len(tiles)
		}
		rand.Shuffle(len(tiles), func(a, b int) { tiles[a], tiles[b] = tiles[b], tiles[a] })
		j.Total, j.Summary.Tiles = sample, sample
		go runCompare(ctx, j, tiles, sample, onlyNonEmpty)
	default:
		cancel()
		return nil, fmt.Errorf("mode không hợp lệ")
	}
	v := j.snapshot()
	return &v, nil
}

func (j *Job) finish(acc *accumulator, started time.Time, extra func(*Summary)) {
	acc.finish(time.Since(started))
	j.mu.Lock()
	defer j.mu.Unlock()
	if extra != nil {
		extra(&j.Summary)
	}
	if j.State == "running" {
		j.State = "done"
	}
	b, _ := json.MarshalIndent(j.Summary, "", "  ")
	_ = os.WriteFile(filepath.Join(j.Dir, "summary.json"), b, 0o644)
}

func (j *Job) abort(msg string) {
	j.mu.Lock()
	if j.State == "running" {
		j.State, j.Err = "aborted", msg
	}
	c := j.cancel
	j.mu.Unlock()
	if c != nil {
		c()
	}
}

func writeCSV(path string, header []string, rows [][]string) {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	_ = w.Write(header)
	_ = w.WriteAll(rows)
	_ = os.WriteFile(path, buf.Bytes(), 0o644)
}

var csvHeader = []string{"tile", "status", "wire_bytes", "decoded_bytes", "features", "len_m_state1", "len_m_state2", "len_m_state4", "len_m_state5", "nongreen_gz_bytes", "tile_age_s", "error"}

func runFull(ctx context.Context, j *Job, tiles []Tile) {
	started := time.Now()
	acc := newAcc(j)
	runWorkers(ctx, len(tiles), j.Concurrency, func(i int) {
		f := fetchTile(tiles[i])
		acc.add(measureBody(tiles[i], f))
		acc.trackAuthLimit(f, j.abort)
		j.mu.Lock()
		j.Done++
		j.mu.Unlock()
	})
	sort.Slice(acc.csvRows, func(a, b int) bool { return acc.csvRows[a][0] < acc.csvRows[b][0] })
	writeCSV(filepath.Join(j.Dir, "tiles.csv"), csvHeader, acc.csvRows)
	j.finish(acc, started, func(s *Summary) {
		s.Projection = &Projection{
			RequestsPerDay5Min: int64(s.Tiles) * 288,
			GBPerDay5Min:       float64(s.NonGreenGz+int64(s.Fetched)*16) * 288 / 1e9,
			CycleSecondsNow:    s.ElapsedSec,
		}
		s.Projection.GB90Days = s.Projection.GBPerDay5Min * 90
		p := s.Projection
		notFresh := s.Tiles - s.Fresh.Tiles
		p.AdaptiveReqPerCycle = s.Fresh.Tiles + (notFresh+11)/12
		p.AdaptiveReqPerDay = int64(s.Fresh.Tiles)*288 + int64(notFresh)*24
		if s.Fetched > 0 {
			p.AdaptiveCycleSec = s.ElapsedSec * float64(p.AdaptiveReqPerCycle) / float64(s.Fetched)
		}
		p.FreshGBPerDay5Min = float64(s.Fresh.NonGreenGz+int64(s.Fresh.Tiles)*16) * 288 / 1e9
	})
}

func runCompare(ctx context.Context, j *Job, candidates []Tile, want int, onlyNonEmpty bool) {
	started := time.Now()
	acc := newAcc(j)
	var cacheMu sync.Mutex
	cache := map[Tile]fetched{}
	get := func(t Tile) fetched {
		cacheMu.Lock()
		f, ok := cache[t]
		cacheMu.Unlock()
		if ok {
			return f
		}
		f = fetchTile(t)
		acc.trackAuthLimit(f, j.abort)
		cacheMu.Lock()
		cache[t] = f
		cacheMu.Unlock()
		return f
	}
	zooms := []int{j.Zoom - 2, j.Zoom - 1, j.Zoom, j.Zoom + 1}
	isFresh := func(age int) bool { return age > 0 && age <= freshMaxAgeSec }
	var cmpMu sync.Mutex
	type zacc struct {
		total, jam, wire, jamFresh float64
		fresh, stale               int
	}
	za := map[int]*zacc{}
	for _, z := range zooms {
		za[z] = &zacc{}
	}
	var rows [][]string
	var allFresh int
	allFreshJam := map[int]float64{}
	var skippedEmpty int32
	var accepted int32
	maxTries := len(candidates)
	if onlyNonEmpty && maxTries > 8*want {
		maxTries = 8 * want
	}
	if !onlyNonEmpty {
		maxTries = want
	}
	runWorkers(ctx, maxTries, j.Concurrency, func(i int) {
		if int(atomic.LoadInt32(&accepted)) >= want {
			return
		}
		t := candidates[i]
		self := get(t)
		if onlyNonEmpty {
			if m := measureBody(t, self); m.Features == 0 {
				atomic.AddInt32(&skippedEmpty, 1)
				return
			}
		}
		if int(atomic.AddInt32(&accepted, 1)) > want {
			return
		}
		acc.add(measureBody(t, self)) // the target-zoom tile itself feeds the usual stats
		type zv struct {
			total, jam, wire float64
			age              int
		}
		per := map[int]zv{}
		for _, z := range zooms {
			var v zv
			switch {
			case z < j.Zoom:
				anc := t.Ancestor(j.Zoom - z)
				f := get(anc)
				v.total, v.jam = footprintLenM(anc, t, f)
				v.wire = float64(f.WireBytes) / float64(int(1)<<uint(2*(j.Zoom-z))) // an ancestor's bytes shared by 4^k footprints
				v.age = f.TileAgeSec
			case z == j.Zoom:
				v.total, v.jam = footprintLenM(t, t, self)
				v.wire, v.age = float64(self.WireBytes), self.TileAgeSec
			default:
				for _, c := range t.Children() {
					f := get(c)
					a, b := footprintLenM(c, c, f)
					v.total, v.jam, v.wire = v.total+a, v.jam+b, v.wire+float64(f.WireBytes)
					if f.TileAgeSec > v.age || f.TileAgeSec <= 0 && v.age == 0 {
						v.age = f.TileAgeSec
					}
				}
			}
			per[z] = v
		}
		cmpMu.Lock()
		everyFresh := true
		for _, z := range zooms {
			v, a := per[z], za[z]
			a.total += v.total
			a.jam += v.jam
			a.wire += v.wire
			if isFresh(v.age) {
				a.fresh++
				a.jamFresh += v.jam
			} else {
				everyFresh = false
				if v.age >= staleMinAgeSec {
					a.stale++
				}
			}
		}
		if everyFresh {
			allFresh++
			for _, z := range zooms {
				allFreshJam[z] += per[z].jam
			}
		}
		row := []string{fmt.Sprintf("%d/%d/%d", t.Z, t.X, t.Y)}
		for _, z := range zooms {
			row = append(row, fmt.Sprintf("%.0f", per[z].total), fmt.Sprintf("%.0f", per[z].jam), strconv.Itoa(per[z].age))
		}
		rows = append(rows, row)
		cmpMu.Unlock()
		j.mu.Lock()
		j.Done++
		j.mu.Unlock()
	})
	hdr := []string{"tile"}
	for _, z := range zooms {
		hdr = append(hdr, fmt.Sprintf("z%d_total_m", z), fmt.Sprintf("z%d_nongreen_m", z), fmt.Sprintf("z%d_age_s", z))
	}
	writeCSV(filepath.Join(j.Dir, "compare.csv"), hdr, rows)
	sort.Slice(acc.csvRows, func(a, b int) bool { return acc.csvRows[a][0] < acc.csvRows[b][0] })
	writeCSV(filepath.Join(j.Dir, "tiles.csv"), csvHeader, acc.csvRows)
	n := float64(len(rows))
	j.finish(acc, started, func(s *Summary) {
		s.SkippedEmpty = int(skippedEmpty)
		if n == 0 {
			return
		}
		deepest := za[zooms[len(zooms)-1]].total / n
		for _, z := range zooms {
			a := za[z]
			zc := ZoomCompare{Zoom: z, MeanTotalM: a.total / n, MeanJamM: a.jam / n, MeanWire: a.wire / n, FreshFootprints: a.fresh, StaleFootprints: a.stale}
			if a.fresh > 0 {
				zc.MeanJamFreshM = a.jamFresh / float64(a.fresh)
			}
			if deepest > 0 {
				zc.PctOfDeepst = 100 * zc.MeanTotalM / deepest
			}
			s.Compare = append(s.Compare, zc)
		}
		s.AllFresh = &AllFresh{Footprints: allFresh, MeanNonGreenM: map[string]float64{}}
		if allFresh > 0 {
			for _, z := range zooms {
				s.AllFresh.MeanNonGreenM[strconv.Itoa(z)] = allFreshJam[z] / float64(allFresh)
			}
		}
	})
}

func pruneRuns() {
	entries, err := os.ReadDir(surveyRoot())
	if err != nil {
		return
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for len(names) > maxSurveyRuns {
		_ = os.RemoveAll(filepath.Join(surveyRoot(), names[0]))
		names = names[1:]
	}
}

// ── HTTP ─────────────────────────────────────────────────────────────────

func requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	u, ok := auth.UserFromContext(r.Context())
	if !ok || u.Role != auth.RoleAdmin {
		http.Error(w, "admin only", http.StatusForbidden)
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

var (
	coverMu    sync.Mutex
	coverCache = map[string]any{}
)

// GET /api/jamtiles/cover?zooms=14,15,16,17 — how many tiles the imported
// ward outlines need at each zoom (no VietMap request is made).
func handleCover(w http.ResponseWriter, r *http.Request) {
	if !requireAdmin(w, r) {
		return
	}
	wards := wardsProvider()
	if len(wards) == 0 {
		http.Error(w, "chưa có ranh phường/xã — nhập KML ở trang Gợi ý tuyến TTI", http.StatusConflict)
		return
	}
	zooms := []int{14, 15, 16, 17}
	if v := r.URL.Query().Get("zooms"); v != "" {
		zooms = nil
		for _, p := range strings.Split(v, ",") {
			z, err := strconv.Atoi(strings.TrimSpace(p))
			if err != nil || z < 10 || z > 17 {
				http.Error(w, "zoom phải từ 10 đến 17", http.StatusBadRequest)
				return
			}
			zooms = append(zooms, z)
		}
	}
	type row struct {
		Zoom               int   `json:"zoom"`
		Tiles              int   `json:"tiles"`
		RequestsPerDay5Min int64 `json:"requestsPerDay5min"`
		RequestsPerDay2Min int64 `json:"requestsPerDay2min"`
	}
	out := struct {
		Wards int   `json:"wards"`
		Rows  []row `json:"rows"`
	}{Wards: len(wards)}
	for _, z := range zooms {
		ck := fmt.Sprintf("%d|%d", len(wards), z)
		coverMu.Lock()
		cached, ok := coverCache[ck]
		coverMu.Unlock()
		var n int
		if ok {
			n = cached.(int)
		} else {
			tiles, _ := plannedTiles(z)
			n = len(tiles)
			coverMu.Lock()
			coverCache[ck] = n
			coverMu.Unlock()
		}
		out.Rows = append(out.Rows, row{z, n, int64(n) * 288, int64(n) * 720})
	}
	writeJSON(w, out)
}

// /api/jamtiles/survey — POST start, GET status (?download=1: zip of the last
// run), DELETE abort.
func handleSurvey(w http.ResponseWriter, r *http.Request) {
	if !requireAdmin(w, r) {
		return
	}
	switch r.Method {
	case http.MethodPost:
		q := r.URL.Query()
		mode := q.Get("mode")
		zoom, _ := strconv.Atoi(q.Get("zoom"))
		if zoom == 0 {
			zoom = 16
		}
		lo, hi := 10, 17
		if mode == "compare" { // needs zoom-2 .. zoom+1 inside 10..17
			lo, hi = 12, 16
		}
		if zoom < lo || zoom > hi {
			http.Error(w, fmt.Sprintf("zoom phải từ %d đến %d", lo, hi), http.StatusBadRequest)
			return
		}
		conc, _ := strconv.Atoi(q.Get("concurrency"))
		sample, _ := strconv.Atoi(q.Get("sample"))
		if mode == "full" && q.Get("confirm") != "full" {
			http.Error(w, "quét toàn thành phố cần confirm=full", http.StatusBadRequest)
			return
		}
		j, err := startSurvey(mode, zoom, conc, sample, q.Get("nonempty") == "1")
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		writeJSON(w, j)
	case http.MethodDelete:
		jobMu.Lock()
		j := current
		jobMu.Unlock()
		if j != nil {
			j.abort("đã dừng theo yêu cầu")
		}
		w.WriteHeader(http.StatusNoContent)
	case http.MethodGet:
		jobMu.Lock()
		j := current
		jobMu.Unlock()
		if r.URL.Query().Get("download") == "1" {
			downloadLast(w)
			return
		}
		if j == nil {
			writeJSON(w, map[string]any{"state": "idle"})
			return
		}
		writeJSON(w, j.snapshot())
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func downloadLast(w http.ResponseWriter) {
	entries, err := os.ReadDir(surveyRoot())
	var names []string
	if err == nil {
		for _, e := range entries {
			if e.IsDir() {
				names = append(names, e.Name())
			}
		}
	}
	if len(names) == 0 {
		http.Error(w, "chưa có kết quả đo", http.StatusNotFound)
		return
	}
	sort.Strings(names)
	name := names[len(names)-1]
	dir := filepath.Join(surveyRoot(), name)
	files, _ := os.ReadDir(dir)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		if f.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			continue
		}
		fw, err := zw.Create(f.Name())
		if err == nil {
			_, _ = fw.Write(b)
		}
	}
	_ = zw.Close()
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="jamtiles-survey-%s.zip"`, name))
	_, _ = w.Write(buf.Bytes())
}

// Init registers the admin endpoints.
func Init() {
	http.HandleFunc("/api/jamtiles/cover", handleCover)
	http.HandleFunc("/api/jamtiles/survey", handleSurvey)
	http.HandleFunc("/api/jamtiles/config", handleConfig)
	http.HandleFunc("/api/jamtiles/status", handleStatus)
	http.HandleFunc("/api/jamtiles/collector", handleCollector)
	http.HandleFunc("/api/jamtiles/segments", handleSegments)
	http.HandleFunc("/api/jamtiles/segments/download", handleSegmentDownload)
	http.HandleFunc("/api/jamtiles/segments/upload", handleSegmentUpload)
	initHistory()
	startCollector() // loads jamtiles.json; the collector stays OFF unless an admin enabled it
}
