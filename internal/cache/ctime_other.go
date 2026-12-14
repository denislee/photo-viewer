//go:build !linux && !darwin

package cache

import (
	"os"
	"time"
)

// changeTime is unavailable here: the orphan sweep then judges by name only.
func changeTime(os.FileInfo) (time.Time, bool) { return time.Time{}, false }
