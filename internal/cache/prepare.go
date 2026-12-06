package cache

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
)

// adoptedMarker records in a library's lib-<hash> directory that
// AdoptSharedRenditions has run, so it runs once.
const adoptedMarker = ".adopted-v1"

// PrepareCache runs the one-time upgrades of store's cache directory, in
// order, before anything reads or generates renditions (main.go and pv-scan
// call it right after opening the index):
//  1. AdoptSharedRenditions: a user-cache library takes its files back from
//     the directories libraries used to share (TC-01);
//  2. MigrateThumbStamps: generation-time stamps become source-mtime stamps
//     (TC-02).
//
// Both are no-ops once done. Errors are logged, never fatal: a cache that
// failed to upgrade still works, it just regenerates more.
func PrepareCache(ctx context.Context, idx *Index, store *ThumbStore, libraryRoot string) {
	if n, err := AdoptSharedRenditions(idx, store, libraryRoot); err != nil {
		log.Printf("cache: adopt shared renditions: %v", err)
	} else if n > 0 {
		log.Printf("cache: moved %d rendition(s) of this library out of the shared user cache", n)
	}
	if n, err := MigrateThumbStamps(ctx, idx, store); err != nil {
		log.Printf("cache: restamp renditions: %v", err)
	} else if n > 0 {
		log.Printf("cache: restamped %d rendition(s) with their source mtime", n)
	}
}

// AdoptSharedRenditions moves this library's renditions and trashed files out
// of the per-user cache directories every user-cache library used to share
// (base/thumbs, base/thumbs-512, base/display, base/trash) into its own
// lib-<hash> directory, once (TC-01). A rendition is this library's when its
// thumb id is in the index; a trashed file when its sidecar's original path is
// under libraryRoot. Other libraries' files are left for them to adopt when
// they are next opened. Face avatars are not adopted: they are named by face
// row id, which every library's index numbers from 1, so the shared directory
// mixed them up anyway; they are re-cropped on demand.
//
// Adopted renditions carry their generation time, so a tier that receives any
// is put back in legacy mode for MigrateThumbStamps to restamp. Only applies
// when store lives in a lib-<hash> directory; returns how many files moved.
func AdoptSharedRenditions(idx *Index, store *ThumbStore, libraryRoot string) (int, error) {
	dir := store.CacheDir()
	if !strings.HasPrefix(filepath.Base(dir), libDirPrefix) {
		return 0, nil
	}
	marker := filepath.Join(dir, adoptedMarker)
	if fileExists(marker) {
		return 0, nil
	}
	base := filepath.Dir(dir)
	stores, err := familyStores(store)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, s := range stores {
		shared := filepath.Join(base, filepath.Base(s.dir))
		if !fileExists(shared) {
			continue
		}
		moved := 0
		idx.ForEachEntry(func(e Entry) bool {
			if len(e.ThumbID) < 2 {
				return true
			}
			src := filepath.Join(shared, e.ThumbID[:2], e.ThumbID+".jpg")
			if !fileExists(src) {
				return true
			}
			dst := s.thumbPath(e.ThumbID)
			if fileExists(dst) {
				return true
			}
			if os.MkdirAll(filepath.Dir(dst), 0o755) != nil {
				return true
			}
			if os.Rename(src, dst) == nil {
				moved++
			}
			return true
		})
		if moved > 0 {
			os.Remove(filepath.Join(s.dir, stampMarker))
			s.legacy.Store(true)
		}
		n += moved
	}

	moved, err := adoptSharedTrash(filepath.Join(base, "trash"), filepath.Join(dir, "trash"), libraryRoot)
	n += moved
	if err != nil {
		return n, err
	}
	return n, os.WriteFile(marker, nil, 0o644)
}

// adoptSharedTrash moves the trashed files (and their .meta sidecars) whose
// original path lies under libraryRoot from the shared trash to this
// library's.
func adoptSharedTrash(shared, own, libraryRoot string) (int, error) {
	ents, err := os.ReadDir(shared)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	prefix := strings.TrimSuffix(libraryRoot, string(filepath.Separator)) + string(filepath.Separator)
	n := 0
	for _, de := range ents {
		name := de.Name()
		if strings.HasSuffix(name, trashMetaSuffix) {
			continue
		}
		src := filepath.Join(shared, name)
		orig, err := TrashOriginalPath(src)
		if err != nil || !strings.HasPrefix(orig, prefix) {
			continue
		}
		if err := os.MkdirAll(own, 0o755); err != nil {
			return n, err
		}
		dst := filepath.Join(own, name)
		if fileExists(dst) {
			continue
		}
		if err := os.Rename(src, dst); err != nil {
			continue
		}
		if err := os.Rename(src+trashMetaSuffix, dst+trashMetaSuffix); err != nil {
			// Keep the pair together: put the file back rather than strand it
			// without the sidecar that says where it came from.
			_ = os.Rename(dst, src)
			continue
		}
		n++
	}
	return n, nil
}
