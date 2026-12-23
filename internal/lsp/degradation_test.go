package lsp

import (
	"context"
	"testing"
	"time"

	"github.com/keakon/x/powernap/pkg/lsp/protocol"
)

func TestAfterFileWriteToolResultStaysQuietWhileServerStarts(t *testing.T) {
	mgr, path, _ := newAfterWriteTestManager(t)
	key := testKey(mgr, "gopls")
	mgr.clientsMu.Lock()
	delete(mgr.clients, key)
	mgr.starting[key] = true
	mgr.clientsMu.Unlock()

	origStart := afterWriteStart
	origWait := afterWriteWaitForClient
	t.Cleanup(func() {
		afterWriteStart = origStart
		afterWriteWaitForClient = origWait
	})
	afterWriteStart = func(*Manager, context.Context, string) {}
	afterWriteWaitForClient = func(*Manager, context.Context, string, time.Duration) (*Client, bool) {
		return nil, false
	}

	for range 2 {
		out := mgr.AfterFileWriteToolResult(context.Background(), path, "package main", "Successfully wrote 12 bytes", false, WatchedFileChanged, "")
		if out != "Successfully wrote 12 bytes" {
			t.Fatalf("starting output = %q, want untouched base result", out)
		}
	}

	// The launch then fails: the result still stays quiet.
	mgr.clientsMu.Lock()
	delete(mgr.starting, key)
	mgr.clientsMu.Unlock()
	mgr.startFailMu.Lock()
	mgr.startFail[key] = "exec: gopls not found"
	mgr.startFailMu.Unlock()
	out := mgr.AfterFileWriteToolResult(context.Background(), path, "package main", "Successfully wrote 12 bytes", false, WatchedFileChanged, "")
	if out != "Successfully wrote 12 bytes" {
		t.Fatalf("start failure output = %q, want untouched base result", out)
	}
}

func TestAfterFileWriteToolResultPrunesExitedServerQuietly(t *testing.T) {
	mgr, path, client := newAfterWriteTestManager(t)
	client.name = "gopls"
	fake := &stoppedPowernapClient{}
	client.client = fake

	origStart := afterWriteStart
	origWait := afterWriteWaitForClient
	t.Cleanup(func() {
		afterWriteStart = origStart
		afterWriteWaitForClient = origWait
	})
	var started int
	afterWriteStart = func(*Manager, context.Context, string) { started++ }
	afterWriteWaitForClient = func(*Manager, context.Context, string, time.Duration) (*Client, bool) {
		return nil, false
	}

	out := mgr.AfterFileWriteToolResult(context.Background(), path, "package main", "Successfully wrote 12 bytes", false, WatchedFileChanged, "")
	if out != "Successfully wrote 12 bytes" {
		t.Fatalf("exited output = %q, want untouched base result", out)
	}
	mgr.clientsMu.RLock()
	_, stillRegistered := mgr.clients[testKey(mgr, "gopls")]
	mgr.clientsMu.RUnlock()
	if stillRegistered {
		t.Fatal("the dead client must be removed so Start can relaunch the server")
	}
	if started != 1 {
		t.Fatalf("Start calls = %d, want 1 after pruning the dead client", started)
	}
	if fake.kills == 0 && fake.exits == 0 {
		t.Fatal("the dead client must be closed")
	}
}

type stoppedPowernapClient struct{ fakePowernapClient }

func (*stoppedPowernapClient) IsRunning() bool { return false }

func TestAfterFileWriteToolResultStartFailureStaysQuiet(t *testing.T) {
	mgr, path, _ := newAfterWriteTestManager(t)
	mgr.clientsMu.Lock()
	delete(mgr.clients, testKey(mgr, "gopls"))
	mgr.clientsMu.Unlock()

	origStart := afterWriteStart
	origWait := afterWriteWaitForClient
	t.Cleanup(func() {
		afterWriteStart = origStart
		afterWriteWaitForClient = origWait
	})
	afterWriteStart = func(*Manager, context.Context, string) {}
	afterWriteWaitForClient = func(*Manager, context.Context, string, time.Duration) (*Client, bool) {
		return nil, false
	}

	for range 2 {
		out := mgr.AfterFileWriteToolResult(context.Background(), path, "package main", "Successfully wrote 12 bytes", false, WatchedFileChanged, "")
		if out != "Successfully wrote 12 bytes" {
			t.Fatalf("start-failure output = %q, want untouched base result", out)
		}
	}
}

func TestAfterFileWriteToolResultTimeoutStaysQuiet(t *testing.T) {
	mgr, path, client := newAfterWriteTestManager(t)
	client.name = "gopls"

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
	afterWriteStart = func(*Manager, context.Context, string) {}
	afterWriteWaitForClient = func(*Manager, context.Context, string, time.Duration) (*Client, bool) {
		return client, true
	}
	afterWriteDidChange = func(*Manager, context.Context, string, string) (map[string]int32, map[clientKey]uint64, map[string]error) {
		return nil, nil, nil
	}
	afterWriteNotifyWatchedFileChanged = func(*Manager, context.Context, string, protocol.FileChangeType) map[string]error {
		return nil
	}
	afterWriteAwaitWaiter = func(*Manager, context.Context, string, chan diagnosticsEvent, diagnosticsWaitRequest, time.Duration) diagnosticsWaitResult {
		return diagnosticsWaitResult{}
	}

	for range 2 {
		out := mgr.AfterFileWriteToolResult(context.Background(), path, "package main", "Successfully wrote 12 bytes", false, WatchedFileChanged, "")
		if out != "Successfully wrote 12 bytes" {
			t.Fatalf("timeout output = %q, want untouched base result", out)
		}
	}
}

func TestAfterFileWriteToolResultCanceledContextKeepsBaseOutput(t *testing.T) {
	mgr, path, client := newAfterWriteTestManager(t)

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
	afterWriteStart = func(*Manager, context.Context, string) {}
	afterWriteDidChange = func(*Manager, context.Context, string, string) (map[string]int32, map[clientKey]uint64, map[string]error) {
		return nil, nil, nil
	}
	afterWriteNotifyWatchedFileChanged = func(*Manager, context.Context, string, protocol.FileChangeType) map[string]error {
		return nil
	}
	afterWriteAwaitWaiter = func(*Manager, context.Context, string, chan diagnosticsEvent, diagnosticsWaitRequest, time.Duration) diagnosticsWaitResult {
		return diagnosticsWaitResult{}
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	afterWriteWaitForClient = func(*Manager, context.Context, string, time.Duration) (*Client, bool) {
		return nil, false
	}
	if out := mgr.AfterFileWriteToolResult(ctx, path, "package main", "Successfully wrote 12 bytes", false, WatchedFileChanged, ""); out != "Successfully wrote 12 bytes" {
		t.Fatalf("cancelled start failure output = %q, want the untouched base result", out)
	}

	afterWriteWaitForClient = func(*Manager, context.Context, string, time.Duration) (*Client, bool) {
		return client, true
	}
	if out := mgr.AfterFileWriteToolResult(ctx, path, "package main", "Successfully wrote 12 bytes", false, WatchedFileChanged, ""); out != "Successfully wrote 12 bytes" {
		t.Fatalf("cancelled timeout output = %q, want the untouched base result", out)
	}
}
