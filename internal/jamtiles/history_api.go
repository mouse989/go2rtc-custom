package jamtiles

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AlexxIT/go2rtc/internal/auth"
	"github.com/AlexxIT/go2rtc/internal/gis"
	"github.com/xuri/excelize/v2"
)

func requireViewer(w http.ResponseWriter, r *http.Request) (*auth.User, bool) {
	u, ok := auth.UserFromContext(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil, false
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return nil, false
	}
	return u, true
}

// parseTime accepts RFC3339 or a unix-seconds number.
func parseTime(v string) (time.Time, error) {
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		return time.Unix(n, 0), nil
	}
	return time.Parse(time.RFC3339, v)
}

// GET /api/jamhist/overview → days that have data.
func handleHistOverview(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireViewer(w, r); !ok {
		return
	}
	days, zoom, err := listDays()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if days == nil {
		days = []DayInfo{}
	}
	writeJSON(w, map[string]any{"zoom": zoom, "days": days})
}

// GET /api/jamhist/cycles?date=YYYY-MM-DD → the day's cycles (for the slider/chart).
func handleHistCycles(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireViewer(w, r); !ok {
		return
	}
	day, err := time.ParseInLocation("2006-01-02", r.URL.Query().Get("date"), vn)
	if err != nil {
		http.Error(w, "date phải có dạng YYYY-MM-DD", http.StatusBadRequest)
		return
	}
	segs, _, err := openSegments(day, day.AddDate(0, 0, 1), 0)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer closeSegs(segs)
	cycles, err := listCycles(segs, day.Unix(), day.AddDate(0, 0, 1).Unix()-1)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if cycles == nil {
		cycles = []CycleRec{}
	}
	writeJSON(w, map[string]any{"date": r.URL.Query().Get("date"), "cycles": cycles})
}

// GET /api/jamhist/frame?ts=<unix|RFC3339>&coverage=1
func handleHistFrame(w http.ResponseWriter, r *http.Request) {
	if _, ok := requireViewer(w, r); !ok {
		return
	}
	ts, err := parseTime(r.URL.Query().Get("ts"))
	if err != nil {
		http.Error(w, "ts không hợp lệ (unix hoặc RFC3339)", http.StatusBadRequest)
		return
	}
	fr, err := frameAt(ts, r.URL.Query().Get("coverage") == "1")
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	writeJSON(w, fr)
}

// ── GIS statistics ─────────────────────────────────────────────────────

var (
	statCacheMu sync.Mutex
	statCache   = map[string]statCacheEntry{}
)

type statCacheEntry struct {
	rep *StatsReport
	at  time.Time
}

func statParamsFromRequest(w http.ResponseWriter, r *http.Request, u *auth.User) (StatParams, bool) {
	q := r.URL.Query()
	var p StatParams
	p.LayerID = q.Get("layerId")
	if p.LayerID == "" {
		http.Error(w, "layerId is required", http.StatusBadRequest)
		return p, false
	}
	if !gis.UserCanSeeLayer(u, p.LayerID) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return p, false
	}
	var err error
	if p.From, err = parseTime(q.Get("from")); err != nil {
		http.Error(w, "from không hợp lệ", http.StatusBadRequest)
		return p, false
	}
	if p.To, err = parseTime(q.Get("to")); err != nil {
		http.Error(w, "to không hợp lệ", http.StatusBadRequest)
		return p, false
	}
	p.MinState, _ = strconv.Atoi(q.Get("minState"))
	p.MinLenM, _ = strconv.ParseFloat(q.Get("minLenM"), 64)
	p.LenMode = q.Get("lenMode")
	p.MinDurMin, _ = strconv.ParseFloat(q.Get("minDurMin"), 64)
	if p.MinDurMin < 0 || p.MinDurMin > 24*60 {
		p.MinDurMin = 0
	}
	p.Zoom, _ = strconv.Atoi(q.Get("zoom"))
	p.OnlyFeat = q.Get("featureId")
	return p, true
}

func cachedStats(p StatParams) (*StatsReport, error) {
	key := fmt.Sprintf("%s|%d|%d|%d|%.0f|%.0f|%d|%s|%s", p.LayerID, p.From.Unix(), p.To.Unix(), p.MinState, p.MinLenM, p.MinDurMin, p.Zoom, p.OnlyFeat, p.LenMode)
	statCacheMu.Lock()
	if e, ok := statCache[key]; ok && time.Since(e.at) < time.Minute {
		statCacheMu.Unlock()
		return e.rep, nil
	}
	statCacheMu.Unlock()
	rep, err := computeGisStats(p)
	if err != nil {
		return nil, err
	}
	statCacheMu.Lock()
	if len(statCache) > 32 {
		statCache = map[string]statCacheEntry{}
	}
	statCache[key] = statCacheEntry{rep, time.Now()}
	statCacheMu.Unlock()
	return rep, nil
}

