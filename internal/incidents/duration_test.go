package incidents

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/internal/auth"
	"github.com/xuri/excelize/v2"
)

func at(day, h, m int) time.Time { return time.Date(2026, 3, day, h, m, 0, 0, vnLocation) }
func ptr(t time.Time) *time.Time { return &t }

func TestStatusAndDuration(t *testing.T) {
	open := &Incident{Time: at(10, 8, 0)}
	ended := &Incident{Time: at(10, 8, 0), EndTime: ptr(at(10, 9, 25)), EndedBy: "an"}
	legacy := &Incident{Time: at(10, 8, 0), EndTime: ptr(at(10, 8, 0)), EndedBy: migratedEndedBy}
	backwards := &Incident{Time: at(10, 8, 0), EndTime: ptr(at(10, 7, 0)), EndedBy: "an"}

	if open.Status() != StatusOpen || ended.Status() != StatusEnded || legacy.Status() != StatusEndedUnknown || backwards.Status() != StatusEndedUnknown {
		t.Fatalf("statuses: %s %s %s %s", open.Status(), ended.Status(), legacy.Status(), backwards.Status())
	}
	if d, ok := ended.Duration(); !ok || d != 85*time.Minute {
		t.Errorf("ended duration = %v %v", d, ok)
	}
	for name, in := range map[string]*Incident{"open": open, "legacy backfill": legacy, "end before start": backwards} {
		if _, ok := in.Duration(); ok {
			t.Errorf("%s must have no duration (it would pull averages towards 0)", name)
		}
	}
	ended.decorate(time.Now())
	if ended.DurationMin == nil || *ended.DurationMin != 85 || ended.OpenMin != nil {
		t.Errorf("decorate(ended): %v %v", ended.DurationMin, ended.OpenMin)
	}
	open.decorate(at(10, 8, 40))
	if open.OpenMin == nil || *open.OpenMin != 40 || open.DurationMin != nil {
		t.Errorf("decorate(open): %v %v", open.DurationMin, open.OpenMin)
	}
	for in, want := range map[float64]string{0.4: "< 1 phút", 45: "45 phút", 60: "1 giờ", 125: "2 giờ 5 phút", 1500: "1 ngày 1 giờ"} {
		if got := FormatDuration(in); got != want {
			t.Errorf("FormatDuration(%v) = %q, want %q", in, got, want)
		}
	}
}

func TestEditingAnEndedIncidentKeepsItEnded(t *testing.T) {
	resetIncidentsStore(t)
	in := baseIncident()
	in.Time = time.Now().In(vnLocation).Add(-2 * time.Hour)
	in.Lat, in.Lng = 10.77, 106.70
	if err := Create(in, "an"); err != nil {
		t.Fatal(err)
	}
	if _, err := EndIncident(in.Time.Year(), in.ID, "binh"); err != nil {
		t.Fatal(err)
	}
	// the edit form sends no end_time / ended_by
	edit := &Incident{ID: in.ID, Time: in.Time, Category: in.Category, Content: "đã sửa nội dung", Unit: in.Unit, Lat: 10.77, Lng: 106.70}
	if err := Update(in.Time.Year(), edit, "an"); err != nil {
		t.Fatal(err)
	}
	got, ok := getIncident(in.Time.Year(), in.ID)
	if !ok || got.EndTime == nil || got.EndedBy != "binh" || got.Content != "đã sửa nội dung" {
		t.Fatalf("after editing: %+v", got)
	}
	if got.Status() != StatusEnded || got.DurationMin == nil || *got.DurationMin < 119 || *got.DurationMin > 121.5 {
		t.Errorf("duration after editing: %v (%s)", got.DurationMin, got.Status())
	}
	if act, _ := ActiveList(); len(act) != 0 {
		t.Errorf("an edited, ended incident must not come back on the live map: %d", len(act))
	}
	// the derived minutes are never persisted
	var raw string
	if err := db.QueryRow(`SELECT data FROM incidents WHERE id = ?`, in.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, "duration_min") || strings.Contains(raw, "open_min") {
		t.Errorf("derived fields leaked into storage: %s", raw)
	}
}

