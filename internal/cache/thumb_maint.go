package cache

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// rendition tiers every library cache may hold, besides ThumbDir. Maintenance
// (stamp migration, orphan sweep, Clear) covers them whether or not this
// process has opened them as tiers yet.
var renditionTiers = []struct {
	dir  string
	size int
}{
	{LargeThumbDir, LargeThumbSize},
	{DisplayDir, DisplaySize},
}

// familyStores returns store and every standard tier of its cache, creating
// the tier stores (and their directories) when this process has not yet.
func familyStores(store *ThumbStore) ([]*ThumbStore, error) {
	out := []*ThumbStore{store}
	for _, t := range renditionTiers {
		ts, err := store.Tier(t.dir, t.size)
		if err != nil {
			return nil, err
		}
		out = append(out, ts)
	}
	return out, nil
}

// MigrateThumbStamps converts a cache whose renditions carry their generation
// time to source-mtime stamps (TC-02), once per tier directory. Every
// rendition the old rule considers fresh (not older than its source) is
// re-stamped with its source's mtime, so the upgrade costs a stat and a
// utimes per file instead of regenerating the library; a stale one is left
// for Path to regenerate. The face pass keys detection freshness on the
// thumbnail's mtime, so the base tier's old → new mtimes are carried over in
// entries.face_thumb_mtime and faces.thumb_mtime as well: without that, the
// upgrade would re-run face detection on every photo.
//
// It must run before the face pipeline loads its freshness mirror (at
// startup), and a tier directory is only marked stamped once its pass
// completed, so an interrupted run resumes next time. Returns how many
// renditions were re-stamped.
func MigrateThumbStamps(ctx context.Context, idx *Index, store *ThumbStore) (int, error) {
	stores, err := familyStores(store)
	if err != nil {
		return 0, err
	}
	type remap struct {
		path     string
		old, new int64
	}
	var faceRemaps []remap
	total := 0
	for _, s := range stores {
		if !s.legacy.Load() {
			continue
		}
		var walkErr error
		idx.ForEachEntry(func(e Entry) bool {
			if err := ctx.Err(); err != nil {
				walkErr = err
				return false
			}
			if e.ModTime.IsZero() {
				return true
			}
			p := s.thumbPath(e.ThumbID)
			info, err := os.Stat(p)
			if err != nil || info.Size() == 0 {
				return true
			}
			oldSec, srcSec := info.ModTime().Unix(), e.ModTime.Unix()
			if oldSec < srcSec || oldSec == srcSec {
				return true // stale: Path regenerates it; or already stamped
			}
			if err := stamp(p, e.ModTime); err != nil {
				return true
			}
			total++
			if s == store {
				faceRemaps = append(faceRemaps, remap{e.Path, oldSec, srcSec})
			}
			return true
		})
		if walkErr != nil {
			return total, walkErr
		}
		if err := os.WriteFile(filepath.Join(s.dir, stampMarker), nil, 0o644); err != nil {
			return total, err
		}
		s.legacy.Store(false)
	}
	if len(faceRemaps) == 0 {
		return total, nil
	}
	tx, err := idx.db.Begin()
	if err != nil {
		return total, err
	}
	defer tx.Rollback()
	upEntry, err := tx.Prepare("UPDATE entries SET face_thumb_mtime = ? WHERE path = ? AND face_thumb_mtime = ?")
	if err != nil {
		return total, err
	}
	upFaces, err := tx.Prepare("UPDATE faces SET thumb_mtime = ? WHERE path = ? AND thumb_mtime = ?")
	if err != nil {
		return total, err
	}
	for _, r := range faceRemaps {
		if _, err := upEntry.Exec(r.new, r.path, r.old); err != nil {
			return total, err
		}
		if _, err := upFaces.Exec(r.new, r.path, r.old); err != nil {
			return total, err
		}
	}
	return total, tx.Commit()
}

// LiveThumbIDs returns the thumb id of every indexed row. Rows of files that
// are gone but still indexed (an unmounted drive: the incremental scan never
// prunes) are included, so their renditions survive until a Rebuild drops the
// rows.
func (i *Index) LiveThumbIDs() (map[string]struct{}, error) {
	rows, err := i.db.Query("SELECT thumb_id FROM entries")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]struct{}, 1024)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = struct{}{}
	}
	return out, rows.Err()
}

// LiveFaceCropKeys returns the crop key (FaceCropKey) of every face row,
// which names its avatar crop.
func (i *Index) LiveFaceCropKeys() (map[string]struct{}, error) {
	rows, err := i.db.Query("SELECT id, path, nx, ny, nw, nh FROM faces")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]struct{}, 1024)
	for rows.Next() {
		var id int64
		var path string
		var nx, ny, nw, nh sql.NullFloat64
		if err := rows.Scan(&id, &path, &nx, &ny, &nw, &nh); err != nil {
			return nil, err
		}
		nb := NoNBox
		if nx.Valid && ny.Valid && nw.Valid && nh.Valid {
			nb = [4]float64{nx.Float64, ny.Float64, nw.Float64, nh.Float64}
		}
		out[FaceCropKey(path, nb, id)] = struct{}{}
	}
	return out, rows.Err()
}

