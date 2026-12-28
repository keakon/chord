package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/keakon/chord/internal/analytics"
	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/hook"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/mcp"
	"github.com/keakon/chord/internal/message"
)

type shutdownHookEngine struct {
	mu        sync.Mutex
	durations []time.Duration
	calls     int
}

type shutdownBlockingProvider struct {
	started   chan struct{}
	release   chan struct{}
	startOnce sync.Once
	// textDeltas and thinkingDeltas are streamed before the provider blocks, so
	// a test can observe the final flush a cancelled request emits after
	// callLLM returns.
	textDeltas     []string
	thinkingDeltas []string
}

func (p *shutdownBlockingProvider) CompleteStream(
	ctx context.Context,
	_ string,
	_ string,
	_ string,
	_ []message.Message,
	_ []message.ToolDefinition,
	_ int,
	_ llm.RequestTuning,
	cb llm.StreamCallback,
) (*message.Response, error) {
	p.startOnce.Do(func() { close(p.started) })
	if cb != nil {
		cb(message.StreamDelta{Progress: &message.StreamProgressDelta{Bytes: 1, Events: 1}})
		for _, text := range p.thinkingDeltas {
			cb(message.StreamDelta{Type: message.StreamDeltaThinking, Text: text})
		}
		for _, text := range p.textDeltas {
			cb(message.StreamDelta{Type: message.StreamDeltaText, Text: text})
		}
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.release:
		return &message.Response{}, nil
	}
}

func (p *shutdownBlockingProvider) Complete(
	ctx context.Context,
	apiKey string,
	model string,
	systemPrompt string,
	messages []message.Message,
	tools []message.ToolDefinition,
	maxTokens int,
	tuning llm.RequestTuning,
) (*message.Response, error) {
	return p.CompleteStream(ctx, apiKey, model, systemPrompt, messages, tools, maxTokens, tuning, nil)
}

func (e *shutdownHookEngine) Fire(ctx context.Context, env hook.Envelope) (*hook.Result, error) {
	e.mu.Lock()
	e.calls++
	e.mu.Unlock()
	if env.Point == hook.OnSessionEnd {
		started := time.Now()
		<-ctx.Done()
		e.mu.Lock()
		e.durations = append(e.durations, time.Since(started))
		e.mu.Unlock()
		return &hook.Result{Action: hook.ActionContinue}, ctx.Err()
	}
	return &hook.Result{Action: hook.ActionContinue}, nil
}

func (e *shutdownHookEngine) FireBackground(context.Context, hook.Envelope) {}

func (e *shutdownHookEngine) RunAutomation(context.Context, hook.Envelope) ([]hook.AutomationJobResult, error) {
	return nil, nil
}

func (e *shutdownHookEngine) HasSyncHooks(string) bool { return false }

func (e *shutdownHookEngine) snapshot() (int, []time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := append([]time.Duration(nil), e.durations...)
	return e.calls, out
}

func TestShutdownBoundsSessionEndHookGrace(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	eng := &shutdownHookEngine{}
	a.hookEngine = eng

	if err := a.Shutdown(2 * time.Second); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	calls, durations := eng.snapshot()
	if calls != 1 {
		t.Fatalf("hook calls = %d, want 1", calls)
	}
	if len(durations) != 1 {
		t.Fatalf("durations len = %d, want 1", len(durations))
	}
	if durations[0] > sessionEndHookGrace+150*time.Millisecond {
		t.Fatalf("session_end hook exceeded grace: %v > %v", durations[0], sessionEndHookGrace)
	}
}

func TestShutdownClosesResponsesSteerSession(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	session := llm.NewResponsesSteerSession(context.Background())
	a.turn.ResponsesSteer = session

	if err := a.Shutdown(2 * time.Second); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	if _, err := session.WaitForActiveResponse(context.Background()); err == nil {
		t.Fatal("Responses steer session remained open after shutdown")
	}
}

