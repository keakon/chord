package agent

import (
	"testing"
	"time"

	"github.com/keakon/chord/internal/message"
)

func TestLiveSubAgentCancellationPersistsOneNotice(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-cancel-live")
	sub.setState(SubAgentStateRunning, "running")
	a.syncTaskRecordFromSub(sub, "")

	a.handleSubAgentCloseRequestedEvent(Event{
		Type:     EventSubAgentCloseRequested,
		SourceID: sub.instanceID,
		Payload: &SubAgentCloseRequestedPayload{
			Reason:       "stop requested",
			ClosedReason: "stopped by main agent",
			FinalState:   SubAgentStateCancelled,
		},
	})

	record := a.taskRecordByTaskID(sub.taskID)
	if record == nil || record.State != string(SubAgentStateCancelled) || !record.SettlementDurable {
		t.Fatalf("task record = %#v, want durable cancellation", record)
	}
	for _, msg := range sub.ctxMgr.Snapshot() {
		if msg.Kind == message.KindSubAgentCancellation {
			t.Fatalf("cancellation notice leaked into the model context: %#v", msg)
		}
	}
	assertCancellationNotice(t, a, sub.instanceID, sub.taskID, "stopped by main agent", "stop requested", 0)
	manager := a.recoveryManager()
	history, err := loadTaskHistoryMessages(manager, record, loadToolActivityStarted(manager))
	if err != nil {
		t.Fatalf("load task history: %v", err)
	}
	if _, _, found := findSubAgentCancellationMessage(history, sub.taskID, record.Attempt); !found {
		t.Fatalf("restored task history is missing cancellation notice: %#v", history)
	}

	a.appendSubAgentCancellationNotice(sub.instanceID, sub.taskID, 0)
	assertCancellationNotice(t, a, sub.instanceID, sub.taskID, "stopped by main agent", "stop requested", 0)
}

func TestSubAgentCancellationNoticeRequiresWinningCancelledSettlement(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-cancel-lost-race")
	sub.setState(SubAgentStateRunning, "running")
	if _, durable, err := a.commitTerminalTask(sub, SubAgentStateCompleted, "finished", "completed", nil); err != nil || !durable {
		t.Fatalf("commit completion: durable=%t err=%v", durable, err)
	}

	a.appendSubAgentCancellationNotice(sub.instanceID, sub.taskID, 0)
	messages, err := a.recoveryManager().LoadMessages(sub.instanceID)
	if err != nil {
		t.Fatalf("LoadMessages: %v", err)
	}
	for _, msg := range messages {
		if msg.Kind == message.KindSubAgentCancellation {
			t.Fatalf("cancelled card written for completed winner: %#v", msg)
		}
	}
}

func TestDetachedCancellationSettlementPersistsNotice(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-cancel-parked")
	sub.setState(SubAgentStateWaitingOwner, "waiting")
	a.syncTaskRecordFromSub(sub, "")
	a.subs.removeRuntime(sub.instanceID)

	if got := a.settleDetachedTerminalTask(sub.taskID, SubAgentStateCancelled, "stopped by user", "stopped by user"); got != SubAgentStateCancelled {
		t.Fatalf("detached settlement = %q, want cancelled", got)
	}
	assertCancellationNotice(t, a, sub.instanceID, sub.taskID, "stopped by user", "stopped by user", 0)
}

func TestSessionSwitchCancellationPersistsNotice(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-cancel-session-switch")
	sub.setState(SubAgentStateRunning, "running")
	a.syncTaskRecordFromSub(sub, "")

	a.terminateSubAgentForSessionSwitch(sub, sub.instanceID)
	assertCancellationNotice(t, a, sub.instanceID, sub.taskID, "terminated on session switch", "terminated on session switch", 0)
}

func TestRestoreMissingCancellationNoticeIsIdempotent(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-cancel-restore")
	sub.setState(SubAgentStateRunning, "running")
	a.syncTaskRecordFromSub(sub, "")

	if _, durable, err := a.commitTerminalTaskFromCommit(sub, "", SubAgentStateCancelled, "stopped by user", "stopped by user", nil); err != nil || !durable {
		t.Fatalf("commit cancellation before transcript write: durable=%t err=%v", durable, err)
	}
	a.subs.mu.Lock()
	record := a.subs.taskRecords[sub.taskID]
	record.CancellationDroppedInputs = 2
	a.subs.mu.Unlock()
	if err := a.persistTaskRegistry(); err != nil {
		t.Fatalf("persist cancellation metadata: %v", err)
	}

	a.restoreMissingSubAgentCancellationNotices()
	a.restoreMissingSubAgentCancellationNotices()
	assertCancellationNotice(t, a, sub.instanceID, sub.taskID, "stopped by user", "stopped by user", 2)
}

