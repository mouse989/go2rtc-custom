package incidents

// sqlstore.go — SQLite persistence for incidents (incidents.db).
//
// Until now every change rewrote a whole incidents_YYYY.json, so a crash in
// the middle of a write could wipe a year. SQLite writes one row per change
// inside a transaction (WAL + synchronous=FULL): a crash leaves the database
// at the last committed state, and only the changed row is ever written.
//
// Each row keeps the full Incident as JSON in `data` (so the struct can grow
// fields without migrations) plus the columns queries filter/sort on. The
// package-level API (List/Get/Create/Update/Delete/EndIncident/ActiveList/
// ListYears/RecomputeAllTimeSlots) is unchanged, so no caller or page needs
// to know. The old per-year JSON files are imported once, per year, and then
// left untouched on disk (importLegacyJSON).

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var db *sql.DB

const schemaSQL = `
CREATE TABLE IF NOT EXISTS incidents (
	id       TEXT PRIMARY KEY,
	year     INTEGER NOT NULL,
	time_ns  INTEGER NOT NULL,
	category TEXT NOT NULL DEFAULT '',
	unit     TEXT NOT NULL DEFAULT '',
	active   INTEGER NOT NULL DEFAULT 0, -- 1 = no end_time and has coordinates (map's live layer)
	data     TEXT NOT NULL               -- the full Incident as JSON
);
CREATE INDEX IF NOT EXISTS idx_incidents_year_time ON incidents(year, time_ns);
CREATE INDEX IF NOT EXISTS idx_incidents_active ON incidents(active) WHERE active = 1;
CREATE TABLE IF NOT EXISTS store_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
`

func dbPath() string { return filepath.Join(dataDir, "incidents.db") }

// openDB opens path, applies the schema and runs an integrity check.
func openDB(path string) (*sql.DB, error) {
	d, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)")
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*sql.DB, error) { d.Close(); return nil, err }
	var check string
	if err := d.QueryRow("PRAGMA quick_check").Scan(&check); err != nil {
		return fail(fmt.Errorf("integrity check: %w", err))
	}
	if check != "ok" {
		return fail(fmt.Errorf("integrity check failed: %s", check))
	}
	if _, err := d.Exec(schemaSQL); err != nil {
		return fail(fmt.Errorf("apply schema: %w", err))
	}
	return d, nil
}

// closeStore releases the database (tests and re-Init).
func closeStore() {
	if db != nil {
		_ = db.Close()
		db = nil
	}
}

// initStore opens incidents.db. A database that cannot be opened/verified is
// moved aside (never deleted) and replaced by the newest snapshot; with no
// usable snapshot a fresh database is created and the legacy JSON files are
// imported into it again by importLegacyJSON.
func initStore() error {
	closeStore()
	d, err := openDB(dbPath())
	if err == nil {
		db = d
		return nil
	}
	if _, statErr := os.Stat(dbPath()); statErr == nil {
		log.Error().Err(err).Msg("[incidents] database is unusable — moving it aside and restoring from backup")
		moveDBAside()
		if restoreDBFromSnapshot() {
			if d, err = openDB(dbPath()); err == nil {
				db = d
				return nil
			}
			log.Error().Err(err).Msg("[incidents] restored database is unusable too")
			moveDBAside()
		}
		log.Error().Msg("[incidents] no usable snapshot — starting a fresh database (legacy JSON files, if any, are re-imported)")
	}
	d, err = openDB(dbPath())
	if err != nil {
		return fmt.Errorf("cannot open incidents database: %w", err)
	}
	db = d
	return nil
}

// moveDBAside renames incidents.db (+ its -wal/-shm) to *.corrupt-<time>.
func moveDBAside() {
	stamp := time.Now().In(vnLocation).Format("20060102-150405")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		p := dbPath() + suffix
		if _, err := os.Stat(p); err == nil {
			if err := os.Rename(p, fmt.Sprintf("%s.corrupt-%s", p, stamp)); err != nil {
				log.Error().Err(err).Str("file", p).Msg("[incidents] cannot move database file aside")
			}
		}
	}
}