func TestShutdownWaitsForOutputProducerBeforeHooks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newTestMainAgent(t, t.TempDir())
		releaseOutput := make(chan struct{})
		releaseHook := make(chan struct{})
		var releaseOutputOnce, releaseHookOnce sync.Once
		t.Cleanup(func() {
			releaseOutputOnce.Do(func() { close(releaseOutput) })
			releaseHookOnce.Do(func() { close(releaseHook) })
		})
		a.outputWg.Go(func() {
			<-releaseOutput
			a.hooksWg.Go(func() { <-releaseHook })
		})

		shutdownDone := make(chan error, 1)
		go func() { shutdownDone <- a.Shutdown(2 * time.Second) }()
		synctest.Wait()
		select {
		case err := <-shutdownDone:
			t.Fatalf("Shutdown returned before the output producer settled: %v", err)
		default:
		}

		releaseOutputOnce.Do(func() { close(releaseOutput) })
		synctest.Wait()
		select {
		case err := <-shutdownDone:
			t.Fatalf("Shutdown returned while the hook producer was still blocked: %v", err)
		default:
		}

		releaseHookOnce.Do(func() { close(releaseHook) })
		select {
		case err := <-shutdownDone:
			if err != nil {
				t.Fatalf("Shutdown() error = %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("Shutdown did not finish after the hook producer was released")
		}
	})
}

func TestShutdownWaitsForRunBeforeDrainingBackgroundWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newTestMainAgent(t, t.TempDir())
		if err := a.admitRun(); err != nil {
			t.Fatalf("admitRun() error = %v", err)
		}

		shutdownDone := make(chan error, 1)
		go func() { shutdownDone <- a.Shutdown(2 * time.Second) }()
		synctest.Wait()
		select {
		case err := <-shutdownDone:
			t.Fatalf("Shutdown returned before Run exited: %v", err)
		default:
		}

		// Register work after Shutdown has reached its first blocking point.
		// The old order drained this WaitGroup before waiting for Run and
		// therefore returned without observing it.
		a.compactionWg.Add(1)
		var compactionOnce sync.Once
		t.Cleanup(func() { compactionOnce.Do(a.compactionWg.Done) })
		close(a.done)
		synctest.Wait()
		select {
		case err := <-shutdownDone:
			t.Fatalf("Shutdown returned before compaction work drained: %v", err)
		default:
		}

		compactionOnce.Do(a.compactionWg.Done)
		select {
		case err := <-shutdownDone:
			if err != nil {
				t.Fatalf("Shutdown() error = %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("Shutdown did not finish after compaction work was released")
		}
	})
}

