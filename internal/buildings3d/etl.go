package buildings3d

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/AlexxIT/go2rtc/internal/traffic"
	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/format"
)

// wardsProvider returns the imported ward/commune outlines (a var so tests can supply polygons).
var wardsProvider = traffic.WardPolygons

// cityArea is the union of the ward outlines: bbox for row-group pruning + exact point test.
type cityArea struct {
	polys []cityPoly
	box   Box
}
type cityPoly struct {
	minX, minY, maxX, maxY float64
	ring                   [][2]float64
}

func newCityArea() (*cityArea, error) {
	ws := wardsProvider()
	ca := &cityArea{}
	first := true
	for _, w := range ws {
		for _, r := range w.Rings {
			if len(r) < 3 {
				continue
			}
			p := cityPoly{minX: math.Inf(1), minY: math.Inf(1), maxX: math.Inf(-1), maxY: math.Inf(-1), ring: r}
			for _, c := range r {
				p.minX, p.maxX = math.Min(p.minX, c[0]), math.Max(p.maxX, c[0])
				p.minY, p.maxY = math.Min(p.minY, c[1]), math.Max(p.maxY, c[1])
			}
			ca.polys = append(ca.polys, p)
			if first {
				ca.box = Box{Name: "TP.HCM", West: p.minX, South: p.minY, East: p.maxX, North: p.maxY}
				first = false
			} else {
				ca.box.West, ca.box.East = math.Min(ca.box.West, p.minX), math.Max(ca.box.East, p.maxX)
				ca.box.South, ca.box.North = math.Min(ca.box.South, p.minY), math.Max(ca.box.North, p.maxY)
			}
		}
	}
	if len(ca.polys) == 0 {
		return nil, errors.New("chưa có ranh phường/xã của TP.HCM — hãy nhập KML ở trang \"Gợi ý tuyến TTI\" trước")
	}
	return ca, nil
}

func (c *cityArea) contains(x, y float64) bool {
	for i := range c.polys {
		p := &c.polys[i]
		if x < p.minX || x > p.maxX || y < p.minY || y > p.maxY {
			continue
		}
		in := false
		r := p.ring
		for a, b := 0, len(r)-1; a < len(r); b, a = a, a+1 {
			if (r[a][1] > y) != (r[b][1] > y) && x < (r[b][0]-r[a][0])*(y-r[a][1])/(r[b][1]-r[a][1])+r[a][0] {
				in = !in
			}
		}
		if in {
			return true
		}
	}
	return false
}

// ── job state ──────────────────────────────────────────────────────────

// JobView is what the admin page polls while a build runs.
type JobView struct {
	Running    bool   `json:"running"`
	Phase      string `json:"phase"`
	RowGroups  int    `json:"rowGroups"` // surviving the bbox pre-filter
	Done       int    `json:"done"`      // row groups processed
	Buildings  int64  `json:"buildings"` // kept so far
	Scanned    int64  `json:"scanned"`   // rows examined
	BytesRead  int64  `json:"bytesRead"`
	StartedAt  string `json:"startedAt,omitempty"`
	FinishedAt string `json:"finishedAt,omitempty"`
	Error      string `json:"error,omitempty"`
	Cancelled  bool   `json:"cancelled,omitempty"`
}

var job struct {
	mu     sync.Mutex
	v      JobView
	cancel context.CancelFunc
}

func jobView() JobView {
	job.mu.Lock()
	defer job.mu.Unlock()
	return job.v
}

func jobUpdate(f func(v *JobView)) {
	job.mu.Lock()
	f(&job.v)
	job.mu.Unlock()
}

