package ui

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/scan"
)

// tiffTrailingIFD returns an uncompressed 8-bit gray TIFF declaring w×h whose
// body is bodyLen zero bytes and whose IFD comes last, where libtiff writers
// put it.
func tiffTrailingIFD(w, h, bodyLen int) []byte {
	le := binary.LittleEndian
	out := make([]byte, 8+bodyLen, 8+bodyLen+2+9*12+4)
	copy(out, "II*\x00")
	le.PutUint32(out[4:], uint32(8+bodyLen))
	entries := [][3]uint32{ // tag, type (3 SHORT, 4 LONG), value
		{256, 4, uint32(w)}, {257, 4, uint32(h)}, {258, 3, 8}, {259, 3, 1}, {262, 3, 1},
		{273, 4, 8}, {277, 3, 1}, {278, 4, uint32(h)}, {279, 4, uint32(bodyLen)},
	}
	out = le.AppendUint16(out, uint16(len(entries)))
	for _, e := range entries {
		out = le.AppendUint16(out, uint16(e[0]))
		out = le.AppendUint16(out, uint16(e[1]))
		out = le.AppendUint32(out, 1)
		out = le.AppendUint32(out, e[2])
	}
	return le.AppendUint32(out, 0)
}

// TestDecodeOriginalTIFFBudgetBeforeRead pins ML-35 in the viewer: an
// over-budget TIFF (IFD at the end of a 24 MB file) falls back to the display
// rendition from its header, without reading the original into memory.
func TestDecodeOriginalTIFFBudgetBeforeRead(t *testing.T) {
	src := filepath.Join(t.TempDir(), "scan.tif")
	if err := os.WriteFile(src, tiffTrailingIFD(20000, 20000, 24<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	mod := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(src, mod, mod); err != nil {
		t.Fatal(err)
	}
	e := cache.Entry{Path: src, Type: scan.TypePhoto, ThumbID: cache.ThumbIDFor(src), ModTime: mod}

	cacheDir := t.TempDir()
	display, err := cache.NewDisplayStore(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	// A fresh display rendition, as ffmpeg would have written it.
	rend := filepath.Join(cacheDir, cache.DisplayDir, e.ThumbID[:2], e.ThumbID+".jpg")
	if err := os.MkdirAll(filepath.Dir(rend), 0o755); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 64, 64)), nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rend, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(rend, mod, mod); err != nil {
		t.Fatal(err)
	}

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	d, ok := decodeOriginal(context.Background(), e, image.Pt(64, 64), display)
	runtime.ReadMemStats(&after)
	if !ok || d.sz != image.Pt(64, 64) {
		t.Fatalf("decodeOriginal(over-budget TIFF) = %v, %v; want the 64x64 display rendition", d.sz, ok)
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 4<<20 {
		t.Errorf("falling back from a 24 MB TIFF allocated %d MB, want < 4 MB", alloc>>20)
	}
}
