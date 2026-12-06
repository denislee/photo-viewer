package cache

import (
	"path/filepath"
	"testing"
	"time"
)

// TestMigrationV10DropsCachedMediaDate is the IMP-01/IMP-04 migration guard: a
// v9 database carries media_date values cached under the old UTC/QuickTime
// parsing, so reopening it as v10 must NULL every cached value (Organize
// re-probes them) while the negative control proves the migration is one-shot —
// a value cached after the upgrade survives the next reopen.
func TestMigrationV10DropsCachedMediaDate(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "index.db")

	idx, err := Load(dbPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	entries := seed(t, idx, "/lib", 3)
	path := entries[0].Path

	stale := time.Date(2024, 3, 5, 15, 0, 0, 0, time.UTC)
	if err := idx.SetProbedMediaDate(path, stale); err != nil {
		t.Fatalf("SetProbedMediaDate: %v", err)
	}
	if _, ok, err := idx.ProbedMediaDate(path); err != nil || !ok {
		t.Fatalf("seed media_date: ok=%v err=%v, want ok=true", ok, err)
	}

	// Rewind to a genuine v9 database still holding the stale cache.
	if _, err := idx.db.Exec("PRAGMA user_version = 9"); err != nil {
		t.Fatalf("stamp user_version = 9: %v", err)
	}
	if err := idx.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	idx2, err := Load(dbPath)
	if err != nil {
		t.Fatalf("v9 -> v10 upgrade: %v", err)
	}
	if uv := userVersion(t, idx2); uv != schemaVersion {
		t.Errorf("user_version = %d after upgrade, want %d", uv, schemaVersion)
	}
	if _, ok, err := idx2.ProbedMediaDate(path); err != nil || ok {
		t.Fatalf("cached media_date after v10: ok=%v err=%v, want ok=false err=nil", ok, err)
	}

	// Negative control: caching a value after the upgrade is not re-dropped.
	fresh := time.Date(2023, 7, 8, 23, 30, 0, 0, time.Local)
	if err := idx2.SetProbedMediaDate(path, fresh); err != nil {
		t.Fatalf("SetProbedMediaDate after upgrade: %v", err)
	}
	if err := idx2.Close(); err != nil {
		t.Fatalf("close after upgrade: %v", err)
	}

	idx3, err := Load(dbPath)
	if err != nil {
		t.Fatalf("reopen v10: %v", err)
	}
	defer idx3.Close()
	got, ok, err := idx3.ProbedMediaDate(path)
	if err != nil || !ok {
		t.Fatalf("fresh media_date after reopen: ok=%v err=%v, want ok=true err=nil", ok, err)
	}
	if !got.Equal(fresh) || got.Unix() != fresh.Unix() {
		t.Errorf("fresh media_date = %v, want %v (to the second)", got, fresh)
	}
	if got.Location() != time.Local {
		t.Errorf("fresh media_date location = %v, want time.Local", got.Location())
	}
}
