package ui

import (
	"os"
	"slices"
	"sync"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
)

// fileExists reports whether path is on disk. A var so tests can fake the
// filesystem.
var fileExists = func(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// existsMemoTTL is how long a favorite's existence check is reused by the
// sidebar recount.
const existsMemoTTL = 10 * time.Second

// existsMemo remembers fileExists results per path for existsMemoTTL. The
// sidebar recounts Favorites on every refresh (about twice a second during a
// scan), and each recount used to Lstat every favorite (U-7); the recount now
// reuses a recent answer, while a path it has not seen (a new favorite) is
// checked at once. The Favorites listing itself still checks every file
// (fresh) and refreshes the memo. The zero value is ready to use.
type existsMemo struct {
	mu  sync.Mutex
	m   map[string]existsStamp
	now func() time.Time // nil = time.Now; a seam for tests
}

type existsStamp struct {
	ok bool
	at time.Time
}

// dropMissing removes the entries whose file no longer exists, in place. The
// Favorites view lists rows straight from the index, which keeps a favorite's
// row after its file is moved or deleted outside the app (or its drive is
// unmounted); showing those would offer files that cannot be opened. With
// fresh every path is re-checked (and the memo updated), otherwise a check
// younger than existsMemoTTL is reused. Stale stamps are pruned once the memo outgrows the
// favorites it is asked about.
func (m *existsMemo) dropMissing(entries []cache.Entry, fresh bool) []cache.Entry {
	now := time.Now
	if m.now != nil {
		now = m.now
	}
	t := now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.m == nil {
		m.m = make(map[string]existsStamp, len(entries))
	}
	out := slices.DeleteFunc(entries, func(e cache.Entry) bool {
		if s, ok := m.m[e.Path]; ok && !fresh && t.Sub(s.at) < existsMemoTTL {
			return !s.ok
		}
		ok := fileExists(e.Path)
		m.m[e.Path] = existsStamp{ok: ok, at: t}
		return !ok
	})
	if len(m.m) > 2*len(entries)+64 {
		for p, s := range m.m {
			if t.Sub(s.at) >= existsMemoTTL {
				delete(m.m, p)
			}
		}
	}
	return out
}
