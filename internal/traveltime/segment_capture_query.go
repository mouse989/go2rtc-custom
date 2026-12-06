package traveltime

// segment_capture_query.go — read-side helpers over the per-leg ("chặng")
// capture store for analysis across a date range (www/thong-ke.html's
// "phân tích từng chặng", via internal/traffic). A range can span several
// month files; only months whose file already exists are read (reading
// never creates an empty past-month file).

import (
	"database/sql"
	"fmt"
	"os"
	"strings"
	"time"
)

// LegKey identifies one leg of one route as it was when measured: its
// endpoints are stored with every reading, so readings taken before a
// route's points were edited carry different coordinates and can be told
// apart from the current geometry.
type LegKey struct {
	RouteID  string  `json:"routeId"`
	LegIndex int     `json:"legIndex"`
	FromLat  float64 `json:"fromLat"`
	FromLng  float64 `json:"fromLng"`
	ToLat    float64 `json:"toLat"`
	ToLng    float64 `json:"toLng"`
}

// LegAggregate sums one leg's readings over a range.
type LegAggregate struct {
	LegKey
	Count          int     // readings with base_sec > 0
	CongestedCount int     // of those, tti >= minTTI
	DurSum         float64 // Σ duration_sec
	BaseSum        float64 // Σ base_sec
	LenSum         float64 // Σ length_m
	LatestAt       string  // RFC3339 UTC, newest reading
	LastCongested  string  // RFC3339 UTC, newest reading with tti >= minTTI ("" if none)
}

// LegReading is one leg's single measurement.
type LegReading struct {
	LegKey
	At          time.Time
	DurationSec int
	BaseSec     int
}

// segmentMonthKeysInRange returns the month keys touching [from, to] whose
// DB file exists.
func segmentMonthKeysInRange(from, to time.Time) []string {
	segmentCaptureMu.Lock()
	dir := segmentCaptureDir
	segmentCaptureMu.Unlock()

	f, t := from.In(loc()), to.In(loc())
	cur := time.Date(f.Year(), f.Month(), 1, 0, 0, 0, 0, loc())
	end := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, loc())
	var keys []string
	for !cur.After(end) {
		key := cur.Format("2006-01")
		if _, err := os.Stat(segmentMonthDBPath(dir, key)); err == nil {
			keys = append(keys, key)
		}
		cur = cur.AddDate(0, 1, 0)
	}
	return keys
}

// routeIDChunks splits ids for IN (...) clauses (SQLite variable limits).
func routeIDChunks(ids []string, size int) [][]string {
	var out [][]string
	for len(ids) > size {
		out = append(out, ids[:size])
		ids = ids[size:]
	}
	if len(ids) > 0 {
		out = append(out, ids)
	}
	return out
}

func inPlaceholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// AggregateLegs sums every leg reading of routeIDs within [from, to] —
// aggregated in SQL (a whole GIS layer's legs over weeks is far too many
// rows to ship individually), then merged across month files.
func AggregateLegs(routeIDs []string, from, to time.Time, minTTI float64) ([]LegAggregate, error) {
	if len(routeIDs) == 0 {
		return nil, nil
	}
	fromStr, toStr := from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339)
	merged := map[LegKey]*LegAggregate{}
	var order []LegKey
	for _, month := range segmentMonthKeysInRange(from, to) {
		db, err := segmentDBForMonth(month)
		if err != nil {
			return nil, err
		}
		for _, chunk := range routeIDChunks(routeIDs, 400) {
			args := []any{minTTI, minTTI}
			for _, id := range chunk {
				args = append(args, id)
			}
			args = append(args, fromStr, toStr)
			rows, err := db.Query(`
				SELECT s.route_id, l.leg_index, l.from_lat, l.from_lng, l.to_lat, l.to_lng,
				       COUNT(*), SUM(CASE WHEN l.tti >= ? THEN 1 ELSE 0 END),
				       SUM(l.duration_sec), SUM(l.base_sec), SUM(l.length_m),
				       MAX(s.scanned_at), COALESCE(MAX(CASE WHEN l.tti >= ? THEN s.scanned_at END), '')
				FROM route_segments l JOIN route_segment_scans s ON s.id = l.scan_id
				WHERE s.route_id IN (`+inPlaceholders(len(chunk))+`)
				  AND s.scanned_at >= ? AND s.scanned_at <= ? AND l.base_sec > 0
				GROUP BY s.route_id, l.leg_index, l.from_lat, l.from_lng, l.to_lat, l.to_lng`, args...)
			if err != nil {
				return nil, fmt.Errorf("aggregate legs (%s): %w", month, err)
			}
			err = scanLegAggregates(rows, merged, &order)
			rows.Close()
			if err != nil {
				return nil, err
			}
		}
	}
	out := make([]LegAggregate, 0, len(order))
	for _, k := range order {
		out = append(out, *merged[k])
	}
	return out, nil
}

