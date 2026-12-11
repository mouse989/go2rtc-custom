package traveltime

// open_export.go — read-only accessors behind the external "open API"
// (internal/openapi): TTI measurements per route over a date range, or the
// latest measurement of every route.

import (
	"sort"
	"time"
)

// logBefore reports whether a was measured before b (parsed — the stored
// RFC3339Nano strings don't always sort chronologically as text).
func logBefore(a, b LogEntry) bool {
	ta, oka := parseLogTime(a.Timestamp)
	tb, okb := parseLogTime(b.Timestamp)
	if oka && okb {
		return ta.Before(tb)
	}
	return a.Timestamp < b.Timestamp
}

func parseLogTime(s string) (time.Time, bool) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// LogsInRange returns every measurement with a timestamp in [from, to]
// (oldest first), optionally for one route only (routeID "" = all routes).
func LogsInRange(from, to time.Time, routeID string) ([]LogEntry, error) {
	out := []LogEntry{}
	l := loc()
	for d := time.Date(from.In(l).Year(), from.In(l).Month(), from.In(l).Day(), 0, 0, 0, 0, l); !d.After(to.In(l)); d = d.AddDate(0, 0, 1) {
		entries, err := getLogs(d.Format("2006-01-02"), 0)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if routeID != "" && e.RouteID != routeID {
				continue
			}
			if t, ok := parseLogTime(e.Timestamp); ok && !t.Before(from) && !t.After(to) {
				out = append(out, e)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return logBefore(out[i], out[j]) })
	return out, nil
}

// LatestPerRoute returns, for every route that has at least one measurement
// within the last maxDaysBack days (today included), its most recent one.
func LatestPerRoute(maxDaysBack int) ([]LogEntry, error) {
	latest := map[string]LogEntry{}
	l := loc()
	today := time.Now().In(l)
	for back := 0; back <= maxDaysBack; back++ {
		entries, err := getLogs(today.AddDate(0, 0, -back).Format("2006-01-02"), 0)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if cur, ok := latest[e.RouteID]; !ok || logBefore(cur, e) {
				latest[e.RouteID] = e
			}
		}
		// A route measured on a later day always beats an earlier day, so once
		// every known route has an entry there is nothing older to look for.
		missing := false
		for _, r := range listRoutes() {
			if _, ok := latest[r.ID]; !ok {
				missing = true
				break
			}
		}
		if !missing {
			break
		}
	}
	out := make([]LogEntry, 0, len(latest))
	for _, e := range latest {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RouteName < out[j].RouteName })
	return out, nil
}
