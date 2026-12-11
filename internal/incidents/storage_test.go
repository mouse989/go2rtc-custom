package incidents

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mkIncident(day int, content string) *Incident {
	in := baseIncident()
	in.Time = time.Date(2026, 3, day, 9, 0, 0, 0, vnLocation)
	in.Content = content
	return in
}

func seedYear(t *testing.T, n int) {
	t.Helper()
	for i := 1; i <= n; i++ {
		if err := Create(mkIncident(1+i%27, fmt.Sprintf("sự cố %d", i)), "tester"); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
	}
}

// restart drops the in-memory state, like a process restart.
func restart() {
	mu.Lock()
	years = map[int]map[string]*Incident{}
	mu.Unlock()
}

func countYear(t *testing.T, year int) int {
	t.Helper()
	list, err := List(ListFilter{Year: year})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	return len(list)
}

// The original loss: a truncated year file used to be loaded as "an empty
// year", and the next Create rewrote the file with that one record. Now the
// truncated file is quarantined, the year is restored from the last-good
// backup, and the new record is simply added.
func TestCorruptYearFileIsRestoredFromBackupNotOverwritten(t *testing.T) {
	resetIncidentsStore(t)
	seedYear(t, 30) // every Create after the first leaves the previous file as .bak

	if err := os.Truncate(yearFile(2026), 0); err != nil { // crash mid-write
		t.Fatal(err)
	}
	restart()

	if err := Create(mkIncident(5, "sau khi hỏng file"), "tester"); err != nil {
		t.Fatalf("Create after corruption: %v", err)
	}
	// .bak was the file as it stood before the last save: 29 of the 30
	// records + the new one — the point is that nothing was wiped to 1.
	if got := countYear(t, 2026); got < 29 {
		t.Errorf("year has %d records after recovery, want ≥ 29 (it was wiped)", got)
	}
	matches, _ := filepath.Glob(yearFile(2026) + ".corrupt-*")
	if len(matches) != 1 {
		t.Errorf("want the bad file kept as .corrupt-*, found %v", matches)
	}
}

// With nothing to restore from, an unreadable year must stay unreadable —
// reads AND writes keep failing instead of the second attempt "succeeding"
// against an empty year (the old behaviour).
func TestUnreadableYearWithoutBackupIsNeverTreatedAsEmpty(t *testing.T) {
	resetIncidentsStore(t)
	if err := os.WriteFile(yearFile(2026), []byte(`[{"id":"a","time":`), 0644); err != nil { // half-written JSON
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := Create(mkIncident(2, "x"), "tester"); err == nil {
			t.Fatalf("attempt %d: Create succeeded against an unreadable year", i+1)
		}
	}
	if _, err := List(ListFilter{Year: 2026}); err == nil {
		t.Error("List should report the year as unreadable")
	}
	data, err := os.ReadFile(yearFile(2026))
	if err != nil || string(data) != `[{"id":"a","time":` {
		t.Errorf("the corrupt file must stay untouched in place, got %q (err %v)", data, err)
	}
}

func TestMissingYearFileIsRestoredFromBackup(t *testing.T) {
	resetIncidentsStore(t)
	seedYear(t, 5)
	if err := os.Remove(yearFile(2026)); err != nil {
		t.Fatal(err)
	}
	restart()
	if got := countYear(t, 2026); got < 4 {
		t.Errorf("restored %d records, want ≥ 4", got)
	}
	// a genuinely new year with no backups is simply empty
	if got := countYear(t, 2031); got != 0 {
		t.Errorf("new year has %d records", got)
	}
}

func TestWritesAreAtomicAndLeaveNoTempFiles(t *testing.T) {
	resetIncidentsStore(t)
	seedYear(t, 8)
	entries, _ := os.ReadDir(dataDir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("leftover temp file %s", e.Name())
		}
	}
	data, err := os.ReadFile(yearFile(2026))
	if err != nil {
		t.Fatal(err)
	}
	list, err := parseYearData(data)
	if err != nil || len(list) != 8 {
		t.Errorf("year file: %d records, err %v; want 8", len(list), err)
	}
}

