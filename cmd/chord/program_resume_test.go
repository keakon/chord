package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/tui"
)

func TestProgramResumeCommandPreservesEffectiveConfiguration(t *testing.T) {
	ac := &AppContext{PathLocator: &config.PathLocator{
		ConfigHome:   "/sample/config",
		StateDir:     "/sample/state",
		SessionsRoot: "/sample/sessions",
		CacheDir:     "/sample/cache",
		LogsDir:      "/sample/logs",
	}}
	prevAPIBase := flagAPIBase
	flagAPIBase = "https://api.example.invalid/v1"
	defer func() { flagAPIBase = prevAPIBase }()

	got, ok := programResumeCommand(ac, true)
	if !ok {
		t.Fatal("programResumeCommand returned false for valid paths and API URL")
	}
	want := []string{
		"--config-home", "/sample/config",
		"--state-dir", "/sample/state",
		"--sessions-dir", "/sample/sessions",
		"--cache-dir", "/sample/cache",
		"--logs-dir", "/sample/logs",
		"--api-base", "https://api.example.invalid/v1",
		"--skip-project-config",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("programResumeCommand() = %#v, want %#v", got, want)
	}
}

func TestProgramResumeCommandRejectsUnsafeOrUnresolvedConfiguration(t *testing.T) {
	ac := &AppContext{PathLocator: &config.PathLocator{
		ConfigHome:   "/sample/config",
		StateDir:     "/sample/state",
		SessionsRoot: "/sample/sessions",
		CacheDir:     "/sample/cache",
		LogsDir:      "/sample/logs",
	}}
	prevAPIBase := flagAPIBase
	defer func() { flagAPIBase = prevAPIBase }()

	for _, apiBase := range []string{
		"https://user:password@api.example.invalid/v1",
		"https://api.example.invalid/v1?api_key=sample-secret",
		"https://api.example.invalid/v1?sig=sample-secret",
		"https://api.example.invalid/v1#sample-secret",
		"api.example.invalid/v1",
	} {
		flagAPIBase = apiBase
		if _, ok := programResumeCommand(ac, false); ok {
			t.Errorf("programResumeCommand accepted unsafe API base %q", apiBase)
		}
	}
	flagAPIBase = ""
	ac.PathLocator.CacheDir = "relative"
	if _, ok := programResumeCommand(ac, false); ok {
		t.Fatal("programResumeCommand accepted a relative effective path")
	}
}

func TestTUIProgramFactoryFallbackTTYPreservesResumeStateOnCancellation(t *testing.T) {
	const token = "dummy-token-replace-me"
	stdin, err := os.CreateTemp(t.TempDir(), "stdin")
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	defer stdout.Close()
	ttyIn, err := os.CreateTemp(t.TempDir(), "tty-in")
	if err != nil {
		t.Fatal(err)
	}
	defer ttyIn.Close()
	ttyOut, err := os.CreateTemp(t.TempDir(), "tty-out")
	if err != nil {
		t.Fatal(err)
	}
	defer ttyOut.Close()

	reporter := tui.NewProgramResumeReporter(token, t.TempDir(), []string{"chord", "resume"}, nil)
	runner := &fakeTUIRunner{runErr: context.Canceled}
	var model tea.Model
	factory := tuiProgramFactory{
		stdin:  stdin,
		stdout: stdout,
		isTerminal: func(fd uintptr) bool {
			return fd == ttyOut.Fd()
		},
		openTTY: func() (*os.File, *os.File, error) {
			return ttyIn, ttyOut, nil
		},
		newProgram: func(created tea.Model, _ ...tea.ProgramOption) tuiProgramRunner {
			model = created
			return runner
		},
	}
	plan, err := factory.build(&AppContext{}, reporter)
	if err != nil {
		t.Fatalf("factory.build: %v", err)
	}
	field := reflect.ValueOf(model).Elem().FieldByName("programResumeReporter")
	if !field.IsValid() || field.IsNil() {
		t.Fatal("fallback TTY did not enable the program resume reporter")
	}
	if _, err := plan.runner.Run(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}
	if contents, err := os.ReadFile(ttyOut.Name()); err != nil {
		t.Fatal(err)
	} else if strings.Contains(string(contents), ":clear=1:mac=") {
		t.Fatalf("cancellation output = %q, must preserve OSC 7577 resume state", contents)
	}
}

