package itslab

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AlexxIT/go2rtc/internal/its"
)

// ---- CalendarEditor ----

func (r *Run) getCalendar() (*its.Calendar, bool) {
	if r.calendar == nil && r.calErr == nil {
		c, err := its.NewCalendar(r.cfg.CalendarURL, r.step)
		if err == nil {
			err = c.Start(r.ctx)
		}
		if err != nil {
			r.calErr = err
		} else {
			r.calendar = c
		}
	}
	if r.calErr != nil {
		r.Check("Mở phiên CalendarEditor", "fail", "%v", r.calErr)
		return nil, false
	}
	return r.calendar, true
}

func calBasic(r *Run) {
	c, ok := r.getCalendar()
	if !ok {
		return
	}
	r.Check("Mở phiên CalendarEditor", "ok", "không cần tài khoản")
	r.Check("Bảo mật CalendarEditor", "warn", "đọc được mà không đăng nhập; nếu trang cũng cho nạp lịch không cần đăng nhập, nên báo đơn vị quản lý")

	page, err := c.Page(r.ctx, 1, nil)
	if err == nil {
		units := its.SelectOptions(page, "elencoMicro")
		status := "ok"
		if len(units) == 0 {
			status = "warn"
			r.SaveText("mau_vista1.html", page)
		}
		r.Check("Danh sách tủ (vista1)", status, "%d tủ", len(units))
		if len(units) > 0 {
			r.expect("Số tủ trong hệ lịch", len(units), 494)
		}
		r.SaveJSON("lich_danh_sach_tu.json", units)
	} else {
		r.Check("Danh sách tủ (vista1)", "fail", "%v", err)
	}
	page, err = c.Page(r.ctx, 2, nil)
	if err == nil {
		var rows [][]string
		var green []string
		for _, row := range its.TableRows(page) {
			if row.ID == "" {
				continue
			}
			text := strings.Join(row.Cells, " | ")
			rows = append(rows, append([]string{row.ID}, row.Cells...))
			if strings.Contains(strings.ToLower(text), "greenzone") {
				green = append(green, row.ID)
			}
		}
		r.SaveCSV("lich_kich_ban.csv", []string{"ma", "cot_1", "cot_2", "cot_3", "cot_4", "cot_5"}, rows)
		status := "ok"
		if len(rows) == 0 {
			status = "warn"
		}
		r.Check("Danh sách kịch bản (vista2)", status, "%d kịch bản; GreenZone: %s", len(rows), strings.Join(green, ", "))
		if len(rows) > 0 {
			r.expect("Số kịch bản lịch", len(rows), 575)
		}
		r.SaveText("mau_vista2.html", page[:min(len(page), 60_000)])
	} else {
		r.Check("Danh sách kịch bản (vista2)", "fail", "%v", err)
	}
	page, err = c.Page(r.ctx, 7, nil)
	if r.Result("Ngày lễ (vista7)", err, "đã lưu") {
		r.SaveText("mau_vista7.html", page)
	}
	page, err = c.Page(r.ctx, 8, nil)
	if r.Result("Lịch trường học (vista8)", err, "đã lưu") {
		r.SaveText("mau_vista8.html", page)
	}
}