func TestShutdownUsesSharedBudgetAcrossStages(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	eng := &shutdownHookEngine{}
	a.hookEngine = eng
	if a.persist.ch == nil {
		t.Fatal("expected persist channel")
	}

	a.started.Store(true)
	a.done = make(chan struct{})
	a.mcpServerCache = map[string]*mcpServerEntry{
		agentMCPServerCacheKey("worker", "search"): {
			Mgr: mcp.NewPendingManagerWithClientInfo([]mcp.Target{{Config: mcp.ServerConfig{Name: "search", URL: "https://worker.example/mcp"}}}, mcp.ClientInfo{Name: "chord-test", Version: "test"}, nil),
		},
	}

	began := time.Now()
	err := a.Shutdown(350 * time.Millisecond)
	elapsed := time.Since(began)
	if err == nil {
		t.Fatal("Shutdown() error = nil, want timeout")
	}
	want := fmt.Sprintf("agent shutdown timed out after %v", 350*time.Millisecond)
	if err.Error() != want {
		t.Fatalf("Shutdown() error = %q, want %q", err.Error(), want)
	}
	if elapsed > 650*time.Millisecond {
		t.Fatalf("Shutdown exceeded shared budget too much: %v", elapsed)
	}
	// Aborting on timeout must still leave a best-effort recovery snapshot.
	snapshotPath := filepath.Join(projectRoot, ".chord", "sessions", "test", "snapshot.json")
	if _, statErr := os.Stat(snapshotPath); statErr != nil {
		t.Fatalf("expected best-effort snapshot after shutdown timeout: %v", statErr)
	}
	a.mcpServerCacheMu.Lock()
	if a.mcpServerCache == nil {
		a.mcpServerCacheMu.Unlock()
		t.Fatal("MCP cache closed before the event loop stopped")
	}
	a.mcpServerCacheMu.Unlock()

	close(a.done)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		a.mcpServerCacheMu.Lock()
		closed := a.mcpServerCache == nil
		a.mcpServerCacheMu.Unlock()
		if closed {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("MCP cache was not closed after the event loop stopped")
}

func TestShutdownClosesSubAgentMCPServersWhenCompactionDrainTimesOut(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.mcpServerCache = map[string]*mcpServerEntry{
		agentMCPServerCacheKey("worker", "search"): {
			Mgr: mcp.NewPendingManagerWithClientInfo([]mcp.Target{{Config: mcp.ServerConfig{Name: "search", URL: "https://worker.example/mcp"}}}, mcp.ClientInfo{Name: "chord-test", Version: "test"}, nil),
		},
	}

	a.compactionWg.Add(1)
	defer a.compactionWg.Done()

	err := a.Shutdown(100 * time.Millisecond)
	if err == nil {
		t.Fatal("Shutdown() error = nil, want timeout")
	}
	if a.mcpServerCache != nil {
		t.Fatalf("mcpServerCache = %#v, want nil after timeout cleanup", a.mcpServerCache)
	}
}

func TestShutdownWaitsForMainLLMEmittersBeforeClosingOutput(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.markAgentsMDReady()
	a.MarkSkillsReady()
	a.markMCPReady()

	providerCfg := llm.NewProviderConfig("test-provider", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"test-model": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
		},
	}, []string{"test-key"})
	provider := &shutdownBlockingProvider{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	client := llm.NewClient(providerCfg, provider, "test-model", 4096, "sys")
	a.swapLLMClientWithRef(client, "test-model", 128000, "test-provider/test-model")

	// Prepare the blocked output producer before Run takes ownership of mutable
	// loop state. Calling the dispatcher concurrently with Run violates that
	// ownership contract and races request projection capture against restore.
	turnCtx, cancelTurn := context.WithCancel(context.Background())
	a.spawnMainLLMResponseGoroutine(turnCtx, 1, llmRequestInput{Messages: []message.Message{{Role: "user", Content: "hello"}}}, "")
	<-provider.started

	runCtx := t.Context()
	runDone := make(chan error, 1)
	go func() {
		runDone <- a.Run(runCtx)
	}()
	if _, err := a.QuestionSnapshots(t.Context(), QuestionSnapshotQuery{}); err != nil {
		t.Fatalf("wait for event loop initialization: %v", err)
	}

	cancelTurn()
	if err := a.Shutdown(2 * time.Second); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	select {
	case err := <-runDone:
		if err == nil {
			t.Fatal("Run() error = nil, want cancellation")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Run to exit")
	}
}

func TestShutdownWaitsForStartedSubAgentRunLoop(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "shutdown-subagent")
	sub.startRunLoop()
	t.Cleanup(func() {
		sub.cancel()
		_ = sub.waitDone(context.Background())
	})

	if err := a.Shutdown(2 * time.Second); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	select {
	case <-sub.done:
	default:
		t.Fatal("Shutdown returned before the SubAgent run loop finished")
	}
}

// registerExternalRuntimeForWait registers a bare externalWorker whose done
// channel the test controls (nil means its teardown never settles), so the
// shutdown wait policy can be exercised without launching a process.
func registerExternalRuntimeForWait(t *testing.T, a *MainAgent, instanceID string, done chan struct{}) *externalWorker {
	t.Helper()
	w := &externalWorker{
		instanceID: instanceID,
		parent:     a,
		done:       done,
	}
	w.setState(SubAgentStateRunning, "running")
	a.subs.mu.Lock()
	a.subs.subAgents[w.instanceID] = w
	a.subs.mu.Unlock()
	t.Cleanup(func() {
		a.subs.mu.Lock()
		delete(a.subs.subAgents, w.instanceID)
		a.subs.mu.Unlock()
	})
	return w
}

