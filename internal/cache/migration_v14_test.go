package cache

import (
	"database/sql"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// rawUserVersion reads user_version through a fresh handle, without Load.
func rawUserVersion(t *testing.T, dbPath string) int {
	t.Helper()
	registerDriver()
	db, err := sqlOpen(pvDriverName, pvDSN(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v int
	if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func mediaDateOf(t *testing.T, idx *Index, path string) sql.NullInt64 {
	t.Helper()
	var v sql.NullInt64
	if err := idx.db.QueryRow("SELECT media_date FROM entries WHERE path = ?", path).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// seedVersion builds a database stamped with version from, one row with a cached
// media_date, plus the extra statements (e.g. a trigger forcing a failure).
func seedVersion(t *testing.T, from int, extra ...string) (dbPath, path string) {
	t.Helper()
	dbPath = filepath.Join(t.TempDir(), "index.db")
	idx, err := Load(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	path = seed(t, idx, "/lib", 1)[0].Path
	if err := idx.SetProbedMediaDate(path, time.Date(2024, 3, 4, 23, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	for _, q := range append([]string{"PRAGMA user_version = " + strconv.Itoa(from)}, extra...) {
		if _, err := idx.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := idx.Close(); err != nil {
		t.Fatal(err)
	}
	return dbPath, path
}

// TestMigrationV14ClearsMediaDates: the capture-date rules changed (SM-2,
// SM-3, SM-4, IM-3), so a v13 database's cached media_date values must be
// re-probed.
func TestMigrationV14ClearsMediaDates(t *testing.T) {
	dbPath, path := seedVersion(t, 13)
	idx, err := Load(dbPath)
	if err != nil {
		t.Fatalf("v13 -> v14 upgrade: %v", err)
	}
	defer idx.Close()
	if v := mediaDateOf(t, idx, path); v.Valid {
		t.Errorf("media_date = %d after the v14 upgrade, want NULL", v.Int64)
	}
	if uv := userVersion(t, idx); uv != 14 {
		t.Errorf("user_version = %d, want 14", uv)
	}
}

// TestMigrationFailureKeepsVersion is CI-3: a migration statement that fails
// (SQLITE_BUSY, an I/O error; here a trigger) must fail Load and leave
// user_version where it was, so the next open retries it instead of skipping
// it for good.
func TestMigrationFailureKeepsVersion(t *testing.T) {
	for _, from := range []int{9, 13} {
		dbPath, path := seedVersion(t, from,
			`CREATE TRIGGER boom BEFORE UPDATE OF media_date ON entries
			 WHEN NEW.media_date IS NULL BEGIN SELECT RAISE(ABORT, 'boom'); END`)
		if idx, err := Load(dbPath); err == nil {
			idx.Close()
			t.Fatalf("from v%d: Load succeeded although the media_date migration failed", from)
		}
		if uv := rawUserVersion(t, dbPath); uv != from {
			t.Fatalf("from v%d: user_version = %d after a failed migration, want %d", from, uv, from)
		}
		// Once the failure is gone the migration runs.
		registerDriver()
		db, err := sqlOpen(pvDriverName, pvDSN(dbPath))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("DROP TRIGGER boom"); err != nil {
			t.Fatal(err)
		}
		db.Close()
		idx, err := Load(dbPath)
		if err != nil {
			t.Fatalf("from v%d: retry: %v", from, err)
		}
		if v := mediaDateOf(t, idx, path); v.Valid {
			t.Errorf("from v%d: media_date still cached after the retried migration", from)
		}
		if uv := userVersion(t, idx); uv != schemaVersion {
			t.Errorf("from v%d: user_version = %d, want %d", from, uv, schemaVersion)
		}
		idx.Close()
	}
}
