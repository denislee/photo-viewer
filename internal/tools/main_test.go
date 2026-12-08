package tools

import (
	"testing"

	"github.com/dns/photo-viewer/internal/leakcheck"
)

// TestMain checks for leaked goroutines (ML-34).
func TestMain(m *testing.M) {
	leakcheck.Main(m, nil)
}