func calPattern(r *Run) {
	c, ok := r.getCalendar()
	if !ok {
		return
	}
	var slots, plans [][]string
	sampled := false
	for _, pattern := range splitList(r.job.Params["patterns"], 4) {
		name := "Kịch bản " + pattern
		if _, err := strconv.Atoi(pattern); err != nil {
			r.Check(name, "fail", "mã phải là số")
			continue
		}
		p3, err := c.Page(r.ctx, 3, url.Values{"pattern": {pattern}})
		if err != nil {
			r.Check(name, "fail", "%v", err)
			continue
		}
		ids := its.SlotIDs(p3)
		p9, err := c.Page(r.ctx, 9, url.Values{"pattern": {pattern}})
		units := []string{}
		if err == nil {
			for _, o := range its.SelectOptions(p9, "elencoMicro") {
				if o.Selected {
					units = append(units, o.Value)
				}
			}
		} else {
			r.Check(name+" — danh sách nút", "fail", "%v", err)
		}
		r.SaveJSON("nut_cua_kich_ban_"+pattern+".json", units)
		read := 0
		for i, slot := range ids {
			if i >= 12 || r.ctx.Err() != nil {
				break
			}
			r.Progress("%s: khung giờ %d/%d", name, i+1, len(ids))
			// The server keeps state: vista3 → vista5 → vista6, in this order, with
			// nothing else in between.
			if _, err := c.Page(r.ctx, 3, url.Values{"pattern": {pattern}}); err != nil {
				r.Check(name+" — khung "+slot, "fail", "%v", err)
				break
			}
			p5, err := c.Page(r.ctx, 5, url.Values{"slot": {slot}, "pattern": {pattern}})
			if err != nil {
				r.Check(name+" — khung "+slot, "fail", "%v", err)
				continue
			}
			in := its.Inputs(p5)
			action, actionName := "", ""
			for _, o := range its.SelectOptions(p5, "") {
				if o.Selected {
					action, actionName = o.Value, o.Text
				}
			}
			slots = append(slots, []string{pattern, slot, in["sh"] + ":" + in["sm"], in["eh"] + ":" + in["em"], action, actionName})
			if _, err := strconv.Atoi(action); err != nil {
				r.Check(name+" — khung "+slot, "warn", "không đọc được action trong vista5 (xem mẫu)")
				r.SaveText("mau_vista5.html", p5)
				continue
			}
			p6, err := c.Page(r.ctx, 6, url.Values{"action": {action}, "slot": {slot}, "pattern": {pattern}})
			if err != nil {
				r.Check(name+" — khung "+slot, "fail", "%v", err)
				continue
			}
			read++
			for _, row := range its.TableRows(p6) {
				plans = append(plans, append([]string{pattern, slot, action}, row.Cells...))
			}
			if !sampled {
				sampled = true
				r.SaveText("mau_vista3.html", p3)
				r.SaveText("mau_vista5.html", p5)
				r.SaveText("mau_vista6.html", p6)
			}
		}
		status := "ok"
		if len(ids) == 0 || read < min(len(ids), 12) {
			status = "warn"
			r.SaveText("mau_vista3_"+pattern+".html", p3)
		}
		r.Check(name, status, "%d nút, %d khung giờ, đọc được bảng plan %d khung", len(units), len(ids), read)
		if want := map[string]int{"602": 46, "603": 59}[pattern]; want > 0 && len(units) > 0 {
			r.expect("Số nút của kịch bản "+pattern, len(units), want)
		}
	}
	r.SaveCSV("lich_khung_gio.csv", []string{"kich_ban", "khung", "bat_dau", "ket_thuc", "action_id", "action"}, slots)
	r.SaveCSV("lich_bang_plan.csv", []string{"kich_ban", "khung", "action_id", "cot_1", "cot_2", "cot_3", "cot_4", "cot_5", "cot_6"}, plans)
}

func calUnit(r *Run) {
	c, ok := r.getCalendar()
	if !ok {
		return
	}
	unit := r.job.Params["unit"]
	now := time.Now().In(vnTime)
	page, err := c.Page(r.ctx, 4, url.Values{"micro": {unit}, "weather": {"S"}, "school": {"S"},
		"day": {now.Format("02")}, "month": {now.Format("01")}, "year": {now.Format("2006")}})
	if r.Result("Lịch tuần của tủ "+unit, err, "%d byte", len(page)) {
		var rows [][]string
		for _, row := range its.TableRows(page) {
			rows = append(rows, row.Cells)
		}
		r.SaveCSV("lich_tuan.csv", []string{"cot_1", "cot_2", "cot_3", "cot_4"}, rows)
		r.SaveText("mau_vista4.html", page)
	}
}

// ---- NeoosVDS ----

type vdsZone struct {
	ID, Route, Name string
	Lanes           int
	Lat, Lng        float64
	Active          bool
	Status, Last    string
	AgeSec          int
}