func ensureDB() error {
	if db == nil {
		return fmt.Errorf("incidents store is not available")
	}
	return nil
}

// ── row helpers ──────────────────────────────────────────────────────

type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func isActive(in *Incident) bool {
	return in.EndTime == nil && (in.Lat != 0 || in.Lng != 0)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// upsertIncident writes one incident under the given year, replacing any row
// with the same ID (so moving an incident to another year is one atomic
// statement).
func upsertIncident(ex execer, year int, in *Incident) error {
	stored := *in // the derived minutes are never persisted
	stored.DurationMin, stored.OpenMin = nil, nil
	data, err := json.Marshal(&stored)
	if err != nil {
		return err
	}
	_, err = ex.Exec(`
		INSERT INTO incidents(id, year, time_ns, category, unit, active, data) VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET year=excluded.year, time_ns=excluded.time_ns, category=excluded.category,
			unit=excluded.unit, active=excluded.active, data=excluded.data`,
		in.ID, year, in.Time.UnixNano(), in.Category, in.Unit, boolInt(isActive(in)), string(data))
	return err
}

func decodeIncident(data string) (*Incident, error) {
	var in Incident
	if err := json.Unmarshal([]byte(data), &in); err != nil {
		return nil, err
	}
	in.Time = in.Time.In(vnLocation) // storage is unified on Vietnam time
	in.decorate(time.Now())
	return &in, nil
}

func queryIncidents(query string, args ...any) ([]*Incident, error) {
	if err := ensureDB(); err != nil {
		return nil, err
	}
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Incident{}
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		in, err := decodeIncident(data)
		if err != nil {
			log.Error().Err(err).Msg("[incidents] skipping an undecodable row")
			continue
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

func getIncident(year int, id string) (*Incident, bool) {
	list, err := queryIncidents(`SELECT data FROM incidents WHERE year = ? AND id = ?`, year, id)
	if err != nil || len(list) == 0 {
		return nil, false
	}
	return list[0], true
}

func storeMetaGet(key string) (string, bool) {
	var v string
	if err := db.QueryRow(`SELECT value FROM store_meta WHERE key = ?`, key).Scan(&v); err != nil {
		return "", false
	}
	return v, true
}

// ── public API ───────────────────────────────────────────────────────

// ListYears returns the years that have at least one incident, newest first,
// so the UI can offer a year picker.
func ListYears() []int {
	if ensureDB() != nil {
		return nil
	}
	rows, err := db.Query(`SELECT DISTINCT year FROM incidents ORDER BY year DESC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var y int
		if rows.Scan(&y) == nil {
			out = append(out, y)
		}
	}
	return out
}

// ListFilter narrows List() results.
type ListFilter struct {
	Year     int
	From, To time.Time // zero = unbounded
	Category string
	Unit     string
	Q        string // free-text search in Content/Location/Note
}

// List returns incidents for filter.Year matching the remaining filters,
// newest first.
func List(f ListFilter) ([]*Incident, error) {
	q := `SELECT data FROM incidents WHERE year = ?`
	args := []any{f.Year}
	if f.Category != "" {
		q += ` AND category = ?`
		args = append(args, f.Category)
	}
	if f.Unit != "" {
		q += ` AND unit = ?`
		args = append(args, f.Unit)
	}
	if !f.From.IsZero() {
		q += ` AND time_ns >= ?`
		args = append(args, f.From.UnixNano())
	}
	if !f.To.IsZero() {
		q += ` AND time_ns <= ?`
		args = append(args, f.To.UnixNano())
	}
	q += ` ORDER BY time_ns DESC`
	list, err := queryIncidents(q, args...)
	if err != nil {
		return nil, err
	}
	// Free text is matched in Go: SQLite's lower() only folds ASCII, and
	// Vietnamese needs real Unicode case folding.
	needle := strings.ToLower(strings.TrimSpace(f.Q))
	if needle == "" {
		return list, nil
	}
	out := list[:0]
	for _, in := range list {
		if strings.Contains(strings.ToLower(in.Content), needle) ||
			strings.Contains(strings.ToLower(in.Location), needle) ||
			strings.Contains(strings.ToLower(in.Note), needle) {
			out = append(out, in)
		}
	}
	return out, nil
}

// Get fetches one incident by year+id.
func Get(year int, id string) (*Incident, bool) {
	return getIncident(year, id)
}

// Create validates and stores a new incident, filling ID/TimeSlot/CreatedAt.
func Create(in *Incident, username string) error {
	if err := validate(in); err != nil {
		return err
	}
	if err := ensureDB(); err != nil {
		return err
	}
	in.ID = randID()
	in.TimeSlot = ComputeTimeSlot(in.Time)
	in.CreatedBy = username
	in.CreatedAt = time.Now()

	mu.Lock()
	defer mu.Unlock()
	if err := upsertIncident(db, in.Time.Year(), in); err != nil {
		return err
	}
	learnLocked(in)
	saveMetaLocked()
	return nil
}

// Update overwrites an existing incident (looked up by year+ID). If the
// edited Time moves the event into a different year it is re-filed there —
// one atomic row update.
func Update(year int, in *Incident, username string) error {
	if err := validate(in); err != nil {
		return err
	}
	if in.ID == "" {
		return errNotFound
	}
	if err := ensureDB(); err != nil {
		return err
	}

	mu.Lock()
	defer mu.Unlock()
	existing, ok := getIncident(year, in.ID)
	if !ok {
		return errNotFound
	}
	in.TimeSlot = ComputeTimeSlot(in.Time)
	in.CreatedBy = existing.CreatedBy
	in.CreatedAt = existing.CreatedAt
	in.UpdatedBy = username
	in.UpdatedAt = time.Now()
	// The end is only ever set by EndIncident: the edit form does not carry it, so an edit must not
	// silently reopen an ended incident (and lose its duration).
	in.EndTime, in.EndedBy = existing.EndTime, existing.EndedBy
	if err := upsertIncident(db, in.Time.Year(), in); err != nil {
		return err
	}
	learnLocked(in)
	saveMetaLocked()
	return nil
}

// Delete removes an incident by year+id.
func Delete(year int, id string) error {
	if err := ensureDB(); err != nil {
		return err
	}
	mu.Lock()
	defer mu.Unlock()
	res, err := db.Exec(`DELETE FROM incidents WHERE year = ? AND id = ?`, year, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errNotFound
	}
	return nil
}

// EndIncident marks an incident resolved, recording the current time as its
// EndTime. A no-op (returns the incident unchanged, no error) if it was
// already ended, so a double-click/retry can't clobber the original end time.
func EndIncident(year int, id, username string) (*Incident, error) {
	if err := ensureDB(); err != nil {
		return nil, err
	}
	mu.Lock()
	defer mu.Unlock()
	in, ok := getIncident(year, id)
	if !ok {
		return nil, errNotFound
	}
	if in.EndTime != nil {
		return in, nil
	}
	now := time.Now().In(vnLocation)
	in.EndTime = &now
	in.EndedBy = username
	if err := upsertIncident(db, year, in); err != nil {
		return nil, err
	}
	return in, nil
}

// ActiveList returns every incident that has a coordinate and has not been
// marked ended, across all years — for map.html's "🚨 Sự cố giao thông"
// layer, which (unlike every other map layer) must keep showing an incident
// indefinitely as long as it's unresolved, regardless of how old it is.
func ActiveList() ([]*Incident, error) {
	return queryIncidents(`SELECT data FROM incidents WHERE active = 1 ORDER BY time_ns DESC`)
}

// migratedEndedBy marks an incident's EndedBy as having been closed by the
// one-time legacy backfill below, not by a person.
const migratedEndedBy = "hệ thống"

type storedRow struct {
	year int
	in   *Incident
}

func allRows() ([]storedRow, error) {
	if err := ensureDB(); err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT year, data FROM incidents`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storedRow
	for rows.Next() {
		var y int
		var data string
		if err := rows.Scan(&y, &data); err != nil {
			return nil, err
		}
		in, err := decodeIncident(data)
		if err != nil {
			continue
		}
		out = append(out, storedRow{y, in})
	}
	return out, rows.Err()
}

// rewriteRows saves the given rows in one transaction.
func rewriteRows(rows []storedRow) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	for _, r := range rows {
		if err := upsertIncident(tx, r.year, r.in); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// migrateLegacyEndTimesIfNeeded runs once, the first time this build starts
// after the EndTime/ActiveList feature shipped. Before that feature, "is
// this incident still on the map" was answered by a rolling time window, not
// by an explicit EndTime — every incident ever recorded therefore has
// EndTime == nil, indistinguishable from a genuinely-still-open incident.
// Left alone, ActiveList would suddenly treat the entire historical backlog
// as open forever. This closes every then-existing incident (EndTime = its
// own Time — the data gives no better estimate of when it actually ended)
// exactly once, gated by metaData.EndTimeMigrated so it never re-runs and
// never touches incidents created after the flag flips, which are correctly
// left open until someone uses the "✓ kết thúc" button.
func migrateLegacyEndTimesIfNeeded() {
	mu.Lock()
	defer mu.Unlock()
	if metaData.EndTimeMigrated {
		return
	}
	rows, err := allRows()
	if err != nil {
		log.Error().Err(err).Msg("[incidents] end-time migration: cannot read incidents")
		return // flag stays unset → retried next start
	}
	var changed []storedRow
	for _, r := range rows {
		if r.in.EndTime != nil {
			continue
		}
		t := r.in.Time
		r.in.EndTime = &t
		r.in.EndedBy = migratedEndedBy
		changed = append(changed, r)
	}
	if err := rewriteRows(changed); err != nil {
		log.Error().Err(err).Msg("[incidents] end-time migration: cannot save")
		return
	}
	metaData.EndTimeMigrated = true
	saveMetaLocked()
	if len(changed) > 0 {
		log.Info().Int("closed", len(changed)).Msg("[incidents] end-time migration: closed pre-existing incidents")
	}
}

// RecomputeAllTimeSlots re-derives, for every incident, (1) TimeSlot using the
// current window config and (2) Time tagged onto vnLocation. Saves the rows
// that changed in one transaction, after taking a snapshot so the whole run
// can be undone. Note: this can only correctly RE-LABEL an already correct
// instant (e.g. records entered via the web form); it cannot fix a record
// whose absolute instant was itself wrong (e.g. an Excel import processed
// while the server OS clock was not set to Vietnam time).
func RecomputeAllTimeSlots() (int, error) {
	mu.Lock()
	defer mu.Unlock()
	rows, err := allRows()
	if err != nil {
		return 0, err
	}
	var changed []storedRow
	for _, r := range rows {
		newSlot := ComputeTimeSlot(r.in.Time)
		if newSlot != r.in.TimeSlot {
			r.in.TimeSlot = newSlot
			changed = append(changed, r)
		}
	}
	if len(changed) == 0 {
		return 0, nil
	}
	if _, err := snapshotDB("before-recompute"); err != nil {
		log.Error().Err(err).Msg("[incidents] cannot snapshot before recompute")
	}
	if err := rewriteRows(changed); err != nil {
		return 0, err
	}
	return len(changed), nil
}

// ── one-time import of the legacy per-year JSON files ───────────────────

// legacyYears lists the years that have an incidents_YYYY.json file.
func legacyYears() []int {
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		return nil
	}
	var out []int
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "incidents_") || !strings.HasSuffix(name, ".json") {
			continue
		}
		if y, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(name, "incidents_"), ".json")); err == nil {
			out = append(out, y)
		}
	}
	sort.Ints(out)
	return out
}

