//go:build linux

// The lifecycle tests read /proc and exercise Pdeathsig, both Linux-only.

package scan

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// pidAlive reports whether pid names a running (not zombie) process.
func pidAlive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	// The state follows the parenthesised command name.
	s := string(b)
	if i := strings.LastIndexByte(s, ')'); i >= 0 && i+2 < len(s) {
		return s[i+2] != 'Z'
	}
	return true
}

// waitPidGone polls until pid is gone or d elapses.
func waitPidGone(pid int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if !pidAlive(pid) {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return !pidAlive(pid)
}

// livePoolPIDs lists the PIDs of every daemon the current pool owns.
func livePoolPIDs() []int {
	exifPoolMu.Lock()
	p := exifPool
	exifPoolMu.Unlock()
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var pids []int
	for d := range p.live {
		pids = append(pids, d.cmd.Process.Pid)
	}
	return pids
}

func requireExiftool(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("exiftool"); err != nil {
		t.Skip("exiftool not installed")
	}
}

// writeFake installs script as `exiftool` first on PATH.
func writeFake(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "exiftool"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestCloseExiftoolPoolKillsDaemons is the ML-01 regression: the real exiftool
// daemons the pool spawned are gone once CloseExiftoolPool returns, and the
// pool respawns on the next request.
func TestCloseExiftoolPoolKillsDaemons(t *testing.T) {
	requireExiftool(t)
	resetExifPool()
	t.Cleanup(resetExifPool)

	var wg sync.WaitGroup
	for range ExiftoolPoolSize() {
		wg.Go(func() {
			if _, err := RunExiftool("-ver"); err != nil {
				t.Errorf("RunExiftool: %v", err)
			}
		})
	}
	wg.Wait()
	pids := livePoolPIDs()
	if len(pids) == 0 {
		t.Fatal("expected live daemons after RunExiftool")
	}

	// Negative control: without the close every daemon is still running.
	time.Sleep(time.Second)
	for _, pid := range pids {
		if !pidAlive(pid) {
			t.Fatalf("daemon %d exited without CloseExiftoolPool; the check below proves nothing", pid)
		}
	}

	start := time.Now()
	CloseExiftoolPool()
	if el := time.Since(start); el > exiftoolCloseTimeout+time.Second {
		t.Errorf("CloseExiftoolPool took %s", el)
	}
	for _, pid := range pids {
		if pidAlive(pid) {
			t.Errorf("exiftool daemon pid %d still alive after CloseExiftoolPool", pid)
		}
	}

	// The pool is usable again.
	out, err := RunExiftool("-ver")
	if err != nil || strings.TrimSpace(string(out)) == "" {
		t.Fatalf("RunExiftool after close: %q, %v", out, err)
	}
	if n := livePoolDaemons(); n != 1 {
		t.Errorf("expected a respawned daemon, got %d live", n)
	}
}

// fakeExiftoolStubbornScript never exits on its own: it ignores both
// "-stay_open False" and EOF, so only a kill stops it. The EOF half is how
// ExifTool 13.55 behaved (ReadStayOpen retries a zero-byte read every 10 ms),
// which orphaned every daemon whose parent exited (ML-01); 13.65 exits on EOF,
// so the real tool can no longer demonstrate the orphan.
const fakeExiftoolStubbornScript = `#!/bin/sh
if [ "$1" = "-stay_open" ]; then
	trap '' TERM
	while :; do read -r _line || sleep 0.05; done
fi
printf 'ONESHOT-OK\n'
`

// TestCloseExiftoolPoolKillsBusyAndStubborn: a daemon that is checked out
// (mid-request) and ignores the polite shutdown is still killed by
// CloseExiftoolPool within exiftoolCloseTimeout, and the in-flight request
// falls back to the one-shot exec.
func TestCloseExiftoolPoolKillsBusyAndStubborn(t *testing.T) {
	writeFake(t, fakeExiftoolStubbornScript)
	resetExifPool()
	t.Cleanup(resetExifPool)
	oldClose, oldReq := exiftoolCloseTimeout, exiftoolReqTimeout
	exiftoolCloseTimeout, exiftoolReqTimeout = 300*time.Millisecond, time.Minute
	t.Cleanup(func() { exiftoolCloseTimeout, exiftoolReqTimeout = oldClose, oldReq })

	type res struct {
		out []byte
		err error
	}
	done := make(chan res, 1)
	go func() {
		out, err := RunExiftool("-s", "/x.jpg")
		done <- res{out, err}
	}()
	var pids []int
	for deadline := time.Now().Add(5 * time.Second); len(pids) == 0 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
		pids = livePoolPIDs()
	}
	if len(pids) != 1 {
		t.Fatalf("expected one busy daemon, got %v", pids)
	}
	start := time.Now()
	CloseExiftoolPool()
	if el := time.Since(start); el > 3*time.Second {
		t.Errorf("CloseExiftoolPool took %s on a stubborn daemon", el)
	}
	if pidAlive(pids[0]) {
		t.Errorf("stubborn daemon %d survived CloseExiftoolPool", pids[0])
	}
	select {
	case r := <-done:
		if r.err != nil || !strings.Contains(string(r.out), "ONESHOT-OK") {
			t.Errorf("in-flight request: %q, %v; want the one-shot fallback", r.out, r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight request never returned after the pool closed")
	}
}

// TestExiftoolIdleTimeoutClosesDaemon is the ML-16 regression: an idle daemon
// is closed after exiftoolIdleTimeout and the next request respawns one. The
// "no timeout" subtest is the negative control.
func TestExiftoolIdleTimeoutClosesDaemon(t *testing.T) {
	writeFake(t, fakeExiftoolDaemonScript)
	old := exiftoolIdleTimeout
	t.Cleanup(func() { exiftoolIdleTimeout = old })

	t.Run("idle daemon is reaped", func(t *testing.T) {
		resetExifPool()
		t.Cleanup(resetExifPool)
		exiftoolIdleTimeout = 200 * time.Millisecond
		if _, err := RunExiftool("-s", "/a.jpg"); err != nil {
			t.Fatal(err)
		}
		pids := livePoolPIDs()
		if len(pids) != 1 {
			t.Fatalf("expected 1 live daemon, got %v", pids)
		}
		if !waitPidGone(pids[0], 3*time.Second) {
			t.Fatalf("idle daemon %d still alive after the idle timeout", pids[0])
		}
		if n := livePoolDaemons(); n != 0 {
			t.Errorf("pool still owns %d daemons after the idle reap", n)
		}
		out, err := RunExiftool("-s", "/b.jpg")
		if err != nil || !strings.Contains(string(out), "CreateDate: /b.jpg") {
			t.Fatalf("respawn after reap: %q, %v", out, err)
		}
	})

	t.Run("busy daemon is kept", func(t *testing.T) {
		resetExifPool()
		t.Cleanup(resetExifPool)
		exiftoolIdleTimeout = 300 * time.Millisecond
		if _, err := RunExiftool("-s", "/a.jpg"); err != nil {
			t.Fatal(err)
		}
		pids := livePoolPIDs()
		// Keep using it more often than the timeout: it must survive.
		for range 6 {
			time.Sleep(100 * time.Millisecond)
			if _, err := RunExiftool("-s", "/a.jpg"); err != nil {
				t.Fatal(err)
			}
		}
		if got := livePoolPIDs(); len(got) != 1 || got[0] != pids[0] {
			t.Errorf("a daemon in use was reaped: before %v, after %v", pids, got)
		}
	})

	t.Run("negative control: no idle timeout keeps it", func(t *testing.T) {
		resetExifPool()
		t.Cleanup(resetExifPool)
		exiftoolIdleTimeout = time.Hour
		if _, err := RunExiftool("-s", "/a.jpg"); err != nil {
			t.Fatal(err)
		}
		pids := livePoolPIDs()
		time.Sleep(600 * time.Millisecond)
		if len(pids) != 1 || !pidAlive(pids[0]) {
			t.Fatalf("expected the daemon to stay alive without a timeout, pids %v", pids)
		}
	})
}

// TestExiftoolDaemonSurvivesSpawningThreadExit checks the Pdeathsig caveat: a
// daemon spawned from a goroutine whose OS thread then exits must survive,
// because the fork itself runs on the never-exiting spawner thread. The
// negative-control subtest forks directly from the exiting thread and shows the
// child is killed, i.e. the hazard is real.
func TestExiftoolDaemonSurvivesSpawningThreadExit(t *testing.T) {
	writeFake(t, fakeExiftoolDaemonScript)

	// spawnOnDoomedThread runs fn on a goroutine that locks its thread and
	// returns without unlocking, so the runtime terminates that thread.
	spawnOnDoomedThread := func(fn func()) {
		done := make(chan struct{})
		go func() {
			runtime.LockOSThread()
			fn()
			close(done)
		}()
		<-done
	}

	t.Run("spawner thread", func(t *testing.T) {
		var d *exiftoolDaemon
		var err error
		spawnOnDoomedThread(func() { d, err = spawnExiftoolDaemon() })
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.close() })
		time.Sleep(500 * time.Millisecond)
		if !pidAlive(d.cmd.Process.Pid) {
			t.Fatal("daemon was killed when the goroutine that requested it exited its thread")
		}
		out, err := d.run([]string{"-s", "/c.jpg"})
		if err != nil || !strings.Contains(string(out), "CreateDate: /c.jpg") {
			t.Fatalf("daemon unusable: %q, %v", out, err)
		}
	})

	// The hazard only shows when the runtime really terminates the doomed
	// thread. It does not when the goroutine lands on the main thread (m0): the
	// runtime wedges m0 instead of exiting it, so the child lives on. Under
	// full-suite load that happened often enough to flake (B-15). Each attempt
	// therefore records the forking thread; an attempt on m0 (or one whose thread
	// outlived a generous wait) is retried on a fresh goroutine, and if no
	// attempt can demonstrate the kill the subtest skips rather than fails, since
	// the positive subtest above is the property under test.
	t.Run("negative control: fork on the exiting thread", func(t *testing.T) {
		const attempts = 5
		for i := 1; i <= attempts; i++ {
			cmd := exec.Command("sleep", "30")
			cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
			var err error
			var tid int
			spawnOnDoomedThread(func() { tid = syscall.Gettid(); err = cmd.Start() })
			if err != nil {
				t.Fatal(err)
			}
			killed := tid != os.Getpid() && waitPidGone(cmd.Process.Pid, 5*time.Second)
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			if killed {
				return
			}
			t.Logf("attempt %d: forking thread %d (pid %d) did not exit; retrying", i, tid, os.Getpid())
		}
		t.Skipf("could not demonstrate Pdeathsig on an exiting thread in %d attempts (runtime kept the thread)", attempts)
	})
}

// TestExiftoolDaemonDiesWithParent is the crash backstop: when the process that
// owns a daemon is SIGKILLed (no CloseExiftoolPool), Pdeathsig kills the
// daemon. It uses the stubborn fake (an exiftool that, like 13.55, survives EOF
// on stdin). The negative control runs the same helper with Pdeathsig disabled
// and shows the daemon orphaned and alive.
func TestExiftoolDaemonDiesWithParent(t *testing.T) {
	writeFake(t, fakeExiftoolStubbornScript)
	run := func(t *testing.T, noPdeathsig bool) int {
		cmd := exec.Command(os.Args[0], "-test.run=^TestExiftoolParentHelper$", "-test.count=1")
		cmd.Env = append(os.Environ(), "PV_EXIF_PARENT_HELPER=1")
		if noPdeathsig {
			cmd.Env = append(cmd.Env, "PV_EXIF_NO_PDEATHSIG=1")
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pid := 0
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if s, ok := strings.CutPrefix(sc.Text(), "DAEMON-PID "); ok {
				pid, _ = strconv.Atoi(s)
				break
			}
		}
		_ = cmd.Process.Kill() // SIGKILL: no defers, no close
		_ = cmd.Wait()
		if pid == 0 {
			t.Fatal("helper never reported its daemon pid")
		}
		return pid
	}

	t.Run("pdeathsig", func(t *testing.T) {
		pid := run(t, false)
		if !waitPidGone(pid, 3*time.Second) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("daemon %d outlived its SIGKILLed parent", pid)
		}
	})
	t.Run("negative control: no pdeathsig", func(t *testing.T) {
		pid := run(t, true)
		t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
		time.Sleep(time.Second)
		if !pidAlive(pid) {
			t.Fatalf("expected daemon %d to be orphaned and alive without Pdeathsig", pid)
		}
	})
}

