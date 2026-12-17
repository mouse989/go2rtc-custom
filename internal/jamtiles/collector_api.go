package jamtiles

import (
	"context"
	"encoding/json"
	"net/http"
)

// GET /api/jamtiles/config, PUT/POST (full replace; validated).
func handleConfig(w http.ResponseWriter, r *http.Request) {
	if !requireAdmin(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, map[string]any{"config": getCfg(), "defaults": defaultConfig(), "dataDir": dataDir()})
	case http.MethodPut, http.MethodPost:
		c := getCfg()
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&c); err != nil {
			http.Error(w, "JSON không hợp lệ: "+err.Error(), http.StatusBadRequest)
			return
		}
		if c.Enabled {
			if _, key := creds(); key == "" {
				http.Error(w, "chưa cấu hình VietMap Live Traffic API Key", http.StatusConflict)
				return
			}
			if len(wardsProvider()) == 0 {
				http.Error(w, "chưa có ranh phường/xã (nhập KML ở trang Gợi ý tuyến TTI)", http.StatusConflict)
				return
			}
		}
		old := getCfg()
		if err := setCfg(c); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if old.Zoom != c.Zoom || old.Rotation != c.Rotation || old.DataDir != c.DataDir {
			closeCurrentSegment() // the next cycle opens the right file
			col.mu.Lock()
			col.states, col.loaded, col.plan, col.planSig = map[Tile]*tinfo{}, false, nil, ""
			col.mu.Unlock()
		}
		if c.Enabled {
			col.mu.Lock()
			col.st.Blocked = ""
			col.mu.Unlock()
		}
		col.signal()
		writeJSON(w, map[string]any{"config": getCfg()})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// GET /api/jamtiles/status
func handleStatus(w http.ResponseWriter, r *http.Request) {
	if !requireAdmin(w, r) {
		return
	}
	writeJSON(w, snapshotStatus())
}

// POST /api/jamtiles/collector?action=once&confirm=1 — one cycle now (even when
// the collector is off), in the background; poll /status for the result.
func handleCollector(w http.ResponseWriter, r *http.Request) {
	if !requireAdmin(w, r) {
		return
	}
	if r.Method != http.MethodPost || r.URL.Query().Get("action") != "once" {
		http.Error(w, "dùng POST ?action=once&confirm=1", http.StatusBadRequest)
		return
	}
	if r.URL.Query().Get("confirm") != "1" {
		http.Error(w, "cần confirm=1 (một vòng gọi VietMap khoảng vài nghìn yêu cầu)", http.StatusBadRequest)
		return
	}
	if _, key := creds(); key == "" {
		http.Error(w, "chưa cấu hình VietMap Live Traffic API Key", http.StatusConflict)
		return
	}
	if !col.runMu.TryLock() {
		http.Error(w, errBusy.Error(), http.StatusConflict)
		return
	}
	col.runMu.Unlock()
	go func() { _ = runCycle(context.Background()) }()
	w.WriteHeader(http.StatusAccepted)
}
