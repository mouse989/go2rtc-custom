package traffic

// gis_stats_export.go — "Xuất Excel" for the Thống kê page's zone table.
// The file is recomputed server-side from the same filters the page sent
// (so it always matches the table), with the table's own columns and sort
// order; numbers are written as real numbers so Excel can sort/sum them.

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/xuri/excelize/v2"
)

type statsExportRow struct {
	cells []any
	sort  map[string]float64 // the page's sort keys → value
	name  string
}

var losSortOrder = map[string]float64{"A": 0, "B": 1, "C": 2, "D": 3, "E": 4, "F": 5}

func losSortValue(label string) float64 {
	if v, ok := losSortOrder[label]; ok {
		return v
	}
	return -1
}

// exportTime renders a stored RFC3339 time as Vietnam wall-clock time, or ""
// when there is none.
func exportTime(rfc3339 string) any {
	if rfc3339 == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, rfc3339)
	if err != nil {
		return ""
	}
	return t.In(vnLocation)
}

// handleThongKeExport  GET /api/thong-ke/export
//
//	?source=routing|flow&layerId=&from=&to=&minTti=&sortKey=&sortDir=asc|desc
func handleThongKeExport(w http.ResponseWriter, r *http.Request) {
	if !thongKeGet(w, r) {
		return
	}
	from, to, err := parseHistoryRangeParams(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	layerID := q.Get("layerId")
	if layerID == "" {
		http.Error(w, "layerId is required", http.StatusBadRequest)
		return
	}
	minTTI, _ := strconv.ParseFloat(q.Get("minTti"), 64)
	routing := q.Get("source") != "flow"

	f, err := buildStatsExport(routing, layerID, from, to, minTTI, q.Get("sortKey"), q.Get("sortDir") != "asc")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="thong_ke_%s_%s.xlsx"`, map[bool]string{true: "routing", false: "flow"}[routing], time.Now().In(vnLocation).Format("20060102_1504")))
	if err := f.Write(w); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// buildStatsExport computes the zone table for the given filters and lays it
// out as a workbook — the table's columns, in the table's sort order.
func buildStatsExport(routing bool, layerID string, from, to time.Time, minTTI float64, sortKey string, desc bool) (*excelize.File, error) {
	var layerName string
	var headers []string
	var rows []statsExportRow
	if routing {
		rep, err := computeGisRoutingStats(layerID, from, to, minTTI)
		if err != nil {
			return nil, err
		}
		layerName = rep.LayerName
		headers = []string{"Tên khu vực", "Số tuyến", "TTI khu vực", "Mức LOS", "Phút đi TB", "Phút thông thoáng", "Số lần ùn", "Lần cuối ùn"}
		for _, a := range rep.Areas {
			row := statsExportRow{name: a.Label, sort: map[string]float64{
				"routeCount": float64(a.RouteCount), "tti": a.TTI, "losLabel": losSortValue(a.LOSLabel),
				"avgDurationSec": a.AvgDurationSec, "congestedCount": float64(a.CongestedCount),
			}}
			if a.RouteCount == 0 || a.CycleCount == 0 {
				row.cells = []any{a.Label, a.RouteCount, "", "", "", "", "", ""}
			} else {
				row.cells = []any{a.Label, a.RouteCount, a.TTI, a.LOSLabel, round2(a.AvgDurationSec / 60), round2(a.AvgBaseSec / 60), a.CongestedCount, exportTime(a.LastSeenAt)}
			}
			rows = append(rows, row)
		}
	} else {
		rep, err := computeGisStats(layerID, from, to, minTTI)
		if err != nil {
			return nil, err
		}
		layerName = rep.LayerName
		headers = []string{"Tên khu vực", "Số lần ùn (theo khu vực)", "Số lần xuất hiện (theo link)", "JF trung bình", "TTI trung bình", "Mức LOS", "Lần cuối phát hiện"}
		for _, a := range rep.Areas {
			row := statsExportRow{name: a.Label, sort: map[string]float64{
				"zoneCongestedCount": float64(a.ZoneCongestedCount), "congestedCount": float64(a.CongestedCount),
				"avgJamFactor": a.AvgJamFactor, "avgTti": a.AvgTTI, "losLabel": losSortValue(a.LOSLabel),
			}}
			if a.ScanCount == 0 {
				row.cells = []any{a.Label, 0, 0, "", "", "", ""}
			} else {
				row.cells = []any{a.Label, a.ZoneCongestedCount, a.CongestedCount, a.AvgJamFactor, a.AvgTTI, a.LOSLabel, exportTime(a.LastSeenAt)}
			}
			rows = append(rows, row)
		}
	}

	if key := sortKey; key != "" {
		sort.SliceStable(rows, func(i, j int) bool {
			a, b := rows[i].sort[key], rows[j].sort[key]
			if desc {
				return a > b
			}
			return a < b
		})
	}

	f := excelize.NewFile()
	const sheet = "Thống kê"
	f.SetSheetName("Sheet1", sheet)

	source := "Routing"
	if !routing {
		source = "Flow"
	}
	loc := vnLocation
	title := fmt.Sprintf("Thống kê TTI theo khu vực — Nguồn: %s — Lớp GIS: %s — Từ %s đến %s",
		source, layerName, from.In(loc).Format("02/01/2006"), to.In(loc).Format("02/01/2006"))
	_ = f.SetCellValue(sheet, "A1", title)
	if minTTI > 0 {
		_ = f.SetCellValue(sheet, "A2", fmt.Sprintf("Mức ùn tối thiểu: TTI ≥ %.2f", minTTI))
	}
	boldStyle, _ := f.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true}})
	headStyle, _ := f.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true}, Fill: excelize.Fill{Type: "pattern", Color: []string{"#E5E7EB"}, Pattern: 1}})
	timeFmt := "dd/mm/yyyy hh:mm:ss"
	timeStyle, _ := f.NewStyle(&excelize.Style{CustomNumFmt: &timeFmt})
	_ = f.SetCellStyle(sheet, "A1", "A1", boldStyle)

	const headerRow = 4
	for i, h := range headers {
		cell, _ := excelize.CoordinatesToCellName(i+1, headerRow)
		_ = f.SetCellValue(sheet, cell, h)
	}
	lastHead, _ := excelize.CoordinatesToCellName(len(headers), headerRow)
	_ = f.SetCellStyle(sheet, fmt.Sprintf("A%d", headerRow), lastHead, headStyle)
	for i, row := range rows {
		for c, v := range row.cells {
			cell, _ := excelize.CoordinatesToCellName(c+1, headerRow+1+i)
			_ = f.SetCellValue(sheet, cell, v)
			if _, isTime := v.(time.Time); isTime {
				_ = f.SetCellStyle(sheet, cell, cell, timeStyle)
			}
		}
	}
	widths := []float64{52, 14, 14, 12, 12, 12, 12, 20}
	if !routing {
		widths = []float64{52, 22, 24, 14, 14, 10, 20}
	}
	for i, wd := range widths {
		col, _ := excelize.ColumnNumberToName(i + 1)
		_ = f.SetColWidth(sheet, col, col, wd)
	}
	_ = f.SetPanes(sheet, &excelize.Panes{Freeze: true, YSplit: headerRow, TopLeftCell: fmt.Sprintf("A%d", headerRow+1), ActivePane: "bottomLeft"})

	return f, nil
}
