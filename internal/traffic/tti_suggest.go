package traffic

// tti_suggest.go — "gợi ý tuyến cần theo dõi TTI": scans flow_capture.db's
// already-captured flow_segments (flow_capture_db.go — a SEPARATE research
// pipeline from monitor.go's live jam-point map, see that file's own doc
// comment) over a recent time window and surfaces the ones that were
// congested often enough across that window to be worth tracking
// continuously as a dedicated internal/traveltime Route instead of only
// ever showing up as an ad-hoc jam alert.
//
// Grouping happens in two passes. The first is cheap and per-row: a named
// result groups by its own exact (region, street name); an unnamed one
// (no street name in the provider's own response) groups by a
// ~gridRadiusM-wide coordinate cell of its own start point instead
// (hotspotGroupKey). The second pass (mergeNearbyGroups) then folds ANY
// of those first-pass groups — named or unnamed alike, one "khu vực"/cụm
// candidate possibly spanning several different road names — whose own
// representative points sit within gridRadiusM of EACH OTHER into one
// combined group, chaining transitively along a whole corridor of short,
// back-to-back segments (a common way the provider carves up one
// physical road, or a junction where 2-3 differently-named roads meet).
// The first pass alone can't do this: two points a few meters apart but
// on opposite sides of one grid cell's own hard boundary never land in
// the same cell, however large gridRadiusM is set ("vẫn có 1 số điểm
// không gộp theo bán kính lọc ... những điểm có tên cũng phải được gộp
// thành nhóm") — the second pass fixes that by clustering on true
// distance instead of cell/name equality. A merged group's own
// HotspotSuggestion.Description still names just its single
// REPRESENTATIVE (most-recently-scanned) road, same as before this pass
// existed; MergedRoadNames additionally lists every distinct road name
// folded into it, only populated once there's more than one.
//
// "Congested" reuses flow_segments' own tti_fused column — the same TTI
// figure, and by default the same LOS-D threshold (1.96), as the official
// LOS A-F classification already calibrated in internal/trafficmetrics
// (see its defaultLOSLevels) — rather than inventing a separate jamFactor
// cutoff. Dedup against routes already being tracked uses
// internal/traveltime.ListRoutes() directly (an in-process call, not an
// HTTP request — no import cycle: traveltime never imports this package).
//
// Chosen over monitor.go's live jam-point pipeline specifically because
// flow_capture rows carry the provider's own real road geometry
// (first/last lat,lng of an actual polyline, plus the street name) —
// a point cluster's centroid alone can't tell you where a candidate route
// should start/end.

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/AlexxIT/go2rtc/internal/trafficmetrics"
	"github.com/AlexxIT/go2rtc/internal/traveltime"
)

// HotspotDataQuality reports how complete the flow_segments rows in the
// queried [from, to] window actually are — "khi chọn ngày xong sẽ load
// trong db để suggest, nên kiểm tra phần db ... xem có đầy đủ dữ liệu
// link; jf; speed": different date ranges can have different capture
// coverage (a region added/removed, an outage, a provider response that
// came back without shape.links for a stretch), so this is computed fresh
// per request rather than assumed constant. ScansExamined/WithGeometry
// count flow_segments rows (sub_index=-1, i.e. whole-road rows, not
// subSegments) BEFORE hotspotGroupKey's own geometry filter runs — the
// hotspots list below only ever reflects WithGeometry of these, so a low
// GeometryRate here is the reason a date range "has fewer suggestions
// than expected" even though ScansExamined looks healthy.
type HotspotDataQuality struct {
	ScansExamined  int     `json:"scansExamined"`
	WithGeometry   int     `json:"withGeometry"`
	GeometryRate   float64 `json:"geometryRate"`
	ZeroSpeedCount int     `json:"zeroSpeedCount"` // speed_mps == 0 AND free_flow_mps == 0 — a reading that likely never carried real speed data
}

// HotspotReport is computeHotspots' full result: the data-quality summary
// above, alongside the ranked suggestions themselves. TotalMatched is how
// many groups passed minScans BEFORE the limit cutoff below trimmed the
// list — "chọn khung thời gian dài/ngắn vẫn chỉ ra 50 điểm nóng dù rõ
// ràng có nhiều hơn": Hotspots is always capped at limit, but
// TotalMatched lets the caller tell "that's really all of them" apart
// from "there are more, raise limit to see them".
type HotspotReport struct {
	DataQuality  HotspotDataQuality  `json:"dataQuality"`
	TotalMatched int                 `json:"totalMatched"`
	Hotspots     []HotspotSuggestion `json:"hotspots"`
}

