//go:build unix

package externalsupervisor

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/keakon/chord/internal/jsonx"
)

// writeManagedFixture writes a shell script standing in for the managed
// process. It runs under the supervisor, so it inherits nothing but the
// business pipes.
func writeManagedFixture(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "managed")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatalf("write managed fixture: %v", err)
	}
	return path
}

// startSupervised starts a supervisor for one fixture process. The supervisor
// is this test binary: Chord re-executes the running executable, which the
// TestMain intercept turns into a supervisor.
// managedFixtureArgs are passed to every fixture so receipts can prove which
// child invocation they belong to.
var managedFixtureArgs = []string{"--resume", "11111111-2222-4333-8444-555555555555"}

func startSupervised(t *testing.T, body, receiptDir string) *Supervisor {
	t.Helper()
	if receiptDir != "" {
		if err := os.MkdirAll(receiptDir, 0o755); err != nil {
			t.Fatalf("create receipt dir: %v", err)
		}
	}
	sup, err := Start(Config{
		Child: ChildSpec{
			Command: writeManagedFixture(t, body),
			Args:    slices.Clone(managedFixtureArgs),
			Env:     managedFixtureEnv(),
			Dir:     t.TempDir(),
		},
		ReceiptDir:       receiptDir,
		KillGrace:        time.Second,
		HandshakeTimeout: 20 * time.Second,
	})
	if err != nil {
		t.Fatalf("start supervisor: %v", err)
	}
	return sup
}

// managedFixtureEnv is the environment of the managed process. The coverage
// directory is passed through so a supervisor's own statements are counted with
// the test's, even though it runs in a separate process.
func managedFixtureEnv() []string {
	env := []string{"PATH=" + os.Getenv("PATH")}
	if dir := os.Getenv("GOCOVERDIR"); dir != "" {
		env = append(env, "GOCOVERDIR="+dir)
	}
	return env
}

func readReceipt(t *testing.T, dir string) Receipt {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read receipt dir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("receipt dir has %d entries, want 1", len(entries))
	}
	data, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	if err != nil {
		t.Fatalf("read receipt: %v", err)
	}
	var receipt Receipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		t.Fatalf("decode receipt %s: %v", data, err)
	}
	return receipt
}

func TestSupervisorBindsIdentityAndReportsExit(t *testing.T) {
	sup := startSupervised(t, "sleep 0.2\nexit 7\n", "")
	pid, pgid, ok := sup.Identity()
	if !ok || pid <= 0 || pgid <= 0 {
		t.Fatalf("identity = (%d, %d, %v), want a bound process group", pid, pgid, ok)
	}
	if pgid != pid {
		t.Fatalf("supervised process %d does not lead its own group %d", pid, pgid)
	}
	if got, err := probeGroup(pid, pgid, ""); got != GroupAlive || err != nil {
		t.Fatalf("group state = %v, %v, want alive", got, err)
	}
	if err := sup.Stop(20 * time.Second); err != nil {
		t.Fatalf("stop: %v", err)
	}
	report := sup.Report()
	if !report.Reported {
		t.Fatal("supervisor did not report the run")
	}
	if report.ExitCode != 7 {
		t.Fatalf("exit code = %d, want 7", report.ExitCode)
	}
	if !report.Cleanup.Proven {
		t.Fatalf("cleanup = %+v, want proven", report.Cleanup)
	}
	if !sup.GroupGone() {
		t.Fatal("managed process group survived its supervisor")
	}
}

// A killed Chord is the case the supervisor exists for: the lifecycle channel
// closes with the process, and the supervisor still tears the group down.
func TestSupervisorCleansUpWhenHostDisappears(t *testing.T) {
	receiptDir := filepath.Join(t.TempDir(), "receipts")
	sup := startSupervised(t, "sleep 300 &\nsleep 300\n", receiptDir)
	pid, pgid, ok := sup.Identity()
	if !ok {
		t.Fatal("supervisor did not bind an identity")
	}
	// Closing both host ends of the lifecycle channel is exactly what the
	// kernel does when Chord is killed with its descriptors still open.
	if err := sup.in.Close(); err != nil {
		t.Fatalf("close lifecycle channel: %v", err)
	}
	if err := sup.out.Close(); err != nil {
		t.Fatalf("close lifecycle channel: %v", err)
	}
	if err := sup.Wait(); err == nil {
		t.Fatal("a supervisor that lost its host reported a settled run")
	}
	if got, err := probeGroup(pid, pgid, ""); got != GroupGone || err != nil {
		t.Fatalf("group state after host death = %v, %v, want gone", got, err)
	}
	receipt := readReceipt(t, receiptDir)
	if receipt.Reason != ReasonHostGone {
		t.Fatalf("receipt reason = %q, want %q", receipt.Reason, ReasonHostGone)
	}
	if receipt.RunID != sup.RunID() {
		t.Fatalf("receipt run = %q, want %q", receipt.RunID, sup.RunID())
	}
	if receipt.PID != pid || receipt.PGID != pgid {
		t.Fatalf("receipt identity = (%d, %d), want (%d, %d)", receipt.PID, receipt.PGID, pid, pgid)
	}
	if !slices.Equal(receipt.Args, managedFixtureArgs) {
		t.Fatalf("receipt args = %v, want %v", receipt.Args, managedFixtureArgs)
	}
	if !receipt.Cleanup.Proven {
		t.Fatalf("receipt cleanup = %+v, want proven", receipt.Cleanup)
	}
}

