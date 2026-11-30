package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/mcp"
)

type recordingObserver struct {
	calls int32
}

func (r *recordingObserver) OnAgentActivity(_ string, _ agent.ActivityType) {
	atomic.AddInt32(&r.calls, 1)
}

func TestCombineActivityObserversFanout(t *testing.T) {
	left := &recordingObserver{}
	right := &recordingObserver{}
	obs := combineActivityObservers(left, nil, right)
	if obs == nil {
		t.Fatal("combineActivityObservers() = nil, want observer")
	}
	obs.OnAgentActivity("main", agent.ActivityIdle)
	if got := atomic.LoadInt32(&left.calls); got != 1 {
		t.Fatalf("left calls = %d, want 1", got)
	}
	if got := atomic.LoadInt32(&right.calls); got != 1 {
		t.Fatalf("right calls = %d, want 1", got)
	}
}

func TestRuntimeResourceControllerEnsureReadyAfterIdleUnload(t *testing.T) {
	var restored atomic.Int32
	ctrl := newRuntimeResourceController(context.Background(), nil, nil, func(context.Context) error {
		restored.Add(1)
		return nil
	}, nil)
	defer ctrl.Stop()

	ctrl.OnAgentActivity("main", agent.ActivityIdle)
	ctrl.runIdleUnload(ctrl.idleGen)

	if err := ctrl.EnsureReady(context.Background()); err != nil {
		t.Fatalf("EnsureReady() error = %v", err)
	}
	if got := restored.Load(); got != 0 {
		t.Fatalf("restore calls = %d, want 0 without MCP loaded", got)
	}

	ctrl.mu.Lock()
	ctrl.idleUnloaded = true
	ctrl.mcpWasLoaded = true
	ctrl.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := ctrl.EnsureReady(ctx); err != nil {
		t.Fatalf("EnsureReady() with loaded MCP error = %v", err)
	}
	if got := restored.Load(); got != 1 {
		t.Fatalf("restore calls = %d, want 1", got)
	}
	if _, mcpIdle := ctrl.IdleStatus(); mcpIdle {
		t.Fatal("MCP idle state should be cleared after restore")
	}
	if loaded := ctrl.MCPLoadedNames(); loaded != nil {
		t.Fatalf("MCPLoadedNames() after restore = %#v, want nil", loaded)
	}
	if err := ctrl.EnsureReady(ctx); err != nil {
		t.Fatalf("second EnsureReady() error = %v", err)
	}
	if got := restored.Load(); got != 1 {
		t.Fatalf("restore calls after second EnsureReady = %d, want 1", got)
	}
}

