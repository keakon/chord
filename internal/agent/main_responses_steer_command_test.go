package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
)

func TestResponsesSteerAppliedRetiresQueuedParent(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	manager := recovery.NewRecoveryManager(a.SessionDir())
	a.installRecoveryManager(manager)
	a.newTurn("")
	turn := a.turn
	turn.ResponsesSteer = a.newResponsesSteerSession(turn)
	second := llm.ResponsesSteerSubmission{OperationID: "s2", ParentResponseID: "r0", Input: "second"}
	if _, err := manager.AppendResponsesSteerRecord(steerSubmissionRecord(turn, a.sessionEpoch, second)); err != nil {
		t.Fatal(err)
	}
	turn.responsesSteerQueue = append(turn.responsesSteerQueue, second)
	a.handleResponsesSteerLifecycle(responsesSteerLifecycleResult{
		turnID: turn.ID, session: turn.ResponsesSteer,
		event: llm.ResponsesSteerEvent{Kind: "steer", State: "applied", OperationID: "s1", ParentResponseID: "r0", SuccessorResponseID: "r1"},
	})
	records := mustLoadResponsesSteerJournal(t, manager)
	if len(turn.responsesSteerQueue) != 0 || len(records) != 2 || records[0].Input != second.Input ||
		records[1].State != recovery.ResponsesSteerJournalStateNotSent || records[1].OperationID != second.OperationID {
		t.Fatalf("queued after application = %v, records = %+v", turn.responsesSteerQueue, records)
	}
}

func TestModelDrivenCompactionCommitsAppliedResponsesSteerBeforeBarrier(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	manager := recovery.NewRecoveryManager(a.SessionDir())
	defer manager.Close()
	a.installRecoveryManager(manager)
	a.newTurn("")
	a.turn.ResponsesSteer = a.newResponsesSteerSession(a.turn)
	a.ctxMgr.Append(message.Message{
		Role:    message.RoleUser,
		Content: "original request",
	})
	acceptMainCompactContextAtOpenBatch(t, a)
	a.turn.responsesSteerToolResponseID = "response-1"

	event := llm.ResponsesSteerEvent{
		Kind: "steer", State: "applied", OperationID: "steer-1",
		ParentResponseID: "response-1", SuccessorResponseID: "response-2",
		SteerID: "provider-steer-1", RequestID: "request-1", Input: "retain this instruction",
	}
	record := recovery.ResponsesSteerJournalRecord{
		OperationID: event.OperationID, Kind: recovery.ResponsesSteerJournalKindSteer,
		State: recovery.ResponsesSteerJournalStateQueuedLocal, AgentID: identity.MainAgentID,
		TurnID: a.turn.ID, SessionEpoch: a.sessionEpoch, ConnectionID: a.turn.ResponsesSteer.ConnectionID(),
		Lane: "default", ParentResponseID: event.ParentResponseID,
		Input: event.Input,
	}
	if _, err := manager.AppendResponsesSteerRecord(record); err != nil {
		t.Fatalf("persist queued steer: %v", err)
	}
	for _, state := range []string{
		recovery.ResponsesSteerJournalStateIntentSynced,
		recovery.ResponsesSteerJournalStateWritten,
		recovery.ResponsesSteerJournalStateAccepted,
		recovery.ResponsesSteerJournalStateApplied,
	} {
		record.State = state
		record.Input = ""
		if state == recovery.ResponsesSteerJournalStateAccepted {
			record.SteerID = event.SteerID
		}
		if state == recovery.ResponsesSteerJournalStateApplied {
			record.SuccessorResponseID = event.SuccessorResponseID
		}
		if _, err := manager.AppendResponsesSteerRecord(record); err != nil {
			t.Fatalf("persist steer state %q: %v", state, err)
		}
	}
	a.handleResponsesSteerLifecycle(responsesSteerLifecycleResult{
		turnID: a.turn.ID, session: a.turn.ResponsesSteer, event: event, record: record,
	})

	a.handleToolResult(Event{
		Type: EventToolResult, TurnID: a.turn.ID,
		Payload: &ToolResultPayload{
			CallID: "sibling-read", Name: tools.NameRead, ArgsJSON: `{"path":"README.md"}`,
			Result: "read complete", TurnID: a.turn.ID,
		},
	})

	found := false
	for _, msg := range a.ctxMgr.Snapshot() {
		if msg.ResponsesSteerOperationID == event.OperationID && msg.Role == message.RoleUser &&
			msg.Content == event.Input {
			found = true
		}
	}
	if !found {
		t.Fatal("model-driven compaction barrier started before the applied steer entered the transcript")
	}
	if !a.IsCompactionRunning() {
		t.Fatal("model-driven compaction barrier did not start")
	}
}

