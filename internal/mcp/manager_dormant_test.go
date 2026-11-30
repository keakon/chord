package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

// spawnCounter counts client factory invocations and can block each spawn so a
// test controls when the connection attempt finishes.
type spawnCounter struct {
	mu    sync.Mutex
	spawn int
	block chan struct{}
}

func (s *spawnCounter) install(m *Manager, defs ...MCPToolDef) {
	if len(defs) == 0 {
		defs = []MCPToolDef{{Name: "sample", InputSchema: map[string]any{"type": "object"}}}
	}
	m.newClientFactory = func(ctx context.Context, cfg ServerConfig) (*Client, error) {
		s.mu.Lock()
		s.spawn++
		s.mu.Unlock()
		transport := newFakeTransport()
		transport.onMethod("initialize", initializeResult{ProtocolVersion: protocolVersion})
		transport.onMethod("tools/list", toolsListResult{Tools: defs})
		transport.onMethod("tools/call", toolCallResult{Content: []toolCallContent{{Type: "text", Text: new("ok")}}})
		if s.block != nil {
			<-s.block
		}
		client := NewClientWithInfo(cfg.Name, transport, testClientInfo)
		return client, client.Initialize(ctx)
	}
}

func (s *spawnCounter) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.spawn
}

// waitSpawnCount polls until the factory has spawned count times.
func (s *spawnCounter) waitSpawnCount(t *testing.T, count int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if s.count() >= count {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("spawn count = %d, want >= %d", s.count(), count)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// dormantState connects a deferred stdio server once, unloads it, and restores
// it dormant through the deferred entry point.
func dormantState(t *testing.T, cfg ServerConfig) (*Manager, *Catalog, Target, *spawnCounter) {
	t.Helper()
	m := NewPendingManagerWithClientInfo(testTargets([]ServerConfig{cfg}), testClientInfo, nil)
	spawns := &spawnCounter{}
	spawns.install(m)
	t.Cleanup(m.Close)
	if cfg.Manual {
		NewCatalog(m).SetDesiredEnabled(cfg.Name, true)
	}
	target := testTarget(cfg)
	if err := m.ConnectOne(t.Context(), target); err != nil {
		t.Fatalf("initial connect: %v", err)
	}
	if cfg.Manual {
		// Manual entries go dormant only through the deferred restore entry
		// point; ConnectOne on a desired-enabled server stays eager.
		_ = cfg
	}
	m.Unload()
	m.ConnectAllDeferred(t.Context(), testTargets([]ServerConfig{cfg}))
	if spawns.count() != 1 {
		t.Fatalf("restore spawned %d times, want dormant resume without spawn", spawns.count())
	}
	if m.Client(cfg.Name) != nil {
		t.Fatal("dormant restore created a client")
	}
	catalog := NewCatalog(m)
	return m, catalog, target, spawns
}

func deferredStdioConfig() ServerConfig {
	return ServerConfig{Name: "sample", Command: "sample-server", Startup: config.MCPStartupDeferred}
}

func requireDormantView(t *testing.T, m *Manager) {
	t.Helper()
	view := m.Snapshot().Servers[0]
	if view.Catalog != CatalogCached || view.Connection != ConnectionIdle {
		t.Fatalf("dormant snapshot: catalog=%s connection=%s", view.Catalog, view.Connection)
	}
}

func TestRestoreDormantPublishesCachedSurface(t *testing.T) {
	m, catalog, _, spawns := dormantState(t, deferredStdioConfig())
	requireDormantView(t, m)

	wrapped, err := catalog.DiscoverAllTools(t.Context())
	if err != nil || len(wrapped) != 1 {
		t.Fatalf("tools = %v, error = %v", wrapped, err)
	}
	tool, ok := wrapped[0].(*MCPTool)
	if !ok || !tool.IsAvailable() || tool.DiscoveryStatus() != message.ToolDiscoveryLoaded {
		t.Fatalf("dormant tool availability: %#v status=%v", wrapped[0], tool.DiscoveryStatus())
	}
	if spawns.count() != 1 {
		t.Fatalf("surface discovery spawned: %d", spawns.count())
	}
}

func TestRestoreWithoutCacheConnectsEagerly(t *testing.T) {
	cfg := deferredStdioConfig()
	m := NewPendingManagerWithClientInfo(testTargets([]ServerConfig{cfg}), testClientInfo, nil)
	spawns := &spawnCounter{}
	spawns.install(m)
	defer m.Close()

	m.ConnectAllDeferred(t.Context(), testTargets([]ServerConfig{cfg}))
	if spawns.count() != 1 {
		t.Fatalf("cold restore spawns = %d, want 1", spawns.count())
	}
	if m.Client(cfg.Name) == nil {
		t.Fatal("cold restore did not connect")
	}
	if view := m.Snapshot().Servers[0]; view.Catalog != CatalogReady {
		t.Fatalf("cold restore catalog = %s, want ready", view.Catalog)
	}
}

func TestRestoreURLServerWithDeferredStartupIsEager(t *testing.T) {
	if EffectiveStartup(ServerConfig{Name: "s", Command: "c", Startup: config.MCPStartupDeferred}) != config.MCPStartupDeferred {
		t.Fatal("stdio deferred startup not effective")
	}
	if EffectiveStartup(ServerConfig{Name: "s", URL: "https://example.invalid/mcp", Startup: config.MCPStartupDeferred}) != config.MCPStartupEager {
		t.Fatal("url server must stay eager")
	}
	if EffectiveStartup(ServerConfig{Name: "s", Command: "c"}) != config.MCPStartupEager {
		t.Fatal("missing startup must stay eager")
	}

	cfg := ServerConfig{Name: "sample", URL: "https://example.invalid/mcp", Startup: config.MCPStartupDeferred}
	m := NewPendingManagerWithClientInfo(testTargets([]ServerConfig{cfg}), testClientInfo, nil)
	spawns := &spawnCounter{}
	spawns.install(m)
	defer m.Close()
	if err := m.ConnectOne(t.Context(), testTarget(cfg)); err != nil {
		t.Fatal(err)
	}
	m.Unload()
	m.ConnectAllDeferred(t.Context(), testTargets([]ServerConfig{cfg}))
	if spawns.count() != 2 {
		t.Fatalf("url restore spawns = %d, want an eager reconnect", spawns.count())
	}
	if m.Client(cfg.Name) == nil {
		t.Fatal("url restore did not reconnect")
	}
}

func TestDormantWakeConnectsOnFirstCall(t *testing.T) {
	m, catalog, _, spawns := dormantState(t, deferredStdioConfig())
	wrapped, err := catalog.DiscoverAllTools(t.Context())
	if err != nil || len(wrapped) != 1 {
		t.Fatal(err)
	}

	result, err := wrapped[0].Execute(t.Context(), json.RawMessage(`{}`))
	if err != nil || result != "ok" {
		t.Fatalf("first call after wake: result=%q error=%v", result, err)
	}
	if spawns.count() != 2 {
		t.Fatalf("wake spawns = %d, want exactly one new spawn", spawns.count())
	}
	if view := m.Snapshot().Servers[0]; view.Catalog != CatalogReady {
		t.Fatalf("post-wake catalog = %s, want ready", view.Catalog)
	}
	if m.Client("sample") == nil {
		t.Fatal("wake did not install a client")
	}
}

func TestDormantWakeSingleFlight(t *testing.T) {
	_, catalog, _, spawns := dormantState(t, deferredStdioConfig())
	wrapped, err := catalog.DiscoverAllTools(t.Context())
	if err != nil || len(wrapped) != 1 {
		t.Fatal(err)
	}
	spawns.block = make(chan struct{})

	const callers = 5
	results := make(chan error, callers)
	for range callers {
		go func() {
			_, err := wrapped[0].Execute(t.Context(), json.RawMessage(`{}`))
			results <- err
		}()
	}
	spawns.waitSpawnCount(t, 2)
	close(spawns.block)

	for range callers {
		select {
		case err := <-results:
			if err != nil {
				t.Fatalf("concurrent first call failed: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent first call did not return")
		}
	}
	if spawns.count() != 2 {
		t.Fatalf("spawns = %d, want one shared wake spawn", spawns.count())
	}
}

type observedDoneContext struct {
	context.Context
	once         sync.Once
	doneObserved chan struct{}
}

func (ctx *observedDoneContext) Done() <-chan struct{} {
	ctx.once.Do(func() {
		close(ctx.doneObserved)
	})
	return ctx.Context.Done()
}

func TestDormantWakeCallerCancellationDoesNotCancelSharedConnect(t *testing.T) {
	_, catalog, _, spawns := dormantState(t, deferredStdioConfig())
	wrapped, err := catalog.DiscoverAllTools(t.Context())
	if err != nil || len(wrapped) != 1 {
		t.Fatal(err)
	}
	spawns.block = make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(spawns.block) }) }
	defer release()

	leaderCtx, cancelLeader := context.WithCancel(t.Context())
	defer cancelLeader()
	leaderResult := make(chan error, 1)
	go func() {
		_, err := wrapped[0].Execute(leaderCtx, json.RawMessage(`{}`))
		leaderResult <- err
	}()
	spawns.waitSpawnCount(t, 2)

	waiterCtx := &observedDoneContext{Context: t.Context(), doneObserved: make(chan struct{})}
	waiterResult := make(chan error, 1)
	go func() {
		_, err := wrapped[0].Execute(waiterCtx, json.RawMessage(`{}`))
		waiterResult <- err
	}()
	select {
	case <-waiterCtx.doneObserved:
	case <-time.After(5 * time.Second):
		t.Fatal("second caller did not wait for the shared wake")
	}

	cancelLeader()
	select {
	case err := <-leaderResult:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled caller error = %v, want context.Canceled", err)
		}
		requireCallOutcome(t, err, callNotSent)
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled caller did not return")
	}

	release()
	select {
	case err := <-waiterResult:
		if err != nil {
			t.Fatalf("independent waiting caller failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("independent waiting caller did not finish")
	}
	if spawns.count() != 2 {
		t.Fatalf("spawns = %d, want one shared wake spawn", spawns.count())
	}
}

func TestDormantWakeUnloadRetainsRestoreIntent(t *testing.T) {
	m, catalog, _, spawns := dormantState(t, deferredStdioConfig())
	wrapped, err := catalog.DiscoverAllTools(t.Context())
	if err != nil || len(wrapped) != 1 {
		t.Fatal(err)
	}
	m.Unload()
	m.ConnectAllDeferred(t.Context(), testTargets([]ServerConfig{deferredStdioConfig()}))
	requireDormantView(t, m)
	spawns.block = make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(spawns.block) }) }
	defer release()

	wakeResult := make(chan error, 1)
	go func() {
		_, err := wrapped[0].Execute(t.Context(), json.RawMessage(`{}`))
		wakeResult <- err
	}()
	spawns.waitSpawnCount(t, 2)
	restore := m.Unload()
	if _, ok := restore["sample"]; !ok {
		release()
		t.Fatalf("restore intent = %v, want sample while wake is pending", restore)
	}
	m.ConnectAllDeferred(t.Context(), testTargets([]ServerConfig{deferredStdioConfig()}))
	requireDormantView(t, m)
	release()
	select {
	case err := <-wakeResult:
		if err == nil {
			t.Fatal("wake completed successfully after its connection generation was unloaded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("wake did not stop after unload")
	}
	if spawns.count() != 2 {
		t.Fatalf("restoring pending wake spawned again: %d", spawns.count())
	}
}

func TestDormantWakeFailureIsNotSent(t *testing.T) {
	m, catalog, _, spawns := dormantState(t, deferredStdioConfig())
	wrapped, err := catalog.DiscoverAllTools(t.Context())
	if err != nil || len(wrapped) != 1 {
		t.Fatal(err)
	}

	failures := 0
	m.newClientFactory = func(context.Context, ServerConfig) (*Client, error) {
		failures++
		return nil, errors.New("spawn failed")
	}
	_, callErr := wrapped[0].Execute(t.Context(), json.RawMessage(`{}`))
	if callErr == nil {
		t.Fatal("wake failure lost")
	}
	outcome, ok := tools.ExternalCallOutcomeOf(callErr)
	if !ok || outcome != tools.ExternalCallNotSent {
		t.Fatalf("outcome = %q, %v; err = %v", outcome, ok, callErr)
	}
	if failures != 1 {
		t.Fatalf("wake attempts = %d, want a single attempt without replay", failures)
	}
	if view := m.Snapshot().Servers[0]; view.Connection == ConnectionConnected {
		t.Fatal("failed wake published a connection")
	}
	if spawns.count() != 1 {
		t.Fatalf("spawns = %d, want the original count", spawns.count())
	}
}

func TestDormantCacheTTLExpiryFallsBackToEager(t *testing.T) {
	cfg := deferredStdioConfig()
	m := NewPendingManagerWithClientInfo(testTargets([]ServerConfig{cfg}), testClientInfo, nil)
	spawns := &spawnCounter{}
	spawns.install(m)
	defer m.Close()
	if err := m.ConnectOne(t.Context(), testTarget(cfg)); err != nil {
		t.Fatal(err)
	}
	m.Unload()

	m.mu.Lock()
	m.entries[cfg.Name].cachedAt = time.Now().Add(-2 * catalogCacheTTL)
	m.mu.Unlock()

	m.ConnectAllDeferred(t.Context(), testTargets([]ServerConfig{cfg}))
	if spawns.count() != 2 {
		t.Fatalf("expired cache spawns = %d, want an eager reconnect", spawns.count())
	}
	if m.Client(cfg.Name) == nil {
		t.Fatal("expired cache did not reconnect")
	}
}

func TestDormantCacheInvalidatedByConfigChange(t *testing.T) {
	base := deferredStdioConfig()
	mutations := map[string]func(*ServerConfig){
		"command":       func(c *ServerConfig) { c.Command = "other-server" },
		"args":          func(c *ServerConfig) { c.Args = []string{"--flag"} },
		"env":           func(c *ServerConfig) { c.Env = []string{"SAMPLE=1"} },
		"allowed_tools": func(c *ServerConfig) { c.AllowedTools = []string{"sample"} },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			m := NewPendingManagerWithClientInfo(testTargets([]ServerConfig{base}), testClientInfo, nil)
			spawns := &spawnCounter{}
			spawns.install(m)
			defer m.Close()
			if err := m.ConnectOne(t.Context(), testTarget(base)); err != nil {
				t.Fatal(err)
			}
			m.Unload()

			changed := base
			mutate(&changed)
			m.ConnectAllDeferred(t.Context(), testTargets([]ServerConfig{changed}))
			if spawns.count() != 2 {
				t.Fatalf("changed config spawns = %d, want an eager reconnect", spawns.count())
			}
			if m.Client(base.Name) == nil {
				t.Fatal("changed config did not reconnect")
			}
		})
	}
}

