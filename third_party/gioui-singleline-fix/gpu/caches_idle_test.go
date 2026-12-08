// SPDX-License-Identifier: Unlicense OR MIT

package gpu

import (
	"image"
	"testing"
	"time"
)

// countingRes is a cached resource that records its release.
type countingRes struct{ released bool }

func (c *countingRes) release() { c.released = true }

// TestTextureCacheExpiresIdleByWallClock covers the local texture-retention
// patch (ML-15): an idle app draws few frames, so an unused texture must also
// be released once it has been idle for textureKeepIdle of wall-clock time,
// not only after textureKeepFrames frames.
func TestTextureCacheExpiresIdleByWallClock(t *testing.T) {
	clock := time.Unix(1000, 0)
	c := newTextureCache()
	c.now = func() time.Time { return clock }

	idle := &texture{src: image.NewRGBA(image.Rect(0, 0, 4, 4))}
	key := textureCacheKey{handle: "idle"}
	c.put(key, idle)
	c.frame() // drawn in this frame

	clock = clock.Add(time.Second)
	c.frame() // a few idle frames: kept
	if _, ok := c.res[key]; !ok {
		t.Fatal("texture released after one idle second")
	}

	clock = clock.Add(textureKeepIdle)
	c.frame() // the frame the app schedules after textureKeepIdle
	if _, ok := c.res[key]; ok {
		t.Fatalf("texture kept after %v idle and 3 frames", textureKeepIdle+time.Second)
	}

	// A texture drawn every frame stays however long it lives.
	live := &countingRes{}
	lkey := textureCacheKey{handle: "live"}
	c.put(lkey, live)
	for range 5 {
		clock = clock.Add(textureKeepIdle)
		c.get(lkey)
		c.frame()
	}
	if live.released {
		t.Fatal("a texture in use every frame was released")
	}
}
