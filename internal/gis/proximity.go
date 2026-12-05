package gis

import "math"

// This file ports the exact proximity math www/map.html already uses for
// the "Search area" (circle) and "🛣 Theo tuyến" (route corridor) camera
// tools — haversine(), toXYkm(), projectOnSegmentKm(), nearestOnPolyline()
// — so "is this incident near a congestion-risk point/segment" behaves
// identically to those existing, already-tuned features, per the admin's
// explicit request to reuse that same definition of "gần".

// haversineKm returns the great-circle distance between two lat/lng points,
// in kilometers. Mirrors map.html's haversine() exactly.
func haversineKm(lat1, lon1, lat2, lon2 float64) float64 {
	const r = 6371.0
	dLat := (lat2 - lat1) * math.Pi / 180
	dLon := (lon2 - lon1) * math.Pi / 180
	a := math.Pow(math.Sin(dLat/2), 2) +
		math.Cos(lat1*math.Pi/180)*math.Cos(lat2*math.Pi/180)*math.Pow(math.Sin(dLon/2), 2)
	return r * 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
}

// toXYkm projects (lat,lng) to a local flat equirectangular (x,y) in km
// around refLat — mirrors map.html's toXYkm() exactly (same flat-earth
// approximation, accurate at road/corridor scale).
func toXYkm(lat, lng, refLat float64) (x, y float64) {
	return lng * 111.32 * math.Cos(refLat*math.Pi/180), lat * 111.32
}

// projectOnSegmentKm returns the perpendicular distance (km) from point
// (px,py) to segment [(ax,ay),(bx,by)], all in local km coordinates.
// Mirrors map.html's projectOnSegmentKm() exactly.
func projectOnSegmentKm(px, py, ax, ay, bx, by float64) float64 {
	dx, dy := bx-ax, by-ay
	len2 := dx*dx + dy*dy
	t := 0.0
	if len2 > 0 {
		t = ((px-ax)*dx + (py-ay)*dy) / len2
	}
	if t < 0 {
		t = 0
	} else if t > 1 {
		t = 1
	}
	return math.Hypot(px-(ax+t*dx), py-(ay+t*dy))
}

// nearestOnPolylineKm returns the perpendicular distance (km) from
// (lat,lng) to the closest point on the [lng,lat] polyline line. Mirrors
// map.html's nearestOnPolyline() (distance component only — the along-
// route ordering it also computes has no use server-side).
func nearestOnPolylineKm(lat, lng float64, line [][2]float64) (float64, bool) {
	if len(line) < 2 {
		return 0, false
	}
	refLat := line[0][1]
	px, py := toXYkm(lat, lng, refLat)
	best := math.Inf(1)
	for i := 0; i < len(line)-1; i++ {
		lng1, lat1 := line[i][0], line[i][1]
		lng2, lat2 := line[i+1][0], line[i+1][1]
		ax, ay := toXYkm(lat1, lng1, refLat)
		bx, by := toXYkm(lat2, lng2, refLat)
		dist := projectOnSegmentKm(px, py, ax, ay, bx, by)
		if dist < best {
			best = dist
		}
	}
	return best, true
}

// pointInRing reports whether (lat,lng) is inside ring — ring is [lng,lat]
// pairs (Feature.Line's own convention), open (first point not repeated).
// Standard even-odd ray-casting test, mirroring internal/auth's own
// pointInRing (same algorithm, same coordinate order) so a "vùng" GIS
// feature and a Region polygon agree on what "inside" means.
func pointInRing(lat, lng float64, ring [][2]float64) bool {
	n := len(ring)
	if n < 3 {
		return false
	}
	inside := false
	for i, j := 0, n-1; i < n; j, i = i, i+1 {
		xi, yi := ring[i][0], ring[i][1]
		xj, yj := ring[j][0], ring[j][1]
		if (yi > lat) != (yj > lat) {
			slope := (xj - xi) * (lat - yi) / (yj - yi)
			if lng < xi+slope {
				inside = !inside
			}
		}
	}
	return inside
}

// polygonAreaKm2 returns ring's approximate area in square kilometers, via
// the shoelace formula over a local flat projection (toXYkm, same
// approximation nearestOnPolylineKm already uses — accurate at the
// city/district scale a GIS "vùng" is drawn at). Used only to rank
// overlapping polygon features within the same layer by specificity (a
// smaller vùng should win over a larger one it's nested inside), never
// compared across kinds.
func polygonAreaKm2(ring [][2]float64) float64 {
	n := len(ring)
	if n < 3 {
		return 0
	}
	refLat := ring[0][1]
	sum := 0.0
	for i := 0; i < n; i++ {
		j := (i + 1) % n
		xi, yi := toXYkm(ring[i][1], ring[i][0], refLat)
		xj, yj := toXYkm(ring[j][1], ring[j][0], refLat)
		sum += xi*yj - xj*yi
	}
	return math.Abs(sum) / 2
}

