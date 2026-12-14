package thumb

import (
	"image"
	"math"
	"sync"
)

// The fixed-point CatmullRom resampler (TC-06). x/image/draw's kernel scaler
// is generic — float64 arithmetic through image.Image accessors in two full
// passes — and was most of a thumbnail's generation time (14 of 22 ms for the
// 512 tier). This one handles the case that matters, *image.RGBA in and out
// (libjpeg-turbo decodes to it), with the same kernel and the same
// contributor ranges, but integer weights and one row of scratch:
//
//   - weights are quantized to wBits fractional bits per output coordinate and
//     adjusted to sum to exactly 1<<wBits, so flat areas stay exact;
//   - the vertical pass runs first, one output row at a time, into a
//     source-width int32 row; the horizontal pass then reads that row. The
//     arithmetic cost equals x-first, but the scratch is one row instead of
//     the dw×sh float64 plane x/image keeps (up to 124 MB, T5-04).
//
// Results match draw.CatmullRom within ±1 per channel (rounding).

const wBits = 14

// taps is the contributor table of one axis: for output coordinate i, the
// source coordinates idx[off[i]:off[i+1]] with weights w[off[i]:off[i+1]].
type taps struct {
	off []int32
	idx []int32
	w   []int32
}

// catmullRom is the kernel x/image/draw's CatmullRom uses (support 2).
func catmullRom(t float64) float64 {
	if t < 1 {
		return (1.5*t-2.5)*t*t + 1
	}
	return ((-0.5*t+2.5)*t-4)*t + 2
}

// newTaps builds the contributor table mapping sw source samples to dw output
// samples. The ranges and the kernel argument follow x/image/draw's
// newDistrib exactly, so the two resamplers weigh the same source pixels.
func newTaps(dw, sw int) *taps {
	const support = 2.0
	scale := float64(sw) / float64(dw)
	halfWidth, argScale := support, 1.0
	if scale > 1 {
		halfWidth *= scale
		argScale = 1 / scale
	}
	t := &taps{off: make([]int32, dw+1)}
	var fw []float64
	for x := range dw {
		center := (float64(x)+0.5)*scale - 0.5
		lo := max(int(math.Floor(center-halfWidth)), 0)
		hi := min(int(math.Ceil(center+halfWidth)), sw)
		start := len(t.idx)
		fw = fw[:0]
		total := 0.0
		for c := lo; c < hi; c++ {
			d := math.Abs((center - float64(c)) * argScale)
			if d >= support {
				continue
			}
			w := catmullRom(d)
			if w == 0 {
				continue
			}
			total += w
			t.idx = append(t.idx, int32(c))
			fw = append(fw, w)
		}
		// Quantize, then put the rounding residual on the largest weight so
		// the integer weights sum to exactly 1<<wBits.
		sum, big := int32(0), 0
		for k, w := range fw {
			q := int32(math.Round(w / total * (1 << wBits)))
			t.w = append(t.w, q)
			sum += q
			if math.Abs(w) > math.Abs(fw[big]) {
				big = k
			}
		}
		if len(fw) > 0 {
			t.w[start+big] += 1<<wBits - sum
		}
		t.off[x+1] = int32(len(t.idx))
	}
	return t
}

type tapsKey struct{ dw, sw int }

// tapsCache holds tables by size; thumbnails come in a handful of sizes. It is
// dropped wholesale past a bound, like the x/image scaler cache. A table costs
// about 32 bytes per source sample (scale·4 taps of index + weight per output
// sample), so the bound is in bytes as well as entries (TH-8): large PNG/TIFF
// scans (12000 px → ~0.4 MB per axis) would otherwise pin tens of MB.
var (
	tapsMu         sync.Mutex
	tapsCache      = map[tapsKey]*taps{}
	tapsCacheBytes int
)

const (
	// tapsCacheMaxEntries bounds the number of cached tables.
	tapsCacheMaxEntries = 128
	// tapsCacheBudget bounds the cached tables' total size.
	tapsCacheBudget = 4 << 20
	// tapsCacheMaxTable is the largest table worth caching; a bigger one (a
	// huge source, seen once) is built per call and left to the GC.
	tapsCacheMaxTable = tapsCacheBudget / 8
)

// bytes is the size of t's three slices.
func (t *taps) bytes() int { return 4 * (cap(t.off) + cap(t.idx) + cap(t.w)) }

func cachedTaps(dw, sw int) *taps {
	k := tapsKey{dw, sw}
	tapsMu.Lock()
	defer tapsMu.Unlock()
	if t, ok := tapsCache[k]; ok {
		return t
	}
	t := newTaps(dw, sw)
	n := t.bytes()
	if n > tapsCacheMaxTable {
		return t
	}
	if len(tapsCache) >= tapsCacheMaxEntries || tapsCacheBytes+n > tapsCacheBudget {
		tapsCache = map[tapsKey]*taps{}
		tapsCacheBytes = 0
	}
	tapsCache[k] = t
	tapsCacheBytes += n
	return t
}

// rowPool recycles the vertical pass's source-width accumulator row.
var rowPool = sync.Pool{New: func() any { return new([]int32) }}

// resampleRGBA CatmullRom-resamples the sr region of src into the dr region of
// dst. Both rectangles must lie within their images.
func resampleRGBA(dst *image.RGBA, dr image.Rectangle, src *image.RGBA, sr image.Rectangle) {
	dw, dh := dr.Dx(), dr.Dy()
	sw, sh := sr.Dx(), sr.Dy()
	if dw <= 0 || dh <= 0 || sw <= 0 || sh <= 0 {
		return
	}
	xt := cachedTaps(dw, sw)
	yt := cachedTaps(dh, sh)

	rp := rowPool.Get().(*[]int32)
	defer rowPool.Put(rp)
	n := sw * 4
	if cap(*rp) < n {
		*rp = make([]int32, n)
	}
	row := (*rp)[:n]

	const half = 1 << (2*wBits - 1)
	for y := range dh {
		// Vertical: row = Σ w · source row, at wBits fractional bits.
		for k := yt.off[y]; k < yt.off[y+1]; k++ {
			w := yt.w[k]
			o := src.PixOffset(sr.Min.X, sr.Min.Y+int(yt.idx[k]))
			srow := src.Pix[o : o+n : o+n]
			if k == yt.off[y] {
				for i, v := range srow {
					row[i] = int32(v) * w
				}
				continue
			}
			for i, v := range srow {
				row[i] += int32(v) * w
			}
		}
		// Horizontal: each output pixel = Σ w · row pixel, then back to 8 bits.
		o := dst.PixOffset(dr.Min.X, dr.Min.Y+y)
		drow := dst.Pix[o : o+dw*4 : o+dw*4]
		for x := range dw {
			var r, g, b, a int64
			lo, hi := xt.off[x], xt.off[x+1]
			for k, si := range xt.idx[lo:hi] {
				w := int64(xt.w[lo+int32(k)])
				p := row[si*4 : si*4+4 : si*4+4]
				r += int64(p[0]) * w
				g += int64(p[1]) * w
				b += int64(p[2]) * w
				a += int64(p[3]) * w
			}
			d := drow[x*4 : x*4+4 : x*4+4]
			d[0] = clamp8((r + half) >> (2 * wBits))
			d[1] = clamp8((g + half) >> (2 * wBits))
			d[2] = clamp8((b + half) >> (2 * wBits))
			d[3] = clamp8((a + half) >> (2 * wBits))
		}
	}
}

func clamp8(v int64) uint8 {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return uint8(v)
}
