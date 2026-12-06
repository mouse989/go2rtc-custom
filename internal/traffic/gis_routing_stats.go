package traffic

// gis_routing_stats.go — www/thong-ke.html's PRIMARY data source: TTI per
// GIS zone ("khu vực") computed from internal/traveltime's Routing
// measurements (real travel minutes per tracked route), not from Flow
// Capture's JamFactor/speed readings (gis_stats.go — kept as the
// "phát hiện" tool for finding new zones/routes worth tracking).
//
// A zone's routes are every traveltime.Route linked to it
// (Route.GisLayerID/GisFeatureID — auto-generated or manually linked).
// Zone TTI = Σ duration / Σ base duration over every measurement of every
// one of its routes in [from, to] — the ratio of sums, so a short route
// can't skew the result the way a plain average of per-route TTIs would,
// and it's the same TTI definition a single route already uses across its
// own legs (collector.go's getRouteStats). LOS comes from that TTI.

import (
	"fmt"
	"sort"
	"time"

	"github.com/AlexxIT/go2rtc/internal/gis"
	"github.com/AlexxIT/go2rtc/internal/trafficmetrics"
	"github.com/AlexxIT/go2rtc/internal/traveltime"
)

// GisRouteStat is one component route's own stats within its zone.
type GisRouteStat struct {
	RouteID     string `json:"routeId"`
	Name        string `json:"name"`
	Direction   string `json:"direction,omitempty"`
	Source      string `json:"source,omitempty"`
	Origin      string `json:"origin"`
	Destination string `json:"destination"`
	Waypoints   string `json:"waypoints,omitempty"`

	MeasureCount   int     `json:"measureCount"`   // lượt đo có dữ liệu trong khoảng
	CongestedCount int     `json:"congestedCount"` // lượt đo TTI >= minTTI
	TTI            float64 `json:"tti"`            // Σ duration / Σ base
	LOSLabel       string  `json:"losLabel"`       // "" khi chưa có lượt đo nào
	AvgDurationSec float64 `json:"avgDurationSec"`
	AvgBaseSec     float64 `json:"avgBaseSec"`
	AvgLengthM     float64 `json:"avgLengthM"`
	LatestTTI      float64 `json:"latestTti,omitempty"`
	LatestAt       string  `json:"latestAt,omitempty"`
	LastSeenAt     string  `json:"lastSeenAt,omitempty"` // lượt đo ùn gần nhất

	durSum, baseSum, lenSum float64
	latest, lastCongested   time.Time
}

// GisRoutingAreaStat is one zone's aggregate over its component routes.
type GisRoutingAreaStat struct {
	FeatureID string       `json:"featureId"`
	Label     string       `json:"label"`
	Kind      string       `json:"kind"`
	RadiusM   float64      `json:"radiusM"`
	Lat       float64      `json:"lat,omitempty"`
	Lng       float64      `json:"lng,omitempty"`
	Line      [][2]float64 `json:"line,omitempty"`

	RouteCount int `json:"routeCount"`
	// CycleCount: collection cycles (one scheduler run = one timestamp
	// shared by every route) with at least one measurement for this zone.
	// CongestedCount: of those, how many had the ZONE's own TTI at that
	// cycle >= minTTI — "số lần ùn" at zone level.
	CycleCount     int     `json:"cycleCount"`
	CongestedCount int     `json:"congestedCount"`
	TTI            float64 `json:"tti"`
	LOSLabel       string  `json:"losLabel"`
	// AvgDurationSec/AvgBaseSec: average per cycle of the zone's summed
	// travel time (all its routes together) — "thời gian đi" of the zone.
	AvgDurationSec float64        `json:"avgDurationSec"`
	AvgBaseSec     float64        `json:"avgBaseSec"`
	LatestTTI      float64        `json:"latestTti,omitempty"`
	LatestAt       string         `json:"latestAt,omitempty"`
	LastSeenAt     string         `json:"lastSeenAt,omitempty"`
	Routes         []GisRouteStat `json:"routes"`
}

