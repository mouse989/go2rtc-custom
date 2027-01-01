package itslab

import "strings"

// Param is an input of a template.
type Param struct {
	Name    string `json:"name"`
	Label   string `json:"label"`
	Default string `json:"default"`
	Help    string `json:"help,omitempty"`
}

// Template is one ready-made test or data capture.
type Template struct {
	ID     string  `json:"id"`
	Group  string  `json:"group"` // start | omnia | calendar | vds
	Kind   string  `json:"kind"`  // test | collect
	Title  string  `json:"title"`
	Desc   string  `json:"desc"`
	Params []Param `json:"params,omitempty"`
	run    func(*Run)
}

var templates []*Template

func findTemplate(id string) *Template {
	for _, t := range templates {
		if t.ID == id {
			return t
		}
	}
	return nil
}

var (
	pController = Param{"controllerId", "Mã tủ (controllerId)", "", "Để trống = tự chọn một tủ đang chạy trung tâm"}
	pZones      = Param{"zones", "Mã điểm VDS", "", "Cách nhau bằng dấu phẩy. Để trống = tự chọn 2 điểm đang chạy"}
)

func init() {
	templates = []*Template{
		{ID: "basic", Group: "start", Kind: "test", Title: "Bộ kiểm tra cơ bản (chạy đầu tiên)",
			Desc: "Chạy lần lượt các phép thử chính của những hệ thống đã cấu hình. Mất khoảng 1–3 phút. Xong thì bấm “Tải kết quả”.", run: runBasic},

		{ID: "omnia_conn", Group: "omnia", Kind: "test", Title: "Đăng nhập Omnia",
			Desc: "Đăng nhập, lấy giờ máy chủ, kiểm tra phiên.", run: omniaConn},
		{ID: "omnia_layers", Group: "omnia", Kind: "test", Title: "Danh sách tủ đèn + cơ chế cập nhật",
			Desc: "Lấy toàn bộ tủ (trạng thái, chế độ, plan), thống kê, thử delta hash, lớp RSU và thiết bị dò xe. Xuất CSV.", run: omniaLayers},
		{ID: "omnia_controller", Group: "omnia", Kind: "test", Title: "Chi tiết một tủ",
			Desc: "Cấu hình nhóm đèn, trạng thái tóm tắt, nhánh vào UTOPIA, danh sách pha.", Params: []Param{pController}, run: omniaController},
		{ID: "omnia_live", Group: "omnia", Kind: "collect", Title: "Ghi pha đèn trực tiếp (WebSocket)",
			Desc:   "Ghi Xanh/Vàng/Đỏ từng giây của tủ ra CSV. Tối đa 5 tủ, mỗi tủ tối đa 600 giây.",
			Params: []Param{{"controllerIds", "Mã tủ", "", "Cách nhau bằng dấu phẩy; để trống = tự chọn 1 tủ"}, {"seconds", "Số giây ghi mỗi tủ", "30", ""}}, run: omniaLive},
		{ID: "omnia_alarms", Group: "omnia", Kind: "test", Title: "Cảnh báo và chiến lược",
			Desc: "Cảnh báo tủ đèn, thiết bị dò, camera, VMS; danh sách chiến lược điều phối.", run: omniaAlarms},
		{ID: "omnia_corridors", Group: "omnia", Kind: "test", Title: "Tuyến làn sóng xanh (TSD)",
			Desc:   "Danh sách cấu hình tuyến, chi tiết một tuyến và lịch sử pha 1 giờ gần nhất.",
			Params: []Param{{"configurationId", "Mã cấu hình tuyến", "123", ""}}, run: omniaCorridors},
		{ID: "omnia_graph", Group: "omnia", Kind: "collect", Title: "Thu đồ thị mạng lưới UTOPIA",
			Desc: "Hỏi nhánh vào của từng nút (khoảng 455 lượt gọi, 4 luồng). Xuất CSV các cạnh. Nên chạy ngoài giờ cao điểm.", run: omniaGraph},
		{ID: "col_controllers", Group: "omnia", Kind: "collect", Title: "Thu lịch sử trạng thái tủ",
			Desc:   "Lặp lại việc lấy danh sách tủ, chỉ ghi dòng khi tủ đổi trạng thái/chế độ/plan.",
			Params: []Param{{"interval", "Chu kỳ lấy (giây, tối thiểu 15)", "30", ""}, {"minutes", "Thời gian thu (phút, tối đa 30)", "5", ""}}, run: collectControllers},

		{ID: "omnia_strategies", Group: "omnia", Kind: "collect", Title: "Thu chi tiết chiến lược",
			Desc: "Điểm đo đầu vào và hành động điều khiển của từng chiến lược (chỉ đọc).", run: omniaStrategies},
		{ID: "omnia_tsd_all", Group: "omnia", Kind: "collect", Title: "Thu toàn bộ tuyến sóng xanh",
			Desc: "Nút, pha, khoảng cách và vận tốc của mọi cấu hình tuyến (khoảng 100 lượt gọi). Xuất CSV.", run: omniaTSDAll},

		{ID: "cal_basic", Group: "calendar", Kind: "test", Title: "Kiểm tra CalendarEditor",
			Desc: "Mở phiên, đọc danh sách tủ, danh sách kịch bản lịch, ngày lễ.", run: calBasic},
		{ID: "cal_pattern", Group: "calendar", Kind: "collect", Title: "Thu lịch plan theo kịch bản",
			Desc:   "Đọc khung giờ, danh sách nút và bảng plan của từng kịch bản (ví dụ GreenZone).",
			Params: []Param{{"patterns", "Mã kịch bản", "602,603", "Tối đa 4 mã"}}, run: calPattern},
		{ID: "cal_unit", Group: "calendar", Kind: "test", Title: "Lịch tuần của một tủ",
			Desc: "Lịch hiệu lực 7 ngày của một tủ.", Params: []Param{{"unit", "Mã tủ", "7008", ""}}, run: calUnit},

		{ID: "vds_conn", Group: "vds", Kind: "test", Title: "Đăng nhập NeoosVDS + danh mục thiết bị",
			Desc: "Chứng chỉ, cấu hình công khai, đăng nhập, gia hạn phiên, danh mục điểm đo và trạng thái. Xuất CSV.", run: vdsConn},
		{ID: "vds_data", Group: "vds", Kind: "collect", Title: "Thu lưu lượng theo phút",
			Desc:   "Lấy 60 phút gần nhất của từng điểm (lưu lượng 4 loại xe, tốc độ, mật độ, chiếm dụng). Có thể lặp để thu dài hơn.",
			Params: []Param{pZones, {"minutes", "Thu thêm trong (phút, tối đa 30)", "0", "0 = lấy một lần"}}, run: vdsData},
		{ID: "vds_network", Group: "vds", Kind: "collect", Title: "Quét lưu lượng toàn mạng (60 phút)",
			Desc: "Tổng xe 60 phút gần nhất của mọi điểm, theo lô 10; đánh dấu điểm đang chạy nhưng không đếm được xe (ZERO_FLOW).", run: vdsNetwork},
		{ID: "vds_reconcile", Group: "cross", Kind: "collect", Title: "Đối soát điểm đo VDS ↔ Omnia",
			Desc: "Ghép điểm NeoosVDS với thiết bị dò xe trên Omnia theo DetectorUnitID, so mã, tọa độ, số làn, trạng thái. Xuất CSV. Nên nạp danh mục đối soát trước.", run: vdsReconcile},
		{ID: "vds_batch", Group: "vds", Kind: "test", Title: "Kiểm tra gọi theo lô",
			Desc: "So sánh hỏi từng điểm và hỏi gộp 2 điểm, để biết cách thu dữ liệu toàn mạng.", Params: []Param{pZones}, run: vdsBatch},
	}
}

