package buildings3d

import (
	"encoding/binary"
	"errors"
	"math"
)

type pt struct{ lng, lat float64 }

// outerRings returns the outer ring of every polygon in a (Multi)Polygon WKB / EWKB / ISO-WKB blob.
func outerRings(b []byte) ([][]pt, error) {
	p := 0
	var out [][]pt
	var geom func() error
	geom = func() error {
		if p+5 > len(b) {
			return errors.New("wkb: truncated")
		}
		var bo binary.ByteOrder = binary.LittleEndian
		if b[p] == 0 {
			bo = binary.BigEndian
		}
		t := bo.Uint32(b[p+1:])
		p += 5
		dims := 2
		base := t & 0xFFFF
		if t&0x80000000 != 0 { // EWKB Z
			dims++
		}
		if t&0x40000000 != 0 { // EWKB M
			dims++
		}
		if t&0x20000000 != 0 { // SRID
			p += 4
		}
		if base >= 1000 { // ISO: 1000 Z, 2000 M, 3000 ZM
			switch base / 1000 {
			case 1, 2:
				dims = 3
			case 3:
				dims = 4
			}
			base %= 1000
		}
		switch base {
		case 3: // Polygon
			if p+4 > len(b) {
				return errors.New("wkb: truncated")
			}
			nr := int(bo.Uint32(b[p:]))
			p += 4
			for r := 0; r < nr; r++ {
				if p+4 > len(b) {
					return errors.New("wkb: truncated")
				}
				np := int(bo.Uint32(b[p:]))
				p += 4
				if np < 0 || p+np*dims*8 > len(b) {
					return errors.New("wkb: truncated")
				}
				if r == 0 {
					ring := make([]pt, np)
					for i := 0; i < np; i++ {
						o := p + i*dims*8
						ring[i] = pt{math.Float64frombits(bo.Uint64(b[o:])), math.Float64frombits(bo.Uint64(b[o+8:]))}
					}
					out = append(out, ring)
				}
				p += np * dims * 8
			}
		case 6: // MultiPolygon
			if p+4 > len(b) {
				return errors.New("wkb: truncated")
			}
			n := int(bo.Uint32(b[p:]))
			p += 4
			for i := 0; i < n; i++ {
				if err := geom(); err != nil {
					return err
				}
			}
		default:
			return errors.New("wkb: not a polygon")
		}
		return nil
	}
	if err := geom(); err != nil {
		return out, err
	}
	return out, nil
}

// ringAreaM2 is the planar area (m²) of a lng/lat ring, via a local equirectangular projection.
func ringAreaM2(r []pt) float64 {
	if len(r) < 3 {
		return 0
	}
	sx := 111320.0 * math.Cos(r[0].lat*math.Pi/180)
	sy := 110574.0
	var s float64
	for i, j := 0, len(r)-1; i < len(r); j, i = i, i+1 {
		s += r[j].lng*sx*(r[i].lat*sy) - r[i].lng*sx*(r[j].lat*sy)
	}
	return math.Abs(s) * 0.5
}

// simplifyFlat rounds to 5 decimals (~1 m), drops repeated points and the closing point, and
// evenly decimates rings above maxVerts. Returns [lng0,lat0,lng1,lat1,…] or nil if degenerate.
func simplifyFlat(r []pt, maxVerts int) []float64 {
	var d []pt
	for _, p := range r {
		q := pt{math.Round(p.lng*1e5) / 1e5, math.Round(p.lat*1e5) / 1e5}
		if len(d) == 0 || d[len(d)-1] != q {
			d = append(d, q)
		}
	}
	if len(d) >= 2 && d[0] == d[len(d)-1] {
		d = d[:len(d)-1]
	}
	if len(d) < 3 {
		return nil
	}
	if len(d) > maxVerts {
		step := float64(len(d)) / float64(maxVerts)
		nd := make([]pt, 0, maxVerts)
		for i := 0; i < maxVerts; i++ {
			nd = append(nd, d[int(float64(i)*step)])
		}
		d = nd
	}
	out := make([]float64, 0, len(d)*2)
	for _, p := range d {
		out = append(out, p.lng, p.lat)
	}
	return out
}
