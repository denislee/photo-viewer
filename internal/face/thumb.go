package face

import (
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"math"
	"os"
	"path/filepath"

	"golang.org/x/image/draw"

	"github.com/dns/photo-viewer/internal/cache"
	"github.com/dns/photo-viewer/internal/imgfit"
)

// Face crop thumbnails (ThumbPath, EnsureThumbs, Avatar): the avatar
// source for the GUI's People views (ui/avatars.go) and the web /face/{id}
// route.

// FaceThumbSize is the longest edge of a cached face crop. 96px is large
// enough for a sidebar avatar without ballooning disk use.
const FaceThumbSize = 96

// FaceCrop names one face crop to materialize: its key (cache.FaceCropKey,
// which names the output file via ThumbPath), its bbox in the 256 px
// thumbnail's pixel space (x, y, w, h — what face_recognition reported) and
// its normalised box. With a normalised box the crop is cut from any
// rendition of the photo, so a larger tier gives a sharper avatar (FR-10);
// without one, srcThumb must be the 256 px thumbnail the bbox refers to.
type FaceCrop struct {
	Key  string
	BBox [4]int
	NBox [4]float64
}

// CropFor returns the crop of a stored face.
func CropFor(f cache.Face) FaceCrop {
	return FaceCrop{Key: cache.FaceCropKey(f.Path, f.NBox, f.ID), BBox: f.BBox, NBox: f.NBox}
}