func TestReplacingTurnClosesResponsesSteerSession(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	oldTurn := a.turn
	session := llm.NewResponsesSteerSession(context.Background())
	oldTurn.ResponsesSteer = session
	a.newTurn("")
	if oldTurn.Ctx.Err() == nil {
		t.Fatal("replaced turn context was not cancelled")
	}
	if _, err := session.WaitForActiveResponse(context.Background()); err == nil {
		t.Fatal("replaced Responses steer session was not closed")
	}
}

func TestPruneCompletedResponsesSteerCreateKeepsOtherOperations(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	sessionDir := a.SessionDir()
	manager := recovery.NewRecoveryManager(sessionDir)
	a.installRecoveryManager(manager)
	a.newTurn("")
	a.turn.ResponsesSteer = a.newResponsesSteerSession(a.turn)
	owner := a.currentRecoveryOwnership()

	create := responsesSteerRestoreTestRecord("create-1", recovery.ResponsesSteerJournalStateIntentSynced, "")
	create.Kind = recovery.ResponsesSteerJournalKindCreate
	create.ParentResponseID = ""
	create.SuccessorResponseID = "response-1"
	for _, state := range []string{
		recovery.ResponsesSteerJournalStateIntentSynced,
		recovery.ResponsesSteerJournalStateWritten,
		recovery.ResponsesSteerJournalStateAccepted,
		recovery.ResponsesSteerJournalStateCompleted,
	} {
		create.State = state
		if _, err := manager.AppendResponsesSteerRecord(create); err != nil {
			t.Fatalf("append create state %q: %v", state, err)
		}
	}
	steer := responsesSteerRestoreTestRecord("steer-1", recovery.ResponsesSteerJournalStateQueuedLocal, "keep steer input")
	steer.ParentResponseID = "response-1"
	if _, err := manager.AppendResponsesSteerRecord(steer); err != nil {
		t.Fatalf("append steer operation: %v", err)
	}
	notSent := responsesSteerRestoreTestRecord("not-sent", recovery.ResponsesSteerJournalStateQueuedLocal, "keep unsent input")
	notSent.ParentResponseID = "response-1"
	if _, err := manager.AppendResponsesSteerRecord(notSent); err != nil {
		t.Fatalf("append not-sent operation: %v", err)
	}
	msg := message.Message{Role: message.RoleAssistant, ResponsesProviderResponseID: "response-1"}
	if err := manager.PersistMessageDurable(identity.MainAgentID, msg); err != nil {
		t.Fatalf("persist response message: %v", err)
	}
	a.ctxMgr.Append(msg)

	if err := a.pruneCompletedResponsesSteerCreate(owner, "response-1"); err != nil {
		t.Fatalf("prune completed create: %v", err)
	}
	records := mustLoadResponsesSteerJournal(t, manager)
	if len(records) != 2 || records[0].OperationID != "steer-1" || records[0].Input != steer.Input ||
		records[1].OperationID != "not-sent" || records[1].Input != notSent.Input {
		t.Fatalf("records after pruning create = %+v", records)
	}
	if err := manager.Close(); err != nil {
		t.Fatalf("close recovery manager: %v", err)
	}
	reloaded := recovery.NewRecoveryManager(sessionDir)
	defer reloaded.Close()
	records = mustLoadResponsesSteerJournal(t, reloaded)
	if len(records) != 2 {
		t.Fatalf("records after reload = %+v", records)
	}
}