// The mirror case: the supervisor dies, Chord does not. Chord then has only
// the identity it bound at handshake — and that is enough.
func TestHostCleansUpWhenSupervisorDies(t *testing.T) {
	sup := startSupervised(t, "sleep 300\n", "")
	pid, pgid, ok := sup.Identity()
	if !ok {
		t.Fatal("supervisor did not bind an identity")
	}
	if err := sup.cmd.Process.Kill(); err != nil {
		t.Fatalf("kill supervisor: %v", err)
	}
	if err := sup.Stop(2 * time.Second); err == nil {
		t.Fatal("a run no supervisor reported ended without an error")
	}
	if got, err := probeGroup(pid, pgid, ""); got != GroupGone || err != nil {
		t.Fatalf("group state after supervisor death = %v, %v, want gone", got, err)
	}
}

// A bound identity that no longer describes one group must not be signalled:
// the pid was recycled and the group now belongs to somebody else.
func TestTerminateGroupRefusesMismatchedIdentity(t *testing.T) {
	sup := startSupervised(t, "sleep 300\n", "")
	defer func() { _ = sup.Stop(2 * time.Second) }()
	pid, pgid, ok := sup.Identity()
	if !ok {
		t.Fatal("supervisor did not bind an identity")
	}
	foreign, err := unix.Getpgid(0)
	if err != nil {
		t.Fatalf("read test process group: %v", err)
	}
	if foreign == pgid {
		t.Skip("the test process shares the managed process group")
	}
	if _, err := TerminateGroup(pid, foreign, "", 100*time.Millisecond); !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("TerminateGroup with a foreign group = %v, want %v", err, ErrIdentityMismatch)
	}
	if got, err := probeGroup(pid, pgid, ""); got != GroupAlive || err != nil {
		t.Fatalf("group state = %v, %v, want alive: a mismatched identity still signalled", got, err)
	}
}

// A managed process that ignores SIGTERM must still end: the teardown
// escalates to SIGKILL and only claims success once the group is gone.
func TestSupervisorEscalatesToSIGKILL(t *testing.T) {
	receiptDir := filepath.Join(t.TempDir(), "receipts")
	sup := startSupervised(t, "trap '' TERM\nprintf 'ready\\n'\nwhile :; do sleep 0.2; done\n", receiptDir)
	pid, pgid, ok := sup.Identity()
	if !ok {
		t.Fatal("supervisor did not bind an identity")
	}
	// Wait until the fixture reports it is past the trap: a signal that arrives
	// before it is installed would say nothing about the escalation. The fixture
	// must therefore install the trap before writing the marker.
	buf := make([]byte, 16)
	if _, err := sup.Stdout().Read(buf); err != nil {
		t.Fatalf("read managed stdout: %v", err)
	} else if !strings.Contains(string(buf), "ready") {
		t.Fatalf("managed stdout = %q, want a ready marker", buf)
	}
	if err := sup.in.Close(); err != nil {
		t.Fatalf("close lifecycle channel: %v", err)
	}
	if err := sup.out.Close(); err != nil {
		t.Fatalf("close lifecycle channel: %v", err)
	}
	_ = sup.Wait()
	if got, err := probeGroup(pid, pgid, ""); got != GroupGone || err != nil {
		t.Fatalf("group state = %v, %v, want gone", got, err)
	}
	receipt := readReceipt(t, receiptDir)
	if !receipt.Cleanup.Terminated || !receipt.Cleanup.Killed || !receipt.Cleanup.Proven {
		t.Fatalf("receipt cleanup = %+v, want SIGTERM then SIGKILL, proven", receipt.Cleanup)
	}
}

// The lifecycle channel is the supervisor's own contract with Chord: the
// managed process must not be able to read it, let alone forge a handshake.
func TestManagedProcessCannotInheritLifecycleChannel(t *testing.T) {
	// Probe in a subshell: dash ends the script on a redirection failure in a
	// special builtin, so a top-level `: <&3` would swallow the rest of the run.
	sup := startSupervised(t, `
if ( : ) 2>/dev/null <&3; then printf 'inherited-3\n'; fi
if ( : ) 2>/dev/null <&4; then printf 'inherited-4\n'; fi
printf 'clean\n'
`, "")
	out, err := io.ReadAll(sup.Stdout())
	if err != nil {
		t.Fatalf("read managed stdout: %v", err)
	}
	if strings.Contains(string(out), "inherited") {
		t.Fatalf("managed process inherited the lifecycle channel: %q", out)
	}
	if !strings.Contains(string(out), "clean") {
		// The report says how the child ended: a signal exit means the group was
		// torn down before the fixture finished, while a clean exit without
		// output means the fixture never produced its last line.
		stopErr := sup.Stop(2 * time.Second)
		report := sup.Report()
		stderr, _ := io.ReadAll(sup.Stderr())
		t.Fatalf("managed stdout = %q (stop=%v report=%+v stderr=%q)", out, stopErr, report, stderr)
	}
	if err := sup.Stop(2 * time.Second); err != nil {
		t.Fatalf("stop: %v", err)
	}
}

