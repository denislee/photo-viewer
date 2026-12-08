package cache

import "database/sql"

// CentroidWithout is the inverse of face.UpdatedCentroid: the running mean of
// a cluster of size count whose centroid is centroid, after removing the
// member v. A cluster left empty (count <= 1) keeps its centroid unchanged;
// with a count of 0 the next face to join replaces it outright. An unnamed
// cluster still empty when the removing transaction ends is deleted by
// reapEmptyClustersTx (ML-19).
func CentroidWithout(centroid, v []float32, count int) []float32 {
	if count <= 1 || len(centroid) != len(v) {
		return centroid
	}
	out := make([]float32, len(centroid))
	n := float32(count)
	for i := range centroid {
		out[i] = (centroid[i]*n - v[i]) / (n - 1)
	}
	return out
}

// FacesForPath returns the clustered face rows stored for path (ID, cluster
// and embedding only). The face pipeline reads them before a re-detection so
// it can take the old faces out of its in-memory centroids, mirroring what
// WriteFacesForPath does to the stored ones.
func (i *Index) FacesForPath(path string) []Face {
	rows, err := i.db.Query(
		"SELECT id, cluster_id, embedding FROM faces WHERE path = ? AND cluster_id IS NOT NULL ORDER BY id", path)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []Face
	for rows.Next() {
		f := Face{Path: path}
		var emb []byte
		if err := rows.Scan(&f.ID, &f.ClusterID, &emb); err != nil {
			return nil
		}
		f.Embedding = DecodeEmbedding(emb)
		out = append(out, f)
	}
	if rows.Err() != nil {
		return nil
	}
	return out
}

// subtractFacesTx takes the clustered faces of paths out of their clusters'
// stored running-mean centroids, inside tx and before the caller deletes
// those face rows (I-04 6c). Without it a deleted or re-detected face keeps
// weighting its cluster's centroid forever, and a re-detection counts it
// twice. Faces are removed one at a time in id order with the count taken
// from the faces table, so the arithmetic matches FacesForPath + the
// pipeline's in-memory CentroidWithout exactly. It returns the ids of the
// clusters it took faces out of, for reapEmptyClustersTx once the caller has
// deleted (or rewritten) the rows.
func subtractFacesTx(tx *sql.Tx, paths ...string) ([]int64, error) {
	type member struct {
		cluster int64
		emb     []float32
	}
	var members []member
	for _, p := range paths {
		rows, err := tx.Query(
			"SELECT cluster_id, embedding FROM faces WHERE path = ? AND cluster_id IS NOT NULL ORDER BY id", p)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var m member
			var emb []byte
			if err := rows.Scan(&m.cluster, &emb); err != nil {
				rows.Close()
				return nil, err
			}
			m.emb = DecodeEmbedding(emb)
			members = append(members, m)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	if len(members) == 0 {
		return nil, nil
	}

	type state struct {
		centroid []float32
		count    int
	}
	clusters := map[int64]*state{}
	order := []int64{}
	for _, m := range members {
		st, ok := clusters[m.cluster]
		if !ok {
			var blob []byte
			var n int
			err := tx.QueryRow(
				"SELECT centroid, (SELECT COUNT(*) FROM faces WHERE cluster_id = ?) FROM face_clusters WHERE id = ?",
				m.cluster, m.cluster).Scan(&blob, &n)
			if err == sql.ErrNoRows {
				continue // dangling cluster_id: nothing to correct
			}
			if err != nil {
				return nil, err
			}
			st = &state{centroid: DecodeEmbedding(blob), count: n}
			clusters[m.cluster] = st
			order = append(order, m.cluster)
		}
		st.centroid = CentroidWithout(st.centroid, m.emb, st.count)
		st.count--
	}
	for _, id := range order {
		if _, err := tx.Exec("UPDATE face_clusters SET centroid = ? WHERE id = ?",
			EncodeEmbedding(clusters[id].centroid), id); err != nil {
			return nil, err
		}
	}
	return order, nil
}

// reapEmptyClustersTx deletes those of the clusters ids that no face row
// points at any more (ML-19). Called inside the transaction that removed or
// rewrote their faces, after the writes, so a re-detection whose new face
// rejoins the same cluster keeps it. An emptied cluster otherwise stayed
// forever with its 512 B centroid, loaded by every AllClusters and held by
// the face pipeline's cache; only Regroup, RestoreFaceScan and MergeClusters
// used to drop them.
//
// A cluster with a person is kept: it is how an unnamed group the user
// named is remembered, and its centroid is what sends a re-detected or
// restored face of that person back to the name. Those are few (one per
// naming), unlike the unnamed ones that churn with every delete.
func reapEmptyClustersTx(tx *sql.Tx, ids ...int64) error {
	for _, id := range ids {
		if _, err := tx.Exec(`DELETE FROM face_clusters WHERE id = ? AND person_id IS NULL
			AND NOT EXISTS (SELECT 1 FROM faces WHERE cluster_id = ?)`, id, id); err != nil {
			return err
		}
	}
	return nil
}
