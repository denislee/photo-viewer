//go:build !linux

package scan

import "syscall"

// daemonSysProcAttr is a no-op off Linux: there is no Pdeathsig, so a daemon
// orphaned by a crash only exits when it notices EOF on stdin (exiftool 13.55
// does not). CloseExiftoolPool on a clean exit is the only cleanup there.
func daemonSysProcAttr() *syscall.SysProcAttr { return nil }
