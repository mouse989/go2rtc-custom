package itslab

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"

	"github.com/AlexxIT/go2rtc/internal/its"
)

// expect compares a live count with the figure written in the specification. A
// difference is not an error (the city changes), but development needs to know.
func (r *Run) expect(name string, got, want int) {
	status := "ok"
	if got != want {
		status = "warn"
	}
	r.Check(name+" so với tài liệu", status, "thực tế %d, tài liệu ghi %d", got, want)
}

// findRows returns the first array of objects in a JSON reply of unknown shape.
func findRows(b []byte) []map[string]any {
	var v any
	d := json.NewDecoder(bytes.NewReader(b))
	if d.Decode(&v) != nil {
		return nil
	}
	queue := []any{v}
	for len(queue) > 0 {
		x := queue[0]
		queue = queue[1:]
		switch t := x.(type) {
		case []any:
			var rows []map[string]any
			for _, e := range t {
				if m, ok := e.(map[string]any); ok {
					rows = append(rows, m)
				}
			}
			if len(rows) > 0 {
				return rows
			}
		case map[string]any:
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, k := range keys {
				queue = append(queue, t[k])
			}
		}
	}
	return nil
}

// field reads the first of several property names as text.
func field(m map[string]any, names ...string) string {
	f := its.Feature{Properties: m}
	for _, n := range names {
		if v := f.Str(n); v != "" {
			return v
		}
	}
	return ""
}

func (r *Run) corridors(o *its.Omnia) {
	b, err := o.Corridors(r.ctx)
	if !r.Result("Danh sách hành lang", err, "đã lưu") {
		return
	}
	r.SaveRaw("hanh_lang.json", b)
	for i, row := range findRows(b) {
		id, err := strconv.Atoi(field(row, "CorridorID", "corridorID", "corridorid", "id"))
		if err != nil || i >= 10 {
			continue
		}
		s, err := o.CorridorSections(r.ctx, id)
		if r.Result(fmt.Sprintf("Các đoạn của hành lang %d", id), err, "đã lưu") {
			r.SaveRaw(fmt.Sprintf("hanh_lang_%d.json", id), s)
		}
	}
}

func omniaStrategies(r *Run) {
	o, ok := r.omniaOr()
	if !ok {
		return
	}
	b, err := o.Strategies(r.ctx)
	if !r.Result("Danh sách chiến lược", err, "đã lưu") {
		return
	}
	r.SaveRaw("chien_luoc.json", b)
	list := findRows(b)
	r.expect("Số chiến lược", len(list), 28)
	var rows [][]string
	details := map[string]any{}
	failed := 0
	for i, s := range list {
		if i >= 100 || r.ctx.Err() != nil {
			break
		}
		idText := field(s, "strategyId", "StrategyId", "strategyID", "id")
		rows = append(rows, []string{idText, field(s, "description", "Description"), field(s, "priority"), field(s, "activationType"),
			field(s, "activationStatus"), field(s, "disabled"), field(s, "daysOfWeek"), field(s, "activationThreshold"), field(s, "currentValue")})
		id, err := strconv.Atoi(idText)
		if err != nil {
			continue
		}
		r.Progress("Chiến lược %d/%d", i+1, len(list))
		one := map[string]any{}
		for _, what := range []string{"GetStrategyControlPoints", "GetStrategyData"} {
			d, err := o.StrategyDetail(r.ctx, what, id)
			var v any
			if err != nil || json.Unmarshal(d, &v) != nil {
				failed++
				continue
			}
			one[what] = v
		}
		details[idText] = one
		if failed >= 10 && len(details) <= 5 {
			break // nothing works: stop asking
		}
	}
	r.SaveCSV("chien_luoc.csv", []string{"ma", "ten", "uu_tien", "kieu_kich_hoat", "trang_thai", "tat", "ngay", "nguong", "gia_tri"}, rows)
	r.SaveJSON("chien_luoc_chi_tiet.json", details)
	status := "ok"
	if failed > 0 || len(details) == 0 {
		status = "warn"
	}
	r.Check("Chi tiết chiến lược", status, "%d chiến lược, %d lượt đọc lỗi", len(details), failed)
}

func omniaTSDAll(r *Run) {
	o, ok := r.omniaOr()
	if !ok {
		return
	}
	b, err := o.TSD(r.ctx, "TSDSelectorHandler.ashx", url.Values{"objType": {"data"}, "start": {"0"}, "limit": {"200"}})
	if err != nil {
		r.Check("Danh sách tuyến TSD", "fail", "%v", err)
		return
	}
	list := findRows(b)
	r.expect("Số cấu hình tuyến TSD", len(list), 98)
	var rows [][]string
	read, failed := 0, 0
	for i, c := range list {
		if i >= 200 || r.ctx.Err() != nil || (failed >= 10 && read == 0) {
			break
		}
		id := field(c, "ConfigurationID", "configurationId", "id")
		if _, err := strconv.Atoi(id); err != nil {
			continue
		}
		r.Progress("Tuyến %d/%d", i+1, len(list))
		d, err := o.TSD(r.ctx, "TSDViewerHandler.ashx", url.Values{"action": {"getIntersections"}, "configurationId": {id}})
		if err != nil {
			failed++
			continue
		}
		if read == 0 {
			r.SaveRaw("mau_tsd_nut.json", d)
		}
		read++
		for order, n := range findRows(d) {
			rows = append(rows, []string{id, field(c, "Description"), field(c, "DefaultSpeed"), strconv.Itoa(order + 1),
				field(n, "ControllerID", "controllerID", "controllerId"), field(n, "ProgressID"), field(n, "SignalGroupID"),
				field(n, "GroupDesc"), field(n, "Direction"), field(n, "Distance"), field(n, "AbsoluteDistance"), field(n, "Velocity")})
		}
	}
	r.SaveCSV("tsd_toan_bo_nut.csv", []string{"cau_hinh", "ten", "toc_do_tuyen", "thu_tu", "controller_id", "progress_id", "signal_group_id", "pha", "huong", "khoang_cach_m", "cong_don_m", "van_toc"}, rows)
	status := "ok"
	if failed > 0 || len(rows) == 0 {
		status = "warn"
	}
	r.Check("Toàn bộ tuyến sóng xanh", status, "đọc được %d/%d cấu hình (%d lỗi), %d dòng nút", read, len(list), failed, len(rows))
}
