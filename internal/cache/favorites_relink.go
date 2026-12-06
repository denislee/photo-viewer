package cache

import "path/filepath"

// RelinkMovedFavorites carries the favorite flag across moves the index was never
// told about (pv-organize, a file manager, rsync): the old row keeps favorite = 1 at a
// path that no longer exists while the file's new path is indexed as a fresh,
// un-favorited row. For every favorite whose file is gone (exists(path) false) it
// looks for the one non-favorite row of the same type, size and mtime whose file does
// exist; when several match it keeps only those with the same base name, and it skips
// the favorite unless exactly one candidate remains. The flag moves in one transaction
// per favorite. A favorite whose candidates are also missing (an unmounted drive) is
// left alone, so nothing is lost while the library is offline. Returns how many
// favorites were relinked.
func (i *Index) RelinkMovedFavorites(exists func(path string) bool) (int, error) {
	type favoriteRow struct {
		path  string
		typ   int
		size  int64
		mtime int64
	}

	rows, err := i.db.Query("SELECT path, type, size, mtime FROM entries WHERE favorite = 1")
	if err != nil {
		return 0, err
	}
	var favorites []favoriteRow
	for rows.Next() {
		var f favoriteRow
		if err := rows.Scan(&f.path, &f.typ, &f.size, &f.mtime); err != nil {
			rows.Close()
			return 0, err
		}
		favorites = append(favorites, f)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	// One candidate is never given to two favorites in a run.
	claimed := map[string]bool{}
	n := 0
	for _, f := range favorites {
		if exists(f.path) {
			continue
		}
		candidates, err := i.relinkCandidates(f.path, f.typ, f.size, f.mtime, claimed, exists)
		if err != nil {
			return n, err
		}
		if len(candidates) != 1 {
			continue
		}
		newPath := candidates[0]
		if err := i.moveFavorite(f.path, newPath); err != nil {
			return n, err
		}
		claimed[newPath] = true
		n++
	}
	return n, nil
}

// relinkCandidates returns the existing, unclaimed rows that match the missing
// favorite's type, size and mtime. When more than one matches, only the ones
// sharing the favorite's base name survive — a move within the library keeps
// the name, so the others are unrelated files that happen to be identical.
func (i *Index) relinkCandidates(oldPath string, typ int, size, mtime int64, claimed map[string]bool, exists func(path string) bool) ([]string, error) {
	rows, err := i.db.Query(
		"SELECT path FROM entries WHERE favorite = 0 AND type = ? AND size = ? AND mtime = ? AND path != ?",
		typ, size, mtime, oldPath,
	)
	if err != nil {
		return nil, err
	}
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return nil, err
		}
		if claimed[p] || !exists(p) {
			continue
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	if len(out) > 1 {
		base := filepath.Base(oldPath)
		var sameBase []string
		for _, p := range out {
			if filepath.Base(p) == base {
				sameBase = append(sameBase, p)
			}
		}
		out = sameBase
	}
	return out, nil
}

// moveFavorite moves the favorite flag from oldPath to newPath in one
// transaction, so the flag never exists on both rows or on neither.
func (i *Index) moveFavorite(oldPath, newPath string) error {
	tx, err := i.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("UPDATE entries SET favorite = 1 WHERE path = ?", newPath); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE entries SET favorite = 0 WHERE path = ?", oldPath); err != nil {
		return err
	}
	return tx.Commit()
}
