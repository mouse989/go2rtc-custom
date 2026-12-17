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
	NotModified bool // 304
}

func redact(s, key string) string {
	if key != "" {
		s = strings.ReplaceAll(s, key, "***")
	}
	return s
}

func fetchTile(t Tile) fetched { return fetchTileETag(t, "") }

// fetchTileETag is fetchTile with If-None-Match: a 304 comes back as
// fetched{Status: 304, NotModified: true} with no body.
func fetchTileETag(t Tile, etag string) fetched {
	base, key := creds()
	var f fetched
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/%d/%d/%d?api_key=%s", base, t.Z, t.X, t.Y, key), nil)
	if err != nil {
		f.Err = redact(err.Error(), key)
		return f
	}
	req.Header.Set("Accept-Encoding", "gzip")
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		f.Err = redact(err.Error(), key)
		return f
	}
	defer resp.Body.Close()
	f.Status = resp.StatusCode
	f.NotModified = f.Status == http.StatusNotModified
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

// Extract is what is kept from one decoded tile: per-state lengths (clipped to
// the tile's own box, so neighbouring tiles never double-count), vertex counts,
// and the non-green (state 2/4/5) geometry compactly encoded and gzipped.
type Extract struct {
	Features int
	LenM     [6]float64 // metres per state (index = state 1..5)
	Vertices [6]int
	Blob     []byte // gzip(encodeNonGreen) — nil when the tile has no state-2/4/5 line
	Classes  map[int]bool
	Oneways  map[int]bool
}

// GeomPiece is one decoded non-green polyline (tile units 0..extent).
type GeomPiece struct {
	State int
	Pts   []PtF
}

func extractBody(t Tile, body []byte) (Extract, error) {
	ex := Extract{Classes: map[int]bool{}, Oneways: map[int]bool{}}
	layers, err := DecodeTile(body)
	if err != nil {
		return ex, err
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
			ex.Features++
			st := ft.State()
			if st < 0 || st > 5 {
				st = 0
			}
			if c, ok := ft.Props["class"].(int64); ok {
				ex.Classes[int(c)] = true
			}
			if c, ok := ft.Props["oneway"].(int64); ok {
				ex.Oneways[int(c)] = true
			}
			for _, ln := range ft.Lines {
				for _, piece := range clipPolyline(ln, ext) {
					ex.LenM[st] += lengthUnits([][]PtF{piece}) * mpu
					ex.Vertices[st] += len(piece)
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
		ex.Blob = gz.Bytes()
	}
	return ex, nil
}

// DecodeGeom reverses extractBody's Blob (for the replay/GIS analysis later).
func DecodeGeom(blob []byte) ([]GeomPiece, error) {
	if len(blob) == 0 {
		return nil, nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(blob))
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(zr, 64<<20))
	if err != nil {
		return nil, err
	}
	rd := bytes.NewReader(raw)
	var out []GeomPiece
	for rd.Len() > 0 {
		h, err := binary.ReadVarint(rd)
		if err != nil {
			return out, err
		}
		n := int(h & 0xffffffff)
		pc := GeomPiece{State: int(h >> 32)}
		x, y := int64(0), int64(0)
		for i := 0; i < n; i++ {
			dx, err1 := binary.ReadVarint(rd)
			dy, err2 := binary.ReadVarint(rd)
			if err1 != nil || err2 != nil {
				return out, fmt.Errorf("jamtiles: truncated geometry")
			}
			x, y = x+dx, y+dy
			pc.Pts = append(pc.Pts, PtF{float64(x), float64(y)})
		}
		out = append(out, pc)
	}
	return out, nil
}

// measureBody decodes a tile body and measures it (survey).
func measureBody(t Tile, f fetched) Measure {
	m := Measure{Tile: t, Status: f.Status, WireBytes: f.WireBytes, TileAgeSec: f.TileAgeSec, Err: f.Err,
		Classes: map[int]bool{}, Oneways: map[int]bool{}}
	if f.Body == nil {
		return m
	}
	m.DecodedBytes = len(f.Body)
	ex, err := extractBody(t, f.Body)
	if err != nil {
		m.Err = "decode: " + err.Error()
		return m
	}
	m.Features, m.LenM, m.Vertices, m.Classes, m.Oneways = ex.Features, ex.LenM, ex.Vertices, ex.Classes, ex.Oneways
	m.NonGreenGz = len(ex.Blob)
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
