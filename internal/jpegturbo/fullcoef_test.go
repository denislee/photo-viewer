package jpegturbo

import "testing"

// seg builds a JPEG marker segment: FF, marker, the 2-byte big-endian length of
// body plus 2, then body.
func seg(marker byte, body ...byte) []byte {
	out := []byte{0xFF, marker, byte((len(body) + 2) >> 8), byte(len(body) + 2)}
	return append(out, body...)
}

// cat concatenates byte slices without aliasing any of them.
func cat(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func TestNeedsFullCoefBuffer(t *testing.T) {
	sof := func(marker, nc byte) []byte {
		body := []byte{8, 0, 64, 0, 64, nc}
		for i := range int(nc) {
			body = append(body, byte(i+1), 0x11, 0)
		}
		return seg(marker, body...)
	}
	sos := func(ns byte) []byte {
		body := []byte{ns}
		for i := range int(ns) {
			body = append(body, byte(i+1), 0x00)
		}
		body = append(body, 0, 63, 0)
		return seg(0xDA, body...)
	}
	soi := []byte{0xFF, 0xD8}
	for _, tc := range []struct {
		name string
		data []byte
		want bool
	}{
		{"baseline interleaved", cat(soi, sof(0xC0, 3), sos(3)), false},
		{"baseline non-interleaved", cat(soi, sof(0xC0, 3), sos(1)), true},
		{"progressive", cat(soi, sof(0xC2, 3), sos(3)), true},
		{"truncated after SOI", soi, true},
		{"fill bytes", cat(soi, []byte{0xFF, 0xFF}, sof(0xC0, 3), sos(3)), false},
		{"garbage", []byte{0xFF, 0xD8, 0x00, 0x00, 0x00, 0x00}, true},
	} {
		if got := needsFullCoefBuffer(tc.data); got != tc.want {
			t.Errorf("%s: needsFullCoefBuffer = %v, want %v", tc.name, got, tc.want)
		}
	}
}
