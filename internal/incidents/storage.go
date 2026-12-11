package incidents

// storage.go — small crash-safe file helpers shared by the SQLite store
// (sqlstore.go), its backups (backup.go) and the legacy-JSON importer
// (legacy_json.go).

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// atomicWriteFile replaces path with data without ever exposing a partial
// file: temp file in the same directory → fsync → rename.
func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return err
	}
	if d, err := os.Open(dir); err == nil { // make the rename itself durable (no-op on Windows)
		_ = d.Sync()
		d.Close()
	}
	return nil
}

func backupDir() string { return filepath.Join(dataDir, backupDirName) }

func readMaybeGzip(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(path, ".gz") {
		zr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		defer zr.Close()
		return io.ReadAll(zr)
	}
	return data, nil
}

func gzipBytes(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// quarantine renames a corrupt file out of the way (kept for forensics /
// manual recovery) so it can neither be loaded again nor silently overwritten.
func quarantine(path string) string {
	dst := fmt.Sprintf("%s.corrupt-%s", path, time.Now().In(vnLocation).Format("20060102-150405"))
	if err := os.Rename(path, dst); err != nil {
		log.Error().Err(err).Str("file", path).Msg("[incidents] cannot quarantine corrupt file")
		return ""
	}
	return dst
}
