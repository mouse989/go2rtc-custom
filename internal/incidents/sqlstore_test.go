package incidents

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/internal/app"
)

func jsonMarshal(v any) ([]byte, error) { return json.Marshal(v) }

func mkIncident(day int, content string) *Incident {
	in := baseIncident()
	in.Time = time.Date(2026, 3, day, 9, 0, 0, 0, vnLocation)
	in.Content = content
	return in
}

func seed(t *testing.T, n int) []*Incident {
	t.Helper()
	var out []*Incident
	for i := 1; i <= n; i++ {
		in := mkIncident(1+i%27, fmt.Sprintf("sự cố %d", i))
		if err := Create(in, "tester"); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
		out = append(out, in)
	}
	return out
}

func count(t *testing.T, year int) int {
	t.Helper()
	list, err := List(ListFilter{Year: year})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	return len(list)
}

// reopen simulates a process restart: close and open the database again.
func reopen(t *testing.T) {
	t.Helper()
	mu.Lock()
	defer mu.Unlock()
	closeStore()
	if err := initStore(); err != nil {
		t.Fatalf("initStore: %v", err)
	}
}

func TestSQLiteCRUDAndFilters(t *testing.T) {
	resetIncidentsStore(t)
	a := mkIncident(2, "Va chạm trên đường Võ Văn Kiệt")
	a.Category, a.Unit = "Va chạm", "ĐỘI A"
	b := mkIncident(5, "Đông xe cầu Sài Gòn")
	b.Category, b.Unit = "Đông xe", "ĐỘI B"
	b.Location = "Cầu Sài Gòn"
	for _, in := range []*Incident{a, b} {
		if err := Create(in, "u"); err != nil {
			t.Fatal(err)
		}
	}

	list, _ := List(ListFilter{Year: 2026})
	if len(list) != 2 || list[0].ID != b.ID {
		t.Fatalf("want 2 incidents newest first (b, a), got %d", len(list))
	}
	if got, _ := List(ListFilter{Year: 2026, Category: "Va chạm"}); len(got) != 1 || got[0].ID != a.ID {
		t.Errorf("category filter: %v", got)
	}
	if got, _ := List(ListFilter{Year: 2026, Unit: "ĐỘI B"}); len(got) != 1 || got[0].ID != b.ID {
		t.Errorf("unit filter: %v", got)
	}
	from := time.Date(2026, 3, 4, 0, 0, 0, 0, vnLocation)
	if got, _ := List(ListFilter{Year: 2026, From: from}); len(got) != 1 || got[0].ID != b.ID {
		t.Errorf("From filter: %v", got)
	}
	if got, _ := List(ListFilter{Year: 2026, To: from}); len(got) != 1 || got[0].ID != a.ID {
		t.Errorf("To filter: %v", got)
	}
	// Vietnamese free-text search is case-insensitive over Unicode
	if got, _ := List(ListFilter{Year: 2026, Q: "VÕ VĂN KIỆT"}); len(got) != 1 || got[0].ID != a.ID {
		t.Errorf("unicode search: %v", got)
	}
	if got, _ := List(ListFilter{Year: 2026, Q: "cầu sài gòn"}); len(got) != 1 || got[0].ID != b.ID { // in b's content and location
		t.Errorf("search by location/content: want b only (found %d)", len(got))
	}
	if got, _ := List(ListFilter{Year: 2030}); len(got) != 0 {
		t.Errorf("empty year: %v", got)
	}

	// Update (same year), then move to another year, then Delete
	a.Content = "đã sửa"
	if err := Update(2026, a, "editor"); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if got, _ := Get(2026, a.ID); got == nil || got.Content != "đã sửa" || got.UpdatedBy != "editor" || got.CreatedBy != "u" {
		t.Errorf("after update: %+v", got)
	}
	moved := *a
	moved.Time = time.Date(2027, 1, 2, 9, 0, 0, 0, vnLocation)
	if err := Update(2026, &moved, "editor"); err != nil {
		t.Fatalf("Update across years: %v", err)
	}
	if _, ok := Get(2026, a.ID); ok {
		t.Error("still in the old year")
	}
	if _, ok := Get(2027, a.ID); !ok {
		t.Error("not in the new year")
	}
	if got := ListYears(); len(got) != 2 || got[0] != 2027 || got[1] != 2026 {
		t.Errorf("ListYears = %v, want [2027 2026]", got)
	}
	if err := Update(2026, &Incident{ID: "nope", Time: a.Time, Category: "x", Content: "y", Unit: "z"}, "u"); err != errNotFound {
		t.Errorf("Update unknown = %v", err)
	}
	if err := Delete(2027, a.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := Delete(2027, a.ID); err != errNotFound {
		t.Errorf("second Delete = %v, want errNotFound", err)
	}
}

func TestDataSurvivesRestart(t *testing.T) {
	resetIncidentsStore(t)
	in := mkIncident(3, "phải còn sau khi khởi động lại")
	in.Lat, in.Lng = 10.7, 106.7
	if err := Create(in, "u"); err != nil {
		t.Fatal(err)
	}
	reopen(t)
	got, ok := Get(2026, in.ID)
	if !ok || got.Content != in.Content || got.Lat != 10.7 {
		t.Fatalf("after restart: %+v ok=%v", got, ok)
	}
	if active, _ := ActiveList(); len(active) != 1 {
		t.Errorf("active list after restart: %d", len(active))
	}
}

func TestConcurrentCreatesAreAllStored(t *testing.T) {
	resetIncidentsStore(t)
	var wg sync.WaitGroup
	for i := 0; i < 25; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := Create(mkIncident(1+i%27, fmt.Sprintf("song song %d", i)), "u"); err != nil {
				t.Errorf("Create %d: %v", i, err)
			}
		}(i)
	}
	wg.Wait()
	if got := count(t, 2026); got != 25 {
		t.Errorf("stored %d, want 25", got)
	}
}

