package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
)

type fakeHeadlessRuntime struct {
	events  chan agent.AgentEvent
	backend headlessBackend
	closed  bool
	onClose func()
}

func (f *fakeHeadlessRuntime) Close() {
	if f.onClose != nil {
		f.onClose()
	}
	f.closed = true
}
func (f *fakeHeadlessRuntime) Events() <-chan agent.AgentEvent { return f.events }
func (f *fakeHeadlessRuntime) Backend() headlessBackend        { return f.backend }

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

func decodeHeadlessJSONLines(t *testing.T, data []byte) []headlessEnvelope {
	t.Helper()
	var envs []headlessEnvelope
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var env headlessEnvelope
		if err := json.Unmarshal(line, &env); err != nil {
			t.Fatalf("unmarshal %q: %v", line, err)
		}
		envs = append(envs, env)
	}
	return envs
}

func TestRuntimeHeadlessAdapterNilRuntimeIsSafe(t *testing.T) {
	adapter := runtimeHeadlessAdapter{}
	adapter.Close()
	if backend := adapter.Backend(); backend != nil {
		t.Fatalf("Backend() = %#v, want nil", backend)
	}
	events := adapter.Events()
	if events == nil {
		t.Fatal("Events() returned nil channel")
	}
	if _, ok := <-events; ok {
		t.Fatal("nil runtime Events() channel should be closed")
	}
}

func TestRuntimeHeadlessAdapterUsesRuntimeAgent(t *testing.T) {
	ac := newTestAppContext(t)
	rt := &Runtime{Agent: ac.MainAgent}
	adapter := runtimeHeadlessAdapter{rt: rt}
	if got := adapter.Backend(); got != ac.MainAgent {
		t.Fatalf("Backend() = %#v, want main agent", got)
	}
	if got := adapter.Events(); got != ac.MainAgent.Events() {
		t.Fatal("Events() did not return main agent event channel")
	}
	adapter.Close()
}

func TestDefaultHeadlessRunDeps(t *testing.T) {
	deps := defaultHeadlessRunDeps()
	if deps.initApp == nil {
		t.Fatal("default initApp is nil")
	}
	if deps.createRuntime == nil {
		t.Fatal("default createRuntime is nil")
	}
	if deps.stdin != os.Stdin {
		t.Fatal("default stdin should be os.Stdin")
	}
	if deps.stdout != os.Stdout {
		t.Fatal("default stdout should be os.Stdout")
	}
	if !deps.watchParent {
		t.Fatal("default parent watcher should be enabled")
	}
	if deps.parentCheckInterval != time.Second {
		t.Fatalf("parentCheckInterval = %v, want %v", deps.parentCheckInterval, time.Second)
	}
	if deps.getppid == nil || deps.getppid() <= 0 {
		t.Fatal("default getppid should return a process id")
	}
}

func TestDefaultHeadlessRunDepsCreateRuntimePropagatesRuntimeError(t *testing.T) {
	deps := defaultHeadlessRunDeps()
	rt, err := deps.createRuntime(&AppContext{})
	if err == nil || rt != nil {
		t.Fatalf("createRuntime empty app context = (%#v, %v), want nil runtime and error", rt, err)
	}
	if !strings.Contains(err.Error(), "runtime requires an initialized main agent") {
		t.Fatalf("unexpected createRuntime error: %v", err)
	}
}

func TestRunHeadlessWithDepsEmitsReadyAndExitsOnStdinClose(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ac := &AppContext{Ctx: ctx, Cancel: cancel, SessionDir: filepath.Join(t.TempDir(), "session-abc")}
	events := make(chan agent.AgentEvent)
	close(events)
	rt := &fakeHeadlessRuntime{events: events, backend: &mockBackend{}}
	var stdout bytes.Buffer

	err := runHeadlessWithDeps(headlessRunDeps{
		initApp: func(bool, string, sessionStartupOptions) (*AppContext, error) { return ac, nil },
		createRuntime: func(*AppContext) (headlessRuntime, error) {
			return rt, nil
		},
		stdin:       strings.NewReader(""),
		stdout:      &stdout,
		watchParent: false,
	})
	if err != nil {
		t.Fatalf("runHeadlessWithDeps: %v", err)
	}
	if !rt.closed {
		t.Fatal("runtime was not closed")
	}
	envs := decodeHeadlessJSONLines(t, stdout.Bytes())
	ready := findHeadlessEnvelopeValue(envs, "ready")
	if ready == nil {
		t.Fatalf("ready envelope not found in %+v", envs)
	}
	payload, ok := ready.Payload.(map[string]any)
	if !ok || payload["session_id"] != "session-abc" {
		t.Fatalf("ready payload = %#v, want session_id session-abc", ready.Payload)
	}
}

