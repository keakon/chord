//go:build unix

package externalsupervisor

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// GroupState is what a bound process-group identity resolves to right now.
type GroupState int

const (
	// GroupGone means nothing is left in the group.
	GroupGone GroupState = iota
	// GroupAlive means the group still has members.
	GroupAlive
	// GroupUnknown means the bound identity no longer describes one group:
	// the recorded pid now leads or belongs to a different group. Callers must
	// not signal it — the pid was recycled and the group is someone else's.
	GroupUnknown
)

func (s GroupState) String() string {
	switch s {
	case GroupGone:
		return "gone"
	case GroupAlive:
		return "alive"
	default:
		return "unknown"
	}
}

// ErrIdentityMismatch reports that a bound pid/pgid pair no longer describes
// the supervised process group, so a signal by that identity could hit an
// unrelated process.
var ErrIdentityMismatch = errors.New("supervised process identity no longer matches the bound process group")

func lifecycleOutputFile(fd int) (*os.File, error) {
	// Inherited descriptors arrive in blocking mode. NewFile only registers
	// nonblocking descriptors with the poller, which enforces write deadlines.
	if err := syscall.SetNonblock(fd, true); err != nil {
		return nil, fmt.Errorf("make lifecycle pipe nonblocking: %w", err)
	}
	return os.NewFile(uintptr(fd), "lifecycle-out"), nil
}

// ConfigureProcessGroup makes the managed process lead its own session so the
// supervisor can signal it and every child it spawns as one unit.
func ConfigureProcessGroup(cmd *exec.Cmd) {
	if cmd != nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	}
}

// ProcessIdentity binds a command started with ConfigureProcessGroup. Call it
// before Wait can reap the leader, including when the command exits quickly.
func ProcessIdentity(cmd *exec.Cmd) (pid, pgid int, startToken string, err error) {
	if cmd == nil || cmd.Process == nil {
		return 0, 0, "", errors.New("managed process was not started")
	}
	pid = cmd.Process.Pid
	pgid, startToken, err = readProcessIdentity(pid)
	if err != nil {
		return pid, pgid, startToken, fmt.Errorf("read managed process identity: %w", err)
	}
	if pgid != pid {
		// A setsid leader always leads its own group; anything else means the
		// identity is not the one we can signal as a unit.
		return pid, pgid, startToken, fmt.Errorf("managed process %d leads group %d: %w", pid, pgid, ErrIdentityMismatch)
	}
	return pid, pgid, startToken, nil
}

// probeGroup resolves a bound identity. It never treats a live pid as proof on
// its own: the group must still be the one that was bound. Once the leader is
// gone and its start token cannot be read, a live group id is attributed to the
// bound group: the members that keep it alive inherited it from that leader.
// Ruling out a recycled pid leading a new group under the same id needs a
// pidfd, which is not available on every supported platform. The alternative,
// refusing every unverifiable group, would leave Chord's own leaked children
// running and fail the task, so cleanup accepts that narrow window instead.
func probeGroup(pid, pgid int, startToken string) (GroupState, error) {
	if pid <= 0 || pgid <= 0 {
		return GroupUnknown, fmt.Errorf("%w: invalid pid %d or group %d", ErrIdentityMismatch, pid, pgid)
	}
	actual, token, err := readProcessIdentity(pid)
	switch {
	case err == nil:
		if actual != pgid || (startToken != "" && token != startToken) {
			return GroupUnknown, fmt.Errorf("%w: pid %d has group %d and start token %q, want group %d and start token %q", ErrIdentityMismatch, pid, actual, token, pgid, startToken)
		}
		return GroupAlive, nil
	case processIdentityGone(err):
		// Descendants may keep the group alive after the leader is reaped.
		return resolveGroupProbe(pgid, syscall.Kill(-pgid, 0), probeGroupWithoutSignal)
	default:
		return GroupUnknown, fmt.Errorf("%w: read pid %d: %w", ErrIdentityMismatch, pid, err)
	}
}