// A run Chord settled still leaves its receipt: the supervisor cannot know
// whether Chord persisted the exit, and a receipt under the run id is what a
// later recovery can look up exactly.
func TestSettledRunKeepsReceiptUnderItsRunID(t *testing.T) {
	receiptDir := filepath.Join(t.TempDir(), "receipts")
	sup := startSupervised(t, "exit 0\n", receiptDir)
	runID := sup.RunID()
	if !ValidRunID(runID) {
		t.Fatalf("run id = %q, want the shape recovery can look up", runID)
	}
	if err := sup.Stop(2 * time.Second); err != nil {
		t.Fatalf("stop: %v", err)
	}
	receipt, err := LoadReceipt(receiptDir, runID)
	if err != nil {
		t.Fatalf("load receipt of the settled run: %v", err)
	}
	if !receipt.Cleanup.Proven {
		t.Fatalf("receipt cleanup = %+v, want proven", receipt.Cleanup)
	}
	if receipt.PID != sup.Report().PID {
		t.Fatalf("receipt pid = %d, want %d", receipt.PID, sup.Report().PID)
	}
	// Another run id never resolves to this receipt, however similar the run
	// looked.
	other, err := NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LoadReceipt(receiptDir, other); err == nil {
		t.Fatal("a receipt proved a run it does not name")
	}
}

// The run id is decided before the launch and persisted by Chord; the
// supervisor must use exactly that identity so the receipt is findable.
func TestStartUsesRequestedRunID(t *testing.T) {
	receiptDir := filepath.Join(t.TempDir(), "receipts")
	runID, err := NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	sup, err := Start(Config{
		Child: ChildSpec{
			Command: writeManagedFixture(t, "exit 0\n"),
			Env:     managedFixtureEnv(),
			Dir:     t.TempDir(),
		},
		RunID:            runID,
		ReceiptDir:       receiptDir,
		KillGrace:        time.Second,
		HandshakeTimeout: 20 * time.Second,
	})
	if err != nil {
		t.Fatalf("start supervisor: %v", err)
	}
	if sup.RunID() != runID {
		t.Fatalf("supervisor run = %q, want %q", sup.RunID(), runID)
	}
	if err := sup.Stop(2 * time.Second); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if _, err := LoadReceipt(receiptDir, runID); err != nil {
		t.Fatalf("receipt under the requested run id: %v", err)
	}
}

func TestStartReceiptExistsBeforeTeardown(t *testing.T) {
	receiptDir := filepath.Join(t.TempDir(), "receipts")
	runID, err := NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	sup, err := Start(Config{
		Child: ChildSpec{
			Command: writeManagedFixture(t, "sleep 5\n"),
			Env:     managedFixtureEnv(),
			Dir:     t.TempDir(),
		},
		RunID:            runID,
		ReceiptDir:       receiptDir,
		KillGrace:        time.Second,
		HandshakeTimeout: 20 * time.Second,
	})
	if err != nil {
		t.Fatalf("start supervisor: %v", err)
	}
	receipt, err := LoadReceipt(receiptDir, runID)
	if err != nil {
		t.Fatalf("start receipt must exist before teardown: %v", err)
	}
	if receipt.Reason != ReasonRunning || !receipt.ProcessStarted {
		t.Fatalf("start receipt = %+v, want a running process", receipt)
	}
	if receipt.PID <= 0 || receipt.PGID <= 0 || receipt.StartToken == "" {
		t.Fatalf("start receipt lacks a probeable identity: %+v", receipt)
	}
	if receipt.Cleanup.Proven {
		t.Fatal("start receipt must not claim proven cleanup")
	}
	if err := PruneReceipts(receiptDir, time.Now().Add(-24*time.Hour)); err != nil {
		t.Error(err)
	}
	if _, err := LoadReceipt(receiptDir, runID); err != nil {
		t.Errorf("pruned a running process's receipt: %v", err)
	}
	if err := sup.Stop(3 * time.Second); err != nil {
		t.Fatalf("stop: %v", err)
	}
	final, err := LoadReceipt(receiptDir, runID)
	if err != nil {
		t.Fatal(err)
	}
	if !final.Cleanup.Proven {
		t.Fatalf("final receipt did not replace the start receipt: %+v", final)
	}
}