func (r *Run) newVDS() (*its.NeoVDS, error) {
	return its.NewNeoVDS(its.NeoConfig{BaseURL: r.cfg.VDSURL, Realm: r.cfg.VDSRealm, ClientID: r.cfg.VDSClientID,
		User: r.cfg.VDSUser, Pass: r.vdsPass, CertSHA256: r.cfg.VDSCert}, r.step)
}

// getVDS logs in once per run.
func (r *Run) getVDS() (*its.NeoVDS, error) {
	if r.vds != nil || r.vdsErr != nil {
		return r.vds, r.vdsErr
	}
	err := func() error {
		mu.Lock()
		locked := fails["vds"] >= maxLoginFails
		mu.Unlock()
		if locked {
			return errors.New("đã dừng sau 3 lần sai mật khẩu — nhập lại mật khẩu rồi Lưu cấu hình")
		}
		if r.cfg.VDSRealm == "" || r.cfg.VDSClientID == "" {
			r.publicInfo()
		}
		n, err := r.newVDS()
		if err != nil {
			return err
		}
		r.secretsFn = append(r.secretsFn, n.Secrets)
		err = n.Login(r.ctx)
		mu.Lock()
		defer mu.Unlock()
		if errors.Is(err, its.ErrBadLogin) {
			fails["vds"]++
		} else if err == nil {
			fails["vds"] = 0
			r.vds = n
		}
		return err
	}()
	r.vdsErr = err
	return r.vds, err
}

func (r *Run) vdsOr() (*its.NeoVDS, bool) {
	n, err := r.getVDS()
	if err != nil {
		hint := ""
		if strings.Contains(err.Error(), "certificate") {
			hint = " — bấm “Lấy chứng chỉ” ở phần cấu hình rồi “Tin chứng chỉ này”"
		}
		r.Check("Đăng nhập NeoosVDS", "fail", "%v%s", err, hint)
		return nil, false
	}
	return n, true
}

// publicInfo reads the two documents that need no login, and fills in realm / client id.
func (r *Run) publicInfo() {
	probe := r.cfg
	if probe.VDSRealm == "" || probe.VDSClientID == "" {
		probe.VDSRealm, probe.VDSClientID = "x", "x" // appconfig.json does not depend on them
	}
	n, err := its.NewNeoVDS(its.NeoConfig{BaseURL: probe.VDSURL, Realm: probe.VDSRealm, ClientID: probe.VDSClientID, CertSHA256: probe.VDSCert}, r.step)
	if err != nil {
		r.Check("NeoosVDS", "fail", "%v", err)
		return
	}
	b, err := n.AppConfig(r.ctx)
	if err != nil {
		r.Check("Cấu hình công khai (appconfig.json)", "fail", "%v", err)
		return
	}
	var app struct {
		Keycloak struct {
			Realm    string `json:"realm"`
			ClientID string `json:"clientId"`
		} `json:"keycloak"`
	}
	_ = json.Unmarshal(b, &app)
	r.SaveRaw("vds_appconfig.json", b)
	r.Check("Cấu hình công khai (appconfig.json)", "ok", "realm %s, client %s", app.Keycloak.Realm, app.Keycloak.ClientID)
	if r.cfg.VDSRealm == "" || r.cfg.VDSClientID == "" {
		if app.Keycloak.Realm == "" || app.Keycloak.ClientID == "" {
			return
		}
		r.cfg.VDSRealm, r.cfg.VDSClientID = app.Keycloak.Realm, app.Keycloak.ClientID
		mu.Lock()
		if cfg.VDSURL == r.cfg.VDSURL {
			cfg.VDSRealm, cfg.VDSClientID = r.cfg.VDSRealm, r.cfg.VDSClientID
		}
		mu.Unlock()
		n, err = its.NewNeoVDS(its.NeoConfig{BaseURL: r.cfg.VDSURL, Realm: r.cfg.VDSRealm, ClientID: r.cfg.VDSClientID, CertSHA256: r.cfg.VDSCert}, r.step)
		if err != nil {
			return
		}
	}
	d, err := n.Discovery(r.ctx)
	if r.Result("Thông tin đăng nhập OIDC", err, "đã đọc") {
		r.SaveRaw("vds_oidc.json", d)
	}
}

