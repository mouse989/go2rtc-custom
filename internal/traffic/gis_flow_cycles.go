package traffic

// gis_flow_cycles.go — "một lượt quét" for the Flow source's per-zone
// counts. Flow capture stores one flow_scans row PER REGION, each stamped
// with its own time (regionStart in runScan), so one collection cycle is a
// handful of rows seconds-to-minutes apart. A zone's Flow rows (one per
// link per scan) have to be folded back into cycles to say "this zone was
// congested N times" instead of "N links were congested".

import (
	"fmt"
	"sort"
	"time"
)

// flowCycleGap is the largest gap between two consecutive region scans
// that still belongs to the same collection cycle: half the configured
// scan interval (a var so tests can pin it).
var flowCycleGap = func() time.Duration { return time.Duration(IntervalMin()) * time.Minute / 2 }

// flowCycleIDs numbers the collection cycles of [from, to]: every distinct
// scanned_at (all regions) is sorted and cut into a new cycle wherever the
// gap to the previous one exceeds flowCycleGap. The result maps a
// scanned_at string — exactly as stored — to its cycle number.
func flowCycleIDs(from, to time.Time) (map[string]int, error) {
	out := map[string]int{}
	if flowCaptureDB == nil {
		return out, nil
	}
	rows, err := flowCaptureDB.Query(`SELECT DISTINCT scanned_at FROM flow_scans WHERE scanned_at >= ? AND scanned_at <= ?`,
		from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, fmt.Errorf("query flow_scans: %w", err)
	}
	defer rows.Close()
	type stamp struct {
		s string
		t time.Time
	}
	var stamps []stamp
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			stamps = append(stamps, stamp{s, t})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(stamps, func(i, j int) bool { return stamps[i].t.Before(stamps[j].t) })
	gap := flowCycleGap()
	cycle := 0
	for i, st := range stamps {
		if i > 0 && st.t.Sub(stamps[i-1].t) > gap {
			cycle++
		}
		out[st.s] = cycle
	}
	return out, nil
}
