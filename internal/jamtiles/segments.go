package jamtiles

import (
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// removeSegmentFiles deletes a segment file and its WAL/SHM leftovers.
func removeSegmentFiles(dir, name string) error {
	if !segNameRe.MatchString(name) {
		return fmt.Errorf("tên tệp không hợp lệ")
	}
	base := filepath.Join(dir, name+".db")
	err := os.Remove(base)
	_ = os.Remove(base + "-wal")
	_ = os.Remove(base + "-shm")
	return err
}

func isActive(name string) bool {
	curMu.Lock()
	defer curMu.Unlock()
	return curSeg != nil && curSeg.name == name
}

// exportCopy writes a consistent single-file copy of a segment (VACUUM INTO,
// safe while the collector is writing) and returns its path.
func exportCopy(dir, name string) (string, error) {
	if !segNameRe.MatchString(name) {
		return "", fmt.Errorf("tên tệp không hợp lệ")
	}
	src := filepath.Join(dir, name+".db")
	if _, err := os.Stat(src); err != nil {
		return "", fmt.Errorf("không có tệp %s", name)
	}
	tmp := filepath.Join(dir, fmt.Sprintf(".export-%d.db", time.Now().UnixNano()))
	db, err := openDB(src, false)
	if err != nil {
		return "", err
	}
	defer db.Close()
	if _, err := db.Exec(`VACUUM INTO ?`, tmp); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return tmp, nil
}

// validateSegmentFile checks that path is a history file this version can read
// and returns its meta name (e.g. "jt-z15-2026-W51").
func validateSegmentFile(path string) (string, error) {
	db, err := openDB(path, false)
	if err != nil {
		return "", err
	}
	defer db.Close()
	var check string
	if err := db.QueryRow(`PRAGMA quick_check`).Scan(&check); err != nil || check != "ok" {
		return "", fmt.Errorf("tệp hỏng (quick_check: %v %s)", err, check)
	}
	meta := map[string]string{}
	rows, err := db.Query(`SELECT k, v FROM meta`)
	if err != nil {
		return "", fmt.Errorf("không phải tệp lịch sử Live Traffic")
	}
	for rows.Next() {
		var k, v string
		if rows.Scan(&k, &v) == nil {
			meta[k] = v
		}
	}
	rows.Close()
	if meta["schema"] != schemaID {
		return "", fmt.Errorf("tệp có schema %q, cần %q", meta["schema"], schemaID)
	}
	if !segNameRe.MatchString(meta["name"]) {
		return "", fmt.Errorf("tên bên trong tệp không hợp lệ")
	}
	for _, tb := range []string{"cycle", "obs", "tstate"} {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, tb).Scan(&n); err != nil || n != 1 {
			return "", fmt.Errorf("thiếu bảng %s", tb)
		}
	}
	return meta["name"], nil
}

// importSegment stores an uploaded (optionally gzipped) history file in dir.
func importSegment(dir string, src io.Reader, replace bool) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".upload-*.db")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	br := newPeekReader(src)
	var rd io.Reader = br
	if br.isGzip() {
		zr, err := gzip.NewReader(br)
		if err != nil {
			tmp.Close()
			return "", fmt.Errorf("gzip lỗi: %w", err)
		}
		rd = zr
	}
	if _, err := io.Copy(tmp, rd); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	name, err := validateSegmentFile(tmpPath)
	if err != nil {
		return "", err
	}
	if isActive(name) {
		return "", fmt.Errorf("%s là tệp đang được ghi — tắt thu thập hoặc đợi sang kỳ mới rồi nạp lại", name)
	}
	target := filepath.Join(dir, name+".db")
	if _, err := os.Stat(target); err == nil {
		if !replace {
			return "", fmt.Errorf("đã có tệp %s (thêm replace=1 để ghi đè)", name)
		}
		if err := removeSegmentFiles(dir, name); err != nil {
			return "", err
		}
	}
	// release the temp file's WAL leftovers before moving
	_ = os.Remove(tmpPath + "-wal")
	_ = os.Remove(tmpPath + "-shm")
	if err := os.Rename(tmpPath, target); err != nil {
		return "", err
	}
	return name, nil
}

type peekReader struct {
	r    io.Reader
	head []byte
	pos  int
}

func newPeekReader(r io.Reader) *peekReader {
	p := &peekReader{r: r, head: make([]byte, 2)}
	n, _ := io.ReadFull(r, p.head)
	p.head = p.head[:n]
	return p
}
func (p *peekReader) isGzip() bool { return len(p.head) == 2 && p.head[0] == 0x1f && p.head[1] == 0x8b }
func (p *peekReader) Read(b []byte) (int, error) {
	if p.pos < len(p.head) {
		n := copy(b, p.head[p.pos:])
		p.pos += n
		return n, nil
	}
	return p.r.Read(b)
}

// ── HTTP ─────────────────────────────────────────────────────────────────

func handleSegments(w http.ResponseWriter, r *http.Request) {
	if !requireAdmin(w, r) {
		return
	}
	dir := dataDir()
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, map[string]any{"dir": dir, "segments": listSegments(dir)})
	case http.MethodDelete:
		name := r.URL.Query().Get("name")
		if !segNameRe.MatchString(name) {
			http.Error(w, "tên tệp không hợp lệ", http.StatusBadRequest)
			return
		}
		if isActive(name) {
			http.Error(w, "đang ghi vào tệp này — tắt thu thập trước", http.StatusConflict)
			return
		}
		if err := removeSegmentFiles(dir, name); err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func handleSegmentDownload(w http.ResponseWriter, r *http.Request) {
	if !requireAdmin(w, r) {
		return
	}
	name := r.URL.Query().Get("name")
	tmp, err := exportCopy(dataDir(), name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	defer os.Remove(tmp)
	f, err := os.Open(tmp)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.db.gz"`, name))
	zw := gzip.NewWriter(w)
	_, _ = io.Copy(zw, f)
	_ = zw.Close()
}

func handleSegmentUpload(w http.ResponseWriter, r *http.Request) {
	if !requireAdmin(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32<<30)
	name, err := importSegment(dataDir(), r.Body, r.URL.Query().Get("replace") == "1")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]string{"name": name})
}
