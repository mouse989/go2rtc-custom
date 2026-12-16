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

type roadNeed struct{ region, desc string }

func roadGeomKey(region, description string) string { return region + "\x01" + description }

func joinResultPoints(fr flowResult) [][2]float64 {
	var pts [][2]float64
	for _, lk := range fr.Links {
		pts = append(pts, lk.Points...)
	}
	return pts
}

func listFlowRoadGeometries(from, to time.Time) (*FlowRoadGeometries, error) {
	if err := validateHistoryRange(from, to); err != nil {
		return nil, err
	}
	out := &FlowRoadGeometries{Roads: []FlowRoadGeometry{}}
	if flowCaptureDB == nil {
		return out, nil
	}
	rows, err := flowCaptureDB.Query(`
		SELECT fsc.region_name, fs.description, MAX(fsc.id)
		FROM flow_segments fs
		JOIN flow_scans fsc ON fsc.id = fs.scan_id
		WHERE fsc.scanned_at >= ? AND fsc.scanned_at <= ? AND fs.sub_index = -1 AND fs.description != ''
		GROUP BY fsc.region_name, fs.description
	`, from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, fmt.Errorf("query flow_segments: %w", err)
	}
	needed := map[string]roadNeed{} // key -> road still without geometry
	scanOf := map[string]int64{}    // key -> latest scan containing it
	allKeys := []string{}
	for rows.Next() {
		var n roadNeed
		var scanID int64
		if err := rows.Scan(&n.region, &n.desc, &scanID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan road geometry row: %w", err)
		}
		k := roadGeomKey(n.region, n.desc)
		allKeys = append(allKeys, k)
		scanOf[k] = scanID
		needed[k] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	found := map[string][][2]float64{}
	roadGeomMu.Lock()
	for k := range needed {
		if pts, ok := roadGeomCache[k]; ok {
			found[k] = pts
			delete(needed, k)
		}
	}
	roadGeomMu.Unlock()

	parsedScans := 0
	for len(needed) > 0 {
		// Scan covering the most still-needed roads (by "latest scan" membership).
		count := map[int64]int{}
		for k := range needed {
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
		if parsedScans >= maxRoadGeomScansPerRequest {
			out.Partial = true
			break
		}
		id := ids[0]
		parsedScans++
		resolved := resolveRoadsFromScan(id, needed, found)
		if !resolved {
			// Unreadable scan: drop its claim so we don't loop on it forever.
			for k := range needed {
				if scanOf[k] == id {
					delete(needed, k)
				}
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

	for _, k := range allKeys {
		pts, ok := found[k]
		if !ok {
			out.Missing++
			continue
		}
		var region, desc string
		for i := 0; i < len(k); i++ {
			if k[i] == 1 {
				region, desc = k[:i], k[i+1:]
				break
			}
		}
		out.Roads = append(out.Roads, FlowRoadGeometry{RegionName: region, Description: desc, Points: pts})
	}
	sort.Slice(out.Roads, func(i, j int) bool {
		if out.Roads[i].RegionName != out.Roads[j].RegionName {
			return out.Roads[i].RegionName < out.Roads[j].RegionName
		}
		return out.Roads[i].Description < out.Roads[j].Description
	})
	return out, nil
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
		if fr.Description == "" {
			continue
		}
		k := roadGeomKey(meta.RegionName, fr.Description)
		if _, want := needed[k]; !want {
			continue
		}
		pts := joinResultPoints(fr)
		if len(pts) < 2 {
			continue
		}
		found[k] = pts
		delete(needed, k)
	}
	return true
}
