package itslab

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AlexxIT/go2rtc/internal/its"
)

var reAlarmCount = regexp.MustCompile(`count["']?\s*:\s*(\d+)`)

var vnTime = time.FixedZone("ICT", 7*3600)

// getOmnia logs in once per run.
func (r *Run) getOmnia() (*its.Omnia, error) {
	if r.omnia != nil || r.omniaErr != nil {
		return r.omnia, r.omniaErr
	}
	err := func() error {
		mu.Lock()
		locked := fails["omnia"] >= maxLoginFails
		mu.Unlock()
		if locked {
			return errors.New("đã dừng sau 3 lần sai mật khẩu — nhập lại mật khẩu rồi Lưu cấu hình")
		}
		o, err := its.NewOmnia(r.cfg.OmniaURL, r.cfg.OmniaUser, r.omniaPass, r.cfg.ClientIP, r.step)
		if err != nil {
			return err
		}
		r.secretsFn = append(r.secretsFn, o.Secrets)
		err = o.Login(r.ctx)
		mu.Lock()
		defer mu.Unlock()
		if errors.Is(err, its.ErrBadLogin) {
			fails["omnia"]++
			return err
		}
		if err != nil {
			return err
		}
		fails["omnia"] = 0
		r.omnia = o
		return nil
	}()
	r.omniaErr = err
	return r.omnia, err
}

// omniaOr logs in or records why not.
func (r *Run) omniaOr() (*its.Omnia, bool) {
	o, err := r.getOmnia()
	if err != nil {
		r.Check("Đăng nhập Omnia", "fail", "%v", err)
		return nil, false
	}
	return o, true
}

func omniaConn(r *Run) {
	o, ok := r.omniaOr()
	if !ok {
		return
	}
	r.Check("Đăng nhập Omnia", "ok", "có đủ cookie %s", strings.Join(o.CookieNames(), ", "))
	if o.LandingBlocked != "" {
		r.Check("Trang sau đăng nhập", "warn", "máy chủ chuyển tới %s — trang này chưa nằm trong danh sách được đọc; gửi kết quả này để bổ sung", o.LandingBlocked)
	}
	if strings.HasPrefix(r.cfg.OmniaURL, "http://") {
		r.Check("Bảo mật đường truyền", "warn", "Omnia dùng HTTP: mật khẩu đi dạng rõ trong mạng nội bộ")
	}
	t, err := o.ServerTime(r.ctx)
	if r.Result("Giờ máy chủ Omnia", err, "%s", t) {
		if at, err := time.ParseInLocation("2006-01-02T15:04:05", strings.Trim(t, `"`), vnTime); err == nil {
			if d := time.Since(at).Round(time.Second); d > 30*time.Second || d < -30*time.Second {
				r.Check("Lệch giờ", "warn", "đồng hồ Omnia lệch máy chủ này %s", d)
			}
		}
	}
	r.Result("Kiểm tra phiên", o.StillActive(r.ctx), "còn hiệu lực")
}

func (r *Run) controllers() (*its.Layer, bool) {
	if r.layer != nil {
		return r.layer, true
	}
	o, ok := r.omniaOr()
	if !ok {
		return nil, false
	}
	l, err := o.Layer(r.ctx, "controllers", "noHash")
	if err != nil {
		r.Check("Danh sách tủ đèn", "fail", "%v", err)
		return nil, false
	}
	r.layer = l
	return l, true
}

var controllerColumns = []string{"controllerid", "roadsideunitid", "intersectionid", "controllerexternalcode", "title",
	"controllerstatus", "controllerstatusid", "roadsideunitstatus", "controlleroperationmode", "controlleroperationmodeid",
	"controllerplan", "roadsideunitplan", "activealarms", "highesterrorseverity", "areaid", "controllertype", "hashid"}

func controllerRow(f *its.Feature) []string {
	row := make([]string, 0, len(controllerColumns)+2)
	for _, k := range controllerColumns {
		row = append(row, f.Str(k))
	}
	lat, lon, ok := f.LatLon()
	if !ok {
		return append(row, "", "")
	}
	return append(row, strconv.FormatFloat(lat, 'f', 6, 64), strconv.FormatFloat(lon, 'f', 6, 64))
}

