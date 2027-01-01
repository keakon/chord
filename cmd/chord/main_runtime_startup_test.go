package main

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tui"
)

type rootStartupTestRunner struct {
	model        tea.Model
	rendered     chan struct{}
	started      <-chan struct{}
	waitForStart bool
	sent         chan tea.Msg
	receivedMsg  tea.Msg
	runErr       error
}

func (r *rootStartupTestRunner) Run() (tea.Model, error) {
	initCmd := r.model.Init()
	_ = r.model.View()
	close(r.rendered)

	if initCmd != nil {
		go func() {
			if batch, ok := initCmd().(tea.BatchMsg); ok {
				for _, child := range batch {
					go child()
				}
			}
		}()
	}

	if r.waitForStart {
		select {
		case <-r.started:
		case <-time.After(2 * time.Second):
			return r.model, errors.New("runtime startup did not begin")
		}
		return r.model, r.runErr
	}

	select {
	case r.receivedMsg = <-r.sent:
		return r.model, r.runErr
	case <-time.After(2 * time.Second):
		return r.model, errors.New("runtime startup result was not sent")
	}
}

func (r *rootStartupTestRunner) Send(msg tea.Msg) {
	select {
	case r.sent <- msg:
	default:
	}
}

func (r *rootStartupTestRunner) Quit() {}

func rootStartupTestFactory(t *testing.T, runner *rootStartupTestRunner) tuiProgramFactory {
	t.Helper()
	stdin, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := os.Open(os.DevNull)
	if err != nil {
		stdin.Close()
		t.Fatal(err)
	}
	ttyIn, err := os.Open(os.DevNull)
	if err != nil {
		stdin.Close()
		stdout.Close()
		t.Fatal(err)
	}
	ttyOut, err := os.Open(os.DevNull)
	if err != nil {
		stdin.Close()
		stdout.Close()
		ttyIn.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = ttyIn.Close()
		_ = ttyOut.Close()
	})

	return tuiProgramFactory{
		stdin:      stdin,
		stdout:     stdout,
		isTerminal: func(uintptr) bool { return false },
		openTTY: func() (*os.File, *os.File, error) {
			return ttyIn, ttyOut, nil
		},
		newProgram: func(model tea.Model, _ ...tea.ProgramOption) tuiProgramRunner {
			runner.model = model
			return runner
		},
	}
}

func setupRootStartupTest(t *testing.T, runner *rootStartupTestRunner, startRuntime func(*AppContext) (*Runtime, error)) {
	t.Helper()

	oldInitAppRunner := initAppRunner
	oldFactory := rootTUIProgramFactory
	oldRuntimeStarter := rootRuntimeStarter
	oldWizard := runInitialSetupWizardFunc
	oldConfigHome := flagConfigHome
	oldSkip, oldTrust := flagSkipProjectConfig, flagTrustProjectConfig
	oldContinue, oldResume := flagContinueSession, flagResumeSession
	oldFork, oldWorktree := flagForkHistory, flagWorktree
	oldTakeover := flagTakeoverSession
	oldExpected := flagTakeoverExpectedIdentity
	oldTrustDecision := flagWorktreeTrustDecision
	oldWorktreeInfo, oldWorktreeMeta, oldWorktreeReason := flagWorktreeStartupInfo, flagWorktreeStartupMeta, flagWorktreeStartupReason

	t.Cleanup(func() {
		initAppRunner = oldInitAppRunner
		rootTUIProgramFactory = oldFactory
		rootRuntimeStarter = oldRuntimeStarter
		runInitialSetupWizardFunc = oldWizard
		flagConfigHome = oldConfigHome
		flagSkipProjectConfig, flagTrustProjectConfig = oldSkip, oldTrust
		flagContinueSession, flagResumeSession = oldContinue, oldResume
		flagForkHistory, flagWorktree = oldFork, oldWorktree
		flagTakeoverSession = oldTakeover
		flagTakeoverExpectedIdentity = oldExpected
		flagWorktreeTrustDecision = oldTrustDecision
		flagWorktreeStartupInfo, flagWorktreeStartupMeta, flagWorktreeStartupReason = oldWorktreeInfo, oldWorktreeMeta, oldWorktreeReason
	})

	flagConfigHome = ""
	flagSkipProjectConfig, flagTrustProjectConfig = false, false
	flagContinueSession, flagResumeSession = false, ""
	flagForkHistory, flagWorktree = "", ""
	flagTakeoverSession = ""
	flagTakeoverExpectedIdentity = recovery.TakeoverCheckpointIdentity{}
	flagWorktreeTrustDecision = nil
	flagWorktreeStartupInfo, flagWorktreeStartupMeta, flagWorktreeStartupReason = nil, nil, ""

	t.Setenv("CHORD_CONFIG_HOME", t.TempDir())
	t.Setenv("CHORD_PPROF_PORT", "")
	t.Chdir(t.TempDir())
	runInitialSetupWizardFunc = func(context.Context, SetupWizardOptions) error { return nil }

	initAppRunner = func(bool, string, sessionStartupOptions) (*AppContext, error) {
		ctx, cancel := context.WithCancel(context.Background())
		return &AppContext{Ctx: ctx, Cancel: cancel}, nil
	}
	rootTUIProgramFactory = func() tuiProgramFactory {
		return rootStartupTestFactory(t, runner)
	}
	rootRuntimeStarter = startRuntime
}

func TestRunRootStartsRuntimeAfterInitialView(t *testing.T) {
	runner := &rootStartupTestRunner{
		rendered: make(chan struct{}),
		sent:     make(chan tea.Msg, 1),
	}
	runtimeStarted := make(chan struct{})
	runtimeErr := errors.New("runtime startup failed")
	setupRootStartupTest(t, runner, func(*AppContext) (*Runtime, error) {
		select {
		case <-runner.rendered:
		default:
			t.Error("runtime startup began before the initial view")
		}
		close(runtimeStarted)
		return nil, runtimeErr
	})

	err := runRoot(newRootCmd(), nil)
	if !errors.Is(err, runtimeErr) {
		t.Fatalf("runRoot() error = %v, want runtime startup error", err)
	}
	result, ok := runner.receivedMsg.(tui.RuntimeStartupResultMsg)
	if !ok {
		t.Fatalf("runner message = %T, want RuntimeStartupResultMsg", runner.receivedMsg)
	}
	if !errors.Is(result.Err, runtimeErr) {
		t.Fatalf("runtime startup result error = %v, want %v", result.Err, runtimeErr)
	}
	select {
	case <-runtimeStarted:
	default:
		t.Fatal("runtime starter was not called")
	}
}

func TestRunRootCancelsAndJoinsRuntimeStartupOnQuit(t *testing.T) {
	runErr := errors.New("TUI exited")
	runtimeStarted := make(chan struct{})
	runtimeFinished := make(chan struct{})
	runner := &rootStartupTestRunner{
		rendered:     make(chan struct{}),
		started:      runtimeStarted,
		waitForStart: true,
		sent:         make(chan tea.Msg, 1),
		runErr:       runErr,
	}
	setupRootStartupTest(t, runner, func(ac *AppContext) (*Runtime, error) {
		close(runtimeStarted)
		<-ac.Ctx.Done()
		close(runtimeFinished)
		return nil, ac.Ctx.Err()
	})

	err := runRoot(newRootCmd(), nil)
	if !errors.Is(err, runErr) {
		t.Fatalf("runRoot() error = %v, want TUI exit error", err)
	}
	select {
	case <-runtimeFinished:
	default:
		t.Fatal("runRoot returned before runtime startup finished")
	}
}