// vdsZones reads the device directory once per run.
func (r *Run) vdsZones(n *its.NeoVDS) ([]vdsZone, error) {
	if r.zones != nil {
		return r.zones, nil
	}
	var location []struct {
		ID, Name string
		Children []struct {
			ID, Name, FullName string
			TotalLane          int `json:"totalLane"`
		}
	}
	b, err := n.Get(r.ctx, "/api/location")
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &location); err != nil {
		return nil, fmt.Errorf("/api/location không đúng dạng: %s", its.Snippet(b, 160))
	}
	r.SaveRaw("vds_location.json", b)
	var devices struct {
		Locations []struct {
			Children []struct {
				ID       string
				Lat, Lng float64
				IsActive bool `json:"isActive"`
			}
		}
	}
	if b, err = n.Get(r.ctx, "/api/devices"); err != nil {
		return nil, err
	}
	_ = json.Unmarshal(b, &devices)
	r.SaveRaw("vds_devices.json", b)
	var status struct {
		GeneratedAt string         `json:"generated_at"`
		Summary     map[string]int `json:"summary"`
		Devices     []struct {
			ID     string `json:"camera_id"`
			Last   string `json:"last_active_at"`
			Status string `json:"status"`
		} `json:"devices"`
	}
	if b, err = n.Get(r.ctx, "/api/devices/status"); err != nil {
		return nil, err
	}
	_ = json.Unmarshal(b, &status)
	r.SaveRaw("vds_status.json", b)

	byID := map[string]*vdsZone{}
	var zones []*vdsZone
	for _, route := range location {
		for _, c := range route.Children {
			z := &vdsZone{ID: c.ID, Route: route.Name, Name: c.FullName, Lanes: c.TotalLane}
			byID[c.ID] = z
			zones = append(zones, z)
		}
	}
	for _, l := range devices.Locations {
		for _, c := range l.Children {
			if z := byID[c.ID]; z != nil {
				z.Lat, z.Lng, z.Active = c.Lat, c.Lng, c.IsActive
			}
		}
	}
	generated, _ := time.Parse(time.RFC3339Nano, status.GeneratedAt)
	unknownIDs := 0
	for _, d := range status.Devices {
		z := byID[d.ID]
		if z == nil {
			unknownIDs++
			continue
		}
		z.Status, z.Last = d.Status, d.Last
		if last, err := time.Parse(time.RFC3339Nano, d.Last); err == nil && !generated.IsZero() {
			z.AgeSec = int(generated.Sub(last).Seconds())
		}
	}
	out := make([]vdsZone, len(zones))
	stale := 0
	for i, z := range zones {
		out[i] = *z
		if z.Status == "running" && z.AgeSec > 600 {
			stale++
		}
	}
	r.Check("Danh mục điểm đo", "ok", "%d tuyến, %d điểm", len(location), len(out))
	r.expect("Số tuyến VDS", len(location), 116)
	r.expect("Số điểm VDS", len(out), 300)
	r.Check("Trạng thái thiết bị", "ok", "%v; %d điểm running nhưng trễ hơn 10 phút; %d mã trạng thái không có trong danh mục", status.Summary, stale, unknownIDs)
	r.zones = out
	return out, nil
}