func distribution(fs []its.Feature, key string) string {
	n := map[string]int{}
	for i := range fs {
		v := fs[i].Str(key)
		if v == "" {
			v = "(trống)"
		}
		n[v]++
	}
	keys := make([]string, 0, len(n))
	for k := range n {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(a, b int) bool { return n[keys[a]] > n[keys[b]] || (n[keys[a]] == n[keys[b]] && keys[a] < keys[b]) })
	var out []string
	for i, k := range keys {
		if i == 12 {
			out = append(out, "…")
			break
		}
		out = append(out, fmt.Sprintf("%s: %d", k, n[k]))
	}
	return strings.Join(out, " · ")
}

func omniaLayers(r *Run) {
	l, ok := r.controllers()
	if !ok {
		return
	}
	o := r.omnia
	if len(l.Features) == 0 {
		// Keep what was received, and the page after login, to find out why.
		r.Check("Danh sách tủ đèn", "fail", "máy chủ trả lớp rỗng (đã lưu phản hồi và trang sau đăng nhập để tìm nguyên nhân)")
		r.SaveText("phan_hoi_lop_rong.txt", string(l.Raw))
		r.SaveText("trang_sau_dang_nhap.html", string(o.Landing))
	} else {
		r.Check("Danh sách tủ đèn", "ok", "%d tủ", len(l.Features))
	}
	r.expect("Số tủ", len(l.Features), 455)
	rows := [][]string{}
	mismatch, noPos := 0, 0
	for i := range l.Features {
		f := &l.Features[i]
		rows = append(rows, controllerRow(f))
		if f.Str("intersectionid") != f.Str("roadsideunitid") {
			mismatch++
		}
		if _, _, ok := f.LatLon(); !ok {
			noPos++
		}
	}
	r.SaveCSV("tu_den.csv", append(slices.Clone(controllerColumns), "lat", "lon"), rows)
	if len(l.Features) > 0 {
		r.Check("Trạng thái tủ", "ok", "%s", distribution(l.Features, "controllerstatus"))
		r.Check("Chế độ vận hành", "ok", "%s", distribution(l.Features, "controlleroperationmode"))
		r.Check("Kết nối RSU", "ok", "%s", distribution(l.Features, "roadsideunitstatus"))
		r.Check("Tủ có intersectionid khác roadsideunitid", "ok", "%d tủ (phải tra nhánh vào theo intersectionid; tài liệu ghi 58)", mismatch)
	}
	if noPos > 0 {
		r.Check("Tủ không có tọa độ", "warn", "%d tủ", noPos)
	}
	if len(l.Features) > 0 {
		r.SaveJSON("mau_tu_den.json", l.Features[:min(3, len(l.Features))])
	}

	again, err := o.Layer(r.ctx, "controllers", l.HashAllData)
	if err != nil {
		r.Check("Cập nhật theo hash", "fail", "%v", err)
	} else if !again.IsChanged() {
		r.Check("Cập nhật theo hash", "ok", "không đổi → máy chủ trả changed=false (%d đối tượng)", len(again.Features))
	} else {
		r.Check("Cập nhật theo hash", "ok", "đã có thay đổi giữa 2 lần gọi (%d đối tượng)", len(again.Features))
	}
	for _, layer := range []string{"roadsideunits", "detectionunits", "cameras", "variablemessagesigns"} {
		x, err := o.Layer(r.ctx, layer, "noHash")
		if err != nil {
			r.Check("Lớp "+layer, "fail", "%v", err)
			continue
		}
		status := "ok"
		if len(x.Features) == 0 {
			status = "warn"
		}
		r.Check("Lớp "+layer, status, "%d đối tượng", len(x.Features))
		if layer == "detectionunits" {
			r.expect("Số thiết bị dò xe trên Omnia", len(x.Features), 400)
		}
		if len(x.Features) > 0 {
			r.SaveJSON("mau_"+layer+".json", x.Features[:min(3, len(x.Features))])
		}
	}
}

// fallbackController is the worked example of the specification.
const fallbackController = 7008

