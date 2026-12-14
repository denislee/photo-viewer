package scan

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// tempFile creates an empty readable file named name in a fresh temp dir.
func tempFile(t *testing.T, name string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestGetCameraModel covers the values-only exiftool read: the first line is
// the model, trimmed, and an empty value is a successful "no model" read.
func TestGetCameraModel(t *testing.T) {
	cases := []struct {
		name   string
		out    string
		want   string
		wantOK bool
	}{
		{"model", "Canon EOS R5\n", "Canon EOS R5", true},
		{"trimmed", "  iPhone 13 Pro  \n", "iPhone 13 Pro", true},
		{"none", "", "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stubExiftool(t, c.out)
			got, ok := GetCameraModel(tempFile(t, "x.jpg"))
			if got != c.want || ok != c.wantOK {
				t.Errorf("GetCameraModel = %q, %v; want %q, %v", got, ok, c.want, c.wantOK)
			}
		})
	}
}

// TestGetCameraModelUnreadable covers the failure path: exiftool errors and the
// goexif fallback cannot open the file, so the row stays unprobed.
func TestGetCameraModelUnreadable(t *testing.T) {
	oldExif := metaExiftool
	metaExiftool = func(...string) ([]byte, error) { return nil, errors.New("exiftool failed") }
	t.Cleanup(func() { metaExiftool = oldExif })

	oldOpen := openExifFile
	openExifFile = func(string) (*os.File, error) { return nil, errors.New("open failed") }
	t.Cleanup(func() { openExifFile = oldOpen })

	if got, ok := GetCameraModel("x.jpg"); got != "" || ok {
		t.Errorf("GetCameraModel = %q, %v; want \"\", false", got, ok)
	}
}

// TestGetCameraModelUnopenable is the SM-6 regression: the -stay_open daemon
// answers a missing or permission-denied file with an empty, successful
// response, which used to come back as ("", true) — "no camera", cached for
// good. A file that cannot be opened must report ok=false. The real exiftool
// is used when present, else a stub that mimics the daemon's empty answer.
func TestGetCameraModelUnopenable(t *testing.T) {
	if _, err := exec.LookPath("exiftool"); err != nil {
		stubExiftool(t, "")
	}
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.jpg")
	if got, ok := GetCameraModel(missing); ok {
		t.Errorf("missing file: GetCameraModel = %q, true; want ok=false", got)
	}
	if os.Geteuid() == 0 {
		return // root reads a 0o000 file anyway
	}
	denied := filepath.Join(dir, "denied.jpg")
	if err := os.WriteFile(denied, []byte("x"), 0o000); err != nil {
		t.Fatal(err)
	}
	if got, ok := GetCameraModel(denied); ok {
		t.Errorf("unreadable file: GetCameraModel = %q, true; want ok=false", got)
	}
}
