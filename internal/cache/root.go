package cache

import (
	"crypto/sha1"
	"fmt"
	"os"
	"path/filepath"
)

// cacheDirName and dbFileName are the names Locate and IndexPath use for the
// cache directory and the index database inside the library root.
const (
	cacheDirName = ".photo-viewer-cache"
	dbFileName   = ".photo-viewer.db"
)

// CacheDir returns the directory where thumbnails and other generated files
// for an explicitly chosen library (--root) are written: <libraryRoot>/
// .photo-viewer-cache, so the cache travels with the library. Falls back to
// the library's own directory in the per-user cache when the library root is
// not writable (see LibraryCacheDir).
func CacheDir(libraryRoot string) (string, error) {
	candidate := filepath.Join(libraryRoot, cacheDirName)
	if writable(candidate) {
		return candidate, nil
	}
	_, dir, err := LibraryCacheDir(libraryRoot)
	return dir, err
}

// libDirPrefix names a library's directory inside the per-user cache.
const libDirPrefix = "lib-"

// LibraryCacheDir returns (creating it if needed) libraryRoot's own cache
// directory inside the per-user cache, lib-<hash>, next to its index-<hash>.db
// (the same hash), together with the per-user cache dir itself (base).
// Libraries used to share base's thumbs/, display/, hls/ and faces/, so a
// Rebuild of one wiped every other library's thumbnails and no orphan sweep
// could tell whose files were whose (TC-01). AdoptSharedRenditions moves a
// library's files out of the old shared directories once.
func LibraryCacheDir(libraryRoot string) (base, dir string, err error) {
	base, err = UserCacheDir()
	if err != nil {
		return "", "", err
	}
	dir = filepath.Join(base, libDirPrefix+libraryHash(libraryRoot))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", err
	}
	return base, dir, nil
}

// libraryHash is the per-library name component of the user-cache index and
// cache directory.
func libraryHash(libraryRoot string) string {
	sum := sha1.Sum([]byte(libraryRoot))
	return fmt.Sprintf("%x", sum[:8])
}

// UserCacheDir returns (creating it if needed) this computer's per-user cache
// directory, e.g. ~/.cache/photo-viewer on Linux.
func UserCacheDir() (string, error) {
	user, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(user, "photo-viewer")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

// Locate picks where the cache directory and SQLite index live.
//
// With inRoot (the user passed --root) both are stored inside the library:
// <root>/.photo-viewer-cache and <root>/.photo-viewer.db, falling back to the
// user cache dir when the root is read-only.
//
// Without it (the library defaulted to the working directory) nothing is
// written into the library: the index is index-<hash>.db in the user cache dir
// and the cache is that library's lib-<hash> directory next to it. An index that already exists at
// <root>/.photo-viewer.db is still used, since it holds favorites and other
// user data that would otherwise silently vanish.
func Locate(libraryRoot string, inRoot bool) (cacheDir, dbPath string, err error) {
	if inRoot {
		candidate := filepath.Join(libraryRoot, cacheDirName)
		if writable(candidate) {
			// IndexPath probes the root itself: a writable cache dir does not
			// prove the root writable (it may predate a read-only remount).
			return candidate, IndexPath(libraryRoot, candidate), nil
		}
	}
	base, dir, err := LibraryCacheDir(libraryRoot)
	if err != nil {
		return "", "", err
	}
	if inRoot {
		return dir, IndexPath(libraryRoot, base), nil
	}
	if local := filepath.Join(libraryRoot, dbFileName); fileExists(local) {
		return dir, local, nil
	}
	return dir, hashedIndexPath(libraryRoot, base), nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// IndexPath returns the path to the SQLite database for the given library. It
// prefers <libraryRoot>/.photo-viewer.db if writable (to keep the index with
// the media), but falls back to a hashed name inside cacheDir if the library
// root is read-only.
func IndexPath(libraryRoot, cacheDir string) string {
	local := filepath.Join(libraryRoot, dbFileName)
	if fileExists(local) {
		// Existing database found in library root.
		return local
	}

	if info, err := os.Stat(libraryRoot); err == nil && info.IsDir() && writable(libraryRoot) {
		return local
	}

	// Library root is read-only or doesn't exist. Use cacheDir with a
	// deterministic name unique to this library path.
	return hashedIndexPath(libraryRoot, cacheDir)
}

// hashedIndexPath is the index location inside cacheDir, unique per library.
func hashedIndexPath(libraryRoot, cacheDir string) string {
	return filepath.Join(cacheDir, "index-"+libraryHash(libraryRoot)+".db")
}

func writable(dir string) bool {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false
	}
	probe := filepath.Join(dir, ".write-probe")
	f, err := os.Create(probe)
	if err != nil {
		return false
	}
	f.Close()
	os.Remove(probe)
	return true
}
