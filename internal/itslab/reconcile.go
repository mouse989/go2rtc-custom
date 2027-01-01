package itslab

import (
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/AlexxIT/go2rtc/internal/its"
)

// omniaDU is one detection unit of the Omnia map layer.
type omniaDU struct {
	Code, Desc, Status, Zone string
	Lat, Lon                 float64
	used                     bool
}

// readDU finds code, description and status without relying on exact property
// names (the specification only gives example values).
func readDU(f *its.Feature) omniaDU {
	keys := make([]string, 0, len(f.Properties))
	for k := range f.Properties {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	d := omniaDU{}
	d.Lat, d.Lon, _ = f.LatLon()
	for _, k := range keys {
		v, low := f.Str(k), strings.ToLower(k)
		if d.Zone == "" {
			if z := zoneKey(v); z != "" {
				d.Zone, d.Desc = z, v
			}
		}
		if strings.Contains(low, "code") && reDU.MatchString(v) && (d.Code == "" || low == "code") {
			d.Code = padDU(v)
		}
		if strings.HasSuffix(low, "status") && v != "" && !isNumber(v) && (d.Status == "" || low == "status") {
			d.Status = v
		}
	}
	return d
}

func meters(lat1, lon1, lat2, lon2 float64) float64 {
	const rad = math.Pi / 180
	a := math.Sin((lat2 - lat1) * rad / 2)
	b := math.Sin((lon2 - lon1) * rad / 2)
	return 2 * 6371000 * math.Asin(math.Sqrt(a*a+math.Cos(lat1*rad)*math.Cos(lat2*rad)*b*b))
}

const maxDistance = 200 // metres, from the NeoosVDS specification

var reconcileColumns = []string{"vds_zone_id", "vds_doc_code", "detector_unit_id", "omnia_du_code", "omnia_du_desc", "so_lan_ho_so", "so_lan_neoosvds",
	"lat_ho_so", "lon_ho_so", "lat_neoosvds", "lon_neoosvds", "lat_omnia", "lon_omnia", "distance_m", "trang_thai_neoosvds", "trang_thai_omnia", "reconcile_status", "ghi_chu"}

func vdsReconcile(r *Run) {
	o, ok := r.omniaOr()
	if !ok {
		return
	}
	n, ok := r.vdsOr()
	if !ok {
		return
	}
	layer, err := o.Layer(r.ctx, "detectionunits", "noHash")
	if err != nil {
		r.Check("Thiết bị dò xe trên Omnia", "fail", "%v", err)
		return
	}
	if len(layer.Features) == 0 {
		r.Check("Đối soát VDS ↔ Omnia", "fail", "Omnia trả 0 thiết bị dò xe nên chưa đối soát được")
		return
	}
	zones, err := r.vdsZones(n)
	if err != nil {
		r.Check("Danh mục điểm đo", "fail", "%v", err)
		return
	}
	if len(layer.Features) > 0 {
		r.SaveJSON("mau_detectionunits.json", layer.Features[:min(5, len(layer.Features))])
	}
	var units []*omniaDU
	byCode, byZone := map[string]*omniaDU{}, map[string]*omniaDU{}
	noCode := 0
	for i := range layer.Features {
		d := readDU(&layer.Features[i])
		units = append(units, &d)
		if d.Code == "" {
			noCode++
		} else if byCode[d.Code] == nil {
			byCode[d.Code] = &d
		}
		if d.Zone != "" && byZone[d.Zone] == nil {
			byZone[d.Zone] = &d
		}
	}
	if noCode > 0 {
		r.Check("Mã thiết bị trên Omnia", "warn", "%d/%d thiết bị không đọc được mã 6 số (xem mau_detectionunits.json)", noCode, len(units))
	}

	list := loadList()
	if len(list) == 0 {
		r.Check("Danh mục đối soát", "warn", "chưa nạp file CSV: ghép theo quy tắc mã VDS_a.b.c → aabbcc")
	} else {
		r.Check("Danh mục đối soát", "ok", "%d dòng", len(list))
	}
	vds := map[string]vdsZone{}
	var order []string
	for _, x := range list {
		order = append(order, x.Zone)
	}
	inList := map[string]listRow{}
	for _, x := range list {
		inList[x.Zone] = x
	}
	for _, z := range zones {
		key := zoneKey(z.ID)
		if key == "" {
			continue
		}
		vds[key] = z
		if _, ok := inList[key]; !ok {
			order = append(order, key)
		}
	}

	count := map[string]int{}
	var rows [][]string
	laneDiff, drift := 0, 0
	coord := func(v float64) string {
		if v == 0 {
			return ""
		}
		return strconv.FormatFloat(v, 'f', 6, 64)
	}
	for _, zone := range order {
		x, listed := inList[zone]
		z, inVDS := vds[zone]
		du := x.DU
		if du == "" {
			du = duFromZone(zone)
		}
		byC, byZ := byCode[du], byZone[zone]
		d := byC
		if d == nil {
			d = byZ
		}
		var notes []string
		if len(list) > 0 && !listed {
			notes = append(notes, "không có trong danh mục")
		}
		distance := ""
		conflict := false
		if d != nil {
			d.used = true
			if byC != nil && byC.Zone != "" && byC.Zone != zone {
				conflict = true
				notes = append(notes, "mã "+du+" trên Omnia ghi "+byC.Zone)
			}
			if byZ != nil && byZ.Code != "" && byZ.Code != du {
				conflict = true
				byZ.used = true
				notes = append(notes, "Omnia ghi mã "+byZ.Code+" cho "+zone)
			}
			lat, _ := strconv.ParseFloat(x.Lat, 64)
			lon, _ := strconv.ParseFloat(x.Lon, 64)
			if lat == 0 || lon == 0 {
				lat, lon = z.Lat, z.Lng
			}
			if lat != 0 && d.Lat != 0 {
				m := meters(lat, lon, d.Lat, d.Lon)
				distance = strconv.Itoa(int(math.Round(m)))
				if m >= maxDistance {
					conflict = true
					notes = append(notes, "tọa độ lệch "+distance+" m")
				}
			}
		} else {
			d = &omniaDU{}
		}
		neoLanes := ""
		if inVDS {
			neoLanes = strconv.Itoa(z.Lanes)
			if x.Lanes != "" && x.Lanes != neoLanes {
				laneDiff++
				notes = append(notes, "số làn khác nhau")
			}
		}
		state := "AUTO_MATCHED"
		switch {
		case conflict:
			state = "CONFLICT"
		case d.Code == "" && d.Zone == "" && !inVDS:
			state = "HO_SO_ONLY"
		case d.Code == "" && d.Zone == "":
			state = "NEOVDS_ONLY"
		case !inVDS:
			state = "OMNIA_ONLY"
		}
		count[state]++
		if inVDS && d.Status != "" && (z.Status == "running") != strings.EqualFold(d.Status, "Up") {
			drift++
		}
		rows = append(rows, []string{zone, x.DocCode, du, d.Code, d.Desc, x.Lanes, neoLanes, x.Lat, x.Lon, coord(z.Lat), coord(z.Lng),
			coord(d.Lat), coord(d.Lon), distance, z.Status, d.Status, state, strings.Join(notes, "; ")})
	}
	// Detection units that no zone claimed.
	for _, d := range units {
		if d.used {
			continue
		}
		count["OMNIA_ONLY"]++
		rows = append(rows, []string{d.Zone, "", "", d.Code, d.Desc, "", "", "", "", "", "", coord(d.Lat), coord(d.Lon), "", "", d.Status, "OMNIA_ONLY", ""})
	}
	r.SaveCSV("doi_soat_vds_du.csv", reconcileColumns, rows)
	status := "ok"
	if count["CONFLICT"] > 0 || count["AUTO_MATCHED"] == 0 {
		status = "warn"
	}
	r.Check("Đối soát VDS ↔ Omnia", status, "khớp %d · lệch %d · chỉ NeoosVDS %d · chỉ Omnia %d · chỉ trong hồ sơ %d",
		count["AUTO_MATCHED"], count["CONFLICT"], count["NEOVDS_ONLY"], count["OMNIA_ONLY"], count["HO_SO_ONLY"])
	if laneDiff > 0 {
		r.Check("Số làn hồ sơ so với NeoosVDS", "warn", "%d điểm khác nhau (xem cột so_lan_*)", laneDiff)
	}
	if drift > 0 {
		r.Check("Trạng thái hai hệ thống", "warn", "%d điểm một bên chạy, bên kia không", drift)
	}
}

// vdsNetwork reads the last hour of vehicle counts for every zone, ten at a time.
func vdsNetwork(r *Run) {
	n, ok := r.vdsOr()
	if !ok {
		return
	}
	zones, err := r.vdsZones(n)
	if err != nil {
		r.Check("Danh mục điểm đo", "fail", "%v", err)
		return
	}
	var running []vdsZone
	for _, z := range zones {
		if z.Status == "running" {
			running = append(running, z)
		}
	}
	if len(running) > 0 && !r.chartDetail(n, running) {
		return
	}
	totals := map[string]*[4]float64{}
	failed, noID := 0, 0
	const batch = 10
	for i := 0; i < len(zones) && r.ctx.Err() == nil; i += batch {
		part := zones[i:min(i+batch, len(zones))]
		filters := make([]its.ZoneFilter, len(part))
		for k, z := range part {
			filters[k] = its.ZoneFilter{ZoneID: z.ID, Lanes: its.Lanes(z.Lanes)}
		}
		r.Progress("Điểm %d–%d/%d", i+1, i+len(part), len(zones))
		b, err := n.Chart(r.ctx, "vehicle-chart", filters)
		var series []chartSeries
		if err == nil {
			_, series, err = parseChart(b)
		}
		if err != nil {
			if failed == 0 {
				r.Check("Lưu lượng theo lô", "fail", "%v", err)
			}
			if failed++; failed >= 3 && len(totals) == 0 {
				return
			}
			continue
		}
		for _, s := range series {
			v := slices.Index(vehicleNames, s.Name)
			if s.ID == "" || v < 0 {
				noID++
				continue
			}
			if totals[s.ID] == nil {
				totals[s.ID] = &[4]float64{}
			}
			for _, x := range s.Values {
				totals[s.ID][v] += x
			}
		}
	}
	if noID > 0 {
		r.Check("Lưu lượng theo lô", "warn", "%d chuỗi không có mã điểm", noID)
	}
	var rows [][]string
	var zero []string
	withData := 0
	for _, z := range zones {
		t, have := totals[z.ID]
		flag, cells := "", []string{"", "", "", "", ""}
		if have {
			withData++
			sum := t[0] + t[1] + t[2] + t[3]
			cells = []string{ftoa(t[0]), ftoa(t[1]), ftoa(t[2]), ftoa(t[3]), ftoa(sum)}
			if sum == 0 && z.Status == "running" && z.AgeSec <= 600 {
				flag = "ZERO_FLOW_WARNING"
				zero = append(zero, z.ID)
			}
		}
		rows = append(rows, append(append([]string{z.ID, z.Name, z.Status, strconv.Itoa(z.AgeSec), strconv.Itoa(z.Lanes)}, cells...), flag))
	}
	r.SaveCSV("vds_toan_mang_1h.csv", []string{"ma", "ten", "trang_thai", "tre_giay", "so_lan", "xe_may", "o_to_con", "o_to_khach", "o_to_tai", "tong", "canh_bao"}, rows)
	status := "ok"
	if failed > 0 || withData < len(zones) {
		status = "warn"
	}
	r.Check("Quét toàn mạng 60 phút", status, "%d/%d điểm có dữ liệu, %d lô lỗi", withData, len(zones), failed)
	if len(zero) > 0 {
		r.Check("ZERO_FLOW (đang chạy nhưng 0 xe)", "warn", "%d điểm: %s", len(zero), strings.Join(zero[:min(len(zero), 20)], ", "))
	}
}