// HotspotSuggestion is one candidate route a TabTtiSuggest holder may want
// to start tracking continuously, derived from recurring congestion seen
// in the flow-capture history.
type HotspotSuggestion struct {
	Key         string `json:"key"` // region+description (or region+grid cell) — stable within one response, for the "+ Thêm vào theo dõi" button to reference back
	Description string `json:"description"`
	// MergedRoadNames lists every distinct non-empty road name folded
	// into this one candidate by mergeNearbyGroups (sorted) — populated
	// only once there are 2 or more (a group that was never merged with a
	// differently-named one, or that stayed/became unnamed, leaves this
	// nil). "những điểm có tên cũng phải được gộp thành nhóm (trong đó có
	// nhiều đường)": Description alone still only ever names the single
	// REPRESENTATIVE (most-recently-scanned) road in the merged group —
	// this is where the OTHER road names that got folded in become
	// visible, e.g. for display as "Đường A + Đường B".
	MergedRoadNames []string `json:"mergedRoadNames,omitempty"`
	RegionName      string   `json:"regionName"`
	ScanCount       int      `json:"scanCount"`
	CongestedCount  int      `json:"congestedCount"`
	CongestionRate  float64  `json:"congestionRate"` // congestedCount / scanCount
	AvgJamFactor    float64  `json:"avgJamFactor"`
	// AvgTTI is the average tti_fused across every scan in [from, to]
	// this candidate matched (ScanCount of them, not just the
	// CongestedCount that cleared minTTI) — "bổ sung thêm cột TTI trung
	// bình (theo các dữ liệu theo khung giờ đã lọc)": WorstTTI alone only
	// ever shows the single worst moment: this is the typical/overall
	// level across the whole chosen date range instead.
	AvgTTI   float64 `json:"avgTti"`
	WorstTTI float64 `json:"worstTti"`
	// LOSLabel is the LOS band (A-F) AvgTTI falls into, per the admin's
	// OWN CURRENT threshold config (trafficmetrics.GetConfig().LOSLevels,
	// via ClassifyLOS) — recomputed fresh on every call, never the
	// per-row los_label flow_segments stores (that one was frozen at
	// SCAN time, against whatever thresholds were configured back then,
	// and described the single WORST reading, not the overall level).
	// "2 tuyến TTI trung bình 2.45 nhưng phân loại mức LOS cao nhất là F
	// ... mức LOS này sẽ được tính theo chỉ số TTI trung bình": a route's
	// occasional worst moment no longer decides its displayed LOS band —
	// its typical level across the whole chosen date range does.
	LOSLabel       string  `json:"losLabel"`
	LengthM        float64 `json:"lengthM"`
	FirstLat       float64 `json:"firstLat"`
	FirstLng       float64 `json:"firstLng"`
	LastLat        float64 `json:"lastLat"`
	LastLng        float64 `json:"lastLng"`
	LastSeenAt     string  `json:"lastSeenAt,omitempty"` // RFC3339, most recent congested scan
	Covered        bool    `json:"covered"`              // an existing traveltime Route already runs through both endpoints
	CoveredByRoute string  `json:"coveredByRoute,omitempty"`
	// Geometry is the representative scan's own real road polyline
	// ([lat,lng] pairs, in order), reconstructed from flow_scans.raw_json
	// (flow_capture_parse.go's Links, flattened) rather than synthesized
	// as a straight line between FirstLat/Lng and LastLat/Lng — "biểu
	// diễn trên map theo đoạn tuyến đúng nguyên văn dữ liệu raw, không
	// tách ra thành từng điểm rồi nối lại". Omitted (empty) when the
	// representative scan's raw_json can no longer be read/parsed, or
	// didn't carry a matching result's geometry — callers fall back to
	// the straight FirstLat/Lng-LastLat/Lng line in that case, same as
	// before this field existed.
	Geometry [][2]float64 `json:"geometry,omitempty"`
	// Sections: only with hotspotOpts.withSections — the group's member road
	// sections that reached the minimum TTI at least once, each with its own
	// real geometry and its own LOS, so a map can draw every section instead
	// of the single representative Geometry above.
	Sections []HotspotSection `json:"sections,omitempty"`
	// WorstTTILowSpeedWarning flags that the scan which produced WorstTTI
	// had its own speed_mps at or below trafficmetrics.MinSpeedMps — "TTi
	// cao nhất hiện nay đang khá lớn ... kiểm tra xem đây là số cộng dồn
	// qua các lần lấy hay sao?": it is NOT a cumulative/summed figure
	// (WorstTTI is tracked as a plain per-scan max, see the loop below),
	// but CalculateTTIFromSpeed floors a near-zero/zero speed reading to
	// MinSpeedMps before dividing, so once a reading's own speed is at or
	// under that floor, the resulting TTI is driven almost entirely by
	// FreeFlowMps/MinSpeedMps rather than a precisely measured ratio — a
	// true standstill (real gridlock) and a noisy/stale GPS sample
	// reporting near-zero speed while traffic is merely slow both floor to
	// the same inflated number. This is a hint to double-check the
	// underlying reading, not proof of a bad one — flagged here rather
	// than silently producing a large WorstTTI with no way to tell why.
	WorstTTILowSpeedWarning bool `json:"worstTtiLowSpeedWarning,omitempty"`
}

// defaultDedupRadiusM: how close a candidate's own endpoint must be to an
// existing route's own point (origin, destination, or any waypoint) to
// call that candidate already tracked — same order of magnitude as
// Config.ClusterRadius/PersistRadius elsewhere in this package.
const defaultDedupRadiusM = 400.0

// defaultHotspotMinTTI() (los_config.go) is the default minimum TTI: the
// boundary of the admin-configured LOS level "D" — read from the admin LOS
// table, not a constant.

// defaultGridRadiusM is hotspotGroupKey's own grid-cell size for an
// unnamed road (no description to group by instead) when the caller
// doesn't specify one — admin-chosen per request (www/tti-suggest.html's
// "Bán kính gộp" select), not a fixed constant baked into the grouping
// itself: a bigger radius merges more scans into one candidate (fewer,
// coarser hotspots) and a smaller one keeps them apart (more, finer
// hotspots) — there's no universally-correct size for every deployment's
// own road density.
const defaultGridRadiusM = 100.0

// defaultHotspotLimit/maxHotspotLimit bound how many ranked suggestions
// computeHotspots returns. A caller that sends no limit (or an invalid
// one, <= 0) gets defaultHotspotLimit; an explicit limit above
// maxHotspotLimit is clamped DOWN to maxHotspotLimit, not reset to the
// default — unlike an earlier version of this clamp, which reset ANY
// out-of-range value (including an intentional "give me 500") straight
// back to 50, so a caller could never actually see more than the
// default regardless of how explicitly it asked.
const (
	defaultHotspotLimit = 50
	// hotspotLimitAll (an explicit "Tất cả" choice, API limit=all) lifts the cap: every matching group is listed.
	hotspotLimitAll = -1
	maxHotspotLimit = 2000
)

type hotspotAgg struct {
	description, regionName              string
	mergedNames                          []string // see HotspotSuggestion.MergedRoadNames; nil until mergeNearbyGroups finds 2+ distinct names
	scanCount, congestedCount            int
	jfSum, ttiSum                        float64
	worstTTI                             float64
	worstTTISpeedMps                     float64 // the speed_mps that produced worstTTI — see HotspotSuggestion.WorstTTILowSpeedWarning
	lengthM                              float64
	firstLat, firstLng, lastLat, lastLng float64
	latestScannedAt, lastCongestedAt     time.Time
	scanID                               int64 // flow_scans.id the representative (latest) row came from — see enrichHotspotGeometry
	// sections tracks each member road section (region+name+first point)
	// folded into this group; only filled when hotspotOpts.withSections.
	sections map[string]*sectionAgg
}

// sectionAgg is one road section's own totals inside a hotspot group.
type sectionAgg struct {
	description                          string
	firstLat, firstLng, lastLat, lastLng float64
	scanCount, congestedCount            int
	ttiSum                               float64
	latestAt                             time.Time
	scanID                               int64 // latest scan holding this section (its geometry source)
}

// HotspotSection is one road section inside a merged hotspot group.
type HotspotSection struct {
	Description    string       `json:"description"`
	FirstLat       float64      `json:"firstLat"`
	FirstLng       float64      `json:"firstLng"`
	LastLat        float64      `json:"lastLat"`
	LastLng        float64      `json:"lastLng"`
	ScanCount      int          `json:"scanCount"`
	CongestedCount int          `json:"congestedCount"`
	AvgTTI         float64      `json:"avgTti"`
	LOSLabel       string       `json:"losLabel"`
	Geometry       [][2]float64 `json:"geometry,omitempty"` // [lat,lng]; empty → draw first→last line
}