func TestRunHeadlessWithDepsPassesBindLaunchWorktree(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ac := &AppContext{Ctx: ctx, Cancel: cancel, SessionDir: filepath.Join(t.TempDir(), "session-bind")}
	events := make(chan agent.AgentEvent)
	close(events)
	var got sessionStartupOptions
	err := runHeadlessWithDeps(headlessRunDeps{
		bindLaunchWorktree: true,
		initApp: func(_ bool, _ string, opts sessionStartupOptions) (*AppContext, error) {
			got = opts
			return ac, nil
		},
		createRuntime: func(*AppContext) (headlessRuntime, error) {
			return &fakeHeadlessRuntime{events: events, backend: &mockBackend{}}, nil
		},
		stdin:       strings.NewReader(""),
		stdout:      io.Discard,
		watchParent: false,
	})
	if err != nil {
		t.Fatalf("runHeadlessWithDeps: %v", err)
	}
	if !got.BindLaunchWorktree {
		t.Fatalf("BindLaunchWorktree = false, want true")
	}
}

func TestRunHeadlessWithDepsDrainsEventsBeforeClosingOutput(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ac := &AppContext{Ctx: ctx, Cancel: cancel, SessionDir: filepath.Join(t.TempDir(), "session-drain")}
	events := make(chan agent.AgentEvent, 1)
	events <- agent.ContextNoticeEvent{Level: "pressure", Message: "context pressure", MessageIndex: 1}
	close(events)
	rt := &fakeHeadlessRuntime{events: events, backend: &mockBackend{}}
	var stdout bytes.Buffer

	err := runHeadlessWithDeps(headlessRunDeps{
		initApp: func(bool, string, sessionStartupOptions) (*AppContext, error) { return ac, nil },
		createRuntime: func(*AppContext) (headlessRuntime, error) {
			return rt, nil
		},
		stdin:       strings.NewReader(""),
		stdout:      &stdout,
		watchParent: false,
	})
	if err != nil {
		t.Fatalf("runHeadlessWithDeps: %v", err)
	}
	if findHeadlessEnvelopeValue(decodeHeadlessJSONLines(t, stdout.Bytes()), "context_notice") == nil {
		t.Fatal("event emitted before shutdown was lost")
	}
}

func TestRunHeadlessDrainsRepeatedTransfersAfterCommandExit(t *testing.T) {
	ac := newTestAppContext(t)
	ac.Ctx, ac.Cancel = context.WithCancel(t.Context())
	defer ac.Cancel()
	events := make(chan agent.AgentEvent, 3)
	rt := &fakeHeadlessRuntime{
		events: events, backend: &mockBackend{},
		onClose: func() {
			// Runtime.Close runs after the command loop has stopped receiving
			// transfer completions. Fill its one-slot channel, then send again.
			for range 2 {
				events <- agent.SessionTransferEvent{Status: recovery.SessionPauseStatus{
					TransferIdentity: recovery.TransferIdentity{TransferID: "sample-transfer"},
					State:            recovery.SessionPauseSaved,
				}}
			}
			events <- agent.ContextNoticeEvent{Level: "pressure", Message: "drained after transfers", MessageIndex: 1}
			close(events)
		},
	}
	var stdout bytes.Buffer
	err := runHeadlessWithDeps(headlessRunDeps{
		initApp: func(bool, string, sessionStartupOptions) (*AppContext, error) { return ac, nil },
		createRuntime: func(*AppContext) (headlessRuntime, error) {
			return rt, nil
		},
		stdin: strings.NewReader(""), stdout: &stdout,
	})
	if err != nil {
		t.Fatalf("runHeadlessWithDeps: %v", err)
	}
	envs := decodeHeadlessJSONLines(t, stdout.Bytes())
	if findHeadlessEnvelopeValue(envs, "context_notice") == nil {
		t.Fatal("transfer completion blocked the remaining event drain")
	}
}

