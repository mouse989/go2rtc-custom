package itslab

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/internal/app"
	"github.com/AlexxIT/go2rtc/internal/auth"
)

func reset(t *testing.T) {
	t.Helper()
	app.ConfigPath = filepath.Join(t.TempDir(), "go2rtc.yaml")
	mu.Lock()
	cfg, omniaPass, vdsPass, fails = Config{}, "", "", map[string]int{}
	mu.Unlock()
	jobMu.Lock()
	current, cancelRun = nil, nil
	jobMu.Unlock()
}

func configure(t *testing.T, m mocks, pass string) {
	t.Helper()
	sum := sha256.Sum256(m.vds.Certificate().Raw)
	in := configInput{Config: Config{OmniaURL: m.omnia.URL + omniaBase, OmniaUser: mockUser, CalendarURL: m.calendar.URL + "/CalendarEditor",
		VDSURL: m.vds.URL, VDSUser: mockUser}, OmniaPass: pass, VDSPass: pass}
	if err := saveConfig(in); err != nil {
		t.Fatal(err)
	}
	in.VDSCert = hex.EncodeToString(sum[:])
	if err := saveConfig(in); err != nil {
		t.Fatal(err)
	}
}

func runTemplate(t *testing.T, id string, params map[string]string) *Job {
	t.Helper()
	job, err := start(runInput{Template: id, Params: params})
	if err != nil {
		t.Fatal(err)
	}
	// the result file is written last
	file := filepath.Join(resultsDir(), job.ID, "ket_qua.json")
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if b, err := os.ReadFile(file); err == nil {
			var j Job
			if json.Unmarshal(b, &j) == nil {
				return &j
			}
		}
	}
	t.Fatal("run did not finish")
	return nil
}

func checks(j *Job) string {
	var b strings.Builder
	for _, c := range j.Checks {
		b.WriteString(c.Status + " | " + c.Name + " | " + c.Detail + "\n")
	}
	return b.String()
}

// files returns every saved file of every run.
func files(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, id := range runIDs() {
		entries, err := os.ReadDir(filepath.Join(resultsDir(), id))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			b, _ := os.ReadFile(filepath.Join(resultsDir(), id, e.Name()))
			out[id+"/"+e.Name()] = string(b)
		}
	}
	return out
}

func assertNoSecrets(t *testing.T) {
	t.Helper()
	all := files(t)
	if b, err := os.ReadFile(configFile()); err == nil {
		all["itslab.json (password only)"] = strings.ReplaceAll(string(b), mockUser, "")
	}
	for name, body := range all {
		for _, secret := range []string{mockPass, mockSession, mockAuth, mockViewState, mockAccess, mockRefresh, mockUser,
			"someone@example.com", "Nguyen Van B", "Ông C", "0909", "CODE-123456"} {
			if strings.Contains(body, secret) {
				t.Errorf("%s contains %q", name, secret)
			}
		}
	}
}

func TestBasicAgainstMocks(t *testing.T) {
	reset(t)
	m := startMocks()
	defer m.close()
	configure(t, m, mockPass)

	j := runTemplate(t, "basic", nil)
	t.Log("\n" + checks(j))
	if j.Status != "done" {
		t.Fatalf("status %s", j.Status)
	}
	for _, c := range j.Checks {
		if c.Status == "fail" {
			t.Errorf("failed: %s — %s", c.Name, c.Detail)
		}
	}
	for _, want := range []string{"pha_den_1006.csv", "tu_den.csv", "vds_thiet_bi.csv", "vds_luu_luong_phut.csv", "lich_kich_ban.csv"} {
		if !strings.Contains(strings.Join(j.Files, " "), want) {
			t.Errorf("missing %s in %v", want, j.Files)
		}
	}
	if !strings.Contains(checks(j), "TÁCH được theo điểm") {
		t.Error("vehicle chart should split by zone")
	}
	assertNoSecrets(t)
	for name, body := range files(t) {
		if strings.HasSuffix(name, "TrafficlightControllersAlarm.csv") && !strings.Contains(body, "'=cmd()") {
			t.Errorf("formula not neutralised: %s", body)
		}
		if strings.HasSuffix(name, "pha_den_1006.csv") && (!strings.Contains(body, "A1 Đi thẳng") || !strings.Contains(body, "GREEN")) {
			t.Errorf("signal csv: %s", body)
		}
	}

	rec := httptest.NewRecorder()
	handleDownload(rec, httptest.NewRequest("GET", "/api/itslab/download", nil))
	z, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil || len(z.File) < 10 {
		t.Fatalf("zip: %v", err)
	}
}

