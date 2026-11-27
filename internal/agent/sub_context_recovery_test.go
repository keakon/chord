package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
)

func TestSubAgentContextLengthRecoveryCompressesAndRetriesOnce(t *testing.T) {
	t.Parallel()
	provider := &blockingStreamProvider{calls: []scriptedStreamCall{
		{err: &llm.APIError{StatusCode: 400, Code: "context_length_exceeded", Message: "input is too long"}},
		{resp: &message.Response{Content: "recovered", StopReason: "stop"}},
	}}
	providerCfg := llm.NewProviderConfig("test", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"model": {Limit: config.ModelLimit{Context: 12000, Input: 10000, Output: 1024}},
		},
	}, []string{"key"})
	client := llm.NewClient(providerCfg, provider, "model", 1024, "")

	parent, sub := newMixedBatchTestSubAgent(t)
	parent.globalConfig = config.DefaultConfig()
	parent.globalConfig.Context.Compaction.Threshold = 0
	// The test drives the LLM loop by hand, so give the turn its own cancellable
	// context: the join at the end must be able to abort the request the
	// SubAgent issues after a plain-text reply.
	ctx, cancel := context.WithCancel(sub.parentCtx)
	defer cancel()
	sub.turn.Ctx = ctx
	sub.llmMu.Lock()
	sub.llmClient = client
	sub.llmMu.Unlock()
	sub.ctxMgr.SetTokenBudgets(12000, 10000, 10000, 0)
	messages := []message.Message{{Role: message.RoleUser, Content: "task"}}
	for range 14 {
		messages = append(messages,
			message.Message{Role: message.RoleAssistant, Content: strings.Repeat("analysis ", 420)},
			message.Message{Role: message.RoleUser, Content: "continue"},
		)
	}
	sub.ctxMgr.RestoreMessages(messages)
	sub.llmRequestInFlight.Store(true)
	sub.asyncCallLLMWithFlightMarked(sub.turn)

	deadline := time.After(3 * time.Second)
	for sub.turn.SubAgentContextRecoveryCount == 0 {
		select {
		case result := <-sub.llmCh:
			sub.finishLLMRequest()
			sub.handleLLMResponse(result)
		case <-deadline:
			t.Fatal("timed out waiting for context recovery")
		}
	}
	select {
	case result := <-sub.llmCh:
		sub.finishLLMRequest()
		sub.handleLLMResponse(result)
	case <-deadline:
		t.Fatal("timed out waiting for context recovery retry")
	}

	got := sub.ctxMgr.Snapshot()
	if len(got) >= len(messages) {
		t.Fatalf("recovered message count = %d, want less than %d", len(got), len(messages))
	}
	checkpointFound := false
	archiveRef := ""
	for _, msg := range got {
		if strings.Contains(msg.Content, "SubAgent context checkpoint") {
			checkpointFound = true
			if idx := strings.Index(msg.Content, "Full pre-checkpoint history: "); idx >= 0 {
				archiveRef = strings.TrimSuffix(msg.Content[idx+len("Full pre-checkpoint history: "):], ".")
			}
			break
		}
	}
	if !checkpointFound {
		t.Fatal("context checkpoint message not found")
	}
	if archiveRef == "" || archiveRef == "unavailable" {
		t.Fatalf("context checkpoint archive ref = %q, want durable artifact path", archiveRef)
	}
	archivePath := filepath.Join(sub.sessionDir, filepath.FromSlash(archiveRef))
	archiveData, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatalf("ReadFile(context archive): %v", err)
	}
	if !strings.Contains(string(archiveData), strings.Repeat("analysis ", 100)) {
		t.Fatal("context archive does not contain pre-checkpoint history")
	}
	if sub.turn.SubAgentContextRecoveryCount != 1 {
		t.Fatalf("context recovery count = %d, want 1", sub.turn.SubAgentContextRecoveryCount)
	}
	select {
	case evt := <-parent.eventCh:
		if evt.Type == EventAgentError {
			t.Fatalf("unexpected agent error after successful recovery: %v", evt.Payload)
		}
	default:
	}
	// "recovered" carries no coordination tool, so the SubAgent keeps going: it
	// issues one more request, the stub answers with a transport error, and the
	// client retries it with backoff. That call runs on a tracked goroutine, so
	// cancel the turn and join it before returning — otherwise it logs after
	// this test ends and races the next test's global logger swap.
	cancel()
	sub.llmWG.Wait()
}