func TestRunHeadlessWithDepsReportsScannerError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ac := &AppContext{Ctx: ctx, Cancel: cancel, SessionDir: filepath.Join(t.TempDir(), "session-scan")}
	events := make(chan agent.AgentEvent)
	close(events)
	var stdout bytes.Buffer

	err := runHeadlessWithDeps(headlessRunDeps{
		initApp: func(bool, string, sessionStartupOptions) (*AppContext, error) { return ac, nil },
		createRuntime: func(*AppContext) (headlessRuntime, error) {
			return &fakeHeadlessRuntime{events: events, backend: &mockBackend{}}, nil
		},
		stdin:       failingReader{err: errors.New("scan boom")},
		stdout:      &stdout,
		watchParent: false,
	})
	if err != nil {
		t.Fatalf("runHeadlessWithDeps: %v", err)
	}
	envs := decodeHeadlessJSONLines(t, stdout.Bytes())
	if findHeadlessEnvelopeValue(envs, "ready") == nil {
		t.Fatalf("ready envelope not found in %+v", envs)
	}
	errEnv := findHeadlessEnvelopeValue(envs, "error")
	if errEnv == nil {
		t.Fatalf("error envelope not found in %+v", envs)
	}
	payload, _ := errEnv.Payload.(map[string]any)
	msg, _ := payload["message"].(string)
	if !strings.Contains(msg, "stdin read error: scan boom") {
		t.Fatalf("error payload = %#v", errEnv.Payload)
	}
}

func TestReadHeadlessStdinLinesReportsTooLongAndContinues(t *testing.T) {
	input := strings.Repeat("x", headlessStdinMaxLineBytes+1) + "\n{}\n"
	lines := make(chan headlessStdinLine, 4)
	readHeadlessStdinLines(context.Background(), strings.NewReader(input), lines)

	first, ok := <-lines
	if !ok {
		t.Fatal("expected too-long error")
	}
	if first.code != "stdin_line_too_long" || first.err == nil || first.fatal {
		t.Fatalf("first line = %+v, want recoverable stdin_line_too_long", first)
	}
	second, ok := <-lines
	if !ok {
		t.Fatal("expected reader to continue after too-long line")
	}
	if string(second.line) != "{}" || second.err != nil {
		t.Fatalf("second line = %+v, want valid JSON line", second)
	}
}

func TestReadHeadlessStdinLinesKeepsLineContentsIndependent(t *testing.T) {
	// A line larger than the 64KB reader window forces several buffer refills,
	// so the bufio buffer is recycled before the next line arrives; each
	// delivered line must keep its own bytes.
	longLine := strings.Repeat("a", 70*1024)
	lines := make(chan headlessStdinLine, 4)
	readHeadlessStdinLines(context.Background(), strings.NewReader(longLine+"\n"+"b\n"), lines)

	first, ok := <-lines
	if !ok {
		t.Fatal("expected first line")
	}
	if string(first.line) != longLine || first.err != nil {
		t.Fatalf("first line mutated after later reads: len=%d err=%v", len(first.line), first.err)
	}
	second, ok := <-lines
	if !ok {
		t.Fatal("expected second line")
	}
	if string(second.line) != "b" || second.err != nil {
		t.Fatalf("second line = %q err=%v, want %q", second.line, second.err, "b")
	}
}

func TestHeadlessParentWatcherCancelsOnParentChange(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ac := &AppContext{Ctx: ctx, Cancel: cancel}
	calls := make(chan int, 4)
	getppid := func() int {
		calls <- 42
		return 42
	}
	startHeadlessParentWatcher(ac, 7, time.Millisecond, getppid)
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("parent watcher did not cancel context after parent changed")
	}
}

