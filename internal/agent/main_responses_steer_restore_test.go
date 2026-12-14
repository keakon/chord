package agent

import (
	"testing"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
)

func TestReconcileResponsesSteerJournalPending(t *testing.T) {
	manager := recovery.NewRecoveryManager(t.TempDir())
	defer manager.Close()
	rec := responsesSteerRestoreTestRecord("op", recovery.ResponsesSteerJournalStateQueuedLocal, "adjust")
	for _, state := range []string{rec.State, recovery.ResponsesSteerJournalStateIntentSynced,
		recovery.ResponsesSteerJournalStateWritten, recovery.ResponsesSteerJournalStateAccepted,
		recovery.ResponsesSteerJournalStatePending} {
		rec.State = state
		if state == recovery.ResponsesSteerJournalStateAccepted {
			rec.SteerID = "s1"
		}
		if state == recovery.ResponsesSteerJournalStatePending {
			rec.RequiredInput = []recovery.ResponsesSteerRequiredInput{{Type: "function_call_output", CallID: "call"}}
		}
		if _, err := manager.AppendResponsesSteerRecord(rec); err != nil {
			t.Fatal(err)
		}
		rec.Input = ""
	}
	for range 2 {
		records, msgs, unknown, err := reconcileResponsesSteerJournal(manager, mustLoadResponsesSteerJournal(t, manager), nil)
		if err != nil || len(msgs) != 0 || unknown != 1 || len(records) != 1 || records[0].Input != "adjust" {
			t.Fatalf("recovered %v, messages %v, unknown %d, err %v", records, msgs, unknown, err)
		}
	}
}

func TestReconcileResponsesSteerJournalMarksSentOperationsUnknown(t *testing.T) {
	manager := recovery.NewRecoveryManager(t.TempDir())
	defer manager.Close()
	record := responsesSteerRestoreTestRecord("op-1", recovery.ResponsesSteerJournalStateQueuedLocal, "adjust the current response")
	if _, err := manager.AppendResponsesSteerRecord(record); err != nil {
		t.Fatalf("append queued record: %v", err)
	}
	record.State = recovery.ResponsesSteerJournalStateIntentSynced
	record.Input = ""
	if _, err := manager.AppendResponsesSteerRecord(record); err != nil {
		t.Fatalf("append intent record: %v", err)
	}
	records, msgs, unknown, err := reconcileResponsesSteerJournal(manager, mustLoadResponsesSteerJournal(t, manager), nil)
	if err != nil {
		t.Fatalf("reconcileResponsesSteerJournal: %v", err)
	}
	if unknown != 1 || len(records) != 1 || len(msgs) != 0 || records[0].State != recovery.ResponsesSteerJournalStateOutcomeUnknown || records[0].Input != "adjust the current response" {
		t.Fatalf("reconciled records = %+v, unknown = %d", records, unknown)
	}
}

func TestReconcileResponsesSteerJournalPreservesQueuedInputAsNotSent(t *testing.T) {
	manager := recovery.NewRecoveryManager(t.TempDir())
	defer manager.Close()
	record := responsesSteerRestoreTestRecord("op-unsent", recovery.ResponsesSteerJournalStateQueuedLocal, "continue with the remaining items")
	if _, err := manager.AppendResponsesSteerRecord(record); err != nil {
		t.Fatalf("append queued record: %v", err)
	}

	records, messages, unknown, err := reconcileResponsesSteerJournal(manager, mustLoadResponsesSteerJournal(t, manager), nil)
	if err != nil {
		t.Fatalf("reconcileResponsesSteerJournal: %v", err)
	}
	if unknown != 0 || len(messages) != 0 || len(records) != 1 ||
		records[0].State != recovery.ResponsesSteerJournalStateNotSent ||
		records[0].Input != "continue with the remaining items" {
		t.Fatalf("reconciled records = %+v, messages=%+v, unknown=%d", records, messages, unknown)
	}

	records, messages, unknown, err = reconcileResponsesSteerJournal(manager, mustLoadResponsesSteerJournal(t, manager), nil)
	if err != nil {
		t.Fatalf("reconcileResponsesSteerJournal a second time: %v", err)
	}
	if unknown != 0 || len(messages) != 0 || len(records) != 1 ||
		records[0].State != recovery.ResponsesSteerJournalStateNotSent ||
		records[0].Input != "continue with the remaining items" {
		t.Fatalf("second reconciliation = %+v, messages=%+v, unknown=%d", records, messages, unknown)
	}
}

