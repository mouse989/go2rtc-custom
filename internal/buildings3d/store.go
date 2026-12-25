package buildings3d

import (
	"bytes"
	"compress/gzip"
	"container/list"
	"database/sql"
	"fmt"
	"math"
	"os"
	"strconv"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const (
	maxTileBuildings = 12000
	cacheBytesMax    = 96 << 20
)

// Info describes the installed dataset.
type Info struct {
	Available bool        `json:"available"`
	Count     int64       `json:"count"`
	SizeBytes int64       `json:"sizeBytes"`
	BuiltAt   string      `json:"builtAt,omitempty"`
	Source    string      `json:"source,omitempty"`
	Version   string      `json:"version"` // changes whenever the file is replaced (cache key for the client)
	Bounds    *[4]float64 `json:"bounds,omitempty"`
}

var st = &store{}

type store struct {
	mu    sync.RWMutex
	db    *sql.DB
	info  Info
	cache *tileCache
}

// reload (re)opens the database file; called at start and after a build / delete.
func (s *store) reload() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil {
		_ = s.db.Close()
		s.db = nil
	}
	s.info = Info{}
	s.cache = newTileCache(cacheBytesMax)
	fi, err := os.Stat(dbPath())
	if err != nil {
		return
	}
	db, err := sql.Open("sqlite", "file:"+toURIPath(dbPath())+"?mode=ro&_pragma=query_only(1)&_pragma=mmap_size(536870912)&_pragma=cache_size(-64000)")
	if err != nil {
		return
	}
	db.SetMaxOpenConns(4)
	info := Info{SizeBytes: fi.Size(), Version: strconv.FormatInt(fi.ModTime().Unix(), 36)}
	if err := db.QueryRow(`SELECT count(*) FROM buildings_3d`).Scan(&info.Count); err != nil || info.Count == 0 {
		_ = db.Close()
		return
	}
	_ = db.QueryRow(`SELECT v FROM meta WHERE k='builtAt'`).Scan(&info.BuiltAt)
	_ = db.QueryRow(`SELECT v FROM meta WHERE k='source'`).Scan(&info.Source)
	var b [4]float64
	if db.QueryRow(`SELECT min(min_lng), min(min_lat), max(max_lng), max(max_lat) FROM buildings_rtree`).Scan(&b[0], &b[1], &b[2], &b[3]) == nil {
		info.Bounds = &b
	}
	info.Available = true
	s.db, s.info = db, info
}

func (s *store) status() Info {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.info
}

// tileBounds returns [west, south, east, north] of a web-mercator tile.
func tileBounds(z, x, y int) (w, so, e, n float64) {
	nn := math.Pow(2, float64(z))
	lat := func(yy float64) float64 { return math.Atan(math.Sinh(math.Pi*(1-2*yy/nn))) * 180 / math.Pi }
	return float64(x)/nn*360 - 180, lat(float64(y + 1)), float64(x+1)/nn*360 - 180, lat(float64(y))
}

// tile returns the JSON body (and its gzip) of one tile:
//
//	{"n":N,"truncated":false,"b":[[id,height,[lng0,lat0,lng1,lat1,…]],…]}
//
// Buildings crossing a tile border appear in every tile they touch (same id) — the client dedupes.
func (s *store) tile(z, x, y int, minArea float64) (plain, gz []byte, err error) {
	s.mu.RLock()
	db, cache, ver := s.db, s.cache, s.info.Version
	s.mu.RUnlock()
	if db == nil {
		return nil, nil, fmt.Errorf("chưa có dữ liệu nhà 3D")
	}
	key := fmt.Sprintf("%s/%d/%d/%d/%.0f", ver, z, x, y, minArea)
	if p, g, ok := cache.get(key); ok {
		return p, g, nil
	}
	w, so, e, n := tileBounds(z, x, y)
	rows, err := db.Query(`SELECT b.id, b.height, b.ring_json FROM buildings_rtree r JOIN buildings_3d b ON b.id = r.id
		WHERE r.min_lng <= ? AND r.max_lng >= ? AND r.min_lat <= ? AND r.max_lat >= ? AND b.area_m2 >= ?
		ORDER BY b.area_m2 DESC LIMIT ?`, e, w, n, so, minArea, maxTileBuildings+1)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var buf bytes.Buffer
	buf.WriteString(`{"b":[`)
	cnt := 0
	truncated := false
	for rows.Next() {
		var id int64
		var h float64
		var ring string
		if err := rows.Scan(&id, &h, &ring); err != nil {
			return nil, nil, err
		}
		if cnt == maxTileBuildings {
			truncated = true
			break
		}
		if cnt > 0 {
			buf.WriteByte(',')
		}
		fmt.Fprintf(&buf, "[%d,%s,%s]", id, strconv.FormatFloat(h, 'f', 1, 64), ring)
		cnt++
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	fmt.Fprintf(&buf, `],"n":%d,"truncated":%t}`, cnt, truncated)
	plain = buf.Bytes()
	var zb bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&zb, gzip.BestSpeed)
	_, _ = zw.Write(plain)
	_ = zw.Close()
	gz = zb.Bytes()
	cache.put(key, plain, gz)
	return plain, gz, nil
}

func toURIPath(p string) string {
	// SQLite URI: forward slashes; a Windows drive letter needs a leading slash.
	out := make([]byte, 0, len(p)+1)
	for i := 0; i < len(p); i++ {
		if p[i] == '\\' {
			out = append(out, '/')
		} else {
			out = append(out, p[i])
		}
	}
	if len(out) > 1 && out[1] == ':' {
		out = append([]byte{'/'}, out...)
	}
	return string(out)
}

// ── tile cache (bounded by bytes) ──────────────────────────────────────

type cacheEnt struct {
	key       string
	plain, gz []byte
	at        time.Time
}

type tileCache struct {
	mu   sync.Mutex
	max  int
	size int
	ll   *list.List
	m    map[string]*list.Element
}

func newTileCache(max int) *tileCache {
	return &tileCache{max: max, ll: list.New(), m: map[string]*list.Element{}}
}

func (c *tileCache) get(k string) ([]byte, []byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.m[k]; ok {
		c.ll.MoveToFront(e)
		ce := e.Value.(*cacheEnt)
		return ce.plain, ce.gz, true
	}
	return nil, nil, false
}

func (c *tileCache) put(k string, plain, gz []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.m[k]; ok {
		return
	}
	c.m[k] = c.ll.PushFront(&cacheEnt{k, plain, gz, time.Now()})
	c.size += len(plain) + len(gz)
	for c.size > c.max && c.ll.Len() > 1 {
		e := c.ll.Back()
		ce := e.Value.(*cacheEnt)
		c.size -= len(ce.plain) + len(ce.gz)
		delete(c.m, ce.key)
		c.ll.Remove(e)
	}
}
