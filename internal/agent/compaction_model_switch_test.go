package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
)

func TestModelSwitchDoesNotStartCompactionFromPreviousUsage(t *testing.T) {
	t.Parallel()
	a := newReadyTestMainAgent(t)
	a.globalConfig = &config.Config{Context: config.ContextConfig{Compaction: config.CompactionConfig{Threshold: 0.8}}}
	a.ctxMgr = ctxmgr.NewManagerWithTokenBudgets(100000, 100000, 100000, 0, 0.8)
	a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "continue the task"})
	a.ctxMgr.UpdateFromUsage(message.TokenUsage{InputTokens: 90000}) // 0.9: over the old line, invalidated by the switch
	// The running model just changed: the applied threshold still belongs to the
	// previous model, so this gate re-derives it and invalidates the stale size.
	a.appliedCompactionModelRef = "provider/previous-model"
	provider := &blockingStreamProvider{calls: []scriptedStreamCall{{
		resp: &message.Response{Content: "still running", StopReason: "stop"},
	}}}
	providerCfg := llm.NewProviderConfig("provider", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"current-model": {Limit: config.ModelLimit{Context: 100000, Input: 100000, Output: 4096}},
		},
	}, []string{"test-key"})
	a.llmClient = llm.NewClient(providerCfg, provider, "current-model", 4096, "sys")
	a.newTurn("")
	a.started.Store(true)
	t.Cleanup(func() {
		if a.IsCompactionRunning() {
			a.handleCompactionCancel()
		}
		a.compactionWg.Wait()
	})

	a.beginMainLLMAfterPreparation(a.turn.Ctx, a.turn.ID, "")

	// The request must have gone out; waiting on the provider observes the
	// actual dispatch rather than the in-flight flag alone.
	waitForBlockingStreamProviderCalls(t, provider, 1)
	if !a.mainLLMRequestInFlight.Load() {
		t.Fatal("the round must be in flight after the switch")
	}
	if a.autoCompactRequested.Load() {
		t.Fatal("the switch must not arm from stale observation: size is invalidated, fresh usage required")
	}
	if a.IsCompactionRunning() {
		t.Fatal("the gate must not start a compaction from stale observation after a model switch")
	}
}

// A pending upper-threshold notice keeps the lower-priority reminder quiet on
// the same request: the injection ladder stages one pressure notice per
// request, and the upper level's text subsumes the reminder's action contract.
func TestPendingUpperThresholdNoticeSuppressesReminder(t *testing.T) {
	t.Parallel()
	newAgent := func(t *testing.T) *MainAgent {
		a := newTestMainAgent(t, t.TempDir())
		a.ctxMgr = ctxmgr.NewManagerWithTokenBudgets(8192, 8192, 8192, 0, 0.9)
		a.ctxMgr.UpdateFromUsage(message.TokenUsage{InputTokens: 5000}) // above the reminder line (0.54)
		enableTestCompactContext(a)
		return a
	}

	t.Run("grace countdown", func(t *testing.T) {
		a := newAgent(t)
		a.queueCompactionImminentNotice()
		if a.pendingCompactionImminent == "" {
			t.Fatal("grace must stage the countdown")
		}
		a.queueContextPressureReminder(a.ctxMgr.AutoCompactDecision())
		if a.pendingContextPressureReminder != "" {
			t.Fatalf("a pending countdown must suppress the lower-threshold reminder, got %q", a.pendingContextPressureReminder)
		}
		if a.pendingCompactionImminent == "" {
			t.Fatal("the countdown must survive the reminder queue")
		}
	})

	t.Run("externalization warning", func(t *testing.T) {
		a := newAgent(t)
		a.requestBatches.reserve(a.sessionEpoch, 0)
		a.armUsageDrivenAutoCompactRequest()
		a.queueCompactionWarning()
		if a.pendingCompactionWarning == "" {
			t.Fatal("the armed request must stage the warning")
		}
		a.queueContextPressureReminder(a.ctxMgr.AutoCompactDecision())
		if a.pendingContextPressureReminder != "" {
			t.Fatalf("a pending warning must suppress the lower-threshold reminder, got %q", a.pendingContextPressureReminder)
		}
		if a.pendingCompactionWarning == "" {
			t.Fatal("the warning must survive the reminder queue")
		}
	})
}

