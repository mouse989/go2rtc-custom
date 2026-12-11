package incidents

// legacy_json.go — reading the per-year JSON files (incidents_YYYY.json) the
// store used before SQLite. Only the one-time importer (importLegacyJSON in
// sqlstore.go) uses this: it can load a year even when its file is corrupt,
// by falling back to the .bak / daily-snapshot copies the previous version
// kept.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// yearFile is the legacy per-year JSON file.
func yearFile(year int) string {
	return filepath.Join(dataDir, "incidents_"+strconv.Itoa(year)+".json")
}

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