// computeHotspots is tti_suggest_api.go's handleTtiSuggestHotspots's own
// implementation, split out for direct unit testing. from/to are
// mandatory and range-checked by validateHistoryRange (flow_capture_
// history.go) — the same cap the flowcapture page's history
// endpoints use, since this reads the exact same ever-growing
// flow_segments table. Different [from, to] windows surface different
// hotspots (a road jammed in last month's data may be clear this month,
// or vice versa), so the caller always picks the window explicitly;
// there is no implicit "last N days" fallback. Zero/negative
// minTTI/minScans/gridRadiusM/limit fall back to sensible defaults.
// There is deliberately no minimum-congestion-rate filter — every group
// that clears minScans is a candidate; CongestionRate is only ever a
// ranking signal (see the sort below), never an exclusion one.
//
// wardIDs (ward_boundary.go) restricts candidates to rows whose own
// first_lat/first_lng falls inside one of those wards — nil/empty means
// no boundary restriction at all (www/tti-suggest.html's "Không giới
// hạn"); passing EVERY currently-imported ward ID is how that same page
// expresses "Toàn TP.HCM (168 đơn vị)" instead, which is NOT a no-op: it
// still excludes a scan whose point falls outside every imported ward
// (e.g. a Flow Capture region configured to extend past the city's own
// administrative boundary).
//
// A group only becomes a candidate at all once congestedCount >=
// minCongestedCount — i.e. it must have hit minTTI at least that many
// times somewhere in [from, to]. "Chọn mức ùn tối thiểu > F nhưng
// bảng/bản đồ vẫn vẽ điểm E/C/D": a road whose own worst-ever TTI never
// reached the chosen threshold has no business appearing as a
// "hotspot" for that threshold at all, even though it still clears
// minScans — minCongestedCount <= 0 (or omitted) falls back to 1, i.e.
// "reached it at least once", which is the minimum this check can ever
// enforce. This is NOT the min-congestion-RATE filter deliberately left
// out below (CongestionRate stays a sort key, never an exclusion one):
// minCongestedCount is a raw count ("số lần xuất hiện tối thiểu" —
// exactly HotspotSuggestion.CongestedCount, the same number the table
// itself shows), so a road reaching minTTI in 1 scan out of 500 still
// qualifies at minCongestedCount=1, but is excluded once the caller
// raises that bar past 1 to focus on roads that keep recurring rather
// than a one-off reading. Once congestedCount >= 1 holds at all,
// WorstTTI/WorstLOSLabel (the group's own all-time max, tracked below
// regardless of minTTI) is guaranteed to already be >= minTTI — so a
// surviving group's displayed worst LOS can never read below whatever
// LOS band the chosen minTTI corresponds to, independently of how high
// minCongestedCount itself is set.
func computeHotspots(from, to time.Time, minTTI float64, minScans, minCongestedCount int, gridRadiusM float64, limit int, wardIDs []string) (*HotspotReport, error) {
	return computeHotspotsFiltered(from, to, minTTI, minScans, minCongestedCount, gridRadiusM, limit, wardIDs, nil)
}

// computeHotspotsFiltered is computeHotspots' own full implementation,
// plus one extra per-row hook: exclude, when non-nil, is called with
// every candidate row's own first_lat/first_lng BEFORE it's folded into
// any group — a row it returns true for never becomes part of any
// hotspot here, exactly like the wardIDs/pointInWards check right below
// it. computeHotspots itself always passes nil (no exclusion at all);
// internal/traffic/gis_stats.go's computeGisOutsideHotspots is the other
// caller, passing a gis.MatchFeatureInLayer-backed predicate so a row
// already counted inside some internal/gis Feature's own zone (i.e.
// already part of that feature's GisAreaStat row — see computeGisStats)
// never ALSO shows up here as a separate, overlapping "ngoài danh sách
// GIS" candidate — "phía dưới danh sách các điểm GIS ... sẽ là các danh
// sách các điểm gộp CHƯA nằm trong danh sách [GIS] đã có".
func computeHotspotsFiltered(from, to time.Time, minTTI float64, minScans, minCongestedCount int, gridRadiusM float64, limit int, wardIDs []string, exclude func(lat, lng float64) bool) (*HotspotReport, error) {
	return computeHotspotsOpts(hotspotOpts{from: from, to: to, minTTI: minTTI, minScans: minScans, minCongestedCount: minCongestedCount,
		gridRadiusM: gridRadiusM, limit: limit, wardIDs: wardIDs, exclude: exclude})
}

// hotspotOpts is computeHotspotsOpts' full parameter set.
type hotspotOpts struct {
	from, to          time.Time
	minTTI            float64
	minScans          int
	minCongestedCount int
	gridRadiusM       float64
	limit             int // <= 0 default, hotspotLimitAll = no cap, else clamped to maxHotspotLimit
	wardIDs           []string
	exclude           func(lat, lng float64) bool
	// withSections also returns, per group, every member road section that
	// reached minTTI at least once, each with its own real geometry — for
	// drawing the group's actual sections instead of one representative line.
	withSections bool
}

