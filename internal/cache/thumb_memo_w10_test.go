package cache

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/tools"
)

// TestFailMemoKeepsShortError pins ML-52: memoizing a failure whose error
// carries 64 KB of tool stderr keeps at most failMemoErrMax bytes of text and
// none of the original error value.
func TestFailMemoKeepsShortError(t *testing.T) {
	store, err := NewThumbStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := failMemoEntry(t, filepath.Join(t.TempDir(), "v.mkv"), []byte("x"))
	big := &tools.Error{
		Name:   "ffmpeg",
		Stderr: strings.Repeat("e", 64<<10) + "\nsecond line",
		Err:    errors.New("exit status 1"),
	}
	store.memoFail(e, big)

	store.flightMu.Lock()
	m, ok := store.failed[e.ThumbID]
	store.flightMu.Unlock()
	if !ok {
		t.Fatal("failure not memoized")
	}
	if n := len(m.err.Error()); n > 256 {
		t.Errorf("memoized error text is %d bytes, want <= 256", n)
	}
	var te *tools.Error
	if errors.As(m.err, &te) {
		t.Errorf("memo retains the *tools.Error and its %d bytes of stderr", len(te.Stderr))
	}
	if !strings.HasPrefix(m.err.Error(), "ffmpeg: eee") {
		t.Errorf("memoized error = %.40q…, want the first line of the original", m.err.Error())
	}
}

// TestFailMemoDropsExpiredOnInsert pins the other half of ML-52: entries past
// their TTL are pruned when a new failure is recorded, instead of waiting for
// the map to reach failMemoCap.
func TestFailMemoDropsExpiredOnInsert(t *testing.T) {
	store, err := NewThumbStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Second)
	store.flightMu.Lock()
	for _, id := range []string{"expired1", "expired2"} {
		store.failed[id] = failMemo{until: past, err: errors.New("old")}
	}
	store.failed["live"] = failMemo{until: time.Now().Add(time.Hour), err: errors.New("live")}
	store.flightMu.Unlock()

	e := failMemoEntry(t, filepath.Join(t.TempDir(), "b.jpg"), []byte("x"))
	store.memoFail(e, errors.New("broken"))

	store.flightMu.Lock()
	defer store.flightMu.Unlock()
	for _, id := range []string{"expired1", "expired2"} {
		if _, ok := store.failed[id]; ok {
			t.Errorf("expired memo %q survived an insert", id)
		}
	}
	if _, ok := store.failed["live"]; !ok {
		t.Error("an unexpired memo was dropped")
	}
	if len(store.failed) != 2 {
		t.Errorf("memo has %d entries, want 2 (live + new)", len(store.failed))
	}
}
