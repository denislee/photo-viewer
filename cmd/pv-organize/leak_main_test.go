package main

import (
	"testing"

	"github.com/dns/photo-viewer/internal/leakcheck"
	"github.com/dns/photo-viewer/internal/scan"
)

// TestMain closes the exiftool daemon pool organize's date reads used (ML-01)
// and checks for leaked goroutines (ML-34).
func TestMain(m *testing.M) {
	leakcheck.Main(m, scan.CloseExiftoolPool, leakcheck.ExiftoolSpawner())
}
