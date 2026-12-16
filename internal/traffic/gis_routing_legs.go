package traffic

// gis_routing_legs.go — "phân tích từng chặng" for www/thong-ke.html's
// Routing source: TTI per leg (chặng — the stretch between two consecutive
// points of a tracked route, ~300 m for routes generated from GIS) instead
// of only the zone/route aggregate. Leg readings come from internal/
// traveltime's per-leg capture store (one row per leg per collection run).
// Only readings whose endpoints still match the route's CURRENT points
// count: a route edited since keeps its old readings under different
// coordinates, which no longer describe any of its current legs.

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/AlexxIT/go2rtc/internal/gis"
	"github.com/AlexxIT/go2rtc/internal/trafficmetrics"
	"github.com/AlexxIT/go2rtc/internal/traveltime"
)

// ratioReading is one TTI reading as duration/base seconds.
type ratioReading struct {
	at        time.Time
	dur, base float64
}

// fillRatioTimeline buckets readings into tl's 48 Vietnam-local slots and
// its days: AvgTTI = Σ duration / Σ base, Count = readings >= minTTI, with
// each slot's per-day drill-down (ByDay).
func fillRatioTimeline(tl *GisAreaTimeline, readings []ratioReading, minTTI float64) {
	dayIndex := make(map[string]int, len(tl.Days))
	for i, d := range tl.Days {
		dayIndex[d.Date] = i
	}
	var slotDur, slotBase [48]float64
	dayDur := make([]float64, len(tl.Days))
	dayBase := make([]float64, len(tl.Days))
	dayCounts := make([]map[string]int, 48)

	for _, r := range readings {
		local := r.at.In(vnLocation)
		slot := local.Hour()*2 + local.Minute()/30
		dateStr := local.Format("2006-01-02")
		di, inRange := dayIndex[dateStr]

		tl.Slots[slot].ReadingCount++
		slotDur[slot] += r.dur
		slotBase[slot] += r.base
		if inRange {
			tl.Days[di].ReadingCount++
			dayDur[di] += r.dur
			dayBase[di] += r.base
		}
		if ratioTTI(r.dur, r.base) < minTTI {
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
}

// routeLegPoints returns a route's points in travel order — origin,
// waypoints, destination — as [lat,lng]; leg i runs pts[i] → pts[i+1].
func routeLegPoints(r *traveltime.Route) [][2]float64 {
	var pts [][2]float64
	add := func(s string) {
		if lat, lng, ok := parseLatLng(s); ok {
			pts = append(pts, [2]float64{lat, lng})
		}
	}
	add(r.Origin)
	if r.Waypoints != "" {
		for _, wp := range strings.Split(r.Waypoints, "|") {
			add(wp)
		}
	}
	add(r.Destination)
	return pts
}

// legCoordTolerance: leg endpoints are stored parsed from the very same
// "lat,lng" strings, so they match exactly; this only absorbs float noise.
const legCoordTolerance = 1e-6

// legMatchesRoute reports whether a stored leg reading still describes the
// route's current leg at the same index.
func legMatchesRoute(k traveltime.LegKey, pts [][2]float64) bool {
	i := k.LegIndex
	if i < 0 || i+1 >= len(pts) {
		return false
	}
	near := func(a, b float64) bool { return math.Abs(a-b) <= legCoordTolerance }
	return near(k.FromLat, pts[i][0]) && near(k.FromLng, pts[i][1]) && near(k.ToLat, pts[i+1][0]) && near(k.ToLng, pts[i+1][1])
}

// GisLegStat is one leg's aggregate over [from, to].
type GisLegStat struct {
	FeatureID string `json:"featureId"`
	RouteID   string `json:"routeId"`
	RouteName string `json:"routeName"`
	Direction string `json:"direction,omitempty"`
	Source    string `json:"source,omitempty"`
	LegIndex  int    `json:"legIndex"`
	LegCount  int    `json:"legCount"` // legs in the route, for "chặng 3/7"

	FromLat float64 `json:"fromLat"`
	FromLng float64 `json:"fromLng"`
	ToLat   float64 `json:"toLat"`
	ToLng   float64 `json:"toLng"`

	LengthM        float64 `json:"lengthM"`
	MeasureCount   int     `json:"measureCount"`
	CongestedCount int     `json:"congestedCount"`
	TTI            float64 `json:"tti"`      // Σ duration / Σ base
	LOSLabel       string  `json:"losLabel"` // "" without readings
	AvgDurationSec float64 `json:"avgDurationSec"`
	AvgBaseSec     float64 `json:"avgBaseSec"`
	LastSeenAt     string  `json:"lastSeenAt,omitempty"` // last reading >= minTTI
}

// zoneLegSlots lists every current leg of the zone(s)' routes, keyed by
// "routeID#legIndex", in route-name then leg order, with readings empty.
func zoneLegSlots(layerID, featureID string) ([]*GisLegStat, map[string]*GisLegStat, map[string][][2]float64) {
	var legs []*GisLegStat
	byKey := map[string]*GisLegStat{}
	pointsByRoute := map[string][][2]float64{}
	features := gis.ListFeatures(layerID)
	routesByFeature := zoneRoutes(layerID)
	for _, f := range features {
		if featureID != "" && f.ID != featureID {
			continue
		}
		rs := routesByFeature[f.ID]
		sort.Slice(rs, func(i, j int) bool { return rs[i].Name < rs[j].Name })
		for _, r := range rs {
			pts := routeLegPoints(r)
			pointsByRoute[r.ID] = pts
			for i := 0; i+1 < len(pts); i++ {
				l := &GisLegStat{
					FeatureID: f.ID, RouteID: r.ID, RouteName: r.Name, Direction: r.Direction, Source: r.Source,
					LegIndex: i, LegCount: len(pts) - 1,
					FromLat: pts[i][0], FromLng: pts[i][1], ToLat: pts[i+1][0], ToLng: pts[i+1][1],
					LengthM: math.Round(gis.DistanceM(pts[i][0], pts[i][1], pts[i+1][0], pts[i+1][1])),
				}
				legs = append(legs, l)
				byKey[fmt.Sprintf("%s#%d", r.ID, i)] = l
			}
		}
	}
	return legs, byKey, pointsByRoute
}

func legRouteIDs(pointsByRoute map[string][][2]float64) []string {
	ids := make([]string, 0, len(pointsByRoute))
	for id := range pointsByRoute {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// computeGisRoutingLegs returns per-leg TTI/LOS for every current leg of
// every route linked to the layer's zones (featureID "" = whole layer, for
// the map) or of one zone. Legs with no readings in range are included
// with an empty LOS, same convention as zones without routes/readings.
func computeGisRoutingLegs(layerID, featureID string, from, to time.Time, minTTI float64) ([]*GisLegStat, error) {
	if err := validateHistoryRange(from, to); err != nil {
		return nil, err
	}
	if _, ok := gis.GetLayer(layerID); !ok {
		return nil, fmt.Errorf("gis layer not found: %s", layerID)
	}
	if minTTI <= 0 {
		minTTI = defaultHotspotMinTTI()
	}
	legs, byKey, pointsByRoute := zoneLegSlots(layerID, featureID)
	aggs, err := traveltime.AggregateLegs(legRouteIDs(pointsByRoute), from, to, minTTI)
	if err != nil {
		return nil, err
	}
	sums := map[*GisLegStat]*traveltime.LegAggregate{}
	for i := range aggs {
		a := &aggs[i]
		if !legMatchesRoute(a.LegKey, pointsByRoute[a.RouteID]) {
			continue
		}
		l := byKey[fmt.Sprintf("%s#%d", a.RouteID, a.LegIndex)]
		if l == nil {
			continue
		}
		if s := sums[l]; s != nil { // same leg seen in several month files is already merged; defensive
			s.Count += a.Count
			s.CongestedCount += a.CongestedCount
			s.DurSum += a.DurSum
			s.BaseSum += a.BaseSum
			s.LenSum += a.LenSum
			if a.LastCongested > s.LastCongested {
				s.LastCongested = a.LastCongested
			}
			continue
		}
		cp := *a
		sums[l] = &cp
	}
	levels := trafficmetrics.GetConfig().LOSLevels
	for l, s := range sums {
		if s.Count == 0 || s.BaseSum <= 0 {
			continue
		}
		n := float64(s.Count)
		l.MeasureCount = s.Count
		l.CongestedCount = s.CongestedCount
		l.TTI = ratioTTI(s.DurSum, s.BaseSum)
		l.LOSLabel = trafficmetrics.ClassifyLOS(l.TTI, levels).Label
		l.AvgDurationSec = round2(s.DurSum / n)
		l.AvgBaseSec = round2(s.BaseSum / n)
		l.LengthM = math.Round(s.LenSum / n) // routed length beats straight-line distance
		l.LastSeenAt = s.LastCongested
	}
	return legs, nil
}

// GisLegMatrixRow is one leg's stats plus its TTI per 30-minute slot and
// per day — one row of the "chặng × khung giờ" / "chặng × ngày" heatmaps.
// A TTI of 0 means no reading in that cell.
type GisLegMatrixRow struct {
	*GisLegStat
	SlotTTI      []float64 `json:"slotTti"`
	SlotReadings []int     `json:"slotReadings"`
	DayTTI       []float64 `json:"dayTti"`
	DayReadings  []int     `json:"dayReadings"`
}

// GisLegMatrix is computeGisRoutingLegMatrix's result for one zone.
type GisLegMatrix struct {
	FeatureID  string               `json:"featureId"`
	Label      string               `json:"label"`
	MinTTI     float64              `json:"minTti"`
	SlotLabels []string             `json:"slotLabels"`
	Days       []GisAreaTimelineDay `json:"days"`
	Legs       []GisLegMatrixRow    `json:"legs"`
}

// computeGisRoutingLegMatrix returns, for one zone, every current leg's
// aggregate plus its per-slot and per-day TTI — all legs side by side.
func computeGisRoutingLegMatrix(layerID, featureID string, from, to time.Time, minTTI float64) (*GisLegMatrix, error) {
	feature, ok := gis.GetFeature(featureID)
	if !ok || feature.LayerID != layerID {
		return nil, fmt.Errorf("gis feature not found in layer: %s", featureID)
	}
	legs, err := computeGisRoutingLegs(layerID, featureID, from, to, minTTI)
	if err != nil {
		return nil, err
	}
	if minTTI <= 0 {
		minTTI = defaultHotspotMinTTI()
	}
	m := &GisLegMatrix{FeatureID: featureID, Label: feature.Label, MinTTI: minTTI, Days: gisAreaTimelineEmptyDays(from, to)}
	for i := 0; i < 48; i++ {
		m.SlotLabels = append(m.SlotLabels, hotspotTimelineSlotLabel(i))
	}
	dayIndex := map[string]int{}
	for i, d := range m.Days {
		dayIndex[d.Date] = i
	}

	type sums struct {
		slotDur, slotBase [48]float64
		slotN             [48]int
		dayDur, dayBase   []float64
		dayN              []int
	}
	byKey := map[string]*sums{}
	pointsByRoute := map[string][][2]float64{}
	routeIDSet := map[string]bool{}
	for _, l := range legs {
		byKey[fmt.Sprintf("%s#%d", l.RouteID, l.LegIndex)] = &sums{
			dayDur: make([]float64, len(m.Days)), dayBase: make([]float64, len(m.Days)), dayN: make([]int, len(m.Days)),
		}
		if !routeIDSet[l.RouteID] {
			routeIDSet[l.RouteID] = true
			if r, ok := findRoute(l.RouteID); ok {
				pointsByRoute[l.RouteID] = routeLegPoints(r)
			}
		}
	}
	readings, err := traveltime.QueryLegReadings(legRouteIDs(pointsByRoute), from, to)
	if err != nil {
		return nil, err
	}
	for _, r := range readings {
		if !legMatchesRoute(r.LegKey, pointsByRoute[r.RouteID]) {
			continue
		}
		s := byKey[fmt.Sprintf("%s#%d", r.RouteID, r.LegIndex)]
		if s == nil {
			continue
		}
		local := r.At.In(vnLocation)
		slot := local.Hour()*2 + local.Minute()/30
		s.slotDur[slot] += float64(r.DurationSec)
		s.slotBase[slot] += float64(r.BaseSec)
		s.slotN[slot]++
		if di, ok := dayIndex[local.Format("2006-01-02")]; ok {
			s.dayDur[di] += float64(r.DurationSec)
			s.dayBase[di] += float64(r.BaseSec)
			s.dayN[di]++
		}
	}
	for _, l := range legs {
		s := byKey[fmt.Sprintf("%s#%d", l.RouteID, l.LegIndex)]
		row := GisLegMatrixRow{GisLegStat: l, SlotTTI: make([]float64, 48), SlotReadings: make([]int, 48),
			DayTTI: make([]float64, len(m.Days)), DayReadings: s.dayN}
		for i := 0; i < 48; i++ {
			row.SlotTTI[i] = ratioTTI(s.slotDur[i], s.slotBase[i])
			row.SlotReadings[i] = s.slotN[i]
		}
		for i := range m.Days {
			row.DayTTI[i] = ratioTTI(s.dayDur[i], s.dayBase[i])
		}
		m.Legs = append(m.Legs, row)
	}
	return m, nil
}

func findRoute(id string) (*traveltime.Route, bool) {
	for _, r := range traveltime.ListRoutes() {
		if r.ID == id {
			return r, true
		}
	}
	return nil, false
}
