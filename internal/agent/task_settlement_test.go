package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/hook"
	"github.com/keakon/chord/internal/tools"
)

func testSettlement(taskID string, attempt, revision uint64) *TaskSettlement {
	return &TaskSettlement{
		TaskID:           taskID,
		Attempt:          attempt,
		TerminalRevision: revision,
		Outcome:          string(SubAgentStateCompleted),
		Summary:          "done",
		SettledAt:        time.Unix(100, 0).UTC(),
	}
}

func TestTaskSettlementJournalRoundTripAndDuplicate(t *testing.T) {
	dir := t.TempDir()
	settlement := testSettlement("task-a", 2, 7)
	if err := appendTaskSettlement(dir, settlement); err != nil {
		t.Fatalf("appendTaskSettlement: %v", err)
	}
	if err := appendTaskSettlement(dir, settlement); err != nil {
		t.Fatalf("append duplicate settlement: %v", err)
	}
	got, err := loadTaskSettlements(dir)
	if err != nil {
		t.Fatalf("loadTaskSettlements: %v", err)
	}
	loaded := got[taskAttemptKey{TaskID: "task-a", Attempt: 2}]
	if loaded == nil || loaded.TerminalRevision != 7 || loaded.Summary != "done" {
		t.Fatalf("loaded settlement = %#v", loaded)
	}
}

// A later settlement for the same attempt supersedes the earlier one: a
// completion that lands after a cancel is the real outcome, and the earlier
// line stays in the journal as history.
func TestTaskSettlementJournalLastSettlementWins(t *testing.T) {
	dir := t.TempDir()
	if err := appendTaskSettlement(dir, testSettlement("task-a", 1, 3)); err != nil {
		t.Fatal(err)
	}
	superseding := testSettlement("task-a", 1, 4)
	superseding.Outcome = string(SubAgentStateCancelled)
	superseding.Summary = "stopped"
	if err := appendTaskSettlement(dir, superseding); err != nil {
		t.Fatal(err)
	}
	got, err := loadTaskSettlements(dir)
	if err != nil {
		t.Fatalf("loadTaskSettlements: %v", err)
	}
	loaded := got[taskAttemptKey{TaskID: "task-a", Attempt: 1}]
	if loaded == nil || loaded.TerminalRevision != 4 || loaded.Outcome != string(SubAgentStateCancelled) || loaded.Summary != "stopped" {
		t.Fatalf("loaded settlement = %#v", loaded)
	}
}

func TestTaskSettlementJournalIgnoresIncompleteTailOnly(t *testing.T) {
	dir := t.TempDir()
	if err := appendTaskSettlement(dir, testSettlement("task-a", 1, 1)); err != nil {
		t.Fatal(err)
	}
	path := taskSettlementJournalPath(dir)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"task_id":`)
	_ = f.Close()
	got, err := loadTaskSettlements(dir)
	if err != nil {
		t.Fatalf("load with partial tail: %v", err)
	}
	if got[taskAttemptKey{TaskID: "task-a", Attempt: 1}] == nil {
		t.Fatal("valid prefix settlement missing")
	}
	if err := os.WriteFile(path, []byte("not-json\n{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadTaskSettlements(dir); err == nil {
		t.Fatal("expected middle corruption error")
	}
}

func TestTaskSettlementAppendTruncatesIncompleteTail(t *testing.T) {
	dir := t.TempDir()
	if err := appendTaskSettlement(dir, testSettlement("task-a", 1, 1)); err != nil {
		t.Fatal(err)
	}
	path := taskSettlementJournalPath(dir)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"task_id":`)
	_ = f.Close()
	if err := appendTaskSettlement(dir, testSettlement("task-b", 1, 1)); err != nil {
		t.Fatalf("append after partial tail: %v", err)
	}
	got, err := loadTaskSettlements(dir)
	if err != nil {
		t.Fatalf("loadTaskSettlements: %v", err)
	}
	if got[taskAttemptKey{TaskID: "task-a", Attempt: 1}] == nil || got[taskAttemptKey{TaskID: "task-b", Attempt: 1}] == nil {
		t.Fatalf("settlements = %#v", got)
	}
}

func TestTaskSettlementAppendTruncatesLargeIncompleteTail(t *testing.T) {
	dir := t.TempDir()
	if err := appendTaskSettlement(dir, testSettlement("task-a", 1, 1)); err != nil {
		t.Fatal(err)
	}
	path := taskSettlementJournalPath(dir)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(strings.Repeat("x", 16*1024)); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := appendTaskSettlement(dir, testSettlement("task-b", 1, 1)); err != nil {
		t.Fatalf("append after large partial tail: %v", err)
	}
	got, err := loadTaskSettlements(dir)
	if err != nil {
		t.Fatalf("loadTaskSettlements: %v", err)
	}
	if got[taskAttemptKey{TaskID: "task-a", Attempt: 1}] == nil || got[taskAttemptKey{TaskID: "task-b", Attempt: 1}] == nil {
		t.Fatalf("settlements = %#v", got)
	}
}

