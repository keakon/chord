package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

func appendCompactContextCall(t *testing.T, a *MainAgent, callID string) {
	t.Helper()
	a.ctxMgr.Append(message.Message{
		Role:      message.RoleAssistant,
		ToolCalls: []message.ToolCall{testToolCall(callID, tools.NameCompactContext)},
	})
}

func toolResultsForCall(messages []message.Message, callID string) []message.Message {
	var results []message.Message
	for _, msg := range messages {
		if msg.Role == message.RoleTool && msg.ToolCallID == callID {
			results = append(results, msg)
		}
	}
	return results
}

func awaitToolResultEvent(t *testing.T, events <-chan AgentEvent, callID string) ToolResultEvent {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case evt := <-events:
			result, ok := evt.(ToolResultEvent)
			if ok && result.CallID == callID {
				return result
			}
		case <-deadline:
			t.Fatalf("timed out waiting for tool result event call_id=%q", callID)
		}
	}
}

func deferredCompactContextPayload(callID string) *ToolResultPayload {
	return &ToolResultPayload{
		CallID:   callID,
		Name:     tools.NameCompactContext,
		ArgsJSON: "{}",
		Result:   requestAcceptedToolResult,
	}
}

func TestModelDrivenFailedCheckpointDoesNotReplaceAcceptedToolResult(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	callID := acceptMainCompactContextAtOpenBatch(t, a)

	a.settleModelDrivenOutcome(CompactionStatusFailed, "the checkpoint request failed: durable rewrite failed")

	results := toolResultsForCall(a.ctxMgr.Snapshot(), callID)
	if len(results) != 1 || results[0].ToolStatus != message.ToolStatusSuccess || results[0].Content != requestAcceptedToolResult {
		t.Fatalf("failure replaced the accepted tool result: %+v", results)
	}

	event := awaitToolResultEvent(t, a.Events(), callID)
	if event.Status != message.ToolStatusSuccess || event.Result != requestAcceptedToolResult {
		t.Fatalf("tool result event = status %q text %q, want request-accepted success", event.Status, event.Result)
	}
}

func TestModelDrivenTurnEndDoesNotReplaceAcceptedToolResult(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	callID := acceptMainCompactContextAtOpenBatch(t, a)

	a.discardArmedModelDrivenBeforeTurnEnd(modelDrivenTurnEndedBeforeBarrier)

	if a.pendingModelDriven != nil {
		t.Fatal("turn closeout must clear the armed checkpoint")
	}
	results := toolResultsForCall(a.ctxMgr.Snapshot(), callID)
	if len(results) != 1 || results[0].ToolStatus != message.ToolStatusSuccess || results[0].Content != requestAcceptedToolResult {
		t.Fatalf("turn closeout replaced the accepted tool result: %+v", results)
	}
}

func TestModelDrivenLateSettlementCannotReplaceAppliedSuccess(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	callID := acceptMainCompactContextAtOpenBatch(t, a)
	a.transitionModelDrivenProposal(modelDrivenProposalApplied, "durable checkpoint applied")
	a.settleModelDrivenOutcome(CompactionStatusCancelled, "late cancellation")

	results := toolResultsForCall(a.ctxMgr.Snapshot(), callID)
	if len(results) != 1 || results[0].ToolStatus != message.ToolStatusSuccess || results[0].Content != requestAcceptedToolResult {
		t.Fatalf("late settlement changed the terminal result: %+v", results)
	}
}

func TestModelDrivenCloseoutDoesNotDuplicateRecordedResult(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	const callID = "cc-duplicate"
	appendCompactContextCall(t, a, callID)
	a.ctxMgr.Append(message.Message{
		Role:       message.RoleTool,
		ToolCallID: callID,
		Content:    "already settled",
		ToolStatus: message.ToolStatusError,
	})
	handled := a.handleCompletedInterruptedToolResult(
		PendingToolCall{CallID: callID, Name: tools.NameCompactContext, ArgsJSON: "{}"},
		deferredCompactContextPayload(callID),
		message.ToolStatusError,
		"interrupted",
		"not_in_context",
	)

	if handled {
		t.Fatal("a call with an accepted result should not be settled again")
	}
	results := toolResultsForCall(a.ctxMgr.Snapshot(), callID)
	if len(results) != 1 {
		t.Fatalf("tool results for %s = %d, want exactly the pre-existing result", callID, len(results))
	}
	if results[0].ToolStatus != message.ToolStatusError || results[0].Content != "already settled" {
		t.Fatalf("recorded result was replaced: %+v", results[0])
	}
}