func TestChordCommandOnPathRequiresCurrentExecutable(t *testing.T) {
	dir := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(executable, filepath.Join(dir, "chord")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if !chordCommandOnPath() {
		t.Fatal("chordCommandOnPath rejected a PATH symlink to the current executable")
	}

	otherDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(otherDir, "chord"), []byte("not chord"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", otherDir)
	if chordCommandOnPath() {
		t.Fatal("chordCommandOnPath accepted a different executable")
	}
}

// TestProgramResumeArgumentsParseWithResumeCommand runs the reported argv
// through the real command tree: a flag the resume command does not accept
// would make every terminal restore fail.
func TestProgramResumeArgumentsParseWithResumeCommand(t *testing.T) {
	prevAPIBase, prevSkip, prevTrust := flagAPIBase, flagSkipProjectConfig, flagTrustProjectConfig
	prevPaths := []string{flagConfigHome, flagStateDir, flagSessionsDir, flagCacheDir, flagLogsDir}
	t.Cleanup(func() {
		flagAPIBase, flagSkipProjectConfig, flagTrustProjectConfig = prevAPIBase, prevSkip, prevTrust
		flagConfigHome, flagStateDir, flagSessionsDir, flagCacheDir, flagLogsDir = prevPaths[0], prevPaths[1], prevPaths[2], prevPaths[3], prevPaths[4]
	})
	ac := &AppContext{PathLocator: &config.PathLocator{
		ConfigHome:   "/sample/config",
		StateDir:     "/sample/state",
		SessionsRoot: "/sample/sessions",
		CacheDir:     "/sample/cache",
		LogsDir:      "/sample/logs",
	}}
	flagAPIBase = "https://api.example.invalid/v1"
	configArgs, ok := programResumeCommand(ac, true)
	if !ok {
		t.Fatal("programResumeCommand returned false for valid configuration")
	}

	root := newRootCmd()
	argv := append([]string{"resume", "session-1"}, configArgs...)
	resume, rest, err := root.Find(argv)
	if err != nil {
		t.Fatalf("find resume command: %v", err)
	}
	if resume.Name() != "resume" {
		t.Fatalf("argv resolved to %q, want resume", resume.Name())
	}
	if err := resume.ParseFlags(rest); err != nil {
		t.Fatalf("resume rejected reported arguments %q: %v", configArgs, err)
	}
	if got := resume.Flags().Args(); !reflect.DeepEqual(got, []string{"session-1"}) {
		t.Fatalf("resume positional args = %q, want the session id", got)
	}
	if !flagSkipProjectConfig || flagSessionsDir != "/sample/sessions" || flagAPIBase != "https://api.example.invalid/v1" {
		t.Fatalf("resume flags = {skip:%t sessions:%q api:%q}, want reported values", flagSkipProjectConfig, flagSessionsDir, flagAPIBase)
	}
}

func TestCaptureProgramResumeTokenUnsetsEnvironment(t *testing.T) {
	prev := capturedProgramResumeToken
	t.Cleanup(func() { capturedProgramResumeToken = prev })
	t.Setenv("OSC7577_TOKEN", "dummy-token-replace-me")
	captureProgramResumeToken()
	if capturedProgramResumeToken != "dummy-token-replace-me" {
		t.Fatalf("captured token = %q", capturedProgramResumeToken)
	}
	if _, ok := os.LookupEnv("OSC7577_TOKEN"); ok {
		t.Fatal("OSC7577_TOKEN remains in the process environment")
	}
}