func TestHeadlessParentWatcherKeepsPIDOneParent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ac := &AppContext{Ctx: ctx, Cancel: cancel}
	calls := make(chan int, 16)
	getppid := func() int {
		calls <- 1
		return 1
	}
	startHeadlessParentWatcher(ac, 1, time.Millisecond, getppid)
	for range 3 {
		select {
		case <-calls:
		case <-time.After(time.Second):
			t.Fatal("parent watcher did not poll PID 1 parent")
		}
	}
	select {
	case <-ctx.Done():
		t.Fatal("parent watcher canceled context when parent remained PID 1")
	default:
	}
}

const (
	headlessParentDeathTestModeEnv     = "CHORD_HEADLESS_PARENT_DEATH_TEST_MODE"
	headlessParentDeathTestRootEnv     = "CHORD_HEADLESS_PARENT_DEATH_TEST_ROOT"
	headlessParentDeathTestIdentityEnv = "CHORD_HEADLESS_PARENT_DEATH_TEST_IDENTITY"
	headlessParentDeathWatchdogStart   = 30 * time.Second
	headlessParentDeathWatchdogGrace   = 15 * time.Second
	headlessParentDeathCleanupBudget   = 50 * time.Second
	headlessParentDeathJobRuntimeSec   = 20
)

type headlessParentDeathJobRecord struct {
	GuardianPID int    `json:"guardian_pid"`
	JobID       string `json:"job_id"`
	Identity    string `json:"identity"`
	Status      string `json:"status,omitempty"`
	JobOutput   string `json:"job_output,omitempty"`
	Error       string `json:"error,omitempty"`
}

