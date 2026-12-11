package incidents

// storage.go — crash-safe persistence + backups for the incidents store.
//
// Why this exists: every change used to rewrite the whole year file with
// os.WriteFile, which truncates the file first and then writes it. Anything
// that interrupts that window (power loss, OOM kill, `docker stop` timeout,
// disk full) leaves an empty or half-written file. Worse, loadYearLocked then
// treated the unreadable file as "an empty year", cached it, and the NEXT
// create/update wrote that empty year back — replacing the (often still
// recoverable) file with a single record. That silent wipe is the "lâu lâu
// mất dữ liệu" this file prevents:
//
//  1. atomicWriteFile: write to a temp file, fsync, rename over the target —
//     a reader/crash only ever sees the old file or the complete new one.
//  2. A year that fails to load is NEVER cached as empty: reads and writes to
//     it return an error until it loads, so nothing can overwrite it.
//  3. A corrupt/missing year file is quarantined (kept, renamed) and restored
//     automatically from the newest valid backup.
//  4. Backups: before every overwrite the last-known-good file is kept as
//     <file>.bak, a big shrink snapshots the old file first, and once a day
//     every year file (+ meta.json) is snapshotted as gzip into backups/,
//     keeping the newest backupKeepDays of them.

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	backupDirName  = "backups"
	backupKeepDays = 30 // daily snapshots kept per file
	// A save that would drop a year to under shrinkRatio of its previous
	// record count (when it had at least shrinkMinRecords) snapshots the old
	// file first, so a mass deletion or a bad load can always be undone.
	shrinkMinRecords = 20
	shrinkRatio      = 0.5
)

// atomicWriteFile replaces path with data without ever exposing a partial
// file: temp file in the same directory → fsync → rename.
func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return err
	}
	if d, err := os.Open(dir); err == nil { // make the rename itself durable (no-op on Windows)
		_ = d.Sync()
		d.Close()
	}
	return nil
}

func backupDir() string { return filepath.Join(dataDir, backupDirName) }

// parseYearData decodes a year file's bytes. An empty file is corrupt (a
// valid year file is at least "[]").
func parseYearData(data []byte) ([]*Incident, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("file is empty")
	}
	var list []*Incident
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, err
	}
	return list, nil
}

// copyFileAtomic copies src to dst atomically.
func copyFileAtomic(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return atomicWriteFile(dst, data, 0644)
}

// prepareOverwrite is called right before a year file is replaced with
// newCount records. It keeps the previous file as <file>.bak when that file
// is itself valid, and snapshots it separately when the save is a big shrink.
func prepareOverwrite(year, newCount int) {
	path := yearFile(year)
	old, err := os.ReadFile(path)
	if err != nil {
		return // nothing there yet
	}
	list, err := parseYearData(old)
	if err != nil {
		return // don't let a corrupt file replace the last good .bak
	}
	if len(list) >= shrinkMinRecords && float64(newCount) < float64(len(list))*shrinkRatio {
		name := fmt.Sprintf("incidents_%d.before-shrink-%s.json", year, time.Now().In(vnLocation).Format("20060102-150405"))
		if err := os.MkdirAll(backupDir(), 0755); err == nil {
			if err := atomicWriteFile(filepath.Join(backupDir(), name), old, 0644); err != nil {
				log.Error().Err(err).Msg("[incidents] cannot snapshot before shrink")
			} else {
				log.Warn().Int("year", year).Int("before", len(list)).Int("after", newCount).Str("snapshot", name).
					Msg("[incidents] save shrinks the year a lot — previous file snapshotted")
			}
		}
	}
	if err := atomicWriteFile(path+".bak", old, 0644); err != nil {
		log.Error().Err(err).Msg("[incidents] cannot update .bak")
	}
}

