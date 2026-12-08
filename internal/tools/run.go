package tools

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Error is a failed external-tool run: the tool's name, its trimmed stderr, and
// the exec error.
type Error struct {
	Name   string
	Stderr string
	Err    error
}

// Error reports "<name>: <first stderr line>: <err>", or "<name>: <err>" when
// the tool wrote nothing to stderr. Only the first stderr line is kept: a
// failing exiftool or ffmpeg often adds warning lines that would spam logs. The
// full text stays in Stderr.
func (e *Error) Error() string {
	if e.Stderr != "" {
		first, _, _ := strings.Cut(e.Stderr, "\n")
		return fmt.Sprintf("%s: %s: %v", e.Name, first, e.Err)
	}
	return fmt.Sprintf("%s: %v", e.Name, e.Err)
}

// Unwrap returns the underlying exec error so errors.Is/As can reach it.
func (e *Error) Unwrap() error { return e.Err }

// Run runs name with args under ctx (stdin fed from stdin when non-nil) and
// returns its stdout. stderr is captured; a failed run returns the stdout so
// far and a *Error.
func Run(ctx context.Context, stdin io.Reader, name string, args ...string) ([]byte, error) {
	if h := runHook.Load(); h != nil {
		(*h)(name, args)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	// After ctx kills the tool, a grandchild that inherited its pipes (sudo's
	// child, a shell's) could otherwise hold Wait open indefinitely (ML-22).
	cmd.WaitDelay = runWaitDelay
	// stdout is the product for several callers (an extracted preview, a
	// piped JPEG), so it is not capped. stderr is diagnostics only: a corrupt
	// hour-long video makes ffmpeg print megabytes of per-frame errors, so
	// keep just its head and tail.
	var out bytes.Buffer
	stderr := &prefixSuffixSaver{N: stderrKeep}
	cmd.Stdout = &out
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return out.Bytes(), &Error{Name: name, Stderr: strings.TrimSpace(string(stderr.Bytes())), Err: err}
	}
	return out.Bytes(), nil
}

// runWaitDelay bounds how long Run waits for the tool's pipes to close after
// ctx kills it. A var only so tests can shrink it.
var runWaitDelay = 5 * time.Second

// stderrKeep is how many bytes of stderr Run keeps at each end.
const stderrKeep = 32 << 10

// prefixSuffixSaver is an io.Writer that keeps the first N and the last N
// bytes written to it, dropping the middle (the shape os/exec uses for
// ExitError.Stderr).
type prefixSuffixSaver struct {
	N         int
	prefix    []byte
	suffix    []byte // ring buffer once len(suffix) == N
	suffixOff int    // offset to write into suffix
	skipped   int64
}

func (w *prefixSuffixSaver) Write(p []byte) (int, error) {
	lenp := len(p)
	p = w.fill(&w.prefix, p)
	// Only keep the last w.N bytes of suffix data.
	if overage := len(p) - w.N; overage > 0 {
		p = p[overage:]
		w.skipped += int64(overage)
	}
	p = w.fill(&w.suffix, p)
	// w.suffix is full now if p is non-empty. Overwrite it in a circle.
	for len(p) > 0 {
		n := copy(w.suffix[w.suffixOff:], p)
		p = p[n:]
		w.skipped += int64(n)
		w.suffixOff += n
		if w.suffixOff == w.N {
			w.suffixOff = 0
		}
	}
	return lenp, nil
}

// fill appends up to len(p) bytes of p to *dst, such that *dst does not grow
// larger than w.N. It returns the un-appended suffix of p.
func (w *prefixSuffixSaver) fill(dst *[]byte, p []byte) []byte {
	if remain := w.N - len(*dst); remain > 0 {
		add := min(len(p), remain)
		*dst = append(*dst, p[:add]...)
		p = p[add:]
	}
	return p
}

// Bytes returns the kept head, a note of how much was dropped, and the tail.
func (w *prefixSuffixSaver) Bytes() []byte {
	if w.suffix == nil {
		return w.prefix
	}
	if w.skipped == 0 {
		return append(w.prefix, w.suffix...)
	}
	var buf bytes.Buffer
	buf.Grow(len(w.prefix) + len(w.suffix) + 50)
	buf.Write(w.prefix)
	buf.WriteString("\n... omitting ")
	buf.WriteString(strconv.FormatInt(w.skipped, 10))
	buf.WriteString(" bytes ...\n")
	buf.Write(w.suffix[w.suffixOff:])
	buf.Write(w.suffix[:w.suffixOff])
	return buf.Bytes()
}

// runHook observes every Run before it starts; nil in production.
var runHook atomic.Pointer[func(name string, args []string)]

// SetRunHook installs fn to observe every Run (name and arguments) and returns
// a function that removes it. It is a test seam: tests elsewhere use it to
// count forks of a tool (TC-04) or check the arguments one was given (TC-05).
func SetRunHook(fn func(name string, args []string)) (restore func()) {
	runHook.Store(&fn)
	return func() { runHook.Store(nil) }
}
