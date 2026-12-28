// Package incidents tracks manually-logged traffic incident events (đông xe,
// va chạm, sự cố khác) reported by CSGT units — the same data staff
// previously kept in a shared Google Sheet / Excel file. Storage is one JSON
// file per year (mirrors the "one sheet per year" convention of the source
// spreadsheet), kept small enough to load entirely into memory.
package incidents

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/AlexxIT/go2rtc/internal/app"
	"github.com/rs/zerolog"
)

// Incident is one logged event. Field names/order intentionally mirror the
// legacy Excel columns (Thời gian, Thể loại, Nội dung, Đơn vị, Ghi chú, Vị
// trí) so staff moving from the spreadsheet to this form see the same shape.
type Incident struct {
	ID       string    `json:"id"`
	Time     time.Time `json:"time"`               // Thời gian
	Category string    `json:"category"`           // Thể loại
	Severity int       `json:"severity,omitempty"` // Mức độ — 1-4, 0 = chưa đặt. Previously typed free-text into Note; now its own field.
	Content  string    `json:"content"`            // Nội dung sự việc, tình trạng xử lý
	Unit     string    `json:"unit"`               // Đơn vị
	Note     string    `json:"note,omitempty"`     // Ghi chú
	Location string    `json:"location"`           // Vị trí
	// Lat/Lng are optional — most incidents still have no coordinate (free-
	// text Location is enough), so both stay the zero value unless set
	// explicitly (either typed by hand or auto-filled by map.html's
	// right-click "Thêm sự cố" mode — see openMapIncidentModal there).
	Lat float64 `json:"lat,omitempty"`
	Lng float64 `json:"lng,omitempty"`
	// CongestionRiskPoint: whether this incident's location falls within
	// (or near) one of the admin-configured "28 điểm nguy cơ ùn tắc"
	// points/segments (internal/gis, layers with
	// FlagsIncidentCongestionRisk) — map.html auto-ticks this when Lat/Lng
	// is set, based on the same proximity check gis.MatchesCongestionRisk
	// provides server-side; the admin can still untick it by hand. Always
	// false for incidents with no coordinates.
	CongestionRiskPoint bool      `json:"congestion_risk_point,omitempty"`
	TimeSlot            string    `json:"time_slot"` // Khung giờ — auto-computed from Time
	CreatedBy           string    `json:"created_by,omitempty"`
	CreatedAt           time.Time `json:"created_at"`
	UpdatedBy           string    `json:"updated_by,omitempty"`
	UpdatedAt           time.Time `json:"updated_at,omitempty"`
	// EndTime: when the incident was marked resolved (nil = still ongoing).
	// A *time.Time, not time.Time: encoding/json's omitempty never omits a
	// zero-value struct, so a plain time.Time field would always serialize
	// (as "0001-01-01T00:00:00Z"), making it truthy in JS even when unset.
	// Set only via EndIncident, from the incidents.html "✓ kết thúc" button —
	// map.html's "🚨 Sự cố giao thông" layer uses this (not a rolling time
	// window) to decide whether an incident still shows on the map.
	EndTime *time.Time `json:"end_time,omitempty"`
	EndedBy string     `json:"ended_by,omitempty"`
	// Derived, NEVER stored (upsertIncident strips them; decodeIncident fills them): minutes the incident
	// lasted (ended, real end recorded) / minutes it has been open so far. See duration.go.
	DurationMin *float64 `json:"duration_min,omitempty"`
	OpenMin     *float64 `json:"open_min,omitempty"`
}

// Time-slot windows (Khung giờ) are admin-configurable — see timeslots.go for
// ComputeTimeSlot, GetTimeWindows, SetTimeWindows.

var log zerolog.Logger

var (
	mu       sync.RWMutex // serializes writes (read-modify-write) and guards metaData/dataDir
	dataDir  string
	metaData meta
)

// meta holds the known-value lists that back the form's dropdowns (Thể
// loại / Đơn vị) and the location autocomplete, so manual entry and Excel
// import always normalize to the same vocabulary.
type meta struct {
	Categories []string `json:"categories"`
	Units      []string `json:"units"`
	Locations  []string `json:"locations"` // most-used locations, capped
	// EndTimeMigrated guards migrateLegacyEndTimesIfNeeded — flips to true
	// the first time it runs (on the first startup after EndTime shipped)
	// and is never reset, so the one-time backfill never repeats.
	EndTimeMigrated bool `json:"end_time_migrated,omitempty"`
}

var defaultCategories = []string{"Đông xe", "Va chạm", "Sự cố khác"}

var defaultUnits = []string{
	"ĐỘI CSGT TÂN SƠN NHẤT", "ĐỘI CSGT BẾN THÀNH", "ĐỘI CSGT CÁT LÁI",
	"ĐỘI CSGT RẠCH CHIẾC", "ĐỘI CSGT HÀNG XANH", "ĐỘI CSGT AN SƯƠNG",
	"TRẠM CSGT ĐA PHƯỚC", "TRẠM CSGT TÂN TÚC", "ĐỘI TUẦN TRA, DẪN ĐOÀN",
	"ĐỘI CSGT PHÚ LÂM", "ĐỘI CSGT CHỢ LỚN", "ĐỘI CSGT AN LẠC", "PC08",
	"ĐỘI CSGT BÀN CỜ", "ĐỘI CSGT NAM SÀI GÒN", "ĐỘI CSGT NAM SÀI GÒN 2",
	"TRẠM CSGT TÂY BẮC", "ĐỘI CSGT BÌNH TRIỆU",
}

