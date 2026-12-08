package ui

import (
	"testing"
	"time"

	"gioui.org/io/input"
	"gioui.org/layout"
	"gioui.org/op"
)

// TestTextureExpirySchedulesOneFrame covers ML-15: after a frame the window
// asks for one more frame once GPU textures have idled out, and stops asking
// after that frame so an idle window stays idle.
func TestTextureExpirySchedulesOneFrame(t *testing.T) {
	var r input.Router
	var te textureExpiry
	frame := func(now time.Time) (time.Time, bool) {
		ops := new(op.Ops)
		gtx := layout.Context{Ops: ops, Now: now, Source: r.Source()}
		te.frame(gtx)
		r.Frame(ops)
		return r.WakeupTime()
	}
	t0 := time.Unix(1000, 0)
	at, ok := frame(t0)
	if !ok || at.Sub(t0) <= gpuTextureKeepIdle {
		t.Fatalf("wakeup = %v, %v; want one past %v", at.Sub(t0), ok, gpuTextureKeepIdle)
	}
	// Activity moves it forward.
	t1 := t0.Add(5 * time.Second)
	if at, ok = frame(t1); !ok || at.Sub(t1) <= gpuTextureKeepIdle {
		t.Fatalf("wakeup after activity = %v, %v", at.Sub(t1), ok)
	}
	// The scheduled frame asks for nothing more.
	if _, ok := frame(at); ok {
		t.Fatal("the expiry frame scheduled another wakeup")
	}
	// The next activity arms it again.
	if _, ok := frame(at.Add(time.Minute)); !ok {
		t.Fatal("a frame after the expiry did not re-arm the wakeup")
	}
}