// pickController returns the requested id, or a healthy centralised controller.
func (r *Run) pickController(want string) (id, intersection int, ok bool) {
	l, ok := r.controllers()
	if !ok {
		return 0, 0, false
	}
	if len(l.Features) == 0 {
		// The map is empty but one controller can still be read by its number.
		id, err := strconv.Atoi(want)
		if err != nil {
			id = fallbackController
		}
		r.Check("Tủ được thử", "warn", "%d — danh sách tủ rỗng nên thử theo mã, bỏ qua phần tra nút giao", id)
		return id, 0, true
	}
	var fallback *its.Feature
	for i := range l.Features {
		f := &l.Features[i]
		match := want != "" && f.Str("controllerid") == want
		if match || (want == "" && f.Str("controllerstatusid") == "1" && f.Str("controlleroperationmodeid") == "6") {
			fallback = f
			break
		}
		if want == "" && fallback == nil {
			fallback = f
		}
	}
	if fallback == nil {
		r.Check("Chọn tủ", "fail", "không thấy tủ %q trong danh sách", want)
		return 0, 0, false
	}
	id, _ = strconv.Atoi(fallback.Str("controllerid"))
	intersection, _ = strconv.Atoi(fallback.Str("intersectionid"))
	r.Check("Tủ được thử", "ok", "%d — %s", id, fallback.Str("title"))
	return id, intersection, true
}

func omniaController(r *Run) {
	id, iid, ok := r.pickController(r.job.Params["controllerId"])
	if !ok {
		return
	}
	o := r.omnia
	el, port, scripts, err := o.GroupStatus(r.ctx, id)
	if err != nil {
		r.Check("Cấu hình nhóm đèn", "fail", "%v", err)
	} else if len(el) == 0 {
		r.Check("Cấu hình nhóm đèn", "fail", "không đọc được _vElements (xem file cau_hinh_tu.txt)")
	} else {
		var sg []string
		for _, e := range el {
			if e.Type == "SG" {
				sg = append(sg, e.Description)
			}
		}
		r.Check("Cấu hình nhóm đèn", "ok", "%d phần tử; nhóm đèn: %s; cổng WS %d", len(el), strings.Join(sg, ", "), port)
		r.SaveJSON("nhom_den.json", el)
	}
	r.SaveText("cau_hinh_tu.txt", scripts)
	st, err := o.ControllerStatus(r.ctx, id)
	r.Result("Trạng thái tóm tắt", err, "%s", strings.Join(st, " | "))
	if iid == 0 {
		return
	}
	mv, bad, err := o.Movements(r.ctx, iid)
	if r.Result("Nhánh vào UTOPIA", err, "%d nhánh (%d dòng không đọc được)", len(mv), bad) {
		r.SaveJSON("nhanh_vao.json", mv)
	}
	sgl, err := o.SignalGroups(r.ctx, iid)
	if r.Result("Danh sách pha của nút", err, "đã lưu") {
		r.SaveRaw("pha_cua_nut.json", sgl)
	}
}

