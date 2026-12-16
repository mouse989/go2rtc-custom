package traffic

// hotspot_sections.go — "vẽ từng đoạn": for the hotspot groups that survive
// the limit, attach every member road section (that was congested at least
// once) with its own real geometry and LOS, so a map can draw the actual
// sections instead of the single representative line of each merged group.

import (
	"math"
	"sort"

	"github.com/AlexxIT/go2rtc/internal/trafficmetrics"
)

// maxSectionGeomScans bounds how many raw scans one hotspot request may
// parse to find section geometries; a section left unresolved is drawn as
// a straight first→last line by the page.
const maxSectionGeomScans = 150

func attachHotspotSections(out []HotspotSuggestion, secsByKey map[string]map[string]*sectionAgg) {
	needed := map[string]roadNeed{}
	scanOf := map[string]int64{}
	type ref struct {
		hi int
		k  string
		sa *sectionAgg
	}
	var refs []ref
	for i := range out {
		for sk, sa := range secsByKey[out[i].Key] {
			if sa.congestedCount < 1 {
				continue // only sections that actually reached the minimum TTI
			}
			// sk was built as roadGeomKey(region, desc, firstLat, firstLng).
			needed[sk] = roadNeed{region: out[i].RegionName, desc: sa.description, lat: sa.firstLat, lng: sa.firstLng}
			scanOf[sk] = sa.scanID
			refs = append(refs, ref{i, sk, sa})
		}
	}
	if len(refs) == 0 {
		return
	}
	found, _ := resolveRoadGeometries(needed, scanOf, maxSectionGeomScans)
	losLevels := trafficmetrics.GetConfig().LOSLevels
	sort.Slice(refs, func(a, b int) bool {
		if refs[a].hi != refs[b].hi {
			return refs[a].hi < refs[b].hi
		}
		if refs[a].sa.congestedCount != refs[b].sa.congestedCount {
			return refs[a].sa.congestedCount > refs[b].sa.congestedCount
		}
		return refs[a].k < refs[b].k
	})
	for _, r := range refs {
		avg := r.sa.ttiSum / float64(r.sa.scanCount)
		out[r.hi].Sections = append(out[r.hi].Sections, HotspotSection{
			Description: r.sa.description,
			FirstLat:    r.sa.firstLat, FirstLng: r.sa.firstLng, LastLat: r.sa.lastLat, LastLng: r.sa.lastLng,
			ScanCount: r.sa.scanCount, CongestedCount: r.sa.congestedCount,
			AvgTTI:   math.Round(avg*100) / 100,
			LOSLabel: trafficmetrics.ClassifyLOS(avg, losLevels).Label,
			Geometry: found[r.k],
		})
	}
}
