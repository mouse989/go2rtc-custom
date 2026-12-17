package jamtiles

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"
)

// tinfo is the collector's memory of one tile.
type tinfo struct {
	class      int
	age        int // X-Tile-Age at the last 200
	etag       string
	fetchedAt  time.Time
	l2, l4, l5 float64
}

// CycleView is the last cycle as shown in the admin page.
type CycleView struct {
	TS         string  `json:"ts"`
	DurationMs int64   `json:"durationMs"`
	Polled     int     `json:"polled"`
	Fresh      int     `json:"fresh"`
	Stale      int     `json:"stale"`
	Empty      int     `json:"empty"`
	Errors     int     `json:"errors"`
	JamKm      float64 `json:"jamKm"`
}

// Status is the collector state for the admin page.
type Status struct {
	Enabled       bool       `json:"enabled"`
	Running       bool       `json:"running"`
	Blocked       string     `json:"blocked,omitempty"` // why the collector switched itself off
	LastError     string     `json:"lastError,omitempty"`
	CyclesDone    int        `json:"cyclesDone"`
	LastCycle     *CycleView `json:"lastCycle,omitempty"`
	NextRun       string     `json:"nextRun,omitempty"`
	PlannedTiles  int        `json:"plannedTiles"`
	KnownFresh    int        `json:"knownFresh"`
	KnownStale    int        `json:"knownStale"`
	KnownEmpty    int        `json:"knownEmpty"`
	RequestsTotal int64      `json:"requestsSinceStart"`
	CurrentFile   string     `json:"currentFile,omitempty"`
	DataDir       string     `json:"dataDir"`
}

type collector struct {
	mu       sync.Mutex
	runMu    sync.Mutex // one cycle at a time
	states   map[Tile]*tinfo
	loaded   bool
	cycleNo  int
	planSig  string
	plan     []Tile
	st       Status
	bad      int // consecutive mostly-failed cycles (backoff)
	wake     chan struct{}
	started  sync.Once
	requests int64
}

// nowFn is time.Now; tests move it across period boundaries.
var nowFn = time.Now

var col = &collector{states: map[Tile]*tinfo{}, wake: make(chan struct{}, 1)}

func (c *collector) signal() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func wardSig(zoom int) string {
	wards := wardsProvider()
	verts := 0
	for _, w := range wards {
		for _, r := range w.Rings {
			verts += len(r)
		}
	}
	return fmt.Sprintf("%d|%d|%d", zoom, len(wards), verts)
}

func (c *collector) currentPlan(zoom int) []Tile {
	sig := wardSig(zoom)
	c.mu.Lock()
	if c.planSig == sig && c.plan != nil {
		p := c.plan
		c.mu.Unlock()
		return p
	}
	c.mu.Unlock()
	tiles, _ := plannedTiles(zoom)
	c.mu.Lock()
	c.plan, c.planSig = tiles, sig
	c.mu.Unlock()
	return tiles
}

func bucket(t Tile, n int) int { return int((uint32(t.X)*73856093 ^ uint32(t.Y)*19349663) % uint32(n)) }

func ensureSegment(cfg Config, ts time.Time) (*segment, error) {
	curMu.Lock()
	defer curMu.Unlock()
	id, _, _ := periodOf(ts, cfg.Rotation)
	want := segName(cfg.Zoom, id)
	if curSeg != nil && curSeg.name == want {
		return curSeg, nil
	}
	if curSeg != nil {
		curSeg.close()
		curSeg = nil
	}
	s, err := openSegment(dataDir(), cfg.Zoom, cfg.Rotation, ts)
	if err != nil {
		return nil, err
	}
	curSeg = s
	return s, nil
}

func curSegName() string {
	curMu.Lock()
	defer curMu.Unlock()
	if curSeg == nil {
		return ""
	}
	return curSeg.name
}

func periodID(t time.Time, rotation string) string {
	id, _, _ := periodOf(t, rotation)
	return id
}

func closeCurrentSegment() {
	curMu.Lock()
	defer curMu.Unlock()
	if curSeg != nil {
		curSeg.close()
		curSeg = nil
	}
}

var errBusy = fmt.Errorf("đang có một vòng thu thập chạy")