func omniaLive(r *Run) {
	seconds, _ := strconv.Atoi(r.job.Params["seconds"])
	seconds = max(5, min(seconds, 600))
	ids := splitList(r.job.Params["controllerIds"], 5)
	if len(ids) == 0 {
		ids = []string{""}
	}
	for _, want := range ids {
		id, _, ok := r.pickController(want)
		if !ok {
			continue
		}
		o := r.omnia
		el, port, _, err := o.GroupStatus(r.ctx, id)
		if err != nil {
			r.Check(fmt.Sprintf("Pha đèn tủ %d", id), "fail", "%v", err)
			continue
		}
		names := map[int]string{}
		for _, e := range el {
			if e.Type == "SG" {
				names[e.ID] = e.Description
			}
		}
		r.Progress("Đang ghi pha đèn tủ %d trong %d giây…", id, seconds)
		res, err := o.Record(r.ctx, id, port, time.Duration(seconds)*time.Second)
		title := fmt.Sprintf("Pha đèn trực tiếp tủ %d", id)
		if err != nil {
			r.Check(title, "fail", "%v", err)
		}
		if res == nil {
			continue
		}
		r.SaveJSON(fmt.Sprintf("goi_tin_%d.json", id), res.RawSamples)
		if len(res.Frames) == 0 {
			r.Check(title, "fail", "không nhận được bản tin trạng thái (số gói theo MessageId: %v)", res.Messages)
			continue
		}
		var order []int
		for sg := range names {
			order = append(order, sg)
		}
		slices.Sort(order)
		header := []string{"thoi_gian", "phan_muoi_giay", "bo_dem_chu_ky", "do_dai_chu_ky", "plan", "stage", "che_do", "trang_thai"}
		for _, sg := range order {
			header = append(header, names[sg])
		}
		rows := [][]string{}
		for _, f := range res.Frames {
			row := []string{f.Time, strconv.Itoa(f.Deciseconds), strconv.Itoa(f.CycleCounter), strconv.Itoa(f.CycleLength),
				strconv.Itoa(f.PlanID), strconv.Itoa(f.Stage), strconv.Itoa(f.Mode), strconv.Itoa(f.Status)}
			byID := map[int]string{}
			for _, g := range f.SignalGroups {
				byID[g.ID] = g.Color
			}
			for _, sg := range order {
				row = append(row, byID[sg])
			}
			rows = append(rows, row)
		}
		r.SaveCSV(fmt.Sprintf("pha_den_%d.csv", id), header, rows)
		last := res.Frames[len(res.Frames)-1]
		var colors []string
		for _, g := range last.SignalGroups {
			if n, ok := names[g.ID]; ok {
				colors = append(colors, n+"="+g.Color)
			}
		}
		r.Check(title, "ok", "%d bản tin trong %d giây; chu kỳ %ds, plan %d, chế độ %d; cuối: %s",
			len(res.Frames), seconds, last.CycleLength, last.PlanID, last.Mode, strings.Join(colors, ", "))
		if !last.HasExtended {
			r.Check(title+" — phần mở rộng", "warn", "gói tin không có 8 byte chu kỳ/plan")
		}
	}
}

func omniaAlarms(r *Run) {
	o, ok := r.omniaOr()
	if !ok {
		return
	}
	since := time.Now().UTC().Add(-24 * time.Hour).Format("2006-01-02T15:04:05Z")
	for _, kind := range []string{"TrafficlightControllersAlarm", "DetectionUnitsAlarm", "CamerasAlarm", "VariableMessageSignsAlarm"} {
		b, err := o.Alarms(r.ctx, kind, since)
		if err != nil {
			r.Check(kind, "fail", "%v", err)
			continue
		}
		var list []map[string]any
		if len(bytes.TrimSpace(b)) == 0 {
			r.Check(kind, "ok", "0 cảnh báo (phản hồi rỗng)")
			continue
		}
		if json.Unmarshal(b, &list) != nil {
			r.Check(kind, "warn", "phản hồi không phải danh sách JSON (đã lưu mẫu)")
			r.SaveText(kind+".txt", string(b))
			continue
		}
		rows := [][]string{}
		for _, a := range list {
			f := its.Feature{Properties: a}
			rows = append(rows, []string{f.Str("DeviceCode"), f.Str("Description"), f.Str("Severity"), f.Str("StartTime")})
		}
		r.SaveCSV(kind+".csv", []string{"thiet_bi", "mo_ta", "muc_do", "bat_dau_UTC"}, rows)
		r.SaveRaw("mau_"+kind+".json", b)
		r.Check(kind, "ok", "%d cảnh báo", len(list))
	}
	for _, action := range []string{"getactivealarms", "getactivesystemalarms", "getnewevents"} {
		b, err := o.RealTime(r.ctx, action)
		detail := fmt.Sprintf("%d byte", len(b))
		// The reply is a JavaScript literal such as [{count:276}], not JSON.
		if m := reAlarmCount.FindSubmatch(b); m != nil {
			detail = string(m[1]) + " cảnh báo đang hiệu lực"
		}
		if r.Result("RealTime "+action, err, "%s", detail) {
			r.SaveRaw("realtime_"+action+".json", b)
		}
	}
	b, err := o.Strategies(r.ctx)
	if r.Result("Chiến lược điều phối", err, "đã lưu") {
		r.SaveRaw("chien_luoc.json", b)
		if rows := findRows(b); rows != nil {
			r.expect("Số chiến lược", len(rows), 28)
		}
	}
}

