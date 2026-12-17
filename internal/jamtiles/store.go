package jamtiles

// store.go — history storage: one SQLite file per period (week or month), so a
// finished file can be copied to another machine as a backup and loaded back
// later. Each file is self-contained (its own meta, schema and data).
//
// Only what is needed is kept: for every cycle, one row per FRESH tile (its
// state-2/4/5 lines clipped to the tile + their lengths); empty/stale tiles are
// recorded only when their class changes. "No row for a tile in a cycle" therefore
// means "no live data", never "free-flowing".

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

var vn = time.FixedZone("ICT", 7*3600)

const schemaID = "jamtiles-1"

const segSchema = `
CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS cycle (
	id INTEGER PRIMARY KEY, ts INTEGER NOT NULL, ms INTEGER NOT NULL,
	polled INTEGER NOT NULL, fresh INTEGER NOT NULL, stale INTEGER NOT NULL,
	empty INTEGER NOT NULL, errs INTEGER NOT NULL, jam_m REAL NOT NULL
);
CREATE TABLE IF NOT EXISTS obs (
	cycle_id INTEGER NOT NULL, x INTEGER NOT NULL, y INTEGER NOT NULL,
	age INTEGER NOT NULL, etag TEXT NOT NULL, chg INTEGER NOT NULL,
	l2 REAL NOT NULL, l4 REAL NOT NULL, l5 REAL NOT NULL, geom BLOB,
	PRIMARY KEY (cycle_id, x, y)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_obs_xy ON obs(x, y, cycle_id);
CREATE TABLE IF NOT EXISTS tstate (ts INTEGER NOT NULL, x INTEGER NOT NULL, y INTEGER NOT NULL, class INTEGER NOT NULL, age INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS idx_tstate ON tstate(x, y, ts);
`

// tile classes stored in tstate.class
const (
	clsFresh = 1
	clsStale = 2
	clsEmpty = 3
)

var segNameRe = regexp.MustCompile(`^jt-z(\d{1,2})-(\d{4}-W\d{2}|\d{4}-\d{2})$`)

// periodOf returns the file period containing t (Vietnam time): its id
// ("2026-W51" / "2026-12") and [start, end).
func periodOf(t time.Time, rotation string) (id string, start, end time.Time) {
	t = t.In(vn)
	if rotation == "month" {
		start = time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, vn)
		return start.Format("2006-01"), start, start.AddDate(0, 1, 0)
	}
	y, w := t.ISOWeek()
	off := (int(t.Weekday()) + 6) % 7 // days since Monday
	start = time.Date(t.Year(), t.Month(), t.Day()-off, 0, 0, 0, 0, vn)
	return fmt.Sprintf("%04d-W%02d", y, w), start, start.AddDate(0, 0, 7)
}

func segName(zoom int, id string) string { return fmt.Sprintf("jt-z%d-%s", zoom, id) }