func armCompactContextReadyForCloseout(t *testing.T, a *MainAgent, callID string) *ToolResultPayload {
	t.Helper()
	appendCompactContextCall(t, a, callID)
	a.turn.recordPendingToolCall(PendingToolCall{CallID: callID, Name: tools.NameCompactContext, ArgsJSON: "{}"})
	a.turn.PendingToolCalls.Store(1)
	payload := deferredCompactContextPayload(callID)
	payload.Result = requestAcceptedToolResult
	if !a.turn.registerReadyToolResult(callID, payload) {
		t.Fatalf("register ready result for %s", callID)
	}
	return payload
}

func assertOneNonSuccessCheckpointResult(t *testing.T, a *MainAgent, callID string, wantStatus message.ToolResultStatus) {
	t.Helper()
	results := toolResultsForCall(a.ctxMgr.Snapshot(), callID)
	if len(results) != 1 {
		t.Fatalf("tool results for %s = %d, want exactly one", callID, len(results))
	}
	if results[0].ToolStatus != string(wantStatus) {
		t.Fatalf("tool status = %q, want %q", results[0].ToolStatus, wantStatus)
	}
	if results[0].Content == requestAcceptedToolResult {
		t.Fatal("a result not accepted by the event loop must not persist success")
	}
}

func armUnhandledCompactContextReadyResult(t *testing.T, a *MainAgent, callID string) *ToolResultPayload {
	t.Helper()
	appendCompactContextCall(t, a, callID)
	a.turn.recordPendingToolCall(PendingToolCall{CallID: callID, Name: tools.NameCompactContext, ArgsJSON: "{}"})
	a.turn.PendingToolCalls.Store(1)
	payload := deferredCompactContextPayload(callID)
	payload.Result = requestAcceptedToolResult
	if !a.turn.registerReadyToolResult(callID, payload) {
		t.Fatalf("register ready result for %s", callID)
	}
	return payload
}

func TestModelDrivenReplacementSettlesUnhandledAcceptedReadyResultAsNotApplied(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	const callID = "cc-replace-unhandled"
	armUnhandledCompactContextReadyResult(t, a, callID)

	a.interruptCurrentTurnForReplacement()
	a.flushPersist()

	assertOneNonSuccessCheckpointResult(t, a, callID, message.ToolStatusError)
}

func TestModelDrivenLiveCancelSettlesUnhandledAcceptedReadyResultAsCancelled(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	const callID = "cc-cancel-unhandled"
	armUnhandledCompactContextReadyResult(t, a, callID)
	turnID := a.turn.ID

	a.handleTurnCancelled(Event{
		Type:   EventTurnCancelled,
		TurnID: turnID,
		Payload: &TurnCancelledPayload{
			TurnID: turnID,
			Calls:  []PendingToolCall{{CallID: callID, Name: tools.NameCompactContext, ArgsJSON: "{}"}},
		},
	})
	a.flushPersist()

	assertOneNonSuccessCheckpointResult(t, a, callID, message.ToolStatusCancelled)
}

