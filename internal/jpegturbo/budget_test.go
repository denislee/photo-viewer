package jpegturbo

import (
	"bytes"
	"errors"
	"testing"
)

// setSOFSize rewrites the frame size in data's SOF marker, leaving the scan
// data alone: a small file that declares a huge image (a decompression bomb).
func setSOFSize(t *testing.T, data []byte, w, h int) []byte {
	t.Helper()
	out := bytes.Clone(data)
	for i := 2; i+9 < len(out); {
		if out[i] != 0xFF {
			t.Fatalf("lost marker sync at %d", i)
		}
		m := out[i+1]
		seg := int(out[i+2])<<8 | int(out[i+3])
		if m >= 0xC0 && m <= 0xC2 {
			out[i+5], out[i+6] = byte(h>>8), byte(h)
			out[i+7], out[i+8] = byte(w>>8), byte(w)
			return out
		}
		i += 2 + seg
	}
	t.Fatal("no SOF marker")
	return nil
}

func TestBudgetScale(t *testing.T) {
	factors := [][2]int{{1, 1}, {3, 4}, {1, 2}, {3, 8}, {1, 4}, {1, 8}}
	// Fits: unchanged.
	if n, d, ok := budgetScale(factors, 200, 120, 1, 1, 24000); !ok || n != 1 || d != 1 {
		t.Errorf("fitting scale changed: %d/%d %v", n, d, ok)
	}
	// 1/1 = 24000 px, 3/4 = 150×90 = 13500, 1/2 = 6000 > 2000, 3/8 = 75×45 =
	// 3375, 1/4 = 50×30 = 1500: the largest within 2000 is 1/4.
	if n, d, ok := budgetScale(factors, 200, 120, 1, 1, 2000); !ok || n*4 != d {
		t.Errorf("budgetScale = %d/%d %v, want 1/4", n, d, ok)
	}
	if _, _, ok := budgetScale(factors, 200, 120, 1, 1, 100); ok {
		t.Error("budgetScale fit 1/8 (375 px) into 100 px")
	}
}

// TestDecodeFitRefusesBomb pins ML-04: a JPEG whose header declares
// 60000×60000 is refused from the header, with its Config, before libjpeg-turbo
// allocates anything for it — even at 1/8 scale it would be a 225 MB buffer.
func TestDecodeFitRefusesBomb(t *testing.T) {
	if !Available() {
		t.Skip("built without libjpeg-turbo")
	}
	bomb := setSOFSize(t, encodeJPEG(t, 64, 64), 60000, 60000)
	img, cfg, err := DecodeFit(bomb, func(int, int) (int, int) { return 1, 1 })
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("DecodeFit(60000x60000 bomb) = %v, %v; want ErrTooLarge", img != nil, err)
	}
	if cfg.Width != 60000 || cfg.Height != 60000 {
		t.Errorf("cfg = %+v, want the declared 60000x60000", cfg)
	}
}

// TestDecodeFitCapsOutput pins ML-04's output budget: a full-size request
// beyond the budget is DCT-scaled down to fit it, and an image that can't fit
// even at 1/8 returns ErrTooLarge.
func TestDecodeFitCapsOutput(t *testing.T) {
	if !Available() {
		t.Skip("built without libjpeg-turbo")
	}
	old := maxOutPixels
	t.Cleanup(func() { maxOutPixels = old })
	data := encodeJPEG(t, 200, 120)

	maxOutPixels = 2000
	img, _, err := DecodeFit(data, nil)
	if err != nil {
		t.Fatalf("DecodeFit under a 2000 px budget: %v", err)
	}
	if b := img.Bounds(); b.Dx()*b.Dy() > 2000 || b.Dx() != 50 {
		t.Errorf("decoded %v, want 50x30 (1/4) within the 2000 px budget", b)
	}

	maxOutPixels = 100
	if _, cfg, err := DecodeFit(data, nil); !errors.Is(err, ErrTooLarge) || cfg.Width != 200 {
		t.Errorf("DecodeFit under a 100 px budget = %+v, %v; want ErrTooLarge with the stored size", cfg, err)
	}
}

// asProgressive marks data's frame as progressive (SOF2), leaving the scan
// data alone: the header is a progressive JPEG's, which is all the
// coefficient budget looks at.
func asProgressive(t *testing.T, data []byte) []byte {
	t.Helper()
	out := bytes.Clone(data)
	for i := 2; i+3 < len(out); {
		m := out[i+1]
		if m == 0xC0 || m == 0xC1 {
			out[i+1] = 0xC2
			return out
		}
		i += 2 + (int(out[i+2])<<8 | int(out[i+3]))
	}
	t.Fatal("no SOF marker")
	return nil
}

// TestDecodeFitRefusesProgressiveOverCoefBudget pins ML-37: a progressive
// JPEG whose stored coefficients exceed the budget is refused with its
// Config, whatever the DCT scale asked for, while a baseline JPEG of the same
// size still decodes (it is decoded one MCU row at a time).
func TestDecodeFitRefusesProgressiveOverCoefBudget(t *testing.T) {
	if !Available() {
		t.Skip("built without libjpeg-turbo")
	}
	old := maxCoefBytes
	t.Cleanup(func() { maxCoefBytes = old })
	// 512×512 4:2:0: 2 B × (512² luma + 2 × 256² chroma) = 768 KB.
	maxCoefBytes = 512 << 10
	baseline := encodeJPEG(t, 512, 512)
	eighth := func(int, int) (int, int) { return 64, 64 }

	if _, _, err := DecodeFit(baseline, eighth); err != nil {
		t.Fatalf("baseline 512x512 under a 512 KB coefficient budget: %v", err)
	}
	img, cfg, err := DecodeFit(asProgressive(t, baseline), eighth)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("progressive 512x512 over a 512 KB coefficient budget = %v, %v; want ErrTooLarge", img != nil, err)
	}
	if cfg.Width != 512 || cfg.Height != 512 {
		t.Errorf("cfg = %+v, want the stored 512x512", cfg)
	}
}

func TestCoefBytes(t *testing.T) {
	for _, tc := range []struct {
		w, h, mw, mh, nc int
		want             int64
	}{
		{512, 512, 16, 16, 3, 2 * (512*512 + 2*256*256)}, // 4:2:0
		{512, 512, 8, 8, 3, 2 * 3 * 512 * 512},           // 4:4:4
		{512, 512, 8, 8, 1, 2 * 512 * 512},               // gray
		{100, 10, 16, 16, 3, 2 * (112*16 + 2*112*16/4)},  // MCU padding
	} {
		if got := coefBytes(tc.w, tc.h, tc.mw, tc.mh, tc.nc); got != tc.want {
			t.Errorf("coefBytes(%d,%d,%d,%d,%d) = %d, want %d", tc.w, tc.h, tc.mw, tc.mh, tc.nc, got, tc.want)
		}
	}
}