func TestReconcileResponsesSteerJournalPreservesFailedInput(t *testing.T) {
	manager := recovery.NewRecoveryManager(t.TempDir())
	defer manager.Close()
	record := responsesSteerRestoreTestRecord("op-failed", recovery.ResponsesSteerJournalStateQueuedLocal, "revise with a concise summary")
	if _, err := manager.AppendResponsesSteerRecord(record); err != nil {
		t.Fatalf("append queued record: %v", err)
	}
	for _, state := range []string{
		recovery.ResponsesSteerJournalStateIntentSynced,
		recovery.ResponsesSteerJournalStateWritten,
		recovery.ResponsesSteerJournalStateFailed,
	} {
		record.State = state
		record.Input = ""
		if state == recovery.ResponsesSteerJournalStateFailed {
			record.ErrorCode = "invalid_input"
		}
		if _, err := manager.AppendResponsesSteerRecord(record); err != nil {
			t.Fatalf("append state %q: %v", state, err)
		}
	}

	records, messages, unknown, err := reconcileResponsesSteerJournal(manager, mustLoadResponsesSteerJournal(t, manager), nil)
	if err != nil {
		t.Fatalf("reconcileResponsesSteerJournal: %v", err)
	}
	if unknown != 0 || len(messages) != 0 || len(records) != 1 ||
		records[0].State != recovery.ResponsesSteerJournalStateFailed ||
		records[0].Input != "revise with a concise summary" ||
		records[0].ErrorCode != "invalid_input" {
		t.Fatalf("reconciled records = %+v, messages=%+v, unknown=%d", records, messages, unknown)
	}
}

func TestReconcileResponsesSteerJournalDoesNotReplayUnknownCreateOrContinuation(t *testing.T) {
	for _, kind := range []string{
		recovery.ResponsesSteerJournalKindCreate,
		recovery.ResponsesSteerJournalKindContinuation,
	} {
		t.Run(kind, func(t *testing.T) {
			manager := recovery.NewRecoveryManager(t.TempDir())
			defer manager.Close()
			record := recovery.ResponsesSteerJournalRecord{
				OperationID:  "op-" + kind,
				Kind:         kind,
				State:        recovery.ResponsesSteerJournalStateIntentSynced,
				AgentID:      "main",
				TurnID:       1,
				SessionEpoch: 1,
				ConnectionID: "connection-1",
				Lane:         "default",
			}
			if kind == recovery.ResponsesSteerJournalKindContinuation {
				record.ParentResponseID = "response-parent"
			}
			for _, state := range []string{
				recovery.ResponsesSteerJournalStateIntentSynced,
				recovery.ResponsesSteerJournalStateWritten,
			} {
				record.State = state
				if _, err := manager.AppendResponsesSteerRecord(record); err != nil {
					t.Fatalf("append operation state %q: %v", state, err)
				}
			}
			record.State = recovery.ResponsesSteerJournalStateAccepted
			record.SuccessorResponseID = "response-successor"
			if _, err := manager.AppendResponsesSteerRecord(record); err != nil {
				t.Fatalf("append accepted operation: %v", err)
			}

			records, messages, unknown, err := reconcileResponsesSteerJournal(manager, mustLoadResponsesSteerJournal(t, manager), nil)
			if err != nil {
				t.Fatalf("reconcile operation: %v", err)
			}
			if unknown != 1 || len(records) != 1 ||
				records[0].Kind != kind ||
				records[0].State != recovery.ResponsesSteerJournalStateOutcomeUnknown ||
				len(messages) != 0 {
				t.Fatalf("reconciled operation = %+v, messages=%+v, unknown=%d", records, messages, unknown)
			}

			records, messages, unknown, err = reconcileResponsesSteerJournal(manager, mustLoadResponsesSteerJournal(t, manager), messages)
			if err != nil {
				t.Fatalf("reconcile operation a second time: %v", err)
			}
			if unknown != 1 || len(messages) != 0 || records[0].State != recovery.ResponsesSteerJournalStateOutcomeUnknown {
				t.Fatalf("second reconciliation = %+v, messages=%+v, unknown=%d", records, messages, unknown)
			}
		})
	}
}

func TestReconcileResponsesSteerJournalCommitsAppliedTranscript(t *testing.T) {
	manager := recovery.NewRecoveryManager(t.TempDir())
	defer manager.Close()
	record := responsesSteerRestoreTestRecord("op-1", recovery.ResponsesSteerJournalStateQueuedLocal, "adjust the current response")
	for _, state := range []string{
		recovery.ResponsesSteerJournalStateQueuedLocal,
		recovery.ResponsesSteerJournalStateIntentSynced,
		recovery.ResponsesSteerJournalStateWritten,
		recovery.ResponsesSteerJournalStateAccepted,
		recovery.ResponsesSteerJournalStateApplied,
	} {
		record.State = state
		if state != recovery.ResponsesSteerJournalStateQueuedLocal {
			record.Input = ""
		}
		if state == recovery.ResponsesSteerJournalStateAccepted {
			record.SteerID = "steer-1"
		}
		if state == recovery.ResponsesSteerJournalStateApplied {
			record.SuccessorResponseID = "response-2"
		}
		if _, err := manager.AppendResponsesSteerRecord(record); err != nil {
			t.Fatalf("append state %q: %v", state, err)
		}
	}
	msgs := []message.Message{
		{Role: message.RoleAssistant, ResponsesProviderResponseID: "response-1"},
		{Role: message.RoleUser, Content: "adjust the current response", ResponsesSteerOperationID: "op-1"},
		{Role: message.RoleAssistant, ResponsesProviderResponseID: "response-2"},
	}
	records, reconciledMessages, unknown, err := reconcileResponsesSteerJournal(manager, mustLoadResponsesSteerJournal(t, manager), msgs)
	if err != nil {
		t.Fatalf("reconcileResponsesSteerJournal: %v", err)
	}
	if unknown != 0 || len(records) != 1 || len(reconciledMessages) != 3 || records[0].State != recovery.ResponsesSteerJournalStateHistoryCommitted || records[0].Input != "adjust the current response" {
		t.Fatalf("reconciled records = %+v, unknown = %d", records, unknown)
	}
}