func TestRuntimeResourceControllerEnsureReadyWaitsForInFlightUnload(t *testing.T) {
	var restored atomic.Int32
	ctrl := newRuntimeResourceController(context.Background(), nil, nil, func(context.Context) error {
		restored.Add(1)
		return nil
	}, nil)
	defer ctrl.Stop()

	done := make(chan struct{})
	ctrl.mu.Lock()
	ctrl.idleUnloading = true
	ctrl.idleUnloadDone = done
	ctrl.mu.Unlock()

	ready := make(chan error, 1)
	go func() {
		ready <- ctrl.EnsureReady(context.Background())
	}()

	// Observe that EnsureReady has started (it bumps idleGen via
	// cancelIdleUnload before waiting on done) instead of guessing a fixed
	// window in which the goroutine may not be scheduled yet.
	deadline := time.Now().Add(2 * time.Second)
	for {
		ctrl.mu.Lock()
		gen := ctrl.idleGen
		ctrl.mu.Unlock()
		if gen != 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for EnsureReady to start waiting for unload")
		}
		time.Sleep(time.Millisecond)
	}
	if got := restored.Load(); got != 0 {
		t.Fatalf("restore calls before unload completion = %d, want 0", got)
	}

	ctrl.mu.Lock()
	ctrl.idleUnloading = false
	ctrl.idleUnloadDone = nil
	ctrl.idleUnloaded = true
	ctrl.mcpWasLoaded = true
	close(done)
	ctrl.mu.Unlock()

	select {
	case err := <-ready:
		if err != nil {
			t.Fatalf("EnsureReady() error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("EnsureReady() did not return after unload completion")
	}
	if got := restored.Load(); got != 1 {
		t.Fatalf("restore calls = %d, want 1", got)
	}
}

func TestRuntimeResourceControllerEnsureReadyLeavesLSPLazy(t *testing.T) {
	var restored atomic.Int32
	ctrl := newRuntimeResourceController(context.Background(), nil, nil, func(context.Context) error {
		restored.Add(1)
		return nil
	}, nil)
	defer ctrl.Stop()

	ctrl.mu.Lock()
	ctrl.idleUnloaded = true
	ctrl.lspUnloaded = true
	ctrl.lspLoaded = map[string]struct{}{"gopls": {}}
	ctrl.mu.Unlock()

	if err := ctrl.EnsureReady(context.Background()); err != nil {
		t.Fatalf("EnsureReady() error = %v", err)
	}
	if got := restored.Load(); got != 0 {
		t.Fatalf("restore calls = %d, want 0 for LSP-only idle unload", got)
	}
	if lspIdle, _ := ctrl.IdleStatus(); lspIdle {
		t.Fatal("LSP idle state should be cleared so future LSP use lazy-loads normally")
	}
	if ctrl.WasLSPLoaded("gopls") {
		t.Fatal("WasLSPLoaded(gopls) after ready = true, want false")
	}
}

func TestRuntimeResourceControllerIgnoresSubagentActivity(t *testing.T) {
	ctrl := newRuntimeResourceController(context.Background(), nil, nil, nil, nil)
	defer ctrl.Stop()

	ctrl.OnAgentActivity("agent-1", agent.ActivityIdle)
	ctrl.mu.Lock()
	defer ctrl.mu.Unlock()
	if ctrl.idleTimer != nil {
		t.Fatal("subagent idle activity should not schedule runtime idle unload")
	}
}

func TestRuntimeMCPReconnectConfigsKeepsAutoAndLoadedManualServers(t *testing.T) {
	configs := []mcp.ServerConfig{
		{Name: "auto"},
		{Name: "manual-on", Manual: true},
		{Name: "manual-off", Manual: true},
	}
	filtered := runtimeMCPReconnectConfigs(testMCPTargets(configs), map[string]struct{}{"manual-on": {}})
	if len(filtered) != 2 {
		t.Fatalf("runtimeMCPReconnectConfigs len = %d, want 2", len(filtered))
	}
	if filtered[0].Config.Name != "auto" || filtered[1].Config.Name != "manual-on" {
		t.Fatalf("runtimeMCPReconnectConfigs = %#v, want auto + loaded manual", filtered)
	}
}

func TestLoadMCPStateNilManager(t *testing.T) {
	result, err := loadMCPState(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("loadMCPState nil manager error = %v", err)
	}
	if len(result.Tools) != 0 || result.PromptBlock != "" {
		t.Fatalf("loadMCPState nil manager = %#v, want empty result", result)
	}
}

func TestRestoreRuntimeMCPRequiresCompleteRuntime(t *testing.T) {
	mgr, err := mcp.NewManagerWithClientInfo(context.Background(), testMCPTargets(nil), mcp.ClientInfo{Name: "chord-test", Version: "test"}, nil)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	tests := []struct {
		name string
		ac   *AppContext
	}{
		{name: "nil app context"},
		{name: "empty app context", ac: &AppContext{}},
		{name: "missing configs", ac: &AppContext{MCPMgr: mgr}},
		{name: "missing agent", ac: &AppContext{MCPMgr: mgr, MCPTargets: testMCPTargets([]mcp.ServerConfig{{Name: "sample"}})}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if restore := restoreRuntimeMCP(tt.ac, nil); restore != nil {
				t.Fatal("restoreRuntimeMCP() returned a restore function, want nil")
			}
		})
	}
}

func TestRuntimeResourceControllerNotifiesEnvOnUnloadAndReady(t *testing.T) {
	var updates atomic.Int32
	ctrl := newRuntimeResourceController(context.Background(), nil, nil, nil, func() {
		updates.Add(1)
	})
	defer ctrl.Stop()

	ctrl.OnAgentActivity("main", agent.ActivityIdle)
	ctrl.runIdleUnload(ctrl.idleGen)
	if got := updates.Load(); got != 1 {
		t.Fatalf("env updates after unload = %d, want 1", got)
	}
	if err := ctrl.EnsureReady(context.Background()); err != nil {
		t.Fatalf("EnsureReady() error = %v", err)
	}
	if got := updates.Load(); got != 2 {
		t.Fatalf("env updates after ready = %d, want 2", got)
	}
}