func TestModelSwitchWaitsForUsageBeforeWarning(t *testing.T) {
	t.Parallel()
	a := newReadyTestMainAgent(t)
	a.globalConfig = &config.Config{Context: config.ContextConfig{Compaction: config.CompactionConfig{Threshold: 0.8}}}
	a.ctxMgr = ctxmgr.NewManagerWithTokenBudgets(100000, 100000, 100000, 0, 0.8)
	a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "continue the task"})
	a.ctxMgr.UpdateFromUsage(message.TokenUsage{InputTokens: 90000}) // 0.9: above both the reminder line and the threshold
	a.appliedCompactionModelRef = "provider/previous-model"
	a.setUsageObservationModelRef(a.appliedCompactionModelRef)
	enableTestCompactContext(a)
	provider := &blockingStreamProvider{
		streamedCh: make(chan struct{}),
		releaseCh:  make(chan struct{}),
		calls: []scriptedStreamCall{
			{resp: &message.Response{Content: "still running", StopReason: "stop", Usage: &message.TokenUsage{InputTokens: 85000}}, holdAfterStreams: true},
			{resp: &message.Response{Content: "done", StopReason: "stop"}},
		},
	}
	providerCfg := llm.NewProviderConfig("provider", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"current-model": {Limit: config.ModelLimit{Context: 100000, Input: 100000, Output: 4096}},
		},
	}, []string{"test-key"})
	a.swapLLMClientWithRef(llm.NewClient(providerCfg, provider, "current-model", 4096, "sys"), "current-model", 100000, "provider/current-model")
	a.newTurn("")
	a.started.Store(true)
	ctx, cancel := context.WithTimeout(a.turn.Ctx, 5*time.Second)
	defer cancel()
	a.beginMainLLMAfterPreparation(ctx, a.turn.ID, "")

	waitForBlockingStreamProviderCalls(t, provider, 1)
	current, _ := a.GetContextStats()
	if current != 90000 || a.GetContextUsageState() != ctxmgr.ContextUsageStale {
		t.Fatalf("in-flight context = %d (%v), want stale display value 90000", current, a.GetContextUsageState())
	}
	requests, _ := provider.snapshot()
	for _, msg := range requests[0] {
		if msg.NoticeLevel == contextNoticePressure || msg.NoticeLevel == contextNoticeImminent ||
			msg.NoticeLevel == contextNoticeWarning {
			t.Fatal("the first request carried a notice from the previous model")
		}
	}
	if a.autoCompactRequested.Load() || a.IsCompactionRunning() {
		t.Fatal("previous-model usage must not arm or start compaction before the new response")
	}
	close(provider.releaseCh)
	waitForModelSwitchRoundSettled(t, a)
	if !a.autoCompactRequested.Load() || !a.ctxMgr.AutoCompactDecision().ShouldCompact {
		t.Fatal("the new model's first usage response should arm compaction when it crosses the target threshold")
	}
	a.queueCompactionWarning()
	if _, err := a.callLLMForRequest(ctx, snapshotLLMRequest(a.ctxMgr), 0); err != nil {
		t.Fatal(err)
	}
	requests, _ = provider.snapshot()
	notices := 0
	for _, msg := range requests[1] {
		if msg.NoticeLevel == contextNoticeWarning || strings.Contains(msg.Content, compactionThresholdNoticeText) {
			notices++
		}
	}
	if notices != 1 {
		t.Fatalf("second request carried %d warnings, want one", notices)
	}
}

// The segment end is the request goroutine's last event.
func waitForModelSwitchRoundSettled(t *testing.T, a *MainAgent) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case evt := <-a.outputCh:
			if _, ok := evt.(StreamSegmentEndedEvent); ok {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for the request's segment end")
		}
	}
}

func TestModelSwitchFailedRoundKeepsUsageUnknown(t *testing.T) {
	t.Parallel()
	a := newReadyTestMainAgent(t)
	a.globalConfig = &config.Config{Context: config.ContextConfig{Compaction: config.CompactionConfig{Threshold: 0.8}}}
	a.ctxMgr = ctxmgr.NewManagerWithTokenBudgets(100000, 100000, 100000, 0, 0.8)
	a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "continue the task"})
	a.ctxMgr.UpdateFromUsage(message.TokenUsage{InputTokens: 90000}) // 0.9: measured against the previous window
	// The running model just changed: the applied threshold still belongs to the
	// previous model, so this gate retires the previous window's reading.
	a.appliedCompactionModelRef = "provider/previous-model"
	provider := &blockingStreamProvider{calls: []scriptedStreamCall{{
		err: &llm.APIError{StatusCode: 503, Message: "upstream unavailable"},
	}}}
	providerCfg := llm.NewProviderConfig("provider", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"current-model": {Limit: config.ModelLimit{Context: 100000, Input: 100000, Output: 4096}},
		},
	}, []string{"test-key"})
	client := llm.NewClient(providerCfg, provider, "current-model", 4096, "sys")
	client.SetStreamRetryRounds(1)
	a.llmClient = client
	a.llmMu.Lock()
	a.providerModelRef = "provider/current-model"
	a.runningModelRef = "provider/current-model"
	a.llmMu.Unlock()
	a.newTurn("")
	a.started.Store(true)
	t.Cleanup(func() {
		if a.IsCompactionRunning() {
			a.handleCompactionCancel()
		}
		a.compactionWg.Wait()
	})

	a.beginMainLLMAfterPreparation(a.turn.Ctx, a.turn.ID, "")
	waitForBlockingStreamProviderCalls(t, provider, 1)
	waitForModelSwitchRoundSettled(t, a)

	current, limit := a.GetContextStats()
	if current != 90000 || limit != 100000 {
		t.Fatalf("GetContextStats() after the failed round = (%d, %d), want stale display (90000, 100000)", current, limit)
	}
	if got := a.GetContextUsageState(); got != ctxmgr.ContextUsageStale {
		t.Fatalf("GetContextUsageState() = %v, want stale", got)
	}
	if a.ctxMgr.AutoCompactDecision().ShouldCompact {
		t.Fatal("the failed round must not arm automatic compaction from the retired reading")
	}
	if a.autoCompactRequested.Load() {
		t.Fatal("the failed round must not arm the usage-driven compaction request")
	}
}