func TestSubAgentProactiveContextCompressionRecordsReductionStats(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	sub.taskDesc = "Preserve the task contract.\nKeep the reporting format unchanged."
	sub.ownerAgentID = "main"
	parent.globalConfig = config.DefaultConfig()
	parent.globalConfig.Context.Compaction.Threshold = 0.5
	sub.llmClient.Close()
	sub.llmClient = nil // This test supplies its own token budgets.
	sub.ctxMgr.SetTokenBudgets(3000, 2400, 2400, 0)
	messages := []message.Message{{Role: message.RoleUser, Content: sub.taskDesc}}
	for range 12 {
		messages = append(messages,
			message.Message{Role: message.RoleAssistant, Content: strings.Repeat("analysis ", 160)},
			message.Message{Role: message.RoleUser, Content: "continue"},
		)
	}
	sub.ctxMgr.RestoreMessages(messages)
	sub.setCompactionTransient("Context checkpoint not applied: stale outcome.")

	prepared := sub.prepareContextForLLM(llmRequestInput{Messages: messages}).Messages
	if len(prepared) >= len(messages) {
		t.Fatalf("prepared message count = %d, want less than %d", len(prepared), len(messages))
	}
	if transient := sub.takeCompactionTransient(); transient != "" {
		t.Fatalf("deterministic compaction retained stale transient %q", transient)
	}
	stats := sub.GetContextReductionStats()
	if stats.Messages <= 0 || stats.TokensSaved <= 0 {
		t.Fatalf("reduction stats = %+v, want positive savings", stats)
	}
	orchestration := parent.OrchestrationStats()
	if orchestration.SubAgentCompactions != 1 || orchestration.SubAgentTokensSaved == 0 {
		t.Fatalf("orchestration stats = %+v, want one compaction with savings", orchestration)
	}
	if len(prepared) < 2 || !prepared[0].IsCompactionSummary || prepared[1].IsCompactionSummary {
		t.Fatal("proactive compression must put the checkpoint first")
	}
	foundCheckpoint := false
	for _, msg := range prepared {
		if msg.IsCompactionSummary && strings.Contains(msg.Content, "Initial assignment: Preserve the task contract.") && strings.Contains(msg.Content, "Full pre-checkpoint history") {
			foundCheckpoint = true
			break
		}
	}
	if !foundCheckpoint {
		t.Fatal("proactive compression checkpoint did not preserve task contract and archive reference")
	}
	sub.cancel()
}

func TestSubAgentDeterministicCompactionDropsInitialMessageAndPutsCheckpointFirst(t *testing.T) {
	t.Parallel()
	_, sub := newMixedBatchTestSubAgent(t)
	t.Cleanup(sub.cancel)
	sub.taskDesc = "initial task"
	messages := []message.Message{{Role: message.RoleUser, Content: "initial task"}}
	for range 12 {
		messages = append(messages,
			message.Message{Role: message.RoleAssistant, Content: strings.Repeat("analysis ", 160)},
			message.Message{Role: message.RoleUser, Content: "continue"},
		)
	}
	compressed, ok := sub.compactContextForTarget(messages, estimateMessagesTokens(sub.ctxMgr, messages)/2, "context budget protection")
	if !ok {
		t.Fatal("deterministic compaction did not run")
	}
	if !compressed[0].IsCompactionSummary || !strings.Contains(compressed[0].Content, "Initial assignment: initial task") {
		t.Fatalf("first compacted message = %+v, want checkpoint carrying initial task", compressed[0])
	}
	for _, msg := range compressed[1:] {
		if msg.Role == message.RoleUser && msg.Content == "initial task" {
			t.Fatal("initial task survived as a raw user message after the checkpoint")
		}
	}
}

