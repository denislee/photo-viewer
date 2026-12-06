package cache

import (
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/scan"
)

// TestRelinkMovedFavorites covers carrying the favorite flag across a move the
// index was never told about: the old row is favored but gone, and a matching
// fresh row exists at the new path. The exists func is faked from a map so the
// tests never touch the filesystem.
func TestRelinkMovedFavorites(t *testing.T) {
	mtime := time.Unix(1700000000, 0)
	const size = int64(1234)

	tests := []struct {
		name string
		// seed rows, in path order.
		seed []scan.Result
		// favorites is the list of seeded paths to mark favorite.
		favorites []string
		// present is the faked filesystem.
		present map[string]bool
		wantN   int
		// wantFavorite is the expected favorite state for paths seeded above.
		wantFavorite map[string]bool
	}{
		{
			name: "moved into date dir",
			seed: []scan.Result{
				{Path: "/lib/a/x.jpg", Type: scan.TypePhoto, Size: size, ModTime: mtime},
				{Path: "/lib/2024/01/02/x.jpg", Type: scan.TypePhoto, Size: size, ModTime: mtime},
			},
			favorites: []string{"/lib/a/x.jpg"},
			present:   map[string]bool{"/lib/2024/01/02/x.jpg": true},
			wantN:     1,
			wantFavorite: map[string]bool{
				"/lib/a/x.jpg":          false,
				"/lib/2024/01/02/x.jpg": true,
			},
		},
		{
			name: "renamed with suffix",
			seed: []scan.Result{
				{Path: "/lib/a/x.jpg", Type: scan.TypePhoto, Size: size, ModTime: mtime},
				{Path: "/lib/b/x_1.jpg", Type: scan.TypePhoto, Size: size, ModTime: mtime},
			},
			favorites: []string{"/lib/a/x.jpg"},
			present:   map[string]bool{"/lib/b/x_1.jpg": true},
			wantN:     1,
			wantFavorite: map[string]bool{
				"/lib/a/x.jpg":   false,
				"/lib/b/x_1.jpg": true,
			},
		},
		{
			name: "offline drive left alone",
			seed: []scan.Result{
				{Path: "/lib/a/x.jpg", Type: scan.TypePhoto, Size: size, ModTime: mtime},
				{Path: "/lib/off/x.jpg", Type: scan.TypePhoto, Size: size, ModTime: mtime},
			},
			favorites: []string{"/lib/a/x.jpg"},
			present:   map[string]bool{},
			wantN:     0,
			wantFavorite: map[string]bool{
				"/lib/a/x.jpg":   true,
				"/lib/off/x.jpg": false,
			},
		},
		{
			name: "ambiguous candidates with other names",
			seed: []scan.Result{
				{Path: "/lib/a/x.jpg", Type: scan.TypePhoto, Size: size, ModTime: mtime},
				{Path: "/lib/c/p.jpg", Type: scan.TypePhoto, Size: size, ModTime: mtime},
				{Path: "/lib/c/q.jpg", Type: scan.TypePhoto, Size: size, ModTime: mtime},
			},
			favorites: []string{"/lib/a/x.jpg"},
			present: map[string]bool{
				"/lib/c/p.jpg": true,
				"/lib/c/q.jpg": true,
			},
			wantN: 0,
			wantFavorite: map[string]bool{
				"/lib/a/x.jpg": true,
				"/lib/c/p.jpg": false,
				"/lib/c/q.jpg": false,
			},
		},
		{
			name: "ambiguity resolved by base name",
			seed: []scan.Result{
				{Path: "/lib/a/x.jpg", Type: scan.TypePhoto, Size: size, ModTime: mtime},
				{Path: "/lib/c/x.jpg", Type: scan.TypePhoto, Size: size, ModTime: mtime},
				{Path: "/lib/c/y.jpg", Type: scan.TypePhoto, Size: size, ModTime: mtime},
			},
			favorites: []string{"/lib/a/x.jpg"},
			present: map[string]bool{
				"/lib/c/x.jpg": true,
				"/lib/c/y.jpg": true,
			},
			wantN: 1,
			wantFavorite: map[string]bool{
				"/lib/a/x.jpg": false,
				"/lib/c/x.jpg": true,
				"/lib/c/y.jpg": false,
			},
		},
		{
			name: "size differs",
			seed: []scan.Result{
				{Path: "/lib/a/x.jpg", Type: scan.TypePhoto, Size: size, ModTime: mtime},
				{Path: "/lib/b/x.jpg", Type: scan.TypePhoto, Size: size + 1, ModTime: mtime},
			},
			favorites: []string{"/lib/a/x.jpg"},
			present:   map[string]bool{"/lib/b/x.jpg": true},
			wantN:     0,
			wantFavorite: map[string]bool{
				"/lib/a/x.jpg": true,
				"/lib/b/x.jpg": false,
			},
		},
		{
			name: "favorite file still present",
			seed: []scan.Result{
				{Path: "/lib/a/x.jpg", Type: scan.TypePhoto, Size: size, ModTime: mtime},
				{Path: "/lib/b/x.jpg", Type: scan.TypePhoto, Size: size, ModTime: mtime},
			},
			favorites: []string{"/lib/a/x.jpg"},
			present: map[string]bool{
				"/lib/a/x.jpg": true,
				"/lib/b/x.jpg": true,
			},
			wantN: 0,
			wantFavorite: map[string]bool{
				"/lib/a/x.jpg": true,
				"/lib/b/x.jpg": false,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			idx, cleanup := loadEmpty(t)
			defer cleanup()

			idx.ReconcileBatch(tc.seed)
			for _, p := range tc.favorites {
				if err := idx.SetFavorite(p, true); err != nil {
					t.Fatalf("SetFavorite(%q): %v", p, err)
				}
			}

			n, err := idx.RelinkMovedFavorites(func(p string) bool { return tc.present[p] })
			if err != nil {
				t.Fatalf("RelinkMovedFavorites: %v", err)
			}
			if n != tc.wantN {
				t.Errorf("relinked = %d, want %d", n, tc.wantN)
			}
			for p, want := range tc.wantFavorite {
				got, ok := idx.GetEntry(p)
				if !ok {
					t.Fatalf("GetEntry(%q) not found", p)
				}
				if got.Favorite != want {
					t.Errorf("%s favorite = %v, want %v", p, got.Favorite, want)
				}
			}
		})
	}
}
