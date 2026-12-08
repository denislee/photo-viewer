package face

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestWriteCropUsesUniqueTemp pins ML-31: a crop is written through its own
// temp file, not a fixed dst+".tmp" — that name was shared by two concurrent
// builders of one crop (the GUI and the web server), each truncating and
// renaming the other's half-written file. Another writer's temp at the old
// fixed name must come through untouched, and nothing of ours is left over.
func TestWriteCropUsesUniqueTemp(t *testing.T) {
	src := writeSourceThumb(t, 200, 160)
	cacheDir := t.TempDir()
	c := FaceCrop{Key: testKey(0x55), BBox: [4]int{10, 10, 80, 80}}
	dst := ThumbPath(cacheDir, c.Key)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	other := dst + ".tmp"
	if err := os.WriteFile(other, []byte("another writer's half-written crop"), 0o644); err != nil {
		t.Fatal(err)
	}

	paths, errs := EnsureThumbs(cacheDir, src, []FaceCrop{c})
	if errs[0] != nil {
		t.Fatalf("EnsureThumbs: %v", errs[0])
	}
	if w, h := decodeDims(t, paths[0]); w < 1 || h < 1 {
		t.Fatalf("crop is %dx%d", w, h)
	}
	if b, err := os.ReadFile(other); err != nil || string(b) != "another writer's half-written crop" {
		t.Errorf("the other writer's temp was clobbered: %q, %v", b, err)
	}
	ents, _ := os.ReadDir(filepath.Dir(dst))
	for _, e := range ents {
		if p := filepath.Join(filepath.Dir(dst), e.Name()); p != dst && p != other && strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("temp left behind: %s", e.Name())
		}
	}
}
