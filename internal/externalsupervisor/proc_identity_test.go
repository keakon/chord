//go:build unix

package externalsupervisor

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestReadProcessIdentityMatchesCurrentProcess(t *testing.T) {
	pid := os.Getpid()
	pgid, token, err := readProcessIdentity(pid)
	if err != nil {
		t.Fatal(err)
	}
	want, err := unix.Getpgid(pid)
	if err != nil {
		t.Fatal(err)
	}
	if pgid != want || ((runtime.GOOS == "darwin" || runtime.GOOS == "linux") && token == "") {
		t.Fatalf("identity = (%d, %q), want group %d and a start token on supported platforms", pgid, token, want)
	}
}

func TestProbeGroupRejectsMismatchedStartToken(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	ConfigureProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	_, token, err := readProcessIdentity(pid)
	if err != nil {
		t.Skipf("process start token is unavailable: %v", err)
	}
	if got, err := probeGroup(pid, pid, token); got != GroupAlive || err != nil {
		t.Fatalf("probe of the bound identity = %s, %v, want alive", got, err)
	}
	stale := token + ":recycled"
	if got, err := probeGroup(pid, pid, stale); got != GroupUnknown || !errors.Is(err, ErrIdentityMismatch) || !strings.Contains(err.Error(), stale) || !strings.Contains(err.Error(), "has group") {
		t.Fatalf("probe with a mismatched token = %s, %v, want unknown with identity details", got, err)
	}
	if _, err := TerminateGroup(pid, pid, stale, 20*time.Millisecond); !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("cleanup with a mismatched token = %v, want ErrIdentityMismatch", err)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("mismatched identity signalled the live process: %v", err)
	}
}

func TestTerminateGroupDoesNotEscalateAfterIdentityMismatch(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	ConfigureProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	// Simulate a pid that is recycled after the first signal. No further
	// signal or cleanup proof may come from that identity.
	calls := 0
	cleanup, err := terminateGroup(pid, time.Second, func() (GroupState, error) {
		calls++
		if calls == 1 {
			return GroupAlive, nil
		}
		return GroupUnknown, ErrIdentityMismatch
	})
	if !cleanup.Terminated || cleanup.Killed || cleanup.Proven || !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("cleanup after identity changed = %+v, %v", cleanup, err)
	}
}
