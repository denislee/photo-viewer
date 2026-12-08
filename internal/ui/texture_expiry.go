package ui

import (
	"time"

	"gioui.org/layout"
	"gioui.org/op"
)

// gpuTextureKeepIdle mirrors textureKeepIdle in the Gio fork's gpu/caches.go
// (texture-retention.patch): unused textures, and the CPU-side images behind
// them, are released by the first frame drawn after they have been idle that
// long.
const gpuTextureKeepIdle = 30 * time.Second

// textureExpiry makes sure that frame happens. Gio only draws when something
// invalidates the window, so after the user stops interacting (the viewer
// just closed, say) the textures it no longer draws would stay pinned until
// the next input (ML-15). It asks for one more frame gpuTextureKeepIdle after
// the last one, and none after that until something else draws.
// UI goroutine only.
type textureExpiry struct {
	at time.Time // the scheduled expiry frame; zero when none is pending
}

// frame is called once per FrameEvent, before the ops are submitted.
func (t *textureExpiry) frame(gtx layout.Context) {
	if !t.at.IsZero() && !gtx.Now.Before(t.at) && gtx.Now.Sub(t.at) < time.Second {
		// The expiry frame (a frame long after it means the wakeup was
		// missed, so re-arm): the GPU cache releases what idled out. Ask
		// for no more, so an idle window stays idle.
		t.at = time.Time{}
		return
	}
	t.at = gtx.Now.Add(gpuTextureKeepIdle + time.Second)
	gtx.Execute(op.InvalidateCmd{At: t.at})
}