// GisRoutingReport is computeGisRoutingStats' full result.
type GisRoutingReport struct {
	LayerID   string               `json:"layerId"`
	LayerName string               `json:"layerName"`
	Areas     []GisRoutingAreaStat `json:"areas"`
}

// routingMeasurement is one parsed traveltime.LogEntry.
type routingMeasurement struct {
	at       time.Time
	cycle    string // LogEntry.Timestamp — identical for every route in one scheduler run
	routeID  string
	durSec   float64
	baseSec  float64
	lengthM  float64
	routeTTI float64
}

// readRoutingMeasurements loads every travel-time log entry in [from, to]
// for the given routes, from the Vietnam-local daily log files that range
// touches.
func readRoutingMeasurements(from, to time.Time, routeIDs map[string]bool) ([]routingMeasurement, error) {
	if len(routeIDs) == 0 {
		return nil, nil
	}
	startLocal, endLocal := from.In(vnLocation), to.In(vnLocation)
	start := time.Date(startLocal.Year(), startLocal.Month(), startLocal.Day(), 0, 0, 0, 0, vnLocation)
	end := time.Date(endLocal.Year(), endLocal.Month(), endLocal.Day(), 0, 0, 0, 0, vnLocation)

	var out []routingMeasurement
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		entries, err := traveltime.GetLogsForDate(d.Format("2006-01-02"), 0)
		if err != nil {
			return nil, fmt.Errorf("read travel logs %s: %w", d.Format("2006-01-02"), err)
		}
		for _, e := range entries {
			if !routeIDs[e.RouteID] || e.BaseSec <= 0 {
				continue
			}
			at, err := time.Parse(time.RFC3339Nano, e.Timestamp)
			if err != nil || at.Before(from) || at.After(to) {
				continue
			}
			out = append(out, routingMeasurement{
				at: at, cycle: e.Timestamp, routeID: e.RouteID,
				durSec: float64(e.DurationSec), baseSec: float64(e.BaseSec),
				lengthM: float64(e.LengthM), routeTTI: e.TTI,
			})
		}
	}
	return out, nil
}

// zoneRoutes returns every route linked to layerID, grouped by feature ID.
func zoneRoutes(layerID string) map[string][]*traveltime.Route {
	out := map[string][]*traveltime.Route{}
	for _, r := range traveltime.ListRoutes() {
		if r.GisLayerID == layerID && r.GisFeatureID != "" {
			out[r.GisFeatureID] = append(out[r.GisFeatureID], r)
		}
	}
	return out
}

func ratioTTI(dur, base float64) float64 {
	if base <= 0 {
		return 0
	}
	return round2(dur / base)
}