func omniaCorridors(r *Run) {
	o, ok := r.omniaOr()
	if !ok {
		return
	}
	b, err := o.TSD(r.ctx, "TSDSelectorHandler.ashx", url.Values{"objType": {"data"}, "start": {"0"}, "limit": {"200"}})
	if err != nil {
		r.Check("Danh sách tuyến TSD", "fail", "%v", err)
		return
	}
	r.SaveRaw("tsd_danh_sach.json", b)
	if len(bytes.TrimSpace(b)) == 0 {
		r.Check("Danh sách tuyến TSD", "fail", "máy chủ trả phản hồi rỗng")
	}
	var list map[string]any
	if json.Unmarshal(b, &list) == nil {
		items, _ := list["list"].([]any)
		rows := [][]string{}
		for _, it := range items {
			m, _ := it.(map[string]any)
			f := its.Feature{Properties: m}
			rows = append(rows, []string{f.Str("ConfigurationID"), f.Str("Description"), f.Str("DefaultSpeed"), f.Str("NumOfGroups"), f.Str("TotalDistance")})
		}
		r.SaveCSV("tsd_tuyen.csv", []string{"ma", "ten", "toc_do", "so_nut", "dai_m"}, rows)
		r.Check("Danh sách tuyến TSD", "ok", "%d cấu hình", len(rows))
		r.expect("Số cấu hình tuyến TSD", len(rows), 98)
	} else if len(bytes.TrimSpace(b)) > 0 {
		r.Check("Danh sách tuyến TSD", "warn", "phản hồi không đúng dạng JSON (đã lưu mẫu)")
	}
	r.corridors(o)
	id := r.job.Params["configurationId"]
	calls := []struct {
		name, handler, action, file string
	}{
		{"Thông tin tuyến", "TSDEditorHandler.ashx", "getconfdata", "tsd_thong_tin.json"},
		{"Các nút trên tuyến", "TSDEditorHandler.ashx", "getgroupsdata", "tsd_nut.json"},
		{"Khoảng cách tích lũy", "TSDViewerHandler.ashx", "getIntersections", "tsd_khoang_cach.json"},
		{"Lịch sử pha 1 giờ", "TSDViewerHandler.ashx", "getHistory", "tsd_lich_su.json"},
	}
	for _, c := range calls {
		q := url.Values{"action": {c.action}, "configurationId": {id}}
		if c.action == "getHistory" {
			// TSDViewer.js sends dates without zero padding.
			q.Set("startDate", time.Now().In(vnTime).Add(-time.Hour).Format("2006-1-2 15:4:5"))
		}
		b, err := o.TSD(r.ctx, c.handler, q)
		if r.Result(c.name, err, "%d byte", len(b)) {
			r.SaveRaw(c.file, b)
		}
	}
}