// SweepResult counts what SweepOrphans removed.
type SweepResult struct {
	Files int
	Bytes int64
}

// ErrNoLiveRows refuses an orphan sweep against an empty index, which would
// otherwise delete every rendition of the cache.
var ErrNoLiveRows = errors.New("cache: index has no rows; refusing to sweep renditions")

// SweepOrphans deletes renditions no indexed row refers to (TC-03): files
// deleted, moved or renamed outside the app leave their thumbnails behind in
// every tier, and nothing else ever removes them. It covers the thumbnail
// tiers, the display renditions, the face avatars (by face id) and the HLS
// segment trees (by thumb id) of store's cache directory, which since TC-01
// belongs to one library only.
//
// Only "<id>.jpg" names (and "<id>" HLS dirs) are judged; anything else,
// including in-flight "*.tmp" files, is left to sweepStaleTmp. It reads
// directory names, stats only the orphan candidates, and stops early when ctx
// is cancelled. It refuses to run against an index with no rows: an empty live
// set means a failed or not-yet-run scan, not a library without files.
// trashDir, when set, is the library's resolved trash directory.
//
// The live set is a snapshot, while the delete flow, trash restores, in-app
// moves and new generations keep renaming and creating renditions during the
// (possibly seconds-long) listing. A file whose ctime is at or after the
// sweep's start was renamed or created since the snapshot, so it is left for
// the next sweep instead of being judged against a stale live set (TH-3).
func SweepOrphans(ctx context.Context, idx *Index, store *ThumbStore, trashDir string) (SweepResult, error) {
	var res SweepResult
	since := sweepStart().Add(-sweepCtimeGrace)
	live, err := idx.LiveThumbIDs()
	if err != nil {
		return res, err
	}
	if len(live) == 0 {
		return res, ErrNoLiveRows
	}
	// A trashed file keeps its renditions under its trash path's id (the
	// delete flow renames them), so a restore needs no regeneration. Trash
	// paths are not indexed; keep them live explicitly.
	if trashDir != "" {
		if ents, err := os.ReadDir(trashDir); err == nil {
			for _, de := range ents {
				if !strings.HasSuffix(de.Name(), trashMetaSuffix) {
					live[ThumbIDFor(filepath.Join(trashDir, de.Name()))] = struct{}{}
				}
			}
		}
	}
	stores, err := familyStores(store)
	if err != nil {
		return res, err
	}
	isLive := func(name string) bool {
		id, ok := strings.CutSuffix(name, ".jpg")
		if !ok {
			return true // not a rendition: leave it
		}
		_, ok = live[id]
		return ok
	}
	for _, s := range stores {
		if err := sweepShards(ctx, s.dir, since, isLive, &res); err != nil {
			return res, err
		}
	}

	// Crops are named by FaceCropKey; crops still named by face id (before
	// FR-10) match no key and are reclaimed here once.
	if faces, err := idx.LiveFaceCropKeys(); err == nil {
		err := sweepShards(ctx, filepath.Join(store.CacheDir(), "faces"), since, func(name string) bool {
			key, ok := strings.CutSuffix(name, ".jpg")
			if !ok {
				return true
			}
			_, ok = faces[key]
			return ok
		}, &res)
		if err != nil {
			return res, err
		}
	}

	// HLS: <cache>/hls/<version>/<aa>/<id>/seg<k>.ts.
	hlsRoot := filepath.Join(store.CacheDir(), HLSDir)
	versions, _ := os.ReadDir(hlsRoot)
	for _, v := range versions {
		if !v.IsDir() {
			continue
		}
		vdir := filepath.Join(hlsRoot, v.Name())
		shards, _ := os.ReadDir(vdir)
		for _, sh := range shards {
			if err := ctx.Err(); err != nil {
				return res, err
			}
			if !sh.IsDir() {
				continue
			}
			ids, _ := os.ReadDir(filepath.Join(vdir, sh.Name()))
			for _, d := range ids {
				if _, ok := live[d.Name()]; ok || !d.IsDir() {
					continue
				}
				p := filepath.Join(vdir, sh.Name(), d.Name())
				if changedSince(p, since) {
					continue
				}
				res.Bytes += dirSize(p)
				if os.RemoveAll(p) == nil {
					res.Files++
				}
			}
		}
	}
	return res, nil
}

// sweepStart is the clock SweepOrphans reads its start time from; tests move
// it forward so files they just created count as older than the sweep.
var sweepStart = time.Now

// sweepCtimeGrace widens the "changed since the sweep started" window: the
// kernel stamps ctimes from a coarse clock that can trail time.Now by a tick.
const sweepCtimeGrace = time.Second

// changedSince reports whether p's ctime is at or after since, i.e. it was
// created or renamed after the sweep took its live snapshot (TH-3). A file
// that can't be stat'ed, or a platform without ctimes, reports false.
func changedSince(p string, since time.Time) bool {
	info, err := os.Lstat(p)
	if err != nil {
		return false
	}
	ct, ok := changeTime(info)
	return ok && !ct.Before(since)
}

