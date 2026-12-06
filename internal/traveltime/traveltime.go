package traveltime

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	_ "time/tzdata" // embed timezone database for Windows

	"github.com/AlexxIT/go2rtc/internal/app"
	"github.com/rs/zerolog"
)

var log zerolog.Logger

// TTITier defines one colour band in the TTI chart.
// MaxTTI is the exclusive upper bound (TTI < MaxTTI → this tier).
// The last tier must have MaxTTI == 0 (catch-all for any remaining values).
type TTITier struct {
	MaxTTI float64 `json:"maxTTI"` // exclusive upper bound; 0 = last tier (no upper limit)
	Color  string  `json:"color"`  // hex colour for chart bars, e.g. "#22c55e"
	Label  string  `json:"label"`  // display label shown in legend and tooltip
}

// TTIAppearance holds the configurable visual settings for the TTI chart.
type TTIAppearance struct {
	Tiers       []TTITier `json:"tiers"`
	NoDataColor string    `json:"noDataColor"` // colour for no-data legend swatch
}

// Config holds the travel-time module configuration.
// The VietMap API key is shared from app Settings (not stored here).
type Config struct {
	GoogleScriptURL string        `json:"googleScriptUrl"` // Optional Google Sheets Apps Script URL
	IntervalMin     int           `json:"intervalMin"`     // Scheduler interval in minutes (≥1)
	Running         bool          `json:"running"`         // Whether the scheduler should auto-start
	Appearance      TTIAppearance `json:"appearance"`      // TTI chart colour thresholds
	// Concurrency: how many routes runOnce fetches from the VietMap routing
	// API at once (≥1). Routes used to be collected one at a time — a run's
	// total time scaled with route count × upstream latency, which with
	// enough routes could eat into (or exceed) the configured interval (see
	// scheduler.go's "collection run took over half the configured
	// interval" warning). 0 → default 5, the same bound
	// internal/traffic/monitor.go's enrichPoints already uses for its own
	// concurrent upstream calls (VietMap reverse-geocoding) — a reasonable
	// default that hasn't needed tuning there.
	Concurrency int `json:"concurrency"`
	// AutoWaypointSpacingM: default distance between consecutive points
	// when generating routes from GIS geometry (gis_autogen.go) — each
	// pair is one routing call and one per-leg TTI. 0 → 300.
	AutoWaypointSpacingM int `json:"autoWaypointSpacingM"`
}

const defaultAutoWaypointSpacingM = 300

func defaultAppearance() TTIAppearance {
	return TTIAppearance{
		Tiers: []TTITier{
			{MaxTTI: 1.2, Color: "#22c55e", Label: "Thông thoáng"},
			{MaxTTI: 1.35, Color: "#84cc16", Label: "Bình thường"},
			{MaxTTI: 1.5, Color: "#f59e0b", Label: "Chậm"},
			{MaxTTI: 0, Color: "#ef4444", Label: "Tắc nghẽn"},
		},
		NoDataColor: "#334155",
	}
}

var (
	cfgMu      sync.RWMutex
	cfg        Config
	configFile string
)

func defaultConfig() Config {
	return Config{IntervalMin: 15, Concurrency: defaultCollectConcurrency, AutoWaypointSpacingM: defaultAutoWaypointSpacingM, Appearance: defaultAppearance()}
}

// Init initialises the travel-time module.
func Init() {
	log = app.GetLogger("traveltime")

	configFile = "traveltime.json"
	if app.ConfigPath != "" {
		configFile = filepath.Join(filepath.Dir(app.ConfigPath), "traveltime.json")
	}

	cfg = defaultConfig()
	if data, err := os.ReadFile(configFile); err == nil {
		if err2 := json.Unmarshal(data, &cfg); err2 != nil {
			log.Warn().Err(err2).Msg("[traveltime] config parse error, using defaults")
			cfg = defaultConfig()
		}
	}
	// Backfill appearance defaults for configs saved before this field existed.
	if len(cfg.Appearance.Tiers) == 0 {
		cfg.Appearance = defaultAppearance()
	}
	// Same backfill for Concurrency, saved before that field existed (or
	// explicitly saved as 0 by an older admin.html build that never sent
	// it) — runOnce already falls back to defaultCollectConcurrency at the
	// point of use, but backfilling here too means GET /api/traveltime/config
	// shows the real value being used instead of a misleading 0.
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = defaultCollectConcurrency
	}
	if cfg.AutoWaypointSpacingM <= 0 {
		cfg.AutoWaypointSpacingM = defaultAutoWaypointSpacingM
	}

	routesFile := "travel_routes.json"
	regionsFile := "travel_route_regions.json"
	logsDir := "travel_logs"
	holidayFile := "holiday_overrides.json"
	segmentCaptureDir := "."
	if app.ConfigPath != "" {
		dir := filepath.Dir(app.ConfigPath)
		routesFile = filepath.Join(dir, "travel_routes.json")
		regionsFile = filepath.Join(dir, "travel_route_regions.json")
		logsDir = filepath.Join(dir, "travel_logs")
		holidayFile = filepath.Join(dir, "holiday_overrides.json")
		segmentCaptureDir = dir
	}
	initRoutes(routesFile)
	initRegions(regionsFile)
	initLogs(logsDir)
	initHolidayStore(holidayFile)
	if err := initSegmentCaptureDB(segmentCaptureDir); err != nil {
		log.Warn().Err(err).Msg("[traveltime] segment capture DB init failed — per-leg TTI capture disabled")
	}

	registerHandlers()
	registerVietmapHandlers()

	if cfg.Running {
		startScheduler()
	}

	log.Info().Str("config", configFile).Msg("[traveltime] ready")
}

func getConfig() Config {
	cfgMu.RLock()
	defer cfgMu.RUnlock()
	return cfg
}

func saveConfig() error {
	cfgMu.RLock()
	c := cfg
	cfgMu.RUnlock()
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(configFile, data, 0644)
}
