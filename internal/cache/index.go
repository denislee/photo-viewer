package cache

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dns/photo-viewer/internal/scan"
	sqlite3 "github.com/mattn/go-sqlite3"
)

// pvDriverName is the name under which we register a customised sqlite3 driver.
// It differs from the stock "sqlite3" driver only by a ConnectHook (see
// registerDriver) that applies the PRAGMAs the DSN can't carry to *every*
// pooled connection.
const pvDriverName = "sqlite3_pv"

// registerDriverOnce guards the one-time sql.Register below. Load runs on every
// "Rebuild index" and repeatedly across the test suite; sql.Register panics on
// a duplicate driver name, so registration must happen exactly once per process.
var registerDriverOnce sync.Once

// registerDriver installs pvDriverName: the stock go-sqlite3 driver plus a
// ConnectHook that runs the PRAGMAs the DSN param set doesn't cover
// (mmap_size, temp_store) on EVERY connection database/sql opens.
//
// Why a hook rather than a single db.Exec: database/sql pools several
// connections and opens them lazily. The scan writer, the UI, the webserver
// and the face pipeline all read/write concurrently, so several connections
// exist at once. The pre-I-08 code ran the PRAGMAs via one db.Exec, which only
// configured whichever single connection happened to serve that call; every
// other pooled connection fell back to SQLite's defaults — temp_store=DEFAULT
// in particular, which spills temp b-trees (the dir/year sorts) to disk. A
// ConnectHook fires on connection creation, so the settings stick pool-wide.
// (journal_mode/synchronous/cache_size/busy_timeout are carried by the DSN,
// which go-sqlite3 also applies per-connection.)
func registerDriver() {
	registerDriverOnce.Do(func() {
		sql.Register(pvDriverName, &sqlite3.SQLiteDriver{
			ConnectHook: func(conn *sqlite3.SQLiteConn) error {
				// Run one PRAGMA per Exec so a parse hiccup on either can't
				// mask the other.
				for _, pragma := range []string{
					"PRAGMA mmap_size = 268435456", // 256 MiB memory-mapped I/O
					"PRAGMA temp_store = MEMORY",   // keep temp b-trees off disk
				} {
					if _, err := conn.Exec(pragma, nil); err != nil {
						return err
					}
				}
				return nil
			},
		})
	})
}

// pvDSN builds the connection string for dbPath. The per-connection PRAGMAs
// go-sqlite3 understands as DSN params (journal_mode/synchronous/cache_size/
// busy_timeout) are set here so they apply to every pooled connection, not just
// the first — the values match the historical single-connection PRAGMA block.
// mmap_size and temp_store are not DSN-expressible, so registerDriver's hook
// carries those. go-sqlite3 splits the path from the query on the first '?'.
func pvDSN(dbPath string) string {
	return dbPath + "?_journal_mode=WAL&_synchronous=NORMAL&_cache_size=-64000&_busy_timeout=5000"
}

// Entry is one media file recorded in the index.
type Entry struct {
	Path    string         `json:"path"`
	Type    scan.MediaType `json:"type"`
	Size    int64          `json:"size"`
	ModTime time.Time      `json:"mtime"`
	ThumbID string         `json:"thumb_id"`
	// DurationMs is the playback length of a video in milliseconds. 0 for
	// non-videos and for videos whose duration is unknown; -1
	// (scan.DurationProbeFailed) when a probe of this file version failed
	// (treated as unknown by display code).
	DurationMs int64 `json:"duration_ms"`
	Favorite   bool  `json:"favorite"`
}

// entryCols is the ordered column list backing the standard Entry read — every
// Entry read except FindDuplicates, which hand-scans the narrower
// path/type/size/mtime/thumb_id/content_hash projection it needs. It must stay
// in lockstep with entryDecoder.dest (and decode's conversions) in paginate.go.
// entrySelect is the bare "SELECT <cols> FROM entries" prefix that every entry
// query builds on by appending its own WHERE/ORDER/LIMIT tail.
const (
	entryCols   = "path, type, size, mtime, thumb_id, favorite, duration_ms"
	entrySelect = "SELECT " + entryCols + " FROM entries"
)

// Index is the SQLite database representation of the media cache.
type Index struct {
	db *sql.DB
	// path is the database file Load opened; Vacuum opens its own one-off
	// handle on it (ML-38).
	path string

	// generation is bumped by Clear so that caches keyed on the index contents
	// (e.g. the webserver's ttlCache users) can detect a rebuild and
	// drop stale entries immediately rather than waiting for their TTL.
	generation atomic.Uint64

	// Long-lived prepared statements. SQLite reprepares are not free in
	// Go's database/sql layer — caching the statements for the lifetime of
	// the *Index keeps hot writers (scan reconcile, face writes) from
	// burning a Prepare per call.
	stmtMu             sync.Mutex
	reconcileStmt      *sql.Stmt
	faceDelStmt        *sql.Stmt
	faceInsStmt        *sql.Stmt
	faceUpdClusterStmt *sql.Stmt
	faceNewClusterStmt *sql.Stmt
	faceSetClusterStmt *sql.Stmt
}

// Generation returns a monotonically increasing counter that is bumped by
// Clear. External caches may compare the generation before and after their TTL
// window to detect a rebuild and discard stale entries immediately.
func (i *Index) Generation() uint64 {
	return i.generation.Load()
}

// addColumn runs an "ALTER TABLE ... ADD COLUMN ..." migration idempotently.
// SQLite has no "ADD COLUMN IF NOT EXISTS", so re-opening a database that was
// already migrated raises a "duplicate column name" error — that one case is
// the benign "already migrated" path and is swallowed. Any OTHER error (I/O
// failure, malformed database) is genuine and returned: ignoring it would leave
// the column missing, so every subsequent multi-column SELECT errors and the
// scan helpers return empty, surfacing as a mysteriously-empty library with no
// trail (C-08).
func addColumn(db *sql.DB, alterSQL string) error {
	if _, err := db.Exec(alterSQL); err != nil && !strings.Contains(err.Error(), "duplicate column name") {
		return err
	}
	return nil
}

// Load opens the SQLite database index.
// schemaVersion is the PRAGMA user_version Load brings a database to; see the
// per-version notes in Load.
const schemaVersion = 14

// sqlOpen is sql.Open; a package var so a test can capture the *sql.DB Load
// opens and check that an early error closes it (ML-20).
var sqlOpen = sql.Open

// Pool limits (ML-07). Every connection carries its own page cache of up to
// 64 MB (_cache_size=-64000), so the pool size bounds that C heap:
//   - maxOpenConns caps how many connections can exist at once. SQLite (WAL)
//     runs one writer at a time anyway and the app's concurrent readers (UI,
//     webserver, scan, warm-up, up to 4 face workers) fit well inside it;
//     database/sql queues a caller past the cap until a connection frees up.
//     No code path holds a connection (a *sql.Rows or *sql.Tx) while it
//     waits for a second one, so the cap cannot deadlock; it is kept well
//     above 2 anyway.
//   - connMaxIdleTime closes a connection that sat idle that long, handing
//     its page cache back, so a burst (a rebuild plus a face pass) no longer
//     pins up to maxOpenConns × 64 MB for the rest of the session. The idle
//     pool still keeps connections warm between the bursts of one activity.
//   - connMaxLifetime recycles a connection however busy it is (ML-38):
//     database/sql hands out the most recently returned connection first, so
//     the busiest one never idles long enough for connMaxIdleTime and would
//     otherwise keep whatever heap SQLite grew on it for the whole session.
//
// Package vars so a test can shrink them.
var (
	maxOpenConns    = min(max(runtime.NumCPU(), 4), 12)
	connMaxIdleTime = 3 * time.Minute
	connMaxLifetime = 15 * time.Minute
)

