package itslab

// The reconciliation list (NeoosVDS zone ↔ DetectorUnitID) is data about the city's
// equipment: the administrator uploads it, it stays on the server next to the
// configuration, and it is never part of the source code.

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/AlexxIT/go2rtc/internal/its"
)

// Only these columns are kept; anything else in the upload (an IP column, say) is dropped.
var listColumns = []string{"NeoosVds_ZoneID", "Ma_VDS_Ho_So", "DetectorUnitID", "So_Lan", "Ten_Trong_Ho_So", "Lat", "Lon", "Trang_Thai_Doi_Soat", "Ghi_Chu_Van_Hanh"}

type listRow struct {
	Zone, DocCode, DU, Lanes, Name, Lat, Lon, State, Note string
}

func (x listRow) record() []string {
	return []string{x.Zone, x.DocCode, x.DU, x.Lanes, x.Name, x.Lat, x.Lon, x.State, x.Note}
}

var (
	reZone = regexp.MustCompile(`(?i)VDS[_ ]*(\d{1,2})\.(\d{1,2})\.(\d{1,2})`)
	reDU   = regexp.MustCompile(`^\d{5,6}$`)
)

// zoneKey normalises "VDS 9.10.14" / "DU VDS 9.10.14" to "VDS_9.10.14".
func zoneKey(s string) string {
	m := reZone.FindStringSubmatch(s)
	if m == nil {
		return ""
	}
	a, _ := strconv.Atoi(m[1])
	b, _ := strconv.Atoi(m[2])
	c, _ := strconv.Atoi(m[3])
	return fmt.Sprintf("VDS_%d.%d.%d", a, b, c)
}

// duFromZone applies the naming rule: VDS_9.10.14 → 091014.
func duFromZone(zone string) string {
	m := reZone.FindStringSubmatch(zone)
	if m == nil {
		return ""
	}
	a, _ := strconv.Atoi(m[1])
	b, _ := strconv.Atoi(m[2])
	c, _ := strconv.Atoi(m[3])
	return fmt.Sprintf("%02d%02d%02d", a, b, c)
}

// padDU restores the leading zero Excel removes.
func padDU(s string) string {
	s = strings.TrimSpace(s)
	if len(s) == 5 && reDU.MatchString(s) {
		return "0" + s
	}
	return s
}

func parseList(text string) (rows []listRow, skipped int, err error) {
	text = strings.TrimPrefix(text, "\uFEFF")
	first, _, _ := strings.Cut(text, "\n")
	rd := csv.NewReader(strings.NewReader(text))
	rd.FieldsPerRecord = -1
	if strings.Count(first, ";") > strings.Count(first, ",") {
		rd.Comma = ';'
	}
	all, err := rd.ReadAll()
	if err != nil || len(all) < 2 {
		return nil, 0, errors.New("không đọc được CSV")
	}
	col := map[string]int{}
	for i, h := range all[0] {
		col[strings.ToLower(strings.TrimSpace(h))] = i
	}
	for _, need := range []string{"NeoosVds_ZoneID", "DetectorUnitID"} {
		if _, ok := col[strings.ToLower(need)]; !ok {
			return nil, 0, fmt.Errorf("thiếu cột %s", need)
		}
	}
	seen := map[string]bool{}
	for _, rec := range all[1:] {
		get := func(name string) string {
			i, ok := col[strings.ToLower(name)]
			if !ok || i >= len(rec) {
				return ""
			}
			return strings.TrimSpace(rec[i])
		}
		x := listRow{Zone: zoneKey(get("NeoosVds_ZoneID")), DocCode: get("Ma_VDS_Ho_So"), DU: padDU(get("DetectorUnitID")),
			Lanes: get("So_Lan"), Name: get("Ten_Trong_Ho_So"), Lat: strings.ReplaceAll(get("Lat"), ",", "."),
			Lon: strings.ReplaceAll(get("Lon"), ",", "."), State: get("Trang_Thai_Doi_Soat"), Note: get("Ghi_Chu_Van_Hanh")}
		if x.Zone == "" || seen[x.Zone] || (x.DU != "" && !reDU.MatchString(x.DU)) {
			if strings.Join(rec, "") != "" {
				skipped++
			}
			continue
		}
		seen[x.Zone] = true
		rows = append(rows, x)
	}
	if len(rows) == 0 {
		return nil, skipped, errors.New("không có dòng hợp lệ nào")
	}
	return rows, skipped, nil
}

func listFile() string { return filepath.Join(baseDir(), "itslab_vds_du.csv") }

func loadList() []listRow {
	b, err := os.ReadFile(listFile())
	if err != nil {
		return nil
	}
	rows, _, _ := parseList(string(b))
	return rows
}

// GET /api/itslab/vdslist → count; POST {data: base64 of the file} → replace; DELETE → remove.
func handleList(w http.ResponseWriter, req *http.Request) {
	switch req.Method {
	case http.MethodGet:
		writeJSON(w, map[string]int{"rows": len(loadList())})
	case http.MethodPost:
		var in struct {
			Data []byte `json:"data"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 2<<20)).Decode(&in); err != nil {
			http.Error(w, "file quá lớn hoặc không hợp lệ", http.StatusBadRequest)
			return
		}
		rows, skipped, err := parseList(its.DecodeText(in.Data))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var b bytes.Buffer
		b.WriteString("\uFEFF")
		cw := csv.NewWriter(&b)
		_ = cw.Write(listColumns)
		for _, x := range rows {
			_ = cw.Write(x.record())
		}
		cw.Flush()
		if err := os.WriteFile(listFile(), b.Bytes(), 0600); err != nil {
			http.Error(w, "không lưu được: "+err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]int{"rows": len(rows), "skipped": skipped})
	case http.MethodDelete:
		if err := os.Remove(listFile()); err != nil && !os.IsNotExist(err) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]int{"rows": 0})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
