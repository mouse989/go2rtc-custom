package traffic

// flow_road_geometry.go — hình học của TẤT CẢ tuyến có tên xuất hiện trong
// một khoảng ngày, cho bản đồ ở mục "Thống kê giờ ùn tắc theo tuyến đường"
// của www/flowcapture.html.
//
// Danh sách tuyến (listFlowRoads) gom mọi tuyến thấy trong cả khoảng ngày,
// nhưng một lần quét chỉ chứa 1 phần các tuyến — nên chỉ vẽ lần quét mới
// nhất sẽ thiếu rất nhiều tuyến. Ở đây mỗi tuyến lấy hình học từ lần quét
// GẦN NHẤT trong khoảng có chứa nó. Parse raw_json tốn kém nên:
//   - gom theo lần quét và duyệt lần quét phủ được nhiều tuyến nhất trước
//     (mỗi lần parse đánh dấu mọi tuyến cần tìm có trong đó);
//   - kết quả được cache theo (vùng, tên đường) — hình học tuyến gần như
//     không đổi giữa các lần quét;
//   - mỗi request parse tối đa maxRoadGeomScansPerRequest lần quét, phần còn
//     lại báo Partial để trang gọi lại (lần sau đã có cache nên đi tiếp).

import (
	"fmt"
	"sort"
	"sync"
	"time"
)

const (
	maxRoadGeomScansPerRequest = 120
	maxRoadGeomCacheEntries    = 20000
)

// FlowRoadGeometry is one road's polyline ([lat,lng], all links joined in order).
type FlowRoadGeometry struct {
	RegionName  string       `json:"regionName"`
	Description string       `json:"description"`
	FirstLat    float64      `json:"firstLat"`
	FirstLng    float64      `json:"firstLng"`
	Points      [][2]float64 `json:"points"`
}

// FlowRoadGeometries is listFlowRoadGeometries' result.
type FlowRoadGeometries struct {
	Roads   []FlowRoadGeometry `json:"roads"`
	Missing int                `json:"missing"` // roads in range whose geometry wasn't resolved (yet)
	Partial bool               `json:"partial"` // true when the per-request scan budget ran out — call again
}

var (
	roadGeomMu    sync.Mutex
	roadGeomCache = map[string][][2]float64{}
)

// roadNeed is one road section's identity: (region, description, first
// point rounded to 5 decimals) — see FlowRoadOption.
type roadNeed struct {
	region, desc string
	lat, lng     float64
}

func roadGeomKey(region, description string, lat, lng float64) string {
	return fmt.Sprintf("%s\x01%s\x01%.5f\x01%.5f", region, description, roundCoord(lat), roundCoord(lng))
}

func joinResultPoints(fr flowResult) [][2]float64 {
	var pts [][2]float64
	for _, lk := range fr.Links {
		pts = append(pts, lk.Points...)
	}
	return pts
}

func listFlowRoadGeometries(from, to time.Time, levels []string) (*FlowRoadGeometries, error) {
	if err := validateHistoryRange(from, to); err != nil {
		return nil, err
	}
	out := &FlowRoadGeometries{Roads: []FlowRoadGeometry{}}
	if flowCaptureDB == nil {
		return out, nil
	}
	// Same level filter as listFlowRoads so the map shows exactly the roads
	// the picker lists.
	levels = normalizeLevels(levels)
	hit, hitArgs := levelHitExpr(levels)
	having := ""
	var args []any
	args = append(args, from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339))
	if len(levels) > 0 {
		having = "HAVING SUM(CASE WHEN " + hit + " THEN 1 ELSE 0 END) > 0"
		args = append(args, hitArgs...)
	}
	rows, err := flowCaptureDB.Query(`
		SELECT fsc.region_name, fs.description, ROUND(fs.first_lat, 5), ROUND(fs.first_lng, 5), MAX(fsc.id)
		FROM flow_segments fs
		JOIN flow_scans fsc ON fsc.id = fs.scan_id
		WHERE fsc.scanned_at >= ? AND fsc.scanned_at <= ? AND fs.sub_index = -1
		  AND fs.first_lat IS NOT NULL AND fs.first_lng IS NOT NULL
		GROUP BY fsc.region_name, fs.description, ROUND(fs.first_lat, 5), ROUND(fs.first_lng, 5)
		`+having, args...)
	if err != nil {
		return nil, fmt.Errorf("query flow_segments: %w", err)
	}
	needed := map[string]roadNeed{} // key -> road still without geometry
	scanOf := map[string]int64{}    // key -> latest scan containing it
	allKeys := []string{}
	identity := map[string]roadNeed{}
	for rows.Next() {
		var n roadNeed
		var scanID int64
		if err := rows.Scan(&n.region, &n.desc, &n.lat, &n.lng, &scanID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan road geometry row: %w", err)
		}
		k := roadGeomKey(n.region, n.desc, n.lat, n.lng)
		allKeys = append(allKeys, k)
		identity[k] = n
		scanOf[k] = scanID
		needed[k] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	found, partial := resolveRoadGeometries(needed, scanOf, maxRoadGeomScansPerRequest)
	out.Partial = partial

	for _, k := range allKeys {
		pts, ok := found[k]
		if !ok {
			out.Missing++
			continue
		}
		n := identity[k]
		out.Roads = append(out.Roads, FlowRoadGeometry{RegionName: n.region, Description: n.desc, FirstLat: n.lat, FirstLng: n.lng, Points: pts})
	}
	sort.Slice(out.Roads, func(i, j int) bool {
		if out.Roads[i].RegionName != out.Roads[j].RegionName {
			return out.Roads[i].RegionName < out.Roads[j].RegionName
		}
		if out.Roads[i].Description != out.Roads[j].Description {
			return out.Roads[i].Description < out.Roads[j].Description
		}
		if out.Roads[i].FirstLat != out.Roads[j].FirstLat {
			return out.Roads[i].FirstLat < out.Roads[j].FirstLat
		}
		return out.Roads[i].FirstLng < out.Roads[j].FirstLng
	})
	return out, nil
}