// importLegacyJSON copies every incidents_YYYY.json into the database, once
// per year (tracked in store_meta, so a year is never imported twice and
// later edits are never overwritten). Existing IDs are skipped. The JSON
// files are left exactly where they are. A year whose file is corrupt (and
// has no usable backup) is skipped and retried on the next start.
func importLegacyJSON() {
	if ensureDB() != nil {
		return
	}
	for _, year := range legacyYears() {
		key := fmt.Sprintf("json_imported_%d", year)
		if _, done := storeMetaGet(key); done {
			continue
		}
		list, ok, err := loadYearData(year)
		if !ok {
			log.Error().Err(err).Int("year", year).Msg("[incidents] cannot import legacy JSON year — will retry on next start")
			continue
		}
		tx, err := db.Begin()
		if err != nil {
			log.Error().Err(err).Msg("[incidents] import: cannot begin transaction")
			return
		}
		imported := 0
		for _, in := range list {
			if in == nil || in.ID == "" {
				continue
			}
			in.Time = in.Time.In(vnLocation)
			data, err := json.Marshal(in)
			if err != nil {
				continue
			}
			res, err := tx.Exec(`INSERT OR IGNORE INTO incidents(id, year, time_ns, category, unit, active, data) VALUES(?,?,?,?,?,?,?)`,
				in.ID, year, in.Time.UnixNano(), in.Category, in.Unit, boolInt(isActive(in)), string(data))
			if err != nil {
				_ = tx.Rollback()
				log.Error().Err(err).Int("year", year).Msg("[incidents] import failed")
				imported = -1
				break
			}
			if n, _ := res.RowsAffected(); n > 0 {
				imported++
			}
		}
		if imported < 0 {
			continue
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO store_meta(key, value) VALUES(?, ?)`, key, strconv.Itoa(len(list))); err != nil {
			_ = tx.Rollback()
			continue
		}
		if err := tx.Commit(); err != nil {
			log.Error().Err(err).Int("year", year).Msg("[incidents] import: commit failed")
			continue
		}
		log.Info().Int("year", year).Int("records", imported).Msg("[incidents] imported legacy JSON year into SQLite (the JSON file is kept as is)")
	}
}

// ListRange returns incidents whose Time falls in [from, to] across every year
// (oldest first), optionally narrowed by category/unit, plus the total number
// of matches ignoring limit/offset (limit <= 0 = no limit). For the read-only
// open API (internal/openapi), which is not tied to one year like List.
func ListRange(from, to time.Time, category, unit string, limit, offset int) (list []*Incident, total int, err error) {
	if err := ensureDB(); err != nil {
		return nil, 0, err
	}
	where := `time_ns >= ? AND time_ns <= ?`
	args := []any{from.UnixNano(), to.UnixNano()}
	if category != "" {
		where += ` AND category = ?`
		args = append(args, category)
	}
	if unit != "" {
		where += ` AND unit = ?`
		args = append(args, unit)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM incidents WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	q := `SELECT data FROM incidents WHERE ` + where + ` ORDER BY time_ns ASC`
	if limit > 0 {
		q += ` LIMIT ? OFFSET ?`
		args = append(args, limit, offset)
	}
	list, err = queryIncidents(q, args...)
	return list, total, err
}

// ListOpen returns every incident not yet marked ended (any year, with or
// without coordinates), newest first — the "currently open" set.
func ListOpen() ([]*Incident, error) {
	return queryIncidents(`SELECT data FROM incidents WHERE json_extract(data, '$.end_time') IS NULL ORDER BY time_ns DESC`)
}
