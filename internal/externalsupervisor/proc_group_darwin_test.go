//go:build darwin

package externalsupervisor

import (
	"os"
	"os/exec"
	"testing"

	"golang.org/x/sys/unix"
)

func TestProbeGroupWithoutSignal(t *testing.T) {
	currentPGID, err := unix.Getpgid(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if state, err := probeGroupWithoutSignal(currentPGID); state != GroupAlive || err != nil {
		t.Fatalf("current process group = %s, %v; want alive", state, err)
	}

	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	ConfigureProcessGroup(cmd)
	if err := cmd.Run(); err != nil {
		t.Fatalf("run empty process group leader: %v", err)
	}
	if state, err := probeGroupWithoutSignal(cmd.Process.Pid); state != GroupGone || err != nil {
		t.Fatalf("reaped process group = %s, %v; want gone", state, err)
	}
}
