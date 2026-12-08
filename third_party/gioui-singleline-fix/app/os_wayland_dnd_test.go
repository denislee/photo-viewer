// SPDX-License-Identifier: Unlicense OR MIT

//go:build ((linux && !android) || freebsd) && !nowayland
// +build linux,!android freebsd
// +build !nowayland

package app

import (
	"bytes"
	"io"
	"os"
	"testing"
	"time"
)

// TestWriteDragDataGivesUpOnStalledReceiver covers ML-26: a drop target that
// keeps its pipe open without reading must not park the writer forever once
// the payload is larger than the pipe buffer.
func TestWriteDragDataGivesUpOnStalledReceiver(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	data := bytes.Repeat([]byte("file:///a/very/long/path.jpg\r\n"), 1<<16) // ~2 MB
	done := make(chan error, 1)
	go func() { done <- writeDragData(int(w.Fd()), data, 100*time.Millisecond) }()
	select {
	case err := <-done:
		if err != errDragStalled {
			t.Fatalf("writeDragData = %v, want errDragStalled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("writeDragData blocked on a receiver that never reads")
	}
}

// TestWriteDragDataDeliversEverything checks a reading receiver gets the whole
// payload through the non-blocking writer.
func TestWriteDragDataDeliversEverything(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	data := bytes.Repeat([]byte("0123456789abcdef"), 1<<15) // 512 KiB
	got := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(r)
		got <- b
	}()
	if err := writeDragData(int(w.Fd()), data, 5*time.Second); err != nil {
		t.Fatalf("writeDragData: %v", err)
	}
	w.Close()
	if b := <-got; !bytes.Equal(b, data) {
		t.Fatalf("receiver got %d bytes, want %d", len(b), len(data))
	}
}