func TestDailySnapshotIsCreatedOncePerDayRestoresAndPrunes(t *testing.T) {
	resetIncidentsStore(t)
	seedYear(t, 6)
	day1 := time.Date(2026, 3, 10, 10, 0, 0, 0, vnLocation)
	runDailySnapshots(day1)
	runDailySnapshots(day1.Add(time.Hour)) // same day → no second snapshot
	snaps, _ := filepath.Glob(filepath.Join(backupDir(), "incidents_2026_*.json.gz"))
	if len(snaps) != 1 || !strings.HasSuffix(snaps[0], "incidents_2026_20260310.json.gz") {
		t.Fatalf("snapshots after two same-day runs: %v", snaps)
	}
	if _, err := os.Stat(filepath.Join(backupDir(), "meta_20260310.json.gz")); err != nil {
		t.Errorf("meta.json snapshot missing: %v", err)
	}

	// Both the file and its .bak are destroyed → the daily snapshot saves the year.
	_ = os.WriteFile(yearFile(2026), []byte("garbage"), 0644)
	_ = os.WriteFile(yearFile(2026)+".bak", []byte("garbage"), 0644)
	restart()
	if got := countYear(t, 2026); got != 6 {
		t.Errorf("restored %d records from the daily snapshot, want 6", got)
	}

	// Retention: only the newest backupKeepDays snapshots are kept.
	for d := 0; d < backupKeepDays+5; d++ {
		runDailySnapshots(day1.AddDate(0, 0, d+1))
	}
	snaps, _ = filepath.Glob(filepath.Join(backupDir(), "incidents_2026_*.json.gz"))
	if len(snaps) != backupKeepDays {
		t.Errorf("%d snapshots kept, want %d", len(snaps), backupKeepDays)
	}
}

// A corrupt file is never snapshotted (it would push a good snapshot out).
func TestCorruptFileIsNotSnapshotted(t *testing.T) {
	resetIncidentsStore(t)
	_ = os.WriteFile(yearFile(2026), []byte("{not json"), 0644)
	runDailySnapshots(time.Now())
	if snaps, _ := filepath.Glob(filepath.Join(backupDir(), "incidents_2026_*")); len(snaps) != 0 {
		t.Errorf("snapshotted a corrupt file: %v", snaps)
	}
}

func TestBigShrinkSnapshotsThePreviousFile(t *testing.T) {
	resetIncidentsStore(t)
	seedYear(t, shrinkMinRecords+10)
	mu.Lock()
	years[2026] = map[string]*Incident{} // e.g. a bad load, or a mass delete
	err := saveYearLocked(2026)
	mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	snaps, _ := filepath.Glob(filepath.Join(backupDir(), "incidents_2026.before-shrink-*.json"))
	if len(snaps) != 1 {
		t.Fatalf("want 1 before-shrink snapshot, got %v", snaps)
	}
	data, _ := os.ReadFile(snaps[0])
	if list, err := parseYearData(data); err != nil || len(list) != shrinkMinRecords+10 {
		t.Errorf("snapshot has %d records (err %v), want %d", len(list), err, shrinkMinRecords+10)
	}
}

// Editing an incident's date into another year keeps it in at least one file
// at every step, and ends with it only in the new year.
func TestUpdateMovingToAnotherYearKeepsTheIncident(t *testing.T) {
	resetIncidentsStore(t)
	in := mkIncident(3, "sắp chuyển năm")
	if err := Create(in, "tester"); err != nil {
		t.Fatal(err)
	}
	moved := *in
	moved.Time = time.Date(2027, 1, 2, 9, 0, 0, 0, vnLocation)
	if err := Update(2026, &moved, "tester"); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if _, ok := Get(2027, in.ID); !ok {
		t.Error("incident missing from the new year")
	}
	if _, ok := Get(2026, in.ID); ok {
		t.Error("incident still in the old year")
	}
	restart() // and it survives a reload from disk
	if _, ok := Get(2027, in.ID); !ok {
		t.Error("incident not on disk in the new year")
	}
}

func TestCorruptMetaIsRestoredFromSnapshot(t *testing.T) {
	resetIncidentsStore(t)
	mu.Lock()
	metaData.Locations = []string{"Võ Văn Kiệt"}
	saveMetaLocked()
	mu.Unlock()
	runDailySnapshots(time.Now())
	_ = os.WriteFile(metaFile(), []byte("{broken"), 0644)
	loadMeta()
	if len(metaData.Locations) != 1 || metaData.Locations[0] != "Võ Văn Kiệt" {
		t.Errorf("meta not restored: %+v", metaData.Locations)
	}
}
