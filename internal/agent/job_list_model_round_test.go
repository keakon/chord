package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
)

// jobListRoundBlockingTool keeps dispatched rounds from finishing so these
// handler tests can drive only the model-round boundary deterministically.
type jobListRoundBlockingTool struct{}

func (jobListRoundBlockingTool) Name() string               { return tools.NameJobList }
func (jobListRoundBlockingTool) Description() string        { return "blocking test job_list" }
func (jobListRoundBlockingTool) Parameters() map[string]any { return nil }
func (jobListRoundBlockingTool) IsReadOnly() bool           { return true }
func (jobListRoundBlockingTool) Execute(ctx context.Context, _ json.RawMessage) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

func newMainJobListRoundTestAgent(t *testing.T) (*MainAgent, *Turn) {
	t.Helper()
	a := newTestMainAgent(t, t.TempDir())
	a.tools.Register(jobListRoundBlockingTool{})
	a.newTurn("")
	return a, a.turn
}

func mainJobListRound(t *testing.T, a *MainAgent, turn *Turn, id string) string {
	t.Helper()
	a.handleLLMResponse(Event{
		Type:   EventLLMResponse,
		TurnID: turn.ID,
		Payload: &LLMResponsePayload{
			ToolCalls:  []message.ToolCall{{ID: id, Name: tools.NameJobList, Args: json.RawMessage(`{}`)}},
			StopReason: "tool_calls",
		},
	})
	return turn.Efficiency.NoteJobListResult(id, true)
}

func newSubJobListRoundTestAgent(t *testing.T) (*MainAgent, *SubAgent) {
	t.Helper()
	parent, sub := newMixedBatchTestSubAgent(t)
	sub.tools.Register(jobListRoundBlockingTool{})
	return parent, sub
}

func subJobListRound(t *testing.T, sub *SubAgent, id string) string {
	t.Helper()
	sub.handleLLMResponse(&llmResult{
		turnID: sub.turn.ID,
		resp: &message.Response{
			ToolCalls: convertCalls([]messageToolCall{mustJSONToolCall(t, id, tools.NameJobList, map[string]any{})}),
		},
	})
	return sub.turn.Efficiency.NoteJobListResult(id, true)
}

func newJobListThinkingCompatClient() *llm.Client {
	enabled := true
	providerCfg := llm.NewProviderConfig("test", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Compat: &config.ProviderCompatConfig{
			ThinkingToolcall: &config.ThinkingToolcallCompatConfig{Enabled: &enabled},
		},
		Models: map[string]config.ModelConfig{
			"model": {Limit: config.ModelLimit{Context: 8192, Output: 1024}},
		},
	}, []string{"key"})
	return llm.NewClient(providerCfg, stubProvider{}, "model", 1024, "sys")
}

func enableMainJobListThinkingCompat(a *MainAgent) {
	a.llmMu.Lock()
	a.llmClient = newJobListThinkingCompatClient()
	a.llmMu.Unlock()
}

func enableSubJobListThinkingCompat(sub *SubAgent) {
	sub.llmMu.Lock()
	sub.llmClient = newJobListThinkingCompatClient()
	sub.llmMu.Unlock()
}

func thinkingPseudoReasoning(calls ...string) string {
	return "<|tool_calls_section_begin|>" + strings.Join(calls, "\n") + "<|tool_calls_section_end|>"
}

func thinkingPseudoCall(name string, index int, args string) string {
	return fmt.Sprintf("<|tool_call_begin|>functions.%s:%d <|tool_call_argument_begin|> %s <|tool_call_end|>", name, index, args)
}