func TestSubAgentCompactionSeparatesFixedThresholdFromRequestSafety(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		fixedScale int
		requestPct int
		compact    bool
	}{
		{"fixed threshold crossed with roomy request", 1, 400, true},
		{"below fixed threshold and request limit", 4, 200, false},
		{"request limit exceeded below fixed threshold", 4, 75, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, sub := newMixedBatchTestSubAgent(t)
			t.Cleanup(sub.cancel)
			parent.globalConfig = config.DefaultConfig()
			parent.globalConfig.Context.Compaction.Threshold = 0.5
			sub.llmClient.Close()
			sub.llmClient = nil // This test supplies its own token budgets.
			messages := []message.Message{{Role: message.RoleUser, Content: "task"}}
			for range 12 {
				messages = append(messages,
					message.Message{Role: message.RoleAssistant, Content: strings.Repeat("analysis ", 160)},
					message.Message{Role: message.RoleUser, Content: "continue"},
				)
			}
			sub.ctxMgr.RestoreMessages(messages)
			estimated := estimateMessagesTokens(sub.ctxMgr, messages)
			sub.ctxMgr.SetTokenBudgets(estimated*5, estimated*tc.requestPct/100, estimated*tc.fixedScale, 0)
			prepared := sub.prepareContextForLLM(llmRequestInput{Messages: messages}).Messages
			if got := len(prepared) < len(messages); got != tc.compact {
				t.Fatalf("compacted = %v, want %v; messages before/after = %d/%d", got, tc.compact, len(messages), len(prepared))
			}
		})
	}
}

func TestSubAgentContextLengthRecoveryIsBounded(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	sub.ctxMgr.SetTokenBudgets(12000, 10000, 10000, 0)
	sub.turn.SubAgentContextRecoveryCount = 1
	err := &llm.ContextLengthExceededError{ProviderMessage: "too long"}
	if sub.recoverFromContextLength(err) {
		t.Fatal("second context recovery attempt should be rejected")
	}
	sub.handleLLMResponse(&llmResult{turnID: sub.turn.ID, err: err})
	select {
	case evt := <-parent.eventCh:
		if evt.Type != EventAgentError {
			t.Fatalf("event type = %q, want %q", evt.Type, EventAgentError)
		}
	default:
		t.Fatal("bounded context recovery did not report AgentError")
	}
	if sub.turn.SubAgentTerminalRecoveryCount != 0 {
		t.Fatalf("terminal recovery count = %d, want 0 for context-length error", sub.turn.SubAgentTerminalRecoveryCount)
	}
}

func TestSubAgentContextLengthRecoveryPreservesToolPairs(t *testing.T) {
	t.Parallel()
	_, sub := newMixedBatchTestSubAgent(t)
	ctx, cancel := context.WithCancel(sub.parentCtx)
	defer cancel()
	sub.turn.Ctx = ctx
	sub.ctxMgr.SetTokenBudgets(12000, 10000, 10000, 0)
	messages := []message.Message{{Role: message.RoleUser, Content: "task"}}
	for i := range 10 {
		callID := "call-" + string(rune('a'+i))
		messages = append(messages,
			message.Message{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: callID, Name: "Read"}}},
			message.Message{Role: message.RoleTool, ToolCallID: callID, Content: strings.Repeat("output ", 600)},
		)
	}
	sub.ctxMgr.RestoreMessages(messages)
	if !sub.recoverFromContextLength(&llm.ContextLengthExceededError{ProviderMessage: "too long"}) {
		t.Fatal("recoverFromContextLength() = false, want true")
	}
	if _, dropped := message.RepairOrphanToolResults(sub.ctxMgr.Snapshot()); dropped != 0 {
		t.Fatalf("context recovery left %d orphan tool results", dropped)
	}
	// recoverFromContextLength issues the retry asynchronously and the stub
	// provider leaves it in retry backoff. Cancel the turn context and join the
	// goroutine so it cannot outlive the test and race the next test's global
	// logger swap.
	cancel()
	sub.llmWG.Wait()
}

func TestSubAgentRejectsExcessiveToolCalls(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	calls := make([]message.ToolCall, maxToolCallsPerResponse+1)
	for i := range calls {
		calls[i] = message.ToolCall{ID: fmt.Sprintf("call-%d", i), Name: "Read", Args: json.RawMessage(`{"path":"README.md"}`)}
	}
	sub.handleLLMResponse(&llmResult{
		turnID: sub.turn.ID,
		resp:   &message.Response{ToolCalls: calls, StopReason: "tool_use"},
	})
	select {
	case evt := <-parent.eventCh:
		if evt.Type != EventAgentError {
			t.Fatalf("event type = %q, want %q", evt.Type, EventAgentError)
		}
	case <-time.After(time.Second):
		t.Fatal("oversized SubAgent response did not report an error")
	}
	if got := len(sub.ctxMgr.Snapshot()); got != 0 {
		t.Fatalf("persisted messages = %d, want 0 for rejected response", got)
	}
}