func resolveGroupProbe(pgid int, signalErr error, withoutSignal func(int) (GroupState, error)) (GroupState, error) {
	switch {
	case signalErr == nil:
		return GroupAlive, nil
	case errors.Is(signalErr, syscall.ESRCH):
		return GroupGone, nil
	case errors.Is(signalErr, syscall.EPERM):
		state, err := withoutSignal(pgid)
		if err != nil {
			return GroupUnknown, fmt.Errorf("%w: probe process group %d: %w; query process group: %w", ErrIdentityMismatch, pgid, signalErr, err)
		}
		if state != GroupUnknown {
			return state, nil
		}
	}
	return GroupUnknown, fmt.Errorf("%w: probe process group %d: %w", ErrIdentityMismatch, pgid, signalErr)
}

// ProveGroupGone rechecks a previously unproven cleanup receipt against the
// bound process identity. It succeeds only when that identity resolves to no
// live members; a live pid with an unreadable group stays unproven.
func ProveGroupGone(receipt Receipt) (bool, error) {
	if !receipt.ProcessStarted || receipt.PID <= 0 || receipt.PGID <= 0 || receipt.StartToken == "" {
		return false, nil
	}
	state, err := probeGroup(receipt.PID, receipt.PGID, receipt.StartToken)
	if err != nil {
		return false, err
	}
	return state == GroupGone, nil
}

// TerminateGroup tears the bound process group down: SIGTERM first, SIGKILL
// after grace if members remain, and a final proof that the group is gone.
// It refuses to signal an identity that no longer matches.
func TerminateGroup(pid, pgid int, startToken string, grace time.Duration) (Cleanup, error) {
	return terminateGroup(pgid, grace, func() (GroupState, error) {
		return probeGroup(pid, pgid, startToken)
	})
}

func terminateGroup(pgid int, grace time.Duration, probe func() (GroupState, error)) (Cleanup, error) {
	switch state, err := probe(); state {
	case GroupGone:
		return Cleanup{Proven: true, Note: "process group was already gone"}, nil
	case GroupUnknown:
		return Cleanup{}, err
	}
	cleanup := Cleanup{Terminated: true}
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	if state, err := waitGroup(grace, probe); state != GroupAlive {
		cleanup.Proven = state == GroupGone
		return cleanup, err
	}
	// Do not escalate against the group if its identity changed during grace.
	switch state, err := probe(); state {
	case GroupGone:
		cleanup.Proven = true
		return cleanup, nil
	case GroupUnknown:
		return cleanup, err
	}
	cleanup.Killed = true
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	if state, err := waitGroup(grace, probe); state != GroupAlive {
		cleanup.Proven = state == GroupGone
		return cleanup, err
	}
	return cleanup, fmt.Errorf("termination of process group %d is not proven", pgid)
}

func waitGroup(timeout time.Duration, probe func() (GroupState, error)) (GroupState, error) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if state, err := probe(); state != GroupAlive {
			return state, err
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			return probe()
		}
	}
}

func processIdentityGone(err error) bool {
	return errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.ENOENT) || errors.Is(err, os.ErrNotExist)
}

// setCloseOnExec keeps a descriptor out of every process the supervisor
// starts. Extra files are inherited without the flag, so the lifecycle channel
// has to be closed to the managed process explicitly.
func setCloseOnExec(files ...*os.File) {
	for _, file := range files {
		if file != nil {
			syscall.CloseOnExec(int(file.Fd()))
		}
	}
}

// shutdownSignals are the signals that end a supervisor without ending its
// host: a terminal interrupt or a shutdown of Chord's own process group must
// not leave the managed process behind.
func shutdownSignals() []os.Signal {
	return []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP}
}

// exitStatus splits a managed process's wait error into an exit code and a
// terminating signal; both stay zero when the process exited cleanly.
func exitStatus(err error) (code, signal int) {
	if err == nil {
		return 0, 0
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return 1, 0
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok {
		return exitErr.ExitCode(), 0
	}
	if status.Signaled() {
		return 0, int(status.Signal())
	}
	return status.ExitStatus(), 0
}