func TestPruneReceiptsKeepsRecentAndUnreadableFiles(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	oldID, err := NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	recentID, err := NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	writeReceipt(dir, Receipt{Version: receiptVersion, RunID: oldID, FinishedAt: now.Add(-48 * time.Hour), Cleanup: Cleanup{Proven: true}})
	writeReceipt(dir, Receipt{Version: receiptVersion, RunID: recentID, FinishedAt: now.Add(-time.Hour), Cleanup: Cleanup{Proven: true}})
	malformed := filepath.Join(dir, "not-a-receipt.json")
	if err := os.WriteFile(malformed, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := PruneReceipts(dir, now.Add(-24*time.Hour)); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if _, err := LoadReceipt(dir, oldID); err == nil {
		t.Fatal("an old receipt survived the sweep")
	}
	if _, err := LoadReceipt(dir, recentID); err != nil {
		t.Fatalf("a recent receipt was pruned: %v", err)
	}
	if _, err := os.Stat(malformed); err != nil {
		t.Fatalf("a malformed receipt was pruned instead of kept for diagnosis: %v", err)
	}
	// A receipt directory that does not exist yet is not a failure: the sweep
	// runs before the first supervisor may have created it.
	if err := PruneReceipts(filepath.Join(dir, "missing"), now); err != nil {
		t.Fatalf("prune missing dir: %v", err)
	}
}

func TestLoadReceiptRejectsUnprovableIdentity(t *testing.T) {
	dir := t.TempDir()
	runID, err := NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	writeReceipt(dir, Receipt{Version: receiptVersion, RunID: runID, Cleanup: Cleanup{Proven: true}})
	cases := []struct {
		name string
		id   string
	}{
		{name: "empty", id: ""},
		{name: "not hex", id: strings.Repeat("z", 32)},
		{name: "wrong length", id: "abcd"},
		{name: "path traversal", id: "../" + runID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadReceipt(dir, tc.id); err == nil {
				t.Fatalf("LoadReceipt accepted run id %q", tc.id)
			}
		})
	}
	if _, err := LoadReceipt(dir, runID); err != nil {
		t.Fatalf("valid run id: %v", err)
	}
}

func TestLoadReceiptRejectsProvenCleanupWithoutProcessIdentity(t *testing.T) {
	dir := t.TempDir()
	runID, err := NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	writeReceipt(dir, Receipt{
		Version:        receiptVersion,
		RunID:          runID,
		ProcessStarted: true,
		Cleanup:        Cleanup{Proven: true},
	})
	if _, err := LoadReceipt(dir, runID); err == nil {
		t.Fatal("a proven receipt without a process identity was accepted")
	}
}

func TestLaunchFailureAfterSpawnCleansWholeGroup(t *testing.T) {
	fixture := writeManagedFixture(t, "sleep 300 &\nsleep 300\n")
	request := newStartRequest(t, fixture)
	pipes := newTestPipes(t)
	var startedPID int
	original := managedProcessIdentity
	managedProcessIdentity = func(cmd *exec.Cmd) (int, int, string, error) {
		startedPID = cmd.Process.Pid
		time.Sleep(50 * time.Millisecond)
		pid, pgid, token, err := original(cmd)
		if err != nil {
			return pid, pgid, token, err
		}
		return pid, pgid, token, errors.New("injected process identity rejection")
	}
	defer func() {
		managedProcessIdentity = original
		if startedPID > 0 {
			_ = syscall.Kill(-startedPID, syscall.SIGKILL)
		}
	}()
	code := launchManaged(pipes.outW, request, nil, pipes.stdinR, pipes.stdoutW, pipes.stderrW, nil, nil, time.Second)
	if code != ExitFailure {
		t.Fatalf("launch exit = %d, want failure", code)
	}
	receipt := readReceipt(t, request.ReceiptDir)
	if !receipt.ProcessStarted || receipt.PID <= 0 || receipt.PGID <= 0 {
		t.Fatalf("receipt identity = %+v, want the started process", receipt)
	}
	if !receipt.Cleanup.Proven {
		t.Fatalf("receipt cleanup = %+v, want proven", receipt.Cleanup)
	}
	if got, err := probeGroup(receipt.PID, receipt.PGID, receipt.StartToken); got != GroupGone || err != nil {
		t.Fatalf("group state = %v, %v, want gone", got, err)
	}
}

// testPipes holds both ends of the lifecycle channel and of the three
// business pipes. The supervisor owns inR, outW, stdinR, stdoutW and stderrW;
// the host keeps the opposite ends.
type testPipes struct {
	inR, inW         *os.File
	outR, outW       *os.File
	stdinR, stdinW   *os.File
	stdoutR, stdoutW *os.File
	stderrR, stderrW *os.File
}

func testPipe(t *testing.T) (r, w *os.File) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	return r, w
}

func newTestPipes(t *testing.T) *testPipes {
	t.Helper()
	pipes := &testPipes{}
	pipes.inR, pipes.inW = testPipe(t)
	pipes.outR, pipes.outW = testPipe(t)
	pipes.stdinR, pipes.stdinW = testPipe(t)
	pipes.stdoutR, pipes.stdoutW = testPipe(t)
	pipes.stderrR, pipes.stderrW = testPipe(t)
	t.Cleanup(func() {
		closeAll(pipes.inR, pipes.inW, pipes.outR, pipes.outW, pipes.stdinR, pipes.stdinW, pipes.stdoutR, pipes.stdoutW, pipes.stderrR, pipes.stderrW)
	})
	return pipes
}

