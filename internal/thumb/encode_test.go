package thumb

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"math/rand"
	"runtime"
	"testing"

	"golang.org/x/image/draw"
)

func TestEncodeJPEGDecodes(t *testing.T) {
	const w, h = 96, 64
	rgba := image.NewRGBA(image.Rect(0, 0, w, h))
	nrgba := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			c := color.RGBA{R: uint8(x * 2), G: uint8(y * 3), B: uint8(x + y), A: 0xff}
			rgba.SetRGBA(x, y, c)
			nrgba.SetNRGBA(x, y, color.NRGBA(c))
		}
	}
	for _, tc := range []struct {
		name string
		img  image.Image
	}{
		{"rgba", rgba},
		{"nrgba", nrgba},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := EncodeJPEG(&buf, tc.img, 82); err != nil {
				t.Fatalf("EncodeJPEG: %v", err)
			}
			dec, err := jpeg.Decode(bytes.NewReader(buf.Bytes()))
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if b := dec.Bounds(); b != image.Rect(0, 0, w, h) {
				t.Fatalf("decoded bounds %v, want %dx%d", b, w, h)
			}
		})
	}
}

// randomRGBA returns an opaque w×h image of random pixels.
func randomRGBA(seed int64, w, h int) *image.RGBA {
	rng := rand.New(rand.NewSource(seed))
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = uint8(rng.Intn(256))
	}
	for i := 3; i < len(img.Pix); i += 4 {
		img.Pix[i] = 0xff
	}
	return img
}

// maxChannelDiff returns the largest per-channel difference of two equally
// sized images.
func maxChannelDiff(a, b *image.RGBA) int {
	m := 0
	for i := range a.Pix {
		d := int(a.Pix[i]) - int(b.Pix[i])
		m = max(m, d, -d)
	}
	return m
}

// TestScaleCatmullRomMatchesKernelScale covers TC-06: the fixed-point
// resampler matches x/image/draw's CatmullRom within ±1 per channel across
// downscales at and beyond 2×, odd sizes, extreme aspect ratios (the imgfit
// clamp cases, down to one pixel wide), an upscale, and a sub-image source.
func TestScaleCatmullRomMatchesKernelScale(t *testing.T) {
	cases := []struct{ sw, sh, dw, dh int }{
		{300, 200, 150, 100},
		{504, 378, 256, 192},
		{1008, 756, 512, 384},
		{2520, 1890, 2048, 1536},
		{257, 131, 97, 51},
		{4000, 3, 256, 1},
		{3, 4000, 1, 256},
		{100, 75, 256, 192},
	}
	for i, c := range cases {
		src := randomRGBA(int64(i), c.sw, c.sh)
		want := image.NewRGBA(image.Rect(0, 0, c.dw, c.dh))
		draw.CatmullRom.Scale(want, want.Rect, src, src.Bounds(), draw.Src, nil)
		// Twice: the second run reuses the cached tables and still matches.
		for run := range 2 {
			got := image.NewRGBA(image.Rect(0, 0, c.dw, c.dh))
			ScaleCatmullRom(got, got.Rect, src, src.Bounds())
			if d := maxChannelDiff(got, want); d > 1 {
				t.Fatalf("%dx%d→%dx%d run %d: max channel diff %d, want ≤ 1", c.sw, c.sh, c.dw, c.dh, run+1, d)
			}
		}
	}

	// A sub-image whose Rect does not start at the origin.
	full := randomRGBA(99, 400, 300)
	sub := full.SubImage(image.Rect(37, 21, 337, 221)).(*image.RGBA)
	want := image.NewRGBA(image.Rect(0, 0, 150, 100))
	draw.CatmullRom.Scale(want, want.Rect, sub, sub.Bounds(), draw.Src, nil)
	got := image.NewRGBA(image.Rect(0, 0, 150, 100))
	ScaleCatmullRom(got, got.Rect, sub, sub.Bounds())
	if d := maxChannelDiff(got, want); d > 1 {
		t.Fatalf("sub-image: max channel diff %d, want ≤ 1", d)
	}
}

// TestScaleParityCatchesNearest is the negative control for the parity test: a
// nearest-neighbour resample of the same random source is far outside ±1, so
// the tolerance actually tells the kernels apart.
func TestScaleParityCatchesNearest(t *testing.T) {
	src := randomRGBA(1, 504, 378)
	want := image.NewRGBA(image.Rect(0, 0, 256, 192))
	draw.CatmullRom.Scale(want, want.Rect, src, src.Bounds(), draw.Src, nil)
	nn := image.NewRGBA(want.Rect)
	draw.NearestNeighbor.Scale(nn, nn.Rect, src, src.Bounds(), draw.Src, nil)
	if d := maxChannelDiff(nn, want); d <= 1 {
		t.Fatalf("nearest-neighbour within ±%d of CatmullRom: the parity test cannot fail", d)
	}
}

// TestScaleCatmullRomFlatStaysExact checks the weight normalisation: a flat
// colour must come out unchanged at every pixel, including the edges.
func TestScaleCatmullRomFlatStaysExact(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 333, 177))
	for i := 0; i < len(src.Pix); i += 4 {
		src.Pix[i], src.Pix[i+1], src.Pix[i+2], src.Pix[i+3] = 200, 13, 77, 255
	}
	got := image.NewRGBA(image.Rect(0, 0, 101, 53))
	ScaleCatmullRom(got, got.Rect, src, src.Bounds())
	for i := 0; i < len(got.Pix); i += 4 {
		if got.Pix[i] != 200 || got.Pix[i+1] != 13 || got.Pix[i+2] != 77 || got.Pix[i+3] != 255 {
			t.Fatalf("pixel %d = %v, want flat (200,13,77,255)", i/4, got.Pix[i:i+4])
		}
	}
}