func TestDormantWakeRefreshesChangedCatalog(t *testing.T) {
	cfg := deferredStdioConfig()
	m := NewPendingManagerWithClientInfo(testTargets([]ServerConfig{cfg}), testClientInfo, nil)
	spawns := &spawnCounter{}
	spawns.install(m)
	defer m.Close()
	if err := m.ConnectOne(t.Context(), testTarget(cfg)); err != nil {
		t.Fatal(err)
	}
	m.Unload()
	m.ConnectAllDeferred(t.Context(), testTargets([]ServerConfig{cfg}))
	catalog := NewCatalog(m)
	stale, err := catalog.DiscoverAllTools(t.Context())
	if err != nil || len(stale) != 1 {
		t.Fatal(err)
	}

	// The server's real catalog changed while the entry was dormant.
	spawns.install(m, MCPToolDef{Name: "renamed", InputSchema: map[string]any{"type": "object"}})
	if _, err := stale[0].Execute(t.Context(), json.RawMessage(`{}`)); err == nil {
		t.Fatal("stale schema executed across a changed catalog")
	}
	if spawns.count() != 2 {
		t.Fatalf("wake spawns = %d, want the stale handle to wake the server", spawns.count())
	}
	fresh, err := catalog.DiscoverAllTools(t.Context())
	if err != nil || len(fresh) != 1 || fresh[0].Name() != RegisteredMCPToolName(cfg.Name, "renamed") {
		t.Fatalf("surface not refreshed after wake: %v, error = %v", fresh, err)
	}
	if view := m.Snapshot().Servers[0]; view.Catalog != CatalogReady {
		t.Fatalf("post-wake catalog = %s, want ready", view.Catalog)
	}
	result, err := fresh[0].Execute(t.Context(), json.RawMessage(`{}`))
	if err != nil || result != "ok" {
		t.Fatalf("refreshed tool call failed: %q %v", result, err)
	}
}

