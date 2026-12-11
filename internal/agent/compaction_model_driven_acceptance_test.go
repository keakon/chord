package agent

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
)

func acceptMainCompactContextAtOpenBatch(t *testing.T, a *MainAgent) string {
	t.Helper()
	callID, args := testCompactContextCall()
	a.ctxMgr.Append(message.Message{
		Role: message.RoleAssistant,
		ToolCalls: []message.ToolCall{{
			ID:   callID,
			Name: tools.NameCompactContext,
			Args: json.RawMessage(args),
		}},
	})
	a.turn.PendingToolCalls.Store(2)
	a.handleToolResult(Event{
		Type:   EventToolResult,
		TurnID: a.turn.ID,
		Payload: &ToolResultPayload{
			CallID:   callID,
			Name:     tools.NameCompactContext,
			ArgsJSON: args,
			Result:   "raw tool output",
			TurnID:   a.turn.ID,
		},
	})
	if a.turn.PendingToolCalls.Load() != 1 {
		t.Fatalf("pending tool calls = %d, want the batch to remain open", a.turn.PendingToolCalls.Load())
	}
	results := toolResultsForCall(a.ctxMgr.Snapshot(), callID)
	if len(results) != 1 || results[0].ToolStatus != message.ToolStatusSuccess || results[0].Content != requestAcceptedToolResult {
		t.Fatalf("accepted tool result = %+v, want one request-accepted success", results)
	}
	if a.pendingModelDriven == nil {
		t.Fatal("accepted compact_context call did not arm the checkpoint request")
	}
	return callID
}

func TestMainCompactContextAcceptanceIsDurableBeforeApplyAndSurvivesRestore(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.installRecoveryManager(recovery.NewRecoveryManager(a.sessionDir))
	a.newTurn("")
	a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "archived request"})
	callID := acceptMainCompactContextAtOpenBatch(t, a)

	event := awaitToolResultEvent(t, a.Events(), callID)
	if event.Status != message.ToolStatusSuccess || event.Result != requestAcceptedToolResult {
		t.Fatalf("acceptance event = status %q text %q, want request-accepted success", event.Status, event.Result)
	}
	a.flushPersist()
	beforeApply, err := a.recoveryManager().LoadMessages(identity.MainAgentID)
	if err != nil {
		t.Fatalf("load accepted transcript before apply: %v", err)
	}
	if results := toolResultsForCall(beforeApply, callID); len(results) != 1 || results[0].ToolStatus != message.ToolStatusSuccess || results[0].Content != requestAcceptedToolResult {
		t.Fatalf("persisted pre-apply result = %+v, want request-accepted success", results)
	}

	a.transitionModelDrivenProposal(modelDrivenProposalPreparing, "handed to the worker")
	draft := &compactionDraft{
		NewMessages: []message.Message{{
			Role:                  message.RoleUser,
			Content:               "[system] Context checkpoint",
			IsCompactionSummary:   true,
			CompactionSummaryMode: compactionSummaryModeModelDriven,
		}},
		HeadSplit:      1,
		Index:          1,
		AbsHistoryPath: filepath.Join(a.sessionDir, "history-1.md"),
		SummaryMode:    compactionSummaryModeModelDriven,
		PlanID:         1,
		Target:         compactionTarget{sessionEpoch: a.sessionEpoch},
	}
	err = a.applyCompactionDraft(draft)
	if err != nil {
		t.Fatalf("apply model-driven checkpoint: %v", err)
	}
	a.flushPersist()

	restored, err := a.recoveryManager().LoadMessages(identity.MainAgentID)
	if err != nil {
		t.Fatalf("load rewritten transcript: %v", err)
	}
	restored = normalizeRestoredMessages(restored, nil, identity.MainAgentID)
	results := toolResultsForCall(restored, callID)
	if len(results) != 1 || results[0].ToolStatus != message.ToolStatusSuccess || results[0].Content != requestAcceptedToolResult {
		t.Fatalf("restored post-rewrite result = %+v, want the original request-accepted success", results)
	}
}

func TestMainCompactContextSkipDoesNotReplaceAcceptedToolResult(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	callID := acceptMainCompactContextAtOpenBatch(t, a)

	a.settleModelDrivenOutcome(CompactionStatusSkipped, "projected savings too small", nil, 0)

	results := toolResultsForCall(a.ctxMgr.Snapshot(), callID)
	if len(results) != 1 || results[0].ToolStatus != message.ToolStatusSuccess || results[0].Content != requestAcceptedToolResult {
		t.Fatalf("skip replaced the accepted result: %+v", results)
	}
	event := awaitToolResultEvent(t, a.Events(), callID)
	if event.Status != message.ToolStatusSuccess || event.Result != requestAcceptedToolResult {
		t.Fatalf("tool result event = status %q text %q, want request-accepted success", event.Status, event.Result)
	}
}
