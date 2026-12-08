package ui

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/scan"
)

// TestDecodeOriginalOverBudgetUsesDisplay pins ML-04 in the viewer: an
// original beyond the in-process decode budget (a PNG declaring 16000×16000)
// is not decoded; the viewer shows the display rendition instead.
func TestDecodeOriginalOverBudgetUsesDisplay(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	bomb := buf.Bytes()
	binary.BigEndian.PutUint32(bomb[16:], 16000)
	binary.BigEndian.PutUint32(bomb[20:], 16000)
	binary.BigEndian.PutUint32(bomb[29:], crc32.ChecksumIEEE(bomb[12:29]))
	src := filepath.Join(t.TempDir(), "bomb.png")
	if err := os.WriteFile(src, bomb, 0o644); err != nil {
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
	buf.Reset()
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 640, 640)), nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rend, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(rend, mod, mod); err != nil {
		t.Fatal(err)
	}

	d, ok := decodeOriginal(context.Background(), e, image.Pt(800, 800), display)
	if !ok {
		t.Fatal("decodeOriginal(over-budget original) failed, want the display rendition")
	}
	if d.sz != image.Pt(640, 640) {
		t.Errorf("decoded %v, want the 640x640 display rendition", d.sz)
	}
}
