package traffic

// los_config.go — every LOS ↔ TTI threshold used for the Flow statistics and
// the TTI-suggestion pages comes from the admin's LOS table (Admin Config →
// trafficmetrics.Config.LOSLevels), never from constants baked in here: the
// admin may rename the levels or move their TTI boundaries, and these pages
// must follow.

import (
	"math"
	"sort"
	"strings"

	"github.com/AlexxIT/go2rtc/internal/trafficmetrics"
)

// fallbackHotspotMinTTI is only used when the configured table has no level
// to derive a default from (never the case with a valid config).
const fallbackHotspotMinTTI = 1.96

// losLevelsAsc returns the configured LOS levels sorted by TTIMin ascending.
func losLevelsAsc() []trafficmetrics.LOSLevel {
	levels := append([]trafficmetrics.LOSLevel(nil), trafficmetrics.GetConfig().LOSLevels...)
	sort.Slice(levels, func(i, j int) bool { return levels[i].TTIMin < levels[j].TTIMin })
	return levels
}

// defaultHotspotMinTTI is the default "Mức ùn tối thiểu": the TTI boundary
// of the configured level labelled "D" (sustained congestion worth tracking),
// else the middle level of whatever table the admin configured.
func defaultHotspotMinTTI() float64 {
	levels := losLevelsAsc()
	if len(levels) == 0 {
		return fallbackHotspotMinTTI
	}
	for _, lv := range levels {
		if strings.EqualFold(lv.Label, "D") {
			return lv.TTIMin
		}
	}
	return levels[len(levels)/2].TTIMin
}

// congestedLevelLabels are the configured levels at or above the default
// "ùn" boundary — the pre-selected levels of the Flow statistics filter.
func congestedLevelLabels() []string {
	min := defaultHotspotMinTTI()
	out := []string{}
	for _, lv := range losLevelsAsc() {
		if lv.TTIMin >= min {
			out = append(out, lv.Label)
		}
	}
	return out
}

// normalizeLevels maps the requested labels onto the configured level labels
// (case-insensitive, de-duplicated, unknown labels dropped); empty result =
// no level filter.
func normalizeLevels(levels []string) []string {
	byFold := map[string]string{}
	for _, lv := range losLevelsAsc() {
		byFold[strings.ToUpper(lv.Label)] = lv.Label
	}
	seen := map[string]bool{}
	out := []string{}
	for _, l := range levels {
		canon, ok := byFold[strings.ToUpper(strings.TrimSpace(l))]
		if ok && !seen[canon] {
			seen[canon] = true
			out = append(out, canon)
		}
	}
	return out
}

// LevelBand is one configured LOS level with its TTI interval [TTIMin, TTIMax)
// (TTIMax nil = open-ended top level; TTIMin 0 for the lowest level, which
// also absorbs anything below its own boundary — same as ClassifyLOS).
type LevelBand struct {
	Label  string   `json:"label"`
	TTIMin float64  `json:"ttiMin"`
	TTIMax *float64 `json:"ttiMax,omitempty"`
}

// levelBands returns the TTI interval of each requested (canonical) label.
func levelBands(labels []string) []LevelBand {
	want := map[string]bool{}
	for _, l := range labels {
		want[l] = true
	}
	all := losLevelsAsc()
	out := []LevelBand{}
	for i, lv := range all {
		if !want[lv.Label] {
			continue
		}
		b := LevelBand{Label: lv.Label, TTIMin: lv.TTIMin}
		if i == 0 {
			b.TTIMin = 0
		}
		if i+1 < len(all) {
			hi := all[i+1].TTIMin
			b.TTIMax = &hi
		}
		out = append(out, b)
	}
	return out
}

// levelHitExpr is the SQL boolean "this reading's tti_fused falls in one of
// the requested levels' TTI intervals under the CURRENT admin LOS table",
// plus its bound args. (Not the los_label stored at scan time: that was
// computed with whatever table was configured THEN, so a later threshold
// change would make the filter disagree with the TTI-based pages.) With no
// levels it is the constant 1 — every reading counts.
func levelHitExpr(labels []string) (string, []any) {
	bands := levelBands(labels)
	if len(bands) == 0 {
		return "1", nil
	}
	var parts []string
	var args []any
	for _, b := range bands {
		switch {
		case b.TTIMax == nil:
			parts = append(parts, "fs.tti_fused >= ?")
			args = append(args, b.TTIMin)
		case b.TTIMin <= 0:
			parts = append(parts, "fs.tti_fused < ?")
			args = append(args, *b.TTIMax)
		default:
			parts = append(parts, "(fs.tti_fused >= ? AND fs.tti_fused < ?)")
			args = append(args, b.TTIMin, *b.TTIMax)
		}
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

// ttiInLevels reports whether a TTI value is classified (by the current
// admin table) as one of the given canonical labels.
func ttiInLevels(tti float64, labels map[string]bool) bool {
	if math.IsNaN(tti) {
		return false
	}
	return labels[trafficmetrics.ClassifyLOS(tti, trafficmetrics.GetConfig().LOSLevels).Label]
}
