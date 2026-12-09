package cache

import (
	"database/sql"
	"sort"
	"strings"
)

// RegroupFace is one stored face as the regroup pass sees it.
type RegroupFace struct {
	ID         int64
	Embedding  []float32
	Quality    float64
	Ignored    bool    // linked ignored tag
	Confirmed  int64   // linked confirmed tag's person, 0 if none
	Rejected   []int64 // people this face is NOT
	OldCluster int64   // cluster before the regroup, 0 if none
}

// Anchor is a saved named-cluster centroid (see person_anchors).
type Anchor struct {
	PersonID int64
	Centroid []float32
}

// Anchors returns the saved named-cluster centroids.
func (i *Index) Anchors() ([]Anchor, error) {
	rows, err := i.db.Query("SELECT person_id, centroid FROM person_anchors WHERE person_id IN (SELECT id FROM people) ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Anchor
	for rows.Next() {
		var a Anchor
		var blob []byte
		if err := rows.Scan(&a.PersonID, &blob); err != nil {
			return nil, err
		}
		a.Centroid = DecodeEmbedding(blob)
		out = append(out, a)
	}
	return out, rows.Err()
}

// RegroupCluster is one cluster the regroup pass produced.
type RegroupCluster struct {
	Centroid []float32
	PersonID int64 // 0 = unnamed
	Members  []int64
}

// LoadForRegroup returns every face with its tag state, in id order, plus the
// person of every current cluster.
func (i *Index) LoadForRegroup() ([]RegroupFace, map[int64]int64, error) {
	rows, err := i.db.Query("SELECT id, embedding, quality, cluster_id FROM faces ORDER BY id")
	if err != nil {
		return nil, nil, err
	}
	var out []RegroupFace
	pos := map[int64]int{}
	for rows.Next() {
		var f RegroupFace
		var blob []byte
		var q sql.NullFloat64
		var c sql.NullInt64
		if err := rows.Scan(&f.ID, &blob, &q, &c); err != nil {
			rows.Close()
			return nil, nil, err
		}
		f.Embedding = DecodeEmbedding(blob)
		f.Quality = q.Float64
		f.OldCluster = c.Int64
		pos[f.ID] = len(out)
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, nil, err
	}
	rows, err = i.db.Query(`SELECT l.face_id, t.verdict, t.person_id FROM face_tag_links l
		JOIN face_tags t ON t.id = l.tag_id ORDER BY t.updated_at, t.id`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var fid int64
		var verdict string
		var pid sql.NullInt64
		if err := rows.Scan(&fid, &verdict, &pid); err != nil {
			rows.Close()
			return nil, nil, err
		}
		k, ok := pos[fid]
		if !ok {
			continue
		}
		switch Verdict(verdict) {
		case VerdictConfirmed:
			out[k].Confirmed, out[k].Ignored = pid.Int64, false
		case VerdictIgnored:
			out[k].Confirmed, out[k].Ignored = 0, true
		case VerdictRejected:
			out[k].Rejected = append(out[k].Rejected, pid.Int64)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, nil, err
	}
	persons := map[int64]int64{}
	rows, err = i.db.Query("SELECT id, person_id FROM face_clusters WHERE person_id IS NOT NULL")
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, p int64
		if err := rows.Scan(&id, &p); err != nil {
			return nil, nil, err
		}
		persons[id] = p
	}
	return out, persons, rows.Err()
}

// ReplaceClusters swaps the whole cluster layer for the regroup result in one
// transaction: every face is re-pointed (faces in no cluster are left
// unclustered) and every identity re-derived. Tags are not touched; the
// saved person anchors are consumed.
//
// It writes only what changed (FR-09): each new cluster keeps the id of the
// old cluster most of its members came from (ties to the lowest id), the
// face → cluster map goes through a TEMP table and one guarded UPDATE, and
// the re-derive skips unchanged rows. Regrouping into the same clustering
// therefore rewrites face_clusters but no face row, and group ids (the
// group views' URLs) survive a regroup.
func (i *Index) ReplaceClusters(clusters []RegroupCluster) error {
	tx, err := i.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	old := map[int64]int64{} // face → current cluster
	rows, err := tx.Query("SELECT id, cluster_id FROM faces WHERE cluster_id IS NOT NULL")
	if err != nil {
		return err
	}
	for rows.Next() {
		var f, c int64
		if err := rows.Scan(&f, &c); err != nil {
			rows.Close()
			return err
		}
		old[f] = c
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for _, q := range []string{
		"CREATE TEMP TABLE IF NOT EXISTS regroup_map (face_id INTEGER PRIMARY KEY, cid INTEGER NOT NULL)",
		"DELETE FROM temp.regroup_map",
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	reuse, err := tx.Prepare("UPDATE face_clusters SET centroid = ?, sample_face_id = ?, person_id = ?, label = NULL WHERE id = ?")
	if err != nil {
		return err
	}
	defer reuse.Close()
	ins, err := tx.Prepare("INSERT INTO face_clusters (centroid, sample_face_id, person_id) VALUES (?, ?, ?)")
	if err != nil {
		return err
	}
	defer ins.Close()

	const batch = 400 // (face, cid) pairs per INSERT, under SQLite's 999 bound
	pairs := make([]any, 0, 2*batch)
	flush := func() error {
		if len(pairs) == 0 {
			return nil
		}
		q := "INSERT INTO temp.regroup_map (face_id, cid) VALUES (?, ?)" + strings.Repeat(", (?, ?)", len(pairs)/2-1)
		_, err := tx.Exec(q, pairs...)
		pairs = pairs[:0]
		return err
	}
	kept := map[int64]bool{}
	for _, c := range clusters {
		if len(c.Members) == 0 {
			continue
		}
		var pid any
		if c.PersonID > 0 {
			pid = c.PersonID
		}
		members := append([]int64(nil), c.Members...)
		sort.Slice(members, func(a, b int) bool { return members[a] < members[b] })
		votes := map[int64]int{}
		for _, f := range members {
			if oc, ok := old[f]; ok && !kept[oc] {
				votes[oc]++
			}
		}
		id, best := int64(0), 0
		for oc, n := range votes {
			if n > best || (n == best && oc < id) {
				id, best = oc, n
			}
		}
		if id > 0 {
			kept[id] = true
			if _, err := reuse.Exec(EncodeEmbedding(c.Centroid), members[0], pid, id); err != nil {
				return err
			}
		} else {
			res, err := ins.Exec(EncodeEmbedding(c.Centroid), members[0], pid)
			if err != nil {
				return err
			}
			if id, err = res.LastInsertId(); err != nil {
				return err
			}
			kept[id] = true
		}
		for _, f := range members {
			pairs = append(pairs, f, id)
			if len(pairs) == 2*batch {
				if err := flush(); err != nil {
					return err
				}
			}
		}
	}
	if err := flush(); err != nil {
		return err
	}
	for _, q := range []string{
		"UPDATE faces SET cluster_id = m.cid FROM temp.regroup_map m WHERE m.face_id = faces.id AND faces.cluster_id IS NOT m.cid",
		"UPDATE faces SET cluster_id = NULL WHERE cluster_id IS NOT NULL AND id NOT IN (SELECT face_id FROM temp.regroup_map)",
		// Old clusters the regroup did not reuse go, except a named one
		// (B-10, as in reapEmptyClustersTx): it is left empty, keeping the
		// centroid that sends a re-detected face back to the name.
		"DELETE FROM face_clusters WHERE person_id IS NULL AND id NOT IN (SELECT DISTINCT cid FROM temp.regroup_map)",
		"UPDATE face_clusters SET sample_face_id = NULL WHERE id NOT IN (SELECT DISTINCT cid FROM temp.regroup_map)",
		"DELETE FROM temp.regroup_map",
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	if _, err := rederiveTx(tx, ""); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM person_anchors"); err != nil {
		return err
	}
	return tx.Commit()
}
