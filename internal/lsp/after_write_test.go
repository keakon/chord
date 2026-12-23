package lsp

import (
	"bytes"
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/keakon/golog"
	"github.com/keakon/golog/log"
	"github.com/keakon/x/powernap/pkg/lsp/protocol"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/logtest"
)

// formattedStartFailures renders the start-failure records a path would report;
// the production path uses startFailureInfosForPath directly so it can also add
// one degradation note per server.
func formattedStartFailures(m *Manager, path string) []string {
	return formatStartFailures(m.startFailureInfosForPath(path))
}

// TestStartFailuresForPathSkipsServersForOtherFileTypes guards the multi-server
// contract: a start-failure note for a path must only name servers that handle
// that path's file type, not every server configured under the same root.
func TestStartFailuresForPathSkipsServersForOtherFileTypes(t *testing.T) {
	root := resolvedTempDir(t)
	mgr := NewManager(&config.Config{
		LSP: map[string]config.LSPServerConfig{
			"gopls":      {FileTypes: []string{".go"}},
			"typescript": {FileTypes: []string{".ts", ".js"}},
		},
	}, root, nil)

	mgr.startFailMu.Lock()
	mgr.startFail[testKey(mgr, "gopls")] = "init timeout"
	mgr.startFailMu.Unlock()

	got := formattedStartFailures(mgr, filepath.Join(root, "main.go"))
	want := []string{"gopls: init timeout"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("formattedStartFailures(.go) = %#v, want %#v", got, want)
	}
}

// TestStartFailuresForPathUsesMatchingRootRecord guards the per-root contract:
// with multiple roots for the same server, the start-failure note must reflect
// the record for this path's root, not an arbitrary same-named server.
func TestStartFailuresForPathUsesMatchingRootRecord(t *testing.T) {
	root := resolvedTempDir(t)
	otherRoot := resolvedTempDir(t)
	mgr := NewManager(&config.Config{
		LSP: map[string]config.LSPServerConfig{
			"gopls": {FileTypes: []string{".go"}},
		},
	}, root, nil)

	mgr.clientsMu.Lock()
	// gopls is running under otherRoot; from this path's root it is missing.
	mgr.clients[clientKey{name: "gopls", root: otherRoot}] = &Client{cwd: otherRoot, cfg: config.LSPServerConfig{FileTypes: []string{".go"}}}
	mgr.clientsMu.Unlock()

	// Init failure is recorded only for otherRoot's run, not this path's.
	mgr.startFailMu.Lock()
	mgr.startFail[clientKey{name: "gopls", root: otherRoot}] = "other root failure"
	mgr.startFailMu.Unlock()

	got := formattedStartFailures(mgr, filepath.Join(root, "main.go"))
	want := []string{"gopls: not started"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("formattedStartFailures = %#v, want %#v", got, want)
	}

	// Same path's root failed to start this time: the matching record wins.
	mgr.startFailMu.Lock()
	mgr.startFail[clientKey{name: "gopls", root: root}] = "init timeout"
	mgr.startFailMu.Unlock()
	got = formattedStartFailures(mgr, filepath.Join(root, "main.go"))
	want = []string{"gopls: init timeout"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("formattedStartFailures = %#v, want %#v", got, want)
	}
}

func TestLogStartFailuresUsesWarnLevel(t *testing.T) {
	root := resolvedTempDir(t)
	mgr := NewManager(&config.Config{
		LSP: map[string]config.LSPServerConfig{
			"gopls": {FileTypes: []string{".go"}},
		},
	}, root, nil)
	path := filepath.Join(root, "main.go")
	mgr.startFailMu.Lock()
	mgr.startFail[testKey(mgr, "gopls")] = "init timeout"
	mgr.startFailMu.Unlock()

	var logs bytes.Buffer
	log.SetDefaultLogger(logtest.NewLogger(&logs, golog.InfoLevel))
	t.Cleanup(func() { log.SetDefaultLogger(logtest.NewLogger(nil, golog.InfoLevel)) })

	mgr.logStartFailures(path, true)
	if output := logs.String(); !strings.Contains(output, "lsp: language server start failed") || !strings.Contains(output, "init timeout") {
		t.Fatalf("startup failure was not logged at info-filtered logger:\n%s", output)
	}
}

