package fsutil

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// crossDeviceDirs returns a source dir on /dev/shm and a destination TempDir
// on another filesystem, or skips when they share one.
func crossDeviceDirs(t *testing.T) (srcDir, destDir string) {
	t.Helper()
	destDir = t.TempDir()
	srcDir, err := os.MkdirTemp("/dev/shm", "pv-fsutil-")
	if err != nil {
		t.Skipf("no /dev/shm: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(srcDir) })
	if SameDevice(srcDir, destDir) {
		t.Skip("/dev/shm and TempDir share a filesystem; EXDEV path not reachable")
	}
	return srcDir, destDir
}

// corruptOnVerify makes the copy's bytes on disk differ from what was read
// from the source just before it is verified, as a flaky card reader would.
func corruptOnVerify(t *testing.T) *int {
	t.Helper()
	calls := 0
	orig := verifyCopy
	verifyCopy = func(p string, sum []byte) error {
		calls++
		if err := os.WriteFile(p, []byte("bit-flipped"), 0o644); err != nil {
			t.Fatal(err)
		}
		return orig(p, sum)
	}
	t.Cleanup(func() { verifyCopy = orig })
	return &calls
}

// TestCrossDeviceMovesVerifyBeforeUnlink is the SM-10 regression: pv-organize
// (MoveUnique) and the favorites export's -move (MoveTo) unlinked the source
// after a cross-device copy without re-reading it, so a copy corrupted on its
// way to disk became the only one. A copy that fails verification must be
// dropped and the source kept.
func TestCrossDeviceMovesVerifyBeforeUnlink(t *testing.T) {
	for _, c := range []struct {
		name string
		move func(src, destDir string) (string, error)
	}{
		{"MoveUnique", func(src, destDir string) (string, error) {
			return MoveUnique(context.Background(), src, destDir, "clip.mov")
		}},
		{"MoveTo", func(src, destDir string) (string, error) {
			dst := filepath.Join(destDir, "clip.mov")
			return dst, MoveTo(context.Background(), src, dst)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			srcDir, destDir := crossDeviceDirs(t)
			src := filepath.Join(srcDir, "clip.mov")
			writeFile(t, src, "from the card")
			calls := corruptOnVerify(t)

			_, err := c.move(src, destDir)
			if !errors.Is(err, ErrCopyMismatch) {
				t.Fatalf("move with a corrupted copy: err = %v, want ErrCopyMismatch", err)
			}
			if *calls != 1 {
				t.Errorf("verifyCopy called %d times, want 1", *calls)
			}
			if readFile(t, src) != "from the card" {
				t.Error("source lost after a failed verification")
			}
			if _, err := os.Stat(filepath.Join(destDir, "clip.mov")); !os.IsNotExist(err) {
				t.Errorf("corrupt copy left in place (stat err %v)", err)
			}
			noTemps(t, destDir)
		})
	}
}