// assertLaunchFailedBeforeStart checks the report of a launch that must not
// create a process: a proven receipt without an identity, one error reply
// followed by EOF, and no business pipe left open.
func assertLaunchFailedBeforeStart(t *testing.T, request Message, pipes *testPipes) Message {
	t.Helper()
	// Wait for the error reply before reading the receipt: a supervisor
	// running in another process may not have handled the request yet, and the
	// reply is written only after the receipt.
	if err := pipes.outR.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set lifecycle read deadline: %v", err)
	}
	reader := bufio.NewReader(pipes.outR)
	reply, err := readMessage(reader)
	if err != nil {
		t.Fatalf("read lifecycle reply: %v", err)
	}
	if reply.Type != TypeError || reply.RunID != request.RunID || reply.Error == "" {
		t.Fatalf("lifecycle reply = %+v, want one error reply for run %s", reply, request.RunID)
	}
	if _, err := readMessage(reader); !errors.Is(err, io.EOF) {
		t.Fatalf("lifecycle channel after the error reply = %v, want EOF", err)
	}

	receipt, err := LoadReceipt(request.ReceiptDir, request.RunID)
	if err != nil {
		t.Fatalf("load receipt of the failed launch: %v", err)
	}
	if receipt.ProcessStarted || receipt.PID != 0 || receipt.PGID != 0 || receipt.StartToken != "" {
		t.Fatalf("receipt bound a process that never started: %+v", receipt)
	}
	if receipt.Reason != ReasonLaunchFailed || !receipt.Cleanup.Proven {
		t.Fatalf("receipt = %+v, want a proven %s", receipt, ReasonLaunchFailed)
	}

	assertPipesClosed(t, pipes)
	return reply
}

// assertPipesClosed checks the supervisor closed its ends of the business
// pipes without producing output.
func assertPipesClosed(t *testing.T, pipes *testPipes) {
	t.Helper()
	for _, pipe := range []struct {
		name string
		file *os.File
	}{{"stdout", pipes.stdoutR}, {"stderr", pipes.stderrR}} {
		if err := pipe.file.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatalf("set %s read deadline: %v", pipe.name, err)
		}
		if data, err := io.ReadAll(pipe.file); err != nil {
			t.Errorf("%s stayed open after the supervisor finished: %v", pipe.name, err)
		} else if len(data) != 0 {
			t.Errorf("%s = %q, want no output from a command that never ran", pipe.name, data)
		}
	}
	if _, err := pipes.stdinW.Write([]byte("ping")); err == nil {
		t.Error("managed stdin stayed open after the supervisor finished")
	}
}

// A start request already read must not be dropped because a shutdown signal
// is pending before the managed process exists. The launch has to fail like
// any other launch failure: an error reply, a receipt that proves nothing was
// started, and closed business pipes.
func TestLaunchFailureOnShutdownSignalBeforeStart(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "command-ran")
	fixture := writeManagedFixture(t, "printf 'ran\\n' > \"$1\"\n")
	request := newStartRequest(t, fixture, marker)
	pipes := newTestPipes(t)
	// The shutdown handler is installed before the managed process exists, so
	// the signal can already be queued when the launch reaches its last check
	// before cmd.Start.
	signals := make(chan os.Signal, 1)
	signals <- syscall.SIGTERM

	code := launchManaged(pipes.outW, request, nil, pipes.stdinR, pipes.stdoutW, pipes.stderrW, signals, nil, time.Second)
	if code != ExitFailure {
		_, receiptErr := LoadReceipt(request.ReceiptDir, request.RunID)
		t.Fatalf("launch with a pending shutdown signal = %d, want %d (receipt: %v)", code, ExitFailure, receiptErr)
	}
	assertLaunchFailedBeforeStart(t, request, pipes)
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("managed command ran despite the shutdown signal: stat %s = %v", marker, err)
	}
}

// A start request without a command belongs to the same launch-failure path:
// no process can exist, so the pipes must close and the receipt must prove the
// failure instead of leaving Chord waiting for an EOF.
func TestLaunchFailureWithoutCommandClosesPipes(t *testing.T) {
	request := newStartRequest(t, "")
	pipes := newTestPipes(t)
	code := launchManaged(pipes.outW, request, nil, pipes.stdinR, pipes.stdoutW, pipes.stderrW, nil, nil, time.Second)
	if code != ExitFailure {
		_, receiptErr := LoadReceipt(request.ReceiptDir, request.RunID)
		t.Fatalf("launch without a command = %d, want %d (receipt: %v)", code, ExitFailure, receiptErr)
	}
	reply := assertLaunchFailedBeforeStart(t, request, pipes)
	if !strings.Contains(reply.Error, "without a command") {
		t.Fatalf("lifecycle error = %q, want the missing command", reply.Error)
	}
}

