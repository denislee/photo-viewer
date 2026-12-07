package ui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/dns/photo-viewer/internal/fsutil"
)

// importedZipsPath is the JSON file that remembers the ZIPs an import filed
// in full (OPT-09); indirected so tests can point it at a temp dir. "" turns
// the memory off.
var importedZipsPath = func() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "photo-viewer", "imported-zips.json")
}

// maxImportedZips caps the memory; the oldest records are dropped first.
const maxImportedZips = 2000

// zipRecord identifies one fully imported ZIP version.
type zipRecord struct {
	Size     int64     `json:"size"`
	ModTime  int64     `json:"mtime_ns"`
	Imported time.Time `json:"imported"`
}

// importedZips maps a ZIP's absolute path to the version that was imported.
// A ZIP that changed since (size or mtime) is imported again.
type importedZips map[string]zipRecord

// loadImportedZips reads the memory; a missing or unreadable file is empty.
func loadImportedZips() importedZips {
	m := importedZips{}
	p := importedZipsPath()
	if p == "" {
		return m
	}
	if b, err := os.ReadFile(p); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	return m
}

// saveImportedZips writes the memory atomically, best effort.
func saveImportedZips(m importedZips) {
	p := importedZipsPath()
	if p == "" {
		return
	}
	if len(m) > maxImportedZips {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		slices.SortFunc(keys, func(a, b string) int { return m[a].Imported.Compare(m[b].Imported) })
		for _, k := range keys[:len(m)-maxImportedZips] {
			delete(m, k)
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return
	}
	_ = fsutil.WriteFileAtomic(p, b, 0o644)
}

// zipKey returns z's absolute path and its current record, ok=false when it
// cannot be stat'ed.
func zipKey(z string) (string, zipRecord, bool) {
	abs, err := filepath.Abs(z)
	if err != nil {
		return "", zipRecord{}, false
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return "", zipRecord{}, false
	}
	return abs, zipRecord{Size: fi.Size(), ModTime: fi.ModTime().UnixNano()}, true
}

// lookup reports when z was imported, if this exact version was.
func (m importedZips) lookup(z string) (time.Time, bool) {
	abs, cur, ok := zipKey(z)
	if !ok {
		return time.Time{}, false
	}
	rec, ok := m[abs]
	if !ok || rec.Size != cur.Size || rec.ModTime != cur.ModTime {
		return time.Time{}, false
	}
	return rec.Imported, true
}

// add remembers z's current version as imported now. It reports whether the
// memory changed (false when z is gone, e.g. deleted after import).
func (m importedZips) add(z string) bool {
	abs, cur, ok := zipKey(z)
	if !ok {
		return false
	}
	cur.Imported = time.Now()
	m[abs] = cur
	return true
}
