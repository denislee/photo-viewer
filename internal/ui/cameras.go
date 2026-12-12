package ui

import "strings"

// CameraViewPrefix marks the sentinel currentDir of one camera model's grid:
// every indexed entry whose metadata names that model, library-wide. The
// suffix is the model string as cached in entries.camera. The sidebar's
// collapsible Cameras group lists one such row per model.
const CameraViewPrefix = "\x00camera:"

// CameraDir builds the sentinel for one camera model.
func CameraDir(model string) string { return CameraViewPrefix + model }

// cameraModel returns the model of a camera sentinel.
func cameraModel(dir string) (string, bool) {
	return strings.CutPrefix(dir, CameraViewPrefix)
}

// isCameraDir reports whether dir is a camera sentinel.
func isCameraDir(dir string) bool { return strings.HasPrefix(dir, CameraViewPrefix) }
