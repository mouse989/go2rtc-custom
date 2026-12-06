package gis

// geom.go — polyline helpers for generating Routing (internal/traveltime)
// routes from GIS geometry: a route is origin → waypoints → destination,
// and each consecutive pair is one routing call / one per-leg TTI, so the
// waypoints are placed at a fixed spacing along the drawn line.

// LineLengthM returns the length of a [lng,lat] polyline in meters.
func LineLengthM(line [][2]float64) float64 {
	total := 0.0
	for i := 1; i < len(line); i++ {
		total += haversineKm(line[i-1][1], line[i-1][0], line[i][1], line[i][0]) * 1000
	}
	return total
}

// ResampleLine returns points every spacingM meters along a [lng,lat]
// polyline, always starting at its first point and ending at its last.
// An intermediate point closer than spacingM/2 to the end is dropped, so
// the final leg is never a tiny sliver (its routing TTI would be noise).
// spacingM <= 0 returns just the two endpoints.
func ResampleLine(line [][2]float64, spacingM float64) [][2]float64 {
	if len(line) < 2 {
		return append([][2]float64(nil), line...)
	}
	first, last := line[0], line[len(line)-1]
	total := LineLengthM(line)
	if spacingM <= 0 || total <= spacingM {
		return [][2]float64{first, last}
	}

	out := [][2]float64{first}
	next := spacingM // distance along the line of the next point to emit
	walked := 0.0
	for i := 1; i < len(line); i++ {
		a, b := line[i-1], line[i]
		seg := haversineKm(a[1], a[0], b[1], b[0]) * 1000
		for seg > 0 && next <= walked+seg {
			t := (next - walked) / seg
			out = append(out, [2]float64{a[0] + (b[0]-a[0])*t, a[1] + (b[1]-a[1])*t})
			next += spacingM
		}
		walked += seg
	}
	// Drop a trailing intermediate point that lands too close to the end
	// (including exactly on it), then close with the true last point.
	if n := len(out); n > 1 && total-(spacingM*float64(n-1)) < spacingM/2 {
		out = out[:n-1]
	}
	return append(out, last)
}

// PointInPolygon reports whether (lat,lng) is inside a [lng,lat] ring.
func PointInPolygon(lat, lng float64, ring [][2]float64) bool {
	return pointInRing(lat, lng, ring)
}

// DistanceM is the great-circle distance between two points, in meters.
func DistanceM(lat1, lng1, lat2, lng2 float64) float64 {
	return haversineKm(lat1, lng1, lat2, lng2) * 1000
}

// ReverseLine returns a reversed copy of line.
func ReverseLine(line [][2]float64) [][2]float64 {
	out := make([][2]float64, len(line))
	for i, p := range line {
		out[len(line)-1-i] = p
	}
	return out
}
