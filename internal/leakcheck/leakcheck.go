// Package leakcheck is the shared TestMain body for packages whose tests must
// end without leftover goroutines or helper processes (ML-34). It is imported
// only from _test.go files.
package leakcheck

import (
	"fmt"
	"os"
	"testing"

	"go.uber.org/goleak"
)

// Main runs the package's tests, then cleanup (closing helper-process pools
// such as scan.CloseExiftoolPool, so a test run never orphans an exiftool
// daemon: ML-01), then fails the run if any goroutine is still alive that opts
// do not ignore. It does not return.
func Main(m *testing.M, cleanup func(), opts ...goleak.Option) {
	code := m.Run()
	if cleanup != nil {
		cleanup()
	}
	if code == 0 {
		if err := goleak.Find(opts...); err != nil {
			fmt.Fprintf(os.Stderr, "leakcheck: goroutines still running after the tests: %v\n", err)
			code = 1
		}
	}
	os.Exit(code)
}

// ExiftoolSpawner ignores the scan package's exiftool spawner goroutine, which
// deliberately lives for the whole process (it owns the OS thread every daemon
// is forked from, for Pdeathsig).
func ExiftoolSpawner() goleak.Option {
	return goleak.IgnoreAnyFunction("github.com/dns/photo-viewer/internal/scan.exiftoolSpawner")
}