// sweepShards removes every file directly under root's shard directories
// (root/<aa>/<name>) for which keep returns false, except files changed
// since `since` (see changedSince).
func sweepShards(ctx context.Context, root string, since time.Time, keep func(name string) bool, res *SweepResult) error {
	shards, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, sh := range shards {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !sh.IsDir() {
			continue
		}
		dir := filepath.Join(root, sh.Name())
		files, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() || keep(f.Name()) {
				continue
			}
			p := filepath.Join(dir, f.Name())
			info, err := os.Lstat(p)
			if err != nil {
				continue // already gone
			}
			if ct, ok := changeTime(info); ok && !ct.Before(since) {
				continue // renamed or created after the live snapshot
			}
			size := info.Size()
			if os.Remove(p) == nil {
				res.Files++
				res.Bytes += size
			}
		}
	}
	return nil
}

// ClearRenditions deletes every generated rendition of store's cache: the
// thumbnail tiers, the display renditions, the face avatars and the HLS
// segments. It is Settings › Storage's explicit "Clear thumbnail cache"
// (TC-01): a Rebuild no longer does this, because stamped renditions stay
// valid across one. Each tier directory is emptied in place and stays
// stamped, so generation keeps working while it runs.
func ClearRenditions(store *ThumbStore) error {
	stores, err := familyStores(store)
	if err != nil {
		return err
	}
	var errs []error
	for _, s := range stores {
		ents, err := os.ReadDir(s.dir)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, de := range ents {
			if de.Name() == stampMarker {
				continue
			}
			if err := os.RemoveAll(filepath.Join(s.dir, de.Name())); err != nil {
				errs = append(errs, err)
			}
		}
		// Whatever was in the directory is gone, so it is stamped by
		// definition now, even if it was a legacy directory.
		if err := os.WriteFile(filepath.Join(s.dir, stampMarker), nil, 0o644); err == nil {
			s.legacy.Store(false)
		}
		s.flightMu.Lock()
		clear(s.failed)
		s.flightMu.Unlock()
	}
	for _, sub := range []string{"faces", HLSDir} {
		if err := os.RemoveAll(filepath.Join(store.CacheDir(), sub)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// RelinkMovedThumbs carries renditions across moves the index was never told
// about (TC-11), the way RelinkMovedFavorites carries the favorite flag:
// pv-organize, a file manager or rsync leave the old row at a path that no
// longer exists and index the file's new path as a fresh row, whose thumb id
// (sha1 of the path) has no renditions. For every such new row without a
// fresh base-tier thumbnail, it looks for the one vanished row of the same
// type, size and mtime (base name breaks ties) that still has a thumbnail,
// and renames that row's renditions in every tier to the new id. A move keeps
// the mtime, so the stamps stay valid. Returns how many files were relinked.
func RelinkMovedThumbs(idx *Index, store *ThumbStore, exists func(path string) bool) (int, error) {
	type row struct {
		path, thumbID, base string
	}
	// Only keys shared by two or more rows can be a move.
	rows, err := idx.db.Query(`
		SELECT e.path, e.thumb_id, e.type, e.size, e.mtime FROM entries e
		JOIN (SELECT type, size, mtime FROM entries GROUP BY type, size, mtime HAVING COUNT(*) > 1) d
		  ON e.type = d.type AND e.size = d.size AND e.mtime = d.mtime
		ORDER BY e.type, e.size, e.mtime`)
	if err != nil {
		return 0, err
	}
	groups := map[string][]*row{}
	var order []string
	for rows.Next() {
		var r row
		var typ int
		var size, mtime int64
		if err := rows.Scan(&r.path, &r.thumbID, &typ, &size, &mtime); err != nil {
			rows.Close()
			return 0, err
		}
		key := fmt.Sprintf("%d/%d/%d", typ, size, mtime)
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		r.base = filepath.Base(r.path)
		groups[key] = append(groups[key], &r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	n := 0
	for _, key := range order {
		g := groups[key]
		var gone, present []*row
		for _, r := range g {
			if exists(r.path) {
				present = append(present, r)
			} else {
				gone = append(gone, r)
			}
		}
		if len(gone) == 0 || len(present) == 0 {
			continue
		}
		claimed := map[*row]bool{}
		for _, nr := range present {
			if fileExists(store.thumbPath(nr.thumbID)) {
				continue
			}
			var cands []*row
			for _, or := range gone {
				if !claimed[or] && fileExists(store.thumbPath(or.thumbID)) {
					cands = append(cands, or)
				}
			}
			if len(cands) > 1 {
				var same []*row
				for _, c := range cands {
					if c.base == nr.base {
						same = append(same, c)
					}
				}
				cands = same
			}
			if len(cands) != 1 {
				continue
			}
			if err := store.Rename(cands[0].thumbID, nr.thumbID); err != nil {
				return n, err
			}
			claimed[cands[0]] = true
			n++
		}
	}
	return n, nil
}
