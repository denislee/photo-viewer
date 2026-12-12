package scan

import (
	"errors"
	"os"
	"testing"
)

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
			got, ok := GetCameraModel("x.jpg")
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