// runCycle polls the due tiles once and stores the result.
func runCycle(parent context.Context) error {
	if !col.runMu.TryLock() {
		return errBusy
	}
	defer col.runMu.Unlock()
	cfg := getCfg()
	fail := func(msg string) error {
		col.mu.Lock()
		col.st.LastError = msg
		col.mu.Unlock()
		return fmt.Errorf("%s", msg)
	}
	if _, key := creds(); key == "" {
		return fail("chưa cấu hình VietMap Live Traffic API Key")
	}
	plan := col.currentPlan(cfg.Zoom)
	if len(plan) == 0 {
		return fail("chưa có ranh phường/xã (nhập KML ở trang Gợi ý tuyến TTI)")
	}
	col.mu.Lock()
	col.st.Running = true
	col.st.PlannedTiles = len(plan)
	if !col.loaded { // after a restart: remember which tiles were last live
		for t, cl := range loadLastStates(dataDir(), cfg.Zoom) {
			col.states[t] = &tinfo{class: cl}
		}
		col.loaded = true
	}
	// A new period file starts with NO earlier geometry to refer back to, so after a
	// rotation (or a restart) every fresh tile must be fetched in full once: forget
	// the ETags (a 304 would store a "same as before" row pointing into the old file).
	if curSegName() != segName(cfg.Zoom, periodID(nowFn(), cfg.Rotation)) {
		for _, in := range col.states {
			in.etag = ""
		}
	}
	cycleNo := col.cycleNo
	col.cycleNo++
	// Which tiles are due: unknown + live ones every cycle, the rest every N-th cycle.
	due := make([]Tile, 0, len(plan))
	etags := make([]string, 0, len(plan))
	for _, t := range plan {
		in := col.states[t]
		if in == nil || in.class == clsFresh || (cycleNo+bucket(t, cfg.StaleRecheckCycles))%cfg.StaleRecheckCycles == 0 {
			due = append(due, t)
			if in != nil {
				etags = append(etags, in.etag)
			} else {
				etags = append(etags, "")
			}
		}
	}
	col.mu.Unlock()
	defer func() { col.mu.Lock(); col.st.Running = false; col.mu.Unlock() }()

	start := nowFn()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	results := make([]fetched, len(due))
	var authBad int32
	var blockedMsg atomic.Value
	runWorkers(ctx, len(due), cfg.Concurrency, func(i int) {
		f := fetchTileETag(due[i], etags[i])
		results[i] = f
		atomic.AddInt64(&col.requests, 1)
		if f.AuthOrLimit && atomic.AddInt32(&authBad, 1) >= abortAfterBadCodes {
			blockedMsg.Store(fmt.Sprintf("VietMap trả HTTP %d nhiều lần (401 = khóa, 403 = IP chưa được cấp quyền, 429 = bị giới hạn tốc độ) — đã tự tắt thu thập", f.Status))
			cancel()
		}
	})

	now := nowFn()
	var obs []obsRow
	var states []stateRow
	cy := cycleRow{TS: start}
	freshMax := cfg.FreshMaxAgeSec
	col.mu.Lock()
	for i, t := range due {
		f := results[i]
		if f.Status == 0 && f.Err == "" { // never fetched (cycle cancelled)
			continue
		}
		cy.Polled++
		in := col.states[t]
		switch {
		case f.AuthOrLimit || f.Err != "" || (f.Status != 200 && f.Status != 304):
			cy.Errors++
		case f.NotModified:
			if in == nil {
				cy.Errors++
				continue
			}
			if in.class == clsFresh && in.etag != "" {
				age := in.age + int(now.Sub(in.fetchedAt).Seconds())
				if age <= freshMax {
					obs = append(obs, obsRow{X: t.X, Y: t.Y, Age: age, ETag: in.etag, L2: in.l2, L4: in.l4, L5: in.l5})
					cy.Fresh++
					cy.JamM += in.l2 + in.l4 + in.l5
				} else {
					in.class = clsStale
					states = append(states, stateRow{t.X, t.Y, clsStale, age})
					cy.Stale++
				}
			} else if in.class == clsStale {
				cy.Stale++
			} else if in.class == clsEmpty {
				cy.Empty++
			}
		default: // 200
			ex, err := extractBody(t, f.Body)
			if err != nil {
				cy.Errors++
				continue
			}
			class := clsFresh
			switch {
			case ex.Features == 0:
				class = clsEmpty
			case f.TileAgeSec > freshMax:
				class = clsStale
			}
			if in == nil {
				in = &tinfo{}
				col.states[t] = in
			}
			prev := in.class
			in.class, in.age, in.etag, in.fetchedAt = class, f.TileAgeSec, f.ETag, now
			in.l2, in.l4, in.l5 = ex.LenM[2], ex.LenM[4], ex.LenM[5]
			if prev != class {
				states = append(states, stateRow{t.X, t.Y, class, f.TileAgeSec})
			}
			switch class {
			case clsFresh:
				obs = append(obs, obsRow{X: t.X, Y: t.Y, Age: f.TileAgeSec, ETag: f.ETag, Chg: true, L2: in.l2, L4: in.l4, L5: in.l5, Geom: ex.Blob})
				cy.Fresh++
				cy.JamM += in.l2 + in.l4 + in.l5
			case clsStale:
				cy.Stale++
			case clsEmpty:
				cy.Empty++
			}
		}
	}
	col.mu.Unlock()
	cy.MS = nowFn().Sub(start).Milliseconds()

	var werr error
	if cy.Polled > 0 {
		var seg *segment
		if seg, werr = ensureSegment(cfg, start); werr == nil {
			werr = seg.writeCycle(cy, obs, states)
		}
	}

	col.mu.Lock()
	col.st.CyclesDone++
	col.st.LastCycle = &CycleView{TS: start.In(vn).Format(time.RFC3339), DurationMs: cy.MS, Polled: cy.Polled, Fresh: cy.Fresh,
		Stale: cy.Stale, Empty: cy.Empty, Errors: cy.Errors, JamKm: cy.JamM / 1000}
	col.st.LastError = ""
	if werr != nil {
		col.st.LastError = "ghi dữ liệu lỗi: " + werr.Error()
	}
	if cy.Polled >= 20 && cy.Errors*2 > cy.Polled {
		col.bad++
		col.st.LastError = fmt.Sprintf("hơn một nửa yêu cầu lỗi (%d/%d) — giãn chu kỳ", cy.Errors, cy.Polled)
	} else {
		col.bad = 0
	}
	var fresh, stale, empty int
	for _, in := range col.states {
		switch in.class {
		case clsFresh:
			fresh++
		case clsStale:
			stale++
		case clsEmpty:
			empty++
		}
	}
	col.st.KnownFresh, col.st.KnownStale, col.st.KnownEmpty = fresh, stale, empty
	col.mu.Unlock()

	if msg, _ := blockedMsg.Load().(string); msg != "" {
		c := getCfg()
		c.Enabled = false
		_ = setCfg(c)
		col.mu.Lock()
		col.st.Blocked, col.st.LastError = msg, msg
		col.mu.Unlock()
		log.Warn().Msg("[jamtiles] " + msg)
		return fmt.Errorf("%s", msg)
	}
	return werr
}