func Load(dbPath string) (idx *Index, err error) {
	// Open through pvDriverName so the mmap_size/temp_store PRAGMAs (carried by
	// its ConnectHook) and the DSN PRAGMAs apply to every pooled connection —
	// see registerDriver/pvDSN. The former single-connection PRAGMA block only
	// configured one of the pool's connections.
	registerDriver()
	db, err := sqlOpen(pvDriverName, pvDSN(dbPath))
	if err != nil {
		return nil, err
	}
	// Every error return below must release the pool (ML-20): err is the named
	// result, so this one deferred close covers every early return.
	defer func() {
		if err != nil {
			_ = db.Close()
		}
	}()
	// database/sql keeps only 2 idle connections by default, so a burst of
	// concurrent readers (webserver thumbnails + UI + scan + faces) closes the
	// extras and reopens them later, each reopen paying the open, a schema
	// parse, the PRAGMAs, a cold 64 MB page cache and re-prepared statements
	// (C4-04). The idle ones now expire after connMaxIdleTime, and the pool
	// is capped at maxOpenConns (ML-07).
	db.SetMaxOpenConns(maxOpenConns)
	db.SetMaxIdleConns(maxOpenConns)
	db.SetConnMaxIdleTime(connMaxIdleTime)
	db.SetConnMaxLifetime(connMaxLifetime)

	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS entries (
			path TEXT PRIMARY KEY,
			type INTEGER,
			size INTEGER,
			mtime INTEGER,
			thumb_id TEXT,
			content_hash TEXT
		);
		CREATE INDEX IF NOT EXISTS idx_entries_size ON entries(size);
	`)
	if err != nil {
		return nil, err
	}
	// Migrate older databases that pre-date the content_hash column. addColumn
	// tolerates the benign "already migrated" case but propagates real failures.
	if err := addColumn(db, "ALTER TABLE entries ADD COLUMN content_hash TEXT"); err != nil {
		return nil, err
	}
	if _, err := db.Exec("CREATE INDEX IF NOT EXISTS idx_entries_hash ON entries(content_hash)"); err != nil {
		return nil, err
	}
	if err := addColumn(db, "ALTER TABLE entries ADD COLUMN favorite INTEGER NOT NULL DEFAULT 0"); err != nil {
		return nil, err
	}
	// idx_entries_favorite_path (v6) is composite (favorite, path): the leading
	// column serves `WHERE favorite = 1` and the trailing path lets the
	// favorites page and viewer prev/next neighbor probes stream in path order
	// straight off the b-tree. The old single-column idx_entries_favorite
	// served the filter but left `ORDER BY path` to a temp b-tree that
	// materialized and sorted every favorite to return one page/one neighbor;
	// it's dropped in the v6 migration block below.
	if _, err := db.Exec("CREATE INDEX IF NOT EXISTS idx_entries_favorite_path ON entries(favorite, path)"); err != nil {
		return nil, err
	}
	if err := addColumn(db, "ALTER TABLE entries ADD COLUMN quick_hash TEXT"); err != nil {
		return nil, err
	}
	if err := addColumn(db, "ALTER TABLE entries ADD COLUMN year INTEGER"); err != nil {
		return nil, err
	}
	if err := addColumn(db, "ALTER TABLE entries ADD COLUMN duration_ms INTEGER NOT NULL DEFAULT 0"); err != nil {
		return nil, err
	}
	// media_date (v7) caches the probed metadata creation date (unix seconds) so
	// the Organize scan stops re-forking exiftool for every video on every modal
	// open (U-14). Nullable with no default: NULL means "not yet probed" — the
	// correct state for every legacy row and every fresh insert, so no backfill is
	// needed. ReconcileBatch NULLs it whenever a file's size/mtime changes (see
	// reconcileInsertSQL), keying the cached value to the current bytes so an
	// edited file re-probes automatically.
	if err := addColumn(db, "ALTER TABLE entries ADD COLUMN media_date INTEGER"); err != nil {
		return nil, err
	}
	// face_thumb_mtime (v8, F5-01) records the thumbnail mtime the face
	// pipeline last ran detection against, including runs that found no faces.
	// Freshness used to be derived from face rows alone, so every face-free
	// photo (most of a library) was re-detected on every detection pass. NULL means
	// "never scanned for faces". Living on the entries row, it follows MovePath
	// and is dropped by RemoveEntry/Clear with the row itself.
	if err := addColumn(db, "ALTER TABLE entries ADD COLUMN face_thumb_mtime INTEGER"); err != nil {
		return nil, err
	}
	// camera (v13) caches the probed camera model (EXIF/QuickTime Model) for
	// the sidebar's Cameras group. Like media_date it is NULL until the idle
	// backfill probes the row ("" = the file names no model) and ReconcileBatch
	// NULLs it when the file's size or mtime changes. idx_entries_camera
	// (camera, type) makes CameraCounts' GROUP BY covering, media filter
	// included; a camera's grid sorts its own rows.
	if err := addColumn(db, "ALTER TABLE entries ADD COLUMN camera TEXT"); err != nil {
		return nil, err
	}
	if _, err := db.Exec("CREATE INDEX IF NOT EXISTS idx_entries_camera ON entries(camera, type)"); err != nil {
		return nil, err
	}

	// idx_entries_thumb backs GetEntryByThumbID, which fronts every /thumb/,
	// /media/, /view/, /hls/ and /api/* request. Without it that lookup was a
	// full table SCAN per HTTP request (≈200 scans of a 100k-row table per
	// gallery page); with it EXPLAIN reports
	// "SEARCH entries USING INDEX idx_entries_thumb (thumb_id=?)".
	//
	// Non-UNIQUE on purpose. thumb_id is sha1(path) and path is the PRIMARY
	// KEY, so values are unique in practice — but a UNIQUE index would abort
	// Load if any legacy database ever held a duplicate, and this index backs
	// every request, so a failed open would take the whole app down. A plain
	// index yields the identical SEARCH plan (verified via EXPLAIN QUERY PLAN),
	// so we trade the unenforced constraint for a guaranteed-safe migration.
	if _, err := db.Exec("CREATE INDEX IF NOT EXISTS idx_entries_thumb ON entries(thumb_id)"); err != nil {
		return nil, err
	}
	// idx_entries_yearexpr is an EXPRESSION index whose leading expression is
	// textually identical to yearExpr. SQLite only uses an expression index when
	// the query expression is structurally equal to the index's, so this MUST
	// stay in sync with the yearExpr constant. It lets Years()'s GROUP BY/ORDER
	// BY stream off the ordered index instead of "SCAN entries + USE TEMP B-TREE
	// FOR GROUP BY". The trailing path column (v6) additionally makes the year
	// gallery page and viewer prev/next probes covering — `WHERE <expr> = ?
	// ORDER BY path` streams off the b-tree instead of sorting the whole year via
	// a temp b-tree. The plain column index idx_entries_year could never serve
	// yearExpr (the COALESCE/strftime wrapper hides the bare column), so it's
	// dropped in the v5 block. NOTE: on a pre-v6 database this CREATE IF NOT
	// EXISTS is a no-op (the path-less index already exists under this name); the
	// v6 migration block force-recreates it with path appended.
	if _, err := db.Exec(
		"CREATE INDEX IF NOT EXISTS idx_entries_yearexpr ON entries(" + yearExpr + ", path)",
	); err != nil {
		return nil, err
	}

	// Schema versioning for value-format migrations. Bump when a persisted
	// hash/value format changes so stale rows are invalidated. user_version is
	// written once, after every migration below has run, so a crash mid-upgrade
	// re-runs the migrations rather than skipping them.
	//
	// v7 (U-14) adds the media_date column, applied unconditionally by the
	// idempotent addColumn above (like every other column add) rather than a
	// gated block — a new nullable column needs no backfill, so the version bump
	// alone records that a v6 database has been brought forward.
	//
	// v8 (F5-01) adds face_thumb_mtime and backfills it once from the face rows
	// (the only freshness record before v8).
	//
	// v9 (face recognition plan) adds the durable people/face_tags tables and
	// the faces/face_clusters identity columns — see migrateV9 (migrate_v9.go).
	//
	// v10 (IMP-01/IMP-04) NULLs every cached media_date: naive capture dates
	// were parsed as UTC and QuickTime dates read without QuickTimeUTC, so the
	// cached instants no longer match what scan.GetMediaDate returns. Organize
	// re-probes them on its next scan.
	//
	// v11 (FR-02) adds face_scan_keep, where Clear parks each path's
	// face_thumb_mtime so a Rebuild keeps the face layer instead of
	// re-detecting the whole library — created unconditionally below.
	//
	// v12 (ML-54) deletes the empty unnamed face_clusters rows older builds
	// left behind before ML-19 reaped them as they emptied; AllClusters loaded
	// every one on each cluster-cache fill until a Regroup. A named empty
	// cluster is kept: its centroid sends a re-detected face back to the name.
	//
	// v13 adds the camera column and idx_entries_camera, created
	// unconditionally above; the backfill probes the rows.
	//
	// v14 NULLs every cached media_date again: the capture-date rules changed
	// (Keys:CreationDate with its capture-zone offset before the UTC QuickTime
	// CreateDate, DateTimeOriginal before CreateDate, "Z" dates read as UTC:
	// SM-2/SM-3/SM-4) and a failed exiftool read used to be cached as the
	// file's mtime (IM-3). The backfill re-probes them.
	//
	// Every migration statement's error is checked (CI-3): user_version is
	// only written once all of them succeeded, so a statement that failed
	// (SQLITE_BUSY while pv-scan holds the lock, an I/O error) fails Load and
	// is retried on the next open instead of being skipped for good.
	//
	// A failed read must not be taken as version 0: that would re-run the
	// destructive migrations (v1 NULLs quick_hash, v4 deletes the faces).
	userVersion, err := readUserVersion(db)
	if err != nil {
		return nil, fmt.Errorf("read schema version: %w", err)
	}
	if userVersion < 1 {
		// v1: quick_hash now mixes the file size into the digest, so any
		// values stored under the old format must be re-hashed.
		if _, err := db.Exec("UPDATE entries SET quick_hash = NULL"); err != nil {
			return nil, fmt.Errorf("schema v1: %w", err)
		}
	}
	if userVersion < 2 {
		// v2: year column populated from the YYYY-MM-DD parent dir. Backfill
		// existing rows so the sidebar's Years/ListByYear queries can group
		// in SQL instead of streaming every row to Go.
		if err := backfillYear(db); err != nil {
			return nil, fmt.Errorf("schema v2: %w", err)
		}
	}
	if userVersion < 3 {
		// v3: drop idx_entries_path — it duplicated the primary key on path
		// and only added write overhead.
		if _, err := db.Exec("DROP INDEX IF EXISTS idx_entries_path"); err != nil {
			return nil, fmt.Errorf("schema v3: %w", err)
		}
	}

	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS face_clusters (
			id             INTEGER PRIMARY KEY AUTOINCREMENT,
			label          TEXT,
			centroid       BLOB NOT NULL,
			sample_face_id INTEGER
		);
		CREATE TABLE IF NOT EXISTS faces (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			path        TEXT NOT NULL,
			thumb_mtime INTEGER NOT NULL,
			bbox_x      INTEGER NOT NULL,
			bbox_y      INTEGER NOT NULL,
			bbox_w      INTEGER NOT NULL,
			bbox_h      INTEGER NOT NULL,
			embedding   BLOB NOT NULL,
			cluster_id  INTEGER
		);
		CREATE INDEX IF NOT EXISTS idx_faces_path ON faces(path);
		CREATE INDEX IF NOT EXISTS idx_faces_cluster ON faces(cluster_id);
	`)
	if err != nil {
		return nil, err
	}

	if userVersion < 4 {
		// v4: the incremental face clusterer switched from cosine distance to
		// squared-Euclidean — the metric dlib's canonical 0.6 threshold was
		// actually calibrated for (see internal/face/cluster.go). Clusters
		// built under the wrong cosine metric chained different people together,
		// so every pre-v4 cluster is polluted and can't be trusted. Wipe the
		// face + cluster rows so the next scan re-detects and re-clusters with
		// the correct metric. A plain wipe (rather than an in-place recluster
		// from the stored embeddings) is the simple, provably-correct reset:
		// Load has no clustering logic to reuse here and cache can't import the
		// face package, and re-detection is already gated by thumb_mtime so only
		// the wiped rows pay for it. On a fresh database these tables are empty,
		// so the deletes are harmless no-ops.
		if err := execMigration(db, 4, "DELETE FROM faces", "DELETE FROM face_clusters"); err != nil {
			return nil, err
		}
	}

	if userVersion < 5 {
		// v5 (I-08): drop two write-only indexes that no query reads. Both cost
		// a b-tree maintenance write on every upsert while serving zero reads.
		//   - idx_entries_year: the plain `year` column index. Every year query
		//     goes through yearExpr (COALESCE/strftime), which the column index
		//     can't serve; idx_entries_yearexpr (created above) replaces it.
		//   - idx_entries_duration: no query ever filters or orders by
		//     duration_ms.
		if err := execMigration(db, 5, "DROP INDEX IF EXISTS idx_entries_year", "DROP INDEX IF EXISTS idx_entries_duration"); err != nil {
			return nil, err
		}
	}

	if userVersion < 6 {
		// v6: make the favorites and year-view page/neighbor probes covering,
		// and sweep face rows orphaned before the delete/move cleanup landed.
		//
		// (a) Favorites (C-02): the covering idx_entries_favorite_path
		// (favorite, path) was created above; drop the superseded single-column
		// idx_entries_favorite so favorites pages/neighbors stop paying a temp
		// b-tree for `ORDER BY path`. Write cost is unchanged (one b-tree either
		// way).
		if err := execMigration(db, 6, "DROP INDEX IF EXISTS idx_entries_favorite"); err != nil {
			return nil, err
		}

		// (b) Year (C-03): recreate idx_entries_yearexpr with path appended. The
		// index name is unchanged, so the top-level CREATE IF NOT EXISTS is a
		// no-op on a pre-v6 database (the path-less index already exists under
		// this name); DROP+CREATE forces the new covering definition. On a fresh
		// database the top-level CREATE already built the (expr, path) form, so
		// this rebuilds an empty index — negligible. The expression MUST stay
		// textually identical to yearExpr for SQLite to keep using the index.
		if err := execMigration(db, 6, "DROP INDEX IF EXISTS idx_entries_yearexpr",
			"CREATE INDEX IF NOT EXISTS idx_entries_yearexpr ON entries("+yearExpr+", path)"); err != nil {
			return nil, err
		}

		// (c) Face-row hygiene (C-01, one-time): deletes and organize moves before
		// e07d4ed left face rows keyed to paths no longer in entries — they kept
		// loading on every pipeline start (LoadFaceFreshness) and kept weighting
		// cluster centroids toward vanished files. Sweep the orphans, then null
		// any cluster sample_face_id left dangling by the sweep. Both statements
		// are no-ops on a database that never had orphans (e.g. a fresh one).
		// Going forward RemoveEntry/RemoveEntries delete face rows and MovePath
		// relocates them, so no new orphans accrue.
		if err := execMigration(db, 6, "DELETE FROM faces WHERE path NOT IN (SELECT path FROM entries)",
			"UPDATE face_clusters SET sample_face_id = NULL "+
				"WHERE sample_face_id IS NOT NULL AND sample_face_id NOT IN (SELECT id FROM faces)"); err != nil {
			return nil, err
		}
	}

	if userVersion < 8 {
		// v8: seed face_thumb_mtime from the face rows written before the column
		// existed, so paths that already have faces aren't re-detected once.
		if err := execMigration(db, 8, `UPDATE entries SET face_thumb_mtime =
			(SELECT MAX(thumb_mtime) FROM faces WHERE faces.path = entries.path)
			WHERE face_thumb_mtime IS NULL AND path IN (SELECT path FROM faces)`); err != nil {
			return nil, err
		}
	}

	if err := migrateV9(db, userVersion); err != nil {
		return nil, fmt.Errorf("schema v9: %w", err)
	}

	// v10 and v14 both NULL the cached capture dates; one pass covers both.
	if userVersion < 14 {
		if err := execMigration(db, 14, "UPDATE entries SET media_date = NULL WHERE media_date IS NOT NULL"); err != nil {
			return nil, err
		}
	}

	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS face_scan_keep (
			path        TEXT PRIMARY KEY,
			thumb_mtime INTEGER NOT NULL
		) WITHOUT ROWID`); err != nil {
		return nil, fmt.Errorf("schema v11: %w", err)
	}

	if userVersion < 12 {
		if _, err := db.Exec(`DELETE FROM face_clusters WHERE person_id IS NULL
			AND id NOT IN (SELECT cluster_id FROM faces WHERE cluster_id IS NOT NULL)`); err != nil {
			return nil, fmt.Errorf("schema v12: %w", err)
		}
	}

	if userVersion < schemaVersion {
		if _, err := db.Exec("PRAGMA user_version = " + strconv.Itoa(schemaVersion)); err != nil {
			return nil, fmt.Errorf("write schema version: %w", err)
		}
	}

	return &Index{db: db, path: dbPath}, nil
}

