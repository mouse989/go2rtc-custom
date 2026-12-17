package jamtiles

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/AlexxIT/go2rtc/internal/app"
)

// Config drives the history collector (jamtiles.json, next to the main config).
// The collector is OFF unless an admin turns it on.
type Config struct {
	Enabled            bool   `json:"enabled"`
	Zoom               int    `json:"zoom"`               // tile zoom (15 = finest level VietMap really has)
	IntervalSec        int    `json:"intervalSec"`        // cycle length, >= 120 (VietMap's data updates ~120s)
	Concurrency        int    `json:"concurrency"`        // parallel tile requests
	FreshMaxAgeSec     int    `json:"freshMaxAgeSec"`     // X-Tile-Age at most this = live data
	StaleRecheckCycles int    `json:"staleRecheckCycles"` // empty/stale tiles are re-polled every N-th cycle
	Rotation           string `json:"rotation"`           // "week" | "month": one database file per period
	RetentionDays      int    `json:"retentionDays"`      // delete whole files older than this; 0 = keep everything
	DataDir            string `json:"dataDir"`            // "" = <config dir>/jamtiles_data
}

func defaultConfig() Config {
	return Config{Zoom: 15, IntervalSec: 300, Concurrency: 12, FreshMaxAgeSec: 600, StaleRecheckCycles: 12, Rotation: "week"}
}

func (c Config) validate() error {
	switch {
	case c.Zoom < 10 || c.Zoom > 17:
		return fmt.Errorf("zoom phải từ 10 đến 17")
	case c.IntervalSec < 120 || c.IntervalSec > 3600:
		return fmt.Errorf("chu kỳ phải từ 120 đến 3600 giây (VietMap cập nhật dữ liệu mỗi ~120 giây)")
	case c.Concurrency < 1 || c.Concurrency > maxConcurrency:
		return fmt.Errorf("số luồng phải từ 1 đến %d", maxConcurrency)
	case c.FreshMaxAgeSec < 120 || c.FreshMaxAgeSec > 3600:
		return fmt.Errorf("ngưỡng tươi phải từ 120 đến 3600 giây")
	case c.StaleRecheckCycles < 1 || c.StaleRecheckCycles > 288:
		return fmt.Errorf("số vòng hỏi lại tile cũ phải từ 1 đến 288")
	case c.Rotation != "week" && c.Rotation != "month":
		return fmt.Errorf("rotation phải là week hoặc month")
	case c.RetentionDays != 0 && (c.RetentionDays < 7 || c.RetentionDays > 3650):
		return fmt.Errorf("số ngày giữ phải là 0 (giữ mãi) hoặc từ 7 đến 3650")
	}
	return nil
}

var (
	cfgMu sync.RWMutex
	cfg   = defaultConfig()
)

func configPath() string {
	if app.ConfigPath != "" {
		return filepath.Join(filepath.Dir(app.ConfigPath), "jamtiles.json")
	}
	return "jamtiles.json"
}

func getCfg() Config {
	cfgMu.RLock()
	defer cfgMu.RUnlock()
	return cfg
}

// dataDir is where segment files live.
func dataDir() string {
	if d := getCfg().DataDir; d != "" {
		return d
	}
	if app.ConfigPath != "" {
		return filepath.Join(filepath.Dir(app.ConfigPath), "jamtiles_data")
	}
	return "jamtiles_data"
}

func loadConfig() {
	c := defaultConfig()
	if b, err := os.ReadFile(configPath()); err == nil {
		if json.Unmarshal(b, &c) != nil || c.validate() != nil {
			c = defaultConfig() // a broken file never starts a collector by accident
		}
	}
	cfgMu.Lock()
	cfg = c
	cfgMu.Unlock()
}

// setCfg validates, persists atomically and publishes c.
func setCfg(c Config) error {
	if err := c.validate(); err != nil {
		return err
	}
	if c.DataDir != "" {
		if err := os.MkdirAll(c.DataDir, 0o755); err != nil {
			return fmt.Errorf("không tạo được thư mục dữ liệu: %w", err)
		}
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	tmp := configPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, configPath()); err != nil {
		return err
	}
	cfgMu.Lock()
	cfg = c
	cfgMu.Unlock()
	return nil
}