func TestHeadlessParentDeathStopsManagedJobProcess(t *testing.T) {
	switch os.Getenv(headlessParentDeathTestModeEnv) {
	case "guardian":
		runHeadlessParentDeathGuardian(t)
		return
	case "headless":
		runHeadlessParentDeathHeadless(t)
		return
	}
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix subprocess descriptor inheritance")
	}

	root := t.TempDir()
	identityBytes := make([]byte, 16)
	if _, err := rand.Read(identityBytes); err != nil {
		t.Fatal(err)
	}
	identity := hex.EncodeToString(identityBytes)
	stdinRead, stdinWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdinRead.Close()
	resultPath := filepath.Join(root, "result.json")
	var guardian *exec.Cmd
	var guardianCancel context.CancelFunc
	guardianWaited := false
	guardianStarted := false
	var record headlessParentDeathJobRecord
	defer func() {
		// Keep stdin open through the primary assertions so only guardian exit
		// can trigger the production parent watcher on the success path.
		_ = stdinWrite.Close()
		if guardian != nil && !guardianWaited {
			if err := waitForHeadlessParentDeathCommand(guardian, 5*time.Second); err != nil {
				t.Errorf("guardian cleanup: %v", err)
			}
			guardianWaited = true
		}
		guardianCancel()
		if guardianStarted {
			_, headlessStartedErr := os.Stat(filepath.Join(root, "headless-started"))
			if errors.Is(headlessStartedErr, os.ErrNotExist) {
				return
			}
			if headlessStartedErr != nil {
				t.Errorf("inspect headless start marker during cleanup: %v", headlessStartedErr)
				return
			}
			if resultBytes, err := waitForHeadlessParentDeathFile(
				resultPath, headlessParentDeathCleanupBudget,
			); err == nil {
				var result headlessParentDeathJobRecord
				if decodeErr := json.Unmarshal(resultBytes, &result); decodeErr != nil {
					t.Errorf("decode headless shutdown result during cleanup: %v", decodeErr)
				} else {
					if result.Error != "" {
						t.Errorf("headless shutdown reported an error during cleanup: %s", result.Error)
					}
				}
			} else {
				t.Errorf("headless shutdown did not finish after test cleanup closed stdin: %v", err)
			}
		}
	}()

	guardianCtx, cancelGuardian := context.WithTimeout(context.Background(), 15*time.Second)
	guardianCancel = cancelGuardian
	guardian = exec.CommandContext(
		guardianCtx,
		os.Args[0],
		"-test.run=^TestHeadlessParentDeathStopsManagedJobProcess$",
		"-test.bench="+identity,
	)
	guardian.Env = append(
		os.Environ(),
		headlessParentDeathTestModeEnv+"=guardian",
		headlessParentDeathTestRootEnv+"="+root,
		headlessParentDeathTestIdentityEnv+"="+identity,
	)
	guardian.ExtraFiles = []*os.File{stdinRead}
	if err := guardian.Start(); err != nil {
		t.Fatal(err)
	}
	guardianStarted = true
	_ = stdinRead.Close()
	if err := waitForHeadlessParentDeathCommand(guardian, 12*time.Second); err != nil {
		guardianWaited = true
		logPath := filepath.Join(root, "headless.log")
		logData, _ := os.ReadFile(logPath)
		t.Fatalf("guardian helper failed: %v; headless log: %s", err, logData)
	}
	guardianWaited = true

	metadataBytes, err := waitForHeadlessParentDeathFile(
		filepath.Join(root, "job.json"), 5*time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(metadataBytes, &record); err != nil {
		t.Fatalf("decode managed job metadata: %v", err)
	}
	if record.JobID == "" || record.Identity != identity {
		t.Fatalf("incomplete managed job metadata: %+v", record)
	}
	if record.GuardianPID != guardian.Process.Pid {
		t.Fatalf(
			"headless parent pid = %d, want the guardian helper pid %d",
			record.GuardianPID, guardian.Process.Pid,
		)
	}
	resultBytes, err := waitForHeadlessParentDeathFile(resultPath, 12*time.Second)
	if err != nil {
		logData, _ := os.ReadFile(filepath.Join(root, "headless.log"))
		t.Fatalf("headless did not complete parent-death shutdown: %v; log: %s", err, logData)
	}
	if err := json.Unmarshal(resultBytes, &record); err != nil {
		t.Fatalf("decode managed job shutdown result: %v", err)
	}
	if record.Error != "" {
		t.Fatalf("headless helper error: %s", record.Error)
	}
	if record.Status != "killed" {
		t.Fatalf("managed job status = %q, want killed after AppContext shutdown", record.Status)
	}
	if !strings.Contains(record.JobOutput, "[status: killed (") {
		t.Fatalf("terminal job output does not report a killed job: %q", record.JobOutput)
	}
	if strings.Contains(record.JobOutput, "process group could not be confirmed exited") {
		t.Fatalf("managed process-group cleanup was unconfirmed: %q", record.JobOutput)
	}
	gracefulPath := filepath.Join(root, "descendant-term.txt")
	graceful, err := os.ReadFile(gracefulPath)
	if err != nil {
		t.Fatalf("managed descendant did not handle SIGTERM: %v", err)
	}
	if string(graceful) != "graceful" {
		t.Fatalf("managed descendant termination marker = %q, want graceful", graceful)
	}
}

func runHeadlessParentDeathGuardian(t *testing.T) {
	t.Helper()
	root := os.Getenv(headlessParentDeathTestRootEnv)
	identity := os.Getenv(headlessParentDeathTestIdentityEnv)
	stdin := os.NewFile(3, "headless-stdin")
	if root == "" || identity == "" || stdin == nil {
		t.Fatal("guardian helper is missing its inherited stdin pipe")
	}
	headlessLog, err := os.OpenFile(
		filepath.Join(root, "headless.log"),
		os.O_CREATE|os.O_WRONLY|os.O_TRUNC,
		0o600,
	)
	if err != nil {
		t.Fatal(err)
	}
	headless := exec.Command(
		os.Args[0],
		"-test.run=^TestHeadlessParentDeathStopsManagedJobProcess$",
		"-test.bench="+identity,
	)
	headless.Env = append(
		os.Environ(),
		headlessParentDeathTestModeEnv+"=headless",
		headlessParentDeathTestRootEnv+"="+root,
		headlessParentDeathTestIdentityEnv+"="+identity,
	)
	headless.Stdin = stdin
	headless.Stdout = io.Discard
	headless.Stderr = headlessLog
	if err := headless.Start(); err != nil {
		_ = headlessLog.Close()
		t.Fatal(err)
	}
	_ = stdin.Close()
	_ = headlessLog.Close()
	_, err = waitForHeadlessParentDeathFile(
		filepath.Join(root, "job.json"), 8*time.Second,
	)
	if err != nil {
		t.Fatalf("headless did not start its managed job: %v", err)
	}
	os.Exit(0)
}

