package cache

import (
	"crypto/sha1"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// People and face tags: the durable, user-owned layer of the face data
// (schema v9, see migrateV9). Every write here runs in one transaction and
// leaves faces.person_id / faces.assign consistent with the derivation rule:
//
//  1. a face with a linked confirmed tag is that person (assign 'user');
//  2. a face with a linked ignored tag is nobody (assign 'ignored');
//  3. otherwise it follows its cluster's person (assign 'cluster'), unless the
//     face has a linked rejection of exactly that person, then nobody.
//
// Callers that also hold an in-memory cluster cache (face.Pipeline) must run
// these through Pipeline.Mutate so the cache is dropped afterwards.

// Verdict is a user decision about one face.
type Verdict string

const (
	VerdictConfirmed Verdict = "confirmed" // "this is P"
	VerdictRejected  Verdict = "rejected"  // "this is NOT P"
	VerdictIgnored   Verdict = "ignored"   // "not a face / don't care"
	// VerdictNone clears the face's confirmed/ignored decision (rejections
	// stay). It is never stored.
	VerdictNone Verdict = ""
)

// Face assignment states (faces.assign).
const (
	AssignCluster = "cluster"
	AssignUser    = "user"
	AssignIgnored = "ignored"
)

// ErrNameExists is returned by CreatePerson/RenamePerson when another person
// already has the name (case-insensitive). ID is that person, so the UI can
// offer to merge instead.
type ErrNameExists struct {
	ID   int64
	Name string
}

func (e *ErrNameExists) Error() string {
	return fmt.Sprintf("a person named %q already exists", e.Name)
}

// ErrEmptyName rejects blank person names.
var ErrEmptyName = errors.New("person name is empty")

// Person is one row of the people overview.
type Person struct {
	ID     int64
	Name   string
	Hidden bool
	Photos int // distinct files with at least one face of this person
	Faces  int
	// Cover is the face shown as the avatar: the user-chosen cover when it
	// still resolves, else the best face available. ID == 0 when none.
	Cover Face
}

// Group is an unnamed cluster (face_clusters.person_id IS NULL).
type Group struct {
	ClusterID int64
	Faces     int
	Photos    int
	Sample    Face
}

// FaceInfo is a face plus the identity and ordering data the UI needs.
type FaceInfo struct {
	Face
	PersonName string
	// Dist is the squared-Euclidean distance to the centroid of the set it
	// was listed from (FacesOfPerson/FacesOfCluster); 0 elsewhere.
	Dist float64
}

// FaceOrder selects how FacesOfPerson/FacesOfCluster sort their result.
type FaceOrder int

const (
	// OrderOutlierFirst sorts by distance from the centroid, farthest first:
	// wrong faces are the outliers, so they land in the first row.
	OrderOutlierFirst FaceOrder = iota
	// OrderPath sorts by file path, then face id.
	OrderPath
)

// faceCols is the column list scanFace reads.
const faceCols = `f.id, f.path, f.thumb_mtime, f.bbox_x, f.bbox_y, f.bbox_w, f.bbox_h,
	f.embedding, f.cluster_id, f.person_id, f.assign, f.quality,
	f.nx, f.ny, f.nw, f.nh`

// faceColsLite is faceCols without the embedding (UI-09): display paths
// (avatars, the viewer's boxes, group samples, covers) never use it, and
// decoding 512 bytes per row was most of their cost. Rows read through it
// have a nil Embedding.
const faceColsLite = `f.id, f.path, f.thumb_mtime, f.bbox_x, f.bbox_y, f.bbox_w, f.bbox_h,
	NULL, f.cluster_id, f.person_id, f.assign, f.quality,
	f.nx, f.ny, f.nw, f.nh`

func scanFace(r rowScanner, f *Face) error {
	var blob []byte
	var q, nx, ny, nw, nh sql.NullFloat64
	if err := r.Scan(&f.ID, &f.Path, &f.ThumbMtime, &f.BBox[0], &f.BBox[1], &f.BBox[2], &f.BBox[3],
		&blob, &f.ClusterID, &f.PersonID, &f.Assign, &q, &nx, &ny, &nw, &nh); err != nil {
		return err
	}
	if blob != nil {
		f.Embedding = DecodeEmbedding(blob)
	}
	f.Quality = q.Float64
	if nx.Valid && ny.Valid && nw.Valid && nh.Valid {
		f.NBox = [4]float64{nx.Float64, ny.Float64, nw.Float64, nh.Float64}
	} else {
		f.NBox = NoNBox
	}
	return nil
}

func normName(name string) string { return strings.Join(strings.Fields(name), " ") }

// personByNameTx returns the id of the person called name (case-insensitive).
func personByNameTx(q interface {
	QueryRow(string, ...any) *sql.Row
}, name string) (int64, bool) {
	var id int64
	if err := q.QueryRow("SELECT id FROM people WHERE name = ? COLLATE NOCASE", name).Scan(&id); err != nil {
		return 0, false
	}
	return id, true
}

// CreatePerson adds a person. A taken name returns *ErrNameExists.
func (i *Index) CreatePerson(name string) (int64, error) {
	name = normName(name)
	if name == "" {
		return 0, ErrEmptyName
	}
	if id, ok := personByNameTx(i.db, name); ok {
		return 0, &ErrNameExists{ID: id, Name: name}
	}
	res, err := i.db.Exec("INSERT INTO people (name, created_at) VALUES (?, ?)", name, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// PersonByName returns the person called name (case-insensitive).
func (i *Index) PersonByName(name string) (int64, bool) {
	return personByNameTx(i.db, normName(name))
}

// PersonName returns a person's name.
func (i *Index) PersonName(id int64) (string, bool) {
	var n string
	if err := i.db.QueryRow("SELECT name FROM people WHERE id = ?", id).Scan(&n); err != nil {
		return "", false
	}
	return n, true
}

// RenamePerson renames a person. A name held by a different person returns
// *ErrNameExists (call MergePeople to combine them); a case-only change of
// the person's own name is allowed.
func (i *Index) RenamePerson(id int64, name string) (*Undo, error) {
	name = normName(name)
	if name == "" {
		return nil, ErrEmptyName
	}
	if other, ok := personByNameTx(i.db, name); ok && other != id {
		return nil, &ErrNameExists{ID: other, Name: name}
	}
	return i.peopleTx("Rename person", func(tx *sql.Tx, u *undoBuilder) error {
		if err := u.person(tx, id); err != nil {
			return err
		}
		_, err := tx.Exec("UPDATE people SET name = ? WHERE id = ?", name, id)
		return err
	})
}

// HidePerson sets the "don't show in People" flag.
func (i *Index) HidePerson(id int64, hidden bool) (*Undo, error) {
	return i.peopleTx("Hide person", func(tx *sql.Tx, u *undoBuilder) error {
		if err := u.person(tx, id); err != nil {
			return err
		}
		_, err := tx.Exec("UPDATE people SET hidden = ? WHERE id = ?", boolInt(hidden), id)
		return err
	})
}

// SetCover makes faceID the avatar of personID. The cover is stored by its
// durable key (path + normalised bbox), so it survives re-detection.
func (i *Index) SetCover(personID, faceID int64) (*Undo, error) {
	return i.peopleTx("Set cover", func(tx *sql.Tx, u *undoBuilder) error {
		if err := u.person(tx, personID); err != nil {
			return err
		}
		f, err := faceTx(tx, faceID)
		if err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE people SET cover_path = ?, cover_bbox = ? WHERE id = ?",
			f.Path, formatNBox(f.NBox), personID)
		return err
	})
}

// MergePeople folds src into dst: every cluster and tag of src moves to dst
// and src is deleted. A rejection of src on a face dst has confirmed is
// dropped (they are now the same person, so the two decisions conflict).
func (i *Index) MergePeople(srcID, dstID int64) (*Undo, error) {
	if srcID == dstID {
		return nil, nil
	}
	return i.peopleTx("Merge people", func(tx *sql.Tx, u *undoBuilder) error {
		if err := u.person(tx, srcID); err != nil {
			return err
		}
		if err := u.person(tx, dstID); err != nil {
			return err
		}
		if err := u.clustersWhere(tx, "person_id IN (?, ?)", srcID, dstID); err != nil {
			return err
		}
		if err := u.tagPathsWhere(tx, "person_id IN (?, ?)", srcID, dstID); err != nil {
			return err
		}
		for _, q := range []string{
			"UPDATE face_clusters SET person_id = ? WHERE person_id = ?",
			"UPDATE face_tags SET person_id = ? WHERE person_id = ?",
			"UPDATE faces SET person_id = ? WHERE person_id = ?",
			"UPDATE person_anchors SET person_id = ? WHERE person_id = ?",
		} {
			if _, err := tx.Exec(q, dstID, srcID); err != nil {
				return err
			}
		}
		// Drop rejections of dst on faces that also carry a confirmed(dst).
		if _, err := tx.Exec(`DELETE FROM face_tags WHERE verdict = 'rejected' AND person_id = ?
			AND id IN (SELECT l.tag_id FROM face_tag_links l WHERE l.face_id IN (
				SELECT l2.face_id FROM face_tag_links l2 JOIN face_tags t2 ON t2.id = l2.tag_id
				WHERE t2.verdict = 'confirmed' AND t2.person_id = ?))`, dstID, dstID); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE people SET
				cover_path = COALESCE(cover_path, (SELECT cover_path FROM people WHERE id = ?)),
				cover_bbox = COALESCE(cover_bbox, (SELECT cover_bbox FROM people WHERE id = ?))
			WHERE id = ?`, srcID, srcID, dstID); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM people WHERE id = ?", srcID); err != nil {
			return err
		}
		// The clusters and tag paths recorded above are the whole scope
		// (FR-08): no face can change identity outside them.
		return nil
	})
}

// DeletePerson removes a person and every tag naming them; their clusters go
// back to unnamed.
func (i *Index) DeletePerson(id int64) (*Undo, error) {
	return i.peopleTx("Delete person", func(tx *sql.Tx, u *undoBuilder) error {
		if err := u.person(tx, id); err != nil {
			return err
		}
		if err := u.clustersWhere(tx, "person_id = ?", id); err != nil {
			return err
		}
		if err := u.tagPathsWhere(tx, "person_id = ?", id); err != nil {
			return err
		}
		for _, q := range []string{
			"UPDATE face_clusters SET person_id = NULL WHERE person_id = ?",
			"DELETE FROM face_tags WHERE person_id = ?",
			"DELETE FROM person_anchors WHERE person_id = ?",
			"DELETE FROM people WHERE id = ?",
		} {
			if _, err := tx.Exec(q, id); err != nil {
				return err
			}
		}
		// The clusters and tag paths recorded above are the whole scope
		// (FR-08): no face can change identity outside them.
		return nil
	})
}

// AssignClusterToPerson names a group: the cluster's faces that follow their
// cluster now resolve to personID (0 unnames it). It deliberately does not
// confirm the faces — they stay attributed, not confirmed, so a regroup can
// still move them.
func (i *Index) AssignClusterToPerson(clusterID, personID int64) (*Undo, error) {
	return i.peopleTx("Name group", func(tx *sql.Tx, u *undoBuilder) error {
		if err := u.clustersWhere(tx, "id = ?", clusterID); err != nil {
			return err
		}
		var pid any
		if personID > 0 {
			pid = personID
		}
		if _, err := tx.Exec("UPDATE face_clusters SET person_id = ? WHERE id = ?", pid, clusterID); err != nil {
			return err
		}
		u.affectClusters(clusterID)
		return nil
	})
}

// NamePersonFromCluster is the "type a name on a group" action: an existing
// name (case-insensitive) assigns the cluster to that person, a new one
// creates the person first. Returns the person id.
func (i *Index) NamePersonFromCluster(clusterID int64, name string) (int64, *Undo, error) {
	name = normName(name)
	if name == "" {
		return 0, nil, ErrEmptyName
	}
	var pid int64
	u, err := i.peopleTx("Name group", func(tx *sql.Tx, u *undoBuilder) error {
		if id, ok := personByNameTx(tx, name); ok {
			pid = id
		} else {
			res, err := tx.Exec("INSERT INTO people (name, created_at) VALUES (?, ?)", name, time.Now().Unix())
			if err != nil {
				return err
			}
			if pid, err = res.LastInsertId(); err != nil {
				return err
			}
			u.created = append(u.created, pid)
		}
		if err := u.clustersWhere(tx, "id = ?", clusterID); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE face_clusters SET person_id = ? WHERE id = ?", pid, clusterID); err != nil {
			return err
		}
		u.affectClusters(clusterID)
		return nil
	})
	return pid, u, err
}

// TagFaces records one user decision for each face. personID is required for
// confirmed/rejected and ignored otherwise.
//
//   - confirmed(P): replaces the face's confirmed/ignored decision and drops a
//     rejection of P.
//   - rejected(P): drops a confirmed(P) and adds the rejection.
//   - ignored: replaces the confirmed/ignored decision (rejections stay).
//   - VerdictNone: drops the confirmed/ignored decision.
func (i *Index) TagFaces(faceIDs []int64, verdict Verdict, personID int64) (*Undo, error) {
	switch verdict {
	case VerdictConfirmed, VerdictRejected:
		if personID <= 0 {
			return nil, fmt.Errorf("TagFaces(%s): person id required", verdict)
		}
	case VerdictIgnored, VerdictNone:
		personID = 0
	default:
		return nil, fmt.Errorf("TagFaces: unknown verdict %q", verdict)
	}
	label := map[Verdict]string{
		VerdictConfirmed: "Confirm", VerdictRejected: "Not this person",
		VerdictIgnored: "Ignore", VerdictNone: "Clear decision",
	}[verdict]
	return i.peopleTx(label, func(tx *sql.Tx, u *undoBuilder) error {
		now := time.Now().UnixNano()
		for _, id := range faceIDs {
			f, err := faceTx(tx, id)
			if err != nil {
				return err
			}
			if err := u.tagPath(tx, f.Path); err != nil {
				return err
			}
			// Existing tags currently attached to this face.
			var drop string
			var args []any
			switch verdict {
			case VerdictConfirmed:
				drop = "(t.verdict IN ('confirmed','ignored') OR (t.verdict = 'rejected' AND t.person_id = ?))"
				args = []any{personID}
			case VerdictRejected:
				drop = "(t.person_id = ? AND t.verdict IN ('confirmed','rejected'))"
				args = []any{personID}
			default:
				drop = "t.verdict IN ('confirmed','ignored')"
			}
			if _, err := tx.Exec(`DELETE FROM face_tags WHERE id IN (
					SELECT t.id FROM face_tags t JOIN face_tag_links l ON l.tag_id = t.id
					WHERE l.face_id = ? AND `+drop+`)`, append([]any{id}, args...)...); err != nil {
				return err
			}
			if verdict == VerdictNone {
				continue
			}
			var pid any
			if personID > 0 {
				pid = personID
			}
			res, err := tx.Exec(`INSERT INTO face_tags (path, nx, ny, nw, nh, embedding, verdict, person_id, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				f.Path, f.NBox[0], f.NBox[1], f.NBox[2], f.NBox[3], EncodeEmbedding(f.Embedding),
				string(verdict), pid, now)
			if err != nil {
				return err
			}
			tagID, err := res.LastInsertId()
			if err != nil {
				return err
			}
			// Link directly: the tag was made from this exact face, so it
			// must not be left to the matcher (two near-identical faces in one
			// photo could otherwise swap).
			if _, err := tx.Exec("INSERT OR IGNORE INTO face_tag_links (face_id, tag_id) VALUES (?, ?)", id, tagID); err != nil {
				return err
			}
			now++
		}
		return nil
	})
}

// faceTx loads one face row.
func faceTx(tx *sql.Tx, id int64) (Face, error) {
	var f Face
	err := scanFace(tx.QueryRow("SELECT "+faceCols+" FROM faces f WHERE f.id = ?", id), &f)
	if err == sql.ErrNoRows {
		return f, fmt.Errorf("face %d not found", id)
	}
	return f, err
}

// Face returns one face row.
func (i *Index) Face(id int64) (Face, bool) {
	var f Face
	if err := scanFace(i.db.QueryRow("SELECT "+faceCols+" FROM faces f WHERE f.id = ?", id), &f); err != nil {
		return Face{}, false
	}
	return f, true
}

// FaceLite is Face without the embedding, for display paths.
func (i *Index) FaceLite(id int64) (Face, bool) {
	var f Face
	if err := scanFace(i.db.QueryRow("SELECT "+faceColsLite+" FROM faces f WHERE f.id = ?", id), &f); err != nil {
		return Face{}, false
	}
	return f, true
}

// execer is the Exec of a *sql.DB or *sql.Tx.
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// rederiveTx recomputes person_id/assign from links and clusters (see the
// file comment for the rule) for the faces matching where (a condition on
// faces' own columns, "" for all of them). Each tag lookup runs once per row
// and only rows whose identity actually changes are written (FR-08), so an
// unchanged scope costs reads, not WAL. It returns the rows written.
func rederiveTx(db execer, where string, args ...any) (int64, error) {
	if where == "" {
		where = "1"
	}
	res, err := db.Exec(`WITH d AS (
		SELECT f.id AS id,
			EXISTS (SELECT 1 FROM face_tag_links l JOIN face_tags t ON t.id = l.tag_id
				WHERE l.face_id = f.id AND t.verdict = 'confirmed') AS hc,
			(SELECT t.person_id FROM face_tag_links l JOIN face_tags t ON t.id = l.tag_id
				WHERE l.face_id = f.id AND t.verdict = 'confirmed'
				ORDER BY t.updated_at DESC, t.id DESC LIMIT 1) AS cp,
			EXISTS (SELECT 1 FROM face_tag_links l JOIN face_tags t ON t.id = l.tag_id
				WHERE l.face_id = f.id AND t.verdict = 'ignored') AS ig,
			(SELECT c.person_id FROM face_clusters c WHERE c.id = f.cluster_id
				AND NOT EXISTS (SELECT 1 FROM face_tag_links l JOIN face_tags t ON t.id = l.tag_id
					WHERE l.face_id = f.id AND t.verdict = 'rejected' AND t.person_id = c.person_id)) AS clp
		FROM faces f WHERE `+where+`)
	UPDATE faces SET assign = n.a, person_id = n.p
	FROM (SELECT id,
			CASE WHEN hc THEN 'user' WHEN ig THEN 'ignored' ELSE 'cluster' END AS a,
			CASE WHEN hc THEN cp WHEN ig THEN NULL ELSE clp END AS p
		FROM d) n
	WHERE n.id = faces.id AND (faces.assign IS NOT n.a OR faces.person_id IS NOT n.p)`, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// rederivePathsTx re-derives every face of the given paths.
func rederivePathsTx(tx *sql.Tx, paths ...string) error {
	for _, p := range paths {
		if _, err := rederiveTx(tx, "path = ?", p); err != nil {
			return err
		}
	}
	return nil
}

// rederiveClustersTx re-derives every face of the given clusters.
func rederiveClustersTx(tx *sql.Tx, ids ...int64) error {
	for _, id := range ids {
		if _, err := rederiveTx(tx, "cluster_id = ?", id); err != nil {
			return err
		}
	}
	return nil
}

// rederiveFacesTx re-derives the given faces.
func rederiveFacesTx(tx *sql.Tx, ids ...int64) error {
	for _, id := range ids {
		if _, err := rederiveTx(tx, "id = ?", id); err != nil {
			return err
		}
	}
	return nil
}

// RederiveAll recomputes every face's identity and returns how many rows
// changed. Every scoped op must leave it at 0 (the scope-completeness check
// the people tests run).
func (i *Index) RederiveAll() (int64, error) {
	return rederiveTx(i.db, "")
}

// ListPeople returns every person with photo/face counts and a cover face,
// sorted by photo count (descending), then name.
func (i *Index) ListPeople() ([]Person, error) { return i.listPeople(true) }

// ListVisiblePeople is ListPeople without the hidden people, whose covers it
// never resolves (the web /people page).
func (i *Index) ListVisiblePeople() ([]Person, error) { return i.listPeople(false) }

func (i *Index) listPeople(withHidden bool) ([]Person, error) {
	where := ""
	if !withHidden {
		where = "WHERE p.hidden = 0"
	}
	rows, err := i.db.Query(`
		SELECT p.id, p.name, p.hidden, p.cover_bbox, COALESCE(s.photos, 0), COALESCE(s.faces, 0)
		FROM people p
		LEFT JOIN (SELECT person_id, COUNT(DISTINCT path) AS photos, COUNT(*) AS faces
			FROM faces WHERE person_id IS NOT NULL GROUP BY person_id) s ON s.person_id = p.id
		` + where + `
		ORDER BY 5 DESC, p.name COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Person
	boxes := map[int64]sql.NullString{}
	for rows.Next() {
		var p Person
		var hidden int
		var box sql.NullString
		if err := rows.Scan(&p.ID, &p.Name, &hidden, &box, &p.Photos, &p.Faces); err != nil {
			return nil, err
		}
		p.Hidden = hidden != 0
		boxes[p.ID] = box
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	covers, err := i.coverFaces(boxes)
	if err != nil {
		return nil, err
	}
	for k := range out {
		out[k].Cover = covers[out[k].ID]
	}
	return out, nil
}

// prefixScanner hands scanFace the face columns of a row that starts with
// extra columns (scanned into pre).
type prefixScanner struct {
	rows *sql.Rows
	pre  []any
}

func (s prefixScanner) Scan(dest ...any) error {
	return s.rows.Scan(append(append([]any(nil), s.pre...), dest...)...)
}

// coverFaces resolves the avatars of the given people (person id → stored
// cover_bbox) in two statements instead of one or two per person (UI-07):
// the stored cover when a face of the person on cover_path still matches it
// (best box overlap), else the most recently confirmed face, else the
// highest-quality face. People without faces get no entry.
func (i *Index) coverFaces(boxes map[int64]sql.NullString) (map[int64]Face, error) {
	out := make(map[int64]Face, len(boxes))
	if len(boxes) == 0 {
		return out, nil
	}
	rows, err := i.db.Query(`SELECT f.person_id, ` + faceColsLite + `
		FROM people p JOIN faces f ON f.path = p.cover_path AND f.person_id = p.id
		WHERE p.cover_path IS NOT NULL ORDER BY f.person_id, f.id`)
	if err != nil {
		return nil, err
	}
	bestIoU := map[int64]float64{}
	for rows.Next() {
		var pid int64
		var f Face
		if err := scanFace(prefixScanner{rows, []any{&pid}}, &f); err != nil {
			rows.Close()
			return nil, err
		}
		box, wanted := boxes[pid]
		if !wanted {
			continue
		}
		score := 0.0
		if want, ok := parseNBox(box.String); box.Valid && ok {
			score = NBoxIoU(f.NBox, want)
		}
		if best, seen := bestIoU[pid]; !seen || score > best {
			bestIoU[pid] = score
			out[pid] = f
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var missing []any
	for pid := range boxes {
		if _, ok := out[pid]; !ok {
			missing = append(missing, pid)
		}
	}
	const chunk = 500
	for len(missing) > 0 {
		n := min(len(missing), chunk)
		ids := missing[:n]
		missing = missing[n:]
		rows, err := i.db.Query(`SELECT * FROM (
			SELECT f.person_id, `+faceColsLite+`,
				ROW_NUMBER() OVER (PARTITION BY f.person_id ORDER BY
					t.updated_at IS NULL, t.updated_at DESC, f.quality IS NULL, f.quality DESC, f.id) AS rn
			FROM faces f
			LEFT JOIN face_tag_links l ON l.face_id = f.id
			LEFT JOIN face_tags t ON t.id = l.tag_id AND t.verdict = 'confirmed'
			WHERE f.person_id IN (?`+strings.Repeat(", ?", len(ids)-1)+`)
		) WHERE rn = 1`, ids...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var pid, rn int64
			var f Face
			sc := prefixScanner{rows, []any{&pid}}
			if err := scanFace(scanWithSuffix{sc, &rn}, &f); err != nil {
				rows.Close()
				return nil, err
			}
			out[pid] = f
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// scanWithSuffix appends one trailing column (the window's row number).
type scanWithSuffix struct {
	inner  prefixScanner
	suffix any
}

func (s scanWithSuffix) Scan(dest ...any) error {
	return s.inner.Scan(append(dest, s.suffix)...)
}

// ListGroups returns the unnamed clusters (person_id IS NULL) with at least
// minFaces clusterable faces, largest first, each with its sample face (the
// stored sample while it is still in the group, else the group's best
// face). One statement for every group and its sample (FR-07), not one
// lookup per group; the samples come without embeddings.
func (i *Index) ListGroups(minFaces int) ([]Group, error) {
	rows, err := i.db.Query(`
		SELECT g.id, g.n, g.photos, `+faceColsLite+`
		FROM (SELECT c.id AS id, COUNT(f.id) AS n, COUNT(DISTINCT f.path) AS photos,
				COALESCE(c.sample_face_id, MIN(f.id)) AS sid
			FROM face_clusters c JOIN faces f ON f.cluster_id = c.id AND f.assign = 'cluster' AND f.person_id IS NULL
			WHERE c.person_id IS NULL
			GROUP BY c.id HAVING COUNT(f.id) >= ?) g
		LEFT JOIN faces f ON f.id = COALESCE(
			(SELECT x.id FROM faces x WHERE x.id = g.sid AND x.cluster_id = g.id),
			-- sample_face_id went stale (that face moved or was re-detected)
			(SELECT x.id FROM faces x WHERE x.cluster_id = g.id
				ORDER BY x.quality IS NULL, x.quality DESC, x.id LIMIT 1))
		ORDER BY g.n DESC, g.id`, max(minFaces, 1))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Group
	for rows.Next() {
		var g Group
		var sid sql.NullInt64
		var path sql.NullString
		var tm, bx, by, bw, bh sql.NullInt64
		var emb []byte
		var q, nx, ny, nw, nh sql.NullFloat64
		var cl, pid sql.NullInt64
		var assign sql.NullString
		if err := rows.Scan(&g.ClusterID, &g.Faces, &g.Photos, &sid, &path, &tm, &bx, &by, &bw, &bh,
			&emb, &cl, &pid, &assign, &q, &nx, &ny, &nw, &nh); err != nil {
			return nil, err
		}
		if sid.Valid {
			f := &g.Sample
			f.ID, f.Path, f.ThumbMtime = sid.Int64, path.String, tm.Int64
			f.BBox = [4]int{int(bx.Int64), int(by.Int64), int(bw.Int64), int(bh.Int64)}
			f.ClusterID, f.PersonID, f.Assign, f.Quality = cl, pid, assign.String, q.Float64
			f.NBox = NoNBox
			if nx.Valid && ny.Valid && nw.Valid && nh.Valid {
				f.NBox = [4]float64{nx.Float64, ny.Float64, nw.Float64, nh.Float64}
			}
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// CountGroups returns how many unnamed groups have at least minFaces faces.
func (i *Index) CountGroups(minFaces int) int {
	var n int
	_ = i.db.QueryRow(`SELECT COUNT(*) FROM (SELECT c.id FROM face_clusters c
		JOIN faces f ON f.cluster_id = c.id AND f.assign = 'cluster' AND f.person_id IS NULL
		WHERE c.person_id IS NULL GROUP BY c.id HAVING COUNT(f.id) >= ?)`, max(minFaces, 1)).Scan(&n)
	return n
}

// CountPeople returns the number of visible (not hidden) people.
func (i *Index) CountPeople() int {
	var n int
	_ = i.db.QueryRow("SELECT COUNT(*) FROM people WHERE hidden = 0").Scan(&n)
	return n
}

func (i *Index) queryFaceInfos(q string, args ...any) ([]FaceInfo, error) {
	rows, err := i.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FaceInfo
	for rows.Next() {
		var fi FaceInfo
		var blob []byte
		var qual, nx, ny, nw, nh sql.NullFloat64
		var name sql.NullString
		f := &fi.Face
		if err := rows.Scan(&f.ID, &f.Path, &f.ThumbMtime, &f.BBox[0], &f.BBox[1], &f.BBox[2], &f.BBox[3],
			&blob, &f.ClusterID, &f.PersonID, &f.Assign, &qual, &nx, &ny, &nw, &nh, &name); err != nil {
			return nil, err
		}
		if blob != nil {
			f.Embedding = DecodeEmbedding(blob)
		}
		f.Quality = qual.Float64
		if nx.Valid && ny.Valid && nw.Valid && nh.Valid {
			f.NBox = [4]float64{nx.Float64, ny.Float64, nw.Float64, nh.Float64}
		} else {
			f.NBox = NoNBox
		}
		fi.PersonName = name.String
		out = append(out, fi)
	}
	return out, rows.Err()
}

const faceInfoSelect = "SELECT " + faceCols + ", p.name FROM faces f LEFT JOIN people p ON p.id = f.person_id "

// faceInfoSelectLite is faceInfoSelect without the embedding (UI-09).
const faceInfoSelectLite = "SELECT " + faceColsLite + ", p.name FROM faces f LEFT JOIN people p ON p.id = f.person_id "

// FacesOfPerson lists a person's faces with their distance to the person's
// centroid (the mean of those faces' embeddings). The embeddings are read
// to compute Dist and then dropped: the rows come back with a nil Embedding.
func (i *Index) FacesOfPerson(personID int64, order FaceOrder) ([]FaceInfo, error) {
	fs, err := i.queryFaceInfos(faceInfoSelect+"WHERE f.person_id = ?", personID)
	if err != nil {
		return nil, err
	}
	return dropEmbeddings(orderFaces(fs, meanEmbedding(fs), order)), nil
}

// dropEmbeddings nils every row's Embedding once the distances are
// computed (ML-10). Callers keep these lists for as long as a view shows
// them (the People snapshot, the Review overlay) and none of them reads the
// 128 floats, which are most of a FaceInfo's size.
func dropEmbeddings(fs []FaceInfo) []FaceInfo {
	for k := range fs {
		fs[k].Embedding = nil
	}
	return fs
}

// FacesOfCluster lists the faces of a cluster that follow it (not ignored,
// not resolved elsewhere), with their distance to the stored centroid.
// Like FacesOfPerson, the rows come back with a nil Embedding.
func (i *Index) FacesOfCluster(clusterID int64, order FaceOrder) ([]FaceInfo, error) {
	fs, err := i.queryFaceInfos(faceInfoSelect+"WHERE f.cluster_id = ? AND f.assign = 'cluster'", clusterID)
	if err != nil {
		return nil, err
	}
	var blob []byte
	_ = i.db.QueryRow("SELECT centroid FROM face_clusters WHERE id = ?", clusterID).Scan(&blob)
	c := DecodeEmbedding(blob)
	if len(fs) > 0 && len(c) != len(fs[0].Embedding) {
		c = meanEmbedding(fs)
	}
	return dropEmbeddings(orderFaces(fs, c, order)), nil
}

// FacesInPhoto lists every face detected in path (ignored ones included, so
// the viewer can still show and un-ignore them), left to right.
func (i *Index) FacesInPhoto(path string) ([]FaceInfo, error) {
	fs, err := i.queryFaceInfos(faceInfoSelectLite+"WHERE f.path = ?", path)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(fs, func(a, b int) bool { return fs[a].BBox[0] < fs[b].BBox[0] })
	return fs, nil
}

// PeopleInPhoto returns the distinct names of the people in path.
func (i *Index) PeopleInPhoto(path string) []Person {
	rows, err := i.db.Query(`SELECT DISTINCT p.id, p.name FROM faces f JOIN people p ON p.id = f.person_id
		WHERE f.path = ? ORDER BY p.name COLLATE NOCASE`, path)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []Person
	for rows.Next() {
		var p Person
		if rows.Scan(&p.ID, &p.Name) == nil {
			out = append(out, p)
		}
	}
	if rows.Err() != nil {
		return nil
	}
	return out
}

func meanEmbedding(fs []FaceInfo) []float32 {
	if len(fs) == 0 {
		return nil
	}
	n := len(fs[0].Embedding)
	sum := make([]float64, n)
	cnt := 0
	for _, f := range fs {
		if len(f.Embedding) != n {
			continue
		}
		for k, v := range f.Embedding {
			sum[k] += float64(v)
		}
		cnt++
	}
	out := make([]float32, n)
	for k := range sum {
		out[k] = float32(sum[k] / float64(max(cnt, 1)))
	}
	return out
}

func orderFaces(fs []FaceInfo, centroid []float32, order FaceOrder) []FaceInfo {
	for k := range fs {
		fs[k].Dist = sqDist(fs[k].Embedding, centroid)
	}
	switch order {
	case OrderOutlierFirst:
		sort.SliceStable(fs, func(a, b int) bool {
			if fs[a].Dist != fs[b].Dist {
				return fs[a].Dist > fs[b].Dist
			}
			return fs[a].ID < fs[b].ID
		})
	default:
		sort.SliceStable(fs, func(a, b int) bool {
			if fs[a].Path != fs[b].Path {
				return fs[a].Path < fs[b].Path
			}
			return fs[a].ID < fs[b].ID
		})
	}
	return fs
}

// sqDist is squared-Euclidean distance; +Inf for mismatched/empty vectors.
// (face.SquaredEuclidean is the same function; cache cannot import face.)
func sqDist(a, b []float32) float64 { return SqDistBelow(a, b, math.Inf(1)) }

// abandonStride is how many dimensions SqDistBelow sums between checks of
// the running total against its limit.
const abandonStride = 16

// SqDistBelow is the squared-Euclidean distance with early abandon (FR-03):
// it returns the exact distance whenever that is below limit, and some value
// >= limit otherwise. The partial sum of non-negative terms never shrinks
// (float addition is monotone), so stopping once it reaches the limit can
// never change an argmin taken with a strict "<": callers stay exact and
// deterministic. With limit +Inf it is the plain distance, so a result under
// any limit is bit-identical to it. +Inf for empty or mismatched vectors.
func SqDistBelow(a, b []float32, limit float64) float64 {
	n := len(a)
	if n == 0 || n != len(b) {
		return math.Inf(1)
	}
	b = b[:n]
	var sum float64
	i := 0
	// Four independent accumulators per stride keep the FPU pipelines busy;
	// the order is fixed, so the result is still deterministic.
	for ; i+abandonStride <= n; i += abandonStride {
		var s0, s1, s2, s3 float64
		for j := i; j < i+abandonStride; j += 4 {
			d0 := float64(a[j]) - float64(b[j])
			d1 := float64(a[j+1]) - float64(b[j+1])
			d2 := float64(a[j+2]) - float64(b[j+2])
			d3 := float64(a[j+3]) - float64(b[j+3])
			s0 += d0 * d0
			s1 += d1 * d1
			s2 += d2 * d2
			s3 += d3 * d3
		}
		sum += (s0 + s1) + (s2 + s3)
		if sum >= limit {
			return sum
		}
	}
	for ; i < n; i++ {
		d := float64(a[i]) - float64(b[i])
		sum += d * d
	}
	return sum
}

// Exemplar is one confirmed face: an anchor for its person.
type Exemplar struct {
	PersonID  int64
	Embedding []float32
}

// Exemplars returns every confirmed face's embedding with its person. The
// embedding comes from the tag (the face the user saw), so it is valid even
// while the tag is dormant.
func (i *Index) Exemplars() ([]Exemplar, error) {
	rows, err := i.db.Query("SELECT person_id, embedding FROM face_tags WHERE verdict = 'confirmed' AND person_id IS NOT NULL ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Exemplar
	for rows.Next() {
		var e Exemplar
		var blob []byte
		if err := rows.Scan(&e.PersonID, &blob); err != nil {
			return nil, err
		}
		e.Embedding = DecodeEmbedding(blob)
		out = append(out, e)
	}
	return out, rows.Err()
}

// RejectionsByFace returns, per face id, the people that face has rejected.
func (i *Index) RejectionsByFace() (map[int64][]int64, error) {
	rows, err := i.db.Query(`SELECT l.face_id, t.person_id FROM face_tag_links l JOIN face_tags t ON t.id = l.tag_id
		WHERE t.verdict = 'rejected' AND t.person_id IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]int64{}
	for rows.Next() {
		var f, p int64
		if err := rows.Scan(&f, &p); err != nil {
			return nil, err
		}
		out[f] = append(out[f], p)
	}
	return out, rows.Err()
}

// SuggestionMaxSqDistance is how close (squared Euclidean) an unattributed
// face must be to a confirmed exemplar to be suggested as that person.
const SuggestionMaxSqDistance = 0.36

// Suggestions returns, per person, the unattributed faces (following their
// cluster, which has no person) whose nearest confirmed exemplar belongs to
// that person within SuggestionMaxSqDistance, skipping faces that rejected
// that person. Nothing is assigned: the UI asks the user first. The rows
// come back with a nil Embedding (ML-10).
func (i *Index) Suggestions() (map[int64][]FaceInfo, error) {
	return i.suggestions(0)
}

// SuggestionsFor is Suggestions for one person. It measures the face against
// that person's exemplars first and only scans the others (abandoning at
// that distance) to confirm none is nearer, so most faces cost ~10
// distances, not one per exemplar (FR-04).
func (i *Index) SuggestionsFor(personID int64) ([]FaceInfo, error) {
	out, err := i.suggestions(personID)
	return out[personID], err
}

// suggestions computes Suggestions, for every person when only is 0, else
// just for person only. The nearest exemplar is found with early abandon at
// the best distance so far (starting at the threshold), which is exact: ties
// still go to the earliest exemplar.
func (i *Index) suggestions(only int64) (map[int64][]FaceInfo, error) {
	out := map[int64][]FaceInfo{}
	err := i.forEachSuggestion(only, func(person int64, f *FaceInfo) {
		out[person] = append(out[person], *f)
	})
	if err != nil {
		return map[int64][]FaceInfo{}, err
	}
	for p := range out {
		sort.SliceStable(out[p], func(a, b int) bool { return out[p][a].Dist < out[p][b].Dist })
	}
	return out, nil
}

// SuggestionCount is one person's suggestion totals: the suggested faces and
// the distinct files behind them.
type SuggestionCount struct {
	Faces  int
	Photos int
}

// SuggestionCounts is Suggestions reduced to counts per person, for the
// People overview, which only draws the numbers (ML-41): no FaceInfo is
// kept, only the matched paths while they are being counted.
func (i *Index) SuggestionCounts() (map[int64]SuggestionCount, error) {
	paths := map[int64]map[string]struct{}{}
	out := map[int64]SuggestionCount{}
	err := i.forEachSuggestion(0, func(person int64, f *FaceInfo) {
		c := out[person]
		c.Faces++
		ps := paths[person]
		if ps == nil {
			ps = map[string]struct{}{}
			paths[person] = ps
		}
		if _, ok := ps[f.Path]; !ok {
			ps[f.Path] = struct{}{}
			c.Photos++
		}
		out[person] = c
	})
	if err != nil {
		return map[int64]SuggestionCount{}, err
	}
	return out, nil
}

// forEachSuggestion streams the unattributed faces (following a cluster that
// has no person) and calls fn with each one that has a suggested person, its
// Dist set and a nil Embedding; fn must copy *f to keep it. Every row's
// embedding is decoded into one reused buffer, so a pass no longer
// materialises every unattributed face with its 512 B embedding, ~100 MB at
// 100k faces every 3 s while the People overview reloads (ML-41).
func (i *Index) forEachSuggestion(only int64, fn func(person int64, f *FaceInfo)) error {
	ex, err := i.Exemplars()
	if err != nil || len(ex) == 0 {
		return err
	}
	if only > 0 && !slices.ContainsFunc(ex, func(e Exemplar) bool { return e.PersonID == only }) {
		return nil
	}
	rej, err := i.RejectionsByFace()
	if err != nil {
		return err
	}
	rows, err := i.db.Query(faceInfoSelect + "WHERE f.assign = 'cluster' AND f.person_id IS NULL")
	if err != nil {
		return err
	}
	defer rows.Close()
	var (
		emb                  []float32
		blob                 sql.RawBytes // aliases the driver's buffer: no per-row copy
		qual, nx, ny, nw, nh sql.NullFloat64
		name                 sql.NullString
	)
	for rows.Next() {
		var fi FaceInfo
		f := &fi.Face
		if err := rows.Scan(&f.ID, &f.Path, &f.ThumbMtime, &f.BBox[0], &f.BBox[1], &f.BBox[2], &f.BBox[3],
			&blob, &f.ClusterID, &f.PersonID, &f.Assign, &qual, &nx, &ny, &nw, &nh, &name); err != nil {
			return err
		}
		emb = decodeEmbeddingInto(emb, blob)
		var best int64
		var bestD float64
		if only > 0 {
			best, bestD = nearestIsPerson(emb, ex, only)
		} else {
			best, bestD = nearestExemplar(emb, ex)
		}
		if best == 0 || containsID(rej[f.ID], best) {
			continue
		}
		f.Quality = qual.Float64
		if nx.Valid && ny.Valid && nw.Valid && nh.Valid {
			f.NBox = [4]float64{nx.Float64, ny.Float64, nw.Float64, nh.Float64}
		} else {
			f.NBox = NoNBox
		}
		fi.PersonName = name.String
		fi.Dist = bestD
		fn(best, &fi)
	}
	return rows.Err()
}

// decodeEmbeddingInto is DecodeEmbedding into buf's storage, grown only when
// too small. A malformed blob decodes to an empty vector.
func decodeEmbeddingInto(buf []float32, b []byte) []float32 {
	if len(b)%4 != 0 {
		return buf[:0]
	}
	n := len(b) / 4
	if cap(buf) < n {
		buf = make([]float32, n)
	}
	buf = buf[:n]
	for k := range buf {
		buf[k] = math.Float32frombits(binary.LittleEndian.Uint32(b[k*4:]))
	}
	return buf
}

// nearestExemplar returns the person of the first exemplar nearest to v and
// its distance, or 0 when none is under SuggestionMaxSqDistance.
func nearestExemplar(v []float32, ex []Exemplar) (int64, float64) {
	best, bestD := int64(0), float64(SuggestionMaxSqDistance)
	for _, e := range ex {
		if d := SqDistBelow(v, e.Embedding, bestD); d < bestD {
			best, bestD = e.PersonID, d
		}
	}
	return best, bestD
}

// nearestIsPerson is nearestExemplar restricted to the answer "p or not":
// p's nearest exemplar is found first, then the others only need checking
// below that distance. It returns (p, d) exactly when nearestExemplar would.
func nearestIsPerson(v []float32, ex []Exemplar, p int64) (int64, float64) {
	at, dP := -1, float64(SuggestionMaxSqDistance)
	for k, e := range ex {
		if e.PersonID != p {
			continue
		}
		if d := SqDistBelow(v, e.Embedding, dP); d < dP {
			at, dP = k, d
		}
	}
	if at < 0 {
		return 0, 0
	}
	for k, e := range ex {
		if e.PersonID == p {
			continue
		}
		d := SqDistBelow(v, e.Embedding, dP)
		if d < dP {
			return 0, 0 // someone else is nearer
		}
		// An exact tie goes to the earlier exemplar; an abandoned partial sum
		// can equal dP, so confirm with the full distance.
		if d == dP && k < at && sqDist(v, e.Embedding) == dP {
			return 0, 0
		}
	}
	return p, dP
}

func containsID(ids []int64, id int64) bool {
	for _, v := range ids {
		if v == id {
			return true
		}
	}
	return false
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// NoNBox marks a face whose normalised bbox is unknown (rows written before
// schema v9 recorded the rendition size).
var NoNBox = [4]float64{-1, -1, -1, -1}

// HasNBox reports whether b is a real normalised bbox.
func HasNBox(b [4]float64) bool { return b[2] > 0 && b[3] > 0 && b[0] >= 0 && b[1] >= 0 }

// NBoxIoU is the intersection-over-union of two normalised boxes; 0 when
// either is unknown.
func NBoxIoU(a, b [4]float64) float64 {
	if !HasNBox(a) || !HasNBox(b) {
		return 0
	}
	iw := math.Min(a[0]+a[2], b[0]+b[2]) - math.Max(a[0], b[0])
	ih := math.Min(a[1]+a[3], b[1]+b[3]) - math.Max(a[1], b[1])
	if iw <= 0 || ih <= 0 {
		return 0
	}
	inter := iw * ih
	return inter / (a[2]*a[3] + b[2]*b[3] - inter)
}

// NormBox converts a pixel bbox detected on a w×h rendition to 0..1.
func NormBox(b [4]int, w, h int) [4]float64 {
	if w <= 0 || h <= 0 {
		return NoNBox
	}
	return [4]float64{
		float64(b[0]) / float64(w), float64(b[1]) / float64(h),
		float64(b[2]) / float64(w), float64(b[3]) / float64(h),
	}
}

func formatNBox(b [4]float64) string {
	parts := make([]string, 4)
	for k, v := range b {
		parts[k] = strconv.FormatFloat(v, 'f', 5, 64)
	}
	return strings.Join(parts, ",")
}

// FaceCropKey names a face's avatar crop (FR-10): the path plus the
// normalised box, the same identity the durable tags use, so a crop
// survives re-detection (which gives the face a new row id). A face without
// a normalised box (older helper) falls back to its row id.
func FaceCropKey(path string, nbox [4]float64, id int64) string {
	k := path + "\x00"
	if HasNBox(nbox) {
		k += formatNBox(nbox)
	} else {
		k += "id:" + strconv.FormatInt(id, 10)
	}
	sum := sha1.Sum([]byte(k))
	return hex.EncodeToString(sum[:])
}

func parseNBox(s string) ([4]float64, bool) {
	parts := strings.Split(s, ",")
	if len(parts) != 4 {
		return NoNBox, false
	}
	var b [4]float64
	for k, p := range parts {
		v, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil {
			return NoNBox, false
		}
		b[k] = v
	}
	return b, HasNBox(b)
}

// ForgetFaces wipes the machine face layer (faces, clusters, links, and the
// per-file detection freshness) and, when alsoPeople, the durable people and
// tags too. Settings → "Forget all face data".
func (i *Index) ForgetFaces(alsoPeople bool) error {
	tx, err := i.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmts := []string{
		"DELETE FROM face_tag_links",
		"DELETE FROM faces",
		"DELETE FROM face_clusters",
		"UPDATE entries SET face_thumb_mtime = NULL WHERE face_thumb_mtime IS NOT NULL",
		// A Rebuild's parked freshness would mark forgotten paths as scanned.
		"DELETE FROM face_scan_keep",
		// Anchors are centroids of face embeddings: biometric data, machine
		// derived, so they go with the machine layer.
		"DELETE FROM person_anchors",
	}
	if alsoPeople {
		stmts = append(stmts, "DELETE FROM face_tags", "DELETE FROM people")
	}
	for _, q := range stmts {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return tx.Commit()
}