// ── legacy JSON import ──────────────────────────────────────────────

func writeLegacyYear(t *testing.T, year int, list ...*Incident) {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("[")
	for i, in := range list {
		if i > 0 {
			buf.WriteString(",")
		}
		b, err := jsonMarshal(in)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(b)
	}
	buf.WriteString("]")
	if err := os.WriteFile(yearFile(year), buf.Bytes(), 0644); err != nil {
		t.Fatal(err)
	}
}

func legacy(id string, day int, content string) *Incident {
	return legacyIn(2026, id, day, content)
}

func legacyIn(year int, id string, day int, content string) *Incident {
	in := mkIncident(day, content)
	in.Time = time.Date(year, 3, day, 9, 0, 0, 0, vnLocation)
	in.ID = id
	return in
}

func TestLegacyJSONIsImportedOncePerYearAndKept(t *testing.T) {
	resetIncidentsStore(t)
	writeLegacyYear(t, 2025, legacyIn(2025, "a1", 3, "cũ 1"), legacyIn(2025, "a2", 4, "cũ 2"))
	writeLegacyYear(t, 2026, legacy("b1", 5, "mới 1"))

	importLegacyJSON()
	if count(t, 2025) != 2 || count(t, 2026) != 1 {
		t.Fatalf("imported %d + %d, want 2 + 1", count(t, 2025), count(t, 2026))
	}
	if _, err := os.Stat(yearFile(2025)); err != nil {
		t.Error("the legacy JSON file must be left in place")
	}

	// An edit made after the import survives re-running the import, and a
	// deleted record is not resurrected from the JSON.
	got, _ := Get(2025, "a1")
	got.Content = "đã sửa sau khi nhập"
	if err := Update(2025, got, "u"); err != nil {
		t.Fatal(err)
	}
	if err := Delete(2025, "a2"); err != nil {
		t.Fatal(err)
	}
	importLegacyJSON()
	if again, _ := Get(2025, "a1"); again == nil || again.Content != "đã sửa sau khi nhập" {
		t.Errorf("edit was overwritten by a re-import: %+v", again)
	}
	if _, ok := Get(2025, "a2"); ok {
		t.Error("deleted record was resurrected by a re-import")
	}
}