// GET /api/jamhist/gis-stats?layerId=&from=&to=&minState=2|4|5&minLenM=&featureId=
// (featureId → that feature only, with its time-of-day and per-day timeline).
func handleHistGisStats(w http.ResponseWriter, r *http.Request) {
	u, ok := requireViewer(w, r)
	if !ok {
		return
	}
	p, ok := statParamsFromRequest(w, r, u)
	if !ok {
		return
	}
	rep, err := cachedStats(p)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, rep)
}

var stateNames = map[int]string{0: "—", 2: "Đông xe (vàng)", 4: "Ùn tắc (đỏ)", 5: "Ùn tắc nghiêm trọng (đỏ sẫm)"}

// GET /api/jamhist/gis-stats/export — same parameters, as an .xlsx.
func handleHistGisExport(w http.ResponseWriter, r *http.Request) {
	u, ok := requireViewer(w, r)
	if !ok {
		return
	}
	p, ok := statParamsFromRequest(w, r, u)
	if !ok {
		return
	}
	p.OnlyFeat = ""
	rep, err := cachedStats(p)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f := excelize.NewFile()
	defer f.Close()
	sheet := "Thống kê"
	f.SetSheetName("Sheet1", sheet)
	header := []string{"Tên", "Loại", "Số tile", "Tổng vòng thu thập", "Vòng có dữ liệu tươi", "% có dữ liệu", "Vòng ùn", "Tỷ lệ ùn (trên vòng có dữ liệu)", "Số đợt ùn", "Đợt dài nhất (phút)", "Tổng thời gian ùn (phút)",
		"Dài ùn TB (m)", "Dài ùn lớn nhất (m)", "Mức nặng nhất", "Vòng nặng nhất = vàng", "Vòng nặng nhất = đỏ", "Vòng nặng nhất = đỏ sẫm", "Lần ùn gần nhất"}
	for i, h := range header {
		c, _ := excelize.CoordinatesToCellName(i+1, 1)
		_ = f.SetCellValue(sheet, c, h)
	}
	feats := append([]FeatureStat(nil), rep.Features...)
	sort.SliceStable(feats, func(i, j int) bool { return feats[i].Rate > feats[j].Rate })
	for i, ft := range feats {
		pctCov := 0.0
		if ft.Cycles > 0 {
			pctCov = float64(ft.Covered) / float64(ft.Cycles)
		}
		var last any = ""
		if t, err := time.Parse(time.RFC3339, ft.LastJam); err == nil {
			last = t
		}
		row := []any{ft.Label, ft.Kind, ft.Tiles, ft.Cycles, ft.Covered, pctCov, ft.Jammed, ft.Rate, ft.Episodes, ft.LongestMin, ft.TotalMin, ft.AvgLenM, ft.MaxLenM,
			stateNames[ft.WorstState], ft.Worst2, ft.Worst4, ft.Worst5, last}
		for c, v := range row {
			cell, _ := excelize.CoordinatesToCellName(c+1, i+2)
			_ = f.SetCellValue(sheet, cell, v)
		}
	}
	pct, _ := f.NewStyle(&excelize.Style{NumFmt: 10})
	_ = f.SetColStyle(sheet, "F", pct)
	_ = f.SetColStyle(sheet, "H", pct)
	dt, _ := f.NewStyle(&excelize.Style{CustomNumFmt: strPtr("dd/mm/yyyy hh:mm")})
	_ = f.SetColStyle(sheet, "R", dt)
	_ = f.SetColWidth(sheet, "A", "A", 34)
	_ = f.SetColWidth(sheet, "B", "R", 16)
	w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	w.Header().Set("Content-Disposition", `attachment; filename="live-traffic-gis-`+strings.ReplaceAll(rep.LayerName, `"`, "")+`.xlsx"`)
	_ = f.Write(w)
}

func strPtr(s string) *string { return &s }

func initHistory() {
	http.HandleFunc("/api/jamhist/overview", handleHistOverview)
	http.HandleFunc("/api/jamhist/cycles", handleHistCycles)
	http.HandleFunc("/api/jamhist/frame", handleHistFrame)
	http.HandleFunc("/api/jamhist/gis-stats", handleHistGisStats)
	http.HandleFunc("/api/jamhist/gis-stats/export", handleHistGisExport)
}