func TestModelDrivenCloseoutPreservesRealCompactContextError(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	const callID = "cc-real-error"
	appendCompactContextCall(t, a, callID)
	a.turn.recordPendingToolCall(PendingToolCall{CallID: callID, Name: tools.NameCompactContext, ArgsJSON: "{}"})
	a.turn.PendingToolCalls.Store(1)
	payload := &ToolResultPayload{
		CallID:   callID,
		Name:     tools.NameCompactContext,
		ArgsJSON: "{}",
		Result:   "Context checkpoint rejected: invalid state_files",
		Error:    errors.New("invalid state_files"),
	}
	if !a.turn.registerReadyToolResult(callID, payload) {
		t.Fatalf("register ready result for %s", callID)
	}

	a.interruptCurrentTurnForReplacement()
	a.flushPersist()

	results := toolResultsForCall(a.ctxMgr.Snapshot(), callID)
	if len(results) != 1 {
		t.Fatalf("tool results for %s = %d, want exactly one", callID, len(results))
	}
	if results[0].ToolStatus != message.ToolStatusError {
		t.Fatalf("tool status = %q, want error", results[0].ToolStatus)
	}
	if !strings.Contains(results[0].Content, "invalid state_files") {
		t.Fatalf("tool result = %q, want the real tool error", results[0].Content)
	}
	if strings.Contains(results[0].Content, "Context checkpoint not applied") {
		t.Fatalf("real tool error was replaced by a not-applied settlement: %q", results[0].Content)
	}
}

func TestModelDrivenReplacementSettlesReadyResultAsNotApplied(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	const callID = "cc-replace-ready"
	armCompactContextReadyForCloseout(t, a, callID)
	a.pendingModelDriven = &modelDrivenCheckpointRequest{ToolCallID: callID}

	a.interruptCurrentTurnForReplacement()
	a.flushPersist()

	assertOneNonSuccessCheckpointResult(t, a, callID, message.ToolStatusError)
}

func TestModelDrivenLiveCancelRunningWorkerSettlesReadyResultAsCancelled(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	const callID = "cc-cancel-running"
	armCompactContextReadyForCloseout(t, a, callID)
	turnID := a.turn.ID
	_, cancel := context.WithCancel(context.Background())
	a.beginCompactionState(
		5,
		compactionTarget{turnID: turnID, turnEpoch: a.turn.Epoch, sessionEpoch: a.sessionEpoch},
		compactionTriggerModelDriven,
		continuationPlan{kind: compactionResumeModelDriven, turnID: turnID, turnEpoch: a.turn.Epoch},
		2,
		cancel,
	)
	t.Cleanup(a.resetCompactionState)

	a.handleTurnCancelled(Event{
		Type:   EventTurnCancelled,
		TurnID: turnID,
		Payload: &TurnCancelledPayload{
			TurnID: turnID,
			Calls:  []PendingToolCall{{CallID: callID, Name: tools.NameCompactContext, ArgsJSON: "{}"}},
		},
	})
	a.flushPersist()

	assertOneNonSuccessCheckpointResult(t, a, callID, message.ToolStatusCancelled)
}

func TestModelDrivenLiveCancelReadyDraftDoesNotPreserveReadySuccess(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	const callID = "cc-cancel-ready-draft"
	armCompactContextReadyForCloseout(t, a, callID)
	turnID := a.turn.ID
	a.beginCompactionState(
		6,
		compactionTarget{turnID: turnID, turnEpoch: a.turn.Epoch, sessionEpoch: a.sessionEpoch},
		compactionTriggerModelDriven,
		continuationPlan{kind: compactionResumeModelDriven, turnID: turnID, turnEpoch: a.turn.Epoch},
		2,
		nil,
	)
	a.compactionState.readyDraft = &compactionDraft{PlanID: 6}
	t.Cleanup(a.resetCompactionState)

	a.handleTurnCancelled(Event{
		Type:   EventTurnCancelled,
		TurnID: turnID,
		Payload: &TurnCancelledPayload{
			TurnID: turnID,
			Calls:  []PendingToolCall{{CallID: callID, Name: tools.NameCompactContext, ArgsJSON: "{}"}},
		},
	})
	a.flushPersist()

	assertOneNonSuccessCheckpointResult(t, a, callID, message.ToolStatusCancelled)
}