func openDB(path string, wal bool) (*sql.DB, error) {
	dsn := path + "?_pragma=busy_timeout(5000)"
	if wal {
		dsn += "&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	}
	return sql.Open("sqlite", dsn)
}

type segment struct {
	name       string
	path       string
	db         *sql.DB
	start, end time.Time
}

// openSegment opens (creating if needed) the file for the period of ts.
func openSegment(dir string, zoom int, rotation string, ts time.Time) (*segment, error) {
	id, start, end := periodOf(ts, rotation)
	name := segName(zoom, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, name+".db")
	db, err := openDB(path, true)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(segSchema); err != nil {
		db.Close()
		return nil, err
	}
	for k, v := range map[string]string{
		"schema": schemaID, "name": name, "zoom": strconv.Itoa(zoom), "rotation": rotation,
		"period_start": strconv.FormatInt(start.Unix(), 10), "period_end": strconv.FormatInt(end.Unix(), 10),
	} {
		if _, err := db.Exec(`INSERT OR IGNORE INTO meta(k, v) VALUES (?, ?)`, k, v); err != nil {
			db.Close()
			return nil, err
		}
	}
	return &segment{name: name, path: path, db: db, start: start, end: end}, nil
}

func (s *segment) close() {
	if s.db != nil {
		_, _ = s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
		_ = s.db.Close()
		s.db = nil
	}
}

type cycleRow struct {
	TS                                  time.Time
	MS                                  int64
	Polled, Fresh, Stale, Empty, Errors int
	JamM                                float64
}

type obsRow struct {
	X, Y       int
	Age        int
	ETag       string
	Chg        bool
	L2, L4, L5 float64
	Geom       []byte
}

type stateRow struct {
	X, Y       int
	Class, Age int
}

// writeCycle stores one whole cycle in a single transaction.
func (s *segment) writeCycle(c cycleRow, obs []obsRow, states []stateRow) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`INSERT INTO cycle(ts, ms, polled, fresh, stale, empty, errs, jam_m) VALUES (?,?,?,?,?,?,?,?)`,
		c.TS.Unix(), c.MS, c.Polled, c.Fresh, c.Stale, c.Empty, c.Errors, c.JamM)
	if err != nil {
		return err
	}
	id, _ := res.LastInsertId()
	ins, err := tx.Prepare(`INSERT INTO obs(cycle_id, x, y, age, etag, chg, l2, l4, l5, geom) VALUES (?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer ins.Close()
	for _, o := range obs {
		chg := 0
		if o.Chg {
			chg = 1
		}
		if _, err := ins.Exec(id, o.X, o.Y, o.Age, o.ETag, chg, o.L2, o.L4, o.L5, o.Geom); err != nil {
			return err
		}
	}
	st, err := tx.Prepare(`INSERT INTO tstate(ts, x, y, class, age) VALUES (?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer st.Close()
	for _, r := range states {
		if _, err := st.Exec(c.TS.Unix(), r.X, r.Y, r.Class, r.Age); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// loadLastStates returns the latest known class of every tile from the newest
// file of this zoom (so a restart does not re-announce every tile as new).
func loadLastStates(dir string, zoom int) map[Tile]int {
	out := map[Tile]int{}
	names := segmentNames(dir)
	for i := len(names) - 1; i >= 0; i-- {
		m := segNameRe.FindStringSubmatch(names[i])
		if m == nil || m[1] != strconv.Itoa(zoom) {
			continue
		}
		db, err := openDB(filepath.Join(dir, names[i]+".db"), false)
		if err != nil {
			return out
		}
		defer db.Close()
		rows, err := db.Query(`SELECT x, y, class FROM tstate ORDER BY ts, rowid`)
		if err != nil {
			return out
		}
		defer rows.Close()
		for rows.Next() {
			var x, y, c int
			if rows.Scan(&x, &y, &c) == nil {
				out[Tile{zoom, x, y}] = c
			}
		}
		return out
	}
	return out
}

// segmentNames lists segment base names (no extension), oldest first.
func segmentNames(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".db") {
			continue
		}
		if base := strings.TrimSuffix(n, ".db"); segNameRe.MatchString(base) {
			names = append(names, base)
		}
	}
	sort.Strings(names)
	return names
}

// SegmentInfo describes one history file for the admin page.
type SegmentInfo struct {
	Name      string `json:"name"`
	SizeBytes int64  `json:"sizeBytes"`
	Zoom      int    `json:"zoom"`
	Rotation  string `json:"rotation"`
	Start     string `json:"periodStart"`
	End       string `json:"periodEnd"`
	Cycles    int    `json:"cycles"`
	FirstTS   string `json:"firstCycle,omitempty"`
	LastTS    string `json:"lastCycle,omitempty"`
	Active    bool   `json:"active"` // the file the collector is writing now
}

var curMu sync.Mutex
var curSeg *segment // the file being written; guarded by curMu

func fileSize(path string) int64 {
	var n int64
	for _, suf := range []string{"", "-wal"} {
		if fi, err := os.Stat(path + suf); err == nil {
			n += fi.Size()
		}
	}
	return n
}

func listSegments(dir string) []SegmentInfo {
	curMu.Lock()
	activeName := ""
	if curSeg != nil {
		activeName = curSeg.name
	}
	curMu.Unlock()
	var out []SegmentInfo
	for _, name := range segmentNames(dir) {
		path := filepath.Join(dir, name+".db")
		info := SegmentInfo{Name: name, SizeBytes: fileSize(path), Active: name == activeName}
		if m := segNameRe.FindStringSubmatch(name); m != nil {
			info.Zoom, _ = strconv.Atoi(m[1])
		}
		if db, err := openDB(path, false); err == nil {
			meta := map[string]string{}
			if rows, err := db.Query(`SELECT k, v FROM meta`); err == nil {
				for rows.Next() {
					var k, v string
					if rows.Scan(&k, &v) == nil {
						meta[k] = v
					}
				}
				rows.Close()
			}
			info.Rotation = meta["rotation"]
			if ts, err := strconv.ParseInt(meta["period_start"], 10, 64); err == nil {
				info.Start = time.Unix(ts, 0).In(vn).Format("2006-01-02")
			}
			if ts, err := strconv.ParseInt(meta["period_end"], 10, 64); err == nil {
				info.End = time.Unix(ts, 0).In(vn).AddDate(0, 0, -1).Format("2006-01-02")
			}
			var n int
			var first, last sql.NullInt64
			if db.QueryRow(`SELECT COUNT(*), MIN(ts), MAX(ts) FROM cycle`).Scan(&n, &first, &last) == nil {
				info.Cycles = n
				if first.Valid {
					info.FirstTS = time.Unix(first.Int64, 0).In(vn).Format(time.RFC3339)
					info.LastTS = time.Unix(last.Int64, 0).In(vn).Format(time.RFC3339)
				}
			}
			db.Close()
		}
		out = append(out, info)
	}
	return out
}