// TestWaitForSubAgentsBoundsExternalWorkerWait pins the external shutdown
// budget: workers whose teardown never settles must wait no longer than
// externalShutdownWait — the supervisor finishes their teardown after Chord
// exits — and the waits must run concurrently instead of stacking one budget
// per worker.
func TestWaitForSubAgentsBoundsExternalWorkerWait(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	registerExternalRuntimeForWait(t, a, "external-stuck-1", nil)
	registerExternalRuntimeForWait(t, a, "external-stuck-2", nil)

	deadline := time.Now().Add(2 * time.Second)
	remaining := func() time.Duration { return time.Until(deadline) }
	began := time.Now()
	a.waitForSubAgents(remaining)
	elapsed := time.Since(began)
	if elapsed < externalShutdownWait {
		t.Fatalf("waitForSubAgents returned after %v, before the external budget elapsed", elapsed)
	}
	if elapsed > 2*externalShutdownWait-100*time.Millisecond {
		t.Fatalf("waitForSubAgents took %v for two stuck external workers; waits must stay bounded and concurrent", elapsed)
	}
}

// TestWaitForSubAgentsWaitsForExternalWorkerDone pins that the external budget
// is a budget, not a skip: a worker that settles within it is still awaited.
func TestWaitForSubAgentsWaitsForExternalWorkerDone(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	done := make(chan struct{})
	registerExternalRuntimeForWait(t, a, "external-settling", done)
	time.AfterFunc(200*time.Millisecond, func() { close(done) })

	deadline := time.Now().Add(2 * time.Second)
	remaining := func() time.Duration { return time.Until(deadline) }
	a.waitForSubAgents(remaining)
	select {
	case <-done:
	default:
		t.Fatal("waitForSubAgents returned before the external worker settled within its budget")
	}
}

// TestShutdownCompletesWithStuckExternalWorker pins the app-exit outcome: a
// live external worker left to its supervisor must neither consume the whole
// shutdown deadline nor turn the exit into a shutdown timeout.
func TestShutdownCompletesWithStuckExternalWorker(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	registerExternalRuntimeForWait(t, a, "external-stuck", nil)

	began := time.Now()
	if err := a.Shutdown(2 * time.Second); err != nil {
		t.Fatalf("Shutdown() error = %v, want nil", err)
	}
	if elapsed := time.Since(began); elapsed > 1500*time.Millisecond {
		t.Fatalf("Shutdown took %v with a stuck external worker; the wait must stay bounded", elapsed)
	}
}

// uncancellableBlockingProvider parks in CompleteStream until release is closed
// and ignores context cancellation, reproducing an LLM request goroutine that is
// still blocked when the parent shuts down and only runs its post-call writes
// (usage ledger, hooks) once unblocked.
type uncancellableBlockingProvider struct {
	started   chan struct{}
	release   chan struct{}
	startOnce sync.Once
}

func (p *uncancellableBlockingProvider) CompleteStream(
	_ context.Context,
	_ string,
	_ string,
	_ string,
	_ []message.Message,
	_ []message.ToolDefinition,
	_ int,
	_ llm.RequestTuning,
	_ llm.StreamCallback,
) (*message.Response, error) {
	p.startOnce.Do(func() { close(p.started) })
	<-p.release
	return &message.Response{}, nil
}

func (p *uncancellableBlockingProvider) Complete(
	ctx context.Context,
	apiKey string,
	model string,
	systemPrompt string,
	messages []message.Message,
	tools []message.ToolDefinition,
	maxTokens int,
	tuning llm.RequestTuning,
) (*message.Response, error) {
	return p.CompleteStream(ctx, apiKey, model, systemPrompt, messages, tools, maxTokens, tuning, nil)
}