// computeGisRoutingStats answers "TTI/LOS của từng khu vực GIS trong
// [from, to], tính từ số phút đi thực tế của các tuyến Routing thuộc khu
// vực đó". Every feature in the layer gets a row, including ones with no
// linked route yet (RouteCount 0, empty LOS) — same "complete fixed list"
// convention computeGisStats follows.
func computeGisRoutingStats(layerID string, from, to time.Time, minTTI float64) (*GisRoutingReport, error) {
	if err := validateHistoryRange(from, to); err != nil {
		return nil, err
	}
	if minTTI <= 0 {
		minTTI = defaultHotspotMinTTI
	}
	layer, ok := gis.GetLayer(layerID)
	if !ok {
		return nil, fmt.Errorf("gis layer not found: %s", layerID)
	}

	byFeature := zoneRoutes(layerID)
	routeIDs := map[string]bool{}
	for _, rs := range byFeature {
		for _, r := range rs {
			routeIDs[r.ID] = true
		}
	}
	ms, err := readRoutingMeasurements(from, to, routeIDs)
	if err != nil {
		return nil, err
	}
	byRoute := map[string][]routingMeasurement{}
	for _, m := range ms {
		byRoute[m.routeID] = append(byRoute[m.routeID], m)
	}

	losLevels := trafficmetrics.GetConfig().LOSLevels
	report := &GisRoutingReport{LayerID: layerID, LayerName: layer.Name, Areas: []GisRoutingAreaStat{}}

	for _, f := range gis.ListFeatures(layerID) {
		area := GisRoutingAreaStat{
			FeatureID: f.ID, Label: f.Label, Kind: string(f.Kind), RadiusM: f.RadiusM,
			Lat: f.Lat, Lng: f.Lng, Line: f.Line, Routes: []GisRouteStat{},
		}
		type cycleAgg struct {
			dur, base float64
			at        time.Time
		}
		cycles := map[string]*cycleAgg{}

		for _, r := range byFeature[f.ID] {
			rs := GisRouteStat{
				RouteID: r.ID, Name: r.Name, Direction: r.Direction, Source: r.Source,
				Origin: r.Origin, Destination: r.Destination, Waypoints: r.Waypoints,
			}
			for _, m := range byRoute[r.ID] {
				rs.MeasureCount++
				rs.durSum += m.durSec
				rs.baseSum += m.baseSec
				rs.lenSum += m.lengthM
				tti := ratioTTI(m.durSec, m.baseSec)
				if tti >= minTTI {
					rs.CongestedCount++
					if m.at.After(rs.lastCongested) {
						rs.lastCongested = m.at
					}
				}
				if m.at.After(rs.latest) {
					rs.latest = m.at
					rs.LatestTTI = tti
				}
				c := cycles[m.cycle]
				if c == nil {
					c = &cycleAgg{at: m.at}
					cycles[m.cycle] = c
				}
				c.dur += m.durSec
				c.base += m.baseSec
			}
			if rs.MeasureCount > 0 {
				n := float64(rs.MeasureCount)
				rs.TTI = ratioTTI(rs.durSum, rs.baseSum)
				rs.LOSLabel = trafficmetrics.ClassifyLOS(rs.TTI, losLevels).Label
				rs.AvgDurationSec = round2(rs.durSum / n)
				rs.AvgBaseSec = round2(rs.baseSum / n)
				rs.AvgLengthM = round2(rs.lenSum / n)
				rs.LatestAt = rs.latest.UTC().Format(time.RFC3339)
				if !rs.lastCongested.IsZero() {
					rs.LastSeenAt = rs.lastCongested.UTC().Format(time.RFC3339)
				}
			}
			area.Routes = append(area.Routes, rs)
		}
		sort.Slice(area.Routes, func(i, j int) bool { return area.Routes[i].Name < area.Routes[j].Name })
		area.RouteCount = len(area.Routes)

		var durSum, baseSum float64
		var latest, lastCongested time.Time
		for _, c := range cycles {
			area.CycleCount++
			durSum += c.dur
			baseSum += c.base
			tti := ratioTTI(c.dur, c.base)
			if tti >= minTTI {
				area.CongestedCount++
				if c.at.After(lastCongested) {
					lastCongested = c.at
				}
			}
			if c.at.After(latest) {
				latest = c.at
				area.LatestTTI = tti
			}
		}
		if area.CycleCount > 0 {
			n := float64(area.CycleCount)
			area.TTI = ratioTTI(durSum, baseSum)
			area.LOSLabel = trafficmetrics.ClassifyLOS(area.TTI, losLevels).Label
			area.AvgDurationSec = round2(durSum / n)
			area.AvgBaseSec = round2(baseSum / n)
			area.LatestAt = latest.UTC().Format(time.RFC3339)
			if !lastCongested.IsZero() {
				area.LastSeenAt = lastCongested.UTC().Format(time.RFC3339)
			}
		}
		report.Areas = append(report.Areas, area)
	}
	return report, nil
}