// startBuild runs the build in the background; one at a time.
func startBuild() error {
	job.mu.Lock()
	if job.v.Running {
		job.mu.Unlock()
		return errors.New("đang có một tiến trình tạo dữ liệu chạy")
	}
	ctx, cancel := context.WithCancel(context.Background())
	job.cancel = cancel
	job.v = JobView{Running: true, Phase: "đang mở nguồn dữ liệu", StartedAt: time.Now().Format(time.RFC3339)}
	job.mu.Unlock()
	go func() {
		err := build(ctx, getCfg(), dbPath())
		jobUpdate(func(v *JobView) {
			v.Running = false
			v.FinishedAt = time.Now().Format(time.RFC3339)
			switch {
			case errors.Is(err, context.Canceled):
				v.Cancelled, v.Phase = true, "đã huỷ"
			case err != nil:
				v.Error, v.Phase = err.Error(), "lỗi"
			default:
				v.Phase = "hoàn tất"
			}
		})
		st.reload()
	}()
	return nil
}

func cancelBuild() {
	job.mu.Lock()
	defer job.mu.Unlock()
	if job.cancel != nil && job.v.Running {
		job.cancel()
	}
}

// ── sources: local file or HTTP range reader ───────────────────────────

type countingReaderAt struct {
	r  io.ReaderAt
	n  *int64
	mu sync.Mutex
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.r.ReadAt(p, off)
	c.mu.Lock()
	*c.n += int64(n)
	c.mu.Unlock()
	return n, err
}

// httpRangeReader reads a remote file with HTTP Range requests, with a small block cache
// (parquet readers issue many small reads) and retries.
type httpRangeReader struct {
	ctx    context.Context
	url    string
	size   int64
	client *http.Client
	mu     sync.Mutex
	blocks map[int64][]byte
	order  []int64
}

const rangeBlock = 4 << 20

func newHTTPRangeReader(ctx context.Context, rawURL string) (*httpRangeReader, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("địa chỉ nguồn phải là http(s)")
	}
	h := &httpRangeReader{ctx: ctx, url: rawURL, client: &http.Client{Timeout: 2 * time.Minute}, blocks: map[int64][]byte{}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	req.Header.Set("Range", "bytes=0-0")
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("không kết nối được nguồn dữ liệu: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	switch resp.StatusCode {
	case http.StatusPartialContent:
		var a, b, total int64
		if _, err := fmt.Sscanf(resp.Header.Get("Content-Range"), "bytes %d-%d/%d", &a, &b, &total); err != nil || total <= 0 {
			return nil, fmt.Errorf("nguồn không trả Content-Range hợp lệ")
		}
		h.size = total
	case http.StatusOK:
		return nil, fmt.Errorf("nguồn không hỗ trợ tải từng phần (HTTP Range) — hãy tải tệp về máy rồi nhập đường dẫn tệp")
	default:
		return nil, fmt.Errorf("nguồn trả HTTP %d", resp.StatusCode)
	}
	return h, nil
}