// supervisorProcess is a real supervisor started through Run with the same
// descriptors Start passes. The test holds the start request back, so it can
// signal the supervisor while it waits for that request.
type supervisorProcess struct {
	*testPipes
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

func newSupervisorProcess(t *testing.T) *supervisorProcess {
	t.Helper()
	pipes := newTestPipes(t)
	cmd := exec.Command(os.Args[0], CommandName)
	cmd.Env = supervisorEnvironment()
	cmd.ExtraFiles = []*os.File{pipes.inR, pipes.outW, pipes.stdinR, pipes.stdoutW, pipes.stderrW}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// The supervisor owns these ends now, exactly as Start wires them.
	closeAll(pipes.inR, pipes.outW, pipes.stdinR, pipes.stdoutW, pipes.stderrW)
	p := &supervisorProcess{testPipes: pipes, cmd: cmd, done: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() {
		closeAll(p.inW, p.outR, p.stdinW, p.stdoutR, p.stderrR)
		select {
		case <-p.done:
			return
		case <-time.After(500 * time.Millisecond):
		}
		_ = p.cmd.Process.Kill()
		select {
		case <-p.done:
		case <-time.After(2 * time.Second):
			t.Errorf("supervisor %d did not exit after kill", p.cmd.Process.Pid)
		}
	})
	return p
}

func (p *supervisorProcess) wait(t *testing.T, timeout time.Duration) error {
	t.Helper()
	select {
	case <-p.done:
		return p.err
	case <-time.After(timeout):
		t.Fatalf("supervisor did not exit within %s", timeout)
		return nil
	}
}

func newStartRequest(t *testing.T, command string, args ...string) Message {
	t.Helper()
	runID, err := NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	return Message{
		Type:        TypeStart,
		RunID:       runID,
		Command:     command,
		Args:        args,
		Env:         managedFixtureEnv(),
		Dir:         parent,
		ReceiptDir:  filepath.Join(parent, "receipts"),
		KillGraceMS: 500,
	}
}

// writeRequestPrefix writes all but the closing brace of a valid start
// request, padded well beyond the lifecycle pipe buffer. The frame is
// deliberately left unterminated; a successful write proves the supervisor is
// reading it, so the signal sent next cannot race its startup.
func writeRequestPrefix(t *testing.T, proc *supervisorProcess, request Message) {
	t.Helper()
	data, err := jsonx.Marshal(struct {
		Message
		Pad string `json:"pad"`
	}{Message: request, Pad: strings.Repeat(" ", 1<<20)})
	if err != nil {
		t.Fatal(err)
	}
	if err := proc.inW.SetWriteDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set lifecycle write deadline: %v", err)
	}
	if _, err := io.WriteString(proc.inW, strings.TrimSuffix(string(data), "}")); err != nil {
		t.Fatalf("supervisor did not read the start request: %v", err)
	}
}

func assertNoLifecycleOutput(t *testing.T, out *os.File) {
	t.Helper()
	if err := out.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set lifecycle read deadline: %v", err)
	}
	if data, err := io.ReadAll(out); err != nil {
		t.Fatalf("read lifecycle output: %v", err)
	} else if len(data) != 0 {
		t.Fatalf("lifecycle output = %q, want none without a run identity", data)
	}
}

// A shutdown signal that arrives while Chord is still writing the start
// request must not drop the frame: the single bounded read still returns it
// with the signal that was already taken, so the launch can refuse cleanly.
func TestReadStartRequestKeepsFrameAfterSignal(t *testing.T) {
	type readResult struct {
		message  Message
		received os.Signal
	}
	pipes := newTestPipes(t)
	request := newStartRequest(t, "/bin/true")
	reader := bufio.NewReader(pipes.inR)
	signals := make(chan os.Signal)
	done := make(chan readResult, 1)
	go func() {
		message, received := readStartRequest(reader, pipes.inR, signals)
		done <- readResult{message, received}
	}()
	// The unbuffered send returns only after readStartRequest took the signal,
	// so the frame is written strictly after the signal was observed. The bound
	// keeps a degraded helper from hanging the test forever.
	select {
	case signals <- syscall.SIGTERM:
	case <-time.After(5 * time.Second):
		t.Fatal("readStartRequest did not receive the signal")
	}
	if err := writeMessage(pipes.inW, request); err != nil {
		t.Fatalf("write start request: %v", err)
	}
	var result readResult
	select {
	case result = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("readStartRequest did not return after a complete frame")
	}
	if result.message.Type != TypeStart || result.message.RunID != request.RunID {
		t.Fatalf("request = %+v, want the start frame for run %s", result.message, request.RunID)
	}
	if result.received != syscall.SIGTERM {
		t.Fatalf("received signal = %v, want %v", result.received, syscall.SIGTERM)
	}
	// The signal taken by the helper must still refuse the launch: the same
	// request and received signal go through launchManaged's pre-start check.
	code := launchManaged(pipes.outW, result.message, reader, pipes.stdinR, pipes.stdoutW, pipes.stderrW, signals, result.received, time.Second)
	if code != ExitFailure {
		t.Fatalf("launch with a signal taken during the read = %d, want %d", code, ExitFailure)
	}
	assertLaunchFailedBeforeStart(t, result.message, pipes)
}

