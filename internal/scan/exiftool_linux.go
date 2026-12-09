//go:build linux

package scan

import "syscall"

// exifPdeathsig is the signal a daemon receives when its parent dies without
// closing it (a crash, SIGKILL, an os.Exit that skips CloseExiftoolPool). It is
// a var only so the backstop test can show a daemon outliving its parent
// without it; production never reassigns it.
var exifPdeathsig = syscall.SIGKILL

// daemonSysProcAttr asks the kernel to kill an exiftool daemon with its parent.
// Pdeathsig fires when the forking *thread* exits, which is why daemons are
// started on the never-exiting spawner thread (startOnSpawnerThread).
func daemonSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Pdeathsig: exifPdeathsig}
}