func scanLegAggregates(rows *sql.Rows, merged map[LegKey]*LegAggregate, order *[]LegKey) error {
	for rows.Next() {
		var a LegAggregate
		if err := rows.Scan(&a.RouteID, &a.LegIndex, &a.FromLat, &a.FromLng, &a.ToLat, &a.ToLng,
			&a.Count, &a.CongestedCount, &a.DurSum, &a.BaseSum, &a.LenSum, &a.LatestAt, &a.LastCongested); err != nil {
			return err
		}
		m := merged[a.LegKey]
		if m == nil {
			cp := a
			merged[a.LegKey] = &cp
			*order = append(*order, a.LegKey)
			continue
		}
		m.Count += a.Count
		m.CongestedCount += a.CongestedCount
		m.DurSum += a.DurSum
		m.BaseSum += a.BaseSum
		m.LenSum += a.LenSum
		if a.LatestAt > m.LatestAt {
			m.LatestAt = a.LatestAt
		}
		if a.LastCongested > m.LastCongested {
			m.LastCongested = a.LastCongested
		}
	}
	return rows.Err()
}

// QueryLegReadings returns every individual leg reading of routeIDs within
// [from, to] (base_sec > 0), for time-of-day / per-day breakdowns of one
// zone's or one leg's own readings.
func QueryLegReadings(routeIDs []string, from, to time.Time) ([]LegReading, error) {
	if len(routeIDs) == 0 {
		return nil, nil
	}
	fromStr, toStr := from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339)
	var out []LegReading
	for _, month := range segmentMonthKeysInRange(from, to) {
		db, err := segmentDBForMonth(month)
		if err != nil {
			return nil, err
		}
		for _, chunk := range routeIDChunks(routeIDs, 400) {
			args := []any{}
			for _, id := range chunk {
				args = append(args, id)
			}
			args = append(args, fromStr, toStr)
			rows, err := db.Query(`
				SELECT s.route_id, l.leg_index, l.from_lat, l.from_lng, l.to_lat, l.to_lng,
				       s.scanned_at, l.duration_sec, l.base_sec
				FROM route_segments l JOIN route_segment_scans s ON s.id = l.scan_id
				WHERE s.route_id IN (`+inPlaceholders(len(chunk))+`)
				  AND s.scanned_at >= ? AND s.scanned_at <= ? AND l.base_sec > 0`, args...)
			if err != nil {
				return nil, fmt.Errorf("query leg readings (%s): %w", month, err)
			}
			for rows.Next() {
				var r LegReading
				var at string
				if err := rows.Scan(&r.RouteID, &r.LegIndex, &r.FromLat, &r.FromLng, &r.ToLat, &r.ToLng,
					&at, &r.DurationSec, &r.BaseSec); err != nil {
					rows.Close()
					return nil, err
				}
				if r.At, err = time.Parse(time.RFC3339, at); err != nil {
					continue
				}
				out = append(out, r)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// RecordRouteLegs is recordRouteSegments' exported form — used by
// internal/traffic's tests to seed per-leg readings (same precedent as
// CreateRoute); production writes only ever come from runOnce.
func RecordRouteLegs(routeID, routeName string, at time.Time, legs []RouteLegStat) error {
	return recordRouteSegments(routeID, routeName, at, legs)
}