// A complete start frame and a queued shutdown signal can both be ready when
// the read starts. Whichever select arm wins, the frame is returned but the
// launch must refuse it before cmd.Start and leave the full failure report.
func TestReadStartRequestSignalAndFrameReady(t *testing.T) {
	type readResult struct {
		message  Message
		received os.Signal
	}
	marker := filepath.Join(t.TempDir(), "command-ran")
	fixture := writeManagedFixture(t, "printf 'ran\\n' > \"$1\"\n")
	request := newStartRequest(t, fixture, marker)
	pipes := newTestPipes(t)
	reader := bufio.NewReader(pipes.inR)
	// The complete frame is already buffered before the signal is queued, so
	// both select arms are ready when readStartRequest runs.
	if err := writeMessage(pipes.inW, request); err != nil {
		t.Fatalf("write start request: %v", err)
	}
	signals := make(chan os.Signal, 1)
	signals <- syscall.SIGTERM
	done := make(chan readResult, 1)
	go func() {
		message, received := readStartRequest(reader, pipes.inR, signals)
		done <- readResult{message, received}
	}()
	var result readResult
	select {
	case result = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("readStartRequest did not return")
	}
	if result.message.Type != TypeStart || result.message.RunID != request.RunID {
		t.Fatalf("request = %+v, want the start frame for run %s", result.message, request.RunID)
	}
	// received is the queued signal when that arm won, or nil with the signal
	// still buffered when the read arm won. Both must fail the launch.
	code := launchManaged(pipes.outW, result.message, reader, pipes.stdinR, pipes.stdoutW, pipes.stderrW, signals, result.received, time.Second)
	if code != ExitFailure {
		t.Fatalf("launch with a ready frame and signal = %d, want %d", code, ExitFailure)
	}
	assertLaunchFailedBeforeStart(t, result.message, pipes)
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("managed command ran despite the queued signal: stat %s = %v", marker, err)
	}
}

// A peer that keeps the lifecycle pipe open with an unterminated frame cannot
// pin the supervisor after a shutdown signal: the single read is bounded and
// ends without a receipt because no run identity was ever complete.
func TestRunStopsIncompleteStartRequestOnShutdown(t *testing.T) {
	request := newStartRequest(t, "/bin/true")
	proc := newSupervisorProcess(t)
	writeRequestPrefix(t, proc, request)
	if err := proc.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal supervisor: %v", err)
	}
	// The write end stays open: only the supervisor's drain deadline can end
	// this read. The wait also covers the default signal disposition delay.
	if err := proc.wait(t, 5*time.Second); err != nil {
		t.Fatalf("supervisor exit = %v, want a clean exit without a complete request", err)
	}
	if _, err := LoadReceipt(request.ReceiptDir, request.RunID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("receipt = %v, want none without a complete request", err)
	}
	assertNoLifecycleOutput(t, proc.outR)
	assertPipesClosed(t, proc.testPipes)
}

// Closing the lifecycle channel without a request is the host-gone path: the
// supervisor exits cleanly and fabricates neither a receipt nor an error.
func TestRunExitsWithoutReceiptWhenStartRequestNeverComes(t *testing.T) {
	proc := newSupervisorProcess(t)
	if err := proc.inW.Close(); err != nil {
		t.Fatalf("close lifecycle channel: %v", err)
	}
	if err := proc.wait(t, 5*time.Second); err != nil {
		t.Fatalf("supervisor exit = %v, want a clean exit without a request", err)
	}
	assertNoLifecycleOutput(t, proc.outR)
	assertPipesClosed(t, proc.testPipes)
}

// No handshake, no run: a supervisor that never answers must not leave Chord
// talking to a process nobody owns, and it must not leave a process behind
// either.
func TestStartFailsWithoutHandshake(t *testing.T) {
	// A supervisor that never speaks: it reads nothing, answers nothing and
	// starts nothing.
	silent := writeManagedFixture(t, "sleep 60\n")
	_, err := Start(Config{
		Command:          []string{silent},
		Child:            ChildSpec{Command: writeManagedFixture(t, "sleep 300\n")},
		HandshakeTimeout: 200 * time.Millisecond,
		KillGrace:        time.Second,
	})
	if err == nil {
		t.Fatal("a supervisor that never answered the handshake was accepted")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("error = %v, want a handshake timeout", err)
	}
	proven, known := StartCleanupProven(err)
	if !known || proven {
		t.Fatalf("cleanup proof = (%v, %v), want a known unproven launch", proven, known)
	}
	// The supervisor was started, so Chord has to be sure it is gone before the
	// caller gives up on the run.
	if commandRunning(t, silent) {
		t.Fatal("an unresponsive supervisor outlived the failed handshake")
	}
}

func TestStartRejectionReceiptProvesCleanup(t *testing.T) {
	dir := t.TempDir()
	_, err := Start(Config{
		Child:            ChildSpec{Command: filepath.Join(t.TempDir(), "missing-child")},
		ReceiptDir:       dir,
		HandshakeTimeout: 2 * time.Second,
		KillGrace:        time.Second,
	})
	if err == nil {
		t.Fatal("a launch with a missing child was accepted")
	}
	proven, known := StartCleanupProven(err)
	if !known || !proven {
		t.Fatalf("cleanup proof = (%v, %v), want a proven rejection", proven, known)
	}
	entries, readErr := os.ReadDir(dir)
	if readErr != nil || len(entries) != 1 {
		t.Fatalf("receipts = %v, %v", entries, readErr)
	}
	runID := strings.TrimSuffix(entries[0].Name(), ".json")
	receipt, loadErr := LoadReceipt(dir, runID)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if receipt.ProcessStarted || !receipt.Cleanup.Proven {
		t.Fatalf("rejection receipt = %+v", receipt)
	}
}