// resolveRoadGeometries finds the polyline of every road in needed (key →
// identity; scanOf: key → a recent scan that contains it). Cached roads cost
// nothing; the rest are read by parsing scans, the one covering the most
// still-missing roads first, at most budget scans. Roads whose scan was
// unreadable (or didn't contain them) are simply absent from the result;
// partial reports that the budget ran out with roads still unresolved.
func resolveRoadGeometries(needed map[string]roadNeed, scanOf map[string]int64, budget int) (found map[string][][2]float64, partial bool) {
	found = map[string][][2]float64{}
	pending := make(map[string]roadNeed, len(needed))
	for k, n := range needed {
		pending[k] = n
	}
	roadGeomMu.Lock()
	for k := range pending {
		if pts, ok := roadGeomCache[k]; ok {
			found[k] = pts
			delete(pending, k)
		}
	}
	roadGeomMu.Unlock()

	parsedScans := 0
	for len(pending) > 0 {
		// Scan covering the most still-needed roads (by "latest scan" membership).
		count := map[int64]int{}
		for k := range pending {
			count[scanOf[k]]++
		}
		ids := make([]int64, 0, len(count))
		for id := range count {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool {
			if count[ids[i]] != count[ids[j]] {
				return count[ids[i]] > count[ids[j]]
			}
			return ids[i] > ids[j]
		})
		if parsedScans >= budget {
			partial = true
			break
		}
		id := ids[0]
		parsedScans++
		resolveRoadsFromScan(id, pending, found)
		// Whatever this scan was supposed to supply but didn't (unreadable
		// scan, or the road is simply not in its raw_json) is missing —
		// drop the claim so we never retry the same scan.
		for k := range pending {
			if scanOf[k] == id {
				delete(pending, k)
			}
		}
	}

	roadGeomMu.Lock()
	if len(roadGeomCache) > maxRoadGeomCacheEntries {
		roadGeomCache = map[string][][2]float64{}
	}
	for k, pts := range found {
		roadGeomCache[k] = pts
	}
	roadGeomMu.Unlock()
	return found, partial
}

// resolveRoadsFromScan parses one scan and moves every still-needed road it
// contains from needed into found. Reports false when the scan couldn't be
// read/parsed.
func resolveRoadsFromScan(scanID int64, needed map[string]roadNeed, found map[string][][2]float64) bool {
	meta, err := getFlowScan(scanID)
	if err != nil {
		return false
	}
	raw, err := rawFlowScanJSON(scanID)
	if err != nil {
		return false
	}
	parsed, _, err := parseFlowResults([]byte(raw))
	if err != nil {
		return false
	}
	for _, fr := range parsed {
		pts := joinResultPoints(fr)
		// Same first point recordFlowScan stores in first_lat/first_lng:
		// the first point of the FIRST link.
		if len(pts) < 2 || len(fr.Links) == 0 || len(fr.Links[0].Points) == 0 {
			continue
		}
		first := fr.Links[0].Points[0]
		k := roadGeomKey(meta.RegionName, fr.Description, first[0], first[1])
		if _, want := needed[k]; !want {
			continue
		}
		found[k] = pts
		delete(needed, k)
	}
	return true
}
