package scan

import (
	"testing"

	"github.com/dns/photo-viewer/internal/leakcheck"
)

// TestMain closes the exiftool daemon pool after the tests (they use the real
// exiftool, whose daemons would otherwise outlive the test binary: ML-01) and
// checks for leaked goroutines (ML-34).
func TestMain(m *testing.M) {
	leakcheck.Main(m, CloseExiftoolPool, leakcheck.ExiftoolSpawner())
}
