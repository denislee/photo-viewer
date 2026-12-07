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

// zipRecord identifies one ZIP version whose media were all imported into
// one Outbox.
type zipRecord struct {
	Size     int64     `json:"size"`
	ModTime  int64     `json:"mtime_ns"`
	Imported time.Time `json:"imported"`
	// NonMedia: the ZIP also holds entries import never extracts (a
	// Takeout archive's .json sidecars), so Delete source never removes it
	// and a Delete-source run may skip it too (IMP-24).
	NonMedia bool `json:"non_media,omitempty"`
}

// importedZips maps an Outbox + ZIP pair (zipMemoKey) to the ZIP version
// imported into that Outbox. A ZIP that changed since (size or mtime), or
// that is imported into another Outbox, is imported again (IMP-25). Records
// written before IMP-25 are keyed by the ZIP alone and never match.
type importedZips map[string]zipRecord

// zipMemoKey keys a record by the absolute Outbox and ZIP paths.
func zipMemoKey(outbox, zipAbs string) string {
	if abs, err := filepath.Abs(outbox); err == nil {
		outbox = abs
	}
	return outbox + "\x00" + zipAbs
}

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

// lookup returns the record of z's current version imported into outbox.
func (m importedZips) lookup(z, outbox string) (zipRecord, bool) {
	abs, cur, ok := zipKey(z)
	if !ok {
		return zipRecord{}, false
	}
	rec, ok := m[zipMemoKey(outbox, abs)]
	if !ok || rec.Size != cur.Size || rec.ModTime != cur.ModTime {
		return zipRecord{}, false
	}
	return rec, true
}

// add remembers z's current version as imported into outbox now. nonMedia
// records that the ZIP also holds entries import never extracts. It reports
// whether the memory changed (false when z is gone, e.g. deleted after
// import).
func (m importedZips) add(z, outbox string, nonMedia bool) bool {
	abs, cur, ok := zipKey(z)
	if !ok {
		return false
	}
	cur.Imported = time.Now()
	cur.NonMedia = nonMedia
	m[zipMemoKey(outbox, abs)] = cur
	return true
}
