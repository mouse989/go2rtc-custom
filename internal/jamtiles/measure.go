package jamtiles

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/AlexxIT/go2rtc/internal/auth"
)

// Hooks for tests (point the survey at an httptest server / fixed key).
var (
	upstreamOverride string
	keyOverride      string
)

func creds() (base, key string) {
	base, key = auth.LiveTrafficCredentials()
	if upstreamOverride != "" {
		base = upstreamOverride
	}
	if keyOverride != "" {
		key = keyOverride
	}
	return
}

var httpClient = &http.Client{Timeout: 20 * time.Second}

// fetched is one tile download.
type fetched struct {
	Status      int
	WireBytes   int
	Body        []byte // gunzipped
	TileAgeSec  int
	ETag        string
	CacheCtl    string
	Err         string
	AuthOrLimit bool // 401 / 403 / 429 — the survey aborts on repeated ones
}

func redact(s, key string) string {
	if key != "" {
		s = strings.ReplaceAll(s, key, "***")
	}
	return s
}

func fetchTile(t Tile) fetched {
	base, key := creds()
	var f fetched
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/%d/%d/%d?api_key=%s", base, t.Z, t.X, t.Y, key), nil)
	if err != nil {
		f.Err = redact(err.Error(), key)
		return f
	}
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := httpClient.Do(req)
	if err != nil {
		f.Err = redact(err.Error(), key)
		return f
	}
	defer resp.Body.Close()
	f.Status = resp.StatusCode
	f.AuthOrLimit = f.Status == 401 || f.Status == 403 || f.Status == 429
	f.ETag, f.CacheCtl = resp.Header.Get("ETag"), resp.Header.Get("Cache-Control")
	f.TileAgeSec, _ = strconv.Atoi(resp.Header.Get("X-Tile-Age"))
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		f.Err = redact(err.Error(), key)
		return f
	}
	f.WireBytes = len(body)
	if f.Status != http.StatusOK {
		return f
	}
	if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
		zr, err := gzip.NewReader(bytes.NewReader(body))
		if err == nil {
			body, err = io.ReadAll(io.LimitReader(zr, 32<<20))
		}
		if err != nil {
			f.Err = "gunzip: " + err.Error()
			return f
		}
	}
	f.Body = body
	return f
}

// Measure is what one tile contributes to the survey.
type Measure struct {
	Tile         Tile
	Status       int
	WireBytes    int
	DecodedBytes int
	TileAgeSec   int
	Features     int
	LenM         [6]float64 // metres per state (index = state 1..5), clipped to the tile
	Vertices     [6]int
	NonGreenGz   int // gzip size of the clipped state-2/4/5 geometry, compactly encoded
	Classes      map[int]bool
	Oneways      map[int]bool
	Err          string
}

func (m Measure) totalM() float64 {
	var s float64
	for _, v := range m.LenM {
		s += v
	}
	return s
}
func (m Measure) nonGreenM() float64 { return m.LenM[2] + m.LenM[4] + m.LenM[5] }

// measureBody decodes a tile body and measures it, clipping every line to
// `box` (tile units; nil = the tile's own 0..extent box) and scaling with mpu.
func measureBody(t Tile, f fetched) Measure {
	m := Measure{Tile: t, Status: f.Status, WireBytes: f.WireBytes, TileAgeSec: f.TileAgeSec, Err: f.Err,
		Classes: map[int]bool{}, Oneways: map[int]bool{}}
	if f.Body == nil {
		return m
	}
	m.DecodedBytes = len(f.Body)
	layers, err := DecodeTile(f.Body)
	if err != nil {
		m.Err = "decode: " + err.Error()
		return m
	}
	var ng bytes.Buffer
	tmp := make([]byte, binary.MaxVarintLen64)
	putV := func(v int64) { ng.Write(tmp[:binary.PutVarint(tmp, v)]) }
	for _, L := range layers {
		if L.Name != "jam" {
			continue
		}
		ext := float64(L.Extent)
		mpu := t.metersPerUnit(L.Extent)
		for _, ft := range L.Features {
			m.Features++
			st := ft.State()
			if st < 0 || st > 5 {
				st = 0
			}
			if c, ok := ft.Props["class"].(int64); ok {
				m.Classes[int(c)] = true
			}
			if c, ok := ft.Props["oneway"].(int64); ok {
				m.Oneways[int(c)] = true
			}
			for _, ln := range ft.Lines {
				for _, piece := range clipPolyline(ln, ext) {
					m.LenM[st] += lengthUnits([][]PtF{piece}) * mpu
					m.Vertices[st] += len(piece)
					if st != 1 {
						putV(int64(st)<<32 | int64(len(piece)))
						px, py := int64(0), int64(0)
						for _, p := range piece {
							x, y := int64(p.X+0.5), int64(p.Y+0.5)
							putV(x - px)
							putV(y - py)
							px, py = x, y
						}
					}
				}
			}
		}
	}
	if ng.Len() > 0 {
		var gz bytes.Buffer
		w := gzip.NewWriter(&gz)
		_, _ = w.Write(ng.Bytes())
		_ = w.Close()
		m.NonGreenGz = gz.Len()
	}
	return m
}

// footprint measures body (a tile `up` zooms ABOVE the target, or the target
// itself when up==0) restricted to the target tile's footprint — used to
// compare how much road detail each zoom carries over the same ground.
func footprintLenM(anc Tile, target Tile, f fetched) (totalM, nonGreenM float64) {
	if f.Body == nil {
		return 0, 0
	}
	layers, err := DecodeTile(f.Body)
	if err != nil {
		return 0, 0
	}
	up := target.Z - anc.Z
	span := 1 << uint(up)
	for _, L := range layers {
		if L.Name != "jam" {
			continue
		}
		ext := float64(L.Extent)
		w := ext / float64(span)
		minX := float64(target.X-anc.X*span) * w
		minY := float64(target.Y-anc.Y*span) * w
		mpu := anc.metersPerUnit(L.Extent)
		for _, ft := range L.Features {
			st := ft.State()
			for _, ln := range ft.Lines {
				l := lengthUnits(clipRect(ln, minX, minY, minX+w, minY+w)) * mpu
				totalM += l
				if st != 1 {
					nonGreenM += l
				}
			}
		}
	}
	return
}