func TestLogStartFailuresReportsStartingServerAsExhaustedWait(t *testing.T) {
	for _, budgetLogged := range []bool{false, true} {
		t.Run(map[bool]string{false: "own wait", true: "budget logged"}[budgetLogged], func(t *testing.T) {
			root := resolvedTempDir(t)
			mgr := NewManager(&config.Config{
				LSP: map[string]config.LSPServerConfig{
					"gopls": {FileTypes: []string{".go"}},
				},
			}, root, nil)
			path := filepath.Join(root, "main.go")
			mgr.clientsMu.Lock()
			mgr.starting[testKey(mgr, "gopls")] = true
			mgr.clientsMu.Unlock()

			var logs bytes.Buffer
			log.SetDefaultLogger(logtest.NewLogger(&logs, golog.InfoLevel))
			t.Cleanup(func() { log.SetDefaultLogger(logtest.NewLogger(nil, golog.InfoLevel)) })

			mgr.logStartFailures(path, budgetLogged)
			output := logs.String()
			if strings.Contains(output, "start failed") {
				t.Fatalf("a server still starting was logged as a start failure:\n%s", output)
			}
			logged := strings.Contains(output, "lsp: language server still starting, diagnostics wait exhausted") && strings.Contains(output, "servers=gopls")
			if logged == budgetLogged {
				t.Fatalf("exhausted wait logged=%v, want %v:\n%s", logged, !budgetLogged, output)
			}
		})
	}
}

func TestCancelledWriteDoesNotLogStartFailure(t *testing.T) {
	root := resolvedTempDir(t)
	mgr := NewManager(&config.Config{
		LSP: map[string]config.LSPServerConfig{
			"gopls": {FileTypes: []string{".go"}},
		},
	}, root, nil)
	path := filepath.Join(root, "main.go")
	mgr.startFailMu.Lock()
	mgr.startFail[testKey(mgr, "gopls")] = "init timeout"
	mgr.startFailMu.Unlock()

	// No server process: the client wait ends the way a cancelled one does.
	origWait := afterWriteWaitForClient
	afterWriteWaitForClient = func(*Manager, context.Context, string, time.Duration) (*Client, bool) { return nil, false }
	t.Cleanup(func() { afterWriteWaitForClient = origWait })

	var logs bytes.Buffer
	log.SetDefaultLogger(logtest.NewLogger(&logs, golog.InfoLevel))
	t.Cleanup(func() { log.SetDefaultLogger(logtest.NewLogger(nil, golog.InfoLevel)) })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	prepared := mgr.prepareAfterFileWrite(ctx, path, "package main\n", "", WatchedFileChanged, false, time.Now())
	result := mgr.awaitPreparedAfterFileWrite(ctx, &prepared, false, "")
	if result.Status != FileWriteStatusCancelled {
		t.Fatalf("status = %v, want cancelled", result.Status)
	}
	if output := logs.String(); strings.Contains(output, "start failed") {
		t.Fatalf("cancelled write logged a start failure:\n%s", output)
	}
}