func TestLegacyYearThatIsCorruptIsSkippedThenImportedOnceFixed(t *testing.T) {
	resetIncidentsStore(t)
	writeLegacyYear(t, 2025, legacyIn(2025, "a1", 3, "ổn"))
	if err := os.WriteFile(yearFile(2026), []byte(`[{"id":"b1","time":`), 0644); err != nil { // half-written
		t.Fatal(err)
	}
	importLegacyJSON()
	if count(t, 2025) != 1 || count(t, 2026) != 0 {
		t.Fatalf("2025=%d 2026=%d, want 1 and 0 (corrupt year skipped)", count(t, 2025), count(t, 2026))
	}
	// the file was repaired (or restored) later → picked up on the next start
	writeLegacyYear(t, 2026, legacy("b1", 5, "đã sửa file"))
	importLegacyJSON()
	if count(t, 2026) != 1 {
		t.Errorf("2026 = %d after the file was fixed, want 1", count(t, 2026))
	}
}

func TestLegacyCorruptYearIsRecoveredFromItsOldBackup(t *testing.T) {
	resetIncidentsStore(t)
	writeLegacyYear(t, 2026, legacy("b1", 5, "trong .bak"), legacy("b2", 6, "trong .bak 2"))
	data, _ := os.ReadFile(yearFile(2026))
	if err := os.WriteFile(yearFile(2026)+".bak", data, 0644); err != nil { // what the previous version left behind
		t.Fatal(err)
	}
	if err := os.Truncate(yearFile(2026), 0); err != nil {
		t.Fatal(err)
	}
	importLegacyJSON()
	if got := count(t, 2026); got != 2 {
		t.Errorf("recovered %d records from the .bak, want 2", got)
	}
}

// ── backups & recovery ───────────────────────────────────────────────

func TestDailySnapshotOncePerDayWithRetention(t *testing.T) {
	resetIncidentsStore(t)
	seed(t, 3)
	day := time.Date(2026, 3, 10, 10, 0, 0, 0, vnLocation)
	runDailySnapshots(day)
	runDailySnapshots(day.Add(time.Hour))
	snaps, _ := filepath.Glob(filepath.Join(backupDir(), "incidents_2*.db.gz"))
	if len(snaps) != 1 || filepath.Base(snaps[0]) != "incidents_20260310.db.gz" {
		t.Fatalf("snapshots after two same-day runs: %v", snaps)
	}
	if _, err := os.Stat(filepath.Join(backupDir(), "meta_20260310.json.gz")); err != nil {
		t.Errorf("meta snapshot missing: %v", err)
	}
	for d := 1; d <= backupKeepDays+5; d++ {
		runDailySnapshots(day.AddDate(0, 0, d))
	}
	snaps, _ = filepath.Glob(filepath.Join(backupDir(), "incidents_2*.db.gz"))
	if len(snaps) != backupKeepDays {
		t.Errorf("%d daily snapshots kept, want %d", len(snaps), backupKeepDays)
	}
	metas, _ := filepath.Glob(filepath.Join(backupDir(), "meta_*.json.gz"))
	if len(metas) != backupKeepDays {
		t.Errorf("%d meta snapshots kept, want %d", len(metas), backupKeepDays)
	}
}