// Init loads (or initializes) the incidents store. Call once at startup.
func Init() {
	log = app.GetLogger("incidents")
	initData(false)
	registerHandlers()
	log.Info().Str("dir", dataDir).Str("db", dbPath()).Msg("[incidents] ready")
}

// initData opens everything the package persists (meta, time slots, icons and
// the SQLite database) under the data dir next to the config file, imports the
// legacy JSON years once, and starts the backup loop (skipped by tests).
func initData(noBackupLoop bool) {
	dataDir = "incidents_data"
	if app.ConfigPath != "" {
		dataDir = filepath.Join(filepath.Dir(app.ConfigPath), "incidents_data")
	}
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		log.Error().Err(err).Msg("[incidents] cannot create data dir")
	}

	loadMeta()
	initTimeSlots()
	initCategoryIcons()

	if err := initStore(); err != nil {
		log.Error().Err(err).Msg("[incidents] database unavailable — incidents cannot be read or saved")
		return
	}
	importLegacyJSON() // one-time, per year; the old JSON files are kept as is
	migrateLegacyEndTimesIfNeeded()
	if !noBackupLoop {
		startSnapshotLoop()
	}
}

func metaFile() string {
	return filepath.Join(dataDir, "meta.json")
}

func loadMeta() {
	metaData = meta{Categories: defaultCategories, Units: defaultUnits}
	data, err := os.ReadFile(metaFile())
	if err != nil {
		return // fine on first run — defaults stand
	}
	var m meta
	if err := json.Unmarshal(data, &m); err != nil {
		q := quarantine(metaFile())
		log.Error().Err(err).Str("quarantined", q).Msg("[incidents] meta.json is corrupt")
		restored, ok := restoreMetaFromBackup()
		if !ok {
			return // defaults stand; the corrupt file was kept aside
		}
		m = restored
	}
	if len(m.Categories) > 0 {
		metaData.Categories = m.Categories
	}
	if len(m.Units) > 0 {
		metaData.Units = m.Units
	}
	metaData.Locations = m.Locations
	metaData.EndTimeMigrated = m.EndTimeMigrated
}

// saveMetaLocked persists metaData. Caller must hold mu (write lock).
func saveMetaLocked() {
	data, err := json.MarshalIndent(metaData, "", "  ")
	if err != nil {
		return
	}
	if err := atomicWriteFile(metaFile(), data, 0644); err != nil {
		log.Error().Err(err).Msg("[incidents] cannot save meta.json")
	}
}

// learnLocked adds newly-seen category/unit/location values to the known
// lists (deduped), so future dropdowns include them. Caller must hold mu.
func learnLocked(in *Incident) {
	addUnique(&metaData.Categories, in.Category)
	addUnique(&metaData.Units, in.Unit)
	if in.Location != "" {
		addUnique(&metaData.Locations, in.Location)
		// Cap the location list so it doesn't grow unbounded (907+ distinct
		// road names in the legacy data) — keep the most recently seen.
		const maxLocations = 500
		if len(metaData.Locations) > maxLocations {
			metaData.Locations = metaData.Locations[len(metaData.Locations)-maxLocations:]
		}
	}
}

func addUnique(list *[]string, v string) {
	v = strings.TrimSpace(v)
	if v == "" {
		return
	}
	for _, x := range *list {
		if x == v {
			return
		}
	}
	*list = append(*list, v)
}

func randID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Meta returns the current dropdown/autocomplete value lists.
func Meta() meta {
	mu.RLock()
	defer mu.RUnlock()
	return metaData
}

var errNotFound = notFoundError{}

type notFoundError struct{}

func (notFoundError) Error() string { return "incident not found" }

func validate(in *Incident) error {
	in.Category = strings.TrimSpace(in.Category)
	in.Content = strings.TrimSpace(in.Content)
	in.Unit = strings.TrimSpace(in.Unit)
	in.Location = strings.TrimSpace(in.Location)
	in.Note = strings.TrimSpace(in.Note)

	// Unify storage on Vietnam time: the web form sends UTC (browser
	// `.toISOString()`), Excel import already parses as vnLocation — from
	// here on every stored Incident.Time carries the same +07:00 offset, so
	// anything that reads Time directly (e.g. Excel export, which has no
	// timezone concept of its own) shows the correct wall-clock time without
	// having to remember to convert at every call site.
	if !in.Time.IsZero() {
		in.Time = in.Time.In(vnLocation)
	}

	// Required fields: Thời gian, Thể loại, Nội dung, Đơn vị. Vị trí/Ghi chú/
	// Mức độ/Lat/Lng are optional — a meaningful share of the legacy data has
	// no location (general/area-wide reports), so requiring any of these
	// would reject valid rows.
	switch {
	case in.Time.IsZero():
		return validationError("thời gian không được để trống")
	case in.Category == "":
		return validationError("thể loại không được để trống")
	case in.Content == "":
		return validationError("nội dung sự việc không được để trống")
	case in.Unit == "":
		return validationError("đơn vị không được để trống")
	case in.Severity != 0 && (in.Severity < 1 || in.Severity > 4):
		return validationError("mức độ phải từ 1 đến 4")
	case (in.Lat != 0) != (in.Lng != 0):
		return validationError("tọa độ không hợp lệ: cần nhập cả lat và lng, hoặc để trống cả hai")
	}
	return nil
}

type validationError string

func (e validationError) Error() string { return string(e) }