func TestPruneCompletedResponsesSteerCreateWaitsForTranscript(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	manager := recovery.NewRecoveryManager(a.SessionDir())
	defer manager.Close()
	a.installRecoveryManager(manager)
	a.newTurn("")
	a.turn.ResponsesSteer = a.newResponsesSteerSession(a.turn)
	owner := a.currentRecoveryOwnership()
	record := responsesSteerRestoreTestRecord("create-unpersisted", recovery.ResponsesSteerJournalStateIntentSynced, "")
	record.Kind = recovery.ResponsesSteerJournalKindCreate
	record.ParentResponseID = ""
	record.SuccessorResponseID = "response-1"
	for _, state := range []string{
		recovery.ResponsesSteerJournalStateIntentSynced,
		recovery.ResponsesSteerJournalStateWritten,
		recovery.ResponsesSteerJournalStateAccepted,
		recovery.ResponsesSteerJournalStateCompleted,
	} {
		record.State = state
		if _, err := manager.AppendResponsesSteerRecord(record); err != nil {
			t.Fatalf("append create state %q: %v", state, err)
		}
	}
	if err := a.pruneCompletedResponsesSteerCreate(owner, "response-1"); err != nil {
		t.Fatalf("prune completed create before transcript: %v", err)
	}
	records := mustLoadResponsesSteerJournal(t, manager)
	if len(records) != 4 || records[len(records)-1].State != recovery.ResponsesSteerJournalStateCompleted {
		t.Fatalf("completed create was removed before its transcript response: %+v", records)
	}
}