func TestCorruptDatabaseIsMovedAsideAndRestoredFromSnapshot(t *testing.T) {
	resetIncidentsStore(t)
	seed(t, 6)
	runDailySnapshots(time.Now())
	mu.Lock()
	closeStore()
	mu.Unlock()
	for _, f := range []string{dbPath() + "-wal", dbPath() + "-shm"} {
		_ = os.Remove(f)
	}
	if err := os.WriteFile(dbPath(), bytes.Repeat([]byte("not a database "), 500), 0644); err != nil {
		t.Fatal(err)
	}
	if err := initStore(); err != nil {
		t.Fatalf("initStore: %v", err)
	}
	if got := count(t, 2026); got != 6 {
		t.Errorf("restored %d incidents, want 6", got)
	}
	if bad, _ := filepath.Glob(dbPath() + ".corrupt-*"); len(bad) != 1 {
		t.Errorf("the unusable database must be kept aside, found %v", bad)
	}
}

func TestCorruptDatabaseWithoutSnapshotStartsFreshAndReimportsJSON(t *testing.T) {
	resetIncidentsStore(t)
	writeLegacyYear(t, 2026, legacy("b1", 5, "từ JSON cũ"))
	importLegacyJSON()
	mu.Lock()
	closeStore()
	mu.Unlock()
	_ = os.Remove(dbPath() + "-wal")
	_ = os.Remove(dbPath() + "-shm")
	_ = os.WriteFile(dbPath(), []byte("garbage"), 0644)
	if err := initStore(); err != nil {
		t.Fatalf("initStore: %v", err)
	}
	importLegacyJSON()
	if _, ok := Get(2026, "b1"); !ok {
		t.Error("legacy JSON was not re-imported into the fresh database")
	}
}

