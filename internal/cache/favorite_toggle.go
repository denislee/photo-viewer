package cache

// ToggleFavorite flips path's favorite flag in one statement and returns the
// new state (WS-4). A read-then-SetFavorite toggle loses one of two concurrent
// presses (both read 0, both write 1); the single UPDATE … RETURNING cannot.
// A path with no row reports sql.ErrNoRows, like SetFavorite.
func (i *Index) ToggleFavorite(path string) (bool, error) {
	var v int
	err := i.db.QueryRow(
		"UPDATE entries SET favorite = 1 - favorite WHERE path = ? RETURNING favorite", path,
	).Scan(&v)
	if err != nil {
		return false, err // sql.ErrNoRows when no row matched
	}
	return v != 0, nil
}