func computeHotspotsOpts(o hotspotOpts) (*HotspotReport, error) {
	from, to, minTTI, minScans, minCongestedCount := o.from, o.to, o.minTTI, o.minScans, o.minCongestedCount
	gridRadiusM, limit, wardIDs, exclude := o.gridRadiusM, o.limit, o.wardIDs, o.exclude
	if err := validateHistoryRange(from, to); err != nil {
		return nil, err
	}
	if minTTI <= 0 {
		minTTI = defaultHotspotMinTTI()
	}
	if minScans <= 0 {
		minScans = 3
	}
	if minCongestedCount <= 0 {
		minCongestedCount = 1
	}
	if gridRadiusM <= 0 {
		gridRadiusM = defaultGridRadiusM
	}
	if limit == hotspotLimitAll {
		limit = math.MaxInt32
	} else if limit <= 0 {
		limit = defaultHotspotLimit
	} else if limit > maxHotspotLimit {
		limit = maxHotspotLimit
	}

	report := &HotspotReport{Hotspots: []HotspotSuggestion{}}
	if flowCaptureDB == nil {
		return report, nil
	}

	dq, err := computeHotspotDataQuality(from, to)
	if err != nil {
		return nil, err
	}
	report.DataQuality = dq

	selectedWards := wardsByIDs(wardIDs)

	fromStr, toStr := from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339)
	rows, err := flowCaptureDB.Query(`
		SELECT fsc.region_name, fsc.scanned_at, fs.description, fs.length_m,
		       fs.jam_factor, fs.tti_fused, fs.speed_mps,
		       fs.first_lat, fs.first_lng, fs.last_lat, fs.last_lng, fs.scan_id
		FROM flow_segments fs
		JOIN flow_scans fsc ON fsc.id = fs.scan_id
		WHERE fsc.scanned_at >= ? AND fsc.scanned_at <= ? AND fs.sub_index = -1
		  AND fs.first_lat IS NOT NULL AND fs.last_lat IS NOT NULL
	`, fromStr, toStr)
	if err != nil {
		return nil, fmt.Errorf("query flow_segments: %w", err)
	}
	defer rows.Close()

	groups := map[string]*hotspotAgg{}

	for rows.Next() {
		var regionName, scannedAtStr, description string
		var lengthM, jamFactor, ttiFused, speedMps, firstLat, firstLng, lastLat, lastLng float64
		var scanID int64
		if err := rows.Scan(&regionName, &scannedAtStr, &description, &lengthM, &jamFactor, &ttiFused, &speedMps,
			&firstLat, &firstLng, &lastLat, &lastLng, &scanID); err != nil {
			return nil, fmt.Errorf("scan flow_segments row: %w", err)
		}
		scannedAt, err := time.Parse(time.RFC3339, scannedAtStr)
		if err != nil {
			continue // malformed row — skip it rather than fail the whole report
		}
		if !pointInWards(firstLat, firstLng, selectedWards) {
			continue // outside the chosen administrative-boundary filter
		}
		if exclude != nil && exclude(firstLat, firstLng) {
			continue
		}

		key := hotspotGroupKey(regionName, description, firstLat, firstLng, gridRadiusM)
		g := groups[key]
		if g == nil {
			g = &hotspotAgg{description: description, regionName: regionName}
			groups[key] = g
		}
		g.scanCount++
		g.jfSum += jamFactor
		g.ttiSum += ttiFused
		if o.withSections {
			if g.sections == nil {
				g.sections = map[string]*sectionAgg{}
			}
			sk := roadGeomKey(regionName, description, firstLat, firstLng)
			sa := g.sections[sk]
			if sa == nil {
				sa = &sectionAgg{description: description}
				g.sections[sk] = sa
			}
			sa.scanCount++
			sa.ttiSum += ttiFused
			if ttiFused >= minTTI {
				sa.congestedCount++
			}
			if sa.latestAt.IsZero() || scannedAt.After(sa.latestAt) {
				sa.latestAt, sa.scanID = scannedAt, scanID
				sa.firstLat, sa.firstLng, sa.lastLat, sa.lastLng = firstLat, firstLng, lastLat, lastLng
			}
		}
		if ttiFused >= minTTI {
			g.congestedCount++
			if scannedAt.After(g.lastCongestedAt) {
				g.lastCongestedAt = scannedAt
			}
		}
		if ttiFused > g.worstTTI {
			g.worstTTI = ttiFused
			g.worstTTISpeedMps = speedMps
		}
		// Representative geometry/length always comes from the most
		// recently seen scan for this group, so a road the provider has
		// since re-described (renamed, slightly reshaped) suggests its
		// current shape, not a stale one from early in the window.
		if g.latestScannedAt.IsZero() || scannedAt.After(g.latestScannedAt) {
			g.latestScannedAt = scannedAt
			g.lengthM = lengthM
			g.firstLat, g.firstLng, g.lastLat, g.lastLng = firstLat, firstLng, lastLat, lastLng
			g.scanID = scanID
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate flow_segments rows: %w", err)
	}

	// Run BEFORE the minScans/minCongestedCount filtering below, so a
	// corridor made of several short segments (named or unnamed) — each
	// individually too sparse on its own to clear minScans — can still
	// qualify once merged into one combined candidate.
	mergeNearbyGroups(groups, gridRadiusM)

	existingRoutes := traveltime.ListRoutes()

	out := make([]HotspotSuggestion, 0, len(groups))
	scanIDByKey := make(map[string]int64, len(groups))
	sectionsByKey := map[string]map[string]*sectionAgg{}
	for key, g := range groups {
		if g.scanCount < minScans {
			continue
		}
		if g.congestedCount < minCongestedCount {
			continue // didn't reach minTTI often enough — see computeHotspots' own doc comment
		}
		rate := float64(g.congestedCount) / float64(g.scanCount)
		covered, coveredBy := hotspotCoveredByRoute(g.firstLat, g.firstLng, g.lastLat, g.lastLng, existingRoutes)
		lastSeen := ""
		if !g.lastCongestedAt.IsZero() {
			lastSeen = g.lastCongestedAt.UTC().Format(time.RFC3339)
		}
		avgTTI := g.ttiSum / float64(g.scanCount)
		out = append(out, HotspotSuggestion{
			Key:                     key,
			Description:             g.description,
			MergedRoadNames:         g.mergedNames,
			RegionName:              g.regionName,
			ScanCount:               g.scanCount,
			CongestedCount:          g.congestedCount,
			CongestionRate:          round2(rate),
			AvgJamFactor:            round2(g.jfSum / float64(g.scanCount)),
			AvgTTI:                  round2(avgTTI),
			WorstTTI:                round2(g.worstTTI),
			LOSLabel:                trafficmetrics.ClassifyLOS(avgTTI, trafficmetrics.GetConfig().LOSLevels).Label,
			LengthM:                 math.Round(g.lengthM),
			FirstLat:                g.firstLat,
			FirstLng:                g.firstLng,
			LastLat:                 g.lastLat,
			LastLng:                 g.lastLng,
			LastSeenAt:              lastSeen,
			Covered:                 covered,
			CoveredByRoute:          coveredBy,
			WorstTTILowSpeedWarning: g.worstTTISpeedMps <= trafficmetrics.MinSpeedMps,
		})
		scanIDByKey[key] = g.scanID
		if o.withSections {
			sectionsByKey[key] = g.sections
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].CongestionRate != out[j].CongestionRate {
			return out[i].CongestionRate > out[j].CongestionRate
		}
		return out[i].CongestedCount > out[j].CongestedCount
	})
	report.TotalMatched = len(out)
	if len(out) > limit {
		out = out[:limit]
	}
	// Real road geometry only ever gets fetched/parsed for the final,
	// post-limit list — never for every match before truncation — so
	// raising "Số lượng hiển thị tối đa" is the only thing that scales
	// this cost up.
	enrichHotspotGeometry(out, scanIDByKey)
	if o.withSections {
		attachHotspotSections(out, sectionsByKey)
	}
	report.Hotspots = out
	return report, nil
}

// enrichHotspotGeometry fills in each hotspot's Geometry (its real road
// polyline) by re-parsing its representative scan's raw_json — see
// HotspotSuggestion.Geometry's own doc comment for why this beats a
// straight FirstLat/Lng-LastLat/Lng line. Caches one parsed result set
// per scan_id, so hotspots sharing a scan (the common case — most
// candidates from one region share that region's single latest scan in
// the window) only pay the raw_json fetch+parse cost once.
func enrichHotspotGeometry(out []HotspotSuggestion, scanIDByKey map[string]int64) {
	parsedByScan := map[int64][]flowResult{}
	for i := range out {
		scanID, ok := scanIDByKey[out[i].Key]
		if !ok {
			continue
		}
		results, cached := parsedByScan[scanID]
		if !cached {
			raw, err := rawFlowScanJSON(scanID)
			if err != nil {
				parsedByScan[scanID] = nil
				continue
			}
			parsed, _, err := parseFlowResults([]byte(raw))
			if err != nil {
				parsedByScan[scanID] = nil
				continue
			}
			results = parsed
			parsedByScan[scanID] = results
		}
		if results == nil {
			continue
		}
		if match := findMatchingFlowResult(results, out[i].Description, out[i].FirstLat, out[i].FirstLng); match != nil {
			out[i].Geometry = flattenFlowResultPoints(match)
		}
	}
}