// Match is one Feature found within its own RadiusM (point/segment) or
// boundary (polygon) of a queried point.
type Match struct {
	Feature   *Feature
	Layer     *Layer
	DistanceM float64
}

// MatchNear returns every feature, across every layer, that contains
// (lat,lng) — point/segment features via their own RadiusM (haversineKm /
// nearestOnPolylineKm), exactly like the existing camera radius/route
// tools, and polygon features via point-in-polygon (no radius involved).
func MatchNear(lat, lng float64) []Match {
	var out []Match
	for _, f := range ListFeatures("") {
		var distM float64
		switch f.Kind {
		case FeatureKindPoint:
			if f.RadiusM <= 0 {
				continue
			}
			distM = haversineKm(lat, lng, f.Lat, f.Lng) * 1000
			if distM > f.RadiusM {
				continue
			}
		case FeatureKindSegment:
			if f.RadiusM <= 0 {
				continue
			}
			d, ok := nearestOnPolylineKm(lat, lng, f.Line)
			if !ok {
				continue
			}
			distM = d * 1000
			if distM > f.RadiusM {
				continue
			}
		case FeatureKindPolygon:
			if !pointInRing(lat, lng, f.Line) {
				continue
			}
			distM = 0
		default:
			continue
		}
		l, ok := GetLayer(f.LayerID)
		if !ok {
			continue
		}
		out = append(out, Match{Feature: f, Layer: l, DistanceM: distM})
	}
	return out
}

// CongestionRiskMatch returns the first feature (across every layer, in
// MatchNear's order) whose layer has FlagsIncidentCongestionRisk set, for
// (lat,lng) — the server-side source of truth behind Incident.
// CongestionRiskPoint auto-detection. map.html's incident-add form calls
// the /api/gis/congestion-check endpoint built on this (see api.go) instead
// of running this check against its own client-side _gisLayers, since
// _gisLayers only holds whatever GIS layers the CURRENT user happens to
// have view permission for — whether an incident sits near a "28 điểm nguy
// cơ ùn tắc" point/segment is meant to be the same answer for every user,
// not something that silently stops working for a user who (now, or under
// a future per-layer permission model) can't see that specific layer.
func CongestionRiskMatch(lat, lng float64) (Match, bool) {
	for _, m := range MatchNear(lat, lng) {
		if m.Layer.FlagsIncidentCongestionRisk {
			return m, true
		}
	}
	return Match{}, false
}

// MatchesCongestionRisk reports whether (lat,lng) falls within any feature
// belonging to a layer with FlagsIncidentCongestionRisk set.
func MatchesCongestionRisk(lat, lng float64) bool {
	_, ok := CongestionRiskMatch(lat, lng)
	return ok
}

// MatchFeatureInLayer returns the SINGLE feature within layerID that
// contains (lat,lng) — for internal/traffic's "Thống kê" page
// (gis_stats.go), which groups flow-capture readings by a FIXED set of
// admin-defined zones instead of auto-discovering clusters. Unlike
// MatchNear (every matching feature, across every layer), a reading needs
// exactly one zone to count toward, so when two features in the SAME layer
// overlap, this picks whichever the point is proportionally closest to the
// CENTER of (distance as a fraction of that feature's own RadiusM, for a
// point/segment) — a reading just inside a small zone's edge counts toward
// that small zone, not a much larger one it also happens to overlap. A
// polygon feature has no RadiusM to take a fraction of, so its own area
// (km²) stands in for that fraction instead — the same "more specific zone
// wins" idea, generalized from radius to area.
func MatchFeatureInLayer(layerID string, lat, lng float64) (feature *Feature, distanceM float64, ok bool) {
	var best *Feature
	bestFrac := math.Inf(1)
	var bestDist float64
	for _, f := range ListFeatures(layerID) {
		var distM, frac float64
		switch f.Kind {
		case FeatureKindPoint:
			if f.RadiusM <= 0 {
				continue
			}
			distM = haversineKm(lat, lng, f.Lat, f.Lng) * 1000
			if distM > f.RadiusM {
				continue
			}
			frac = distM / f.RadiusM
		case FeatureKindSegment:
			if f.RadiusM <= 0 {
				continue
			}
			d, ok := nearestOnPolylineKm(lat, lng, f.Line)
			if !ok {
				continue
			}
			distM = d * 1000
			if distM > f.RadiusM {
				continue
			}
			frac = distM / f.RadiusM
		case FeatureKindPolygon:
			if !pointInRing(lat, lng, f.Line) {
				continue
			}
			distM = 0
			frac = polygonAreaKm2(f.Line)
		default:
			continue
		}
		if frac < bestFrac {
			bestFrac = frac
			bestDist = distM
			best = f
		}
	}
	if best == nil {
		return nil, 0, false
	}
	return best, bestDist, true
}
