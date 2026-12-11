package traffic

// open_export.go — read-only accessors behind the external "open API"
// (internal/openapi): jam-factor points per scan, over a date range or as the
// most recent scan.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// OpenJamPoint is one jam-factor point of one scan.
type OpenJamPoint struct {
	Lat       float64 `json:"lat"`
	Lng       float64 `json:"lng"`
	JamFactor float64 `json:"jam_factor"`
	Label     string  `json:"label,omitempty"`
	Area      string  `json:"area,omitempty"`
	Region    string  `json:"region,omitempty"`
	// Members: how many raw readings were merged into this point (kind
	// "filtered" only).
	Members int `json:"members,omitempty"`
}

// OpenJamScan is one scan's points.
type OpenJamScan struct {
	ScannedAt string         `json:"scanned_at"` // RFC3339, Vietnam time
	Points    []OpenJamPoint `json:"points"`
}

// Jam point kinds.
const (
	JamKindPersistent = "persistent" // points that stay jammed across scans — what the dashboard map shows
	JamKindFiltered   = "filtered"   // every clustered point above the jam threshold in that scan
)

func openScan(scan sheetsPayload, kind string, minJF float64) (OpenJamScan, bool) {
	t, err := time.Parse(time.RFC3339, scan.ScannedAt)
	if err != nil {
		return OpenJamScan{}, false
	}
	out := OpenJamScan{ScannedAt: t.In(vnLocation).Format(time.RFC3339), Points: []OpenJamPoint{}}
	if kind == JamKindFiltered {
		for _, p := range scan.Filtered {
			if p.JamFactor >= minJF {
				out.Points = append(out.Points, OpenJamPoint{Lat: p.Lat, Lng: p.Lng, JamFactor: p.JamFactor, Label: p.Label, Area: p.Area, Region: p.Region, Members: p.Members})
			}
		}
	} else {
		for _, p := range scan.Persistent {
			if p.JamFactor >= minJF {
				out.Points = append(out.Points, OpenJamPoint{Lat: p.Lat, Lng: p.Lng, JamFactor: p.JamFactor, Label: p.Label, Area: p.Area, Region: p.Region})
			}
		}
	}
	return out, true
}

func dailyFileNames(fromDay, toDay string) []string {
	entries, err := os.ReadDir(dataDir())
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || !dailyFileRe.MatchString(e.Name()) {
			continue
		}
		day := strings.TrimSuffix(e.Name(), ".json")
		if (fromDay != "" && day < fromDay) || (toDay != "" && day > toDay) {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

func readDaily(name string) (dailyRecord, bool) {
	var rec dailyRecord
	data, err := os.ReadFile(filepath.Join(dataDir(), name))
	if err != nil || json.Unmarshal(data, &rec) != nil {
		return rec, false
	}
	return rec, true
}

// JamScansInRange returns the stored scans with a timestamp in [from, to],
// oldest first, one entry per scan interval slot. kind is JamKindPersistent
// (default) or JamKindFiltered; points below minJF are dropped.
func JamScansInRange(from, to time.Time, kind string, minJF float64) ([]OpenJamScan, error) {
	out := []OpenJamScan{}
	for _, name := range dailyFileNames(from.In(vnLocation).Format("2006-01-02"), to.In(vnLocation).Format("2006-01-02")) {
		rec, ok := readDaily(name)
		if !ok {
			continue // best-effort: one unreadable day shouldn't fail the request
		}
		for _, scan := range dedupLatestPerSlot(rec.Scans, IntervalMin()) {
			t, err := time.Parse(time.RFC3339, scan.ScannedAt)
			if err != nil || t.Before(from) || t.After(to) {
				continue
			}
			if s, ok := openScan(scan, kind, minJF); ok {
				out = append(out, s)
			}
		}
	}
	return out, nil
}

// LatestJamScan returns the most recent scan with data: the live in-memory
// result for persistent points when the monitor has scanned since start,
// otherwise the newest scan found in the stored daily history. nil when
// nothing has ever been captured.
func LatestJamScan(kind string, minJF float64) (*OpenJamScan, error) {
	if kind != JamKindFiltered {
		if pts, at := getLastPersistent(); !at.IsZero() {
			s := OpenJamScan{ScannedAt: at.In(vnLocation).Format(time.RFC3339), Points: []OpenJamPoint{}}
			for _, p := range pts {
				if p.JamFactor >= minJF {
					s.Points = append(s.Points, OpenJamPoint{Lat: p.Lat, Lng: p.Lng, JamFactor: p.JamFactor, Label: p.Label, Area: p.Area, Region: p.RegionName})
				}
			}
			return &s, nil
		}
	}
	names := dailyFileNames("", "")
	for i := len(names) - 1; i >= 0; i-- {
		rec, ok := readDaily(names[i])
		if !ok || len(rec.Scans) == 0 {
			continue
		}
		scans := append([]sheetsPayload(nil), rec.Scans...)
		sort.Slice(scans, func(a, b int) bool { return scans[a].ScannedAt < scans[b].ScannedAt })
		if s, ok := openScan(scans[len(scans)-1], kind, minJF); ok {
			return &s, nil
		}
	}
	return nil, nil
}