// findMatchingFlowResult picks the one result (within one scan's parsed
// raw_json) that produced a given hotspot's representative row. A named
// road matches by its own description (unique enough within one scan in
// practice — the provider doesn't return the same street name twice for
// one bbox query); an unnamed one has no such key, so it matches by
// whichever result's own first point is closest to the hotspot's own
// FirstLat/Lng — the EXACT point that row's first_lat/first_lng came
// from in the first place, so this is an exact (or near-exact, modulo
// float round-tripping) match, not a fuzzy guess.
func findMatchingFlowResult(results []flowResult, description string, firstLat, firstLng float64) *flowResult {
	// The same street name can be reused by physically different sections
	// within one scan, so the first point decides between candidates: the
	// result with this description whose first point is nearest to the one
	// asked for (an unnamed one has no description to compare, so only
	// within matchToleranceM).
	const matchToleranceM = 5.0
	var best *flowResult
	bestDist := math.MaxFloat64
	for i := range results {
		r := &results[i]
		if r.Description != description {
			continue
		}
		if len(r.Links) == 0 || len(r.Links[0].Points) == 0 {
			continue
		}
		p := r.Links[0].Points[0]
		if d := haversine(firstLat, firstLng, p[0], p[1]); d < bestDist {
			bestDist = d
			best = r
		}
	}
	if best == nil {
		return nil
	}
	if description == "" && bestDist > matchToleranceM {
		return nil
	}
	return best
}

// flattenFlowResultPoints concatenates every link's own polyline, in
// order, into one continuous [lat,lng] path for the whole result.
func flattenFlowResultPoints(r *flowResult) [][2]float64 {
	var pts [][2]float64
	for _, link := range r.Links {
		pts = append(pts, link.Points...)
	}
	return pts
}

// computeHotspotDataQuality answers "trong khoảng ngày đã chọn, dữ liệu
// flow_segments đã lưu đầy đủ chưa — có hình học (link), jf, speed
// không?" — a cheap pair of COUNT(*) queries (not the full row scan
// computeHotspots itself does) over the same [from, to] window, so a
// caller can tell a genuinely-quiet road apart from a date range whose
// capture data was simply incomplete.
func computeHotspotDataQuality(from, to time.Time) (HotspotDataQuality, error) {
	fromStr, toStr := from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339)
	var dq HotspotDataQuality
	err := flowCaptureDB.QueryRow(`
		SELECT
			COUNT(*),
			COALESCE(SUM(CASE WHEN fs.first_lat IS NOT NULL AND fs.last_lat IS NOT NULL THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN fs.speed_mps = 0 AND fs.free_flow_mps = 0 THEN 1 ELSE 0 END), 0)
		FROM flow_segments fs
		JOIN flow_scans fsc ON fsc.id = fs.scan_id
		WHERE fsc.scanned_at >= ? AND fsc.scanned_at <= ? AND fs.sub_index = -1
	`, fromStr, toStr).Scan(&dq.ScansExamined, &dq.WithGeometry, &dq.ZeroSpeedCount)
	if err != nil {
		return dq, fmt.Errorf("query data quality: %w", err)
	}
	if dq.ScansExamined > 0 {
		dq.GeometryRate = round2(float64(dq.WithGeometry) / float64(dq.ScansExamined))
	}
	return dq, nil
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

// earthRadiusM backs metersPerDegreeLat/metersPerDegreeLng below —
// WGS-84's mean radius, same value monitor.go's own haversine uses.
const earthRadiusM = 6371000.0

// metersPerDegreeLat is constant everywhere on the sphere (lines of
// latitude are evenly spaced); metersPerDegreeLng shrinks toward the
// poles (lines of longitude converge), so it depends on the point's own
// latitude.
func metersPerDegreeLat() float64 { return earthRadiusM * math.Pi / 180 }
func metersPerDegreeLng(latDeg float64) float64 {
	return earthRadiusM * math.Pi / 180 * math.Cos(latDeg*math.Pi/180)
}

// hotspotGroupKey groups by (region, street name) when the provider named
// the road; an unnamed result instead groups by a grid cell of its own
// start point, sized so each cell is gridRadiusM wide — so unrelated
// unnamed segments elsewhere in the same region don't collapse into one
// bucket. Snaps lat/lng to the cell's own floor boundary (not just
// rounded to N decimal places) so gridRadiusM can be ANY size the caller
// picks, not only the handful of sizes a fixed decimal-places format
// string happens to land on.
func hotspotGroupKey(regionName, description string, lat, lng, gridRadiusM float64) string {
	if description != "" {
		return regionName + "|" + description
	}
	if gridRadiusM <= 0 {
		gridRadiusM = defaultGridRadiusM
	}
	cellSizeLat := gridRadiusM / metersPerDegreeLat()
	cellSizeLng := gridRadiusM / metersPerDegreeLng(lat)
	cellLat := math.Floor(lat/cellSizeLat) * cellSizeLat
	cellLng := math.Floor(lng/cellSizeLng) * cellSizeLng
	return fmt.Sprintf("%s|@%.6f,%.6f", regionName, cellLat, cellLng)
}