func TestModelDrivenTerminalFailureSettlesReadyResultAsError(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	const callID = "cc-failed-ready"
	armCompactContextReadyForCloseout(t, a, callID)

	a.failPendingToolCalls(a.turn, errors.New("provider failed"))
	a.flushPersist()

	assertOneNonSuccessCheckpointResult(t, a, callID, message.ToolStatusError)
}

func TestSubAgentAcceptedCheckpointRecordsResultBeforeApply(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	t.Cleanup(sub.cancel)
	parent.modelDrivenCompactionEnabled.Store(true)
	sub.compactContextRegistered = true
	sub.ctxMgr.RestoreMessages(workerCompactionHistory())
	raw := workerCompactCallJSON(t, "finish the delegated refactor", "run the package tests", nil)
	callID := armWorkerCompactCall(t, sub, raw)

	// Keep the batch open so the accepted call is observed exactly at the
	// acceptance point, before consumePendingModelDrivenCompaction can apply.
	sub.turn.PendingToolCalls.Store(2)
	sub.handleToolResult(&toolResult{
		CallID:   callID,
		Name:     tools.NameCompactContext,
		ArgsJSON: raw,
		Result:   "tool output",
		TurnID:   sub.turn.ID,
	})

	if sub.turn.PendingModelDrivenCompaction == nil {
		t.Fatal("a valid compact_context call must arm the pending checkpoint")
	}
	results := toolResultsForCall(sub.ctxMgr.Snapshot(), callID)
	if len(results) != 1 || results[0].ToolStatus != message.ToolStatusSuccess || results[0].Content != requestAcceptedToolResult {
		t.Fatalf("accepted checkpoint result = %+v, want request-accepted success before apply", results)
	}
	event := awaitToolResultEvent(t, parent.Events(), callID)
	if event.Status != message.ToolStatusSuccess || event.Result != requestAcceptedToolResult {
		t.Fatalf("acceptance event = status %q text %q, want request-accepted success", event.Status, event.Result)
	}
}

func TestSubAgentCancelledCheckpointPreservesAcceptedToolResult(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	t.Cleanup(sub.cancel)
	parent.modelDrivenCompactionEnabled.Store(true)
	sub.compactContextRegistered = true
	messages := workerCompactionHistory()
	sub.ctxMgr.RestoreMessages(messages)
	raw := workerCompactCallJSON(t, "finish the delegated refactor", "run the package tests", nil)
	callID := armWorkerCompactCall(t, sub, raw)
	acceptSubCompactContextAtOpenBatch(sub, callID, raw)

	sub.cancel()
	sub.consumePendingModelDrivenCompaction()

	if sub.turn.PendingModelDrivenCompaction != nil {
		t.Fatal("a cancelled turn must consume the pending checkpoint")
	}
	results := toolResultsForCall(sub.ctxMgr.Snapshot(), callID)
	if len(results) != 1 {
		t.Fatalf("tool results for %s = %d, want exactly one", callID, len(results))
	}
	if results[0].ToolStatus != message.ToolStatusSuccess || results[0].Content != requestAcceptedToolResult {
		t.Fatalf("cancellation replaced the accepted result: %+v", results[0])
	}
	if got := len(sub.ctxMgr.Snapshot()); got != len(messages)+2 {
		t.Fatalf("cancelled checkpoint rewrote history: got %d messages, want %d", got, len(messages)+2)
	}

	event := awaitToolResultEvent(t, parent.Events(), callID)
	if event.Status != message.ToolStatusSuccess || event.Result != requestAcceptedToolResult {
		t.Fatalf("TUI result = status %q text %q, want request-accepted success", event.Status, event.Result)
	}
}