func TestDormantCloseAndUnloadDoNotSpawn(t *testing.T) {
	m, _, _, spawns := dormantState(t, deferredStdioConfig())
	m.Unload()
	if spawns.count() != 1 {
		t.Fatalf("unload spawned: %d", spawns.count())
	}
	m.ConnectAllDeferred(t.Context(), testTargets([]ServerConfig{deferredStdioConfig()}))
	if spawns.count() != 1 {
		t.Fatalf("restore spawned: %d", spawns.count())
	}
	m.Close()
	if spawns.count() != 1 {
		t.Fatalf("close spawned: %d", spawns.count())
	}
	if err := m.ConnectOne(context.Background(), testTarget(deferredStdioConfig())); !errors.Is(err, context.Canceled) {
		t.Fatalf("ConnectOne after Close = %v, want context.Canceled", err)
	}
}

func TestManualDeferredRestoreStaysDormant(t *testing.T) {
	cfg := deferredStdioConfig()
	cfg.Manual = true
	m := NewPendingManagerWithClientInfo(testTargets([]ServerConfig{cfg}), testClientInfo, nil)
	spawns := &spawnCounter{}
	spawns.install(m)
	defer m.Close()
	catalog := NewCatalog(m)
	catalog.SetDesiredEnabled(cfg.Name, true)
	target := testTarget(cfg)
	if err := m.ConnectOne(t.Context(), target); err != nil {
		t.Fatal(err)
	}
	m.Unload()

	// restoreMCPIntentForSession reconnects wanted manual servers through the
	// deferred entry point; the explicit enable path keeps using ConnectOne.
	m.ConnectOneDeferred(t.Context(), target)
	if spawns.count() != 1 {
		t.Fatalf("manual restore spawned: %d, want dormant resume", spawns.count())
	}
	requireDormantView(t, m)
	wrapped, err := catalog.DiscoverAllTools(t.Context())
	if err != nil || len(wrapped) != 1 {
		t.Fatal(err)
	}
	if tool, ok := wrapped[0].(*MCPTool); !ok || !tool.IsAvailable() {
		t.Fatalf("dormant manual tool availability: %#v", wrapped[0])
	}

	// An explicit enable action connects immediately even when dormant.
	m.ConnectOne(t.Context(), target)
	if spawns.count() != 2 {
		t.Fatalf("explicit enable spawns = %d, want an immediate connection", spawns.count())
	}
	if m.Client(cfg.Name) == nil {
		t.Fatal("explicit enable did not connect")
	}
}
