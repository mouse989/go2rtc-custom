package incidents

import (
	"io"
	"sort"
	"time"

	"github.com/xuri/excelize/v2"
)

// WriteExcel writes list as an .xlsx matching the legacy column layout
// (STT, Thời gian, Thể loại, Nội dung, Đơn vị, Ghi chú, Vị trí, Khung giờ),
// oldest first — same order/shape staff are used to reading in the original
// spreadsheet, so an export can be handed off or re-imported unchanged.
func WriteExcel(w io.Writer, list []*Incident) error {
	sorted := make([]*Incident, len(list))
	copy(sorted, list)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Time.Before(sorted[j].Time) })

	f := excelize.NewFile()
	defer f.Close()

	const sheet = "Sự cố"
	f.SetSheetName("Sheet1", sheet)

	// Columns 12-16 (state / end / duration / who ended it) are appended AFTER the legacy layout so the
	// file still imports unchanged. Their headers deliberately avoid the words the importer matches
	// columns by ("thời gian", "nội dung", "vị trí" …) — "Kết thúc lúc" and "Người kết thúc" are
	// read back on import so an export → import round trip keeps the durations.
	headers := []string{"STT", "Thời gian", "Thể loại", "Mức độ", "Nội dung sự việc, tình trạng xử lý", "Đơn vị", "Ghi Chú", "Vị trí", "Khung giờ", "Lat", "Lng",
		"Trạng thái", "Kết thúc lúc", "Kéo dài (phút)", "Kéo dài", "Người kết thúc"}
	for i, h := range headers {
		cell, _ := excelize.CoordinatesToCellName(i+1, 1)
		_ = f.SetCellValue(sheet, cell, h)
	}
	boldStyle, _ := f.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true}})
	lastHeaderCell, _ := excelize.CoordinatesToCellName(len(headers), 1)
	_ = f.SetCellStyle(sheet, "A1", lastHeaderCell, boldStyle)

	dateStyle, _ := f.NewStyle(&excelize.Style{CustomNumFmt: strPtr("yyyy-mm-dd hh:mm")})

	for i, in := range sorted {
		row := i + 2
		set := func(col int, v any) {
			cell, _ := excelize.CoordinatesToCellName(col, row)
			_ = f.SetCellValue(sheet, cell, v)
		}
		set(1, i+1)
		// Excel has no timezone concept — it stores/displays whatever
		// wall-clock time.Time carries. Convert explicitly to Vietnam time
		// here rather than relying on in.Time already being VN-zoned, so
		// export is correct even for older records saved before storage was
		// unified (see validate() and RecomputeAllTimeSlots).
		set(2, in.Time.In(vnLocation))
		set(3, in.Category)
		if in.Severity != 0 {
			set(4, in.Severity)
		}
		set(5, in.Content)
		set(6, in.Unit)
		set(7, in.Note)
		set(8, in.Location)
		set(9, in.TimeSlot)
		if in.Lat != 0 || in.Lng != 0 {
			set(10, in.Lat)
			set(11, in.Lng)
		}

		timeCell, _ := excelize.CoordinatesToCellName(2, row)
		_ = f.SetCellStyle(sheet, timeCell, timeCell, dateStyle)

		switch in.Status() {
		case StatusOpen:
			set(12, "Đang diễn ra")
			// elapsed so far, so an unresolved incident still shows how long it has lasted
			if in.OpenMin != nil {
				set(14, *in.OpenMin)
				set(15, FormatDuration(*in.OpenMin)+" (đến nay)")
			}
		case StatusEndedUnknown:
			set(12, "Đã kết thúc (không rõ giờ)")
			set(16, in.EndedBy)
		default:
			set(12, "Đã kết thúc")
			set(13, in.EndTime.In(vnLocation))
			endCell, _ := excelize.CoordinatesToCellName(13, row)
			_ = f.SetCellStyle(sheet, endCell, endCell, dateStyle)
			if in.DurationMin != nil {
				set(14, *in.DurationMin)
				set(15, FormatDuration(*in.DurationMin))
			}
			set(16, in.EndedBy)
		}
	}

	for i, width := range []float64{6, 16, 12, 10, 60, 22, 20, 20, 16, 12, 12, 24, 16, 14, 20, 16} {
		col, _ := excelize.ColumnNumberToName(i + 1)
		_ = f.SetColWidth(sheet, col, col, width)
	}
	_ = f.SetPanes(sheet, &excelize.Panes{Freeze: true, Split: false, XSplit: 0, YSplit: 1, TopLeftCell: "A2", ActivePane: "bottomLeft"})

	writeDurationSheet(f, sorted)

	if idx, err := f.GetSheetIndex(sheet); err == nil {
		f.SetActiveSheet(idx)
	}
	return f.Write(w)
}

func strPtr(s string) *string { return &s }

// writeDurationSheet adds "Thời gian kéo dài theo điểm": one row per location with how many incidents
// happened there and how long they lasted. Only incidents whose end was recorded feed the averages
// (open and "end never recorded" ones are counted in their own columns). The headers avoid the words
// the importer looks for, so this sheet is skipped on import.
func writeDurationSheet(f *excelize.File, list []*Incident) {
	const sheet = "Kéo dài theo điểm"
	if _, err := f.NewSheet(sheet); err != nil {
		return
	}
	headers := []string{"STT", "Điểm / tuyến", "Số sự cố", "Đã kết thúc (có giờ)", "Đang diễn ra", "Kết thúc không rõ giờ",
		"Tổng kéo dài (phút)", "TB (phút)", "Trung vị (phút)", "Dài nhất (phút)", "TB", "Dài nhất", "Lần gần nhất"}
	for i, h := range headers {
		cell, _ := excelize.CoordinatesToCellName(i+1, 1)
		_ = f.SetCellValue(sheet, cell, h)
	}
	bold, _ := f.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true}})
	last, _ := excelize.CoordinatesToCellName(len(headers), 1)
	_ = f.SetCellStyle(sheet, "A1", last, bold)
	for i, st := range ComputeDurationStats(list).ByLocation {
		row := i + 2
		set := func(col int, v any) {
			cell, _ := excelize.CoordinatesToCellName(col, row)
			_ = f.SetCellValue(sheet, cell, v)
		}
		set(1, i+1)
		set(2, st.Label)
		set(3, st.Count)
		set(4, st.Ended)
		set(5, st.Open)
		set(6, st.Unknown)
		if st.Ended > 0 {
			set(7, st.TotalMin)
			set(8, st.AvgMin)
			set(9, st.MedianMin)
			set(10, st.MaxMin)
			set(11, FormatDuration(st.AvgMin))
			set(12, FormatDuration(st.MaxMin))
		}
		if t, err := time.Parse(time.RFC3339, st.LastTime); err == nil {
			set(13, t.In(vnLocation).Format("2006-01-02 15:04"))
		}
	}
	for i, width := range []float64{6, 44, 10, 18, 14, 20, 18, 12, 14, 16, 16, 16, 18} {
		col, _ := excelize.ColumnNumberToName(i + 1)
		_ = f.SetColWidth(sheet, col, col, width)
	}
	_ = f.SetPanes(sheet, &excelize.Panes{Freeze: true, YSplit: 1, TopLeftCell: "A2", ActivePane: "bottomLeft"})
}
