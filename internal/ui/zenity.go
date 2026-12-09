package ui

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"sync"
)

// zenityCommand is the dialog binary; a var so tests can point it at a stub.
var zenityCommand = "zenity"

// zenityState ties every zenity child to one context that ShutdownZenity
// cancels at exit, so open pickers and warnings do not outlive the app as
// orphaned processes (B-6), and records which pickers are open so a repeated
// click does not stack a second copy of the same picker.
var zenityState struct {
	mu     sync.Mutex
	ctx    context.Context
	cancel context.CancelFunc
	open   map[string]bool // file-selection dialogs in flight, by title
}

// zenityContext returns the shared dialog context, creating it on first use.
func zenityContext() context.Context {
	zenityState.mu.Lock()
	defer zenityState.mu.Unlock()
	if zenityState.ctx == nil {
		zenityState.ctx, zenityState.cancel = context.WithCancel(context.Background())
	}
	return zenityState.ctx
}

// ShutdownZenity kills every open zenity dialog and makes later runZenity
// calls fail at once. The window calls it on exit.
func ShutdownZenity() {
	zenityContext()
	zenityState.mu.Lock()
	zenityState.cancel()
	zenityState.mu.Unlock()
}

// zenityPickerKey returns the dedupe key of a file-selection dialog (its
// title, which names the picker), or "" for any other dialog. Warnings are
// deduplicated per label by warnAsync instead.
func zenityPickerKey(args []string) string {
	if !slices.Contains(args, "--file-selection") {
		return ""
	}
	key := "file-selection"
	for _, a := range args {
		if t, ok := strings.CutPrefix(a, "--title="); ok {
			key += ":" + t
		}
	}
	return key
}

// runZenity invokes zenity with the given args and returns the trimmed stdout.
// Exit code 1 is "user cancelled" — return empty string with no error. A
// picker whose twin (same title) is still open is not opened again: the call
// returns "" as if cancelled. The child is killed when ShutdownZenity runs.
func runZenity(args ...string) (string, error) {
	ctx := zenityContext()
	if key := zenityPickerKey(args); key != "" {
		zenityState.mu.Lock()
		if zenityState.open[key] {
			zenityState.mu.Unlock()
			return "", nil
		}
		if zenityState.open == nil {
			zenityState.open = map[string]bool{}
		}
		zenityState.open[key] = true
		zenityState.mu.Unlock()
		defer func() {
			zenityState.mu.Lock()
			delete(zenityState.open, key)
			zenityState.mu.Unlock()
		}()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	out, err := exec.CommandContext(ctx, zenityCommand, args...).Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
