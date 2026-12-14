package recovery

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestResponsesSteerJournalReloadPreservesReserve(t *testing.T) {
	rm, _ := newTestManager(t)
	defer rm.Close()
	rec := responsesSteerJournalTestRecord("op", ResponsesSteerJournalStateQueuedLocal, "input")
	if _, err := rm.AppendResponsesSteerRecord(rec); err != nil {
		t.Fatal(err)
	}
	want := rm.responsesSteerJournalReservedBytes
	for range 2 {
		if _, err := rm.LoadResponsesSteerJournal(); err != nil {
			t.Fatal(err)
		}
		if got := rm.responsesSteerJournalReservedBytes; got != want {
			t.Fatalf("reserved after reload = %d, want %d", got, want)
		}
	}
}

func TestResponsesSteerJournalAppendAndLoad(t *testing.T) {
	rm, dir := newTestManager(t)
	if _, err := rm.AppendResponsesSteerRecord(responsesSteerJournalTestRecord("op-1", ResponsesSteerJournalStateQueuedLocal, "revise the answer")); err != nil {
		t.Fatalf("AppendResponsesSteerRecord: %v", err)
	}
	if _, err := rm.AppendResponsesSteerRecord(responsesSteerJournalTestRecord("op-1", ResponsesSteerJournalStateIntentSynced, "")); err != nil {
		t.Fatalf("AppendResponsesSteerRecord intent: %v", err)
	}
	if _, err := rm.AppendResponsesSteerRecord(responsesSteerJournalTestRecord("op-1", ResponsesSteerJournalStateWritten, "")); err != nil {
		t.Fatalf("AppendResponsesSteerRecord written: %v", err)
	}
	if err := rm.Sync(context.Background()); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if err := rm.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	rm = NewRecoveryManager(dir)
	defer rm.Close()
	got, err := rm.LoadResponsesSteerJournal()
	if err != nil {
		t.Fatalf("LoadResponsesSteerJournal: %v", err)
	}
	if len(got) != 3 || got[0].Sequence != 1 || got[0].Input != "revise the answer" || got[1].Sequence != 2 || got[1].State != ResponsesSteerJournalStateIntentSynced || got[2].Sequence != 3 || got[2].State != ResponsesSteerJournalStateWritten {
		t.Fatalf("journal records = %+v", got)
	}
}

