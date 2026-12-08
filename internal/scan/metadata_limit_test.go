package scan

import (
	"bytes"
	"io"
	"testing"

	"github.com/rwcarlsen/goexif/exif"
)

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// bigTIFF is a little-endian TIFF header followed by size bytes of zeros: the
// shape of a TIFF-family RAW, which goexif ReadAlls before parsing.
func bigTIFF(size int64) *countingReader {
	hdr := []byte{'I', 'I', 42, 0, 8, 0, 0, 0}
	return &countingReader{r: io.MultiReader(bytes.NewReader(hdr), io.LimitReader(zeroReader{}, size))}
}

// TestGoexifFallbackReadIsBounded is the ML-32 regression: the goexif fallback
// reads at most exifScanLimit bytes of a TIFF-family file. The negative control
// shows a bare exif.Decode reading the whole stream.
func TestGoexifFallbackReadIsBounded(t *testing.T) {
	old := exifScanLimit
	exifScanLimit = 1 << 20
	t.Cleanup(func() { exifScanLimit = old })
	const size = 16 << 20

	r := bigTIFF(size)
	_, _ = decodeExifLimited(r)
	if r.n > exifScanLimit {
		t.Errorf("goexif fallback read %d bytes, want at most %d", r.n, exifScanLimit)
	}

	t.Run("negative control: unbounded decode", func(t *testing.T) {
		r := bigTIFF(size)
		_, _ = exif.Decode(r)
		if r.n < size {
			t.Errorf("expected exif.Decode to read the whole %d-byte stream, read %d", size, r.n)
		}
	})
}
