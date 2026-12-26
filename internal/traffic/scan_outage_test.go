package traffic

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func withFlowServer(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(h)
	prev := trafficFlowURL
	trafficFlowURL = srv.URL
	t.Cleanup(func() { trafficFlowURL = prev; srv.Close() })
}

func TestFetchTrafficRejectsNon200(t *testing.T) {
	withFlowServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"detail":"Failed to fetch token from VietMap: 401"}`))
	})
	r := Region{Name: "R", Enabled: true, Coords: [][2]float64{{10, 106}, {10.1, 106.1}}}
	_, err := fetchTrafficForRegion("k", r)
	if err == nil || !strings.Contains(err.Error(), "HTTP 502") || !strings.Contains(err.Error(), "401") {
		t.Fatalf("want HTTP 502 error with body, got %v", err)
	}
}

// An outage must not wipe the previous live state, record an empty flow
// scan, or clear the error shown in the UI.
func TestRunScanAllRegionsFailKeepsState(t *testing.T) {
	resetFlowCaptureDB(t)
	setTestRegions(t, []Region{
		{Name: "R1", Enabled: true, Coords: [][2]float64{{10, 106}, {10.1, 106.1}}},
		{Name: "R2", Enabled: true, Coords: [][2]float64{{10, 107}, {10.1, 107.1}}},
	})
	withFlowServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"detail":"Failed to fetch token from VietMap: 401"}`))
	})

	prevAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	lastFilteredMu.Lock()
	lastFiltered = []Point{{Lat: 10, Lng: 106, JamFactor: 8}}
	lastPersistent = []Point{{Lat: 10, Lng: 106, JamFactor: 8}}
	lastScannedAt = prevAt
	lastFilteredMu.Unlock()
	t.Cleanup(func() {
		lastFilteredMu.Lock()
		lastFiltered, lastPersistent, lastScannedAt = nil, nil, time.Time{}
		lastFilteredMu.Unlock()
		scanStateMu.Lock()
		lastErr = ""
		scanStateMu.Unlock()
	})

	err := runScan()
	if err == nil || !strings.Contains(err.Error(), "2/2") {
		t.Fatalf("want 2/2 regions failed error, got %v", err)
	}

	pts, at := getLastPersistent()
	if len(pts) != 1 || !at.Equal(prevAt) {
		t.Fatalf("previous state was overwritten: %d pts at %v", len(pts), at)
	}
	scans, lerr := listFlowScans(10)
	if lerr != nil {
		t.Fatal(lerr)
	}
	if len(scans) != 0 {
		t.Fatalf("no flow scan should be recorded for an outage, got %d", len(scans))
	}
	_, _, _, _, _, errStr, _ := getScanState()
	if !strings.Contains(errStr, "401") {
		t.Fatalf("lastErr should carry upstream reason, got %q", errStr)
	}
}

func TestRunScanPartialFailureStillSucceeds(t *testing.T) {
	resetFlowCaptureDB(t)
	setTestRegions(t, []Region{
		{Name: "OK", Enabled: true, Coords: [][2]float64{{10, 106}, {10.1, 106.1}}},
		{Name: "BAD", Enabled: true, Coords: [][2]float64{{20, 106}, {20.1, 106.1}}},
	})
	withFlowServer(t, func(w http.ResponseWriter, r *http.Request) {
		// OK region has bbox starting at lon 106,lat 10; BAD starts at lat 20.
		if strings.Contains(r.URL.RawQuery, "20.0") {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"detail":"boom"}`))
			return
		}
		_, _ = w.Write([]byte(`{"results":[]}`))
	})
	t.Cleanup(func() {
		lastFilteredMu.Lock()
		lastFiltered, lastPersistent, lastScannedAt = nil, nil, time.Time{}
		lastFilteredMu.Unlock()
		scanStateMu.Lock()
		lastErr = ""
		scanStateMu.Unlock()
	})

	if err := runScan(); err != nil {
		t.Fatalf("partial failure should not fail the scan: %v", err)
	}
	_, _, _, _, _, errStr, _ := getScanState()
	if !strings.Contains(errStr, "1/2") || !strings.Contains(errStr, "BAD") {
		t.Fatalf("partial error should be surfaced, got %q", errStr)
	}
}
