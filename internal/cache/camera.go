package cache

// CameraCount is one camera model and how many indexed entries it shot.
type CameraCount struct {
	Model string
	Count int
}

// CameraCounts returns every known camera model with its entry count under
// the media filter, ordered by model. Rows never probed (NULL) and rows whose
// file names no model ("") are left out. The GROUP BY streams off
// idx_entries_camera (camera, type), filter included.
func (i *Index) CameraCounts(filter string, showRAW bool) ([]CameraCount, error) {
	q, args := cameraCountsQuery(filter, showRAW)
	rows, err := i.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CameraCount
	for rows.Next() {
		var c CameraCount
		if err := rows.Scan(&c.Model, &c.Count); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// cameraCountsQuery is CameraCounts' statement, shared with its plan test.
func cameraCountsQuery(filter string, showRAW bool) (string, []any) {
	typeWhere, args := typeFilterClause(filter, showRAW)
	return "SELECT camera, COUNT(*) FROM entries WHERE camera > ''" +
		typeWhere + " GROUP BY camera ORDER BY camera", args
}

// CountMissingCamera counts the rows never probed for a camera model.
func (i *Index) CountMissingCamera() (int, error) {
	var n int
	err := i.db.QueryRow("SELECT COUNT(*) FROM entries WHERE camera IS NULL").Scan(&n)
	return n, err
}

// PathsMissingCamera is PathsMissingMediaDate for the camera column: one
// keyset page of never-probed paths after `after`.
func (i *Index) PathsMissingCamera(after string, limit int) ([]string, error) {
	return i.pathsWhereNull("camera", after, limit)
}

// SetCameras persists probed camera models ("" = the file names none) in one
// transaction.
func (i *Index) SetCameras(models map[string]string) error {
	return setColumn(i, "camera", models, func(m string) any { return m })
}

// SetCamerasStamped is SetCameras guarded by each file's probed size and mtime
// (CI-2): a row the rescan saw change keeps its NULL.
func (i *Index) SetCamerasStamped(models map[string]Stamped[string]) error {
	return setColumnStamped(i, "camera", models, func(m string) any { return m })
}