// clusterCoordPairs runs a grid-indexed union-find over points, linking any
// two whose haversine distance is <= radiusM — this is what lets a whole
// chain of short, back-to-back unnamed segments end up in ONE cluster
// even though the chain's own overall span can be much larger than
// radiusM, as long as each adjacent pair along it is within radiusM of
// its neighbor (transitive chaining, not just a single pairwise test).
// Returns each resulting cluster as the list of its own member indices
// (a singleton cluster for a point with no close neighbor).
//
// The grid index bucket size equals radiusM, so two points farther apart
// than that can never land in cells more than 1 apart — nothing beyond
// the 3x3 neighborhood around a point's own cell could possibly need a
// distance check against it. Note that this function's own callers (see
// clusterFineKeys) only ever feed it already-deduplicated representative
// points (at most one per hotspotGroupKey cell already), so in practice
// a bucket holds very few points and this runs close to O(n), not the
// O(n²) a naive all-pairs scan would.
func clusterCoordPairs(points [][2]float64, radiusM float64) [][]int {
	n := len(points)
	parent := make([]int, n)
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(x int) int {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	union := func(a, b int) {
		ra, rb := find(a), find(b)
		if ra != rb {
			parent[ra] = rb
		}
	}

	type cellKey struct{ x, y int }
	cellOf := make([]cellKey, n)
	buckets := map[cellKey][]int{}
	for i, p := range points {
		cellSizeLat := radiusM / metersPerDegreeLat()
		cellSizeLng := radiusM / metersPerDegreeLng(p[0])
		c := cellKey{int(math.Floor(p[0] / cellSizeLat)), int(math.Floor(p[1] / cellSizeLng))}
		cellOf[i] = c
		buckets[c] = append(buckets[c], i)
	}
	for i, p := range points {
		c := cellOf[i]
		for dx := -1; dx <= 1; dx++ {
			for dy := -1; dy <= 1; dy++ {
				for _, j := range buckets[cellKey{c.x + dx, c.y + dy}] {
					if j <= i {
						continue // each unordered pair checked once
					}
					if haversine(p[0], p[1], points[j][0], points[j][1]) <= radiusM {
						union(i, j)
					}
				}
			}
		}
	}

	byRoot := map[int][]int{}
	for i := range points {
		byRoot[find(i)] = append(byRoot[find(i)], i)
	}
	clusters := make([][]int, 0, len(byRoot))
	for _, members := range byRoot {
		clusters = append(clusters, members)
	}
	return clusters
}

// clusterFineKeys groups fine-grained unnamed-road keys (hotspotGroupKey's
// own per-cell keys) by true distance between their own representative
// points, returning a map from each fine key that ends up merged with at
// least one other into its cluster's own canonical final key — the
// member whose own point sorts first by (lat,lng). That choice is
// deterministic regardless of map/slice iteration order, so re-deriving
// clusters later from the SAME underlying representative points (as
// computeHotspotTimeline must, to recognize which rows belong to an
// already-merged hotspot's own key — see its own doc comment) always
// lands on the identical key string. A fine key with no close neighbor
// is left OUT of the returned map entirely: the caller's own fine key is
// already its own final key in that case.
func clusterFineKeys(reps map[string][2]float64, radiusM float64) map[string]string {
	if len(reps) < 2 {
		return nil
	}
	keys := make([]string, 0, len(reps))
	points := make([][2]float64, 0, len(reps))
	for k, p := range reps {
		keys = append(keys, k)
		points = append(points, p)
	}
	finalKeyOf := map[string]string{}
	for _, members := range clusterCoordPairs(points, radiusM) {
		if len(members) < 2 {
			continue
		}
		best := members[0]
		for _, m := range members[1:] {
			if points[m][0] < points[best][0] ||
				(points[m][0] == points[best][0] && points[m][1] < points[best][1]) {
				best = m
			}
		}
		finalKey := keys[best]
		for _, m := range members {
			finalKeyOf[keys[m]] = finalKey
		}
	}
	return finalKeyOf
}

// mergeNearbyGroups folds first-pass groups (hotspotGroupKey's own
// per-named-road or per-cell keys) whose representative points sit
// within gridRadiusM of EACH OTHER into one combined group — named and
// unnamed groups alike, so a cluster CAN end up spanning several
// differently-named roads (e.g. a junction where 2-3 named roads meet, or
// one physical road the provider happens to describe differently across
// scans) — see this file's own top-level doc comment for why a single
// grid-cell/exact-name test alone can't do this. Merging only ever
// happens within the SAME region.
func mergeNearbyGroups(groups map[string]*hotspotAgg, gridRadiusM float64) {
	byRegion := map[string][]string{}
	for key, g := range groups {
		byRegion[g.regionName] = append(byRegion[g.regionName], key)
	}
	for _, keys := range byRegion {
		reps := make(map[string][2]float64, len(keys))
		for _, k := range keys {
			reps[k] = [2]float64{groups[k].firstLat, groups[k].firstLng}
		}
		// Collect every cluster's full member list (not just the
		// non-canonical ones) up front, so the combined road-name list
		// below can include the canonical member's own name too.
		membersByFinal := map[string][]string{}
		for fineKey, finalKey := range clusterFineKeys(reps, gridRadiusM) {
			membersByFinal[finalKey] = append(membersByFinal[finalKey], fineKey)
		}
		for finalKey, members := range membersByFinal {
			dst := groups[finalKey]
			names := map[string]bool{}
			if dst.description != "" {
				names[dst.description] = true
			}
			for _, fineKey := range members {
				if fineKey == finalKey {
					continue // this IS the cluster's own canonical key — others fold into it below
				}
				src := groups[fineKey]
				if src.description != "" {
					names[src.description] = true
				}
				if len(src.sections) > 0 {
					if dst.sections == nil {
						dst.sections = map[string]*sectionAgg{}
					}
					for k, v := range src.sections {
						dst.sections[k] = v
					}
				}
				dst.scanCount += src.scanCount
				dst.congestedCount += src.congestedCount
				dst.jfSum += src.jfSum
				dst.ttiSum += src.ttiSum
				if src.worstTTI > dst.worstTTI {
					dst.worstTTI, dst.worstTTISpeedMps = src.worstTTI, src.worstTTISpeedMps
				}
				if src.latestScannedAt.After(dst.latestScannedAt) {
					dst.latestScannedAt = src.latestScannedAt
					dst.lengthM = src.lengthM
					dst.firstLat, dst.firstLng, dst.lastLat, dst.lastLng = src.firstLat, src.firstLng, src.lastLat, src.lastLng
					dst.scanID = src.scanID
					// Keep Description paired with the SAME representative
					// scan's own geometry/scanID — enrichHotspotGeometry
					// matches raw_json by this exact description within
					// that exact scan, so the two must never drift apart.
					// MergedRoadNames (below) is the separate, order-
					// independent full combined-name list for display.
					dst.description = src.description
				}
				if src.lastCongestedAt.After(dst.lastCongestedAt) {
					dst.lastCongestedAt = src.lastCongestedAt
				}
				delete(groups, fineKey)
			}
			if len(names) > 1 {
				merged := make([]string, 0, len(names))
				for n := range names {
					merged = append(merged, n)
				}
				sort.Strings(merged)
				dst.mergedNames = merged
			}
		}
	}
}

// hotspotCoveredByRoute reports whether an existing internal/traveltime
// Route already runs through this candidate: BOTH of the candidate's own
// endpoints must lie within defaultDedupRadiusM of some point (origin,
// destination, or any waypoint) of the SAME route. Requiring both
// endpoints — not just one — avoids flagging "covered" when a candidate
// merely touches one end of an unrelated route that happens to start
// nearby.
func hotspotCoveredByRoute(firstLat, firstLng, lastLat, lastLng float64, routes []*traveltime.Route) (bool, string) {
	for _, r := range routes {
		nearFirst, nearLast := false, false
		for _, p := range routePoints(r) {
			if haversine(firstLat, firstLng, p[0], p[1]) <= defaultDedupRadiusM {
				nearFirst = true
			}
			if haversine(lastLat, lastLng, p[0], p[1]) <= defaultDedupRadiusM {
				nearLast = true
			}
		}
		if nearFirst && nearLast {
			return true, r.Name
		}
	}
	return false, ""
}

func routePoints(r *traveltime.Route) [][2]float64 {
	var pts [][2]float64
	if lat, lng, ok := parseLatLng(r.Origin); ok {
		pts = append(pts, [2]float64{lat, lng})
	}
	if lat, lng, ok := parseLatLng(r.Destination); ok {
		pts = append(pts, [2]float64{lat, lng})
	}
	if r.Waypoints != "" {
		for _, wp := range strings.Split(r.Waypoints, "|") {
			if lat, lng, ok := parseLatLng(wp); ok {
				pts = append(pts, [2]float64{lat, lng})
			}
		}
	}
	return pts
}

func parseLatLng(s string) (lat, lng float64, ok bool) {
	parts := strings.SplitN(strings.TrimSpace(s), ",", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	lat, err1 := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	lng, err2 := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return lat, lng, true
}

// weekdayNamesVI mirrors www/heatmap-replay.html's own WEEKDAY_NAMES_VI
// exactly (index == time.Weekday(), 0 = Sunday) — computed server-side
// here instead of asking the client to redo it from a date string.
var weekdayNamesVI = [...]string{"Chủ Nhật", "Thứ Hai", "Thứ Ba", "Thứ Tư", "Thứ Năm", "Thứ Sáu", "Thứ Bảy"}

// HotspotTimelineDayCount is one calendar day's own count within a single
// 30-minute slot — "nếu click vào từng khung giờ sẽ thể hiện được chi
// tiết: khung giờ đó, từng ngày - thứ... bao nhiêu lần". Only days that
// actually had >= 1 occurrence in that slot are included (a 62-day range
// × 48 slots full of mostly-zero entries would be a lot of dead weight
// for no benefit).
type HotspotTimelineDayCount struct {
	Date    string `json:"date"`    // "2026-11-22", Vietnam local calendar day
	Weekday string `json:"weekday"` // "Chủ Nhật"
	Count   int    `json:"count"`
	// ZoneCount: the same, counted per collection cycle (see HotspotTimelineSlot.ZoneCount).
	ZoneCount int `json:"zoneCount,omitempty"`
}

// HotspotTimelineSlot is one 30-minute time-of-day bucket (0-47, Vietnam
// local time) — same slot width www/heatmap-replay.html's per-day
// histogram uses, just summed across every day in the queried range
// instead of split per calendar day: "7h-7h30 cộng dồn qua nhiều ngày".
// ByDay is that same total broken back down by day for display once a
// viewer clicks into one particular slot.
type HotspotTimelineSlot struct {
	Slot  int    `json:"slot"` // 0-47
	Label string `json:"label"`
	Count int    `json:"count"` // số lần đạt mức ùn (TTI >= minTTI) trong khung giờ này, cộng dồn qua mọi ngày trong [from,to]
	// ZoneCount: the same, but a collection cycle counts once however many
	// of the group's rows were congested in it (see GisAreaTimelineSlot.ZoneCount).
	ZoneCount int                       `json:"zoneCount,omitempty"`
	ByDay     []HotspotTimelineDayCount `json:"byDay,omitempty"` // sorted by Date ascending; only days with Count > 0
	// AvgTTI/ReadingCount — "bảng chi tiết theo khung giờ, cho chọn:
	// hiển thị số lần ùn, hay chỉ số TTI trung bình theo từng khung giờ":
	// the second, alternative view next to Count. Averaged across EVERY
	// scan that landed in this slot (ReadingCount of them), regardless of
	// whether its own tti_fused cleared minTTI — Count only ever reflects
	// the subset that did, so this is deliberately a different, broader
	// denominator: it shows the slot's typical congestion LEVEL across
	// the whole day, not just how often it crossed one threshold.
	AvgTTI       float64 `json:"avgTti"`
	ReadingCount int     `json:"readingCount"`

	avgTTISum float64 // scratch accumulator while building AvgTTI; never serialized
}

// HotspotTimeline is computeHotspotTimeline's full result: always exactly
// 48 slots (zero-filled where there's no congested reading), index ==
// slot.
type HotspotTimeline struct {
	Key    string                `json:"key"`
	From   string                `json:"from"`
	To     string                `json:"to"`
	MinTTI float64               `json:"minTti"`
	Slots  []HotspotTimelineSlot `json:"slots"`
	// Days: one entry per calendar day of [from, to] (zero-filled) — the
	// Thống kê page's "chi tiết theo ngày" chart; the Gợi ý tuyến TTI page
	// doesn't use it.
	Days []GisAreaTimelineDay `json:"days,omitempty"`
}

func hotspotTimelineSlotLabel(slot int) string {
	h, m := slot/2, (slot%2)*30
	h2, m2 := h, m+30
	if m2 == 60 {
		h2, m2 = h+1, 0
	}
	return fmt.Sprintf("%02d:%02d-%02d:%02d", h, m, h2%24, m2)
}

// computeHotspotTimeline answers "với MỘT điểm nóng cụ thể (click từ
// bảng điểm nóng), nó hay ùn vào khung giờ nào trong ngày?" — same
// from/to window and minTTI threshold already chosen on the page's own
// filter (not a separate "last N days"), bucketed every 30 minutes and
// summed across every day the range covers.
//
// key is exactly one HotspotSuggestion.Key from computeHotspots' own
// output (one road's own exact-name key, or an unnamed road's own cell
// key — or, once mergeNearbyGroups folded several nearby first-pass
// groups together, one of THEIR own keys standing in for the whole
// merged group, which may span multiple different road names — see
// hotspotGroupKey/mergeNearbyGroups). Matching rows to key here
// RECOMPUTES hotspotGroupKey per row instead of filtering by description
// directly, so an unnamed hotspot gets its own timeline too, not only
// named roads: a flat `description = ?` filter can't express "this row's
// own lat/lng lands in the same grid cell" — only hotspotGroupKey's own
// logic can. It ALSO reconstructs the same cell/name-merge computeHotspots
// itself applies (via clusterFineKeys, fed the same per-first-pass-group
// representative points — the latest-scanned row's own point per group,
// exactly as computeHotspots' own aggregation picks it), so a row
// belonging to any first-pass group that ended up folded into key's own
// merged group is still counted here, not just rows whose OWN individual
// group happens to equal key verbatim. region narrows the SQL query first
// (every candidate row must be in this region anyway, per how
// hotspotGroupKey built the key) before any of this runs. gridRadiusM
// MUST be the same value the caller used to generate key via
// computeHotspots in the first place — a different radius recomputes
// different cell boundaries (and a different merge outcome) and key could
// simply never match any row.
func computeHotspotTimeline(region, key string, from, to time.Time, minTTI, gridRadiusM float64) (*HotspotTimeline, error) {
	return computeHotspotTimelineFiltered(region, key, from, to, minTTI, gridRadiusM, nil)
}

// computeHotspotTimelineFiltered is computeHotspotTimeline with the same
// per-row exclusion hook computeHotspotsFiltered has: a row exclude
// returns true for is dropped BEFORE grouping, so a key produced by a
// filtered hotspot list (the Thống kê "ngoài danh sách GIS" list) resolves
// to exactly the rows that list counted, and the merge outcome matches.
func computeHotspotTimelineFiltered(region, key string, from, to time.Time, minTTI, gridRadiusM float64, exclude func(lat, lng float64) bool) (*HotspotTimeline, error) {
	if key == "" {
		return nil, fmt.Errorf("key is required")
	}
	return hotspotTimelineCore(region, key, from, to, minTTI, gridRadiusM, exclude, nil)
}

// hotspotTimelineCore is the shared implementation. accept, when non-nil,
// replaces the key lookup altogether: only rows it returns true for
// (matched on description / first point) are charted, with no grouping or
// merging — used to chart one specific Flow road (computeFlowLinkTimeline).
func hotspotTimelineCore(region, key string, from, to time.Time, minTTI, gridRadiusM float64, exclude func(lat, lng float64) bool, accept func(description string, lat, lng float64) bool) (*HotspotTimeline, error) {
	if err := validateHistoryRange(from, to); err != nil {
		return nil, err
	}
	if minTTI <= 0 {
		minTTI = defaultHotspotMinTTI()
	}
	if gridRadiusM <= 0 {
		gridRadiusM = defaultGridRadiusM
	}

	tl := &HotspotTimeline{
		Key:    key,
		From:   from.UTC().Format(time.RFC3339),
		To:     to.UTC().Format(time.RFC3339),
		MinTTI: minTTI, Slots: make([]HotspotTimelineSlot, 48),
		Days: gisAreaTimelineEmptyDays(from, to),
	}
	dayIndex := make(map[string]int, len(tl.Days))
	for i, d := range tl.Days {
		dayIndex[d.Date] = i
	}
	for i := range tl.Slots {
		tl.Slots[i] = HotspotTimelineSlot{Slot: i, Label: hotspotTimelineSlotLabel(i)}
	}
	if flowCaptureDB == nil {
		return tl, nil
	}

	rows, err := flowCaptureDB.Query(`
		SELECT fsc.scanned_at, fs.description, fs.first_lat, fs.first_lng, fs.tti_fused
		FROM flow_segments fs
		JOIN flow_scans fsc ON fsc.id = fs.scan_id
		WHERE fsc.scanned_at >= ? AND fsc.scanned_at <= ? AND fs.sub_index = -1
		  AND fsc.region_name = ? AND fs.first_lat IS NOT NULL AND fs.last_lat IS NOT NULL
	`, from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339), region)
	if err != nil {
		return nil, fmt.Errorf("query flow_segments: %w", err)
	}
	defer rows.Close()

	cycleOf, err := flowCycleIDs(from, to)
	if err != nil {
		return nil, err
	}
	// congestedAt: collection cycle → earliest scan time of its congested
	// matching rows, for the per-cycle ("zoneCount") figures.
	congestedAt := map[int]time.Time{}

	type timelineRow struct {
		scannedAt time.Time
		cycle     int
		fineKey   string
		ttiFused  float64
	}
	var buffered []timelineRow
	// Representative point per first-pass group (named or unnamed alike)
	// — the LATEST-scanned row's own point, exactly as computeHotspots'
	// own aggregation picks it (see hotspotAgg.firstLat/firstLng), so
	// clusterFineKeys below reconstructs the identical merge outcome
	// computeHotspots itself derived for this same region/window/radius —
	// named groups participate too, since mergeNearbyGroups itself no
	// longer only touches unnamed ones.
	latestByFineKey := map[string]time.Time{}
	repByFineKey := map[string][2]float64{}

	for rows.Next() {
		var scannedAtStr, description string
		var firstLat, firstLng, ttiFused float64
		if err := rows.Scan(&scannedAtStr, &description, &firstLat, &firstLng, &ttiFused); err != nil {
			return nil, fmt.Errorf("scan timeline row: %w", err)
		}
		scannedAt, err := time.Parse(time.RFC3339, scannedAtStr)
		if err != nil {
			continue // malformed row — skip rather than fail the whole report
		}
		if exclude != nil && exclude(firstLat, firstLng) {
			continue
		}
		if accept != nil && !accept(description, firstLat, firstLng) {
			continue
		}
		fineKey := hotspotGroupKey(region, description, firstLat, firstLng, gridRadiusM)
		buffered = append(buffered, timelineRow{scannedAt, cycleOf[scannedAtStr], fineKey, ttiFused})
		if t, ok := latestByFineKey[fineKey]; !ok || scannedAt.After(t) {
			latestByFineKey[fineKey] = scannedAt
			repByFineKey[fineKey] = [2]float64{firstLat, firstLng}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate timeline rows: %w", err)
	}

	finalKeyOf := clusterFineKeys(repByFineKey, gridRadiusM)

	// dayCounts[slot][dateKey] accumulates the per-day breakdown
	// alongside tl.Slots[slot].Count itself — built into HotspotTimelineSlot.ByDay
	// once every row has been seen (so each slot's days end up sorted,
	// rather than sorting 48 times inside the loop).
	dayCounts := make([]map[string]int, 48)

	for _, r := range buffered {
		rowKey := r.fineKey
		if merged, ok := finalKeyOf[r.fineKey]; ok {
			rowKey = merged
		}
		if accept == nil && rowKey != key {
			continue
		}
		local := r.scannedAt.In(vnLocation)
		slot := local.Hour()*2 + local.Minute()/30
		// AvgTTI/ReadingCount track EVERY matching scan, not gated by
		// minTTI — see HotspotTimelineSlot.AvgTTI's own doc comment for
		// why this must be a broader denominator than Count's.
		tl.Slots[slot].avgTTISum += r.ttiFused
		tl.Slots[slot].ReadingCount++
		dateStr := local.Format("2006-01-02")
		di, inDays := dayIndex[dateStr]
		if inDays {
			tl.Days[di].avgTTISum += r.ttiFused
			tl.Days[di].ReadingCount++
		}
		if r.ttiFused < minTTI {
			continue
		}
		tl.Slots[slot].Count++
		if inDays {
			tl.Days[di].Count++
		}
		if t, ok := congestedAt[r.cycle]; !ok || r.scannedAt.Before(t) {
			congestedAt[r.cycle] = r.scannedAt
		}
		if dayCounts[slot] == nil {
			dayCounts[slot] = map[string]int{}
		}
		dayCounts[slot][dateStr]++
	}
	zoneDayCounts := make([]map[string]int, 48)
	for _, at := range congestedAt {
		local := at.In(vnLocation)
		slot, dateStr := local.Hour()*2+local.Minute()/30, local.Format("2006-01-02")
		tl.Slots[slot].ZoneCount++
		if zoneDayCounts[slot] == nil {
			zoneDayCounts[slot] = map[string]int{}
		}
		zoneDayCounts[slot][dateStr]++
		if di, ok := dayIndex[dateStr]; ok {
			tl.Days[di].ZoneCount++
		}
	}
	for i := range tl.Days {
		if tl.Days[i].ReadingCount > 0 {
			tl.Days[i].AvgTTI = round2(tl.Days[i].avgTTISum / float64(tl.Days[i].ReadingCount))
		}
	}
	for i := range tl.Slots {
		if tl.Slots[i].ReadingCount > 0 {
			tl.Slots[i].AvgTTI = round2(tl.Slots[i].avgTTISum / float64(tl.Slots[i].ReadingCount))
		}
	}

	for slot, counts := range dayCounts {
		if len(counts) == 0 {
			continue
		}
		dates := make([]string, 0, len(counts))
		for d := range counts {
			dates = append(dates, d)
		}
		sort.Strings(dates)
		byDay := make([]HotspotTimelineDayCount, len(dates))
		for i, d := range dates {
			t, err := time.ParseInLocation("2006-01-02", d, vnLocation)
			weekday := ""
			if err == nil {
				weekday = weekdayNamesVI[t.Weekday()]
			}
			byDay[i] = HotspotTimelineDayCount{Date: d, Weekday: weekday, Count: counts[d], ZoneCount: zoneDayCounts[slot][d]}
		}
		tl.Slots[slot].ByDay = byDay
	}

	return tl, nil
}