func omniaGraph(r *Run) {
	l, ok := r.controllers()
	if !ok {
		return
	}
	o := r.omnia
	known := map[int]bool{}
	type node struct{ ctrl, iid int }
	var nodes []node
	for i := range l.Features {
		c, _ := strconv.Atoi(l.Features[i].Str("controllerid"))
		iid, _ := strconv.Atoi(l.Features[i].Str("intersectionid"))
		known[c] = true
		if iid > 0 {
			nodes = append(nodes, node{c, iid})
		}
	}
	var (
		lock                                    sync.Mutex
		rows                                    [][]string
		done, failed, empty, mismatch, external int
		ghosts                                  = map[int]bool{}
		edges                                   = map[[2]int]bool{}
		wg                                      sync.WaitGroup
		ch                                      = make(chan node)
	)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := range ch {
				mv, _, err := o.Movements(r.ctx, n.iid)
				lock.Lock()
				done++
				switch {
				case err != nil:
					failed++
				case len(mv) == 0:
					empty++
				}
				for _, m := range mv {
					if m.To != n.ctrl {
						mismatch++
					}
					if m.From == 127 {
						external++
					} else {
						edges[[2]int{m.From, m.To}] = true
						if !known[m.From] {
							ghosts[m.From] = true
						}
					}
					rows = append(rows, []string{strconv.Itoa(m.From), strconv.Itoa(m.To), strconv.Itoa(m.Arm), strconv.Itoa(m.Sub), strconv.Itoa(m.ID), strconv.Itoa(n.iid)})
				}
				if done%25 == 0 {
					r.Progress("Đã hỏi %d/%d nút", done, len(nodes))
				}
				lock.Unlock()
			}
		}()
	}
	for _, n := range nodes {
		if r.ctx.Err() != nil {
			break
		}
		lock.Lock()
		stop := failed >= 20 && failed == done // nothing works: stop asking
		lock.Unlock()
		if stop {
			break
		}
		ch <- n
	}
	close(ch)
	wg.Wait()
	slices.SortFunc(rows, func(a, b []string) int { return strings.Compare(a[4], b[4]) })
	r.SaveCSV("utopia_canh.csv", []string{"tu_nut", "den_nut", "huong_arm", "thu_tu", "movement_id", "intersection_id"}, rows)
	status := "ok"
	if failed > 0 {
		status = "warn"
	}
	if failed == 0 && done == len(nodes) {
		r.expect("Số cạnh nội bộ UTOPIA", len(edges), 788)
		r.expect("Số nút không có nhánh vào", empty, 5)
	}
	r.Check("Đồ thị UTOPIA", status, "%d/%d nút đã hỏi, %d lỗi, %d nút rỗng; %d nhánh (%d từ ngoài vùng), %d cạnh nội bộ, %d nút ngoài danh mục, %d bản ghi lệch nút đến",
		done, len(nodes), failed, empty, len(rows), external, len(edges), len(ghosts), mismatch)
}

func collectControllers(r *Run) {
	interval, _ := strconv.Atoi(r.job.Params["interval"])
	minutes, _ := strconv.Atoi(r.job.Params["minutes"])
	interval, minutes = max(15, min(interval, 600)), max(1, min(minutes, 30))
	o, ok := r.omniaOr()
	if !ok {
		return
	}
	// What counts as a change; hashid also moves for cosmetic fields, so compare these.
	keys := []string{"controllerstatus", "roadsideunitstatus", "controlleroperationmode", "controllerplan", "roadsideunitplan", "activealarms"}
	last := map[string]string{}
	var rows [][]string
	hash, polls, failed := "noHash", 0, 0
	end := time.Now().Add(time.Duration(minutes) * time.Minute)
	for {
		l, err := o.Layer(r.ctx, "controllers", hash)
		polls++
		if err != nil {
			failed++
			if r.ctx.Err() == nil {
				r.Check(fmt.Sprintf("Lần lấy %d", polls), "fail", "%v", err)
			}
		} else {
			hash = l.HashAllData
			at := time.Now().In(vnTime).Format("2006-01-02 15:04:05")
			for i := range l.Features {
				f := &l.Features[i]
				id := f.Str("controllerid")
				vals := make([]string, len(keys))
				for k, key := range keys {
					vals[k] = f.Str(key)
				}
				sig := strings.Join(vals, "|")
				if old, seen := last[id]; !seen || old != sig {
					kind := "doi"
					if !seen {
						kind = "ban_dau"
					}
					last[id] = sig
					rows = append(rows, append([]string{at, kind, id, f.Str("title")}, vals...))
				}
			}
		}
		r.SaveCSV("lich_su_tu.csv", append([]string{"thoi_gian", "loai", "controllerid", "ten"}, keys...), rows)
		if failed >= 3 || !time.Now().Add(time.Duration(interval)*time.Second).Before(end) {
			break
		}
		r.Progress("Đã lấy %d lần, %d dòng; đợi %d giây", polls, len(rows), interval)
		select {
		case <-r.ctx.Done():
			return
		case <-time.After(time.Duration(interval) * time.Second):
		}
	}
	changes := 0
	for _, row := range rows {
		if row[1] == "doi" {
			changes++
		}
	}
	r.Check("Thu lịch sử tủ", "ok", "%d lần lấy (%d lỗi), %d tủ, %d lần đổi trạng thái", polls, failed, len(last), changes)
}