func TestSubAgentCloseoutPreservesRealCompactContextError(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	t.Cleanup(sub.cancel)
	parent.modelDrivenCompactionEnabled.Store(true)
	sub.compactContextRegistered = true
	sub.ctxMgr.RestoreMessages(workerCompactionHistory())
	raw := workerCompactCallJSON(t, "finish the delegated refactor", "run the package tests", nil)
	callID := armWorkerCompactCall(t, sub, raw)
	ready := &toolResult{
		CallID:   callID,
		Name:     tools.NameCompactContext,
		ArgsJSON: raw,
		Result:   "Context checkpoint rejected: invalid state_files",
		Error:    errors.New("invalid state_files"),
	}
	sub.turn.recordPendingToolCall(PendingToolCall{CallID: callID, Name: tools.NameCompactContext, ArgsJSON: raw})
	sub.turn.PendingToolCalls.Store(1)
	if !sub.turn.registerReadyToolResult(callID, ready) {
		t.Fatalf("register ready result for %s", callID)
	}

	sub.drainPendingToolFailureSets(errors.New("worker failed"))

	results := toolResultsForCall(sub.ctxMgr.Snapshot(), callID)
	if len(results) != 1 {
		t.Fatalf("tool results for %s = %d, want exactly one", callID, len(results))
	}
	if results[0].ToolStatus != message.ToolStatusError {
		t.Fatalf("tool status = %q, want error", results[0].ToolStatus)
	}
	if !strings.Contains(results[0].Content, "invalid state_files") {
		t.Fatalf("tool result = %q, want the real tool error", results[0].Content)
	}
	if strings.Contains(results[0].Content, "Context checkpoint not applied") {
		t.Fatalf("real tool error was replaced by a not-applied settlement: %q", results[0].Content)
	}
}

func TestSubAgentTerminalFailureReportsUnacceptedReadyResultAsError(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	t.Cleanup(sub.cancel)
	parent.modelDrivenCompactionEnabled.Store(true)
	sub.compactContextRegistered = true
	sub.ctxMgr.RestoreMessages(workerCompactionHistory())
	raw := workerCompactCallJSON(t, "finish the delegated refactor", "run the package tests", nil)
	callID := armWorkerCompactCall(t, sub, raw)
	ready := &toolResult{CallID: callID, Name: tools.NameCompactContext, ArgsJSON: raw, Result: "Context checkpoint request accepted. No reset has occurred yet."}
	sub.turn.recordPendingToolCall(PendingToolCall{CallID: callID, Name: tools.NameCompactContext, ArgsJSON: raw})
	sub.turn.PendingToolCalls.Store(1)
	if !sub.turn.registerReadyToolResult(callID, ready) {
		t.Fatalf("register ready result for %s", callID)
	}

	sub.drainPendingToolFailureSets(errors.New("worker failed"))

	results := toolResultsForCall(sub.ctxMgr.Snapshot(), callID)
	if len(results) != 1 {
		t.Fatalf("tool results for %s = %d, want exactly one", callID, len(results))
	}
	if results[0].ToolStatus != message.ToolStatusError {
		t.Fatalf("tool status = %q, want error", results[0].ToolStatus)
	}
	if results[0].Content == requestAcceptedToolResult {
		t.Fatal("an unaccepted checkpoint result must not persist request-accepted success")
	}
}

func TestSubAgentTerminalFailureDoesNotReplaceAcceptedResult(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	t.Cleanup(sub.cancel)
	parent.modelDrivenCompactionEnabled.Store(true)
	sub.compactContextRegistered = true
	sub.ctxMgr.RestoreMessages(workerCompactionHistory())
	raw := workerCompactCallJSON(t, "finish the delegated refactor", "run the package tests", nil)
	callID := armWorkerCompactCall(t, sub, raw)
	acceptSubCompactContextAtOpenBatch(sub, callID, raw)

	sub.drainPendingToolFailureSets(errors.New("worker failed"))

	if sub.turn.PendingModelDrivenCompaction != nil {
		t.Fatal("a failed turn must consume the pending checkpoint")
	}
	results := toolResultsForCall(sub.ctxMgr.Snapshot(), callID)
	if len(results) != 1 {
		t.Fatalf("tool results for %s = %d, want exactly one", callID, len(results))
	}
	if results[0].ToolStatus != message.ToolStatusSuccess || results[0].Content != requestAcceptedToolResult {
		t.Fatalf("terminal failure replaced the accepted result: %+v", results[0])
	}
}