// TestRuntimeResourceControllerIdleUnloadKeepsMCPUsable guards the idle unload
// from closing the process-wide MCP manager: a closed manager answers every
// later reconnect with context.Canceled, which is how a session ended up with a
// permanently broken MCP integration and no way to re-enable it.
func TestRuntimeResourceControllerIdleUnloadKeepsMCPUsable(t *testing.T) {
	cfg := mcp.ServerConfig{Name: "sample"}
	mgr := mcp.NewPendingManagerWithClientInfo(testMCPTargets([]mcp.ServerConfig{cfg}), mcp.ClientInfo{Name: "chord-test", Version: "test"}, nil)
	mcp.NewCatalog(mgr).SetDesiredEnabled(cfg.Name, true)
	ctrl := newRuntimeResourceController(context.Background(), nil, mgr, nil, nil)
	defer ctrl.Stop()

	ctrl.OnAgentActivity("main", agent.ActivityIdle)
	ctrl.runIdleUnload(ctrl.idleGen)

	err := mgr.ConnectOne(context.Background(), testMCPTargets([]mcp.ServerConfig{cfg})[0])
	if errors.Is(err, context.Canceled) {
		t.Fatalf("idle unload closed the MCP manager: %v", err)
	}
	if err == nil {
		t.Fatal("connecting a target without a transport should fail")
	}
}

func TestIdleMCPStdioHelper(t *testing.T) {
	if os.Getenv("CHORD_TEST_IDLE_MCP") == "" {
		return
	}
	in, out := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	for {
		var req mcp.JSONRPCRequest
		if err := in.Decode(&req); err != nil {
			return
		}
		var result json.RawMessage
		switch req.Method {
		case "initialize":
			result = json.RawMessage(`{"protocolVersion":"2025-06-18"}`)
		case "tools/list":
			result = json.RawMessage(`{"tools":[{"name":"sample","inputSchema":{"type":"object"}}]}`)
		default:
			continue
		}
		if err := out.Encode(struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      int             `json:"id"`
			Result  json.RawMessage `json:"result"`
		}{JSONRPC: "2.0", ID: req.ID, Result: result}); err != nil {
			return
		}
	}
}

func TestRuntimeResourceControllerRestoresDormantMCPAcrossIdleCycles(t *testing.T) {
	targets := testMCPTargets([]mcp.ServerConfig{{Name: "sample", Manual: true, Command: os.Args[0], Args: []string{"-test.run=^TestIdleMCPStdioHelper$"}, Env: []string{"CHORD_TEST_IDLE_MCP=1"}, Startup: config.MCPStartupDeferred}})
	mgr := mcp.NewPendingManagerWithClientInfo(targets, mcp.ClientInfo{Name: "chord-test", Version: "test"}, nil)
	defer mgr.Close()
	mcp.NewCatalog(mgr).SetDesiredEnabled("sample", true)
	if err := mgr.ConnectOne(t.Context(), targets[0]); err != nil {
		t.Fatalf("initial connection: %v", err)
	}
	var ctrl *runtimeResourceController
	ctrl = newRuntimeResourceController(t.Context(), nil, mgr, func(ctx context.Context) error {
		mgr.ConnectAllDeferred(ctx, runtimeMCPReconnectConfigs(targets, ctrl.MCPLoadedNames()))
		return nil
	}, nil)
	defer ctrl.Stop()

	for cycle := range 2 {
		ctrl.OnAgentActivity("main", agent.ActivityIdle)
		ctrl.runIdleUnload(ctrl.idleGen)
		if err := ctrl.EnsureReady(t.Context()); err != nil {
			t.Fatalf("cycle %d restore: %v", cycle+1, err)
		}
		tools, snapshot := mgr.ToolSnapshot()
		if len(tools) != 1 || snapshot.Servers[0].Catalog != mcp.CatalogCached {
			t.Fatalf("cycle %d: tools=%d catalog=%s", cycle+1, len(tools), snapshot.Servers[0].Catalog)
		}
	}
}