func TestOtherTemplates(t *testing.T) {
	reset(t)
	m := startMocks()
	defer m.close()
	configure(t, m, mockPass)
	for id, params := range map[string]map[string]string{
		"omnia_graph": nil,
		"cal_pattern": {"patterns": "602"},
		"cal_unit":    nil,
		"vds_data":    {"zones": "VDS_1.34.18"},
	} {
		j := runTemplate(t, id, params)
		t.Log(id + "\n" + checks(j))
		for _, c := range j.Checks {
			if c.Status == "fail" {
				t.Errorf("%s: %s — %s", id, c.Name, c.Detail)
			}
		}
		if id == "cal_pattern" && !strings.Contains(checks(j), "đọc được bảng plan 2 khung") {
			t.Errorf("calendar slots: %s", checks(j))
		}
	}
	assertNoSecrets(t)
}

func TestWrongPasswordStopsAfterThree(t *testing.T) {
	reset(t)
	m := startMocks()
	defer m.close()
	configure(t, m, "sai-mat-khau-1!")
	for range 3 {
		runTemplate(t, "omnia_conn", nil)
		time.Sleep(2 * time.Millisecond)
	}
	j := runTemplate(t, "omnia_conn", nil)
	if !strings.Contains(checks(j), "3 lần") || len(j.Steps) != 0 {
		t.Fatalf("fourth attempt must not reach the server: %s %+v", checks(j), j.Steps)
	}
}

func TestChangedCertificateIsRefused(t *testing.T) {
	reset(t)
	m := startMocks()
	defer m.close()
	configure(t, m, mockPass)
	mu.Lock()
	cfg.VDSCert = strings.Repeat("ab", 32)
	mu.Unlock()
	j := runTemplate(t, "vds_conn", nil)
	if !strings.Contains(checks(j), "KHÁC") {
		t.Fatalf("%s", checks(j))
	}
}

func TestPasswordDroppedWhenServerChanges(t *testing.T) {
	reset(t)
	m := startMocks()
	defer m.close()
	configure(t, m, mockPass)
	mu.Lock()
	in := configInput{Config: cfg}
	mu.Unlock()
	in.OmniaURL, in.VDSURL = "http://192.0.2.1/x", "https://192.0.2.2"
	if err := saveConfig(in); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if omniaPass != "" || vdsPass != "" || cfg.VDSCert != "" {
		t.Fatal("password or pin carried over to another server")
	}
}

func TestAdminOnly(t *testing.T) {
	reset(t)
	h := admin(handleConfig)
	for _, c := range []struct {
		user *auth.User
		want int
	}{{nil, 403}, {&auth.User{Role: "viewer", Tabs: []string{"monitor", "config", "itslab"}}, 403}, {&auth.User{Role: auth.RoleAdmin}, 200}} {
		req := httptest.NewRequest(http.MethodGet, "/api/itslab/config", nil)
		if c.user != nil {
			req = req.WithContext(auth.ContextWithUser(req.Context(), c.user))
		}
		rec := httptest.NewRecorder()
		h(rec, req)
		body, _ := io.ReadAll(rec.Body)
		if rec.Code != c.want {
			t.Errorf("%+v: %d %s", c.user, rec.Code, body)
		}
	}
}
