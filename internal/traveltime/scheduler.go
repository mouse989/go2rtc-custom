package traveltime

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/AlexxIT/go2rtc/internal/auth"
)

var (
	schedMu   sync.Mutex
	schedStop chan struct{}

	schedState struct {
		mu          sync.RWMutex
		running     bool
		lastRun     time.Time
		nextRun     time.Time
		lastStatus  string
		successRuns int
		errorCount  int
		// lastError: the first route error of the most recent cycle that had any ("<route>: vietmap API 403: …"),
		// cleared by a cycle without errors — so the admin page can say WHY collection fails instead of
		// only counting failures (the details used to be in the server log only).
		lastError   string
		lastErrorAt time.Time
	}
)

// defaultCollectConcurrency: see Config.Concurrency's doc comment.
const defaultCollectConcurrency = 5

// runWithConcurrency calls fn(i) for every i in [0, n), running at most
// concurrency of them at once, and returns only once all have finished.
// Each call gets its own i — callers write results into a pre-sized
// slice/array indexed by i (never appending from inside fn) so concurrent
// calls never touch the same memory.
func runWithConcurrency(n, concurrency int, fn func(i int)) {
	if n == 0 {
		return
	}
	if concurrency <= 0 || concurrency > n {
		concurrency = n
	}
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			fn(i)
		}(i)
	}
	wg.Wait()
}

func isRunning() bool {
	schedMu.Lock()
	defer schedMu.Unlock()
	return schedStop != nil
}

func startScheduler() {
	schedMu.Lock()
	defer schedMu.Unlock()
	if schedStop != nil {
		return
	}
	ch := make(chan struct{})
	schedStop = ch
	go runScheduler(ch)
	log.Info().Msg("[traveltime] scheduler started")
}

func stopScheduler() {
	schedMu.Lock()
	ch := schedStop
	schedStop = nil
	schedMu.Unlock()
	if ch != nil {
		close(ch)
		schedState.mu.Lock()
		schedState.running = false
		schedState.mu.Unlock()
		log.Info().Msg("[traveltime] scheduler stopped")
	}
}

func runScheduler(stop chan struct{}) {
	schedState.mu.Lock()
	schedState.running = true
	schedState.mu.Unlock()

	safeRun := func() {
		defer func() {
			if r := recover(); r != nil {
				log.Error().Interface("panic", r).Msg("[traveltime] runOnce panic recovered")
			}
		}()
		runOnce()
	}

	safeRun()

	for {
		cfgMu.RLock()
		interval := cfg.IntervalMin
		cfgMu.RUnlock()
		if interval <= 0 {
			interval = 15
		}
		dur := time.Duration(interval) * time.Minute
		// Align runs to wall-clock boundaries (10:00, 10:10, 10:20 … for a
		// 10-minute interval) instead of "interval after the previous run
		// finished". The old way drifted later every cycle by however long a
		// run took, so measurements slid across the dashboard's time slots —
		// leaving periodic empty cells and double-counted ones once the slot
		// size matched the interval.
		next := nextAligned(time.Now(), dur)
		schedState.mu.Lock()
		schedState.nextRun = next
		schedState.mu.Unlock()

		select {
		case <-stop:
			return
		case <-time.After(time.Until(next)):
			safeRun()
		}
	}
}

// RunNow fires a single collection cycle in a goroutine.
func RunNow() {
	go runOnce()
}

