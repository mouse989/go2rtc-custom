package incidents

// backup.go — snapshots of the incidents database (and meta.json).
//
//   - Daily: backups/incidents_YYYYMMDD.db.gz — a consistent copy made with
//     VACUUM INTO (safe while the app is writing), gzipped; the newest
//     backupKeepDays are kept. One is taken at every startup (if today's is
//     missing) and re-checked hourly.
//   - Manual: backups/incidents_manual_<time>_<reason>.db.gz before risky bulk
//     operations (Excel import, recompute); the newest manualKeep are kept.
//   - meta.json: backups/meta_YYYYMMDD.json.gz, same retention as the daily ones.
//
// restoreDBFromSnapshot (used by initStore when the database fails its
// integrity check) puts the newest valid snapshot back.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	backupDirName  = "backups"
	backupKeepDays = 30
	manualKeep     = 10
)

var (
	dailyDBRe  = regexp.MustCompile(`^incidents_\d{8}\.db\.gz$`)
	manualDBRe = regexp.MustCompile(`^incidents_manual_.*\.db\.gz$`)
	metaSnapRe = regexp.MustCompile(`^meta_\d{8}\.json\.gz$`)
)

// snapshotDBTo writes a gzip snapshot of the database to dst (atomically).
func snapshotDBTo(dst string) error {
	if err := ensureDB(); err != nil {
		return err
	}
	if err := os.MkdirAll(backupDir(), 0755); err != nil {
		return err
	}
	tmp := filepath.Join(backupDir(), ".tmp-"+filepath.Base(dst)+".db")
	_ = os.Remove(tmp) // VACUUM INTO refuses an existing file
	defer os.Remove(tmp)
	if _, err := db.Exec(`VACUUM INTO ?`, tmp); err != nil {
		return fmt.Errorf("vacuum into: %w", err)
	}
	raw, err := os.ReadFile(tmp)
	if err != nil {
		return err
	}
	gz, err := gzipBytes(raw)
	if err != nil {
		return err
	}
	return atomicWriteFile(dst, gz, 0644)
}

// snapshotDB takes a manual snapshot named after label (before a bulk
// operation) and returns its path.
func snapshotDB(label string) (string, error) {
	name := "incidents_manual_" + time.Now().In(vnLocation).Format("20060102-150405") + "_" + sanitizeLabel(label) + ".db.gz"
	dst := filepath.Join(backupDir(), name)
	return dst, snapshotDBTo(dst)
}

func sanitizeLabel(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' {
			return r
		}
		return '-'
	}, s)
}

// restoreDBFromSnapshot writes the newest snapshot that opens and passes the
// integrity check back as incidents.db. The caller has already moved any
// unusable database aside.
func restoreDBFromSnapshot() bool {
	entries, _ := os.ReadDir(backupDir())
	type snap struct {
		path string
		mod  time.Time
	}
	var snaps []snap
	for _, e := range entries {
		if n := e.Name(); dailyDBRe.MatchString(n) || manualDBRe.MatchString(n) {
			if info, err := e.Info(); err == nil {
				snaps = append(snaps, snap{filepath.Join(backupDir(), n), info.ModTime()})
			}
		}
	}
	sort.Slice(snaps, func(i, j int) bool { return snaps[i].mod.After(snaps[j].mod) })
	for _, s := range snaps {
		raw, err := readMaybeGzip(s.path)
		if err != nil {
			continue
		}
		if err := atomicWriteFile(dbPath(), raw, 0644); err != nil {
			log.Error().Err(err).Msg("[incidents] cannot write restored database")
			return false
		}
		d, err := openDB(dbPath())
		if err != nil {
			_ = os.Remove(dbPath())
			continue
		}
		d.Close()
		log.Warn().Str("from", filepath.Base(s.path)).Msg("[incidents] database restored from snapshot")
		return true
	}
	return false
}

// restoreMetaFromBackup loads the newest valid meta.json daily snapshot and
// writes it back as meta.json.
func restoreMetaFromBackup() (meta, bool) {
	entries, _ := os.ReadDir(backupDir())
	var names []string
	for _, e := range entries {
		if metaSnapRe.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	for _, n := range names {
		data, err := readMaybeGzip(filepath.Join(backupDir(), n))
		if err != nil {
			continue
		}
		var m meta
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		if err := atomicWriteFile(metaFile(), data, 0644); err == nil {
			log.Warn().Str("from", n).Msg("[incidents] meta.json restored from backup")
		}
		return m, true
	}
	return meta{}, false
}

// runDailySnapshots takes today's snapshot of the database and meta.json when
// they don't exist yet, then prunes old ones. Safe to call repeatedly.
func runDailySnapshots(now time.Time) {
	day := now.In(vnLocation).Format("20060102")
	if err := os.MkdirAll(backupDir(), 0755); err != nil {
		log.Error().Err(err).Msg("[incidents] cannot create backup dir")
		return
	}
	dbDst := filepath.Join(backupDir(), "incidents_"+day+".db.gz")
	if _, err := os.Stat(dbDst); err != nil && ensureDB() == nil {
		if err := snapshotDBTo(dbDst); err != nil {
			log.Error().Err(err).Msg("[incidents] daily database snapshot failed")
		} else {
			log.Info().Str("snapshot", filepath.Base(dbDst)).Msg("[incidents] daily database snapshot written")
		}
	}
	metaDst := filepath.Join(backupDir(), "meta_"+day+".json.gz")
	if _, err := os.Stat(metaDst); err != nil {
		if data, err := os.ReadFile(metaFile()); err == nil && json.Valid(data) {
			if gz, err := gzipBytes(data); err == nil {
				_ = atomicWriteFile(metaDst, gz, 0644)
			}
		}
	}
	pruneBackups()
}

func pruneGroup(re *regexp.Regexp, keep int) {
	entries, err := os.ReadDir(backupDir())
	if err != nil {
		return
	}
	var names []string
	for _, e := range entries {
		if re.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	if len(names) <= keep {
		return
	}
	sort.Strings(names) // dates in the name sort chronologically
	for _, n := range names[:len(names)-keep] {
		_ = os.Remove(filepath.Join(backupDir(), n))
	}
}

func pruneBackups() {
	pruneGroup(dailyDBRe, backupKeepDays)
	pruneGroup(manualDBRe, manualKeep)
	pruneGroup(metaSnapRe, backupKeepDays)
}

// startSnapshotLoop takes a snapshot now (startup) and re-checks hourly, so a
// long-running process still gets one per calendar day.
func startSnapshotLoop() {
	run := func(now time.Time) {
		mu.RLock() // dataDir/db don't change underneath us
		defer mu.RUnlock()
		runDailySnapshots(now)
	}
	go func() {
		run(time.Now())
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for now := range t.C {
			run(now)
		}
	}()
}