// TestScaleCatmullRomNonRGBAExact covers the fallback: a non-RGBA source at a
// large downscale (sw ≥ 8·dw, where x/image's dw×sh scratch is the smaller
// peak) still goes through x/image/draw and matches it exactly.
func TestScaleCatmullRomNonRGBAExact(t *testing.T) {
	rgba := randomRGBA(3, 1200, 200)
	src := image.NewNRGBA(rgba.Rect)
	copy(src.Pix, rgba.Pix)
	want := image.NewRGBA(image.Rect(0, 0, 150, 25))
	draw.CatmullRom.Scale(want, want.Rect, src, src.Bounds(), draw.Src, nil)
	got := image.NewRGBA(want.Rect)
	ScaleCatmullRom(got, got.Rect, src, src.Bounds())
	if !bytes.Equal(got.Pix, want.Pix) {
		t.Fatal("non-RGBA ScaleCatmullRom differs from draw.CatmullRom.Scale")
	}
}

// TestScaleCatmullRomNonRGBAConverted covers ML-04: a non-RGBA source at a
// modest downscale (sw < 8·dw) is converted to RGBA and takes the fixed-point
// resampler, which matches x/image/draw within ±1 per channel.
func TestScaleCatmullRomNonRGBAConverted(t *testing.T) {
	rgba := randomRGBA(3, 300, 200)
	for i := 3; i < len(rgba.Pix); i += 4 {
		rgba.Pix[i] = 0xff // opaque: NRGBA and RGBA then mean the same pixels
	}
	src := image.NewNRGBA(rgba.Rect)
	copy(src.Pix, rgba.Pix)
	want := image.NewRGBA(image.Rect(0, 0, 150, 100))
	draw.CatmullRom.Scale(want, want.Rect, src, src.Bounds(), draw.Src, nil)
	got := image.NewRGBA(want.Rect)
	ScaleCatmullRom(got, got.Rect, src, src.Bounds())
	if d := maxChannelDiff(got, want); d > 1 {
		t.Fatalf("converted non-RGBA: max channel diff %d, want ≤ 1", d)
	}
}

// TestScaleCatmullRomNonRGBAPeak pins ML-04's peak: scaling a non-RGBA source
// to a display-sized output must not allocate x/image/draw's dw×sh float64
// plane (32 bytes per sample, 48 MB here); converting the source costs 4 bytes
// per source pixel (12 MB).
func TestScaleCatmullRomNonRGBAPeak(t *testing.T) {
	const sw, sh, dw, dh = 2000, 1500, 1000, 750
	src := image.NewNRGBA(image.Rect(0, 0, sw, sh))
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	ScaleCatmullRom(dst, dst.Rect, src, src.Bounds())
	runtime.ReadMemStats(&after)
	alloc := after.TotalAlloc - before.TotalAlloc
	if plane := uint64(dw * sh * 32); alloc >= plane {
		t.Fatalf("ScaleCatmullRom(NRGBA %dx%d → %dx%d) allocated %d MB, the x/image scratch plane is %d MB", sw, sh, dw, dh, alloc>>20, plane>>20)
	}
}

// BenchmarkResample guards the TC-06 speed-up on the 512 tier's step
// (1/4-DCT-scaled 12 MP JPEG → 512) and the display tier's (5/8 → 2048):
// compare the fixed-point and x/image sub-benchmarks.
func BenchmarkResample(b *testing.B) {
	for _, c := range []struct {
		name           string
		sw, sh, dw, dh int
	}{
		{"256", 504, 378, 256, 192},
		{"512", 1008, 756, 512, 384},
		{"2048", 2520, 1890, 2048, 1536},
	} {
		src := randomRGBA(1, c.sw, c.sh)
		dst := image.NewRGBA(image.Rect(0, 0, c.dw, c.dh))
		b.Run(c.name+"/fixed", func(b *testing.B) {
			for b.Loop() {
				ScaleCatmullRom(dst, dst.Rect, src, src.Bounds())
			}
		})
		b.Run(c.name+"/xdraw", func(b *testing.B) {
			sc := draw.CatmullRom.NewScaler(c.dw, c.dh, c.sw, c.sh)
			for b.Loop() {
				sc.Scale(dst, dst.Rect, src, src.Bounds(), draw.Src, nil)
			}
		})
	}
}

func BenchmarkEncodeJPEG2048(b *testing.B) {
	const w, h = 2048, 1536
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			i := img.PixOffset(x, y)
			img.Pix[i+0] = uint8(x)
			img.Pix[i+1] = uint8(y)
			img.Pix[i+2] = uint8(x ^ y)
			img.Pix[i+3] = 0xff
		}
	}
	b.ReportAllocs()
	b.SetBytes(int64(w * h * 4))
	var buf bytes.Buffer
	for b.Loop() {
		buf.Reset()
		if err := EncodeJPEG(&buf, img, 82); err != nil {
			b.Fatal(err)
		}
	}
}