func TestResponsesSteerStatusAndAbandonPersistUnknownResolution(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	manager := recovery.NewRecoveryManager(a.SessionDir())
	a.installRecoveryManager(manager)

	queued := recovery.ResponsesSteerJournalRecord{
		OperationID:      "operation-1",
		Kind:             recovery.ResponsesSteerJournalKindSteer,
		State:            recovery.ResponsesSteerJournalStateQueuedLocal,
		AgentID:          identity.MainAgentID,
		TurnID:           1,
		SessionEpoch:     a.sessionEpoch,
		ConnectionID:     "connection-1",
		Lane:             "default",
		ParentResponseID: "response-1",
		Input:            "continue with the remaining items",
	}
	for _, record := range []recovery.ResponsesSteerJournalRecord{
		queued,
		func() recovery.ResponsesSteerJournalRecord {
			record := queued
			record.State = recovery.ResponsesSteerJournalStateIntentSynced
			record.Input = ""
			return record
		}(),
		func() recovery.ResponsesSteerJournalRecord {
			record := queued
			record.State = recovery.ResponsesSteerJournalStateWritten
			record.Input = ""
			return record
		}(),
		func() recovery.ResponsesSteerJournalRecord {
			record := queued
			record.State = recovery.ResponsesSteerJournalStateOutcomeUnknown
			record.Input = ""
			return record
		}(),
	} {
		if _, err := manager.AppendResponsesSteerRecord(record); err != nil {
			t.Fatalf("append operation state %q: %v", record.State, err)
		}
	}
	unsent := queued
	unsent.OperationID = "operation-unsent"
	unsent.ParentResponseID = "response-2"
	if _, err := manager.AppendResponsesSteerRecord(unsent); err != nil {
		t.Fatalf("append unsent operation: %v", err)
	}
	unsent.State = recovery.ResponsesSteerJournalStateNotSent
	unsent.Input = ""
	if _, err := manager.AppendResponsesSteerRecord(unsent); err != nil {
		t.Fatalf("append not-sent operation: %v", err)
	}
	failed := queued
	failed.OperationID = "operation-failed"
	failed.ParentResponseID = "response-3"
	failedInput := "revise with a concise summary"
	failed.Input = failedInput
	if _, err := manager.AppendResponsesSteerRecord(failed); err != nil {
		t.Fatalf("append failed operation: %v", err)
	}
	for _, state := range []string{
		recovery.ResponsesSteerJournalStateIntentSynced,
		recovery.ResponsesSteerJournalStateWritten,
		recovery.ResponsesSteerJournalStateFailed,
	} {
		failed.State = state
		failed.Input = ""
		if state == recovery.ResponsesSteerJournalStateFailed {
			failed.ErrorCode = "invalid_input"
		}
		if _, err := manager.AppendResponsesSteerRecord(failed); err != nil {
			t.Fatalf("append failed operation state %q: %v", state, err)
		}
	}

	if !a.handleResponsesSteerControlCommand("/steer status", "request-status", false) {
		t.Fatal("/steer status was not handled")
	}
	notSentStatusFound, failedStatusFound := false, false
	for _, event := range drainAgentEvents(a.outputCh) {
		toast, ok := event.(ToastEvent)
		if !ok {
			continue
		}
		if strings.Contains(toast.Message, "operation-unsent: not sent") &&
			strings.Contains(toast.Message, "continue with the remaining items") {
			notSentStatusFound = true
		}
		if strings.Contains(toast.Message, "operation-failed: failed; saved input can be reviewed before resubmitting") &&
			strings.Contains(toast.Message, failedInput) {
			failedStatusFound = true
		}
	}
	if !notSentStatusFound {
		t.Fatal("/steer status did not show the saved, not-sent input")
	}
	if !failedStatusFound {
		t.Fatal("/steer status did not show the saved failed input")
	}
	if !a.handleResponsesSteerControlCommand("/steer abandon operation-1", "request-abandon", false) {
		t.Fatal("/steer abandon was not handled")
	}
	records, err := manager.LoadResponsesSteerJournal()
	if err != nil {
		t.Fatalf("load operation journal: %v", err)
	}
	latest := records[len(records)-1]
	if latest.OperationID != queued.OperationID ||
		latest.State != recovery.ResponsesSteerJournalStateReleased ||
		latest.Resolution != "abandon_wait" {
		t.Fatalf("latest operation record = %+v", latest)
	}
	if latest.Input != "" {
		t.Fatalf("resolution record unexpectedly copied input: %q", latest.Input)
	}
	reconciled, messages, unknown, err := reconcileResponsesSteerJournal(manager, records, nil)
	if err != nil {
		t.Fatalf("reconcile released operation: %v", err)
	}
	if unknown != 0 || len(messages) != 0 || reconciled[len(reconciled)-1].Input != queued.Input {
		t.Fatalf("released operation recovery = %+v, messages=%+v unknown=%d", reconciled, messages, unknown)
	}
}

func TestHandleUserMessageRecognizesSteerCommandInTextContentPart(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	turnCtx, cancel := context.WithCancel(context.Background())
	a.turn = &Turn{ID: 7, Epoch: a.sessionEpoch, Ctx: turnCtx, Cancel: cancel}
	drainAgentEvents(a.outputCh)

	a.handleUserMessage(Event{
		Type: EventUserMessage,
		Payload: acceptedUserMessage{
			RequestID: "request-steer-text-part",
			Content:   "/steer make the answer concise",
			Parts: []message.ContentPart{{
				Type: message.ContentPartText,
				Text: "/steer make the answer concise",
			}},
		},
	})

	for _, event := range drainAgentEvents(a.outputCh) {
		result, ok := event.(InputResultEvent)
		if ok && result.RequestID == "request-steer-text-part" {
			if result.Status != InputRejected || result.Message != "steering was not selected before this response started" {
				t.Fatalf("text-only steer command result = %+v", result)
			}
			return
		}
	}
	t.Fatal("text-only steer command did not reach the active-turn steering check")
}
