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
		"omnia_strategies": nil,
		"omnia_tsd_all":    nil,
		"vds_network":      nil,
		"omnia_graph":      nil,
		"cal_pattern":      {"patterns": "602"},
		"cal_unit":         nil,
		"vds_data":         {"zones": "VDS_1.34.18"},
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

const mockList = "\ufeffSTT;NeoosVds_ZoneID;DetectorUnitID;So_Lan;Lat;Lon;IP_MPLS;Ten_Trong_Ho_So\n" +
	"1;VDS_10.39.7;103907;4;10,783464;106,690807;10.99.99.99;Điểm A\n" +
	"2;VDS_1.34.18;13418;3;10,783464;106,690807;10.99.99.98;Điểm B\n" + // Excel dropped the leading zero
	"3;VDS_8.8.8;080808;1;;;;Không còn\n" +
	"4;rác;xx;;;;;\n"

func upload(t *testing.T, csvText string) (int, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"data": []byte(csvText)})
	rec := httptest.NewRecorder()
	handleList(rec, httptest.NewRequest(http.MethodPost, "/api/itslab/vdslist", bytes.NewReader(body)))
	return rec.Code, rec.Body.String()
}

func TestReconcile(t *testing.T) {
	reset(t)
	m := startMocks()
	defer m.close()
	configure(t, m, mockPass)

	if code, _ := upload(t, "a,b\n1,2\n"); code != 400 {
		t.Fatalf("missing columns accepted: %d", code)
	}
	code, body := upload(t, mockList)
	if code != 200 || !strings.Contains(body, `"rows":3`) || !strings.Contains(body, `"skipped":1`) {
		t.Fatalf("upload: %d %s", code, body)
	}
	saved, _ := os.ReadFile(listFile())
	if strings.Contains(string(saved), "10.99.99") || !strings.Contains(string(saved), "013418") {
		t.Fatalf("saved list must drop other columns and pad codes: %s", saved)
	}

	j := runTemplate(t, "vds_reconcile", nil)
	t.Log("\n" + checks(j))
	var out string
	for name, b := range files(t) {
		if strings.HasSuffix(name, "doi_soat_vds_du.csv") {
			out = b
		}
	}
	state := map[string]string{}
	for _, line := range strings.Split(out, "\n")[1:] {
		f := strings.Split(strings.TrimSpace(line), ",")
		if len(f) >= len(reconcileColumns) {
			state[f[0]] = f[len(reconcileColumns)-2]
		}
	}
	want := map[string]string{"VDS_10.39.7": "AUTO_MATCHED", "VDS_1.34.18": "CONFLICT", "VDS_8.8.8": "HO_SO_ONLY", "VDS_20.8.1": "OMNIA_ONLY"}
	for zone, s := range want {
		if state[zone] != s {
			t.Errorf("%s: %q, want %s\n%s", zone, state[zone], s, out)
		}
	}
	if !strings.Contains(checks(j), "Số làn hồ sơ") {
		t.Error("lane difference not reported")
	}
	assertNoSecrets(t)
}

// The first real run returned an empty map: the run must say so and still read
// what it can.
func TestEmptyLayers(t *testing.T) {
	reset(t)
	mockEmptyLayers = true
	defer func() { mockEmptyLayers = false }()
	m := startMocks()
	defer m.close()
	configure(t, m, mockPass)

	j := runTemplate(t, "basic", nil)
	out := checks(j)
	t.Log("\n" + out)
	for _, want := range []string{"máy chủ trả lớp rỗng", "7008 — danh sách tủ rỗng", "chưa đối soát được", "Tham số detail của biểu đồ"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q", want)
		}
	}
	var names []string
	for name := range files(t) {
		names = append(names, name)
	}
	all := strings.Join(names, " ")
	for _, want := range []string{"trang_sau_dang_nhap.html", "phan_hoi_lop_rong.txt", "pha_den_7008.csv", "nhom_den.json"} {
		if !strings.Contains(all, want) {
			t.Errorf("file %s not saved: %s", want, all)
		}
	}
	assertNoSecrets(t)
}