func (h *httpRangeReader) fetch(blk int64) ([]byte, error) {
	h.mu.Lock()
	if b, ok := h.blocks[blk]; ok {
		h.mu.Unlock()
		return b, nil
	}
	h.mu.Unlock()
	start := blk * rangeBlock
	end := start + rangeBlock - 1
	if end >= h.size {
		end = h.size - 1
	}
	var last error
	for try := 0; try < 4; try++ {
		if try > 0 {
			select {
			case <-h.ctx.Done():
				return nil, h.ctx.Err()
			case <-time.After(time.Duration(try) * 2 * time.Second):
			}
		}
		req, _ := http.NewRequestWithContext(h.ctx, http.MethodGet, h.url, nil)
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
		resp, err := h.client.Do(req)
		if err != nil {
			last = err
			continue
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusPartialContent || int64(len(b)) != end-start+1 {
			last = fmt.Errorf("đọc khối %d: HTTP %d, %v", blk, resp.StatusCode, err)
			continue
		}
		h.mu.Lock()
		h.blocks[blk] = b
		h.order = append(h.order, blk)
		for len(h.order) > 12 { // ~48 MB of blocks
			delete(h.blocks, h.order[0])
			h.order = h.order[1:]
		}
		h.mu.Unlock()
		return b, nil
	}
	return nil, last
}

func (h *httpRangeReader) ReadAt(p []byte, off int64) (int, error) {
	if off >= h.size {
		return 0, io.EOF
	}
	n := 0
	for n < len(p) && off < h.size {
		blk := off / rangeBlock
		b, err := h.fetch(blk)
		if err != nil {
			return n, err
		}
		c := copy(p[n:], b[off-blk*rangeBlock:])
		n += c
		off += int64(c)
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func openSource(ctx context.Context, c Config) (io.ReaderAt, int64, func(), error) {
	if c.SourceFile != "" {
		f, err := os.Open(c.SourceFile)
		if err != nil {
			return nil, 0, nil, fmt.Errorf("không mở được tệp nguồn: %w", err)
		}
		fi, _ := f.Stat()
		return f, fi.Size(), func() { f.Close() }, nil
	}
	if c.SourceURL == "" {
		return nil, 0, nil, errors.New("chưa cấu hình nguồn dữ liệu")
	}
	h, err := newHTTPRangeReader(ctx, c.SourceURL)
	if err != nil {
		return nil, 0, nil, err
	}
	return h, h.size, func() {}, nil
}

// ── the build ──────────────────────────────────────────────────────────

func f64(b []byte) (float64, bool) {
	switch len(b) {
	case 8:
		return math.Float64frombits(binary.LittleEndian.Uint64(b)), true
	case 4:
		return float64(math.Float32frombits(binary.LittleEndian.Uint32(b))), true
	}
	return 0, false
}

func valueFloat(v parquet.Value) (float64, bool) {
	if v.IsNull() {
		return 0, false
	}
	switch v.Kind() {
	case parquet.Double:
		return v.Double(), true
	case parquet.Float:
		return float64(v.Float()), true
	case parquet.Int32:
		return float64(v.Int32()), true
	case parquet.Int64:
		return float64(v.Int64()), true
	}
	return 0, false
}

// readColumn returns every value of one column chunk, in row order (nulls kept).
func readColumn(cc parquet.ColumnChunk) ([]parquet.Value, error) {
	pages := cc.Pages()
	defer pages.Close()
	var out []parquet.Value
	buf := make([]parquet.Value, 4096)
	for {
		pg, err := pages.ReadPage()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		vr := pg.Values()
		for {
			n, err := vr.ReadValues(buf)
			for _, v := range buf[:n] {
				out = append(out, v.Clone())
			}
			if err != nil {
				if err == io.EOF {
					break
				}
				return nil, err
			}
		}
		parquet.Release(pg)
	}
}

func colIndex(f *parquet.File, path ...string) (int, bool) {
	c, ok := f.Schema().Lookup(path...)
	if !ok {
		return 0, false
	}
	return c.ColumnIndex, true
}

// rowGroupMayHit reports whether a row group's bbox statistics can overlap any of the boxes.
// Missing statistics → true (read it, filter row by row).
func rowGroupMayHit(rg format.RowGroup, cx map[string]int, boxes []Box) bool {
	get := func(name string) (lo, hi float64, ok bool) {
		i, found := cx[name]
		if !found || i >= len(rg.Columns) {
			return 0, 0, false
		}
		s := rg.Columns[i].MetaData.Statistics
		mn, mx := s.MinValue, s.MaxValue
		if len(mn) == 0 {
			mn, mx = s.Min, s.Max
		}
		a, ok1 := f64(mn)
		b, ok2 := f64(mx)
		return a, b, ok1 && ok2
	}
	xminLo, _, ok1 := get("xmin")
	_, xmaxHi, ok2 := get("xmax")
	yminLo, _, ok3 := get("ymin")
	_, ymaxHi, ok4 := get("ymax")
	if !(ok1 && ok2 && ok3 && ok4) {
		return true
	}
	for _, b := range boxes {
		if xminLo <= b.East && xmaxHi >= b.West && yminLo <= b.North && ymaxHi >= b.South {
			return true
		}
	}
	return false
}

func hash63(s string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return int64(h.Sum64() & 0x7fffffffffffffff)
}

func build(ctx context.Context, c Config, out string) (err error) {
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}
	src, size, closeSrc, err := openSource(ctx, c)
	if err != nil {
		return err
	}
	defer closeSrc()
	var bytesRead int64
	cr := &countingReaderAt{r: src, n: &bytesRead}
	pf, err := parquet.OpenFile(cr, size, parquet.SkipBloomFilters(true), parquet.SkipPageIndex(true))
	if err != nil {
		return fmt.Errorf("đọc tệp parquet: %w", err)
	}
	cols := map[string]int{}
	for name, path := range map[string][]string{
		"id": {"id"}, "height": {"height"}, "geometry": {"geometry"},
		"xmin": {"bbox", "xmin"}, "xmax": {"bbox", "xmax"}, "ymin": {"bbox", "ymin"}, "ymax": {"bbox", "ymax"},
	} {
		i, ok := colIndex(pf, path...)
		if !ok {
			return fmt.Errorf("tệp parquet thiếu cột %q (đây có phải tệp GlobalBuildingAtlas LoD1 không?)", name)
		}
		cols[name] = i
	}
	// the area to keep: the configured boxes, or the whole administrative city
	boxes := c.Boxes
	inArea := func(x, y float64) bool {
		for _, b := range boxes {
			if x >= b.West && x <= b.East && y >= b.South && y <= b.North {
				return true
			}
		}
		return false
	}
	if c.WholeCity {
		ca, cerr := newCityArea()
		if cerr != nil {
			return cerr
		}
		boxes, inArea = []Box{ca.box}, ca.contains
	}
	meta := pf.Metadata()
	rgs := pf.RowGroups()
	var todo []int
	for i := range rgs {
		if i < len(meta.RowGroups) && rowGroupMayHit(meta.RowGroups[i], cols, boxes) {
			todo = append(todo, i)
		}
	}
	jobUpdate(func(v *JobView) { v.RowGroups, v.Phase = len(todo), "đang đọc và lọc công trình" })

	tmp := out + ".tmp"
	_ = os.Remove(tmp)
	_ = os.Remove(tmp + "-journal")
	db, err := sql.Open("sqlite", "file:"+toURIPath(tmp)+"?_pragma=journal_mode(OFF)&_pragma=synchronous(OFF)&_pragma=temp_store(MEMORY)&_pragma=cache_size(-200000)")
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	defer func() {
		db.Close()
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()
	if _, err = db.Exec(`
		CREATE TABLE buildings_3d (id INTEGER PRIMARY KEY, height REAL NOT NULL, area_m2 REAL NOT NULL, ring_json TEXT NOT NULL);
		CREATE VIRTUAL TABLE buildings_rtree USING rtree(id, min_lng, max_lng, min_lat, max_lat);
		CREATE TABLE meta (k TEXT PRIMARY KEY, v TEXT NOT NULL);`); err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	insB, _ := tx.Prepare(`INSERT OR IGNORE INTO buildings_3d(id, height, area_m2, ring_json) VALUES (?,?,?,?)`)
	insR, _ := tx.Prepare(`INSERT INTO buildings_rtree(id, min_lng, max_lng, min_lat, max_lat) VALUES (?,?,?,?,?)`)

	var kept, scanned int64
	for step, gi := range todo {
		if ctx.Err() != nil {
			_ = tx.Rollback()
			return ctx.Err()
		}
		chunks := rgs[gi].ColumnChunks()
		read := func(name string) ([]parquet.Value, error) { return readColumn(chunks[cols[name]]) }
		xmin, e1 := read("xmin")
		xmax, e2 := read("xmax")
		ymin, e3 := read("ymin")
		ymax, e4 := read("ymax")
		if err = errors.Join(e1, e2, e3, e4); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("đọc cột bbox: %w", err)
		}
		n := len(xmin)
		sel := make([]int, 0, n/8)
		for i := 0; i < n && i < len(xmax) && i < len(ymin) && i < len(ymax); i++ {
			a, ok1 := valueFloat(xmin[i])
			b, ok2 := valueFloat(xmax[i])
			cc, ok3 := valueFloat(ymin[i])
			d, ok4 := valueFloat(ymax[i])
			if !(ok1 && ok2 && ok3 && ok4) {
				continue
			}
			if inArea((a+b)/2, (cc+d)/2) {
				sel = append(sel, i)
			}
		}
		scanned += int64(n)
		if len(sel) > 0 {
			ids, e1 := read("id")
			hs, e2 := read("height")
			geoms, e3 := read("geometry")
			if err = errors.Join(e1, e2, e3); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("đọc cột dữ liệu: %w", err)
			}
			for _, i := range sel {
				if i >= len(geoms) || i >= len(hs) || geoms[i].IsNull() {
					continue
				}
				h, ok := valueFloat(hs[i])
				if !ok || math.IsNaN(h) || math.IsInf(h, 0) || h < 0.8 {
					continue
				}
				rings, perr := outerRings(geoms[i].ByteArray())
				if perr != nil || len(rings) == 0 {
					continue
				}
				best, bestA := rings[0], ringAreaM2(rings[0])
				for _, r := range rings[1:] {
					if a := ringAreaM2(r); a > bestA {
						best, bestA = r, a
					}
				}
				if bestA < c.MinAreaM2 {
					continue
				}
				flat := simplifyFlat(best, 24)
				if flat == nil {
					continue
				}
				sid := ""
				if i < len(ids) && !ids[i].IsNull() {
					sid = string(ids[i].ByteArray())
				}
				a, _ := valueFloat(xmin[i])
				b, _ := valueFloat(xmax[i])
				cc, _ := valueFloat(ymin[i])
				d, _ := valueFloat(ymax[i])
				if sid == "" {
					sid = strconv.FormatFloat((a+b)/2, 'f', 6, 64) + "_" + strconv.FormatFloat((cc+d)/2, 'f', 6, 64)
				}
				rid := hash63(sid)
				rj, _ := json.Marshal(roundRing(flat))
				res, ierr := insB.Exec(rid, math.Round(math.Max(2.5, math.Min(220, h))*10)/10, math.Round(bestA*10)/10, string(rj))
				if ierr != nil {
					_ = tx.Rollback()
					return ierr
				}
				if ra, _ := res.RowsAffected(); ra == 0 {
					continue // duplicate id
				}
				if _, ierr = insR.Exec(rid, a, b, cc, d); ierr != nil {
					_ = tx.Rollback()
					return ierr
				}
				kept++
			}
		}
		jobUpdate(func(v *JobView) { v.Done, v.Buildings, v.Scanned, v.BytesRead = step+1, kept, scanned, bytesRead })
	}
	if _, err = tx.Exec(`INSERT INTO meta(k,v) VALUES ('builtAt', ?), ('source', ?), ('count', ?)`,
		time.Now().Format(time.RFC3339), sourceLabel(c), strconv.FormatInt(kept, 10)); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if kept == 0 {
		return errors.New("không có công trình nào nằm trong các vùng đã chọn — kiểm tra lại nguồn dữ liệu và vùng")
	}
	jobUpdate(func(v *JobView) { v.Phase, v.BytesRead = "đang tối ưu tệp", bytesRead })
	if _, err = db.Exec(`ANALYZE`); err != nil {
		return err
	}
	db.Close()
	// replace the live file atomically (the reader reopens it via st.reload)
	st.mu.Lock()
	if st.db != nil {
		_ = st.db.Close()
		st.db = nil
	}
	st.mu.Unlock()
	_ = os.Remove(out)
	if err = os.Rename(tmp, out); err != nil {
		return err
	}
	return nil
}

func sourceLabel(c Config) string {
	l := c.SourceURL
	if c.SourceFile != "" {
		l = "file:" + filepath.Base(c.SourceFile)
	}
	if c.WholeCity {
		l += " (địa giới TP.HCM)"
	}
	return l
}

// roundRing keeps the 5-decimal values compact in JSON.
func roundRing(f []float64) []float64 {
	out := make([]float64, len(f))
	for i, v := range f {
		out[i] = math.Round(v*1e5) / 1e5
	}
	return out
}