func runHeadlessParentDeathHeadless(t *testing.T) {
	t.Helper()
	root := os.Getenv(headlessParentDeathTestRootEnv)
	identity := os.Getenv(headlessParentDeathTestIdentityEnv)
	if root == "" || identity == "" {
		t.Fatal("headless helper is missing its result directory")
	}
	shutdownDone := make(chan struct{})
	appCtx, appCancel := context.WithCancel(context.Background())
	var jobID string
	go func() {
		timer := time.NewTimer(headlessParentDeathWatchdogStart)
		defer timer.Stop()
		select {
		case <-shutdownDone:
			return
		case <-timer.C:
		}
		appCancel()
		select {
		case <-shutdownDone:
		case <-time.After(headlessParentDeathWatchdogGrace):
			os.Exit(2)
		}
	}()
	ac := newTestAppContext(t)
	ac.Ctx, ac.Cancel = appCtx, appCancel
	ac.Cfg = config.DefaultConfig()
	ac.Registry = tools.NewRegistry()
	ac.MainAgent.MarkSkillsReady()
	var record headlessParentDeathJobRecord
	if err := os.WriteFile(
		filepath.Join(root, "headless-started"), []byte("started"), 0o600,
	); err != nil {
		t.Fatal(err)
	}

	err := runHeadlessWithDeps(headlessRunDeps{
		initApp: func(bool, string, sessionStartupOptions) (*AppContext, error) {
			return ac, nil
		},
		createRuntime: func(ac *AppContext) (headlessRuntime, error) {
			rt, err := createRuntime(ac)
			if err != nil {
				return nil, err
			}
			readyPath := filepath.Join(root, "descendant-ready.txt")
			command := fmt.Sprintf(
				"sh -c %s %s %s %s & wait",
				shellQuoteForHeadlessTest(
					"identity=$0; marker=$1; ready=$2; trap 'printf graceful > \"$marker\"; exit 0' TERM; printf '%s' \"$identity\" > \"$ready\"; i=0; while [ \"$i\" -lt 10 ]; do sleep 1; i=$((i + 1)); done",
				),
				shellQuoteForHeadlessTest(identity),
				shellQuoteForHeadlessTest(filepath.Join(root, "descendant-term.txt")),
				shellQuoteForHeadlessTest(readyPath),
			)
			jobCtx := tools.WithEventSender(
				tools.WithSessionDir(
					tools.WithAgentID(context.Background(), "main"),
					ac.SessionDir,
				),
				discardEventSender{},
			)
			createdJobID, err := tools.ExecuteJobForTest(
				jobCtx, command, "parent-death lifecycle job", new(headlessParentDeathJobRuntimeSec),
			)
			if err != nil {
				return nil, err
			}
			jobID = createdJobID
			ready, err := waitForHeadlessParentDeathFile(readyPath, 5*time.Second)
			if err != nil {
				rt.Close()
				return nil, fmt.Errorf("managed descendant did not become ready: %w", err)
			}
			if strings.TrimSpace(string(ready)) != identity {
				rt.Close()
				return nil, fmt.Errorf("managed descendant identity = %q, want %q", ready, identity)
			}
			record = headlessParentDeathJobRecord{
				GuardianPID: os.Getppid(),
				JobID:       createdJobID,
				Identity:    identity,
			}
			if err := writeHeadlessParentDeathJSON(
				filepath.Join(root, "job.json"), record,
			); err != nil {
				rt.Close()
				return nil, err
			}
			return runtimeHeadlessAdapter{rt: rt}, nil
		},
		stdin:               os.Stdin,
		stdout:              os.Stdout,
		watchParent:         true,
		parentCheckInterval: 10 * time.Millisecond,
	})
	if err != nil {
		record.Error = err.Error()
	}
	if jobID != "" {
		if err := waitForHeadlessParentDeathJobNotActive(
			ac.SessionDir, jobID, 25*time.Second,
		); err != nil {
			record.Error = fmt.Sprintf("managed job did not exit during cleanup: %v", err)
		}
		if state, ok := tools.JobStateByID(ac.SessionDir, jobID); ok {
			record.Status = state.Status
		} else {
			if record.Error == "" {
				record.Error = "managed job disappeared from the registry"
			}
		}
		raw, _ := json.Marshal(map[string]string{"job_id": jobID})
		record.JobOutput, err = (tools.JobOutputTool{}).Execute(
			tools.WithSessionDir(
				tools.WithAgentID(context.Background(), "main"),
				ac.SessionDir,
			),
			raw,
		)
		if err != nil && record.Error == "" {
			record.Error = fmt.Sprintf("read terminal job result: %v", err)
		}
		tools.AckJobFinishedNotification(ac.SessionDir, jobID)
		if err := tools.MarkJobResultConsumed(ac.SessionDir, jobID); err != nil && record.Error == "" {
			record.Error = fmt.Sprintf("consume terminal job result: %v", err)
		}
		if _, err := tools.StopAllJobsForSessionSwitch(ac.SessionDir); err != nil && record.Error == "" {
			record.Error = fmt.Sprintf("stop managed job after result capture: %v", err)
		}
	}
	if writeErr := writeHeadlessParentDeathJSON(
		filepath.Join(root, "result.json"), record,
	); writeErr != nil {
		t.Errorf("write headless shutdown result: %v", writeErr)
	}
	close(shutdownDone)
}