// execMigration runs one versioned migration's statements, stopping at the
// first failure (CI-3).
func execMigration(db *sql.DB, version int, stmts ...string) error {
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			return fmt.Errorf("schema v%d: %w", version, err)
		}
	}
	return nil
}

// readUserVersion reads PRAGMA user_version. A package var so a test can
// force the read to fail (C6-B2).
var readUserVersion = func(db *sql.DB) (v int, err error) {
	err = db.QueryRow("PRAGMA user_version").Scan(&v)
	return v, err
}

// reconcileChunkSize is the maximum number of rows per transaction in
// ReconcileBatch. Large rebuild scans accumulate tens of thousands of files;
// keeping each transaction bounded lets concurrent readers (the UI sidebar,
// the grid) make progress between chunks instead of stalling for one giant
// fsync, at the cost of one extra fsync per chunk.
const reconcileChunkSize = 5000

// reconcileInsertSQL is the scan upsert. The trailing WHERE skips the UPDATE
// arm entirely when the incoming row matches the stored one (C4-01): an
// incremental rescan of an unchanged library would otherwise rewrite every row,
// maintaining four indexes and writing ~10 MB of WAL per 100k files while
// holding the write lock. The guard lists exactly the columns the SET writes;
// an incoming duration_ms of 0 preserves the stored value unless the file
// changed (size or mtime differing then resets it to unknown, 0), and -1 is the
// persisted probe-failure sentinel (scan.DurationProbeFailed), carried like any
// other non-zero value. The hash/media_date/camera CASEs only fire on a size or
// mtime change, which the guard also admits, so semantics are unchanged — a
// skipped row reports 0 changes, which ReconcileBatchChanged sums.
const reconcileInsertSQL = `INSERT INTO entries (path, type, size, mtime, thumb_id, year, duration_ms) VALUES (?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(path) DO UPDATE SET
		type = excluded.type,
		size = excluded.size,
		mtime = excluded.mtime,
		thumb_id = excluded.thumb_id,
		year = excluded.year,
		duration_ms = CASE
			WHEN excluded.duration_ms != 0 THEN excluded.duration_ms
			WHEN entries.size != excluded.size OR entries.mtime != excluded.mtime THEN 0
			ELSE entries.duration_ms END,
		quick_hash = CASE
			WHEN entries.size != excluded.size OR entries.mtime != excluded.mtime
			THEN NULL ELSE entries.quick_hash END,
		content_hash = CASE
			WHEN entries.size != excluded.size OR entries.mtime != excluded.mtime
			THEN NULL ELSE entries.content_hash END,
		media_date = CASE
			WHEN entries.size != excluded.size OR entries.mtime != excluded.mtime
			THEN NULL ELSE entries.media_date END,
		camera = CASE
			WHEN entries.size != excluded.size OR entries.mtime != excluded.mtime
			THEN NULL ELSE entries.camera END
	WHERE entries.size IS NOT excluded.size OR entries.mtime IS NOT excluded.mtime
		OR entries.type IS NOT excluded.type OR entries.year IS NOT excluded.year
		OR entries.thumb_id IS NOT excluded.thumb_id
		OR (excluded.duration_ms != 0 AND entries.duration_ms IS NOT excluded.duration_ms)`