func TestResponsesSteerJournalRepairsPartialTailBeforeAppend(t *testing.T) {
	rm, dir := newTestManager(t)
	if _, err := rm.AppendResponsesSteerRecord(responsesSteerJournalTestRecord("op-1", ResponsesSteerJournalStateQueuedLocal, "revise the answer")); err != nil {
		t.Fatalf("AppendResponsesSteerRecord: %v", err)
	}
	if err := rm.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	path := filepath.Join(dir, ResponsesSteerJournalFilename)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat journal: %v", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	if _, writeErr := f.WriteString(`{"operation_id":"partial`); writeErr != nil {
		f.Close()
		t.Fatalf("append partial record: %v", writeErr)
	}
	if closeErr := f.Close(); closeErr != nil {
		t.Fatalf("close journal: %v", closeErr)
	}

	rm = NewRecoveryManager(dir)
	defer rm.Close()
	got, err := rm.LoadResponsesSteerJournal()
	if err != nil || len(got) != 1 {
		t.Fatalf("LoadResponsesSteerJournal = %+v, %v; want one complete record", got, err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat repaired journal: %v", err)
	}
	if after.Size() != before.Size() {
		t.Fatalf("journal size after tail repair = %d, want %d", after.Size(), before.Size())
	}
	if seq, err := rm.AppendResponsesSteerRecord(responsesSteerJournalTestRecord("op-2", ResponsesSteerJournalStateQueuedLocal, "continue carefully")); err != nil || seq != 2 {
		t.Fatalf("Append after repair = sequence %d, error %v; want sequence 2", seq, err)
	}
}

func TestResponsesSteerJournalRejectsCorruptCompleteLine(t *testing.T) {
	rm, dir := newTestManager(t)
	if err := rm.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	path := filepath.Join(dir, ResponsesSteerJournalFilename)
	if err := os.WriteFile(path, []byte("{not-json}\n"), 0o600); err != nil {
		t.Fatalf("write corrupt journal: %v", err)
	}

	rm = NewRecoveryManager(dir)
	defer rm.Close()
	got, err := rm.LoadResponsesSteerJournal()
	if err == nil || got != nil {
		t.Fatalf("LoadResponsesSteerJournal = %+v, %v; want error and no partial records", got, err)
	}
}

func TestResponsesSteerJournalRejectsOversizedEnvelopeBeforeAppend(t *testing.T) {
	rm, _ := newTestManager(t)
	defer rm.Close()
	rec := responsesSteerJournalTestRecord("op-1", ResponsesSteerJournalStateQueuedLocal, strings.Repeat("x", responsesSteerMaxEnvelopeBytes))
	if _, err := rm.AppendResponsesSteerRecord(rec); err == nil {
		t.Fatal("oversized envelope was appended")
	}
	if seq, err := rm.AppendResponsesSteerRecord(responsesSteerJournalTestRecord("op-2", ResponsesSteerJournalStateQueuedLocal, "small input")); err != nil || seq != 1 {
		t.Fatalf("Append after rejected oversized envelope = sequence %d, error %v; want sequence 1", seq, err)
	}
}

func TestResponsesSteerJournalRetriesDirectorySyncAfterFailure(t *testing.T) {
	rm, _ := newTestManager(t)
	defer rm.Close()
	var calls int
	rm.syncJournalDir = func() error {
		calls++
		if calls == 1 {
			return os.ErrPermission
		}
		return nil
	}
	if _, err := rm.AppendResponsesSteerRecord(responsesSteerJournalTestRecord("op-1", ResponsesSteerJournalStateQueuedLocal, "first input")); err == nil {
		t.Fatal("first append succeeded despite directory sync failure")
	}
	if seq, err := rm.AppendResponsesSteerRecord(responsesSteerJournalTestRecord("op-2", ResponsesSteerJournalStateQueuedLocal, "second input")); err != nil || seq != 2 {
		t.Fatalf("second append = sequence %d, error %v; want sequence 2", seq, err)
	}
	if calls != 2 {
		t.Fatalf("directory sync calls = %d, want 2", calls)
	}
}

func TestResponsesSteerJournalConcurrentAppend(t *testing.T) {
	rm, _ := newTestManager(t)
	defer rm.Close()
	const count = 16
	var wg sync.WaitGroup
	wg.Add(count)
	for i := range count {
		go func() {
			defer wg.Done()
			rec := responsesSteerJournalTestRecord("op-"+strconv.Itoa(i), ResponsesSteerJournalStateQueuedLocal, "input")
			rec.TurnID = uint64(i + 1)
			if _, err := rm.AppendResponsesSteerRecord(rec); err != nil {
				t.Errorf("AppendResponsesSteerRecord: %v", err)
			}
		}()
	}
	wg.Wait()
	got, err := rm.LoadResponsesSteerJournal()
	if err != nil {
		t.Fatalf("LoadResponsesSteerJournal: %v", err)
	}
	if len(got) != count {
		t.Fatalf("record count = %d, want %d", len(got), count)
	}
	for i, rec := range got {
		if rec.Sequence != uint64(i+1) {
			t.Fatalf("record %d sequence = %d", i, rec.Sequence)
		}
	}
}

func TestResponsesSteerJournalReservesWorstCaseSettlementBeforeAccepting(t *testing.T) {
	manager, _ := newTestManager(t)
	defer manager.Close()
	for i := range 10 {
		record := responsesSteerJournalTestRecord(
			"op-"+strconv.Itoa(i),
			ResponsesSteerJournalStateQueuedLocal,
			"input",
		)
		record.ParentResponseID = "response-" + strconv.Itoa(i)
		if _, err := manager.AppendResponsesSteerRecord(record); err != nil {
			t.Fatalf("append reserved operation %d: %v", i, err)
		}
	}
	overflow := responsesSteerJournalTestRecord("op-overflow", ResponsesSteerJournalStateQueuedLocal, "input")
	overflow.ParentResponseID = "response-overflow"
	if _, err := manager.AppendResponsesSteerRecord(overflow); err == nil {
		t.Fatal("operation exceeding the per-turn settlement reserve was accepted")
	}
	records, err := manager.LoadResponsesSteerJournal()
	if err != nil {
		t.Fatalf("LoadResponsesSteerJournal: %v", err)
	}
	if len(records) != 10 {
		t.Fatalf("record count after rejected operation = %d, want 10", len(records))
	}
}

func TestResponsesSteerJournalReservesSessionBytesAcrossTurns(t *testing.T) {
	manager, _ := newTestManager(t)
	defer manager.Close()

	appendQueuedOperation := func(turnID uint64, operationIndex int) error {
		record := responsesSteerJournalTestRecord(
			"op-"+strconv.FormatUint(turnID, 10)+"-"+strconv.Itoa(operationIndex),
			ResponsesSteerJournalStateQueuedLocal,
			"input",
		)
		record.TurnID = turnID
		record.ParentResponseID = "response-" + strconv.FormatUint(turnID, 10)
		_, err := manager.AppendResponsesSteerRecord(record)
		return err
	}

	for turnID := uint64(1); turnID <= 4; turnID++ {
		for operationIndex := range 10 {
			if err := appendQueuedOperation(turnID, operationIndex); err != nil {
				t.Fatalf("append operation %d in turn %d: %v", operationIndex, turnID, err)
			}
		}
	}
	for operationIndex := range 2 {
		if err := appendQueuedOperation(5, operationIndex); err != nil {
			t.Fatalf("append operation %d in turn 5: %v", operationIndex, err)
		}
	}

	path := filepath.Join(manager.sessionDir, ResponsesSteerJournalFilename)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat journal before rejected operation: %v", err)
	}
	if err := appendQueuedOperation(5, 2); err == nil {
		t.Fatal("operation exceeding the session settlement reserve was accepted")
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat journal after rejected operation: %v", err)
	}
	if after.Size() != before.Size() {
		t.Fatalf("journal size after rejected operation = %d, want %d", after.Size(), before.Size())
	}
	if manager.responsesSteerJournalBytes+manager.responsesSteerJournalReservedBytes > responsesSteerMaxSessionBytes {
		t.Fatalf("journal usage = %d + %d, exceeds session limit %d",
			manager.responsesSteerJournalBytes, manager.responsesSteerJournalReservedBytes, responsesSteerMaxSessionBytes)
	}
}

func TestResponsesSteerJournalPrunesOnlySyncedSettledOperations(t *testing.T) {
	manager, _ := newTestManager(t)
	dir := manager.sessionDir
	defer manager.Close()

	completed := responsesSteerJournalTestRecord("completed", ResponsesSteerJournalStateIntentSynced, "")
	completed.Kind = ResponsesSteerJournalKindCreate
	completed.ParentResponseID = ""
	completed.SuccessorResponseID = "response-1"
	for _, state := range []string{
		ResponsesSteerJournalStateIntentSynced,
		ResponsesSteerJournalStateWritten,
		ResponsesSteerJournalStateAccepted,
		ResponsesSteerJournalStateCompleted,
	} {
		completed.State = state
		if _, err := manager.AppendResponsesSteerRecord(completed); err != nil {
			t.Fatalf("append completed state %q: %v", state, err)
		}
	}

	unresolved := responsesSteerJournalTestRecord("unresolved", ResponsesSteerJournalStateQueuedLocal, "keep for user review")
	if _, err := manager.AppendResponsesSteerRecord(unresolved); err != nil {
		t.Fatalf("append unresolved operation: %v", err)
	}
	unresolved.State = ResponsesSteerJournalStateIntentSynced
	unresolved.Input = ""
	if _, err := manager.AppendResponsesSteerRecord(unresolved); err != nil {
		t.Fatalf("append unresolved intent: %v", err)
	}
	unresolved.State = ResponsesSteerJournalStateOutcomeUnknown
	if _, err := manager.AppendResponsesSteerRecord(unresolved); err != nil {
		t.Fatalf("append unresolved outcome: %v", err)
	}

	path := filepath.Join(dir, ResponsesSteerJournalFilename)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat journal before prune: %v", err)
	}
	if err := manager.PruneSettledResponsesSteerRecords([]string{"completed"}); err != nil {
		t.Fatalf("prune settled operation: %v", err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat journal after prune: %v", err)
	}
	if after.Size() >= before.Size() {
		t.Fatalf("journal size after prune = %d, want less than %d", after.Size(), before.Size())
	}
	records, err := manager.LoadResponsesSteerJournal()
	if err != nil {
		t.Fatalf("load journal after prune: %v", err)
	}
	if len(records) != 3 {
		t.Fatalf("records after prune = %d, want all 3 unresolved records", len(records))
	}
	wantBytes := manager.responsesSteerJournalBytes
	wantReservedBytes := manager.responsesSteerJournalReservedBytes
	wantTurnUsage := manager.responsesSteerJournalTurnUsage[1]
	for i, record := range records {
		if record.OperationID != "unresolved" || record.Sequence != uint64(i+1) {
			t.Fatalf("record %d after prune = %+v", i, record)
		}
	}
	if manager.responsesSteerJournalBytes != wantBytes ||
		manager.responsesSteerJournalReservedBytes != wantReservedBytes ||
		manager.responsesSteerJournalTurnUsage[1] != wantTurnUsage {
		t.Fatalf("journal accounting after prune = bytes %d reserve %d turn %+v, want bytes %d reserve %d turn %+v",
			manager.responsesSteerJournalBytes, manager.responsesSteerJournalReservedBytes, manager.responsesSteerJournalTurnUsage[1],
			wantBytes, wantReservedBytes, wantTurnUsage)
	}
	if err := manager.PruneSettledResponsesSteerRecords([]string{"unresolved"}); err == nil {
		t.Fatal("unresolved operation was pruned")
	}

	if err := manager.Close(); err != nil {
		t.Fatalf("close manager after prune: %v", err)
	}
	reloaded := NewRecoveryManager(dir)
	defer reloaded.Close()
	records, err = reloaded.LoadResponsesSteerJournal()
	if err != nil {
		t.Fatalf("reload journal after prune: %v", err)
	}
	if len(records) != 3 || records[2].State != ResponsesSteerJournalStateOutcomeUnknown {
		t.Fatalf("reloaded records after prune = %+v", records)
	}
}

func TestResponsesSteerJournalTracksCreateAndContinuationLifecycle(t *testing.T) {
	manager, _ := newTestManager(t)
	defer manager.Close()

	create := responsesSteerJournalTestRecord("connection-1/create", ResponsesSteerJournalStateIntentSynced, "")
	create.Kind = ResponsesSteerJournalKindCreate
	create.ParentResponseID = ""
	for _, record := range []ResponsesSteerJournalRecord{
		create,
		func() ResponsesSteerJournalRecord {
			record := create
			record.State = ResponsesSteerJournalStateWritten
			return record
		}(),
		func() ResponsesSteerJournalRecord {
			record := create
			record.State = ResponsesSteerJournalStateAccepted
			record.SuccessorResponseID = "response-1"
			return record
		}(),
		func() ResponsesSteerJournalRecord {
			record := create
			record.State = ResponsesSteerJournalStateCompleted
			record.SuccessorResponseID = "response-1"
			return record
		}(),
	} {
		if _, err := manager.AppendResponsesSteerRecord(record); err != nil {
			t.Fatalf("append create lifecycle state %q: %v", record.State, err)
		}
	}

	continuation := responsesSteerJournalTestRecord("connection-1/continuation/response-1", ResponsesSteerJournalStateIntentSynced, "")
	continuation.Kind = ResponsesSteerJournalKindContinuation
	for _, record := range []ResponsesSteerJournalRecord{
		continuation,
		func() ResponsesSteerJournalRecord {
			record := continuation
			record.State = ResponsesSteerJournalStateWritten
			return record
		}(),
		func() ResponsesSteerJournalRecord {
			record := continuation
			record.State = ResponsesSteerJournalStateAccepted
			record.SuccessorResponseID = "response-2"
			return record
		}(),
		func() ResponsesSteerJournalRecord {
			record := continuation
			record.State = ResponsesSteerJournalStateCompleted
			record.SuccessorResponseID = "response-2"
			return record
		}(),
	} {
		if _, err := manager.AppendResponsesSteerRecord(record); err != nil {
			t.Fatalf("append continuation lifecycle state %q: %v", record.State, err)
		}
	}

	notSent := continuation
	notSent.OperationID = "connection-1/continuation/response-3"
	notSent.ParentResponseID = "response-3"
	notSent.State = ResponsesSteerJournalStateIntentSynced
	if _, err := manager.AppendResponsesSteerRecord(notSent); err != nil {
		t.Fatalf("append unsent continuation intent: %v", err)
	}
	notSent.State = ResponsesSteerJournalStateNotSent
	if _, err := manager.AppendResponsesSteerRecord(notSent); err != nil {
		t.Fatalf("append unsent continuation outcome: %v", err)
	}

	unknown := responsesSteerJournalTestRecord("steer-unknown", ResponsesSteerJournalStateQueuedLocal, "steer text")
	for _, state := range []string{
		ResponsesSteerJournalStateQueuedLocal,
		ResponsesSteerJournalStateIntentSynced,
		ResponsesSteerJournalStateWritten,
		ResponsesSteerJournalStateOutcomeUnknown,
	} {
		record := unknown
		record.State = state
		if state != ResponsesSteerJournalStateQueuedLocal {
			record.Input = ""
		}
		if _, err := manager.AppendResponsesSteerRecord(record); err != nil {
			t.Fatalf("append unknown steer state %q: %v", state, err)
		}
	}
	unknown.State = ResponsesSteerJournalStateReleased
	unknown.Input = ""
	unknown.Resolution = "abandon_wait"
	if _, err := manager.AppendResponsesSteerRecord(unknown); err != nil {
		t.Fatalf("append explicit unknown resolution: %v", err)
	}
	if manager.responsesSteerJournalReservedBytes != 0 {
		t.Fatalf("released operation still reserves %d bytes", manager.responsesSteerJournalReservedBytes)
	}
}

func responsesSteerJournalTestRecord(operationID, state, input string) ResponsesSteerJournalRecord {
	return ResponsesSteerJournalRecord{
		OperationID:      operationID,
		Kind:             ResponsesSteerJournalKindSteer,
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