func TestSubAgentDoneWaitsForInFlightLLMRequest(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "adhoc-inflight-llm")
	providerCfg := llm.NewProviderConfig("test", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"test-model": {Limit: config.ModelLimit{Context: 8192, Output: 1024}},
		},
	}, []string{"test-key"})
	provider := &uncancellableBlockingProvider{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	sub.llmClient = llm.NewClient(providerCfg, provider, "test-model", 1024, "sys")

	release := sync.OnceFunc(func() { close(provider.release) })
	sub.startRunLoop()
	t.Cleanup(func() {
		sub.cancel()
		release()
		_ = sub.waitDone(context.Background())
	})

	if !sub.InjectUserMessage("start work") {
		t.Fatal("InjectUserMessage() rejected input")
	}
	select {
	case <-provider.started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the SubAgent LLM request to start")
	}

	// Cancelling the parent makes runLoop return immediately while the request
	// goroutine stays parked in the provider.
	sub.cancel()
	select {
	case <-sub.done:
		t.Fatal("SubAgent signalled done while an LLM request goroutine was still in flight")
	case <-time.After(200 * time.Millisecond):
	}

	release()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := sub.waitDone(ctx); err != nil {
		t.Fatalf("waitDone() after the LLM request finished error = %v", err)
	}
}

// readDebouncedUsageSummary decodes the on-disk summary directly. Going through
// analytics.LoadSessionUsageSummary would rebuild a stale summary and hide the
// debounce window this test has to observe.
func readDebouncedUsageSummary(t *testing.T, sessionDir string) analytics.SessionUsageSummary {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(sessionDir, analytics.SessionUsageSummaryFileName))
	if err != nil {
		t.Fatalf("read usage summary: %v", err)
	}
	var summary analytics.SessionUsageSummary
	if err := json.Unmarshal(data, &summary); err != nil {
		t.Fatalf("decode usage summary: %v", err)
	}
	return summary
}

// TestShutdownFlushesDebouncedUsageSummary pins the exit-path durability of the
// usage summary. Appends inside usageSummaryWriteInterval only mutate the
// in-memory summary, so without the ledger Close on Shutdown the last window
// would stay on disk as a stale summary until the next restore rebuilt it.
func TestShutdownFlushesDebouncedUsageSummary(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)

	appendUsage := func(id string, input int64) {
		t.Helper()
		if err := a.usageLedger.AppendEvent(analytics.UsageEvent{
			EventID:      id,
			OccurredAt:   time.Now(),
			AgentID:      "main",
			Purpose:      "chat",
			UsageRaw:     analytics.UsageSnapshot{InputTokens: input},
			BillingUsage: analytics.BillingUsage{InputTokens: input, BillingTotalTokens: input},
		}); err != nil {
			t.Fatalf("AppendEvent(%s): %v", id, err)
		}
	}
	// The first append writes the summary and starts the debounce window; the
	// second one lands inside it and stays in memory only.
	appendUsage("evt-1", 10)
	appendUsage("evt-2", 20)
	if got := readDebouncedUsageSummary(t, a.SessionDir()); got.EventCount != 1 {
		t.Fatalf("summary event count before shutdown = %d, want 1: the second append must still be debounced", got.EventCount)
	}

	if err := a.Shutdown(2 * time.Second); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	got := readDebouncedUsageSummary(t, a.SessionDir())
	if got.EventCount != 2 || got.UsageTotal.InputTokens != 30 {
		t.Fatalf("summary after shutdown = events %d input tokens %d, want 2 and 30", got.EventCount, got.UsageTotal.InputTokens)
	}
}

func TestShutdownClosesMainLLMClient(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	client := newTestLLMClient()
	a.swapLLMClientWithRef(client, "test-model", 128000, "test-provider/test-model")

	defer expectDiagnosticsRetired(t, a, false)()
	if err := a.Shutdown(2 * time.Second); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	if _, err := client.CompleteStream(context.Background(), nil, nil, nil); err == nil || err.Error() != "llm client is closed" {
		t.Fatalf("main client after Shutdown error = %v, want closed", err)
	}
}