func runOnce() {
	apiKey := strings.TrimSpace(auth.GetSettings().VietmapAPIKey)
	if apiKey == "" {
		setStatus("⚠️ Chưa cấu hình VietMap API Key trong Settings")
		return
	}

	routes := listRoutes()
	if len(routes) == 0 {
		setStatus("⚠️ Chưa có tuyến đường nào")
		return
	}

	log.Info().Int("routes", len(routes)).Msg("[traveltime] collecting")
	setStatus("⏳ Đang thu thập...")
	runStart := time.Now()
	timestamp := time.Now().UTC().Format(time.RFC3339Nano)

	client := &http.Client{Timeout: 15 * time.Second}
	ctx := context.Background()

	cfgMu.RLock()
	concurrency := cfg.Concurrency
	cfgMu.RUnlock()
	if concurrency <= 0 {
		concurrency = defaultCollectConcurrency
	}

	// One slot per route, written only by that route's own goroutine
	// (indices never collide) — collected into entries/errors below in
	// original route order once every goroutine has finished, same
	// ordering a sequential loop would have produced. Routes used to be
	// fetched one at a time; with enough of them, total run time could eat
	// into (or exceed) the configured interval — see the warning at the
	// bottom of this function.
	var errMu sync.Mutex
	firstErr := ""
	results := make([]*LogEntry, len(routes))
	failed := make([]bool, len(routes))
	runWithConcurrency(len(routes), concurrency, func(i int) {
		r := routes[i]
		stats, legs, err := getRouteStats(ctx, client, apiKey, r)
		if err != nil {
			failed[i] = true
			errMu.Lock()
			if firstErr == "" {
				firstErr = errorText(r.Name, err)
			}
			errMu.Unlock()
			log.Error().Err(err).Str("route", r.Name).Msg("[traveltime] collect failed")
			return
		}
		// Per-leg capture (www/flowcapture.html's "tuyến TTI đang theo dõi"
		// layer) — a separate store from the aggregate log below, so a
		// failure here never drops the route's own TTI entry.
		if serr := recordRouteSegments(r.ID, r.Name, runStart, legs); serr != nil {
			log.Warn().Err(serr).Str("route", r.Name).Msg("[traveltime] segment capture save failed")
		}
		wp := r.Waypoints
		if wp == "" {
			wp = "None"
		}
		results[i] = &LogEntry{
			Timestamp:   timestamp,
			RouteID:     r.ID,
			RouteName:   r.Name,
			Origin:      r.Origin,
			Destination: r.Destination,
			Waypoints:   wp,
			LengthM:     stats.LengthM,
			DurationSec: stats.DurationSec,
			BaseSec:     stats.BaseSec,
			DelaySec:    stats.DelaySec,
			TTI:         stats.TTI,
		}
		log.Info().Str("route", r.Name).Float64("tti", stats.TTI).Msg("[traveltime] collected")
	})

	var entries []LogEntry
	errors := 0
	for i, e := range results {
		if failed[i] {
			errors++
			continue
		}
		if e != nil {
			entries = append(entries, *e)
		}
	}

	if len(entries) > 0 {
		if err := appendLogs(entries); err != nil {
			log.Error().Err(err).Msg("[traveltime] log write failed")
		}
		cfgMu.RLock()
		gsURL := cfg.GoogleScriptURL
		cfgMu.RUnlock()
		if gsURL != "" {
			go pushToGoogleSheet(gsURL, timestamp, entries)
		}
	}

	schedState.mu.Lock()
	schedState.lastRun = time.Now()
	if errors > 0 {
		schedState.errorCount += errors
		schedState.lastError, schedState.lastErrorAt = firstErr, time.Now()
	} else {
		schedState.lastError, schedState.lastErrorAt = "", time.Time{}
	}
	schedState.successRuns++
	n := schedState.successRuns
	schedState.mu.Unlock()

	elapsed := time.Since(runStart)
	msg := fmt.Sprintf("✅ %d/%d tuyến · lần #%d · %s", len(entries), len(routes), n, elapsed.Round(time.Millisecond))
	if errors > 0 {
		msg = fmt.Sprintf("⚠️ %d ok, %d lỗi · lần #%d · %s", len(entries), errors, n, elapsed.Round(time.Millisecond))
	}
	setStatus(msg)
	log.Info().Str("status", msg).Dur("elapsed", elapsed).Msg("[traveltime] done")

	// Routes are fetched one at a time (segment-by-segment for waypoints),
	// so a run's total time scales with route/waypoint count and upstream
	// latency. If it starts eating into the configured interval, cycles get
	// skipped (nextAligned just jumps to the next boundary) rather than
	// overlapping — flag it so a too-short interval for this route count
	// shows up somewhere instead of just quietly losing data points.
	cfgMu.RLock()
	interval := cfg.IntervalMin
	cfgMu.RUnlock()
	if interval > 0 && elapsed > time.Duration(interval)*time.Minute/2 {
		log.Warn().Dur("elapsed", elapsed).Int("intervalMin", interval).
			Msg("[traveltime] collection run took over half the configured interval — consider a longer interval or fewer routes/waypoints")
	}
}

func setStatus(msg string) {
	schedState.mu.Lock()
	schedState.lastStatus = msg
	schedState.mu.Unlock()
}

// errorText: "<route>: <error>", capped so a huge upstream body cannot bloat the status.
func errorText(route string, err error) string {
	msg := route + ": " + err.Error()
	if len(msg) > 400 {
		msg = msg[:400] + "…"
	}
	return msg
}

// SchedulerStatus is returned by the status API endpoint.
type SchedulerStatus struct {
	Running     bool   `json:"running"`
	IntervalMin int    `json:"intervalMin"`
	LastRun     string `json:"lastRun,omitempty"`
	NextRun     string `json:"nextRun,omitempty"`
	LastStatus  string `json:"lastStatus"`
	SuccessRuns int    `json:"successRuns"`
	ErrorCount  int    `json:"errorCount"`
	LastError   string `json:"lastError,omitempty"` // first route error of the latest failing cycle
	LastErrorAt string `json:"lastErrorAt,omitempty"`
}

func getSchedulerStatus() SchedulerStatus {
	schedState.mu.RLock()
	defer schedState.mu.RUnlock()

	cfgMu.RLock()
	interval := cfg.IntervalMin
	cfgMu.RUnlock()

	s := SchedulerStatus{
		Running:     schedState.running,
		IntervalMin: interval,
		LastStatus:  schedState.lastStatus,
		SuccessRuns: schedState.successRuns,
		ErrorCount:  schedState.errorCount,
		LastError:   schedState.lastError,
	}
	l := loc()
	if !schedState.lastRun.IsZero() {
		s.LastRun = schedState.lastRun.In(l).Format(time.RFC3339)
	}
	if !schedState.lastErrorAt.IsZero() {
		s.LastErrorAt = schedState.lastErrorAt.In(l).Format(time.RFC3339)
	}
	if !schedState.nextRun.IsZero() {
		s.NextRun = schedState.nextRun.In(l).Format(time.RFC3339)
	}
	return s
}

// nextAligned returns the next local-time boundary that is a multiple of dur
// since local midnight (strictly after now, at least 5s away so a run that
// just finished right before a boundary doesn't immediately fire again).
func nextAligned(now time.Time, dur time.Duration) time.Time {
	lt := now.In(loc())
	midnight := time.Date(lt.Year(), lt.Month(), lt.Day(), 0, 0, 0, 0, lt.Location())
	elapsed := lt.Sub(midnight)
	next := midnight.Add((elapsed/dur + 1) * dur)
	if next.Sub(lt) < 5*time.Second {
		next = next.Add(dur)
	}
	return next
}