func TestAfterFileWriteToolResultCancelledWaitDoesNotAppendWaitNote(t *testing.T) {
	mgr, path, client := newAfterWriteTestManager(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	out := mgr.AfterFileWriteToolResult(ctx, path, "package main", "Successfully wrote 12 bytes", false, WatchedFileChanged, "")
	if strings.Contains(out, "Failed to sync buffer") {
		t.Fatalf("sync errors should no longer be appended to tool output: %q", out)
	}
	if out != "Successfully wrote 12 bytes" {
		t.Fatalf("non-actionable notes should not modify base output: %q", out)
	}
	if strings.Contains(out, "No diagnostic push received") {
		t.Fatalf("wait note should not be appended to tool output: %q", out)
	}

	_ = client
}

func TestAfterFileWriteToolResultCancelledWaitOmitsCachedDiagnostics(t *testing.T) {
	mgr, path, client := newAfterWriteTestManager(t)
	uri := protocol.DocumentURI(client.pathToURI(path))
	client.diagnostics[uri] = []protocol.Diagnostic{
		{
			Severity: protocol.SeverityError,
			Range: protocol.Range{
				Start: protocol.Position{Line: 0, Character: 0},
				End:   protocol.Position{Line: 0, Character: 1},
			},
			Message: "expected package name",
			Source:  "gopls",
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	out := mgr.AfterFileWriteToolResult(ctx, path, "package main", "Successfully wrote 12 bytes", false, WatchedFileChanged, "")
	if strings.Contains(out, "expected package name") {
		t.Fatalf("cancelled output should omit cached diagnostics: %q", out)
	}
	if out != "Successfully wrote 12 bytes" {
		t.Fatalf("cancelled output should keep the base result: %q", out)
	}
	if strings.Contains(out, "Failed to sync buffer") {
		t.Fatalf("sync errors should not leak to tool output: %q", out)
	}
	if strings.Contains(out, "No diagnostic push received") {
		t.Fatalf("wait note should not be appended to tool output: %q", out)
	}
}

func TestAfterFileWriteToolResultPassesCallerContextToDidChangeAndWaiter(t *testing.T) {
	mgr, path, _ := newAfterWriteTestManager(t)

	origDidChange := afterWriteDidChange
	origNotify := afterWriteNotifyWatchedFileChanged
	origAwait := afterWriteAwaitWaiter
	t.Cleanup(func() {
		afterWriteDidChange = origDidChange
		afterWriteNotifyWatchedFileChanged = origNotify
		afterWriteAwaitWaiter = origAwait
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var didChangeErr error
	var notifyErr error
	var awaitErr error
	afterWriteNotifyWatchedFileChanged = func(_ *Manager, gotCtx context.Context, gotPath string, changeType protocol.FileChangeType) map[string]error {
		if gotPath != path {
			t.Fatalf("watched-file path = %q, want %q", gotPath, path)
		}
		if changeType != protocol.Changed {
			t.Fatalf("watched-file change type = %v, want Changed", changeType)
		}
		notifyErr = gotCtx.Err()
		return nil
	}
	afterWriteDidChange = func(_ *Manager, gotCtx context.Context, gotPath string, content string) (map[string]int32, map[clientKey]uint64, map[string]error) {
		if gotPath != path {
			t.Fatalf("didChange path = %q, want %q", gotPath, path)
		}
		if content != "package main" {
			t.Fatalf("didChange content = %q, want package main", content)
		}
		didChangeErr = gotCtx.Err()
		return nil, nil, nil
	}
	afterWriteAwaitWaiter = func(_ *Manager, gotCtx context.Context, gotPath string, _ chan diagnosticsEvent, _ diagnosticsWaitRequest, _ time.Duration) diagnosticsWaitResult {
		if gotPath != path {
			t.Fatalf("await path = %q, want %q", gotPath, path)
		}
		awaitErr = gotCtx.Err()
		return diagnosticsWaitResult{}
	}

	out := mgr.AfterFileWriteToolResult(ctx, path, "package main", "Successfully wrote 12 bytes", false, WatchedFileChanged, "")
	if out != "Successfully wrote 12 bytes" {
		t.Fatalf("AfterFileWriteToolResult output = %q", out)
	}
	if didChangeErr != context.Canceled {
		t.Fatalf("didChange ctx err = %v, want context.Canceled", didChangeErr)
	}
	if notifyErr != context.Canceled {
		t.Fatalf("watched-file ctx err = %v, want context.Canceled", notifyErr)
	}
	if awaitErr != context.Canceled {
		t.Fatalf("await ctx err = %v, want context.Canceled", awaitErr)
	}
}

func TestAfterFileWriteToolResultNotifiesWatchedFileBeforeDidChange(t *testing.T) {
	mgr, path, _ := newAfterWriteTestManager(t)

	origNotify := afterWriteNotifyWatchedFileChanged
	origDidChange := afterWriteDidChange
	origAwait := afterWriteAwaitWaiter
	t.Cleanup(func() {
		afterWriteNotifyWatchedFileChanged = origNotify
		afterWriteDidChange = origDidChange
		afterWriteAwaitWaiter = origAwait
	})

	var order []string
	afterWriteNotifyWatchedFileChanged = func(_ *Manager, _ context.Context, gotPath string, changeType protocol.FileChangeType) map[string]error {
		if gotPath != path {
			t.Fatalf("watched-file path = %q, want %q", gotPath, path)
		}
		if changeType != protocol.Created {
			t.Fatalf("watched-file change type = %v, want Created", changeType)
		}
		order = append(order, "watched")
		return nil
	}
	afterWriteDidChange = func(_ *Manager, _ context.Context, gotPath string, content string) (map[string]int32, map[clientKey]uint64, map[string]error) {
		if gotPath != path {
			t.Fatalf("didChange path = %q, want %q", gotPath, path)
		}
		if content != "package main" {
			t.Fatalf("didChange content = %q, want package main", content)
		}
		order = append(order, "didChange")
		return nil, nil, nil
	}
	afterWriteAwaitWaiter = func(_ *Manager, _ context.Context, _ string, _ chan diagnosticsEvent, _ diagnosticsWaitRequest, _ time.Duration) diagnosticsWaitResult {
		return diagnosticsWaitResult{notified: true}
	}

	out := mgr.AfterFileWriteToolResult(context.Background(), path, "package main", "Successfully wrote 12 bytes", false, WatchedFileCreated, "")
	if out != "Successfully wrote 12 bytes" {
		t.Fatalf("AfterFileWriteToolResult output = %q", out)
	}
	if got := strings.Join(order, ","); got != "watched,didChange" {
		t.Fatalf("notification order = %q, want watched,didChange", got)
	}
}

func TestAfterFileWriteToolResultSkipsDisabledMatchingServer(t *testing.T) {
	root := resolvedTempDir(t)
	mgr := NewManager(&config.Config{
		LSP: config.LSPConfig{
			"gopls": {
				Command:   "gopls",
				FileTypes: []string{".go"},
				Disabled:  true,
			},
		},
	}, root, nil)
	path := filepath.Join(root, "main.go")

	origStart := afterWriteStart
	origWait := afterWriteWaitForClient
	origDidChange := afterWriteDidChange
	origNotify := afterWriteNotifyWatchedFileChanged
	origAwait := afterWriteAwaitWaiter
	t.Cleanup(func() {
		afterWriteStart = origStart
		afterWriteWaitForClient = origWait
		afterWriteDidChange = origDidChange
		afterWriteNotifyWatchedFileChanged = origNotify
		afterWriteAwaitWaiter = origAwait
	})
	afterWriteStart = func(_ *Manager, _ context.Context, _ string) {
		t.Fatal("disabled gopls should not be started after write")
	}
	afterWriteWaitForClient = func(_ *Manager, _ context.Context, _ string, _ time.Duration) (*Client, bool) {
		t.Fatal("disabled gopls should not be waited on after write")
		return nil, false
	}
	afterWriteDidChange = func(_ *Manager, _ context.Context, _ string, _ string) (map[string]int32, map[clientKey]uint64, map[string]error) {
		t.Fatal("disabled gopls should not receive didChange after write")
		return nil, nil, nil
	}
	afterWriteNotifyWatchedFileChanged = func(_ *Manager, _ context.Context, _ string, _ protocol.FileChangeType) map[string]error {
		t.Fatal("disabled gopls should not receive watched-file notifications after write")
		return nil
	}
	afterWriteAwaitWaiter = func(_ *Manager, _ context.Context, _ string, _ chan diagnosticsEvent, _ diagnosticsWaitRequest, _ time.Duration) diagnosticsWaitResult {
		t.Fatal("disabled gopls diagnostics should not be awaited after write")
		return diagnosticsWaitResult{}
	}

	out := mgr.AfterFileWriteToolResult(context.Background(), path, "package main", "Successfully wrote 12 bytes", false, WatchedFileChanged, "")
	if out != "Successfully wrote 12 bytes" {
		t.Fatalf("AfterFileWriteToolResult output = %q", out)
	}
}

func TestAfterFileWriteToolResultStartsMatchingServerBeforeWaiting(t *testing.T) {
	mgr, path, _ := newAfterWriteTestManager(t)

	origStart := afterWriteStart
	origHasReadyClient := afterWriteHasReadyClient
	origWait := afterWriteWaitForClient
	t.Cleanup(func() {
		afterWriteStart = origStart
		afterWriteHasReadyClient = origHasReadyClient
		afterWriteWaitForClient = origWait
	})

	var startedPath string
	afterWriteStart = func(_ *Manager, _ context.Context, gotPath string) {
		startedPath = gotPath
	}
	afterWriteHasReadyClient = func(_ *Manager, _ string) bool { return false }
	afterWriteWaitForClient = func(_ *Manager, _ context.Context, gotPath string, _ time.Duration) (*Client, bool) {
		if gotPath != path {
			t.Fatalf("wait path = %q, want %q", gotPath, path)
		}
		return nil, false
	}

	out := mgr.AfterFileWriteToolResult(context.Background(), path, "package main", "Successfully wrote 12 bytes", false, WatchedFileChanged, "")
	if startedPath != path {
		t.Fatalf("after-write should start matching server for %q, got %q", path, startedPath)
	}
	if out != "Successfully wrote 12 bytes" {
		t.Fatalf("startup failure output = %q, want untouched base result", out)
	}
}

func newAfterWriteTestManager(t *testing.T) (*Manager, string, *Client) {
	t.Helper()

	root := resolvedTempDir(t)
	mgr := NewManager(&config.Config{
		LSP: config.LSPConfig{
			"gopls": {
				Command:   "gopls",
				FileTypes: []string{".go"},
			},
		},
	}, root, nil)

	path := filepath.Join(root, "main.go")
	client := &Client{
		client:      &fakePowernapClient{},
		cwd:         root,
		cfg:         config.LSPServerConfig{FileTypes: []string{".go"}},
		openFiles:   make(map[string]int32),
		diagnostics: make(map[protocol.DocumentURI][]protocol.Diagnostic),
	}
	mgr.clients[testKey(mgr, "gopls")] = client
	return mgr, path, client
}

func TestAfterFileWriteToolResultDidSaveFollowsServerCapability(t *testing.T) {
	tests := []struct {
		name        string
		saveOptions *protocol.SaveOptions
		wantSaves   int
		wantTextSet bool
	}{
		{name: "save without includeText", saveOptions: &protocol.SaveOptions{}, wantSaves: 1},
		{name: "save with includeText", saveOptions: &protocol.SaveOptions{IncludeText: true}, wantSaves: 1, wantTextSet: true},
		{name: "server did not request save", saveOptions: nil, wantSaves: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mgr, path, client := newAfterWriteTestManager(t)
			fake := &fakePowernapClient{saveOptions: tt.saveOptions}
			client.client = fake

			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			out := mgr.AfterFileWriteToolResult(ctx, path, "package main", "Successfully wrote 12 bytes", false, WatchedFileChanged, "")
			if out != "Successfully wrote 12 bytes" {
				t.Fatalf("AfterFileWriteToolResult output = %q", out)
			}
			if synced := fake.syncedURIs(); len(synced) != 1 || synced[0] != client.pathToURI(path) {
				t.Fatalf("synced URIs = %v, want [%s]", synced, client.pathToURI(path))
			}
			if len(fake.didSaveURIs) != tt.wantSaves {
				t.Fatalf("didSave URIs = %v, want %d", fake.didSaveURIs, tt.wantSaves)
			}
			if tt.wantSaves == 0 {
				return
			}
			if fake.didSaveURIs[0] != client.pathToURI(path) {
				t.Fatalf("didSave URI = %q, want %q", fake.didSaveURIs[0], client.pathToURI(path))
			}
			text := fake.didSaveTexts[0]
			if tt.wantTextSet {
				if text == nil || *text != "package main" {
					t.Fatalf("didSave text = %v, want package main", text)
				}
			} else if text != nil {
				t.Fatalf("didSave text = %q, want no text", *text)
			}
			// The file is not open yet, so the sync is didOpen + didSave; the save
			// notification must follow the content sync exactly once.
			if got := strings.Join(fake.notifyOrder, ","); got != "watched,didOpen,didSave" {
				t.Fatalf("notification order = %q, want watched,didOpen,didSave", got)
			}
		})
	}
}

// TestAfterFileWriteTimeoutOmitsCachedDiagnostics keeps diagnostics from a
// previous write from being presented as the result of this timed-out write.
func TestAfterFileWriteTimeoutOmitsCachedDiagnostics(t *testing.T) {
	mgr, path, client := newAfterWriteTestManager(t)
	uri := protocol.DocumentURI(client.pathToURI(path))
	client.diagnostics[uri] = []protocol.Diagnostic{
		{
			Severity: protocol.SeverityError,
			Range:    protocol.Range{Start: protocol.Position{Line: 2}},
			Message:  "cached type error",
		},
	}

	origAwait := afterWriteAwaitWaiter
	t.Cleanup(func() { afterWriteAwaitWaiter = origAwait })
	afterWriteAwaitWaiter = func(*Manager, context.Context, string, chan diagnosticsEvent, diagnosticsWaitRequest, time.Duration) diagnosticsWaitResult {
		return diagnosticsWaitResult{}
	}

	out := mgr.AfterFileWriteToolResult(context.Background(), path, "package main", "Successfully wrote 12 bytes", false, WatchedFileChanged, "")
	if strings.Contains(out, "cached type error") {
		t.Fatalf("timeout output should omit cached diagnostics: %q", out)
	}
	if out != "Successfully wrote 12 bytes" {
		t.Fatalf("timeout output = %q, want untouched base result", out)
	}
}

// TestTimeoutFileWriteDetailMentionsFollowup pins the batch Detail wording: a
// timed-out file is followed by whatever the late watch catches, and the
// model is told so.
func TestTimeoutFileWriteDetailMentionsFollowup(t *testing.T) {
	got := timeoutFileWrite("out", 3*time.Second)
	if !strings.Contains(got.Detail, "eligible versioned diagnostics may follow with the next request") {
		t.Fatalf("timeout Detail = %q, want the follow-up wording", got.Detail)
	}
}
