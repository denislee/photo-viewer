package fsutil

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestSameReaderContent covers the byte-compare contract: equal content wins,
// a single differing byte or a length difference loses, and a size mismatch is
// answered without reading.
func TestSameReaderContent(t *testing.T) {
	content := make([]byte, 200000)
	for i := range content {
		content[i] = byte(i * 7)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "a.jpg")
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}

	ok, err := SameReaderContent(bytes.NewReader(content), path, int64(len(content)))
	if err != nil || !ok {
		t.Fatalf("SameReaderContent(equal) = %v, %v; want true, nil", ok, err)
	}

	differ := bytes.Clone(content)
	differ[len(differ)/2] ^= 0xff
	ok, err = SameReaderContent(bytes.NewReader(differ), path, int64(len(content)))
	if err != nil || ok {
		t.Fatalf("SameReaderContent(different byte) = %v, %v; want false, nil", ok, err)
	}

	longer := append(bytes.Clone(content), 'x')
	ok, err = SameReaderContent(bytes.NewReader(longer), path, int64(len(content)))
	if err != nil || ok {
		t.Fatalf("SameReaderContent(one byte longer) = %v, %v; want false, nil", ok, err)
	}

	ok, err = SameReaderContent(bytes.NewReader(content), path, int64(len(content))+1)
	if err != nil || ok {
		t.Fatalf("SameReaderContent(size mismatch) = %v, %v; want false, nil", ok, err)
	}
}

// TestCopyUniqueSum pins that the copy carries the source bytes, the digest of
// those bytes and the source mtime.
func TestCopyUniqueSum(t *testing.T) {
	content := make([]byte, 150000)
	for i := range content {
		content[i] = byte(i % 251)
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src.jpg")
	if err := os.WriteFile(src, content, 0o644); err != nil {
		t.Fatal(err)
	}
	mtime := time.Unix(1700000000, 0)
	if err := os.Chtimes(src, mtime, mtime); err != nil {
		t.Fatal(err)
	}

	dst, sum, err := CopyUniqueSum(context.Background(), src, dir, "copy.jpg")
	if err != nil {
		t.Fatalf("CopyUniqueSum: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("copy content differs from source")
	}
	want := sha256.Sum256(content)
	if !bytes.Equal(sum, want[:]) {
		t.Fatalf("sum = %x, want %x", sum, want)
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.ModTime().Unix() != mtime.Unix() {
		t.Fatalf("copy mtime = %d, want %d", info.ModTime().Unix(), mtime.Unix())
	}
}

// TestVerifyCopy checks a good sum passes and same-length altered bytes fail
// with ErrCopyMismatch.
func TestVerifyCopy(t *testing.T) {
	content := []byte("some bytes that will be copied and then altered")
	dir := t.TempDir()
	path := filepath.Join(dir, "a.jpg")
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(content)
	if err := VerifyCopy(path, sum[:]); err != nil {
		t.Fatalf("VerifyCopy(good) = %v, want nil", err)
	}

	altered := bytes.Clone(content)
	altered[0] ^= 0xff
	if err := os.WriteFile(path, altered, 0o644); err != nil {
		t.Fatal(err)
	}
	err := VerifyCopy(path, sum[:])
	if !errors.Is(err, ErrCopyMismatch) {
		t.Fatalf("VerifyCopy(altered) = %v, want ErrCopyMismatch", err)
	}
}

// TestFreeSpace covers the missing-parent walk: a path under a temp dir that
// does not exist still resolves to the temp dir's filesystem.
func TestFreeSpace(t *testing.T) {
	avail, total, err := FreeSpace(filepath.Join(t.TempDir(), "missing", "child"))
	if err != nil {
		t.Fatalf("FreeSpace: %v", err)
	}
	if avail == 0 {
		t.Fatalf("FreeSpace avail = 0, want > 0")
	}
	if total < avail {
		t.Fatalf("FreeSpace total = %d, avail = %d; want total >= avail", total, avail)
	}
}
