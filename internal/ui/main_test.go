package ui

import (
	"os"
	"testing"

	"github.com/dns/photo-viewer/internal/scan"
)

// TestMain closes the exiftool daemon pool the import/organize/viewer tests
// used (ML-01). No goroutine-leak check here: the tests leave thumbCache
// coalescers, avatarCache workers and pipeline goroutines running by design.
func TestMain(m *testing.M) {
	code := m.Run()
	scan.CloseExiftoolPool()
	os.Exit(code)
}