func TestMigrateLegacyTaskSettlement(t *testing.T) {
	dir := t.TempDir()
	resultRef := &tools.ResultRef{ID: "sha256-result", ResultType: "type/test", RelPath: "artifacts/results/result.json", SHA256: strings.Repeat("a", 64), SizeBytes: 12}
	records := map[string]*DurableTaskRecord{
		"legacy": {
			TaskID:         "legacy",
			State:          string(SubAgentStateCompleted),
			Attempt:        1,
			LastSummary:    "legacy done",
			LastCompletion: &CompletionEnvelope{ResultType: "type/test", ResultRef: resultRef},
			UpdatedAt:      time.Unix(200, 0).UTC(),
			CreatedAt:      time.Unix(100, 0).UTC(),
		},
	}
	settlements, err := migrateLegacyTaskSettlements(dir, records, nil)
	if err != nil {
		t.Fatalf("migrateLegacyTaskSettlements: %v", err)
	}
	if got := settlements[taskAttemptKey{TaskID: "legacy", Attempt: 1}]; got == nil || got.Summary != "legacy done" || got.ResultRef == nil || got.ResultRef.ID != resultRef.ID {
		t.Fatalf("migrated settlement = %#v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "subagents", "task-settlements.jsonl")); err != nil {
		t.Fatalf("journal stat: %v", err)
	}
}

func TestRepairTaskRecordsUsesJournalContentAtSameRevision(t *testing.T) {
	journal := testSettlement("task-a", 1, 2)
	journal.Completion = &CompletionEnvelope{Summary: "journal"}
	records := map[string]*DurableTaskRecord{
		"task-a": {
			TaskID:            "task-a",
			Attempt:           1,
			State:             string(SubAgentStateCompleted),
			LifecycleRevision: 2,
			LatestSettlement: &TaskSettlement{
				TaskID: "task-a", Attempt: 1, TerminalRevision: 2, Outcome: string(SubAgentStateCompleted),
				Summary: "stale", Completion: &CompletionEnvelope{Summary: "stale"}, SettledAt: journal.SettledAt,
			},
			SettlementDurable: true,
		},
	}
	changed := repairTaskRecordsFromSettlements(records, map[taskAttemptKey]*TaskSettlement{{TaskID: "task-a", Attempt: 1}: journal})
	if !changed {
		t.Fatal("repairTaskRecordsFromSettlements did not repair conflicting content")
	}
	rec := records["task-a"]
	if rec.LastSummary != "done" || rec.LastCompletion == nil || rec.LastCompletion.Summary != "journal" || !taskSettlementContentEqual(rec.LatestSettlement, journal) {
		t.Fatalf("repaired record = %#v", rec)
	}
}

func TestRepairTaskRecordsProjectsMatchingSettlementOverStaleRunningState(t *testing.T) {
	for _, state := range []SubAgentState{SubAgentStateCompleted, SubAgentStateFailed, SubAgentStateCancelled} {
		t.Run(string(state), func(t *testing.T) {
			settlement := testSettlement("task-a", 1, 2)
			settlement.Outcome = string(state)
			record := &DurableTaskRecord{
				TaskID:            "task-a",
				Attempt:           1,
				State:             string(SubAgentStateRunning),
				ResumePolicy:      durableTaskResumePolicy(SubAgentStateRunning),
				LifecycleRevision: settlement.TerminalRevision,
				LastSummary:       "stale progress",
				LastCompletion:    &CompletionEnvelope{Summary: "stale completion"},
				LatestSettlement:  cloneTaskSettlement(settlement),
				SettlementDurable: true,
			}
			records := map[string]*DurableTaskRecord{"task-a": record}

			if !repairTaskRecordsFromSettlements(records, map[taskAttemptKey]*TaskSettlement{
				{TaskID: "task-a", Attempt: 1}: settlement,
			}) {
				t.Fatal("repairTaskRecordsFromSettlements did not repair the stale running projection")
			}
			if record.State != string(state) || record.ResumePolicy != durableTaskResumePolicy(state) ||
				record.LastSummary != settlement.Summary || record.LastCompletion != nil {
				t.Fatalf("record projection = (%q, %q, %q, %#v), want (%q, %q, %q, nil)",
					record.State, record.ResumePolicy, record.LastSummary, record.LastCompletion,
					state, durableTaskResumePolicy(state), settlement.Summary)
			}
		})
	}
}

func TestCommitTerminalTaskPublishesDurableSettlement(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-terminal")
	completion := &CompletionEnvelope{Summary: "done"}
	settlement, durable, err := a.commitTerminalTask(sub, SubAgentStateCompleted, "done", "task completed", completion)
	if err != nil {
		t.Fatalf("commitTerminalTask: %v", err)
	}
	if !durable || settlement == nil || settlement.Attempt != 1 || settlement.Outcome != string(SubAgentStateCompleted) {
		t.Fatalf("settlement = %#v durable=%v", settlement, durable)
	}
	rec := a.taskRecordByTaskID("task-terminal")
	if rec == nil || !rec.SettlementDurable || rec.LatestSettlement == nil || rec.LastCompletion == nil {
		t.Fatalf("task record = %#v", rec)
	}
	loaded, err := loadTaskSettlements(a.sessionDir)
	if err != nil {
		t.Fatalf("loadTaskSettlements: %v", err)
	}
	if loaded[taskAttemptKey{TaskID: "task-terminal", Attempt: 1}] == nil {
		t.Fatal("durable settlement missing")
	}
}

func TestGuardedDetachedSettlementRollsBackWhenRecordChanges(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-guard-rollback")
	a.syncTaskRecordFromSub(sub, "")
	calls := 0
	guard := func(*DurableTaskRecord) bool {
		calls++
		return calls == 1
	}
	if got := a.settleDetachedTerminalTaskGuarded(sub.taskID, SubAgentStateCancelled, "expired", "expired", guard); got != "" {
		t.Fatalf("guarded settlement = %q, want rollback", got)
	}
	settlements, err := loadTaskSettlements(a.sessionDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(settlements) != 0 {
		t.Fatalf("rolled-back settlement journal = %#v", settlements)
	}
}

func TestGuardedDetachedSettlementRollbackKeepsCrashTailTruncated(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	if err := appendTaskSettlement(a.sessionDir, &TaskSettlement{
		TaskID: "task-existing", Attempt: 1, TerminalRevision: 1,
		Outcome: string(SubAgentStateCompleted), Summary: "done", SettledAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(taskSettlementJournalPath(a.sessionDir), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"task_id":"crash-tail"`); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	sub := newControllableTestSubAgent(t, a, "task-guard-crash-tail")
	a.syncTaskRecordFromSub(sub, "")
	calls := 0
	guard := func(*DurableTaskRecord) bool {
		calls++
		return calls == 1
	}
	if got := a.settleDetachedTerminalTaskGuarded(sub.taskID, SubAgentStateCancelled, "expired", "expired", guard); got != "" {
		t.Fatalf("guarded settlement = %q, want rollback", got)
	}
	settlements, err := loadTaskSettlements(a.sessionDir)
	if err != nil {
		t.Fatalf("loadTaskSettlements after rollback: %v", err)
	}
	if len(settlements) != 1 || settlements[taskAttemptKey{TaskID: "task-existing", Attempt: 1}] == nil {
		t.Fatalf("settlements after rollback = %#v, want only the valid pre-crash record", settlements)
	}
}

func TestCommitTerminalTaskIsIdempotent(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-terminal")
	first, _, err := a.commitTerminalTask(sub, SubAgentStateCompleted, "done", "task completed", nil)
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := a.commitTerminalTask(sub, SubAgentStateCompleted, "done", "task completed", nil)
	if err != nil {
		t.Fatalf("repeat commitTerminalTask: %v", err)
	}
	if first.TerminalRevision != second.TerminalRevision || !first.SettledAt.Equal(second.SettledAt) {
		t.Fatalf("settlements differ: first=%#v second=%#v", first, second)
	}
}

// A later observation of the same attempt supersedes the settled one: the last
// settlement wins. Re-committing the same outcome stays idempotent, so a retry
// never grows the journal.
func TestCommitTerminalTaskSupersedesWithLaterObservation(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-terminal")
	first, _, err := a.commitTerminalTask(sub, SubAgentStateCompleted, "done", "task completed", &CompletionEnvelope{
		Summary:              "done",
		ReportedFilesChanged: []string{"internal/a.go"},
	})
	if err != nil {
		t.Fatal(err)
	}
	settlement, _, err := a.commitTerminalTask(sub, SubAgentStateCompleted, "done", "task completed", &CompletionEnvelope{
		Summary:              "done",
		ReportedFilesChanged: []string{"internal/b.go"},
	})
	if err != nil {
		t.Fatalf("superseding commitTerminalTask: %v", err)
	}
	if settlement.TerminalRevision != first.TerminalRevision+1 {
		t.Fatalf("superseding settlement revision = %d, want %d", settlement.TerminalRevision, first.TerminalRevision+1)
	}
	rec := a.taskRecordByTaskID("task-terminal")
	if rec == nil || rec.LastCompletion == nil || len(rec.LastCompletion.ReportedFilesChanged) != 1 ||
		rec.LastCompletion.ReportedFilesChanged[0] != "internal/b.go" {
		t.Fatalf("task record completion = %#v, want the later envelope", rec)
	}
	loaded, err := loadTaskSettlements(a.sessionDir)
	if err != nil {
		t.Fatalf("loadTaskSettlements: %v", err)
	}
	if got := loaded[taskAttemptKey{TaskID: "task-terminal", Attempt: 1}]; got == nil || got.TerminalRevision != settlement.TerminalRevision {
		t.Fatalf("journal settlement = %#v, want the superseding revision", got)
	}
}

func TestSettleDetachedTerminalTaskWritesSettlement(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.setTaskRecords(map[string]*DurableTaskRecord{
		"task-parked": {
			TaskID:            "task-parked",
			Attempt:           1,
			State:             string(SubAgentStateWaitingOwner),
			RuntimeParked:     true,
			LifecycleRevision: 3,
		},
	})

	a.settleDetachedTerminalTask("task-parked", SubAgentStateCancelled, "stopped by main agent", "stopped by main agent")

	rec := a.taskRecordByTaskID("task-parked")
	if rec == nil || rec.State != string(SubAgentStateCancelled) || rec.LatestSettlement == nil || !rec.SettlementDurable {
		t.Fatalf("task record = %#v", rec)
	}
	loaded, err := loadTaskSettlements(a.sessionDir)
	if err != nil {
		t.Fatalf("loadTaskSettlements: %v", err)
	}
	settlement := loaded[taskAttemptKey{TaskID: "task-parked", Attempt: 1}]
	if settlement == nil || settlement.Outcome != string(SubAgentStateCancelled) {
		t.Fatalf("journal settlement = %#v, want durable cancelled outcome", settlement)
	}
	a.subs.mu.RLock()
	inMemory := a.subs.settlements[taskAttemptKey{TaskID: "task-parked", Attempt: 1}]
	a.subs.mu.RUnlock()
	if inMemory == nil {
		t.Fatal("in-memory settlement missing; collect would wait forever")
	}
}

func TestSettleDetachedTerminalTaskMirrorsUnsettledTerminalRecord(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.setTaskRecords(map[string]*DurableTaskRecord{
		"task-replayed": {
			TaskID:            "task-replayed",
			Attempt:           1,
			State:             string(SubAgentStateCompleted),
			LastSummary:       "built and verified",
			RuntimeParked:     true,
			LifecycleRevision: 4,
		},
	})

	// A completed record without any settlement models the crash window where
	// the completion mailbox was replayed but the settlement never hit disk. A
	// later cascade cancel must mint the settlement from the record's own
	// outcome instead of rewriting the completion into a cancel.
	outcome := a.settleDetachedTerminalTask("task-replayed", SubAgentStateCancelled, "stopped by main agent", "stopped by main agent")
	if outcome != SubAgentStateCompleted {
		t.Fatalf("settle outcome = %q, want completed preserved", outcome)
	}

	rec := a.taskRecordByTaskID("task-replayed")
	if rec == nil || rec.State != string(SubAgentStateCompleted) {
		t.Fatalf("task record = %#v, want completed preserved", rec)
	}
	if rec.LastSummary != "built and verified" {
		t.Fatalf("LastSummary = %q, want the recorded completion summary", rec.LastSummary)
	}
	loaded, err := loadTaskSettlements(a.sessionDir)
	if err != nil {
		t.Fatalf("loadTaskSettlements: %v", err)
	}
	settlement := loaded[taskAttemptKey{TaskID: "task-replayed", Attempt: 1}]
	if settlement == nil || settlement.Outcome != string(SubAgentStateCompleted) {
		t.Fatalf("journal settlement = %#v, want completed minted from the record", settlement)
	}
	if settlement.Summary != "built and verified" {
		t.Fatalf("settlement summary = %q, want the recorded completion summary", settlement.Summary)
	}
}

func TestSettleDetachedTerminalTaskPreservesExistingOutcome(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-done")
	if _, _, err := a.commitTerminalTask(sub, SubAgentStateCompleted, "done", "task completed", nil); err != nil {
		t.Fatalf("commitTerminalTask: %v", err)
	}
	a.subs.mu.Lock()
	delete(a.subs.subAgents, sub.instanceID)
	a.subs.taskRecords["task-done"].RuntimeParked = true
	a.subs.mu.Unlock()

	// Stopping a parked task whose attempt already settled must not rewrite
	// the completed outcome into a cancel: restore-time repair trusts the
	// journal, so a rewrite would silently revert after restart anyway.
	handle, err := a.stopSubAgentNow("", "", "task-done", "stopped by main agent")
	if err != nil {
		t.Fatalf("stopSubAgentNow: %v", err)
	}
	if handle.Status != string(SubAgentStateCompleted) {
		t.Fatalf("stop status = %q, want completed", handle.Status)
	}

	rec := a.taskRecordByTaskID("task-done")
	if rec == nil || rec.State != string(SubAgentStateCompleted) {
		t.Fatalf("task record state = %#v, want completed preserved", rec)
	}
	if rec.ClosedReason != "task completed" {
		t.Fatalf("ClosedReason = %q, want original completion reason", rec.ClosedReason)
	}
	loaded, err := loadTaskSettlements(a.sessionDir)
	if err != nil {
		t.Fatalf("loadTaskSettlements: %v", err)
	}
	settlement := loaded[taskAttemptKey{TaskID: "task-done", Attempt: 1}]
	if settlement == nil || settlement.Outcome != string(SubAgentStateCompleted) {
		t.Fatalf("journal settlement = %#v, want completed preserved", settlement)
	}
}

func TestCompletedTaskRehydrateRequiresDurableSettlement(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	blockedRoot := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blockedRoot, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.sessionDir = blockedRoot
	settlement := testSettlement("task-a", 1, 1)
	a.setTaskRecords(map[string]*DurableTaskRecord{
		"task-a": {
			TaskID:            "task-a",
			Attempt:           1,
			State:             string(SubAgentStateCompleted),
			ResumePolicy:      taskResumePolicyNotify,
			LatestSettlement:  settlement,
			SettlementDurable: false,
		},
	})
	_, err := a.sendMessageToSubAgentNow("", "", "task-a", "continue", "follow_up")
	if err == nil || !strings.Contains(err.Error(), "settlement is durable") {
		t.Fatalf("error = %v", err)
	}
}

func TestRetryTaskSettlementDurabilityRepairsCheckpoint(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	resultRef := &tools.ResultRef{ID: "sha256-result", ResultType: "type/test", RelPath: "artifacts/results/result.json", SHA256: strings.Repeat("b", 64), SizeBytes: 12}
	a.setTaskRecords(map[string]*DurableTaskRecord{
		"task-a": {
			TaskID:            "task-a",
			Attempt:           1,
			State:             string(SubAgentStateCompleted),
			LastCompletion:    &CompletionEnvelope{ResultType: "type/test", ResultRef: resultRef},
			SettlementDurable: false,
		},
	})
	rec, err := a.retryTaskSettlementDurability(taskAttemptKey{TaskID: "task-a", Attempt: 1})
	if err != nil {
		t.Fatalf("retryTaskSettlementDurability: %v", err)
	}
	if rec == nil || !rec.SettlementDurable {
		t.Fatalf("record = %#v", rec)
	}
	if rec.LifecycleRevision != 1 {
		t.Fatalf("lifecycle revision = %d, want terminal revision 1", rec.LifecycleRevision)
	}
	loaded, err := loadTaskSettlements(a.sessionDir)
	if err != nil || loaded[taskAttemptKey{TaskID: "task-a", Attempt: 1}] == nil || loaded[taskAttemptKey{TaskID: "task-a", Attempt: 1}].ResultRef == nil || loaded[taskAttemptKey{TaskID: "task-a", Attempt: 1}].ResultRef.ID != resultRef.ID {
		t.Fatalf("loaded settlements = %#v error=%v", loaded, err)
	}
}

func TestPersistTaskRegistryDoesNotArchiveNonDurableSettlement(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	records := make(map[string]*DurableTaskRecord, maxRetainedTerminalTasks+1)
	for i := 0; i <= maxRetainedTerminalTasks; i++ {
		taskID := fmt.Sprintf("task-%03d", i)
		settlement := testSettlement(taskID, 1, 1)
		records[taskID] = &DurableTaskRecord{
			TaskID: taskID, Attempt: 1, State: string(SubAgentStateCompleted),
			LatestSettlement: settlement, SettlementDurable: i != 0,
			UpdatedAt: time.Unix(int64(i+1), 0),
		}
	}
	a.setTaskRecords(records)
	if err := a.persistTaskRegistry(); err != nil {
		t.Fatalf("persistTaskRegistry: %v", err)
	}
	a.subs.mu.RLock()
	retained := cloneDurableTaskRecord(a.subs.taskRecords["task-000"])
	a.subs.mu.RUnlock()
	if retained == nil || retained.SettlementDurable {
		t.Fatalf("non-durable record = %#v, want retained", retained)
	}
	if _, err := a.retryTaskSettlementDurability(taskAttemptKey{TaskID: "task-000", Attempt: 1}); err != nil {
		t.Fatalf("retryTaskSettlementDurability: %v", err)
	}
}

func TestUserCancelSettlesTaskBackedSubAgents(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	newControllableTestSubAgent(t, a, "task-user-cancel")

	if !a.interruptSubAgentTurnsForUserCancel() {
		t.Fatal("expected the user cancel to interrupt the live SubAgent")
	}

	rec := a.taskRecordByTaskID("task-user-cancel")
	if rec == nil || rec.State != string(SubAgentStateCancelled) {
		t.Fatalf("task record = %#v, want cancelled", rec)
	}
	if rec.LatestSettlement == nil || rec.LatestSettlement.Outcome != string(SubAgentStateCancelled) {
		t.Fatalf("settlement = %#v, want a cancelled settlement so collect and retention observe the terminal state", rec.LatestSettlement)
	}
	loaded, err := loadTaskSettlements(a.sessionDir)
	if err != nil {
		t.Fatalf("loadTaskSettlements: %v", err)
	}
	if got := loaded[taskAttemptKey{TaskID: "task-user-cancel", Attempt: rec.Attempt}]; got == nil || got.Outcome != string(SubAgentStateCancelled) {
		t.Fatalf("journal settlement = %#v, want durable cancel", got)
	}
}

func TestUserCancelKeepsAlreadySettledOutcome(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-user-done")
	if _, _, err := a.commitTerminalTask(sub, SubAgentStateCompleted, "done", "task completed", nil); err != nil {
		t.Fatalf("commitTerminalTask: %v", err)
	}

	// A completed settlement is immutable: the interrupt sweeping over a
	// just-finished SubAgent must not rewrite its outcome into a cancel.
	a.interruptSubAgentTurnsForUserCancel()

	rec := a.taskRecordByTaskID("task-user-done")
	if rec == nil || rec.State != string(SubAgentStateCompleted) {
		t.Fatalf("task record = %#v, want completed preserved", rec)
	}
	if rec.LatestSettlement == nil || rec.LatestSettlement.Outcome != string(SubAgentStateCompleted) {
		t.Fatalf("settlement = %#v, want the completed settlement preserved", rec.LatestSettlement)
	}
}

// A cancel request that reaches a settled attempt is a no-op: the live commit
// keeps the settled outcome, appends nothing, and reports that outcome back.
func TestLiveCommitKeepsSettledOutcomeOnCancel(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-mirror")
	if _, _, err := a.commitTerminalTask(sub, SubAgentStateCompleted, "done", "task completed", nil); err != nil {
		t.Fatalf("commitTerminalTask: %v", err)
	}
	settlement, durable, err := a.commitTerminalTask(sub, SubAgentStateCancelled, "stop", "stop", nil)
	if err != nil {
		t.Fatalf("cancel of a settled task must be a no-op, got %v", err)
	}
	if !durable || settlement == nil || settlement.Outcome != string(SubAgentStateCompleted) {
		t.Fatalf("settlement = %#v durable=%v, want the completed outcome preserved", settlement, durable)
	}
	rec := a.taskRecordByTaskID("task-mirror")
	if rec == nil || rec.State != string(SubAgentStateCompleted) || rec.ClosedReason != "task completed" {
		t.Fatalf("task record = %#v, want completed preserved", rec)
	}
	loaded, err := loadTaskSettlements(a.sessionDir)
	if err != nil {
		t.Fatalf("loadTaskSettlements: %v", err)
	}
	if got := loaded[taskAttemptKey{TaskID: "task-mirror", Attempt: 1}]; got == nil || got.Outcome != string(SubAgentStateCompleted) {
		t.Fatalf("journal settlement = %#v, want a single completed line", got)
	}
}

// The completion that raced a cancel is the real outcome: it supersedes the
// cancelled settlement on the same attempt even though the runtime is already
// terminal, and the record keeps the report.
func TestLateCompletionSupersedesCancelledSettlement(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-late")
	cancelled, _, err := a.commitTerminalTask(sub, SubAgentStateCancelled, "stopped by main agent", "stopped by main agent", nil)
	if err != nil {
		t.Fatalf("commitTerminalTask(cancelled): %v", err)
	}
	report := &CompletionEnvelope{Summary: "built and verified"}
	settlement, _, err := a.commitTerminalTask(sub, SubAgentStateCompleted, "built and verified", "task completed", report)
	if err != nil {
		t.Fatalf("late completion: %v", err)
	}
	if settlement.Outcome != string(SubAgentStateCompleted) || settlement.Completion == nil {
		t.Fatalf("settlement = %#v, want the late completion", settlement)
	}
	if settlement.TerminalRevision != cancelled.TerminalRevision+1 {
		t.Fatalf("revision = %d, want %d", settlement.TerminalRevision, cancelled.TerminalRevision+1)
	}
	if sub.State() != SubAgentStateCompleted {
		t.Fatalf("runtime state = %v, want completed", sub.State())
	}
	rec := a.taskRecordByTaskID("task-late")
	if rec == nil || rec.State != string(SubAgentStateCompleted) || rec.LastCompletion == nil || rec.LastCompletion.Summary != "built and verified" {
		t.Fatalf("task record = %#v, want completed with the report", rec)
	}
	loaded, err := loadTaskSettlements(a.sessionDir)
	if err != nil {
		t.Fatalf("loadTaskSettlements: %v", err)
	}
	if got := loaded[taskAttemptKey{TaskID: "task-late", Attempt: 1}]; got == nil || got.Outcome != string(SubAgentStateCompleted) {
		t.Fatalf("journal settlement = %#v, want the completion last", got)
	}
}

// A later failure observation supersedes a cancelled settlement, even when the
// record projection still shows the attempt running: within one attempt the
// settlement, not the state machine, decides the terminal outcome.
func TestLaterObservationSupersedesSettledOutcome(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-stale-projection")
	if !sub.setState(SubAgentStateRunning, "current progress") {
		t.Fatal("failed to set runtime running")
	}
	settlement := &TaskSettlement{
		TaskID:           sub.taskID,
		Attempt:          1,
		TerminalRevision: 2,
		Outcome:          string(SubAgentStateCancelled),
		Summary:          "stopped before this runtime resumed",
		SettledAt:        time.Now(),
	}
	record := a.taskRecordByTaskID(sub.taskID)
	record.State = string(SubAgentStateRunning)
	record.ResumePolicy = durableTaskResumePolicy(SubAgentStateRunning)
	record.LatestSettlement = cloneTaskSettlement(settlement)
	record.SettlementDurable = true
	a.setTaskRecords(map[string]*DurableTaskRecord{sub.taskID: record})
	a.resetTaskCoordination(a.currentRecoveryOwnership().epoch, map[taskAttemptKey]*TaskSettlement{
		{TaskID: sub.taskID, Attempt: 1}: settlement,
	})

	committed, _, err := a.commitTerminalTask(sub, SubAgentStateFailed, "blocked", "subagent failed", nil)
	if err != nil {
		t.Fatalf("superseding failure commit: %v", err)
	}
	if committed.Outcome != string(SubAgentStateFailed) || committed.TerminalRevision != 3 {
		t.Fatalf("settlement = %#v, want failed at revision 3", committed)
	}
	record = a.taskRecordByTaskID(sub.taskID)
	if record == nil || record.State != string(SubAgentStateFailed) ||
		record.ResumePolicy != durableTaskResumePolicy(SubAgentStateFailed) ||
		record.LastSummary != "blocked" || sub.State() != SubAgentStateFailed {
		t.Fatalf("record did not take the later observation: record=%+v runtime=%v", record, sub.State())
	}
}

// barrierTaskRegistryWrite makes the next durable task-registry writes fail by
// replacing the tasks.json path with a directory, then returns a restore func.
func barrierTaskRegistryWrite(t *testing.T, sessionDir string) (restore func()) {
	t.Helper()
	path := durableTaskRegistryPath(sessionDir)
	if path == "" {
		t.Fatal("empty task registry path")
	}
	saved := ""
	if _, err := os.Stat(path); err == nil {
		saved = path + ".saved"
		if err := os.Rename(path, saved); err != nil {
			t.Fatalf("move registry aside: %v", err)
		}
	} else if !os.IsNotExist(err) {
		t.Fatalf("stat registry: %v", err)
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("mkdir registry barrier: %v", err)
	}
	return func() {
		if err := os.Remove(path); err != nil {
			t.Fatalf("remove registry barrier: %v", err)
		}
		if saved != "" {
			if err := os.Rename(saved, path); err != nil {
				t.Fatalf("restore registry: %v", err)
			}
		}
	}
}

// TestLiveGuardedCommitRollsBackJournalWhenReactivationWins pins the S3 fix: a
// live guarded terminal commit appends/fsyncs the settlement journal before
// its compare-and-transition, and a reactivation that slips into that window
// (moving the runtime back to Running) makes the CAS refuse. The refused
// append must be rolled back, exactly like the detached guarded path; a
// phantom Cancelled left on disk would let a restore read a terminal state the
// runtime never accepted and would make a later genuine completion of the same
// attempt conflict with it.
func TestLiveGuardedCommitRollsBackJournalWhenReactivationWins(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-live-cas-rollback")
	sub.setState(SubAgentStateWaitingOwner, "needs main reply")
	a.noteSubAgentStateTransition(sub, SubAgentStateWaitingOwner)
	a.subs.mu.Lock()
	if rec := a.subs.taskRecords[sub.taskID]; rec != nil {
		rec.State = string(SubAgentStateWaitingOwner)
	}
	a.subs.mu.Unlock()

	// The owner reply lands between the journal append and the guarded CAS.
	a.terminalCommitGuardHook = func() {
		a.terminalCommitGuardHook = nil
		sub.setState(SubAgentStateRunning, "owner resumed the worker")
	}
	_, _, err := a.commitTerminalTaskFrom(sub, SubAgentStateWaitingOwner, SubAgentStateCancelled, "expired", "expired", nil)
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("guarded terminal commit error = %v, want the reactivation to refuse the expiry", err)
	}
	settlements, err := loadTaskSettlements(a.sessionDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(settlements) != 0 {
		t.Fatalf("settlement journal after refused live guard = %#v, want the Cancelled append rolled back", settlements)
	}
	if rec := a.taskRecordByTaskID(sub.taskID); rec == nil || rec.State != string(SubAgentStateWaitingOwner) {
		t.Fatalf("record after refused live guard = %#v, want untouched waiting_owner", rec)
	}
	// A later genuine completion of the same attempt must not hit a
	// conflicting phantom Cancelled left by the refused expiry.
	if _, _, err := a.commitTerminalTask(sub, SubAgentStateCompleted, "done later", "task completed", nil); err != nil {
		t.Fatalf("completion after rolled-back guard: %v", err)
	}
	settlements, err = loadTaskSettlements(a.sessionDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := settlements[taskAttemptKey{TaskID: sub.taskID, Attempt: 1}]; got == nil || got.Outcome != string(SubAgentStateCompleted) {
		t.Fatalf("settlement after genuine completion = %#v, want attempt 1 completed", settlements)
	}
}

// TestLiveExpirySettleStaysCommittedWhenRegistryWriteDegraded pins the S4 fix:
// commitTerminalTaskFrom commits the journal, the runtime, and the in-memory
// record before it attempts the durable task-registry write, so a tasks.json
// write failure is a durability degradation, not a refused commit. The live
// WaitingOwner expiry must still report the settle as committed and continue its
// closeout; treating the error as "not committed" withdrew the prepared alert
// and skipped the requests/children/external-event closeout of a task that was
// already Cancelled.
func TestLiveExpirySettleStaysCommittedWhenRegistryWriteDegraded(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	hooks := &synchronizedTaskHookRecorder{}
	a.hookEngine = hooks
	sub := newControllableTestSubAgent(t, a, "task-live-expiry-degraded")
	sub.setState(SubAgentStateWaitingOwner, "needs main reply")
	a.noteSubAgentStateTransition(sub, SubAgentStateWaitingOwner)
	a.subs.mu.Lock()
	if rec := a.subs.taskRecords[sub.taskID]; rec != nil {
		rec.State = string(SubAgentStateWaitingOwner)
	}
	a.subs.mu.Unlock()
	reason := waitingOwnerExpiryClosedReasonPrefix + " (no reply within the wait limit)"

	restore := barrierTaskRegistryWrite(t, a.sessionDir)
	committed := a.settleLiveWaitingOwnerExpiry(sub, reason)
	restore()
	if !committed {
		t.Fatal("live expiry backed off although the terminal state committed (a degraded registry write is not a refused commit)")
	}
	rec := a.taskRecordByTaskID(sub.taskID)
	if rec == nil || rec.State != string(SubAgentStateCancelled) || rec.LatestSettlement == nil {
		t.Fatalf("record after degraded live expiry = %#v, want committed cancelled settlement", rec)
	}
	settlements, err := loadTaskSettlements(a.sessionDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := settlements[taskAttemptKey{TaskID: sub.taskID, Attempt: 1}]; got == nil || got.Outcome != string(SubAgentStateCancelled) {
		t.Fatalf("journal after degraded live expiry = %#v, want the cancelled settlement", settlements)
	}
	if got := hooks.snapshot(hook.OnTaskComplete); len(got) != 1 || got[0].Data.(map[string]any)["task_id"] != sub.taskID {
		t.Fatalf("completion after registry write failure = %#v, want one for %q", got, sub.taskID)
	}
}

// A completion that supersedes a settled cancel must keep the report the record
// already holds for it. closeExternalWorker persists the envelope before
// settling, so a superseding settlement that minted itself without it would
// clear result_ref and files_changed from the record the owner reads.
func TestSettleDetachedTerminalTaskCarriesCompletionWhenSuperseding(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-late-external")
	cancelled, _, err := a.commitTerminalTask(sub, SubAgentStateCancelled, "stopped by main agent", "stopped by main agent", nil)
	if err != nil {
		t.Fatalf("commitTerminalTask(cancelled): %v", err)
	}
	a.subs.mu.Lock()
	a.subs.taskRecords["task-late-external"].LastCompletion = &CompletionEnvelope{
		Summary:              "built and verified",
		ReportedFilesChanged: []string{"internal/a.go"},
	}
	a.subs.mu.Unlock()

	if got := a.settleDetachedTerminalTask("task-late-external", SubAgentStateCompleted, "built and verified", "task completed"); got != SubAgentStateCompleted {
		t.Fatalf("settle outcome = %q, want the late completion", got)
	}
	record := a.taskRecordByTaskID("task-late-external")
	if record == nil || record.State != string(SubAgentStateCompleted) {
		t.Fatalf("task record = %#v, want completed", record)
	}
	if record.LastCompletion == nil || record.LastCompletion.Summary != "built and verified" ||
		len(record.LastCompletion.ReportedFilesChanged) != 1 {
		t.Fatalf("record completion = %#v, want the report carried forward", record.LastCompletion)
	}
	loaded, err := loadTaskSettlements(a.sessionDir)
	if err != nil {
		t.Fatalf("loadTaskSettlements: %v", err)
	}
	settlement := loaded[taskAttemptKey{TaskID: "task-late-external", Attempt: 1}]
	if settlement == nil || settlement.Outcome != string(SubAgentStateCompleted) || settlement.TerminalRevision != cancelled.TerminalRevision+1 {
		t.Fatalf("journal settlement = %#v, want completed at revision %d", settlement, cancelled.TerminalRevision+1)
	}
	if settlement.Completion == nil || settlement.Completion.Summary != "built and verified" {
		t.Fatalf("settlement completion = %#v, want the report", settlement.Completion)
	}
}