func TestSettlementDurabilityRetryPersistsCancellationNotice(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-cancel-durability-retry")
	sub.setState(SubAgentStateCancelled, "stopped by user")
	a.syncTaskRecordFromSub(sub, "stopped by user")
	key := taskAttemptKey{TaskID: sub.taskID, Attempt: 1}
	settlement := &TaskSettlement{
		TaskID:           sub.taskID,
		Attempt:          1,
		TerminalRevision: 2,
		Outcome:          string(SubAgentStateCancelled),
		Summary:          "stopped by user",
		SettledAt:        time.Now(),
	}
	a.subs.mu.Lock()
	record := a.subs.taskRecords[sub.taskID]
	record.State = string(SubAgentStateCancelled)
	record.ClosedReason = "stopped by user"
	record.LifecycleRevision = settlement.TerminalRevision
	record.LatestSettlement = cloneTaskSettlement(settlement)
	record.SettlementDurable = false
	a.subs.mu.Unlock()
	if err := a.persistTaskRegistry(); err != nil {
		t.Fatalf("persist undurable cancellation record: %v", err)
	}

	recordAfterRetry, err := a.retryTaskSettlementDurability(key)
	if err != nil {
		t.Fatalf("retryTaskSettlementDurability: %v", err)
	}
	if !recordAfterRetry.SettlementDurable {
		t.Fatalf("retried settlement is not durable: %+v", recordAfterRetry)
	}
	assertCancellationNotice(t, a, sub.instanceID, sub.taskID, "stopped by user", "stopped by user", 0)
}

func TestExternalCancellationNoticeRecordsDiscardedInputsOnce(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	configureExternalTestRuntime(t, a, "claude", `"*": allow`)
	worker := newTestExternalRuntime(t, a, "task-external-cancel")
	worker.agentDef = a.agentConfigs["external-worker"]
	worker.backend = *worker.agentDef.Backend
	worker.sessionEpoch = a.recoverySessionEpoch()
	worker.processEnded = true

	worker.promptMu.Lock()
	worker.inputs = []externalTaskInput{
		{ID: "input-1", Content: "queued one", State: externalInputQueued},
		{ID: "input-2", Content: "queued two", State: externalInputQueued},
	}
	worker.promptMu.Unlock()

	a.closeExternalWorker(worker, SubAgentStateCancelled, "stop requested", "stopped by main agent", nil, 0, false)
	record := a.taskRecordByTaskID(worker.taskID)
	if record == nil || record.State != string(SubAgentStateCancelled) || !record.SettlementDurable {
		t.Fatalf("external task record = %#v, want durable cancellation", record)
	}
	if len(record.ExternalSession.Inputs) != 2 ||
		record.ExternalSession.Inputs[0].State != externalInputDropped ||
		record.ExternalSession.Inputs[1].State != externalInputDropped ||
		record.CancellationDroppedInputs != 2 {
		t.Fatalf("external inputs after cancellation = %#v, want both dropped", record.ExternalSession.Inputs)
	}
	assertCancellationNotice(t, a, worker.instanceID, worker.taskID, "stopped by main agent", "stop requested", 2)

	a.closeExternalWorker(worker, SubAgentStateCancelled, "late stop", "stopped by main agent", nil, 0, false)
	assertCancellationNotice(t, a, worker.instanceID, worker.taskID, "stopped by main agent", "stop requested", 2)
}

func assertCancellationNotice(t *testing.T, a *MainAgent, agentID, taskID, actor, reason string, droppedInputs int) {
	t.Helper()
	messages, err := a.recoveryManager().LoadMessages(agentID)
	if err != nil {
		t.Fatalf("LoadMessages: %v", err)
	}
	var notices []message.Message
	for _, msg := range messages {
		if msg.Kind == message.KindSubAgentCancellation {
			notices = append(notices, msg)
		}
	}
	if len(notices) != 1 {
		t.Fatalf("cancellation notices = %d, want exactly one: %#v", len(notices), messages)
	}
	notice := notices[0]
	metadata := notice.SubAgentCancellation
	if notice.Role != message.RoleUser || notice.Content != "" || metadata == nil ||
		metadata.AgentID != agentID || metadata.TaskID != taskID || metadata.Attempt != 1 ||
		metadata.Actor != actor || metadata.Reason != reason || metadata.DroppedInputs != droppedInputs {
		t.Fatalf("cancellation notice = %#v, want metadata-only durable record", notice)
	}
}