func TestDurationStatsPerPoint(t *testing.T) {
	mk := func(loc, cat string, start time.Time, mins int, by string) *Incident {
		in := &Incident{Time: start, Category: cat, Location: loc, Content: "x", Unit: "u"}
		if mins >= 0 {
			in.EndTime, in.EndedBy = ptr(start.Add(time.Duration(mins)*time.Minute)), by
		}
		return in
	}
	list := []*Incident{
		mk("Ngã tư Hàng Xanh", "Đông xe", at(1, 8, 0), 30, "an"),
		mk("  ngã tư   hàng xanh ", "Đông xe", at(2, 8, 0), 90, "an"), // same place, different spelling
		mk("Ngã tư Hàng Xanh", "Va chạm", at(3, 8, 0), 60, "an"),
		mk("Ngã tư Hàng Xanh", "Đông xe", at(4, 8, 0), -1, ""),             // still open
		mk("Ngã tư Hàng Xanh", "Đông xe", at(5, 8, 0), 0, migratedEndedBy), // closed by the backfill
		mk("Cầu Sài Gòn", "Đông xe", at(1, 9, 0), 300, "an"),
		{Time: at(6, 7, 0), Category: "Khác", Content: "x", Unit: "u", Lat: 10.7771, Lng: 106.7002},
	}
	rep := ComputeDurationStats(list)
	if rep.Overall.Count != 7 || rep.Overall.Ended != 4 || rep.Overall.Open != 2 || rep.Overall.Unknown != 1 {
		t.Fatalf("overall: %+v", rep.Overall)
	}
	var hx *DurStat
	for i := range rep.ByLocation {
		if rep.ByLocation[i].Key == "ngã tư hàng xanh" {
			hx = &rep.ByLocation[i]
		}
	}
	if hx == nil {
		t.Fatalf("locations: %+v", rep.ByLocation)
	}
	// 30 + 90 + 60 = 180 min over 3 ended incidents; the open and the backfilled one are counted but not averaged
	if hx.Count != 5 || hx.Ended != 3 || hx.Open != 1 || hx.Unknown != 1 || hx.TotalMin != 180 || hx.AvgMin != 60 || hx.MedianMin != 60 || hx.MaxMin != 90 {
		t.Errorf("Hàng Xanh: %+v", *hx)
	}
	if rep.ByLocation[0].Key != "cầu sài gòn" {
		t.Errorf("sorted by total minutes: first = %q (a single 300-minute incident outweighs 180)", rep.ByLocation[0].Key)
	}
	var coord bool
	for _, l := range rep.ByLocation {
		if strings.HasPrefix(l.Label, "(10.7771") {
			coord = true
		}
	}
	if !coord {
		t.Errorf("an incident without a typed location groups by its coordinate: %+v", rep.ByLocation)
	}
	if len(rep.ByCategory) != 3 {
		t.Errorf("categories: %+v", rep.ByCategory)
	}
}

