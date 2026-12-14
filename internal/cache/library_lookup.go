package cache

import (
	"database/sql"
	"os"
	"time"

	"github.com/dns/photo-viewer/internal/scan"
)

// SizedPath is an indexed path with its cached quick hash ("" when unhashed).
type SizedPath struct {
	Path      string
	QuickHash string
}

// PathsBySize returns every indexed path of exactly size, with its cached
// quick hash.
func (i *Index) PathsBySize(size int64) ([]SizedPath, error) {
	rows, err := i.db.Query("SELECT path, COALESCE(quick_hash, '') FROM entries WHERE size = ?", size)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SizedPath
	for rows.Next() {
		var p SizedPath
		if err := rows.Scan(&p.Path, &p.QuickHash); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// QuickHash is the same digest cached in entries.quick_hash.
func QuickHash(path string, size int64) (string, error) { return quickHash(path, size) }

// SetProbedMediaDates persists probed metadata dates in one transaction.
func (i *Index) SetProbedMediaDates(dates map[string]time.Time) error {
	return setColumn(i, "media_date", dates, func(t time.Time) any { return t.Unix() })
}

// setColumn writes conv(vals[path]) into col of each path's row in one
// transaction; a path with no row updates nothing. col is a fixed column name,
// never user input.
func setColumn[T any](i *Index, col string, vals map[string]T, conv func(T) any) error {
	if len(vals) == 0 {
		return nil
	}
	tx, err := i.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare("UPDATE entries SET " + col + " = ? WHERE path = ?")
	if err != nil {
		return err
	}
	defer stmt.Close()
	for path, v := range vals {
		if _, err := stmt.Exec(conv(v), path); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Stamped is a value probed from a file together with the size and mtime the
// file had when it was read.
type Stamped[T any] struct {
	Value   T
	Size    int64
	ModTime time.Time
}

// StampOf returns the file's current size and mtime as a Stamped value.
func StampOf[T any](v T, info os.FileInfo) Stamped[T] {
	return Stamped[T]{Value: v, Size: info.Size(), ModTime: info.ModTime()}
}

// setColumnStamped is setColumn for values probed from the file: a row whose
// size or mtime no longer match the probed file's is left alone (CI-2). A
// rescan that saw the file change already NULLed the column, so the stale
// value would otherwise count as fresh for good.
func setColumnStamped[T any](i *Index, col string, vals map[string]Stamped[T], conv func(T) any) error {
	if len(vals) == 0 {
		return nil
	}
	tx, err := i.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare("UPDATE entries SET " + col + " = ? WHERE path = ? AND size = ? AND mtime = ?")
	if err != nil {
		return err
	}
	defer stmt.Close()
	for path, v := range vals {
		if _, err := stmt.Exec(conv(v.Value), path, v.Size, v.ModTime.Unix()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SetProbedMediaDatesStamped is SetProbedMediaDates guarded by each file's
// probed size and mtime (CI-2).
func (i *Index) SetProbedMediaDatesStamped(dates map[string]Stamped[time.Time]) error {
	return setColumnStamped(i, "media_date", dates, func(t time.Time) any { return t.Unix() })
}

// DatedEntry is an indexed entry with its probed media date.
type DatedEntry struct {
	Path         string
	Type         scan.MediaType
	Size         int64
	ModTime      time.Time
	MediaDate    time.Time
	HasMediaDate bool
	Favorite     bool
}

// ListMediaDates returns every entry ordered by path, with its media date when
// one was probed.
func (i *Index) ListMediaDates() ([]DatedEntry, error) {
	rows, err := i.db.Query("SELECT path, type, size, mtime, media_date, favorite FROM entries ORDER BY path")
	if err != nil {
		return nil, err
	}
	// Deferred so a Scan error (a NULL or mistyped column in a legacy or
	// hand-edited row) can't leak the rows: an open *sql.Rows pins a pooled
	// connection and its read snapshot, which stops WAL checkpoints (ML-08).
	defer rows.Close()
	var out []DatedEntry
	for rows.Next() {
		var e DatedEntry
		var mtime int64
		var mediaDate sql.NullInt64
		var fav int
		if err := rows.Scan(&e.Path, &e.Type, &e.Size, &mtime, &mediaDate, &fav); err != nil {
			return nil, err
		}
		e.ModTime = time.Unix(mtime, 0)
		if mediaDate.Valid {
			e.MediaDate = time.Unix(mediaDate.Int64, 0).Local()
			e.HasMediaDate = true
		}
		e.Favorite = fav != 0
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// CountMissingMediaDate counts the rows never probed for a media date.
func (i *Index) CountMissingMediaDate() (int, error) {
	var n int
	err := i.db.QueryRow("SELECT COUNT(*) FROM entries WHERE media_date IS NULL").Scan(&n)
	return n, err
}

// PathsMissingMediaDate returns up to limit paths never probed for a media
// date that sort after `after`, ordered by path: one keyset page, so the
// backfill holds one page at a time (ML-47), and a path whose probe failed
// (its media_date stays NULL) is not returned again by the next page.
func (i *Index) PathsMissingMediaDate(after string, limit int) ([]string, error) {
	return i.pathsWhereNull("media_date", after, limit)
}

// pathsWhereNull returns up to limit paths after `after` whose col is NULL,
// ordered by path. col is a fixed column name, never user input.
func (i *Index) pathsWhereNull(col, after string, limit int) ([]string, error) {
	rows, err := i.db.Query("SELECT path FROM entries WHERE "+col+" IS NULL AND path > ? ORDER BY path LIMIT ?", after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// MergeDuplicateInto carries a duplicate group's favorite flag and face
// decisions onto the copy that is kept (LIB-05). The copies hold identical
// bytes, so their tags match the survivor's faces; a tag the survivor already
// has for the same face is left on the deleted copy (the survivor's own
// decision wins).
func (i *Index) MergeDuplicateInto(survivor string, dups []string) error {
	tx, err := i.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, dup := range dups {
		var fav int
		err := tx.QueryRow("SELECT favorite FROM entries WHERE path = ?", dup).Scan(&fav)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if fav != 0 {
			if _, err := tx.Exec("UPDATE entries SET favorite = 1 WHERE path = ?", survivor); err != nil {
				return err
			}
			break
		}
	}

	boxes, err := faceBoxesTx(tx, survivor)
	if err != nil {
		return err
	}
	moved := false
	for _, dup := range dups {
		tags, err := faceTagsTx(tx, dup)
		if err != nil {
			return err
		}
		for _, t := range tags {
			covered := false
			for _, b := range boxes {
				if NBoxIoU(t.box, b) >= TagMinIoU {
					covered = true
					break
				}
			}
			if covered {
				continue
			}
			if _, err := tx.Exec("UPDATE face_tags SET path = ? WHERE id = ?", survivor, t.id); err != nil {
				return err
			}
			boxes = append(boxes, t.box)
			moved = true
		}
	}
	if moved {
		if err := linkTagsTx(tx, survivor); err != nil {
			return err
		}
		if err := rederivePathsTx(tx, survivor); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type taggedBox struct {
	id  int64
	box [4]float64
}

// faceBoxesTx returns path's tag boxes.
func faceBoxesTx(tx *sql.Tx, path string) ([][4]float64, error) {
	tags, err := faceTagsTx(tx, path)
	if err != nil {
		return nil, err
	}
	boxes := make([][4]float64, len(tags))
	for k, t := range tags {
		boxes[k] = t.box
	}
	return boxes, nil
}

// faceTagsTx returns path's face_tags rows ordered by id.
func faceTagsTx(tx *sql.Tx, path string) ([]taggedBox, error) {
	rows, err := tx.Query("SELECT id, nx, ny, nw, nh FROM face_tags WHERE path = ? ORDER BY id", path)
	if err != nil {
		return nil, err
	}
	var out []taggedBox
	for rows.Next() {
		var t taggedBox
		if err := rows.Scan(&t.id, &t.box[0], &t.box[1], &t.box[2], &t.box[3]); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	return out, rows.Close()
}
