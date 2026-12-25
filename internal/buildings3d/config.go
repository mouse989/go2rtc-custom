package buildings3d

// buildings3d — real-height 3D buildings for map.html's "🧊 3D" mode.
//
// The footprints and heights come from the open GlobalBuildingAtlas LoD1 dataset (TUM, GeoParquet,
// ~3 m resolution). A one-time build (admin → Settings → "Nhà 3D") filters the dataset to the
// configured areas and writes a single SQLite file with an R-Tree index; the map then fetches
// small, cacheable z15 tiles of it. Nothing here talks to VietMap.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/AlexxIT/go2rtc/internal/app"
)

// Box is a bounding box [west, south, east, north] in degrees.
type Box struct {
	Name  string  `json:"name"`
	West  float64 `json:"west"`
	South float64 `json:"south"`
	East  float64 `json:"east"`
	North float64 `json:"north"`
}

// Config lives in buildings3d.json next to the main config.
type Config struct {
	// SourceURL is the GeoParquet file (HTTP range requests are used, so only the needed parts
	// are downloaded). SourceFile, when set, is read instead (a copy downloaded by hand).
	SourceURL  string  `json:"sourceUrl"`
	SourceFile string  `json:"sourceFile"`
	MinAreaM2  float64 `json:"minAreaM2"` // footprints smaller than this are dropped
	Boxes      []Box   `json:"boxes"`     // areas to keep (centre of the footprint inside one of them)
	// WholeCity: keep EVERYTHING inside the administrative boundary of Ho Chi Minh City instead of
	// the boxes above — the union of the imported ward/commune outlines (KML, "Gợi ý tuyến TTI").
	WholeCity bool   `json:"wholeCity"`
	DataDir   string `json:"dataDir"` // "" = <config dir>/buildings3d_data
}

// defaultSourceURL: the tile of GlobalBuildingAtlas LoD1 that covers southern Vietnam.
const defaultSourceURL = "https://s3.us-west-2.amazonaws.com/us-west-2.opendata.source.coop/tge-labs/globalbuildingatlas-lod1/e105_n15_e110_n10.parquet"

// defaultBoxes: expanded Ho Chi Minh City (HCMC + Binh Duong + Ba Ria–Vung Tau urban cores).
func defaultBoxes() []Box {
	return []Box{
		{"TP.HCM & Thủ Đức", 106.56, 10.66, 106.86, 10.90},
		{"Bình Dương đô thị", 106.55, 10.88, 106.86, 11.18},
		{"TP. Vũng Tàu", 107.04, 10.31, 107.17, 10.45},
		{"TP. Bà Rịa – Long Điền", 107.14, 10.45, 107.28, 10.56},
		{"TX. Phú Mỹ – Cái Mép", 106.98, 10.51, 107.14, 10.66},
		{"Củ Chi & Cần Giờ", 106.45, 10.94, 106.56, 11.02},
		{"Cần Thạnh", 106.92, 10.39, 107.01, 10.45},
	}
}

func defaultConfig() Config {
	return Config{SourceURL: defaultSourceURL, MinAreaM2: 18, Boxes: defaultBoxes()}
}

func (c Config) validate() error {
	if c.MinAreaM2 < 0 || c.MinAreaM2 > 5000 {
		return fmt.Errorf("diện tích tối thiểu phải từ 0 đến 5000 m²")
	}
	if len(c.Boxes) == 0 || len(c.Boxes) > 64 {
		return fmt.Errorf("cần từ 1 đến 64 vùng")
	}
	for _, b := range c.Boxes {
		if !(b.West < b.East && b.South < b.North) || b.West < -180 || b.East > 180 || b.South < -90 || b.North > 90 {
			return fmt.Errorf("vùng %q không hợp lệ", b.Name)
		}
		if (b.East-b.West)*(b.North-b.South) > 25 {
			return fmt.Errorf("vùng %q quá lớn (tối đa 5° × 5°)", b.Name)
		}
	}
	return nil
}

var (
	cfgMu sync.RWMutex
	cfg   = defaultConfig()
)

func configPath() string {
	if app.ConfigPath != "" {
		return filepath.Join(filepath.Dir(app.ConfigPath), "buildings3d.json")
	}
	return "buildings3d.json"
}

func getCfg() Config {
	cfgMu.RLock()
	defer cfgMu.RUnlock()
	return cfg
}

func dataDir() string {
	if d := getCfg().DataDir; d != "" {
		return d
	}
	if app.ConfigPath != "" {
		return filepath.Join(filepath.Dir(app.ConfigPath), "buildings3d_data")
	}
	return "buildings3d_data"
}

func dbPath() string { return filepath.Join(dataDir(), "buildings_3d.sqlite") }

func loadConfig() {
	c := defaultConfig()
	if b, err := os.ReadFile(configPath()); err == nil {
		var in Config
		if json.Unmarshal(b, &in) == nil && in.validate() == nil {
			c = in
		}
	}
	cfgMu.Lock()
	cfg = c
	cfgMu.Unlock()
}

func setCfg(c Config) error {
	if err := c.validate(); err != nil {
		return err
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
