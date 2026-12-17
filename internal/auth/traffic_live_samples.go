package auth

// traffic_live_samples.go — admin-only "Tải tile mẫu" tool: fetches a few
// real Live Traffic tiles from VietMap (the same allow-listed upstream call
// the tile proxy makes) and saves them — together with the response headers
// — to disk on the server, so their real structure/size/cache behaviour can
// be inspected before designing any history storage. Nothing is stored
// anywhere except <config dir>/traffic_live_samples/<timestamp>/; the API
// key is never written to a file, a response or a log (errors are redacted).

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/AlexxIT/go2rtc/internal/app"
)

const (
	trafficLiveSamplesPath = "/api/traffic-live-samples"
	maxSampleTiles         = 8
	maxSampleRuns          = 10 // older sample folders are pruned
)

// defaultSampleTiles: central Ho Chi Minh City at zoom 12 / 14 / 16
// (14/13048/7699 is the tile the existing tests already use).
var defaultSampleTiles = []string{"12/3262/1924", "14/13048/7699", "16/52192/30796"}

type sampleTileResult struct {
	Tile         string            `json:"tile"`
	Status       int               `json:"status"`
	WireBytes    int               `json:"wireBytes"`              // bytes as sent by the server (gzip if it compressed)
	DecodedBytes int               `json:"decodedBytes,omitempty"` // after gunzip == the .pbf file size
	Gzipped      bool              `json:"gzipped"`
	File         string            `json:"file,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
	Error        string            `json:"error,omitempty"`
}

type sampleRun struct {
	Name  string             `json:"name"` // folder name (timestamp)
	Dir   string             `json:"dir"`  // absolute folder on the server
	Tiles []sampleTileResult `json:"tiles"`
}

func trafficLiveSamplesRoot() string {
	if app.ConfigPath != "" {
		return filepath.Join(filepath.Dir(app.ConfigPath), "traffic_live_samples")
	}
	return "traffic_live_samples"
}

// redactAPIKey removes the API key from an error text: net/http puts the
// whole request URL (api_key= included) into its errors.
func redactAPIKey(err error, key string) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if key != "" {
		msg = strings.ReplaceAll(msg, key, "***")
	}
	return msg
}

func trafficLiveSamplesHandler(w http.ResponseWriter, r *http.Request) {
	user, ok := UserFromContext(r.Context())
	if !ok || user.Role != RoleAdmin {
		http.Error(w, "admin only", http.StatusForbidden)
		return
	}
	switch r.Method {
	case http.MethodPost:
		handleTrafficLiveSamplesFetch(w, r)
	case http.MethodGet:
		handleTrafficLiveSamplesDownload(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func handleTrafficLiveSamplesFetch(w http.ResponseWriter, r *http.Request) {
	apiKey := GetSettings().VietmapLiveTrafficAPIKey
	if apiKey == "" {
		http.Error(w, "chưa cấu hình VietMap Live Traffic API Key", http.StatusServiceUnavailable)
		return
	}
	tiles := defaultSampleTiles
	if v := r.URL.Query().Get("tiles"); v != "" {
		tiles = nil
		for _, t := range strings.Split(v, ",") {
			t = strings.TrimSpace(t)
			z, x, y, ok := parseTileXYZ(t)
			if !ok {
				http.Error(w, "tile không hợp lệ (cần z/x/y): "+t, http.StatusBadRequest)
				return
			}
			tiles = append(tiles, fmt.Sprintf("%d/%d/%d", z, x, y))
		}
		if len(tiles) == 0 || len(tiles) > maxSampleTiles {
			http.Error(w, fmt.Sprintf("cần 1–%d tile", maxSampleTiles), http.StatusBadRequest)
			return
		}
	}

	name := time.Now().Format("20060102-150405")
	dir := filepath.Join(trafficLiveSamplesRoot(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		http.Error(w, "không tạo được thư mục lưu: "+err.Error(), http.StatusInternalServerError)
		return
	}
	absDir, _ := filepath.Abs(dir)
	run := sampleRun{Name: name, Dir: absDir}
	for _, t := range tiles {
		run.Tiles = append(run.Tiles, fetchAndSaveSampleTile(dir, t, apiKey))
	}
	if b, err := json.MarshalIndent(run, "", "  "); err == nil {
		_ = os.WriteFile(filepath.Join(dir, "summary.json"), b, 0o644)
	}
	pruneSampleRuns()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(run)
}

func fetchAndSaveSampleTile(dir, tile, apiKey string) sampleTileResult {
	res := sampleTileResult{Tile: tile}
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/%s?api_key=%s", trafficLiveUpstreamBase, tile, apiKey), nil)
	if err != nil {
		res.Error = redactAPIKey(err, apiKey)
		return res
	}
	// Ask for gzip ourselves (Go then leaves the body undecoded) to learn the
	// real on-the-wire size; we gunzip below to store the plain .pbf.
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := trafficLiveHTTPClient.Do(req)
	if err != nil {
		log.Warn().Str("error", redactAPIKey(err, apiKey)).Str("tile", tile).Msg("[auth] live traffic sample fetch failed")
		res.Error = redactAPIKey(err, apiKey)
		return res
	}
	defer resp.Body.Close()
	res.Status = resp.StatusCode
	res.Headers = map[string]string{}
	for k, v := range resp.Header {
		if strings.EqualFold(k, "Set-Cookie") {
			continue
		}
		res.Headers[k] = strings.ReplaceAll(strings.Join(v, ", "), apiKey, "***")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 5<<20))
	if err != nil {
		res.Error = redactAPIKey(err, apiKey)
		return res
	}
	res.WireBytes = len(body)
	base := strings.ReplaceAll(tile, "/", "_")
	if resp.StatusCode == http.StatusOK {
		data := body
		if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
			res.Gzipped = true
			zr, err := gzip.NewReader(bytes.NewReader(body))
			if err == nil {
				data, err = io.ReadAll(io.LimitReader(zr, 20<<20))
			}
			if err != nil {
				res.Error = "giải nén gzip lỗi: " + err.Error()
				data = body
			}
		}
		res.DecodedBytes = len(data)
		res.File = base + ".pbf"
		if err := os.WriteFile(filepath.Join(dir, res.File), data, 0o644); err != nil {
			res.Error = "ghi tệp lỗi: " + err.Error()
		}
	} else {
		switch resp.StatusCode {
		case http.StatusUnauthorized:
			res.Error = "401: API key thiếu/sai/hết hạn"
		case http.StatusForbidden:
			res.Error = "403: IP của máy chủ này chưa được VietMap cấp quyền"
		default:
			res.Error = fmt.Sprintf("upstream trả HTTP %d", resp.StatusCode)
		}
	}
	// Headers file (no key: stripped above; none of it echoes the URL).
	keys := make([]string, 0, len(res.Headers))
	for k := range res.Headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var hb strings.Builder
	fmt.Fprintf(&hb, "tile: %s\nstatus: %d\nwireBytes: %d\ndecodedBytes: %d\n\n", tile, res.Status, res.WireBytes, res.DecodedBytes)
	for _, k := range keys {
		fmt.Fprintf(&hb, "%s: %s\n", k, res.Headers[k])
	}
	_ = os.WriteFile(filepath.Join(dir, base+".headers.txt"), []byte(hb.String()), 0o644)
	return res
}

// sampleRunDirs lists sample folders, oldest first (names are timestamps).
func sampleRunDirs() []string {
	entries, err := os.ReadDir(trafficLiveSamplesRoot())
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names
}

func pruneSampleRuns() {
	names := sampleRunDirs()
	for len(names) > maxSampleRuns {
		_ = os.RemoveAll(filepath.Join(trafficLiveSamplesRoot(), names[0]))
		names = names[1:]
	}
}

// handleTrafficLiveSamplesDownload streams the newest sample folder as a zip.
func handleTrafficLiveSamplesDownload(w http.ResponseWriter, r *http.Request) {
	names := sampleRunDirs()
	if len(names) == 0 {
		http.Error(w, "chưa có tile mẫu nào — bấm \"Tải tile mẫu\" trước", http.StatusNotFound)
		return
	}
	name := names[len(names)-1]
	dir := filepath.Join(trafficLiveSamplesRoot(), name)
	files, err := os.ReadDir(dir)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		if f.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		fw, err := zw.Create(f.Name())
		if err == nil {
			_, err = fw.Write(data)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	if err := zw.Close(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="traffic-live-samples-%s.zip"`, name))
	_, _ = w.Write(buf.Bytes())
}
