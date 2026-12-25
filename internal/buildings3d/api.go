package buildings3d

import (
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/AlexxIT/go2rtc/internal/auth"
)

// Init registers the endpoints and opens the dataset if one is installed.
func Init() {
	loadConfig()
	st.reload()
	http.HandleFunc("/api/buildings3d/status", handleStatus)
	http.HandleFunc("/api/buildings3d/tile", handleTile)
	http.HandleFunc("/api/buildings3d/config", handleConfig)
	http.HandleFunc("/api/buildings3d/build", handleBuild)
	http.HandleFunc("/api/buildings3d/data", handleData)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// canView: the 3D mode's own permission (admin or allow_map_3d).
func canView(w http.ResponseWriter, r *http.Request) (*auth.User, bool) {
	u, ok := auth.UserFromContext(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil, false
	}
	if u.Role != auth.RoleAdmin && !u.AllowMap3D {
		http.Error(w, "forbidden", http.StatusForbidden)
		return nil, false
	}
	return u, true
}

func requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	u, ok := auth.UserFromContext(r.Context())
	if !ok || u.Role != auth.RoleAdmin {
		http.Error(w, "admin only", http.StatusForbidden)
		return false
	}
	return true
}

// GET /api/buildings3d/status → dataset info (+ the build job, for the admin card).
func handleStatus(w http.ResponseWriter, r *http.Request) {
	if _, ok := canView(w, r); !ok {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, map[string]any{"info": st.status(), "job": jobView()})
}

// GET /api/buildings3d/tile?z=15&x=&y=&minArea=0|40|120&v=<info.version>
func handleTile(w http.ResponseWriter, r *http.Request) {
	if _, ok := canView(w, r); !ok {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	z, e1 := strconv.Atoi(q.Get("z"))
	x, e2 := strconv.Atoi(q.Get("x"))
	y, e3 := strconv.Atoi(q.Get("y"))
	if e1 != nil || e2 != nil || e3 != nil || z < 14 || z > 16 || x < 0 || y < 0 || x >= 1<<z || y >= 1<<z {
		http.Error(w, "z (14–16), x, y không hợp lệ", http.StatusBadRequest)
		return
	}
	minArea := 0.0
	switch v, _ := strconv.Atoi(q.Get("minArea")); {
	case v >= 120:
		minArea = 120
	case v >= 40:
		minArea = 40
	}
	if !st.status().Available {
		http.Error(w, "chưa có dữ liệu nhà 3D", http.StatusNotFound)
		return
	}
	plain, gz, err := st.tile(z, x, y, minArea)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, max-age=86400") // data only changes on a rebuild (client sends v=…)
	if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Vary", "Accept-Encoding")
		_, _ = w.Write(gz)
		return
	}
	_, _ = w.Write(plain)
}

// GET/PUT /api/buildings3d/config (admin).
func handleConfig(w http.ResponseWriter, r *http.Request) {
	if !requireAdmin(w, r) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, map[string]any{"config": getCfg(), "defaults": defaultConfig(), "dataDir": dataDir(), "wardCount": len(wardsProvider())})
	case http.MethodPut, http.MethodPost:
		c := getCfg()
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&c); err != nil {
			http.Error(w, "JSON không hợp lệ: "+err.Error(), http.StatusBadRequest)
			return
		}
		if c.DataDir != "" {
			if err := os.MkdirAll(c.DataDir, 0o755); err != nil {
				http.Error(w, "không tạo được thư mục dữ liệu: "+err.Error(), http.StatusBadRequest)
				return
			}
		}
		old := dbPath()
		if err := setCfg(c); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if dbPath() != old {
			st.reload()
		}
		writeJSON(w, map[string]any{"config": getCfg(), "dataDir": dataDir()})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// POST /api/buildings3d/build?confirm=1 starts the build; DELETE cancels it (admin).
func handleBuild(w http.ResponseWriter, r *http.Request) {
	if !requireAdmin(w, r) {
		return
	}
	switch r.Method {
	case http.MethodPost:
		if r.URL.Query().Get("confirm") != "1" {
			http.Error(w, "cần confirm=1", http.StatusBadRequest)
			return
		}
		if getCfg().WholeCity {
			if _, err := newCityArea(); err != nil {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
		}
		if err := startBuild(); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		writeJSON(w, map[string]any{"job": jobView()})
	case http.MethodDelete:
		cancelBuild()
		writeJSON(w, map[string]any{"job": jobView()})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// DELETE /api/buildings3d/data removes the installed dataset (admin).
func handleData(w http.ResponseWriter, r *http.Request) {
	if !requireAdmin(w, r) {
		return
	}
	if r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if jobView().Running {
		http.Error(w, "đang tạo dữ liệu", http.StatusConflict)
		return
	}
	st.mu.Lock()
	if st.db != nil {
		_ = st.db.Close()
		st.db = nil
	}
	st.mu.Unlock()
	if err := os.Remove(dbPath()); err != nil && !os.IsNotExist(err) {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	st.reload()
	w.WriteHeader(http.StatusNoContent)
}