// computeGisRoutingTimeline is computeGisAreaTimeline's Routing
// counterpart: the same 48-slot time-of-day + per-day breakdown, but each
// "reading" is one collection cycle, its TTI = Σ duration / Σ base of the
// zone's routes in that cycle (or just routeID's own, when routeID is set
// — "khi cần vẫn có thể xem được TTI các tuyến thành phần"). A slot's
// AvgTTI is likewise Σ duration / Σ base over every cycle in it; Count is
// how many cycles reached minTTI.
func computeGisRoutingTimeline(layerID, featureID, routeID string, from, to time.Time, minTTI float64) (*GisAreaTimeline, error) {
	if err := validateHistoryRange(from, to); err != nil {
		return nil, err
	}
	if _, ok := gis.GetLayer(layerID); !ok {
		return nil, fmt.Errorf("gis layer not found: %s", layerID)
	}
	feature, ok := gis.GetFeature(featureID)
	if !ok || feature.LayerID != layerID {
		return nil, fmt.Errorf("gis feature not found in layer: %s", featureID)
	}
	if minTTI <= 0 {
		minTTI = defaultHotspotMinTTI
	}

	label := feature.Label
	routeIDs := map[string]bool{}
	for _, r := range zoneRoutes(layerID)[featureID] {
		if routeID == "" || r.ID == routeID {
			routeIDs[r.ID] = true
			if routeID != "" {
				label = r.Name
			}
		}
	}
	if routeID != "" && !routeIDs[routeID] {
		return nil, fmt.Errorf("route %s is not linked to this zone", routeID)
	}

	tl := &GisAreaTimeline{
		FeatureID: featureID, Label: label,
		From: from.UTC().Format(time.RFC3339), To: to.UTC().Format(time.RFC3339),
		MinTTI: minTTI, Slots: make([]GisAreaTimelineSlot, 48),
	}
	for i := range tl.Slots {
		tl.Slots[i] = GisAreaTimelineSlot{Slot: i, Label: hotspotTimelineSlotLabel(i)}
	}
	tl.Days = gisAreaTimelineEmptyDays(from, to)

	ms, err := readRoutingMeasurements(from, to, routeIDs)
	if err != nil {
		return nil, err
	}
	type cycleAgg struct {
		dur, base float64
		at        time.Time
	}
	cycles := map[string]*cycleAgg{}
	for _, m := range ms {
		c := cycles[m.cycle]
		if c == nil {
			c = &cycleAgg{at: m.at}
			cycles[m.cycle] = c
		}
		c.dur += m.durSec
		c.base += m.baseSec
	}

	dayIndex := make(map[string]int, len(tl.Days))
	for i, d := range tl.Days {
		dayIndex[d.Date] = i
	}
	var slotDur, slotBase [48]float64
	dayDur := make([]float64, len(tl.Days))
	dayBase := make([]float64, len(tl.Days))
	dayCounts := make([]map[string]int, 48)

	for _, c := range cycles {
		local := c.at.In(vnLocation)
		slot := local.Hour()*2 + local.Minute()/30
		dateStr := local.Format("2006-01-02")
		di, inRange := dayIndex[dateStr]

		tl.Slots[slot].ReadingCount++
		slotDur[slot] += c.dur
		slotBase[slot] += c.base
		if inRange {
			tl.Days[di].ReadingCount++
			dayDur[di] += c.dur
			dayBase[di] += c.base
		}
		if ratioTTI(c.dur, c.base) < minTTI {
			continue
		}
		tl.Slots[slot].Count++
		if dayCounts[slot] == nil {
			dayCounts[slot] = map[string]int{}
		}
		dayCounts[slot][dateStr]++
		if inRange {
			tl.Days[di].Count++
		}
	}

	for i := range tl.Slots {
		tl.Slots[i].AvgTTI = ratioTTI(slotDur[i], slotBase[i])
		counts := dayCounts[i]
		if len(counts) == 0 {
			continue
		}
		dates := make([]string, 0, len(counts))
		for d := range counts {
			dates = append(dates, d)
		}
		sort.Strings(dates)
		for _, d := range dates {
			weekday := ""
			if t, err := time.ParseInLocation("2006-01-02", d, vnLocation); err == nil {
				weekday = weekdayNamesVI[t.Weekday()]
			}
			tl.Slots[i].ByDay = append(tl.Slots[i].ByDay, GisAreaTimelineDayCount{Date: d, Weekday: weekday, Count: counts[d]})
		}
	}
	for i := range tl.Days {
		tl.Days[i].AvgTTI = ratioTTI(dayDur[i], dayBase[i])
	}
	return tl, nil
}
