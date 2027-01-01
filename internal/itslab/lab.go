// Package itslab is the admin-only "API lab": ready-made, read-only tests and data-capture
// templates for Omnia, CalendarEditor and NeoosVDS, run from /itslab.html on the real LAN,
// with results that can be downloaded and shared. Passwords are kept in memory only.
package itslab

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/AlexxIT/go2rtc/internal/api"
	"github.com/AlexxIT/go2rtc/internal/app"
	"github.com/AlexxIT/go2rtc/internal/auth"
	"github.com/AlexxIT/go2rtc/internal/its"
)

// Config is what is saved to itslab.json. No passwords.
type Config struct {
	OmniaURL    string `json:"omniaUrl"`
	OmniaUser   string `json:"omniaUser"`
	ClientIP    string `json:"clientIp"`
	CalendarURL string `json:"calendarUrl"`
	VDSURL      string `json:"vdsUrl"`
	VDSRealm    string `json:"vdsRealm"`
	VDSClientID string `json:"vdsClientId"`
	VDSUser     string `json:"vdsUser"`
	VDSCert     string `json:"vdsCertSha256"`
}

const maxLoginFails = 3

var (
	mu        sync.Mutex
	cfg       Config
	omniaPass string
	vdsPass   string
	fails     = map[string]int{} // consecutive wrong-password logins per system
)

// Init registers the endpoints.
func Init() {
	loadConfig()
	api.HandleFunc("api/itslab/config", admin(handleConfig))
	api.HandleFunc("api/itslab/cert", admin(handleCert))
	api.HandleFunc("api/itslab/vdslist", admin(handleList))
	api.HandleFunc("api/itslab/run", admin(handleRun))
	api.HandleFunc("api/itslab/job", admin(handleJob))
	api.HandleFunc("api/itslab/results", admin(handleResults))
	api.HandleFunc("api/itslab/file", admin(handleFile))
	api.HandleFunc("api/itslab/download", admin(handleDownload))
}

// admin: this module holds credentials of other systems — administrators only.
func admin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, ok := auth.UserFromContext(r.Context())
		if !ok || u.Role != auth.RoleAdmin {
			http.Error(w, "admin only", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

func baseDir() string {
	if app.ConfigPath != "" {
		return filepath.Dir(app.ConfigPath)
	}
	return "."
}

func configFile() string { return filepath.Join(baseDir(), "itslab.json") }

func loadConfig() {
	mu.Lock()
	defer mu.Unlock()
	if b, err := os.ReadFile(configFile()); err == nil {
		_ = json.Unmarshal(b, &cfg)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

func configView() map[string]any {
	mu.Lock()
	defer mu.Unlock()
	return map[string]any{"config": cfg, "omniaPassSet": omniaPass != "", "vdsPassSet": vdsPass != "",
		"omniaLocked": fails["omnia"] >= maxLoginFails, "vdsLocked": fails["vds"] >= maxLoginFails}
}

type configInput struct {
	Config
	OmniaPass string `json:"omniaPass"`
	VDSPass   string `json:"vdsPass"`
	Forget    bool   `json:"forget"`
}

func handleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		v := configView()
		v["templates"] = templates
		writeJSON(w, v)
	case http.MethodPost:
		if running() != nil {
			http.Error(w, "đang có phép thử chạy — đợi xong hoặc bấm Dừng", http.StatusConflict)
			return
		}
		var in configInput
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
			http.Error(w, "dữ liệu không hợp lệ", http.StatusBadRequest)
			return
		}
		if err := saveConfig(in); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, configView())
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func saveConfig(in configInput) error {
	c := in.Config
	for _, p := range []*string{&c.OmniaURL, &c.OmniaUser, &c.ClientIP, &c.CalendarURL, &c.VDSURL, &c.VDSRealm, &c.VDSClientID, &c.VDSUser, &c.VDSCert} {
		*p = strings.TrimSpace(*p)
	}
	for _, u := range []string{c.OmniaURL, c.CalendarURL, c.VDSURL} {
		if u != "" {
			if _, err := its.ParseBase(u); err != nil {
				return err
			}
		}
	}
	mu.Lock()
	defer mu.Unlock()
	// A password (or a pinned certificate) belongs to one server: never carry it to another.
	if c.OmniaURL != cfg.OmniaURL {
		omniaPass = ""
		fails["omnia"] = 0
	}
	if c.VDSURL != cfg.VDSURL {
		vdsPass = ""
		fails["vds"] = 0
		if c.VDSCert == cfg.VDSCert {
			c.VDSCert = ""
		}
	}
	if in.OmniaPass != "" {
		omniaPass = in.OmniaPass
		fails["omnia"] = 0
	}
	if in.VDSPass != "" {
		vdsPass = in.VDSPass
		fails["vds"] = 0
	}
	if in.Forget {
		omniaPass, vdsPass = "", ""
	}
	cfg = c
	b, _ := json.MarshalIndent(cfg, "", "  ")
	if err := os.WriteFile(configFile(), b, 0600); err != nil {
		return errors.New("không lưu được cấu hình: " + err.Error())
	}
	return nil
}

// GET /api/itslab/cert — show the VDS certificate so the admin can approve (pin) it.
func handleCert(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	u := cfg.VDSURL
	mu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	info, err := its.Fingerprint(ctx, u)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, info)
}