func vdsConn(r *Run) {
	r.publicInfo()
	n, ok := r.vdsOr()
	if !ok {
		return
	}
	r.Check("Đăng nhập NeoosVDS", "ok", "token sống %d giây, refresh %d giây; vai trò: %s", n.ExpiresIn, n.RefreshIn, strings.Join(n.Roles, ", "))
	for _, role := range n.Roles {
		if strings.Contains(strings.ToLower(role), "admin") {
			r.Check("Quyền tài khoản", "warn", "tài khoản có vai trò quản trị — nên tạo tài khoản chỉ xem cho việc thu thập")
		}
	}
	r.Result("Gia hạn phiên (refresh token)", n.Refresh(r.ctx), "được")
	if b, err := n.Get(r.ctx, "/api/users/me"); err == nil {
		var me map[string]any
		if json.Unmarshal(b, &me) == nil {
			keys := make([]string, 0, len(me))
			for k := range me {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			// Only the shape: this document is about a person.
			r.SaveJSON("vds_me_cac_truong.json", map[string]any{"fields": keys, "chartPermissions": me["chartPermissions"]})
			r.Check("Thông tin tài khoản", "ok", "đọc được")
		}
	} else {
		r.Check("Thông tin tài khoản", "fail", "%v", err)
	}
	zones, err := r.vdsZones(n)
	if err != nil {
		r.Check("Danh mục điểm đo", "fail", "%v", err)
		return
	}
	rows := [][]string{}
	for _, z := range zones {
		rows = append(rows, []string{z.ID, z.Route, z.Name, strconv.Itoa(z.Lanes), ftoa(z.Lat), ftoa(z.Lng),
			strconv.FormatBool(z.Active), z.Status, z.Last, strconv.Itoa(z.AgeSec)})
	}
	r.SaveCSV("vds_thiet_bi.csv", []string{"ma", "tuyen", "ten", "so_lan", "lat", "lng", "dang_bat", "trang_thai", "hoat_dong_cuoi", "tre_giay"}, rows)
}

func ftoa(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// pickZones returns the requested zones, or the first `want` running ones.
func (r *Run) pickZones(n *its.NeoVDS, want int) ([]vdsZone, bool) {
	zones, err := r.vdsZones(n)
	if err != nil {
		r.Check("Danh mục điểm đo", "fail", "%v", err)
		return nil, false
	}
	ids := splitList(r.job.Params["zones"], 30)
	var out []vdsZone
	for _, z := range zones {
		if (len(ids) > 0 && slices.Contains(ids, z.ID)) || (len(ids) == 0 && len(out) < want && z.Status == "running") {
			out = append(out, z)
		}
	}
	if len(out) == 0 {
		r.Check("Chọn điểm đo", "fail", "không thấy điểm nào phù hợp")
		return nil, false
	}
	return out, true
}

type chartSeries struct {
	ID, Name string
	Values   []float64
}

// parseChart accepts both shapes: data = [numbers] or data = [{id,name,value}].
func parseChart(b []byte) (ts []string, series []chartSeries, err error) {
	var v struct {
		TS   []string          `json:"ts"`
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, nil, fmt.Errorf("không đúng dạng: %s", its.Snippet(b, 160))
	}
	var flat []float64
	for _, d := range v.Data {
		var num *float64
		if json.Unmarshal(d, &num) == nil {
			if num == nil {
				flat = append(flat, math.NaN())
			} else {
				flat = append(flat, *num)
			}
			continue
		}
		var s struct {
			ID    string    `json:"id"`
			Name  string    `json:"name"`
			Value []float64 `json:"value"`
		}
		if err := json.Unmarshal(d, &s); err != nil {
			return nil, nil, fmt.Errorf("phần tử data lạ: %s", its.Snippet(d, 120))
		}
		series = append(series, chartSeries{s.ID, s.Name, s.Value})
	}
	if flat != nil {
		series = append(series, chartSeries{Values: flat})
	}
	return v.TS, series, nil
}

// minuteKey reduces "2027-01-01 11:37" or "11:37" to HH:mm.
func minuteKey(ts string) string {
	if len(ts) > 5 {
		return ts[len(ts)-5:]
	}
	return ts
}

var vehicleNames = []string{"MO_TO_HAI_BANH", "O_TO_CON", "O_TO_KHACH", "O_TO_TAI"}

func vdsData(r *Run) {
	n, ok := r.vdsOr()
	if !ok {
		return
	}
	zones, ok := r.pickZones(n, 2)
	if !ok {
		return
	}
	minutes, _ := strconv.Atoi(r.job.Params["minutes"])
	minutes = max(0, min(minutes, 30))
	end := time.Now().Add(time.Duration(minutes) * time.Minute)

	if !r.chartDetail(n, zones) {
		return
	}
	rows := map[string][]string{} // zone|timestamp → row, so overlapping windows do not duplicate
	for round := 1; ; round++ {
		for _, z := range zones {
			if r.ctx.Err() != nil {
				return
			}
			r.Progress("Lượt %d: điểm %s", round, z.ID)
			filter := []its.ZoneFilter{{ZoneID: z.ID, Lanes: its.Lanes(z.Lanes)}}
			b, err := n.Chart(r.ctx, "vehicle-chart", filter)
			if err != nil {
				r.Check("Lưu lượng "+z.ID, "fail", "%v", err)
				continue
			}
			ts, series, err := parseChart(b)
			if err != nil {
				r.Check("Lưu lượng "+z.ID, "fail", "%v", err)
				continue
			}
			if round == 1 {
				r.SaveRaw("mau_vehicle_chart.json", b)
			}
			counts := make([][4]float64, len(ts))
			total := 0.0
			for _, s := range series {
				v := slices.Index(vehicleNames, s.Name)
				for i := 0; v >= 0 && i < len(s.Values) && i < len(ts); i++ {
					counts[i][v] += s.Values[i]
					total += s.Values[i]
				}
			}
			extra := map[string]map[string]float64{}
			averages := map[string]float64{}
			for _, chart := range []string{"speed-chart", "density-chart", "occupancy-chart"} {
				b, err := n.Chart(r.ctx, chart, filter)
				if err != nil {
					r.Check(chart+" "+z.ID, "fail", "%v", err)
					continue
				}
				if round == 1 {
					r.SaveRaw("mau_"+strings.ReplaceAll(chart, "-", "_")+".json", b)
				}
				cts, cs, err := parseChart(b)
				if err != nil || len(cs) == 0 {
					r.Check(chart+" "+z.ID, "warn", "không có dữ liệu")
					continue
				}
				m := map[string]float64{}
				sum, count := 0.0, 0
				for i, t := range cts {
					if i < len(cs[0].Values) && !math.IsNaN(cs[0].Values[i]) {
						m[minuteKey(t)] = cs[0].Values[i]
						if cs[0].Values[i] != 0 {
							sum += cs[0].Values[i]
							count++
						}
					}
				}
				extra[chart] = m
				if count > 0 {
					averages[chart] = sum / float64(count)
				}
			}
			for i, t := range ts {
				row := []string{z.ID, t}
				for _, c := range counts[i] {
					row = append(row, ftoa(c))
				}
				for _, chart := range []string{"speed-chart", "density-chart", "occupancy-chart"} {
					v, ok := extra[chart][minuteKey(t)]
					if ok {
						row = append(row, ftoa(v))
					} else {
						row = append(row, "")
					}
				}
				rows[z.ID+"|"+t] = row
			}
			if round == 1 {
				speed, density := averages["speed-chart"], averages["density-chart"]
				status := "ok"
				if total == 0 {
					status = "warn"
				}
				r.Check("Dữ liệu 60 phút "+z.ID, status, "%d phút, %.0f xe; tốc độ TB %.1f, mật độ TB %.1f, chiếm dụng TB %.3f",
					len(ts), total, speed, density, averages["occupancy-chart"])
				if speed > 0 && density > 0 && total > 0 && len(ts) > 0 {
					// q = k·v: vehicles per hour per lane divided by speed should be close to density.
					k := total / float64(len(ts)) * 60 / float64(max(z.Lanes, 1)) / speed
					status = "ok"
					if ratio := density / k; ratio > 2 || ratio < 0.5 {
						status = "warn"
					}
					r.Check("Đối chiếu mật độ "+z.ID, status, "suy từ lưu lượng và tốc độ ≈ %.0f xe/km/làn, hệ thống báo %.0f", k, density)
				}
			}
		}
		keys := make([]string, 0, len(rows))
		for k := range rows {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		all := make([][]string, len(keys))
		for i, k := range keys {
			all[i] = rows[k]
		}
		r.SaveCSV("vds_luu_luong_phut.csv", []string{"ma", "thoi_gian", "xe_may", "o_to_con", "o_to_khach", "o_to_tai", "toc_do", "mat_do", "chiem_dung"}, all)
		next := time.Now().Add(5 * time.Minute)
		if !time.Now().Before(end) {
			break
		}
		if next.After(end) {
			next = end
		}
		r.Progress("Đã có %d dòng; đợi lượt sau", len(all))
		select {
		case <-r.ctx.Done():
			return
		case <-time.After(time.Until(next)):
		}
	}
	status := "ok"
	if len(rows) == 0 {
		status = "fail"
	}
	r.Check("Thu lưu lượng", status, "%d dòng phút của %d điểm", len(rows), len(zones))
}

// The specification sends "detail": true, which the real server refuses because it
// expects a string. It does not say which, so try these and keep the first that
// returns vehicle counts split by zone.
var detailVariants = []string{"", "true", "false", "minute"}

func (r *Run) chartDetail(n *its.NeoVDS, zones []vdsZone) bool {
	if r.detailDone {
		return r.detailOK
	}
	r.detailDone = true
	var filters []its.ZoneFilter
	for _, z := range zones[:min(2, len(zones))] {
		filters = append(filters, its.ZoneFilter{ZoneID: z.ID, Lanes: its.Lanes(z.Lanes)})
	}
	var tried []string
	best, found, split := "", false, false
	for i, v := range detailVariants {
		name := "không gửi"
		if v != "" {
			name = strconv.Quote(v)
		}
		n.Detail = v
		b, err := n.Chart(r.ctx, "vehicle-chart", filters)
		if err != nil {
			tried = append(tried, fmt.Sprintf("detail %s: %v", name, err))
			continue
		}
		r.SaveRaw(fmt.Sprintf("thu_detail_%d.json", i), b)
		_, series, err := parseChart(b)
		byZone := 0
		for _, s := range series {
			if s.ID != "" {
				byZone++
			}
		}
		tried = append(tried, fmt.Sprintf("detail %s: %d chuỗi, %d có mã điểm", name, len(series), byZone))
		if err == nil && len(series) > 0 && (!found || (byZone > 0 && !split)) {
			best, found, split = v, true, byZone > 0
		}
		if split {
			break
		}
	}
	n.Detail = best
	r.detailOK = found
	status := "ok"
	if !found {
		status = "fail"
	} else if !split {
		status = "warn"
	}
	r.Check("Tham số detail của biểu đồ", status, "%s", strings.Join(tried, " · "))
	return found
}

// vdsBatch answers: does a request for two zones return them separately?
func vdsBatch(r *Run) {
	n, ok := r.vdsOr()
	if !ok {
		return
	}
	zones, ok := r.pickZones(n, 2)
	if !ok {
		return
	}
	if len(zones) < 2 {
		r.Check("Gọi theo lô", "fail", "cần 2 điểm")
		return
	}
	if !r.chartDetail(n, zones) {
		return
	}
	a, b := zones[0], zones[1]
	fa := its.ZoneFilter{ZoneID: a.ID, Lanes: its.Lanes(a.Lanes)}
	fb := its.ZoneFilter{ZoneID: b.ID, Lanes: its.Lanes(b.Lanes)}
	for _, chart := range []string{"vehicle-chart", "speed-chart"} {
		var raw [3][]byte
		var err error
		for i, filter := range [][]its.ZoneFilter{{fa}, {fb}, {fa, fb}} {
			if raw[i], err = n.Chart(r.ctx, chart, filter); err != nil {
				break
			}
		}
		name := "Gọi gộp 2 điểm — " + chart
		if err != nil {
			r.Check(name, "fail", "%v", err)
			continue
		}
		r.SaveRaw("lo_"+strings.ReplaceAll(chart, "-", "_")+".json", raw[2])
		_, series, err := parseChart(raw[2])
		if err != nil {
			r.Check(name, "fail", "%v", err)
			continue
		}
		ids := []string{}
		for _, s := range series {
			if s.ID != "" && !slices.Contains(ids, s.ID) {
				ids = append(ids, s.ID)
			}
		}
		if slices.Contains(ids, a.ID) && slices.Contains(ids, b.ID) {
			r.Check(name, "ok", "TÁCH được theo điểm: thu theo lô được")
		} else {
			r.Check(name, "warn", "KHÔNG tách theo điểm (%d chuỗi, %d chuỗi có mã điểm): phải hỏi riêng từng điểm", len(series), len(ids))
		}
	}
}