func TestExcelImportAndRecomputeTakeASnapshotFirst(t *testing.T) {
	resetIncidentsStore(t)
	var buf bytes.Buffer
	if err := WriteExcel(&buf, []*Incident{mkIncident(3, "xuất rồi nhập lại")}); err != nil {
		t.Fatal(err)
	}
	res, err := ImportExcel(bytes.NewReader(buf.Bytes()), "u", false)
	if err != nil || res.Imported != 1 {
		t.Fatalf("ImportExcel: %+v err %v", res, err)
	}
	if got, _ := filepath.Glob(filepath.Join(backupDir(), "incidents_manual_*_before-import.db.gz")); len(got) != 1 {
		t.Errorf("want a before-import snapshot, got %v", got)
	}
	// a dry run must not snapshot or write
	if _, err := ImportExcel(bytes.NewReader(buf.Bytes()), "u", true); err != nil {
		t.Fatal(err)
	}
	if got, _ := filepath.Glob(filepath.Join(backupDir(), "incidents_manual_*")); len(got) != 1 {
		t.Errorf("a dry run created a snapshot: %v", got)
	}

	// Recompute: a stale time slot is fixed, and the run is preceded by a snapshot.
	list, _ := List(ListFilter{Year: 2026})
	stale := list[0]
	stale.TimeSlot = "sai"
	mu.Lock()
	_ = upsertIncident(db, 2026, stale)
	mu.Unlock()
	n, err := RecomputeAllTimeSlots()
	if err != nil || n != 1 {
		t.Fatalf("RecomputeAllTimeSlots = %d, %v; want 1", n, err)
	}
	if got, _ := Get(2026, stale.ID); got.TimeSlot == "sai" {
		t.Error("time slot was not recomputed")
	}
	if got, _ := filepath.Glob(filepath.Join(backupDir(), "incidents_manual_*_before-recompute.db.gz")); len(got) != 1 {
		t.Errorf("want a before-recompute snapshot, got %v", got)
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

func TestMetaWritesAreAtomicAndLeaveNoTempFiles(t *testing.T) {
	resetIncidentsStore(t)
	seed(t, 4)
	entries, _ := os.ReadDir(dataDir)
	for _, e := range entries {
		if matched, _ := filepath.Match("*.tmp-*", e.Name()); matched {
			t.Errorf("leftover temp file %s", e.Name())
		}
	}
}

// End to end: a data dir written by the previous (JSON) version starts up on
// SQLite with every record, the legacy end-time backfill applied, an initial
// snapshot possible, and the JSON files untouched.
func TestStartupMigratesAPreviousJSONDataDir(t *testing.T) {
	dir := t.TempDir()
	prevCfg := app.ConfigPath
	app.ConfigPath = filepath.Join(dir, "go2rtc.yaml")
	defer func() { app.ConfigPath = prevCfg }()
	data := filepath.Join(dir, "incidents_data")
	if err := os.MkdirAll(data, 0755); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	closeStore()
	dataDir = data
	mu.Unlock()
	writeLegacyYear(t, 2025, legacyIn(2025, "old1", 3, "năm ngoái"))
	writeLegacyYear(t, 2026, legacy("new1", 4, "năm nay"))
	before, _ := os.ReadFile(yearFile(2026))
	t.Cleanup(func() { mu.Lock(); closeStore(); mu.Unlock() })

	initData(true)

	if _, ok := Get(2025, "old1"); !ok {
		t.Fatal("2025 record missing after startup")
	}
	got, ok := Get(2026, "new1")
	if !ok || got.Content != "năm nay" {
		t.Fatalf("2026 record: %+v ok=%v", got, ok)
	}
	if got.EndTime == nil || got.EndedBy != migratedEndedBy {
		t.Errorf("legacy end-time backfill not applied: %+v", got)
	}
	if after, _ := os.ReadFile(yearFile(2026)); !bytes.Equal(before, after) {
		t.Error("the legacy JSON file was modified")
	}
	if ys := ListYears(); len(ys) != 2 || ys[0] != 2026 {
		t.Errorf("ListYears = %v", ys)
	}
	// starting again must not duplicate or reopen anything
	initData(true)
	if n := count(t, 2026); n != 1 {
		t.Errorf("2026 has %d records after a second startup, want 1", n)
	}
}

func TestListRangeAcrossYearsAndListOpen(t *testing.T) {
	resetIncidentsStore(t)
	mk := func(year, month, day int, content, cat string, coords bool) *Incident {
		in := baseIncident()
		in.Time = time.Date(year, time.Month(month), day, 9, 0, 0, 0, vnLocation)
		in.Content, in.Category = content, cat
		if coords {
			in.Lat, in.Lng = 10.7, 106.7
		}
		if err := Create(in, "u"); err != nil {
			t.Fatal(err)
		}
		return in
	}
	a := mk(2025, 12, 30, "cuối năm 2025", "Va chạm", false)
	b := mk(2026, 1, 2, "đầu năm 2026", "Đông xe", true)
	c := mk(2026, 6, 1, "giữa năm", "Va chạm", false)
	if _, err := EndIncident(2025, a.ID, "u"); err != nil {
		t.Fatal(err)
	}

	from := time.Date(2025, 12, 1, 0, 0, 0, 0, vnLocation)
	to := time.Date(2026, 3, 1, 0, 0, 0, 0, vnLocation)
	list, total, err := ListRange(from, to, "", "", 0, 0)
	if err != nil || total != 2 || len(list) != 2 || list[0].ID != a.ID || list[1].ID != b.ID {
		t.Fatalf("range over a year boundary: total=%d list=%v err=%v (want a then b)", total, list, err)
	}
	if list, total, _ := ListRange(from, to, "Đông xe", "", 0, 0); total != 1 || list[0].ID != b.ID {
		t.Errorf("category filter: total=%d", total)
	}
	page, total, _ := ListRange(from, to, "", "", 1, 1)
	if total != 2 || len(page) != 1 || page[0].ID != b.ID {
		t.Errorf("paging: total=%d page=%v", total, page)
	}

	open, err := ListOpen()
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, in := range open {
		ids[in.ID] = true
	}
	if ids[a.ID] || !ids[b.ID] || !ids[c.ID] || len(open) != 2 {
		t.Errorf("ListOpen = %v, want b and c (the one without coordinates too), not the ended a", ids)
	}
}