func TestJobListNoteMainBarrierFailureRoundBreaksRun(t *testing.T) {
	a, turn := newMainJobListRoundTestAgent(t)
	healthy := recovery.NewRecoveryManager(t.TempDir())
	a.installRecoveryManager(healthy)
	t.Cleanup(func() { _ = healthy.Close() })

	if note := mainJobListRound(t, a, turn, "warm-1"); note != "" {
		t.Fatalf("first round fired early: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "warm-2"); note != "" {
		t.Fatalf("second round fired early: %q", note)
	}

	previous := a.installRecoveryManager(newBrokenPathRecoveryManager(t))
	if previous != nil && previous.manager != nil {
		_ = previous.manager.Close()
	}
	a.handleLLMResponse(Event{
		Type:   EventLLMResponse,
		TurnID: turn.ID,
		Payload: &LLMResponsePayload{
			ToolCalls:  []message.ToolCall{{ID: "blocked", Name: tools.NameJobList, Args: json.RawMessage(`{}`)}},
			StopReason: "tool_calls",
		},
	})
	if turn != a.turn || turn.BarrierFailureRounds != 1 {
		t.Fatalf("barrier failure round did not stay on the active turn: same=%v rounds=%d", turn == a.turn, turn.BarrierFailureRounds)
	}

	recovered := recovery.NewRecoveryManager(t.TempDir())
	if previous = a.installRecoveryManager(recovered); previous != nil && previous.manager != nil {
		_ = previous.manager.Close()
	}
	t.Cleanup(func() { _ = recovered.Close() })

	if note := mainJobListRound(t, a, turn, "fresh-1"); note != "" {
		t.Fatalf("barrier failure round did not break the run: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "fresh-2"); note != "" {
		t.Fatalf("third round after barrier failure fired early: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "fresh-3"); !strings.Contains(note, "Stop polling job_list") {
		t.Fatalf("expected note after three fresh rounds, got %q", note)
	}
}

func TestJobListNoteMainFilteredMixedRoundBreaksRun(t *testing.T) {
	a, turn := newMainJobListRoundTestAgent(t)
	if note := mainJobListRound(t, a, turn, "warm-1"); note != "" {
		t.Fatalf("first round fired early: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "warm-2"); note != "" {
		t.Fatalf("second round fired early: %q", note)
	}

	a.handleLLMResponse(Event{
		Type:   EventLLMResponse,
		TurnID: turn.ID,
		Payload: &LLMResponsePayload{
			ToolCalls: []message.ToolCall{
				{ID: "mixed", Name: tools.NameJobList, Args: json.RawMessage(`{}`)},
				{ID: "malformed", Name: tools.NameShell, Args: json.RawMessage(llm.MalformedArgsSentinel)},
			},
			StopReason: "tool_calls",
		},
	})
	if note := turn.Efficiency.NoteJobListResult("mixed", true); note != "" {
		t.Fatalf("mixed response round must not continue the job_list run: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "fresh-1"); note != "" {
		t.Fatalf("mixed response round did not break the run: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "fresh-2"); note != "" {
		t.Fatalf("third round after mixed response fired early: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "fresh-3"); !strings.Contains(note, "Stop polling job_list") {
		t.Fatalf("expected note after three fresh rounds, got %q", note)
	}
}

func TestJobListNoteMainForcedLengthRecoveryRoundDoesNotBreakRun(t *testing.T) {
	a, turn := newMainJobListRoundTestAgent(t)
	if note := mainJobListRound(t, a, turn, "warm-1"); note != "" {
		t.Fatalf("first round fired early: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "warm-2"); note != "" {
		t.Fatalf("second round fired early: %q", note)
	}

	turn.InLengthRecovery = true
	a.handleLLMResponse(Event{
		Type:   EventLLMResponse,
		TurnID: turn.ID,
		Payload: &LLMResponsePayload{
			ToolCalls: []message.ToolCall{
				{ID: "forced-1", Name: tools.NameJobList, Args: json.RawMessage(`{}`)},
				{ID: "forced-2", Name: tools.NameJobList, Args: json.RawMessage(`{}`)},
			},
			StopReason: "tool_calls",
		},
	})
	if note := turn.Efficiency.NoteJobListResult("forced-1", true); note != "" {
		t.Fatalf("forced length recovery round produced a note: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "fresh-3"); !strings.Contains(note, "Stop polling job_list") {
		t.Fatalf("forced length recovery round broke the run: %q", note)
	}
}

func TestJobListNoteMainRoutingInvalidatedRecoveryBreaksRun(t *testing.T) {
	a, turn := newMainJobListRoundTestAgent(t)
	if note := mainJobListRound(t, a, turn, "warm-1"); note != "" {
		t.Fatalf("first round fired early: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "warm-2"); note != "" {
		t.Fatalf("second round fired early: %q", note)
	}

	a.handleAgentError(Event{
		Type:    EventAgentError,
		TurnID:  turn.ID,
		Payload: &llm.RoutingInvalidatedError{StartedGeneration: 1, CurrentGeneration: 2},
	})
	if a.turn != turn {
		t.Fatal("routing invalidation recovery did not stay on the active turn")
	}

	if note := mainJobListRound(t, a, turn, "fresh-1"); note != "" {
		t.Fatalf("routing invalidation recovery did not break the run: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "fresh-2"); note != "" {
		t.Fatalf("third round after routing invalidation recovery fired early: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "fresh-3"); !strings.Contains(note, "Stop polling job_list") {
		t.Fatalf("expected note after three fresh rounds, got %q", note)
	}
}

func TestJobListNoteMainPreservedStreamInterruptionRecoveryBreaksRun(t *testing.T) {
	a, turn := newMainJobListRoundTestAgent(t)
	if note := mainJobListRound(t, a, turn, "warm-1"); note != "" {
		t.Fatalf("first round fired early: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "warm-2"); note != "" {
		t.Fatalf("second round fired early: %q", note)
	}

	turn.appendPartialText("partial reply")
	a.handleAgentError(Event{
		Type:    EventAgentError,
		TurnID:  turn.ID,
		Payload: &llm.InterruptedResponseError{},
	})
	if a.turn != turn {
		t.Fatal("preserved stream interruption recovery did not stay on the active turn")
	}

	if note := mainJobListRound(t, a, turn, "fresh-1"); note != "" {
		t.Fatalf("preserved stream interruption recovery did not break the run: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "fresh-2"); note != "" {
		t.Fatalf("third round after preserved stream interruption recovery fired early: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "fresh-3"); !strings.Contains(note, "Stop polling job_list") {
		t.Fatalf("expected note after three fresh rounds, got %q", note)
	}
}

func TestJobListNoteMainOversizeSuspendBreaksRun(t *testing.T) {
	a, turn := newMainJobListRoundTestAgent(t)
	if note := mainJobListRound(t, a, turn, "warm-1"); note != "" {
		t.Fatalf("first round fired early: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "warm-2"); note != "" {
		t.Fatalf("second round fired early: %q", note)
	}

	a.beginCompactionState(
		1,
		compactionTarget{turnID: turn.ID, turnEpoch: turn.Epoch, sessionEpoch: a.sessionEpoch},
		compactionTriggerOversize,
		continuationPlan{kind: compactionResumeMainLLM, turnID: turn.ID, turnEpoch: turn.Epoch, agentErrSourceID: "main"},
		0,
		nil,
	)
	t.Cleanup(a.resetCompactionState)
	a.handleCompactionOversizeSuspend(Event{
		Type:   EventCompactionOversizeSuspend,
		TurnID: turn.ID,
		Payload: &pendingMainLLMCall{
			continuation:      compactionResumeMainLLM,
			turnID:            turn.ID,
			turnEpoch:         turn.Epoch,
			sessionEpoch:      a.sessionEpoch,
			agentErrSourceID:  "main",
			oversizeSuspended: true,
		},
	})
	if a.turn != turn {
		t.Fatal("oversize suspend did not stay on the active turn")
	}

	if note := mainJobListRound(t, a, turn, "fresh-1"); note != "" {
		t.Fatalf("oversize suspend did not break the run: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "fresh-2"); note != "" {
		t.Fatalf("third round after oversize suspend fired early: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "fresh-3"); !strings.Contains(note, "Stop polling job_list") {
		t.Fatalf("expected note after three fresh rounds, got %q", note)
	}
}

func TestJobListNoteMainForcedRecoveryDoesNotBreakRun(t *testing.T) {
	a, turn := newMainJobListRoundTestAgent(t)
	if note := mainJobListRound(t, a, turn, "warm-1"); note != "" {
		t.Fatalf("first round fired early: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "warm-2"); note != "" {
		t.Fatalf("second round fired early: %q", note)
	}

	turn.InLengthRecovery = true
	a.handleAgentError(Event{
		Type:    EventAgentError,
		TurnID:  turn.ID,
		Payload: &llm.RoutingInvalidatedError{StartedGeneration: 1, CurrentGeneration: 2},
	})
	turn.InLengthRecovery = false

	if note := mainJobListRound(t, a, turn, "fresh-3"); !strings.Contains(note, "Stop polling job_list") {
		t.Fatalf("forced-shape recovery broke the run: %q", note)
	}
}

func primeSubJobListEmptyRounds(t *testing.T, sub *SubAgent) {
	t.Helper()
	for _, id := range []string{"warm-1", "warm-2"} {
		call := []message.ToolCall{{ID: id, Name: tools.NameJobList, Args: json.RawMessage(`{}`)}}
		sub.turn.Efficiency.Dispatch(call, false)
		if note := sub.turn.Efficiency.NoteJobListResult(id, true); note != "" {
			t.Fatalf("warm round %s fired early: %q", id, note)
		}
	}
}

func TestJobListNoteSubRoutingInvalidatedRecoveryBreaksRun(t *testing.T) {
	parent, sub := newSubJobListRoundTestAgent(t)
	primeSubJobListEmptyRounds(t, sub)

	parent.sessionExecutionGate().Freeze()
	sub.handleLLMResponse(&llmResult{
		turnID: sub.turn.ID,
		err:    &llm.RoutingInvalidatedError{StartedGeneration: 1, CurrentGeneration: 2},
	})
	if err := parent.sessionExecutionGate().Resume(); err != nil {
		t.Fatalf("resume session gate: %v", err)
	}

	if note := subJobListRound(t, sub, "fresh-1"); note != "" {
		t.Fatalf("routing invalidation recovery did not break the run: %q", note)
	}
	if note := subJobListRound(t, sub, "fresh-2"); note != "" {
		t.Fatalf("third round after routing invalidation recovery fired early: %q", note)
	}
	if note := subJobListRound(t, sub, "fresh-3"); !strings.Contains(note, "Stop polling job_list") {
		t.Fatalf("expected note after three fresh rounds, got %q", note)
	}
}

func TestJobListNoteSubTransportRecoveryBreaksRun(t *testing.T) {
	parent, sub := newSubJobListRoundTestAgent(t)
	primeSubJobListEmptyRounds(t, sub)

	parent.sessionExecutionGate().Freeze()
	sub.handleLLMResponse(&llmResult{
		turnID: sub.turn.ID,
		err:    &llm.InterruptedResponseError{},
	})
	if err := parent.sessionExecutionGate().Resume(); err != nil {
		t.Fatalf("resume session gate: %v", err)
	}

	if note := subJobListRound(t, sub, "fresh-1"); note != "" {
		t.Fatalf("transport recovery did not break the run: %q", note)
	}
	if note := subJobListRound(t, sub, "fresh-2"); note != "" {
		t.Fatalf("third round after transport recovery fired early: %q", note)
	}
	if note := subJobListRound(t, sub, "fresh-3"); !strings.Contains(note, "Stop polling job_list") {
		t.Fatalf("expected note after three fresh rounds, got %q", note)
	}
}

func TestJobListNoteMainDriftPseudoJobListCountsDispatchedRound(t *testing.T) {
	a, turn := newMainJobListRoundTestAgent(t)
	enableMainJobListThinkingCompat(a)
	if note := mainJobListRound(t, a, turn, "warm-1"); note != "" {
		t.Fatalf("first round fired early: %q", note)
	}

	reasoning := thinkingPseudoReasoning(thinkingPseudoCall(tools.NameJobList, 0, "{}"))
	parsed := parseThinkingToolcalls(reasoning)
	if len(parsed) != 1 {
		t.Fatalf("parsed pseudo calls = %d, want 1", len(parsed))
	}
	a.handleLLMResponse(Event{
		Type:   EventLLMResponse,
		TurnID: turn.ID,
		Payload: &LLMResponsePayload{
			ReasoningContent:          reasoning,
			StopReason:                "stop",
			ThinkingToolcallMarkerHit: true,
		},
	})
	if note := turn.Efficiency.NoteJobListResult(parsed[0].ID, true); note != "" {
		t.Fatalf("pseudo job_list round fired early: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "fresh-3"); !strings.Contains(note, "Stop polling job_list") {
		t.Fatalf("pseudo job_list round did not continue the run: %q", note)
	}
}

func TestJobListNoteMainDriftPseudoMixedBreaksRun(t *testing.T) {
	a, turn := newMainJobListRoundTestAgent(t)
	enableMainJobListThinkingCompat(a)
	if note := mainJobListRound(t, a, turn, "warm-1"); note != "" {
		t.Fatalf("first round fired early: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "warm-2"); note != "" {
		t.Fatalf("second round fired early: %q", note)
	}

	reasoning := thinkingPseudoReasoning(
		thinkingPseudoCall(tools.NameJobList, 0, "{}"),
		thinkingPseudoCall(tools.NameJobList, 1, "{}"),
	)
	parsed := parseThinkingToolcalls(reasoning)
	if len(parsed) != 2 {
		t.Fatalf("parsed pseudo calls = %d, want 2", len(parsed))
	}
	a.handleLLMResponse(Event{
		Type:   EventLLMResponse,
		TurnID: turn.ID,
		Payload: &LLMResponsePayload{
			ReasoningContent:          reasoning,
			StopReason:                "stop",
			ThinkingToolcallMarkerHit: true,
		},
	})
	if note := turn.Efficiency.NoteJobListResult(parsed[0].ID, true); note != "" {
		t.Fatalf("mixed pseudo round must not continue the job_list run: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "fresh-1"); note != "" {
		t.Fatalf("mixed pseudo round did not break the run: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "fresh-2"); note != "" {
		t.Fatalf("third round after mixed pseudo fired early: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "fresh-3"); !strings.Contains(note, "Stop polling job_list") {
		t.Fatalf("expected note after three fresh rounds, got %q", note)
	}
}

func TestJobListNoteMainDriftPseudoForcedDoesNotBreakRun(t *testing.T) {
	a, turn := newMainJobListRoundTestAgent(t)
	enableMainJobListThinkingCompat(a)
	if note := mainJobListRound(t, a, turn, "warm-1"); note != "" {
		t.Fatalf("first round fired early: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "warm-2"); note != "" {
		t.Fatalf("second round fired early: %q", note)
	}

	reasoning := thinkingPseudoReasoning(thinkingPseudoCall(tools.NameJobList, 0, "{}"))
	parsed := parseThinkingToolcalls(reasoning)
	if len(parsed) != 1 {
		t.Fatalf("parsed pseudo calls = %d, want 1", len(parsed))
	}
	turn.InLengthRecovery = true
	a.handleLLMResponse(Event{
		Type:   EventLLMResponse,
		TurnID: turn.ID,
		Payload: &LLMResponsePayload{
			ReasoningContent:          reasoning,
			StopReason:                "stop",
			ThinkingToolcallMarkerHit: true,
		},
	})
	if note := turn.Efficiency.NoteJobListResult(parsed[0].ID, true); note != "" {
		t.Fatalf("forced pseudo job_list round fired early: %q", note)
	}
	if note := mainJobListRound(t, a, turn, "fresh-3"); !strings.Contains(note, "Stop polling job_list") {
		t.Fatalf("forced pseudo job_list round broke the run: %q", note)
	}
}

func TestJobListNoteSubDriftPseudoJobListCountsDispatchedRound(t *testing.T) {
	_, sub := newSubJobListRoundTestAgent(t)
	enableSubJobListThinkingCompat(sub)
	if note := subJobListRound(t, sub, "warm-1"); note != "" {
		t.Fatalf("first round fired early: %q", note)
	}

	reasoning := thinkingPseudoReasoning(thinkingPseudoCall(tools.NameJobList, 0, "{}"))
	parsed := parseThinkingToolcalls(reasoning)
	if len(parsed) != 1 {
		t.Fatalf("parsed pseudo calls = %d, want 1", len(parsed))
	}
	sub.handleLLMResponse(&llmResult{
		turnID: sub.turn.ID,
		resp: &message.Response{
			ReasoningContent:          reasoning,
			StopReason:                "stop",
			ThinkingToolcallMarkerHit: true,
		},
	})
	if note := sub.turn.Efficiency.NoteJobListResult(parsed[0].ID, true); note != "" {
		t.Fatalf("pseudo job_list round fired early: %q", note)
	}
	if note := subJobListRound(t, sub, "fresh-3"); !strings.Contains(note, "Stop polling job_list") {
		t.Fatalf("pseudo job_list round did not continue the run: %q", note)
	}
}

func TestJobListNoteSubDriftPseudoMixedBreaksRun(t *testing.T) {
	_, sub := newSubJobListRoundTestAgent(t)
	enableSubJobListThinkingCompat(sub)
	if note := subJobListRound(t, sub, "warm-1"); note != "" {
		t.Fatalf("first round fired early: %q", note)
	}
	if note := subJobListRound(t, sub, "warm-2"); note != "" {
		t.Fatalf("second round fired early: %q", note)
	}

	reasoning := thinkingPseudoReasoning(
		thinkingPseudoCall(tools.NameJobList, 0, "{}"),
		thinkingPseudoCall(tools.NameComplete, 1, `{"summary":"done"}`),
	)
	parsed := parseThinkingToolcalls(reasoning)
	if len(parsed) != 2 {
		t.Fatalf("parsed pseudo calls = %d, want 2", len(parsed))
	}
	sub.handleLLMResponse(&llmResult{
		turnID: sub.turn.ID,
		resp: &message.Response{
			ReasoningContent:          reasoning,
			StopReason:                "stop",
			ThinkingToolcallMarkerHit: true,
		},
	})
	if note := sub.turn.Efficiency.NoteJobListResult(parsed[0].ID, true); note != "" {
		t.Fatalf("mixed pseudo round must not continue the job_list run: %q", note)
	}
	if note := subJobListRound(t, sub, "fresh-1"); note != "" {
		t.Fatalf("mixed pseudo round did not break the run: %q", note)
	}
	if note := subJobListRound(t, sub, "fresh-2"); note != "" {
		t.Fatalf("third round after mixed pseudo fired early: %q", note)
	}
	if note := subJobListRound(t, sub, "fresh-3"); !strings.Contains(note, "Stop polling job_list") {
		t.Fatalf("expected note after three fresh rounds, got %q", note)
	}
}

func TestJobListNoteSubMixedControlRoundBreaksRun(t *testing.T) {
	_, sub := newSubJobListRoundTestAgent(t)
	if note := subJobListRound(t, sub, "warm-1"); note != "" {
		t.Fatalf("first round fired early: %q", note)
	}
	if note := subJobListRound(t, sub, "warm-2"); note != "" {
		t.Fatalf("second round fired early: %q", note)
	}

	sub.handleLLMResponse(&llmResult{
		turnID: sub.turn.ID,
		resp: &message.Response{
			ToolCalls: convertCalls([]messageToolCall{
				mustJSONToolCall(t, "mixed", tools.NameJobList, map[string]any{}),
				mustJSONToolCall(t, "complete-mix", tools.NameComplete, map[string]any{"summary": "done"}),
			}),
		},
	})
	if note := sub.turn.Efficiency.NoteJobListResult("mixed", true); note != "" {
		t.Fatalf("mixed control round must not continue the job_list run: %q", note)
	}
	if note := subJobListRound(t, sub, "fresh-1"); note != "" {
		t.Fatalf("mixed control round did not break the run: %q", note)
	}
	if note := subJobListRound(t, sub, "fresh-2"); note != "" {
		t.Fatalf("third round after mixed control round fired early: %q", note)
	}
	if note := subJobListRound(t, sub, "fresh-3"); !strings.Contains(note, "Stop polling job_list") {
		t.Fatalf("expected note after three fresh rounds, got %q", note)
	}
}

func TestJobListNoteSubPlainTextIdleNudgeBreaksRun(t *testing.T) {
	_, sub := newSubJobListRoundTestAgent(t)
	if note := subJobListRound(t, sub, "warm-1"); note != "" {
		t.Fatalf("first round fired early: %q", note)
	}
	if note := subJobListRound(t, sub, "warm-2"); note != "" {
		t.Fatalf("second round fired early: %q", note)
	}

	sub.turn.SubAgentIdleNudgeCount = maxSubAgentIdleNudges
	sub.handleLLMResponse(&llmResult{
		turnID: sub.turn.ID,
		resp:   &message.Response{Content: "still checking"},
	})

	if note := subJobListRound(t, sub, "fresh-1"); note != "" {
		t.Fatalf("plain-text round did not break the run: %q", note)
	}
	if note := subJobListRound(t, sub, "fresh-2"); note != "" {
		t.Fatalf("third round after plain text fired early: %q", note)
	}
	if note := subJobListRound(t, sub, "fresh-3"); !strings.Contains(note, "Stop polling job_list") {
		t.Fatalf("expected note after three fresh rounds, got %q", note)
	}
}

func TestJobListNoteSubControlOnlyRoundBreaksRun(t *testing.T) {
	_, sub := newSubJobListRoundTestAgent(t)
	if note := subJobListRound(t, sub, "warm-1"); note != "" {
		t.Fatalf("first round fired early: %q", note)
	}
	if note := subJobListRound(t, sub, "warm-2"); note != "" {
		t.Fatalf("second round fired early: %q", note)
	}

	sub.handleLLMResponse(&llmResult{
		turnID: sub.turn.ID,
		resp: &message.Response{
			ToolCalls: convertCalls([]messageToolCall{
				mustJSONToolCall(t, "complete-only", tools.NameComplete, map[string]any{"summary": "done"}),
			}),
		},
	})

	if note := subJobListRound(t, sub, "fresh-1"); note != "" {
		t.Fatalf("control-only round did not break the run: %q", note)
	}
	if note := subJobListRound(t, sub, "fresh-2"); note != "" {
		t.Fatalf("third round after control-only reply fired early: %q", note)
	}
	if note := subJobListRound(t, sub, "fresh-3"); !strings.Contains(note, "Stop polling job_list") {
		t.Fatalf("expected note after three fresh rounds, got %q", note)
	}
}

func TestJobListNoteSubBarrierFailureRoundBreaksRun(t *testing.T) {
	parent, sub := newSubJobListRoundTestAgent(t)
	healthy := recovery.NewRecoveryManager(t.TempDir())
	parent.installRecoveryManager(healthy)
	sub.sessionEpoch = parent.recoverySessionEpoch()
	t.Cleanup(func() { _ = healthy.Close() })

	if note := subJobListRound(t, sub, "warm-1"); note != "" {
		t.Fatalf("first round fired early: %q", note)
	}
	if note := subJobListRound(t, sub, "warm-2"); note != "" {
		t.Fatalf("second round fired early: %q", note)
	}

	previous := parent.installRecoveryManager(newBrokenPathRecoveryManager(t))
	if previous != nil && previous.manager != nil {
		_ = previous.manager.Close()
	}
	sub.handleLLMResponse(&llmResult{
		turnID: sub.turn.ID,
		resp: &message.Response{
			ToolCalls: convertCalls([]messageToolCall{mustJSONToolCall(t, "blocked", tools.NameJobList, map[string]any{})}),
		},
	})
	if sub.turn.BarrierFailureRounds != 1 {
		t.Fatalf("BarrierFailureRounds = %d, want 1", sub.turn.BarrierFailureRounds)
	}

	recovered := recovery.NewRecoveryManager(t.TempDir())
	if previous = parent.installRecoveryManager(recovered); previous != nil && previous.manager != nil {
		_ = previous.manager.Close()
	}
	t.Cleanup(func() { _ = recovered.Close() })

	if note := subJobListRound(t, sub, "fresh-1"); note != "" {
		t.Fatalf("barrier failure round did not break the run: %q", note)
	}
	if note := subJobListRound(t, sub, "fresh-2"); note != "" {
		t.Fatalf("third round after barrier failure fired early: %q", note)
	}
	if note := subJobListRound(t, sub, "fresh-3"); !strings.Contains(note, "Stop polling job_list") {
		t.Fatalf("expected note after three fresh rounds, got %q", note)
	}
}
