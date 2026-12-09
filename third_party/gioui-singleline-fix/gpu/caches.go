// SPDX-License-Identifier: Unlicense OR MIT

package gpu

import (
	"fmt"
	"image"
	"sort"
	"time"
	"unsafe"
)

type textureCacheKey struct {
	filter byte
	handle any
}

type textureCache struct {
	res map[textureCacheKey]resourceCacheValue
	// frameNum counts frame() calls. Local patch (texture-retention.patch):
	// upstream releases a texture the first frame it goes unused, so closing
	// a full-screen view re-uploads every texture behind it in one frame, and
	// scrolling back re-uploads what just left the screen.
	frameNum uint64
	// now returns the wall-clock time for idle expiry; a field for tests.
	now func() time.Time
}

type resourceCacheValue struct {
	used     bool
	lastUsed uint64 // frameNum of the last frame the resource was used in
	// lastUsedAt is the wall-clock time of that frame.
	lastUsedAt time.Time
	resource   resource
}

// Unused textures are kept for up to textureKeepFrames frames and
// textureKeepIdle of wall-clock time, and only while the unused ones together
// stay within textureKeepBytes of pixel data; past that the least recently
// used are released first. Gio only draws when something invalidates the
// window, so an idle app may never reach textureKeepFrames; the wall-clock
// limit lets a frame the app schedules after textureKeepIdle release them
// (and their CPU-side source images).
const (
	textureKeepFrames = 120
	textureKeepIdle   = 30 * time.Second
	textureKeepBytes  = 128 << 20
)

// opCache is like a resourceCache but using concrete types and a
// freelist instead of two maps to avoid runtime.mapaccess2 calls
// since benchmarking showed them as a bottleneck.
type opCache struct {
	// store the index + 1 in cache this key is stored in
	index map[opKey]int
	// list of indexes in cache that are free and can be used
	freelist []int
	cache    []opCacheValue
}

type opCacheValue struct {
	data pathData

	bounds image.Rectangle
	// the fields below are handled by opCache
	key  opKey
	keep bool
}

func newTextureCache() *textureCache {
	return &textureCache{
		res: make(map[textureCacheKey]resourceCacheValue),
		now: time.Now,
	}
}

func (r *textureCache) get(key textureCacheKey) (resource, bool) {
	v, exists := r.res[key]
	if !exists {
		return nil, false
	}
	if !v.used {
		v.used = true
		r.res[key] = v
	}
	return v.resource, exists
}

func (r *textureCache) put(key textureCacheKey, val resource) {
	v, exists := r.res[key]
	if exists && v.used {
		panic(fmt.Errorf("key exists, %v", key))
	}
	v.used = true
	v.resource = val
	r.res[key] = v
}

func (r *textureCache) frame() {
	r.frameNum++
	now := r.now()
	type idle struct {
		key      textureCacheKey
		lastUsed uint64
		bytes    int
	}
	// Pixel buffers drawn this frame. A streaming source (a video player that
	// re-wraps one reused *image.RGBA in a fresh ImageOp every frame) leaves an
	// idle texture per frame whose src is the very buffer just drawn again;
	// those can never be drawn again, so they are released at once instead of
	// filling the idle budget and evicting textures that will be (G5-03).
	// Buffers are keyed by their pixel array, not the *image.RGBA header: the
	// player builds a new header over the same Pix whenever the frame size
	// changes, and a texture under the old header is just as dead (ML-45).
	liveSrc := make(map[*uint8]struct{})
	for _, v := range r.res {
		if t, ok := v.resource.(*texture); ok && v.used {
			if p := srcPix(t); p != nil {
				liveSrc[p] = struct{}{}
			}
		}
	}
	var idles []idle
	idleBytes := 0
	for k, v := range r.res {
		if t, ok := v.resource.(*texture); ok && !v.used {
			if _, live := liveSrc[srcPix(t)]; live {
				delete(r.res, k)
				v.resource.release()
				continue
			}
		}
		switch {
		case v.used:
			v.used = false
			v.lastUsed = r.frameNum
			v.lastUsedAt = now
			r.res[k] = v
		case r.frameNum-v.lastUsed > textureKeepFrames || now.Sub(v.lastUsedAt) > textureKeepIdle:
			delete(r.res, k)
			v.resource.release()
		default:
			b := resourceBytes(v.resource)
			idleBytes += b
			idles = append(idles, idle{k, v.lastUsed, b})
		}
	}
	if idleBytes <= textureKeepBytes {
		return
	}
	sort.Slice(idles, func(i, j int) bool { return idles[i].lastUsed < idles[j].lastUsed })
	for _, it := range idles {
		if idleBytes <= textureKeepBytes {
			break
		}
		v := r.res[it.key]
		delete(r.res, it.key)
		v.resource.release()
		idleBytes -= it.bytes
	}
}

// srcPix returns the first byte of t's source pixel array, or nil.
func srcPix(t *texture) *uint8 {
	if t.src == nil {
		return nil
	}
	return unsafe.SliceData(t.src.Pix)
}

// resourceBytes estimates a cached resource's pixel memory.
func resourceBytes(res resource) int {
	if t, ok := res.(*texture); ok && t.src != nil {
		return 4 * t.src.Bounds().Dx() * t.src.Bounds().Dy()
	}
	return 0
}

func (r *textureCache) release() {
	for _, v := range r.res {
		v.resource.release()
	}
	r.res = nil
}

func newOpCache() *opCache {
	return &opCache{
		index:    make(map[opKey]int),
		freelist: make([]int, 0),
		cache:    make([]opCacheValue, 0),
	}
}

func (r *opCache) get(key opKey) (o opCacheValue, exist bool) {
	v := r.index[key]
	if v == 0 {
		return
	}
	r.cache[v-1].keep = true
	return r.cache[v-1], true
}

func (r *opCache) put(key opKey, val opCacheValue) {
	v := r.index[key]
	val.keep = true
	val.key = key
	if v == 0 {
		// not in cache
		i := len(r.cache)
		if len(r.freelist) > 0 {
			i = r.freelist[len(r.freelist)-1]
			r.freelist = r.freelist[:len(r.freelist)-1]
			r.cache[i] = val
		} else {
			r.cache = append(r.cache, val)
		}
		r.index[key] = i + 1
	} else {
		r.cache[v-1] = val
	}
}

func (r *opCache) frame() {
	r.freelist = r.freelist[:0]
	for i, v := range r.cache {
		r.cache[i].keep = false
		if v.keep {
			continue
		}
		if v.data.data != nil {
			v.data.release()
			r.cache[i].data.data = nil
		}
		delete(r.index, v.key)
		r.freelist = append(r.freelist, i)
	}
}

func (r *opCache) release() {
	for i := range r.cache {
		r.cache[i].keep = false
	}
	r.frame()
	r.index = nil
	r.freelist = nil
	r.cache = nil
}