func TestLifecycleStartWriteTimeout(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer closeAll(reader, writer)
	s := &Supervisor{
		in: writer, handshake: make(chan Message, 1), readDone: make(chan struct{}),
		runID: "fixture-run",
	}
	done := make(chan error, 1)
	go func() {
		done <- s.bind(20*time.Millisecond, Config{Child: ChildSpec{
			Command: "fixture", Env: []string{"FIXTURE=" + strings.Repeat("x", 256<<10)},
		}})
	}()
	select {
	case err := <-done:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("start write = %v, want deadline exceeded", err)
		}
	case <-time.After(200 * time.Millisecond):
		writer.Close()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("write did not unblock after pipe close")
		}
		t.Fatal("20ms handshake budget did not bound the start request write")
	}
}

func TestConcurrentStopSharesCleanup(t *testing.T) {
	sup := startSupervised(t, "sleep 300\n", "")
	var calls sync.WaitGroup
	results := make(chan error, 4)
	for range cap(results) {
		calls.Go(func() { results <- sup.Stop(20 * time.Millisecond) })
	}
	done := make(chan struct{})
	go func() { calls.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		sup.retire()
		t.Fatal("concurrent stop did not finish")
	}
	close(results)
	for err := range results {
		if err != nil {
			t.Fatalf("stop = %v", err)
		}
	}
	if !sup.GroupGone() {
		t.Fatal("concurrent stop left the process group alive")
	}
}

func TestLifecycleReplyBackpressureKeepsReceipt(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer closeAll(reader, writer)
	dir := t.TempDir()
	runID, err := NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	r := &supervisedRun{
		out: writer, killGrace: 20 * time.Millisecond,
		request: Message{RunID: runID, ReceiptDir: dir},
	}
	done := make(chan int, 1)
	go func() {
		done <- r.finishWith(Cleanup{Note: strings.Repeat("x", 256<<10)}, nil, ReasonChildExit, 0, 0)
	}()
	select {
	case code := <-done:
		if code != ExitFailure {
			t.Fatalf("finish = %d, want unproven failure", code)
		}
	case <-time.After(200 * time.Millisecond):
		writer.Close()
		t.Fatal("reply backpressure blocked supervisor completion")
	}
	receipt := readReceipt(t, dir)
	if receipt.RunID != runID || receipt.Cleanup.Note == "" {
		t.Fatalf("missing receipt under backpressure: %+v", receipt)
	}
}

func TestInheritedLifecyclePipesSupportDeadlines(t *testing.T) {
	t.Run("input", func(t *testing.T) {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer closeAll(reader, writer)
		fd, err := syscall.Dup(int(reader.Fd()))
		if err != nil {
			t.Fatal(err)
		}
		in, err := lifecycleFile(fd, "lifecycle-in")
		if err != nil {
			syscall.Close(fd)
			t.Fatal(err)
		}
		defer in.Close()
		if err := in.SetReadDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
			t.Fatalf("set read deadline: %v", err)
		}
		if _, err := readMessage(bufio.NewReader(in)); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("inherited pipe read = %v, want deadline exceeded", err)
		}
	})

	t.Run("output", func(t *testing.T) {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer closeAll(reader, writer)
		fd, err := syscall.Dup(int(writer.Fd()))
		if err != nil {
			t.Fatal(err)
		}
		out, err := lifecycleFile(fd, "lifecycle-out")
		if err != nil {
			syscall.Close(fd)
			t.Fatal(err)
		}
		defer out.Close()
		err = writeLifecycleMessage(out, Message{Type: TypeError, Error: strings.Repeat("x", 256<<10)}, time.Now().Add(20*time.Millisecond))
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("inherited pipe write = %v, want deadline exceeded", err)
		}
	})
}

func TestLifecycleStopAndDiscardBackpressure(t *testing.T) {
	for _, operation := range []string{"stop", "discard"} {
		t.Run(operation, func(t *testing.T) {
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer closeAll(reader, writer)
			err = writeLifecycleMessage(writer, Message{Type: TypeError, Error: strings.Repeat("x", 256<<10)}, time.Now().Add(20*time.Millisecond))
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("fill lifecycle pipe = %v", err)
			}
			cmd := exec.Command("true")
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			s := &Supervisor{
				cmd: cmd, in: writer, runID: "fixture-run", killGrace: 20 * time.Millisecond,
				readDone: make(chan struct{}), waited: make(chan struct{}),
			}
			close(s.readDone)
			done := make(chan struct{})
			go func() {
				if operation == "stop" {
					_ = s.Stop(20 * time.Millisecond)
				} else {
					s.discard()
				}
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(time.Second):
				writer.Close()
				t.Fatal("lifecycle backpressure blocked " + operation)
			}
		})
	}
}

// commandRunning reports whether a process is still executing the given
// command line.
func commandRunning(t *testing.T, command string) bool {
	t.Helper()
	out, err := exec.Command("pgrep", "-f", command).Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) != ""
}
