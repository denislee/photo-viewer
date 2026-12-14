package fsutil

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
)

// SameReaderContent reports whether r holds exactly the bytes of path, whose
// size is expected to be size. It stats path first and returns false on a size
// mismatch, then compares block by block, stopping at the first difference. A
// reader that ends before or after the file counts as a difference.
func SameReaderContent(r io.Reader, path string, size int64) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	if info.Size() != size {
		return false, nil
	}

	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()

	const block = 64 * 1024
	bufR := make([]byte, block)
	bufF := make([]byte, block)
	for {
		nr, er := io.ReadFull(r, bufR)
		nf, ef := io.ReadFull(f, bufF)
		if nr != nf || !bytes.Equal(bufR[:nr], bufF[:nf]) {
			return false, nil
		}
		if er != nil || ef != nil {
			for _, e := range []error{er, ef} {
				if e != nil && e != io.EOF && e != io.ErrUnexpectedEOF {
					return false, e
				}
			}
			return true, nil
		}
	}
}

// CopyUniqueSum is CopyUnique that also returns the SHA-256 of the bytes
// written. The source is wrapped so writeUnique cannot take the kernel copy
// path; the digest covers exactly the bytes read from src.
func CopyUniqueSum(ctx context.Context, src, dir, base string) (dst string, sum []byte, err error) {
	in, err := os.Open(src)
	if err != nil {
		return "", nil, err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return "", nil, err
	}
	h := sha256.New()
	reader := io.TeeReader(struct{ io.Reader }{in}, h)
	dst, err = writeUnique(ctx, dir, base, reader, info.ModTime())
	if err != nil {
		return "", nil, err
	}
	return dst, h.Sum(nil), nil
}

// MoveUniqueDeferredSum is MoveUniqueDeferred that also returns the SHA-256 of
// the copy when a cross-device copy was needed. sum is nil when src was
// renamed.
func MoveUniqueDeferredSum(ctx context.Context, src, dir, base string) (dst string, copied bool, sum []byte, err error) {
	dst, err = RenameUnique(src, func(n int) string { return SuffixName(dir, base, n) })
	if !errors.Is(err, syscall.EXDEV) {
		return dst, false, nil, err
	}
	dst, sum, err = CopyUniqueSum(ctx, src, dir, base)
	if err != nil {
		return "", false, nil, err
	}
	return dst, true, sum, nil
}

// ErrCopyMismatch reports a copy whose contents differ from the bytes read
// from its source.
var ErrCopyMismatch = errors.New("copy does not match the bytes read from its source")

// verifyCopy is VerifyCopy, a seam so tests can simulate a copy corrupted on
// its way to disk.
var verifyCopy = VerifyCopy

// VerifyCopy re-reads path from disk and checks its SHA-256 against sum.
func VerifyCopy(path string, sum []byte) error {
	_ = DropCache(path)
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, struct{ io.Reader }{f}); err != nil {
		return err
	}
	if !bytes.Equal(h.Sum(nil), sum) {
		return fmt.Errorf("%s: %w", path, ErrCopyMismatch)
	}
	return nil
}