// TestExiftoolParentHelper is the child process of TestExiftoolDaemonDiesWithParent.
func TestExiftoolParentHelper(t *testing.T) {
	if os.Getenv("PV_EXIF_PARENT_HELPER") != "1" {
		t.Skip("helper process only")
	}
	if os.Getenv("PV_EXIF_NO_PDEATHSIG") == "1" {
		exifPdeathsig = 0
	}
	d, err := spawnExiftoolDaemon()
	if err != nil {
		fmt.Println("ERR", err)
		return
	}
	fmt.Printf("DAEMON-PID %d\n", d.cmd.Process.Pid)
	time.Sleep(time.Minute) // killed by the parent test
}

// TestRunExiftoolOneShotTimeout is the U-3 regression: a wedged one-shot
// exiftool no longer blocks its caller forever.
func TestRunExiftoolOneShotTimeout(t *testing.T) {
	writeFake(t, "#!/bin/sh\nexec sleep 30\n")
	old := exiftoolOneShotTimeout
	exiftoolOneShotTimeout = 300 * time.Millisecond
	t.Cleanup(func() { exiftoolOneShotTimeout = old })
	start := time.Now()
	if _, err := runExiftoolOneShot("-s", "/x.jpg"); err == nil {
		t.Fatal("expected a timeout error")
	}
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("one-shot took %s; the timeout did not apply", el)
	}
}