func shellQuoteForHeadlessTest(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func waitForHeadlessParentDeathJobNotActive(sessionDir, jobID string, budget time.Duration) error {
	deadline := time.Now().Add(budget)
	for {
		state, ok := tools.JobStateByID(sessionDir, jobID)
		if !ok || (!state.Active() && !state.ResultPending) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("managed job %s did not finish cleanup: %+v", jobID, state)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitForHeadlessParentDeathCommand(command *exec.Cmd, budget time.Duration) error {
	if command == nil || command.Process == nil {
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(budget):
		killErr := command.Process.Kill()
		select {
		case err := <-done:
			if killErr != nil {
				return fmt.Errorf("guardian wait timed out; kill failed: %w (wait: %v)", killErr, err)
			}
			return fmt.Errorf("guardian wait timed out; process was killed: %w", err)
		case <-time.After(budget):
			return fmt.Errorf("guardian wait timed out and process did not reap after kill: %w", killErr)
		}
	}
}

func waitForHeadlessParentDeathFile(path string, budget time.Duration) ([]byte, error) {
	deadline := time.Now().Add(budget)
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			return data, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func writeHeadlessParentDeathJSON(path string, record headlessParentDeathJobRecord) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("publish %s: %w", path, err)
	}
	return nil
}

func TestRunHeadlessWithDepsClosesRuntimeBeforeDeferredAppClose(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ac := &AppContext{Ctx: ctx, Cancel: cancel, SessionDir: filepath.Join(t.TempDir(), "session-close-order")}
	var closeOrderMu sync.Mutex
	closeOrder := make([]string, 0, 2)
	origCancel := ac.Cancel
	ac.Cancel = func() {
		closeOrderMu.Lock()
		closeOrder = append(closeOrder, "app")
		closeOrderMu.Unlock()
		origCancel()
	}
	// AppContext.Close is a method, so verify ordering by observing runtime close
	// before context cancellation triggered by deferred ac.Close().
	events := make(chan agent.AgentEvent)
	close(events)
	rt := &fakeHeadlessRuntime{
		events:  events,
		backend: &mockBackend{},
		onClose: func() {
			closeOrderMu.Lock()
			closeOrder = append(closeOrder, "runtime")
			closeOrderMu.Unlock()
		},
	}
	var stdout bytes.Buffer

	err := runHeadlessWithDeps(headlessRunDeps{
		initApp: func(bool, string, sessionStartupOptions) (*AppContext, error) { return ac, nil },
		createRuntime: func(*AppContext) (headlessRuntime, error) {
			return rt, nil
		},
		stdin:       strings.NewReader(""),
		stdout:      &stdout,
		watchParent: false,
	})
	if err != nil {
		t.Fatalf("runHeadlessWithDeps: %v", err)
	}
	closeOrderMu.Lock()
	defer closeOrderMu.Unlock()
	if len(closeOrder) < 3 {
		t.Fatalf("close order = %#v, want stdin-cancel, runtime close, final app close", closeOrder)
	}
	// Transport shutdown can cancel the context again. Observe cancellation on
	// both sides of runtime close without assuming there is only one final call.
	for idx, label := range closeOrder {
		if label == "runtime" && idx > 0 && idx < len(closeOrder)-1 && closeOrder[idx-1] == "app" && closeOrder[idx+1] == "app" {
			return
		}
	}
	t.Fatalf("close order = %#v, want context cancellation before and after runtime close", closeOrder)
}

func TestRunHeadlessWithDepsReportsRuntimeInitFailureAndClosesApp(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ac := &AppContext{Ctx: ctx, Cancel: cancel, SessionDir: filepath.Join(t.TempDir(), "session-init-fail")}
	closed := make(chan struct{}, 1)
	origCancel := ac.Cancel
	ac.Cancel = func() {
		select {
		case closed <- struct{}{}:
		default:
		}
		origCancel()
	}

	err := runHeadlessWithDeps(headlessRunDeps{
		initApp: func(bool, string, sessionStartupOptions) (*AppContext, error) { return ac, nil },
		createRuntime: func(*AppContext) (headlessRuntime, error) {
			return nil, errors.New("runtime boom")
		},
		stdin:       strings.NewReader(""),
		stdout:      &bytes.Buffer{},
		watchParent: false,
	})
	if err == nil || !strings.Contains(err.Error(), "runtime boom") {
		t.Fatalf("runHeadlessWithDeps err = %v, want runtime boom", err)
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("app context close/cancel was not triggered on runtime init failure")
	}
}

func TestRunHeadlessWithDepsParentWatcherIsolationDisabled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ac := &AppContext{Ctx: ctx, Cancel: cancel, SessionDir: filepath.Join(t.TempDir(), "session-no-watch")}
	events := make(chan agent.AgentEvent)
	close(events)
	var getppidCalls int
	var stdout bytes.Buffer

	err := runHeadlessWithDeps(headlessRunDeps{
		initApp: func(bool, string, sessionStartupOptions) (*AppContext, error) { return ac, nil },
		createRuntime: func(*AppContext) (headlessRuntime, error) {
			return &fakeHeadlessRuntime{events: events, backend: &mockBackend{}}, nil
		},
		stdin:       strings.NewReader(""),
		stdout:      &stdout,
		watchParent: false,
		getppid: func() int {
			getppidCalls++
			return 1
		},
	})
	if err != nil {
		t.Fatalf("runHeadlessWithDeps: %v", err)
	}
	if getppidCalls != 0 {
		t.Fatalf("getppid calls = %d, want 0 when parent watcher disabled", getppidCalls)
	}
}

// A headless local shell command that outgrows the capture cap must keep its
// newest output, the same tail the shell tool keeps: the failure that made the
// output long lands at the end, so a stale head would hide exactly what the
// integration needs.
func TestRunHeadlessLocalShellKeepsTheNewestOutput(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not in PATH")
	}
	if _, err := exec.LookPath("yes"); err != nil {
		t.Skip("yes not in PATH")
	}
	// Well past the capture cap, with a marker at the very end.
	out, err := tools.RunLocalShellCapture(context.Background(), "", "yes x | head -c 600000; printf END_MARKER")
	if err != nil {
		t.Fatalf("RunLocalShellCapture: %v", err)
	}
	if !strings.Contains(out, "END_MARKER") {
		t.Fatalf("captured output dropped the newest bytes (len=%d)", len(out))
	}
	if !strings.HasPrefix(out, "...(output truncated:") {
		t.Fatalf("captured output is missing the truncation notice: %.60q", out)
	}
	if len(out) >= 600000 {
		t.Fatalf("captured output len = %d, want the window bounded below the produced size", len(out))
	}
}
