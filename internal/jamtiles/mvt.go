// Package jamtiles — VietMap Live Traffic tile tooling: a decoder for the
// vector tiles, tile geometry helpers, and (so far) the admin survey tool that
// measures what a city-wide, non-green-only history would cost before any
// collector is built.
package jamtiles

import (
	"errors"
	"fmt"
	"math"
)

// Pt is one tile-space coordinate (extent units, usually 0..4096; the buffer
// around the tile can make it negative or larger).
type Pt struct{ X, Y int32 }

// Feature is one decoded MVT feature (lines only; that is all the jam layer has).
type Feature struct {
	ID    uint64
	Type  int
	Props map[string]any
	Lines [][]Pt
}

// Layer is one decoded MVT layer.
type Layer struct {
	Name     string
	Extent   int
	Features []Feature
}

type pbReader struct {
	b []byte
	i int
}

var errTrunc = errors.New("mvt: truncated or malformed protobuf")

func (r *pbReader) varint() (uint64, error) {
	var v uint64
	for s := uint(0); s < 70; s += 7 {
		if r.i >= len(r.b) {
			return 0, errTrunc
		}
		c := r.b[r.i]
		r.i++
		v |= uint64(c&0x7f) << s
		if c&0x80 == 0 {
			return v, nil
		}
	}
	return 0, errTrunc
}

// next returns the next field: number, wire type, and either the varint value
// (wt 0) or the length-delimited / fixed payload (wt 1,2,5).
func (r *pbReader) next() (fn int, wt int, num uint64, data []byte, err error) {
	k, err := r.varint()
	if err != nil {
		return
	}
	fn, wt = int(k>>3), int(k&7)
	switch wt {
	case 0:
		num, err = r.varint()
	case 1:
		if r.i+8 > len(r.b) {
			err = errTrunc
			return
		}
		data = r.b[r.i : r.i+8]
		r.i += 8
	case 2:
		var l uint64
		if l, err = r.varint(); err != nil {
			return
		}
		if l > uint64(len(r.b)-r.i) {
			err = errTrunc
			return
		}
		data = r.b[r.i : r.i+int(l)]
		r.i += int(l)
	case 5:
		if r.i+4 > len(r.b) {
			err = errTrunc
			return
		}
		data = r.b[r.i : r.i+4]
		r.i += 4
	default:
		err = fmt.Errorf("mvt: unsupported wire type %d", wt)
	}
	return
}

func zigzag(n uint64) int64 { return int64(n>>1) ^ -int64(n&1) }

func packedVarints(b []byte) ([]uint64, error) {
	r := &pbReader{b: b}
	var out []uint64
	for r.i < len(r.b) {
		v, err := r.varint()
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func parseValue(b []byte) (any, error) {
	r := &pbReader{b: b}
	for r.i < len(r.b) {
		fn, _, num, data, err := r.next()
		if err != nil {
			return nil, err
		}
		switch fn {
		case 1:
			return string(data), nil
		case 2:
			if len(data) == 4 {
				bits := uint32(data[0]) | uint32(data[1])<<8 | uint32(data[2])<<16 | uint32(data[3])<<24
				return float64(math.Float32frombits(bits)), nil
			}
		case 3:
			if len(data) == 8 {
				var bits uint64
				for k := 0; k < 8; k++ {
					bits |= uint64(data[k]) << (8 * uint(k))
				}
				return math.Float64frombits(bits), nil
			}
		case 4, 5:
			return int64(num), nil
		case 6:
			return zigzag(num), nil
		case 7:
			return num != 0, nil
		}
	}
	return nil, nil
}

func decodeGeometry(cmds []uint64) [][]Pt {
	var lines [][]Pt
	var cur []Pt
	var x, y int32
	for i := 0; i < len(cmds); {
		c := cmds[i]
		i++
		id, cnt := c&7, int(c>>3)
		for k := 0; k < cnt; k++ {
			switch id {
			case 1, 2: // MoveTo, LineTo
				if i+2 > len(cmds) {
					return lines
				}
				x += int32(zigzag(cmds[i]))
				y += int32(zigzag(cmds[i+1]))
				i += 2
				if id == 1 {
					if len(cur) > 0 {
						lines = append(lines, cur)
					}
					cur = nil
				}
				cur = append(cur, Pt{x, y})
			case 7: // ClosePath — not used by line layers
			}
		}
	}
	if len(cur) > 0 {
		lines = append(lines, cur)
	}
	return lines
}

// DecodeTile decodes a Mapbox Vector Tile. It never panics on malformed input.
func DecodeTile(b []byte) ([]Layer, error) {
	var layers []Layer
	top := &pbReader{b: b}
	for top.i < len(top.b) {
		fn, _, _, data, err := top.next()
		if err != nil {
			return nil, err
		}
		if fn != 3 {
			continue
		}
		L := Layer{Extent: 4096}
		var keys []string
		var vals []any
		var rawFeats [][]byte
		lr := &pbReader{b: data}
		for lr.i < len(lr.b) {
			f2, _, n2, d2, err := lr.next()
			if err != nil {
				return nil, err
			}
			switch f2 {
			case 1:
				L.Name = string(d2)
			case 2:
				rawFeats = append(rawFeats, d2)
			case 3:
				keys = append(keys, string(d2))
			case 4:
				v, err := parseValue(d2)
				if err != nil {
					return nil, err
				}
				vals = append(vals, v)
			case 5:
				L.Extent = int(n2)
			}
		}
		for _, rf := range rawFeats {
			F := Feature{Props: map[string]any{}}
			var tags, geom []uint64
			fr := &pbReader{b: rf}
			for fr.i < len(fr.b) {
				f3, _, n3, d3, err := fr.next()
				if err != nil {
					return nil, err
				}
				switch f3 {
				case 1:
					F.ID = n3
				case 2:
					if tags, err = packedVarints(d3); err != nil {
						return nil, err
					}
				case 3:
					F.Type = int(n3)
				case 4:
					if geom, err = packedVarints(d3); err != nil {
						return nil, err
					}
				}
			}
			for k := 0; k+1 < len(tags); k += 2 {
				if int(tags[k]) < len(keys) && int(tags[k+1]) < len(vals) {
					F.Props[keys[tags[k]]] = vals[tags[k+1]]
				}
			}
			F.Lines = decodeGeometry(geom)
			L.Features = append(L.Features, F)
		}
		layers = append(layers, L)
	}
	return layers, nil
}

// State is a feature's jam state from its `right` property (1 free, 2 slow,
// 4 jam, 5 severe); 0 when absent.
func (f Feature) State() int {
	switch v := f.Props["right"].(type) {
	case int64:
		return int(v)
	case float64:
		return int(v)
	}
	return 0
}
