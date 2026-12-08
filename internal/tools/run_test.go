package tools

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestRunSuccessReturnsStdout checks the happy path: a clean run returns the
// tool's stdout and no error.
func TestRunSuccessReturnsStdout(t *testing.T) {
	t.Parallel()

	out, err := Run(context.Background(), nil, "sh", "-c", "echo out; echo err >&2")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got, want := string(out), "out\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
}

// TestRunFailureKeepsFirstStderrLine pins the error shape: the message carries
// the tool name, only the first stderr line, and the exec error, while the full
// stderr stays on the *Error.
func TestRunFailureKeepsFirstStderrLine(t *testing.T) {
	t.Parallel()

	_, err := Run(context.Background(), nil, "sh", "-c", "echo first >&2; echo second >&2; exit 3")
	if err == nil {
		t.Fatal("Run = nil error, want failure")
	}
	const want = "sh: first: exit status 3"
	if got := err.Error(); got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
	var te *Error
	if !errors.As(err, &te) {
		t.Fatalf("errors.As(*Error) = false for %T", err)
	}
	if got, want := te.Stderr, "first\nsecond"; got != want {
		t.Errorf("Stderr = %q, want %q", got, want)
	}
	var exitErr *exec.ExitError
	if !errors.As(errors.Unwrap(err), &exitErr) {
		t.Errorf("errors.Unwrap err = %T, want *exec.ExitError", errors.Unwrap(err))
	}
}

// TestRunFailureWithoutStderr checks the message falls back to "<name>: <err>"
// when the tool wrote nothing to stderr.
func TestRunFailureWithoutStderr(t *testing.T) {
	t.Parallel()

	_, err := Run(context.Background(), nil, "sh", "-c", "exit 1")
	if err == nil {
		t.Fatal("Run = nil error, want failure")
	}
	const want = "sh: exit status 1"
	if got := err.Error(); got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

// TestRunFeedsStdin checks that a non-nil stdin reaches the tool's stdin.
func TestRunFeedsStdin(t *testing.T) {
	t.Parallel()

	out, err := Run(context.Background(), strings.NewReader("hello stdin"), "sh", "-c", "cat")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got, want := string(out), "hello stdin"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
}

// TestRunCapsStderr is the ML-22 regression: a tool that floods stderr keeps
// only the head and tail of it in the *Error.
func TestRunCapsStderr(t *testing.T) {
	_, err := Run(context.Background(), nil, "sh", "-c", `head -c 1000000 /dev/zero | tr '\0' x >&2; echo TAIL-MARK >&2; exit 1`)
	var te *Error
	if !errors.As(err, &te) {
		t.Fatalf("want *Error, got %v", err)
	}
	if n := len(te.Stderr); n > 2*stderrKeep+100 {
		t.Errorf("Stderr kept %d bytes, want at most ~%d", n, 2*stderrKeep)
	}
	if !strings.Contains(te.Stderr, "omitting") || !strings.HasSuffix(te.Stderr, "TAIL-MARK") {
		t.Errorf("Stderr should keep the tail and mark the cut, got ...%q", te.Stderr[max(0, len(te.Stderr)-60):])
	}

	// A short stderr is kept whole.
	_, err = Run(context.Background(), nil, "sh", "-c", "echo short >&2; exit 1")
	if !errors.As(err, &te) || te.Stderr != "short" {
		t.Errorf("short stderr: got %v", err)
	}
}

// TestRunWaitDelay is the ML-22 WaitDelay regression: after the context kills
// the tool, a grandchild still holding its pipes no longer keeps Run waiting.
// The negative control (no WaitDelay) shows Run blocked until the grandchild
// exits.
func TestRunWaitDelay(t *testing.T) {
	run := func(delay time.Duration) time.Duration {
		old := runWaitDelay
		runWaitDelay = delay
		defer func() { runWaitDelay = old }()
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		start := time.Now()
		// "; true" keeps sh from exec'ing sleep, so the kill hits sh and the
		// sleep grandchild keeps stdout open.
		_, _ = Run(ctx, nil, "sh", "-c", "sleep 3; true")
		return time.Since(start)
	}
	if el := run(300 * time.Millisecond); el > 2*time.Second {
		t.Errorf("Run took %s after the context expired; WaitDelay did not apply", el)
	}
	t.Run("negative control: no WaitDelay", func(t *testing.T) {
		if el := run(0); el < 2500*time.Millisecond {
			t.Errorf("expected Run to wait for the grandchild (~3s), took %s", el)
		}
	})
}