// runBasic runs the core tests of every configured system.
func runBasic(r *Run) {
	type part struct {
		title string
		run   func(*Run)
	}
	defaults := func(id string) {
		t := findTemplate(id)
		for _, p := range t.Params {
			r.job.Params[p.Name] = p.Default
		}
	}
	var parts []part
	add := func(ids ...string) {
		for _, id := range ids {
			t := findTemplate(id)
			parts = append(parts, part{id, func(r *Run) { r.update(func(*Job) { defaults(id) }); t.run(r) }})
		}
	}
	if r.cfg.OmniaURL != "" {
		add("omnia_conn")
		// The rest needs a session; do not hammer the login when it failed.
		parts = append(parts, part{"omnia", func(r *Run) {
			if _, err := r.getOmnia(); err != nil {
				r.Check("Các phép thử Omnia còn lại", "skip", "chưa đăng nhập được")
				return
			}
			for _, id := range []string{"omnia_layers", "omnia_controller", "omnia_live", "omnia_alarms", "omnia_corridors"} {
				if r.ctx.Err() != nil {
					return
				}
				r.Progress("%s", findTemplate(id).Title)
				r.update(func(*Job) { defaults(id) })
				if id == "omnia_live" {
					r.update(func(j *Job) { j.Params["seconds"] = "15" })
				}
				findTemplate(id).run(r)
			}
		}})
	} else {
		r.Check("Omnia", "skip", "chưa cấu hình địa chỉ")
	}
	if r.cfg.CalendarURL != "" {
		add("cal_basic")
	} else {
		r.Check("CalendarEditor", "skip", "chưa cấu hình địa chỉ")
	}
	if r.cfg.VDSURL != "" {
		add("vds_conn")
		parts = append(parts, part{"vds", func(r *Run) {
			if _, err := r.getVDS(); err != nil {
				return
			}
			for _, id := range []string{"vds_data", "vds_batch"} {
				r.update(func(*Job) { defaults(id) })
				findTemplate(id).run(r)
			}
		}})
	} else {
		r.Check("NeoosVDS", "skip", "chưa cấu hình địa chỉ")
	}
	if r.cfg.OmniaURL != "" && r.cfg.VDSURL != "" {
		parts = append(parts, part{"vds_reconcile", func(r *Run) {
			_, e1 := r.getOmnia()
			_, e2 := r.getVDS()
			if e1 == nil && e2 == nil {
				vdsReconcile(r)
			}
		}})
	}
	for _, p := range parts {
		if r.ctx.Err() != nil {
			return
		}
		if t := findTemplate(p.title); t != nil {
			r.Progress("%s", t.Title)
		}
		p.run(r)
	}
}

func splitList(s string, limit int) []string {
	var out []string
	for _, v := range strings.FieldsFunc(s, func(c rune) bool { return c == ',' || c == ';' || c == ' ' || c == '\n' }) {
		if len(out) < limit {
			out = append(out, v)
		}
	}
	return out
}
