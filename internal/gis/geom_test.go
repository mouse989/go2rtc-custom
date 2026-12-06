package gis

import (
	"math"
	"testing"
)

// eastLine returns a straight east-going [lng,lat] line of about lengthM
// meters at the equator-ish latitude 10.8, built from n equal pieces.
func eastLine(lengthM float64, n int) [][2]float64 {
	degPerM := 1 / (111320.0 * math.Cos(10.8*math.Pi/180))
	line := make([][2]float64, n+1)
	for i := 0; i <= n; i++ {
		line[i] = [2]float64{106.7 + degPerM*lengthM*float64(i)/float64(n), 10.8}
	}
	return line
}

func TestResampleLineSpacingAndEnds(t *testing.T) {
	line := eastLine(1000, 7) // ~1000 m, uneven vertex spacing vs 300 m
	pts := ResampleLine(line, 300)
	// 0, 300, 600, 900 → 900 is only 100 m (< 150) from the end, dropped → 0,300,600,end
	if len(pts) != 4 {
		t.Fatalf("expected 4 points, got %d: %v", len(pts), pts)
	}
	if pts[0] != line[0] || pts[len(pts)-1] != line[len(line)-1] {
		t.Error("must start at the first point and end at the last point")
	}
	for i := 1; i < len(pts)-1; i++ {
		d := LineLengthM([][2]float64{pts[i-1], pts[i]})
		if math.Abs(d-300) > 2 {
			t.Errorf("leg %d = %.1f m, want ~300", i, d)
		}
	}
	if last := LineLengthM(pts[len(pts)-2:]); last < 150 {
		t.Errorf("last leg %.1f m should not be a sliver", last)
	}
}

func TestResampleLineShortAndDegenerate(t *testing.T) {
	short := eastLine(200, 1)
	if got := ResampleLine(short, 300); len(got) != 2 {
		t.Errorf("a line shorter than spacing should give just its endpoints, got %d", len(got))
	}
	if got := ResampleLine(eastLine(1000, 3), 0); len(got) != 2 {
		t.Errorf("spacing 0 should give just endpoints, got %d", len(got))
	}
	if got := ResampleLine([][2]float64{{1, 2}}, 300); len(got) != 1 {
		t.Errorf("single point passes through, got %v", got)
	}
}

func TestReverseLine(t *testing.T) {
	r := ReverseLine([][2]float64{{1, 1}, {2, 2}, {3, 3}})
	if r[0] != [2]float64{3, 3} || r[2] != [2]float64{1, 1} {
		t.Errorf("unexpected reverse %v", r)
	}
}