func TestReconcileResponsesSteerJournalRestoresAppliedInputAfterParent(t *testing.T) {
	manager := recovery.NewRecoveryManager(t.TempDir())
	defer manager.Close()
	record := responsesSteerRestoreTestRecord("op-1", recovery.ResponsesSteerJournalStateApplied, "adjust the current response")
	for _, state := range []string{
		recovery.ResponsesSteerJournalStateQueuedLocal,
		recovery.ResponsesSteerJournalStateIntentSynced,
		recovery.ResponsesSteerJournalStateWritten,
		recovery.ResponsesSteerJournalStateAccepted,
		recovery.ResponsesSteerJournalStateApplied,
	} {
		record.State = state
		if state != recovery.ResponsesSteerJournalStateQueuedLocal {
			record.Input = ""
		}
		if state == recovery.ResponsesSteerJournalStateAccepted {
			record.SteerID = "steer-1"
		}
		if state == recovery.ResponsesSteerJournalStateApplied {
			record.SuccessorResponseID = "response-2"
		}
		if _, err := manager.AppendResponsesSteerRecord(record); err != nil {
			t.Fatalf("append state %q: %v", state, err)
		}
	}
	parent := message.Message{Role: message.RoleAssistant, ResponsesProviderResponseID: "response-1"}
	records, msgs, unknown, err := reconcileResponsesSteerJournal(manager, mustLoadResponsesSteerJournal(t, manager), []message.Message{parent})
	if err != nil {
		t.Fatalf("reconcileResponsesSteerJournal: %v", err)
	}
	if unknown != 0 || len(records) != 1 || records[0].State != recovery.ResponsesSteerJournalStateHistoryCommitted ||
		len(msgs) != 2 || msgs[1].ResponsesSteerOperationID != "op-1" || msgs[1].Content != "adjust the current response" {
		t.Fatalf("reconciled records/messages = %+v / %+v, unknown = %d", records, msgs, unknown)
	}
}

func TestReconcileResponsesSteerJournalRejectsMissingAppliedMessage(t *testing.T) {
	manager := recovery.NewRecoveryManager(t.TempDir())
	defer manager.Close()
	record := responsesSteerRestoreTestRecord("op-1", recovery.ResponsesSteerJournalStateQueuedLocal, "adjust the current response")
	for _, state := range []string{
		recovery.ResponsesSteerJournalStateQueuedLocal,
		recovery.ResponsesSteerJournalStateIntentSynced,
		recovery.ResponsesSteerJournalStateWritten,
		recovery.ResponsesSteerJournalStateAccepted,
		recovery.ResponsesSteerJournalStateApplied,
	} {
		record.State = state
		if state != recovery.ResponsesSteerJournalStateQueuedLocal {
			record.Input = ""
		}
		if state == recovery.ResponsesSteerJournalStateAccepted {
			record.SteerID = "steer-1"
		}
		if state == recovery.ResponsesSteerJournalStateApplied {
			record.SuccessorResponseID = "response-2"
		}
		if _, err := manager.AppendResponsesSteerRecord(record); err != nil {
			t.Fatalf("append state %q: %v", state, err)
		}
	}
	records, msgs, unknown, err := reconcileResponsesSteerJournal(manager, mustLoadResponsesSteerJournal(t, manager), nil)
	if err == nil || records != nil || msgs != nil || unknown != 0 {
		t.Fatalf("reconcileResponsesSteerJournal = %+v, %+v, %d, %v; want fail-closed error", records, msgs, unknown, err)
	}
}

func responsesSteerRestoreTestRecord(operationID, state, input string) recovery.ResponsesSteerJournalRecord {
	return recovery.ResponsesSteerJournalRecord{
		OperationID:      operationID,
		Kind:             recovery.ResponsesSteerJournalKindSteer,
		State:            state,
		AgentID:          "main",
		TurnID:           1,
		SessionEpoch:     1,
		ConnectionID:     "connection-1",
		Lane:             "default",
		ParentResponseID: "response-1",
		Input:            input,
	}
}

func mustLoadResponsesSteerJournal(t *testing.T, manager *recovery.RecoveryManager) []recovery.ResponsesSteerJournalRecord {
	t.Helper()
	records, err := manager.LoadResponsesSteerJournal()
	if err != nil {
		t.Fatalf("LoadResponsesSteerJournal: %v", err)
	}
	return records
}