// Avatar returns the path of f's avatar crop, building it when missing. A
// crop already on disk is served with no index or thumbnail-store work
// (UI-08). A missing one is cut from the smallest fresh rendition larger
// than the 256 px thumbnail when one exists (no generation), else from the
// 256 px thumbnail itself (FR-10). store is the 256 px store. A thumbnail that
// has to be generated is built at prio under ctx (WS-3): the web /face route
// passes the request context and cache.PrioBackground, as /thumb does, so a
// browser walking /people yields to the GUI and stops when it leaves; the GUI
// passes cache.PrioInteractive.
func Avatar(ctx context.Context, prio cache.Prio, cacheDir string, idx *cache.Index, store *cache.ThumbStore, f cache.Face) (string, error) {
	c := CropFor(f)
	dst := ThumbPath(cacheDir, c.Key)
	if info, err := os.Stat(dst); err == nil && info.Size() > 0 {
		return dst, nil
	}
	e, ok := idx.GetEntry(f.Path)
	if !ok {
		return "", fmt.Errorf("face %d: %s is not indexed", f.ID, f.Path)
	}
	src := ""
	if cache.HasNBox(f.NBox) {
		src = store.LargerFresh(e)
	}
	if src == "" {
		var err error
		if src, err = store.PathCtx(ctx, e, prio); err != nil {
			return "", err
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	paths, errs := EnsureThumbs(cacheDir, src, []FaceCrop{c})
	return paths[0], errs[0]
}

// decodeSourceHook is a test-only seam (see thumb_test.go) invoked once per
// actual source decode, letting a test assert that EnsureThumbs decodes the
// source thumbnail exactly once no matter how many faces it crops (S-15).
var decodeSourceHook func(srcThumb string)

// ThumbPath returns the on-disk location of the cached crop named key (a
// cache.FaceCropKey), using the same first-2-hex-char sharding as
// cache.ThumbStore.
func ThumbPath(cacheDir, key string) string {
	return filepath.Join(cacheDir, cache.FacesDir, key[:2], key+".jpg")
}

// EnsureThumbs materializes the face crops for every entry in faces, decoding
// srcThumb at most once regardless of how many faces are requested. A group
// photo with N faces crops N times from a single decode instead of re-decoding
// the same JPEG N times (S-15).
//
// The returned slices run parallel to faces: paths[i] and errs[i] describe
// faces[i]. On success paths[i] is the canonical crop path (ThumbPath) and
// errs[i] is nil; on failure paths[i] is "" and errs[i] holds the error. Each
// crop is written lazily and atomically (tmp + rename) with the exact geometry
// and encoding of the single-face path — an already-cached crop is reused
// without touching the source, so if every face is already cached the source
// thumbnail is never opened or decoded.
func EnsureThumbs(cacheDir, srcThumb string, faces []FaceCrop) ([]string, []error) {
	paths := make([]string, len(faces))
	errs := make([]error, len(faces))

	// First pass: resolve already-cached crops and collect the ones still to
	// build. Decoding is deferred until we know at least one crop is missing,
	// staying lazy (a fully-cached source is never opened).
	pending := make([]int, 0, len(faces))
	for i := range faces {
		dst := ThumbPath(cacheDir, faces[i].Key)
		paths[i] = dst
		if info, err := os.Stat(dst); err == nil && info.Size() > 0 {
			continue
		}
		pending = append(pending, i)
	}
	if len(pending) == 0 {
		return paths, errs
	}

	src, err := decodeSource(srcThumb)
	if err != nil {
		for _, i := range pending {
			paths[i] = ""
			errs[i] = err
		}
		return paths, errs
	}

	for _, i := range pending {
		if err := writeCrop(paths[i], src, faces[i]); err != nil {
			paths[i] = ""
			errs[i] = err
		}
	}
	return paths, errs
}

// decodeSource opens and decodes the source thumbnail. It is the single point
// through which EnsureThumbs decodes, so decodeSourceHook counts real decodes.
func decodeSource(srcThumb string) (image.Image, error) {
	if decodeSourceHook != nil {
		decodeSourceHook(srcThumb)
	}
	in, err := os.Open(srcThumb)
	if err != nil {
		return nil, err
	}
	defer in.Close()
	src, _, err := image.Decode(in)
	if err != nil {
		return nil, err
	}
	return src, nil
}

// cropRect is the face's rectangle in src: the normalised box scaled to
// src's size when there is one, else the pixel bbox.
func cropRect(src image.Rectangle, c FaceCrop) (image.Rectangle, error) {
	if cache.HasNBox(c.NBox) {
		w, h := float64(src.Dx()), float64(src.Dy())
		x0 := src.Min.X + int(math.Round(c.NBox[0]*w))
		y0 := src.Min.Y + int(math.Round(c.NBox[1]*h))
		x1 := src.Min.X + int(math.Round((c.NBox[0]+c.NBox[2])*w))
		y1 := src.Min.Y + int(math.Round((c.NBox[1]+c.NBox[3])*h))
		return image.Rect(x0, y0, x1, y1).Intersect(src), nil
	}
	x, y, w, h := c.BBox[0], c.BBox[1], c.BBox[2], c.BBox[3]
	if w <= 0 || h <= 0 {
		return image.Rectangle{}, errors.New("face: bbox has zero dimension")
	}
	return image.Rect(x, y, x+w, y+h).Intersect(src), nil
}

// writeCrop scales the face's sub-rect of src into a face-thumb-sized RGBA
// and writes it atomically to dst.
func writeCrop(dst string, src image.Image, c FaceCrop) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	rect, err := cropRect(src.Bounds(), c)
	if err != nil {
		return err
	}
	if rect.Empty() {
		return errors.New("face: bbox does not intersect source image")
	}

	// Scale straight from the sub-rect of src into the final RGBA — the
	// scaler accepts a source rectangle, so the intermediate "cropped"
	// RGBA the older code allocated and copied into was unnecessary.
	tw, th := imgfit.Within(rect.Dx(), rect.Dy(), FaceThumbSize)
	scaled := image.NewRGBA(image.Rect(0, 0, tw, th))
	draw.ApproxBiLinear.Scale(scaled, scaled.Bounds(), src, rect, draw.Src, nil)

	// A unique temp per writer (ML-31): two builders of one crop (the GUI and
	// the web server) no longer share a fixed dst+".tmp", and the ".tmp" suffix
	// lets the cache's startup sweep reclaim one a crash strands here.
	out, err := os.CreateTemp(filepath.Dir(dst), filepath.Base(dst)+"-*.tmp")
	if err != nil {
		return err
	}
	tmp := out.Name()
	if err := jpeg.Encode(out, scaled, &jpeg.Options{Quality: 82}); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}