// ReconcileBatch inserts or updates a slice of scan results, chunking the
// work into bounded transactions so readers aren't blocked for the whole
// run on very large scans.
func (i *Index) ReconcileBatch(results []scan.Result) []Entry {
	out := make([]Entry, 0, len(results))
	i.reconcile(results, &out)
	return out
}

// ReconcileBatchChanged is ReconcileBatch for callers that only need to know
// whether the index changed: it returns the number of rows actually inserted
// or updated. Unchanged rows are skipped by the upsert's WHERE guard and count
// 0, so an incremental rescan of an untouched library reports 0 and the caller
// can skip its grid refresh (C4-01).
func (i *Index) ReconcileBatchChanged(results []scan.Result) int {
	return i.reconcile(results, nil)
}

// reconcile runs the chunked upsert, appending committed entries to out when it
// is non-nil, and returns the summed changed-row count of committed chunks.
func (i *Index) reconcile(results []scan.Result, out *[]Entry) int {
	changed := 0
	for start := 0; start < len(results); start += reconcileChunkSize {
		end := min(start+reconcileChunkSize, len(results))
		n, err := i.reconcileChunk(results[start:end], out)
		if err != nil {
			log.Printf("cache: ReconcileBatch: %v", err)
			continue
		}
		changed += n
	}
	return changed
}

// stmt returns the long-lived prepared statement at p, preparing q on first
// use. Hot writers (scan reconcile, face writes) reuse the statement for the
// life of the *Index instead of paying a Prepare per call; stmtMu serialises
// the lazy preparation.
func (i *Index) stmt(p **sql.Stmt, q string) (*sql.Stmt, error) {
	i.stmtMu.Lock()
	defer i.stmtMu.Unlock()
	if *p != nil {
		return *p, nil
	}
	s, err := i.db.Prepare(q)
	if err != nil {
		return nil, err
	}
	*p = s
	return s, nil
}