// schedulerLoop runs cycles while the collector is enabled.
func schedulerLoop() {
	for {
		cfg := getCfg()
		if !cfg.Enabled {
			col.mu.Lock()
			col.st.NextRun = ""
			col.mu.Unlock()
			select {
			case <-col.wake:
			case <-time.After(5 * time.Second):
			}
			continue
		}
		began := time.Now()
		if err := runCycle(context.Background()); err != nil && err != errBusy {
			log.Warn().Err(err).Msg("[jamtiles] cycle failed")
		}
		col.mu.Lock()
		mult := 1 << uint(minInt(col.bad, 3))
		col.mu.Unlock()
		wait := time.Duration(cfg.IntervalSec*mult)*time.Second - time.Since(began)
		if wait < 5*time.Second {
			wait = 5 * time.Second
		}
		col.mu.Lock()
		col.st.NextRun = time.Now().Add(wait).In(vn).Format(time.RFC3339)
		col.mu.Unlock()
		select {
		case <-col.wake:
		case <-time.After(wait):
		}
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func snapshotStatus() Status {
	cfg := getCfg()
	col.mu.Lock()
	s := col.st
	if s.LastCycle != nil {
		c := *s.LastCycle
		s.LastCycle = &c
	}
	s.RequestsTotal = atomic.LoadInt64(&col.requests)
	col.mu.Unlock()
	s.Enabled = cfg.Enabled
	s.DataDir = dataDir()
	curMu.Lock()
	if curSeg != nil {
		s.CurrentFile = curSeg.name + ".db"
	}
	curMu.Unlock()
	return s
}

// ── retention ──────────────────────────────────────────────────────────────

// periodEndOf returns when a segment's period ends, from its name.
func periodEndOf(name string) (time.Time, bool) {
	m := segNameRe.FindStringSubmatch(name)
	if m == nil {
		return time.Time{}, false
	}
	id := m[2]
	if len(id) == 7 && id[4] == '-' && id[5] != 'W' { // YYYY-MM
		y, _ := strconv.Atoi(id[:4])
		mo, _ := strconv.Atoi(id[5:])
		return time.Date(y, time.Month(mo), 1, 0, 0, 0, 0, vn).AddDate(0, 1, 0), true
	}
	y, _ := strconv.Atoi(id[:4])
	w, _ := strconv.Atoi(id[6:])
	// ISO week: Monday of week 1 is the Monday on or before Jan 4.
	jan4 := time.Date(y, 1, 4, 0, 0, 0, 0, vn)
	mon := jan4.AddDate(0, 0, -((int(jan4.Weekday()) + 6) % 7))
	return mon.AddDate(0, 0, 7*(w-1)+7), true
}

// sweepRetention deletes whole files whose period ended more than RetentionDays ago.
func sweepRetention(now time.Time) []string {
	cfg := getCfg()
	if cfg.RetentionDays <= 0 {
		return nil
	}
	curMu.Lock()
	active := ""
	if curSeg != nil {
		active = curSeg.name
	}
	curMu.Unlock()
	var deleted []string
	for _, n := range segmentNames(dataDir()) {
		end, ok := periodEndOf(n)
		if !ok || n == active || end.After(now.AddDate(0, 0, -cfg.RetentionDays)) {
			continue
		}
		if removeSegmentFiles(dataDir(), n) == nil {
			deleted = append(deleted, n)
		}
	}
	return deleted
}

func retentionLoop() {
	for {
		time.Sleep(6 * time.Hour)
		if d := sweepRetention(time.Now()); len(d) > 0 {
			log.Info().Strs("files", d).Msg("[jamtiles] retention removed old history files")
		}
	}
}

// ── module init ───────────────────────────────────────────────────────────

func startCollector() {
	col.started.Do(func() {
		loadConfig()
		go schedulerLoop()
		go retentionLoop()
	})
}