// restoreCandidates lists backup files for a year, newest/most trustworthy
// first: <file>.bak, then daily snapshots (newest first), then shrink snapshots.
func restoreCandidates(year int) []string {
	out := []string{yearFile(year) + ".bak"}
	entries, _ := os.ReadDir(backupDir())
	var daily, shrink []string
	prefix := "incidents_" + strconv.Itoa(year) + "_"
	for _, e := range entries {
		n := e.Name()
		switch {
		case strings.HasPrefix(n, prefix) && strings.HasSuffix(n, ".json.gz"):
			daily = append(daily, filepath.Join(backupDir(), n))
		case strings.HasPrefix(n, "incidents_"+strconv.Itoa(year)+".before-shrink-"):
			shrink = append(shrink, filepath.Join(backupDir(), n))
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(daily)))
	sort.Sort(sort.Reverse(sort.StringSlice(shrink)))
	return append(append(out, daily...), shrink...)
}

func readMaybeGzip(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(path, ".gz") {
		zr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		defer zr.Close()
		return io.ReadAll(zr)
	}
	return data, nil
}

// findYearBackup returns the newest valid backup of a year (its raw bytes,
// parsed records and file name) without touching anything.
func findYearBackup(year int) (data []byte, list []*Incident, name string, ok bool) {
	for _, c := range restoreCandidates(year) {
		d, err := readMaybeGzip(c)
		if err != nil {
			continue
		}
		l, err := parseYearData(d)
		if err != nil {
			continue
		}
		return d, l, filepath.Base(c), true
	}
	return nil, nil, "", false
}

// restoreYearFromBackup rewrites the year file from the newest valid backup.
// It returns the restored records and which backup was used.
func restoreYearFromBackup(year int) ([]*Incident, string, bool) {
	data, list, name, ok := findYearBackup(year)
	if !ok {
		return nil, "", false
	}
	if err := atomicWriteFile(yearFile(year), data, 0644); err != nil {
		log.Error().Err(err).Str("backup", name).Msg("[incidents] cannot write restored year file")
		return nil, "", false
	}
	return list, name, true
}

// quarantine renames a corrupt year file out of the way (kept for forensics /
// manual recovery) so it can neither be loaded again nor silently overwritten.
func quarantine(path string) string {
	dst := fmt.Sprintf("%s.corrupt-%s", path, time.Now().In(vnLocation).Format("20060102-150405"))
	if err := os.Rename(path, dst); err != nil {
		log.Error().Err(err).Str("file", path).Msg("[incidents] cannot quarantine corrupt file")
		return ""
	}
	return dst
}

// loadYearData reads a year from disk with recovery. ok=false means the year
// could not be loaded safely — the caller must NOT treat it as empty.
func loadYearData(year int) (list []*Incident, ok bool, err error) {
	path := yearFile(year)
	data, rerr := os.ReadFile(path)
	if rerr == nil {
		l, perr := parseYearData(data)
		if perr == nil {
			return l, true, nil
		}
		// Corrupt. With a valid backup: keep a copy of the bad file, then
		// restore. Without one: leave the bad file exactly where it is and
		// refuse to use the year — it must not be moved aside (the next load
		// would then see a "new, empty" year) nor overwritten.
		backup, restored, from, bok := findYearBackup(year)
		if !bok {
			log.Error().Err(perr).Int("year", year).Msg("[incidents] year file is corrupt and no valid backup exists — leaving it untouched, writes to this year are refused")
			return nil, false, fmt.Errorf("incidents_%d.json is corrupt (%v) and no valid backup was found; the file was left untouched for manual recovery", year, perr)
		}
		kept := fmt.Sprintf("%s.corrupt-%s", path, time.Now().In(vnLocation).Format("20060102-150405"))
		if err := atomicWriteFile(kept, data, 0644); err != nil {
			return nil, false, fmt.Errorf("cannot keep a copy of the corrupt file: %w", err)
		}
		if err := atomicWriteFile(path, backup, 0644); err != nil {
			return nil, false, fmt.Errorf("cannot write restored year file: %w", err)
		}
		log.Error().Err(perr).Int("year", year).Str("kept_as", filepath.Base(kept)).Str("restored_from", from).Int("records", len(restored)).
			Msg("[incidents] year file was corrupt — restored from backup")
		return restored, true, nil
	}
	if !os.IsNotExist(rerr) {
		// Transient/permission error: never pretend the year is empty.
		return nil, false, fmt.Errorf("cannot read incidents_%d.json: %w", year, rerr)
	}
	// File missing. Normally a brand-new year — but if backups of it exist the
	// file was lost (deleted, or a crash between steps), so bring it back.
	if restored, from, rok := restoreYearFromBackup(year); rok {
		log.Warn().Int("year", year).Str("from", from).Int("records", len(restored)).Msg("[incidents] year file was missing — restored from backup")
		return restored, true, nil
	}
	return nil, true, nil // genuinely empty year
}