func TestExcelHasDurationColumnsSheetAndRoundTrip(t *testing.T) {
	resetIncidentsStore(t)
	list := []*Incident{
		{Time: at(10, 8, 0), Category: "Đông xe", Content: "kẹt", Unit: "u", Location: "Hàng Xanh", EndTime: ptr(at(10, 9, 25)), EndedBy: "an"},
		{Time: at(11, 8, 0), Category: "Đông xe", Content: "kẹt 2", Unit: "u", Location: "Hàng Xanh"},
		{Time: at(12, 8, 0), Category: "Đông xe", Content: "cũ", Unit: "u", Location: "Hàng Xanh", EndTime: ptr(at(12, 8, 0)), EndedBy: migratedEndedBy},
	}
	for _, in := range list {
		in.decorate(time.Now())
	}
	var buf bytes.Buffer
	if err := WriteExcel(&buf, list); err != nil {
		t.Fatal(err)
	}
	f, err := excelize.OpenReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := f.GetRows("Sự cố")
	if len(rows) != 4 || len(rows[0]) < 16 {
		t.Fatalf("main sheet: %d rows, header %v", len(rows), rows[0])
	}
	h := rows[0]
	if h[11] != "Trạng thái" || h[12] != "Kết thúc lúc" || h[13] != "Kéo dài (phút)" || h[14] != "Kéo dài" || h[15] != "Người kết thúc" {
		t.Errorf("headers: %v", h[11:])
	}
	ended, open, legacy := rows[1], rows[2], rows[3]
	if ended[11] != "Đã kết thúc" || ended[13] != "85" || ended[14] != "1 giờ 25 phút" || ended[15] != "an" || !strings.HasPrefix(ended[12], "2026-03-10 09:25") {
		t.Errorf("ended row: %v", ended[11:])
	}
	if open[11] != "Đang diễn ra" || !strings.HasSuffix(open[14], "(đến nay)") {
		t.Errorf("open row: %v", open[11:])
	}
	if !strings.HasPrefix(legacy[11], "Đã kết thúc (không rõ giờ)") || (len(legacy) > 13 && legacy[13] != "") {
		t.Errorf("legacy row (no duration may be invented): %v", legacy[11:])
	}
	rows2, err := f.GetRows("Kéo dài theo điểm")
	if err != nil || len(rows2) != 2 || rows2[1][1] != "Hàng Xanh" || rows2[1][2] != "3" || rows2[1][3] != "1" || rows2[1][4] != "1" || rows2[1][5] != "1" || rows2[1][7] != "85" {
		t.Errorf("duration sheet: %v %v", rows2, err)
	}

	// importing the file again keeps the ends (the extra sheet is ignored)
	res, err := ImportExcel(bytes.NewReader(buf.Bytes()), "tester", false)
	if err != nil || res.Imported != 3 || len(res.Errors) != 0 {
		t.Fatalf("import: %+v %v", res, err)
	}
	back, _ := List(ListFilter{Year: 2026})
	got := map[string]*Incident{}
	for _, in := range back {
		got[in.Content] = in
	}
	if e := got["kẹt"]; e == nil || e.EndTime == nil || e.EndTime.Sub(at(10, 9, 25)).Abs() > time.Minute || e.EndedBy != "an" {
		t.Errorf("ended incident after round trip: %+v", e)
	}
	if o := got["kẹt 2"]; o == nil || o.EndTime != nil {
		t.Errorf("open incident must stay open: %+v", o)
	}
	if l := got["cũ"]; l == nil || l.EndTime == nil || l.Status() != StatusEndedUnknown {
		t.Errorf("closed-without-time incident must stay closed, duration unknown: %+v", l)
	}
}

func TestDurationStatsEndpoint(t *testing.T) {
	resetIncidentsStore(t)
	in := baseIncident()
	in.Time = time.Now().In(vnLocation).Add(-3 * time.Hour)
	in.Location = "Cầu Sài Gòn"
	if err := Create(in, "an"); err != nil {
		t.Fatal(err)
	}
	if _, err := EndIncident(in.Time.Year(), in.ID, "an"); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/api/incidents/duration-stats", nil)
	r = r.WithContext(auth.ContextWithUser(r.Context(), &auth.User{Username: "a", Role: auth.RoleAdmin}))
	w := httptest.NewRecorder()
	handleDurationStats(w, r)
	var rep DurationReport
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rep) != nil || rep.Overall.Ended != 1 || len(rep.ByLocation) != 1 || math.Abs(rep.ByLocation[0].AvgMin-180) > 1 {
		t.Fatalf("stats endpoint: %d %s", w.Code, w.Body.String())
	}
}