// reconcileChunk writes one bounded transaction's worth of results, appends
// the corresponding Entries to out (when non-nil) and returns how many rows the
// upsert actually inserted or updated. Returns an error if the statement
// prepare, transaction begin, any row exec, or commit fails; entries are only
// appended to out, and the count only returned, when the transaction commits.
func (i *Index) reconcileChunk(chunk []scan.Result, out *[]Entry) (int, error) {
	stmt, err := i.stmt(&i.reconcileStmt, reconcileInsertSQL)
	if err != nil {
		return 0, err
	}
	tx, err := i.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	// Bind the shared upsert to this chunk's transaction. The SQL itself (see
	// reconcileInsertSQL) clears the cached hashes whenever size or mtime
	// changed, so a re-hash kicks in on the next duplicate scan.
	txStmt := tx.Stmt(stmt)
	defer txStmt.Close()

	// Build entries locally; only append to *out after a successful Commit
	// so the caller never sees entries that weren't actually persisted.
	var local []Entry
	if out != nil {
		local = make([]Entry, 0, len(chunk))
	}
	changed := 0
	for _, r := range chunk {
		e := Entry{
			Path:       r.Path,
			Type:       r.Type,
			Size:       r.Size,
			ModTime:    r.ModTime,
			ThumbID:    ThumbIDFor(r.Path),
			DurationMs: r.DurationMs,
		}
		res, err := txStmt.Exec(e.Path, e.Type, e.Size, e.ModTime.Unix(), e.ThumbID, yearArg(r.Path), e.DurationMs)
		if err != nil {
			return 0, err
		}
		if n, err := res.RowsAffected(); err == nil {
			changed += int(n)
		}
		if out != nil {
			local = append(local, e)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if out != nil {
		*out = append(*out, local...)
	}
	return changed, nil
}

// dirRange returns the [lower, upper) string range that captures every path
// strictly under dir. With dir="/foo" the bounds are "/foo/" and "/foo0",
// which is index-friendly because the path column is the primary key.
func dirRange(dir string) (string, string) {
	prefix := dir
	if len(prefix) == 0 || prefix[len(prefix)-1] != filepath.Separator {
		prefix += string(filepath.Separator)
	}
	upper := prefix[:len(prefix)-1] + string(rune(filepath.Separator)+1)
	return prefix, upper
}

// ListDir returns the unfiltered, unpaged view of the entries under dir. The
// dir View's range query plus ListPage's exact-path row fold in both the
// no-temp-b-tree ordering and the `path = dir` case in one place.
func (i *Index) ListDir(dir string) []Entry {
	return i.ListPage(View{Kind: "dir", Dir: dir, Filter: "All", ShowRAW: true}, 0, 0)
}

// CountDirFiltered returns the number of entries under dir that match the
// given media-type filter ("All" / "Photos" / "Videos") and showRAW toggle —
// the same semantics as ui.passesFilter. It is the dir-view count, so it
// shares CountView's range + exact-path point lookup instead of the old
// "(range) OR path = ?" query, which forced a MULTI-INDEX OR plan.
func (i *Index) CountDirFiltered(dir, filter string, showRAW bool) int {
	return i.CountView(View{Kind: "dir", Dir: dir, Filter: filter, ShowRAW: showRAW})
}

// YearStat is a (year, count) pair for the year-grouped sidebar.
type YearStat struct {
	Year  int
	Count int
}

// pathYear returns the year encoded in the immediate parent directory name
// when it matches YYYY-MM-DD, else 0. The import flow names destination
// folders by capture date, but file mtimes get bumped to the import time as
// data flows through the inbox — so the folder name is a more reliable
// source of "when was this taken" than mtime for imported photos.
func pathYear(path string) int {
	dir := filepath.Base(filepath.Dir(path))
	if len(dir) != 10 || dir[4] != '-' || dir[7] != '-' {
		return 0
	}
	y := 0
	for k := range len(dir) {
		if k == 4 || k == 7 {
			continue
		}
		c := dir[k]
		if c < '0' || c > '9' {
			return 0
		}
		if k < 4 {
			y = y*10 + int(c-'0')
		}
	}
	if y < 1900 {
		return 0
	}
	return y
}

// yearArg returns path's parent-dir year as a bind argument, or nil when the
// parent is not a YYYY-MM-DD directory so the stored year stays NULL.
func yearArg(path string) any {
	if y := pathYear(path); y != 0 {
		return y
	}
	return nil
}

// yearExpr is the SQL expression for the per-entry year: prefer the stored
// `year` column (populated from a YYYY-MM-DD parent dir on ingest); fall back
// to the year of mtime in UTC.
const yearExpr = "COALESCE(year, CAST(strftime('%Y', mtime, 'unixepoch') AS INTEGER))"

// Years returns the distinct years (descending) present in the index, with
// per-year counts that respect the current filter and showRAW toggle. Year
// is derived from the YYYY-MM-DD parent folder when present, else from mtime.
func (i *Index) Years(filter string, showRAW bool) []YearStat {

	where, args := typeFilterClause(filter, showRAW)
	q := "SELECT " + yearExpr + " AS y, COUNT(*) FROM entries WHERE 1=1" + where + " GROUP BY y ORDER BY y DESC"

	rows, err := i.db.Query(q, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var out []YearStat
	for rows.Next() {
		var y, c int
		if err := rows.Scan(&y, &c); err == nil {
			out = append(out, YearStat{Year: y, Count: c})
		}
	}
	if err := rows.Err(); err != nil {
		log.Printf("cache: Years: %v", err)
	}
	return out
}

// ListByYear returns entries whose year (per yearExpr) equals year, filtered by
// the same media-type rules as ui.passesFilter. When dir is non-empty, results
// are additionally scoped to the paths recursively under dir; an empty dir means
// library-global.
//
// The dir scoping backs the sidebar's year-preview union (U-08): the date
// folders bucketed under a YYYY header are the YYYY-MM-DD children of the tree
// anchor (treeDir), and each entry's year column is derived from that same
// parent-dir name, so `yearExpr = year AND path under treeDir` returns exactly
// the union the old per-date-dir ListDir loop produced — in one query instead of
// one prefix-LIKE query per shooting day. The `path >= ? AND path < ?` range
// rides the trailing path column of idx_entries_yearexpr, so the year seek and
// the path range stream off one ordered index with no temp b-tree; `ORDER BY
// path` is likewise free off that index.
func (i *Index) ListByYear(year int, filter string, showRAW bool, dir string) []Entry {

	where, args := typeFilterClause(filter, showRAW)
	q := entrySelect + " WHERE " + yearExpr + " = ?"
	queryArgs := []any{year}
	if dir != "" {
		lower, upper := dirRange(dir)
		q += " AND path >= ? AND path < ?"
		queryArgs = append(queryArgs, lower, upper)
	}
	q += where + " ORDER BY path"
	queryArgs = append(queryArgs, args...)

	rows, err := i.db.Query(q, queryArgs...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	return scanEntries(rows, 0)
}

// backfillYear populates the `year` column for legacy rows where it's still
// NULL but the path's parent directory is a YYYY-MM-DD bucket. Runs once on
// schema migration; rows whose parent isn't a date stay NULL and the SQL
// expression falls back to mtime year.
func backfillYear(db *sql.DB) error {
	rows, err := db.Query("SELECT path FROM entries WHERE year IS NULL")
	if err != nil {
		return err
	}
	type upd struct {
		path string
		year int
	}
	var pending []upd
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return err
		}
		if y := pathYear(p); y != 0 {
			pending = append(pending, upd{path: p, year: y})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(pending) == 0 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	stmt, err := tx.Prepare("UPDATE entries SET year = ? WHERE path = ?")
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, u := range pending {
		if _, err := stmt.Exec(u.year, u.path); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// typeFilterClause builds an SQL fragment ("" or " AND ...") and the
// corresponding bound args for the media-type filter. MediaType values come
// from internal/scan: TypeRAW=2, TypeVideo=4. The clause is mirrored to
// ui.passesFilter so SQL- and in-memory filtering agree.
func typeFilterClause(filter string, showRAW bool) (string, []any) {
	var parts []string
	var args []any
	if !showRAW {
		parts = append(parts, "type != ?")
		args = append(args, int(scan.TypeRAW))
	}
	switch filter {
	case "Photos":
		parts = append(parts, "type != ?")
		args = append(args, int(scan.TypeVideo))
	case "Videos":
		parts = append(parts, "type = ?")
		args = append(args, int(scan.TypeVideo))
	}
	if len(parts) == 0 {
		return "", nil
	}
	return " AND " + strings.Join(parts, " AND "), args
}

// All returns a snapshot of the entire index.
func (i *Index) All() []Entry {
	return i.ListPage(View{Kind: "all", Filter: "All", ShowRAW: true}, 0, 0)
}

// Count returns the number of entries in the index.
func (i *Index) Count() int {
	var n int
	_ = i.db.QueryRow("SELECT COUNT(*) FROM entries").Scan(&n)
	return n
}

// pageEntries is the keyset pager behind ForEachEntry/ListByType; where is
// either empty or ends with " AND ". Each page is fully scanned and its rows
// closed BEFORE visit runs, so a slow or paused consumer never holds a read
// snapshot open (which would block WAL checkpoints and let the WAL grow)
// (U4-08).
func (i *Index) pageEntries(where string, args []any, visit func(Entry) bool) {
	const pageSize = 1000
	lastPath := ""
	for {
		page := i.entriesPage(where, args, lastPath, pageSize)
		if len(page) == 0 {
			return
		}
		lastPath = page[len(page)-1].Path
		for _, e := range page {
			if !visit(e) {
				return
			}
		}
	}
}

// entriesPage is one keyset page: up to limit entries matching where (empty
// or ending with " AND ") whose path sorts after `after`, in path order. Its
// rows are closed before it returns. A query error returns nil.
func (i *Index) entriesPage(where string, args []any, after string, limit int) []Entry {
	qargs := append(append(make([]any, 0, len(args)+2), args...), after, limit)
	rows, err := i.db.Query(
		entrySelect+" WHERE "+where+"path > ? ORDER BY path LIMIT ?",
		qargs...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	return scanEntries(rows, limit)
}

// ForEachEntry calls visit for every entry in path order. The pager closes each
// page's rows before visit is called, so a slow consumer never pins one
// long-running SQL read transaction (which would block WAL checkpointing during
// a multi-minute warm-up). Returning false from visit stops iteration early.
func (i *Index) ForEachEntry(visit func(Entry) bool) {
	i.pageEntries("", nil, visit)
}

// ForEachFaceStale streams, in path order, the entries of the given types
// whose face scan is not known to match their source (FR-05):
// face_thumb_mtime is unset or differs from the entry's mtime. Since TC-02 a
// fresh 256 px thumbnail is stamped with its source's mtime and the face
// scan records that stamp, so an equal pair is fresh without touching the
// disk. A mismatch is not proof of staleness (FAT's ±1 s stamps), so callers
// still run those through the full thumbnail check. Only valid while the
// thumbnail store is stamped (ThumbStore.Stamped).
func (i *Index) ForEachFaceStale(types []scan.MediaType, visit func(Entry) bool) {
	if len(types) == 0 {
		return
	}
	in, args := faceCandidateWhere(types, true)
	i.pageEntries(in+" AND ", args, visit)
}

// faceCandidateWhere is the filter FaceCandidatesPage and
// CountFaceCandidates share: the given types and, with staleOnly, only the
// rows ForEachFaceStale streams.
func faceCandidateWhere(types []scan.MediaType, staleOnly bool) (string, []any) {
	in, args := typeIn(types)
	if staleOnly {
		in += " AND (face_thumb_mtime IS NULL OR face_thumb_mtime <> mtime)"
	}
	return in, args
}

// FaceCandidatesPage returns, in path order, up to limit entries of the given
// types whose path sorts after `after`; with staleOnly only those whose face
// scan is not known fresh (ForEachFaceStale's filter, valid only while the
// thumbnail store is stamped). The detection pass pages through it with the
// last path it saw instead of collecting every candidate first (ML-47), so it
// holds one page however long the pass runs.
func (i *Index) FaceCandidatesPage(types []scan.MediaType, staleOnly bool, after string, limit int) []Entry {
	if len(types) == 0 || limit <= 0 {
		return nil
	}
	in, args := faceCandidateWhere(types, staleOnly)
	return i.entriesPage(in+" AND ", args, after, limit)
}

// CountFaceCandidates counts the rows FaceCandidatesPage pages through, for a
// pass's progress total.
func (i *Index) CountFaceCandidates(types []scan.MediaType, staleOnly bool) int {
	if len(types) == 0 {
		return 0
	}
	in, args := faceCandidateWhere(types, staleOnly)
	var n int
	if err := i.db.QueryRow("SELECT COUNT(*) FROM entries WHERE "+in, args...).Scan(&n); err != nil {
		return 0
	}
	return n
}

// CountFaceFresh counts the entries of the given types ForEachFaceStale
// skips (face scan recorded at the source's mtime), so a pass can report
// them as checked.
func (i *Index) CountFaceFresh(types []scan.MediaType) int {
	if len(types) == 0 {
		return 0
	}
	in, args := typeIn(types)
	var n int
	if err := i.db.QueryRow("SELECT COUNT(*) FROM entries WHERE "+in+" AND face_thumb_mtime = mtime", args...).Scan(&n); err != nil {
		return 0
	}
	return n
}

// typeIn is a "type IN (?, …)" clause and its arguments.
func typeIn(types []scan.MediaType) (string, []any) {
	args := make([]any, len(types))
	for k, t := range types {
		args[k] = int(t)
	}
	return "type IN (?" + strings.Repeat(", ?", len(types)-1) + ")", args
}

// ListByType streams every entry of the given media type to visit, in path
// order, pushing the `type = ?` filter into SQL so callers don't materialize
// the whole index just to keep one type. Like ForEachEntry it pages internally
// (keyset pagination on path) and closes each page's rows before visit is
// called, so a slow consumer never pins one long-running read transaction — the
// organize scan drains this while shelling out to exiftool per video, which can
// take minutes. Returning false from visit stops iteration early.
func (i *Index) ListByType(t scan.MediaType, visit func(Entry) bool) {
	i.pageEntries("type = ? AND ", []any{int(t)}, visit)
}

// CountByType returns the number of entries of the given media type. Pairs with
// ListByType so a streaming consumer can still show an up-front total without
// materializing the rows.
func (i *Index) CountByType(t scan.MediaType) int {
	var n int
	if err := i.db.QueryRow("SELECT COUNT(*) FROM entries WHERE type = ?", int(t)).Scan(&n); err != nil {
		return 0
	}
	return n
}

// ListFavorites returns all entries flagged as favorites.
func (i *Index) ListFavorites() []Entry {
	return i.ListPage(View{Kind: "favorites", Filter: "All", ShowRAW: true}, 0, 0)
}

// CountFavorites returns the number of entries flagged as favorites that
// also pass the given media-type filter and showRAW toggle.
func (i *Index) CountFavorites(filter string, showRAW bool) int {
	where, args := typeFilterClause(filter, showRAW)
	q := "SELECT COUNT(*) FROM entries WHERE favorite = 1" + where
	var count int
	if err := i.db.QueryRow(q, args...).Scan(&count); err != nil {
		return 0
	}
	return count
}

// SetFavorite toggles the favorite flag for the given path.
func (i *Index) SetFavorite(path string, favorite bool) error {
	v := 0
	if favorite {
		v = 1
	}
	res, err := i.db.Exec("UPDATE entries SET favorite = ? WHERE path = ?", v, path)
	if err != nil {
		return err
	}
	// No row for path: report sql.ErrNoRows rather than letting the caller
	// believe a flag was stored.
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// KnownDurationMs returns the duration stored for path when the row still
// describes the same file version (size and mtime to the second), else 0. It
// is the scan's WalkOptions.KnownDurationMs callback, shared by the GUI and
// pv-scan so both skip re-forking ffprobe for videos whose duration is already
// indexed (X5-01, U5-05). A stored -1 (probe failure) is returned as-is so the
// scan also skips re-probing a corrupt file version.
func (i *Index) KnownDurationMs(path string, size int64, mtime time.Time) int64 {
	e, ok := i.GetEntry(path)
	if !ok || e.Size != size || e.ModTime.Unix() != mtime.Unix() {
		return 0
	}
	return e.DurationMs
}

// SetDurationMs records a video's playback length (in milliseconds) on its
// index row. The HLS handler calls this after an ffprobe fallback so later
// playlist/segment requests read the duration straight off the row instead of
// re-forking ffprobe — and so serveHLSSegment can bound out-of-range segment
// requests, which it skips while the duration is unknown.
//
// A non-positive ms is ignored: 0 is the "duration unknown" sentinel the
// reconcile upsert deliberately preserves, so a bogus probe must never
// overwrite a real value (or a placeholder) with it. A path with no matching
// row updates nothing (e.g. a trash entry), which is harmless.
func (i *Index) SetDurationMs(path string, ms int64) error {
	if ms <= 0 {
		return nil
	}
	_, err := i.db.Exec("UPDATE entries SET duration_ms = ? WHERE path = ?", ms, path)
	return err
}

// ProbedMediaDate returns the metadata creation date previously persisted for
// path by the Organize scan (see SetProbedMediaDate). The bool is false when the
// row has never been probed (media_date IS NULL) or the path isn't indexed; the
// caller then probes via scan.GetMediaDate and persists the result. A non-NULL
// value is always fresh for the file's current bytes: ReconcileBatch NULLs
// media_date whenever the file's size or mtime changes, so a hit never needs a
// staleness check here.
//
// media_date is deliberately kept out of entryCols/entrySelect: only Organize
// reads it, and every listing/pagination scan runs the hot entrySelect — adding
// an eighth column there would widen thousands of per-page Scans to serve one
// rare modal. This dedicated point read keeps that cost where it belongs.
//
// The stored unix seconds are reconstructed in time.Local. scan.GetMediaDate
// parses naive capture times as local wall clocks and QuickTime dates as UTC
// converted to local time (IMP-01/IMP-04), so a local round-trip reproduces
// the same calendar day the mismatch check compares against the YYYY-MM-DD
// folder. Values cached under the old UTC parse are dropped by schema v10.
func (i *Index) ProbedMediaDate(path string) (time.Time, bool, error) {
	var unixSecs sql.NullInt64
	err := i.db.QueryRow("SELECT media_date FROM entries WHERE path = ?", path).Scan(&unixSecs)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, err
	}
	if !unixSecs.Valid {
		return time.Time{}, false, nil
	}
	return time.Unix(unixSecs.Int64, 0).Local(), true, nil
}

// SetProbedMediaDate persists the probed metadata creation date (unix seconds)
// for path so a later Organize scan reads it straight off the row instead of
// re-forking exiftool. A path with no matching row updates nothing (harmless,
// e.g. a trash entry). The value is keyed to the file's current size/mtime by
// ReconcileBatch, which NULLs it when either changes, so an edited file
// re-probes automatically on the next scan.
func (i *Index) SetProbedMediaDate(path string, t time.Time) error {
	_, err := i.db.Exec("UPDATE entries SET media_date = ? WHERE path = ?", t.Unix(), path)
	return err
}

// IsFavorite reports whether a path is flagged as a favorite.
func (i *Index) IsFavorite(path string) bool {
	var v int
	if err := i.db.QueryRow("SELECT favorite FROM entries WHERE path = ?", path).Scan(&v); err != nil {
		return false
	}
	return v != 0
}

// MovePath relocates the row for oldPath to newPath after the file was renamed
// on disk (the organize move flow), in one transaction: the entries row gets
// the new path, thumb_id and year (re-derived from the new parent dir), and the
// file's face rows follow it. Everything else on the row — favorite,
// duration_ms, the cached quick/content hashes, media_date and camera — is
// carried over untouched, because a rename changes neither size nor mtime, so
// those values are still valid for the bytes now at newPath (U4-03). Re-inserting the row
// via ReconcileBatch would NULL them and force Organize to re-fork exiftool for
// exactly the files it just moved.
//
// A stale row already sitting at newPath (e.g. an in-flight scan observed the
// moved file first) is replaced, so the UPDATE can't trip the path primary
// key. Returns sql.ErrNoRows, writing nothing, when oldPath has no row; the
// caller then falls back to indexing newPath from a fresh stat.
func (i *Index) MovePath(oldPath, newPath string) error {
	if oldPath == newPath {
		return nil
	}
	tx, err := i.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(
		"DELETE FROM entries WHERE path = ? AND EXISTS (SELECT 1 FROM entries WHERE path = ?)",
		newPath, oldPath,
	); err != nil {
		return err
	}
	res, err := tx.Exec("UPDATE entries SET path = ?, thumb_id = ?, year = ? WHERE path = ?",
		newPath, ThumbIDFor(newPath), yearArg(newPath), oldPath)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return sql.ErrNoRows
	}
	if _, err := tx.Exec("UPDATE faces SET path = ? WHERE path = ?", newPath, oldPath); err != nil {
		return err
	}
	// The durable tags follow the file too, so names survive an organize move.
	if _, err := tx.Exec("UPDATE face_tags SET path = ? WHERE path = ?", newPath, oldPath); err != nil {
		return err
	}
	return tx.Commit()
}

// Clear empties the index in place — every entry except the favorites is
// deleted in a single transaction while the database file and connection stay
// open. The face layer (faces, clusters, people, tags) survives too. This is
// the "Rebuild index" primitive.
//
// Favorites are a column on their entries row, so deleting every row used to
// drop every favorite on a Rebuild (U-8). Their rows are kept instead, and the
// rescan's upsert leaves the favorite flag alone: it refreshes size, mtime,
// type, year and thumb_id like for any row, and NULLs the cached hashes and
// media_date of a file whose bytes changed. A favorite whose file is gone
// keeps its row, as an incremental scan would: the Favorites grid hides it
// (ui.dropMissing) and RelinkMovedFavorites moves the flag when the file
// turns up under another path.
//
// Resetting the live handle (rather than deleting the db file and reopening a
// fresh *Index) is deliberate: the old file-delete path left the WAL/SHM
// sidecar files behind, which SQLite could replay into the freshly recreated
// database and resurrect deleted rows. It also swapped the *Index pointer,
// invalidating the long-lived captures held by the duplicates view, fuzzy
// search, and the webserver. Clearing in place avoids both — callers keep the
// same handle and see the emptied index immediately.
func (i *Index) Clear() error {
	tx, err := i.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, stmt := range []string{
		// The face layer survives a Rebuild (FR-02): embeddings are a pure
		// function of the 256 px thumbnail, which Rebuild keeps, so faces,
		// clusters and tag links stay, and each path's face-scan freshness
		// is parked here until RestoreFaceScan puts it back on the rescanned
		// rows. An upsert, so a Rebuild interrupted before the restore and
		// re-run keeps what the first one parked.
		`INSERT INTO face_scan_keep (path, thumb_mtime)
			SELECT path, face_thumb_mtime FROM entries WHERE face_thumb_mtime IS NOT NULL
			ON CONFLICT(path) DO UPDATE SET thumb_mtime = excluded.thumb_mtime`,
		"DELETE FROM entries WHERE favorite = 0",
		// people and face_tags are the durable user layer and are never
		// cleared either.
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	i.generation.Add(1)
	return nil
}

// Vacuum rebuilds the database file, packing the live pages and handing the
// freelist pages back to the filesystem so the file shrinks to fit its
// contents. Clear() (the rebuild primitive) only DELETEs rows: that empties the
// b-trees but leaves every page allocated to the file on the freelist, so a
// rebuilt 200k-row library's `.photo-viewer.db` keeps its old multi-hundred-MB
// high-water mark forever — sitting next to the user's media holding no data
// (C-05). VACUUM is what reclaims that space.
//
// VACUUM is deliberately NOT run inside Clear (it rewrites the whole file, which
// would add its cost to every rebuild's latency) and NOT after an incremental
// SelectDir scan (nothing was purged there). It runs opportunistically once, off
// the UI goroutine, after a full rebuild's rescan has drained — see
// Controller.Rebuild. VACUUM needs no active transaction and takes a brief
// exclusive lock while it rewrites, so the caller only invokes it when the
// rebuild's scan writes are finished, never racing them. Best-effort at the call
// site: the error is returned so the caller can log it, never fatal.
//
// It then runs ANALYZE once (C-09): a rebuild replaced every row, so the
// planner's stats describe a library that no longer exists until the
// PRAGMA optimize on Close catches up. One full ANALYZE right after the rescan
// gives the next session's queries current row estimates from the start.
//
// Both run on a one-off handle that is closed afterwards (ML-38). On a
// pooled connection VACUUM built its copy of the database in memory
// (temp_store=MEMORY, set pool-wide by registerDriver) through a 64 MB page
// cache, and that connection — the most recently used, so never idle long
// enough to expire — kept the grown heap for the rest of the session: about
// +250 MB measured on a 190 MB database. The one-off handle spills the copy
// to a temp file with a 2 MB page cache, and its Close hands back whatever
// it grew.
func (i *Index) Vacuum() (err error) {
	db, err := sqlOpen(pvDriverName, pvDSN(i.path))
	if err != nil {
		return err
	}
	defer func() {
		if cerr := db.Close(); err == nil {
			err = cerr
		}
	}()
	db.SetMaxOpenConns(1)
	// Pin the one connection, so every statement below runs where the
	// PRAGMAs were set.
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }() // db.Close above reports a real failure
	for _, q := range []string{
		"PRAGMA temp_store = FILE",
		"PRAGMA cache_size = -2000",
		"VACUUM",
		"ANALYZE",
	} {
		if err := vacuumExec(ctx, conn, q); err != nil {
			return err
		}
	}
	return nil
}

// vacuumExec runs one of Vacuum's statements on its one-off connection; a
// package var so a test can inspect that connection's settings when VACUUM
// runs.
var vacuumExec = func(ctx context.Context, conn *sql.Conn, q string) error {
	_, err := conn.ExecContext(ctx, q)
	return err
}

// ThumbIDFor returns the deterministic thumbnail identifier for a media path.
func ThumbIDFor(path string) string {
	sum := sha1.Sum([]byte(path))
	return hex.EncodeToString(sum[:])
}

// Close explicitly closes the database connection.
func (i *Index) Close() error {
	i.stmtMu.Lock()
	for _, s := range []**sql.Stmt{
		&i.reconcileStmt,
		&i.faceDelStmt,
		&i.faceInsStmt,
		&i.faceUpdClusterStmt,
		&i.faceNewClusterStmt,
		&i.faceSetClusterStmt,
	} {
		if *s != nil {
			_ = (*s).Close()
			*s = nil
		}
	}
	i.stmtMu.Unlock()
	if i.db != nil {
		// PRAGMA optimize is SQLite's documented, cheap incremental pattern for
		// keeping the query planner's statistics current: it inspects the schema
		// and only runs ANALYZE on the tables/indexes whose row estimates have
		// drifted far enough to matter, so on an unchanged database it does
		// essentially no work. Running it on the still-open handle, after the
		// prepared statements above are closed and just before the final Close,
		// folds this session's insert/delete churn into the stats the next open
		// starts from — the planner otherwise runs stat-less for the life of
		// every DB (C-09). Best-effort: a failure must not stop Close from
		// releasing the connection, so it is logged, not returned (matching the
		// package's log-and-continue convention for read paths).
		if _, err := i.db.Exec("PRAGMA optimize"); err != nil {
			log.Printf("cache: Close: PRAGMA optimize: %v", err)
		}
		return i.db.Close()
	}
	return nil
}

// childDirsQuery builds CountChildDirsFiltered's grouped scan. It is a
// separate function so the query-plan test checks the real statement.
//
// SQLite uses 1-based positions for substr/instr. lower has a trailing
// separator, so the child segment starts at byte len(lower)+1 and runs up to
// the next '/' (which marks the boundary into the child's own subtree). Paths
// directly under parent (no further '/') are not counted; those represent
// files in parent and aren't subdirs.
//
// substr/instr count characters on TEXT but bytes on BLOB, and len(lower) is a
// byte count, so path is cast to BLOB: otherwise any non-ASCII parent
// (/lib/Café) shifts the cut and the child names come back truncated. The
// range predicate stays on the TEXT column so the PK search is kept.
func childDirsQuery(parent, filter string, showRAW bool) (string, []any) {
	lower, upper := dirRange(parent)
	startCol := len(lower) + 1
	where, args := typeFilterClause(filter, showRAW)
	q := `
		SELECT
			substr(CAST(path AS BLOB), ?, instr(substr(CAST(path AS BLOB), ?), X'2F') - 1) AS child,
			COUNT(*)
		FROM entries
		WHERE path >= ? AND path < ?
		  AND instr(substr(CAST(path AS BLOB), ?), X'2F') > 0` + where + `
		GROUP BY child`
	queryArgs := []any{startCol, startCol, lower, upper, startCol}
	return q, append(queryArgs, args...)
}

// CountChildDirsFiltered returns, for each immediate child directory of
// parent, the recursive count of entries that pass the given filter. The
// whole result set is produced by a single grouped scan over the parent's
// path range — far cheaper than firing one COUNT(*) per child, which is
// what the sidebar refresh used to do per scan flush.
//
// Keys in the returned map are absolute paths matching what
// listSubdirs returns.
func (i *Index) CountChildDirsFiltered(parent, filter string, showRAW bool) map[string]int {
	q, queryArgs := childDirsQuery(parent, filter, showRAW)
	rows, err := i.db.Query(q, queryArgs...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := make(map[string]int, 16)
	for rows.Next() {
		var name string
		var n int
		if err := rows.Scan(&name, &n); err == nil && name != "" {
			out[filepath.Join(parent, name)] = n
		}
	}
	if err := rows.Err(); err != nil {
		log.Printf("cache: CountChildDirsFiltered: %v", err)
	}
	return out
}