// restoreMetaFromBackup loads the newest valid meta.json daily snapshot and
// writes it back as meta.json.
func restoreMetaFromBackup() (meta, bool) {
	entries, _ := os.ReadDir(backupDir())
	var names []string
	for _, e := range entries {
		if n := e.Name(); strings.HasPrefix(n, "meta_") && strings.HasSuffix(n, ".json.gz") {
			names = append(names, n)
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

// ── Daily snapshots ──────────────────────────────────────────────────

// snapshotFiles are the files snapshotted once a day: every year file plus meta.json.
func snapshotTargets() []string {
	var out []string
	for _, y := range ListYears() {
		out = append(out, yearFile(y))
	}
	if _, err := os.Stat(metaFile()); err == nil {
		out = append(out, metaFile())
	}
	return out
}

// snapshotName: incidents_2026.json → incidents_2026_20261211.json.gz,
// meta.json → meta_20261211.json.gz.
func snapshotName(src string, day string) string {
	base := strings.TrimSuffix(filepath.Base(src), ".json")
	return base + "_" + day + ".json.gz"
}

func gzipBytes(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// runDailySnapshots writes today's snapshot of every target that doesn't have
// one yet (valid files only — a corrupt file is never snapshotted) and prunes
// each file's snapshots down to backupKeepDays. Safe to call repeatedly.
func runDailySnapshots(now time.Time) {
	day := now.In(vnLocation).Format("20060102")
	if err := os.MkdirAll(backupDir(), 0755); err != nil {
		log.Error().Err(err).Msg("[incidents] cannot create backup dir")
		return
	}
	for _, src := range snapshotTargets() {
		dst := filepath.Join(backupDir(), snapshotName(src, day))
		if _, err := os.Stat(dst); err == nil {
			continue
		}
		data, err := os.ReadFile(src)
		if err != nil || !json.Valid(data) {
			if err == nil {
				log.Error().Str("file", filepath.Base(src)).Msg("[incidents] not snapshotting: file is not valid JSON")
			}
			continue
		}
		gz, err := gzipBytes(data)
		if err != nil {
			continue
		}
		if err := atomicWriteFile(dst, gz, 0644); err != nil {
			log.Error().Err(err).Str("file", filepath.Base(src)).Msg("[incidents] daily snapshot failed")
			continue
		}
		log.Info().Str("snapshot", filepath.Base(dst)).Msg("[incidents] daily snapshot written")
	}
	pruneSnapshots()
}

// pruneSnapshots keeps only the newest backupKeepDays snapshots of each file.
func pruneSnapshots() {
	entries, err := os.ReadDir(backupDir())
	if err != nil {
		return
	}
	groups := map[string][]string{} // "incidents_2026" → snapshot file names
	for _, e := range entries {
		n := e.Name()
		if !strings.HasSuffix(n, ".json.gz") {
			continue
		}
		i := strings.LastIndex(strings.TrimSuffix(n, ".json.gz"), "_")
		if i <= 0 {
			continue
		}
		groups[n[:i]] = append(groups[n[:i]], n)
	}
	for _, names := range groups {
		if len(names) <= backupKeepDays {
			continue
		}
		sort.Strings(names) // date suffix sorts chronologically
		for _, n := range names[:len(names)-backupKeepDays] {
			_ = os.Remove(filepath.Join(backupDir(), n))
		}
	}
}

// startSnapshotLoop takes a snapshot now (startup) and then re-checks hourly,
// so a long-running process still gets one per calendar day.
func startSnapshotLoop() {
	go func() {
		runDailySnapshots(time.Now())
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for now := range t.C {
			mu.RLock() // don't snapshot mid-write
			runDailySnapshots(now)
			mu.RUnlock()
		}
	}()
}
