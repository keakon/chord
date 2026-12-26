package agent

import (
	"errors"
	"testing"
	"time"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
)

func TestRetryFailuresConfirmsJobOutputReceiptWithoutRepeatingAfter(t *testing.T) {
	restoreJobs := tools.ResetJobRegistryForTest()
	defer restoreJobs()

	sessionDir := t.TempDir()
	manager := recovery.NewRecoveryManager(sessionDir)
	defer manager.Close()

	key := tools.JobResultOutboxKey{
		SessionDir: sessionDir,
		TaskID:     "task-test",
		Attempt:    1,
		JobID:      "job-output-receipt-test",
	}
	if _, err := tools.WriteJobResultOutbox(&tools.JobFinishedPayload{
		BackgroundID: key.JobID,
		AgentID:      "worker-test",
		TaskID:       key.TaskID,
		TaskAttempt:  key.Attempt,
		SessionDir:   key.SessionDir,
		Status:       "completed",
		Message:      "completed",
	}); err != nil {
		t.Fatalf("WriteJobResultOutbox: %v", err)
	}

	msg := message.Message{
		Role:       message.RoleTool,
		ToolCallID: "call-job-output-test",
		ToolStatus: string(message.ToolStatusSuccess),
		JobOutputReceipt: &message.JobOutputReceipt{
			JobID:   key.JobID,
			TaskID:  key.TaskID,
			Attempt: key.Attempt,
		},
	}
	afterCalls := 0
	pump := &persistencePump{
		failures: []persistFailure{{
			entry: persistEntry{
				agentID:          "worker-test",
				msg:              msg,
				recovery:         manager,
				jobOutputReceipt: &key,
				after:            func(error) { afterCalls++ },
			},
			err: &recovery.PersistWriteError{RetrySafe: true, Cause: errors.New("append failed before writing")},
		}},
	}

	if err := pump.retryFailuresWithCallback(manager, nil); err != nil {
		t.Fatalf("retryFailures: %v", err)
	}
	if afterCalls != 0 {
		t.Fatalf("generic after callback called %d times on safe retry, want 0", afterCalls)
	}
	if tools.JobResultOutboxExists(sessionDir, key.JobID) {
		t.Fatal("successful retry must confirm the durable result row and remove its outbox")
	}
	messages, err := manager.LoadMessages("worker-test")
	if err != nil {
		t.Fatalf("LoadMessages: %v", err)
	}
	if len(messages) != 1 || messages[0].JobOutputReceipt == nil ||
		*messages[0].JobOutputReceipt != *msg.JobOutputReceipt {
		t.Fatalf("persisted tool result = %+v, want the successful receipt row", messages)
	}
}

func TestCollectJobOutputReceiptsRequiresSuccessfulOwnedTranscriptRows(t *testing.T) {
	sessionDir := t.TempDir()
	mainReceipt := message.Message{
		Role:       message.RoleTool,
		ToolCallID: "call-main",
		ToolStatus: string(message.ToolStatusSuccess),
		JobOutputReceipt: &message.JobOutputReceipt{
			JobID: "job-main",
		},
	}
	subReceipt := message.Message{
		Role:       message.RoleTool,
		ToolCallID: "call-sub",
		ToolStatus: string(message.ToolStatusSuccess),
		JobOutputReceipt: &message.JobOutputReceipt{
			JobID:   "job-sub",
			TaskID:  "task-test",
			Attempt: 3,
		},
	}
	ignored := []message.Message{
		{Role: message.RoleTool, ToolCallID: "call-error", ToolStatus: string(message.ToolStatusError), JobOutputReceipt: mainReceipt.JobOutputReceipt},
		{Role: message.RoleTool, ToolCallID: "call-unknown", ToolStatus: string(message.ToolStatusSuccess), ToolRecoveryState: message.ToolRecoveryStateOutcomeUnknown, JobOutputReceipt: mainReceipt.JobOutputReceipt},
		{Role: message.RoleTool, ToolCallID: " \t", ToolStatus: string(message.ToolStatusSuccess), JobOutputReceipt: mainReceipt.JobOutputReceipt},
		{Role: message.RoleAssistant, ToolCallID: "call-assistant", ToolStatus: string(message.ToolStatusSuccess), JobOutputReceipt: mainReceipt.JobOutputReceipt},
		{Role: message.RoleTool, ToolCallID: "call-main-task", ToolStatus: string(message.ToolStatusSuccess), JobOutputReceipt: subReceipt.JobOutputReceipt},
	}

	got := collectJobOutputReceipts(sessionDir, append([]message.Message{mainReceipt}, ignored...), []loadedSubAgentState{
		{TaskID: "task-test", Messages: append([]message.Message{subReceipt}, ignored...)},
	})
	want := map[tools.JobResultOutboxKey]struct{}{
		{SessionDir: sessionDir, JobID: "job-main"}:                                 {},
		{SessionDir: sessionDir, TaskID: "task-test", Attempt: 3, JobID: "job-sub"}: {},
	}
	if len(got) != len(want) {
		t.Fatalf("collected receipt keys = %+v, want exactly %+v", got, want)
	}
	for _, key := range got {
		if _, ok := want[key]; !ok {
			t.Fatalf("unexpected collected receipt key %+v", key)
		}
	}
}

func TestProjectConsumedBackgroundResultsMatchesExactOwnerAttempt(t *testing.T) {
	mainReceipt := message.Message{
		Role:       message.RoleTool,
		ToolCallID: "call-main",
		ToolStatus: string(message.ToolStatusSuccess),
		JobOutputReceipt: &message.JobOutputReceipt{
			JobID: "job-main",
		},
	}
	taskReceipt := message.Message{
		Role:       message.RoleTool,
		ToolCallID: "call-task",
		ToolStatus: string(message.ToolStatusSuccess),
		JobOutputReceipt: &message.JobOutputReceipt{
			JobID:   "job-task",
			TaskID:  "task-a",
			Attempt: 2,
		},
	}
	legacyTaskReceipt := message.Message{
		Role:       message.RoleTool,
		ToolCallID: "call-task-legacy",
		ToolStatus: string(message.ToolStatusSuccess),
		JobOutputReceipt: &message.JobOutputReceipt{
			JobID:   "job-task-legacy",
			TaskID:  "task-a",
			Attempt: 2,
		},
	}
	background := func(jobID, taskID string, attempt uint64) message.Message {
		return message.Message{
			Role:    message.RoleUser,
			Kind:    message.KindBackgroundResult,
			Content: "[Background job " + jobID + " finished]\nStatus: completed",
			Mailbox: &message.MailboxMetadata{
				MessageID:     tools.JobResultMessageID(jobID),
				SourceTaskID:  taskID,
				SourceAttempt: attempt,
			},
		}
	}
	mainResult := background("job-main", "", 0)
	taskResult := background("job-task", "task-a", 2)
	wrongAttempt := background("job-task", "task-a", 1)
	otherTask := background("job-task", "task-b", 2)
	legacyTaskResult := message.Message{
		Role:    message.RoleUser,
		Kind:    message.KindBackgroundResult,
		Content: "[Background job job-task-legacy finished]\nStatus: completed",
		Mailbox: &message.MailboxMetadata{
			MessageID:     tools.JobResultMessageID("job-task-legacy"),
			TaskID:        "task-a",
			TargetAttempt: 2,
		},
	}
	messages := []message.Message{
		mainReceipt, taskReceipt, legacyTaskReceipt, mainResult, taskResult, wrongAttempt, otherTask, legacyTaskResult,
	}

	mainProjection := projectConsumedBackgroundResults(messages, "")
	if len(mainProjection) != 7 || mainProjection[3].Mailbox.MessageID != tools.JobResultMessageID("job-task") ||
		mainProjection[4].Mailbox.SourceAttempt != 1 || mainProjection[5].Mailbox.SourceTaskID != "task-b" ||
		mainProjection[6].Mailbox.MessageID != tools.JobResultMessageID("job-task-legacy") {
		t.Fatalf("main projection = %+v, want only the main job result removed", mainProjection)
	}
	taskProjection := projectConsumedBackgroundResults(messages, "task-a")
	if len(taskProjection) != 6 || taskProjection[3].Mailbox.MessageID != tools.JobResultMessageID("job-main") ||
		taskProjection[4].Mailbox.SourceAttempt != 1 || taskProjection[5].Mailbox.SourceTaskID != "task-b" {
		t.Fatalf("task projection = %+v, want only task-a's exact job attempt removed", taskProjection)
	}
}

func TestProjectConsumedBackgroundResultsIncludesTurnOverlayRows(t *testing.T) {
	receipt := message.Message{
		Role:       message.RoleTool,
		ToolCallID: "call-main",
		ToolStatus: string(message.ToolStatusSuccess),
		JobOutputReceipt: &message.JobOutputReceipt{
			JobID: "job-overlay",
		},
	}
	overlay := message.Message{
		Role:    message.RoleUser,
		Kind:    message.KindBackgroundResult,
		Content: "[Background job job-overlay finished]\nStatus: completed",
		Mailbox: &message.MailboxMetadata{
			MessageID: tools.JobResultMessageID("job-overlay"),
		},
	}
	request := append([]message.Message{receipt}, overlay)
	request = projectConsumedBackgroundResults(request, "")
	if len(request) != 1 || request[0].JobOutputReceipt == nil {
		t.Fatalf("projected request = %+v, want only the durable job_output receipt", request)
	}
}

func TestProjectConsumedBackgroundResultsIgnoresFailedAndRecoveryReceipts(t *testing.T) {
	receipt := func(callID, status, recoveryState string) message.Message {
		return message.Message{
			Role:              message.RoleTool,
			ToolCallID:        callID,
			ToolStatus:        status,
			ToolRecoveryState: recoveryState,
			JobOutputReceipt:  &message.JobOutputReceipt{JobID: "job-not-consumed"},
		}
	}
	background := message.Message{
		Role:    message.RoleUser,
		Kind:    message.KindBackgroundResult,
		Content: "[Background job job-not-consumed finished]\nStatus: completed",
		Mailbox: &message.MailboxMetadata{
			MessageID: tools.JobResultMessageID("job-not-consumed"),
		},
	}
	messages := []message.Message{
		receipt("call-error", string(message.ToolStatusError), ""),
		receipt("call-unknown", string(message.ToolStatusSuccess), message.ToolRecoveryStateOutcomeUnknown),
		background,
	}
	if got := projectConsumedBackgroundResults(messages, ""); len(got) != len(messages) {
		t.Fatalf("failed/uncertain receipts removed a background result: %+v", got)
	}
}

func TestCompactionReceiptBoundaryConfirmsDroppedAndRetainedRows(t *testing.T) {
	restoreJobs := tools.ResetJobRegistryForTest()
	defer restoreJobs()

	sessionDir := t.TempDir()
	key := tools.JobResultOutboxKey{
		SessionDir: sessionDir,
		TaskID:     "task-test",
		Attempt:    1,
		JobID:      "job-output-receipt-compaction",
	}
	writeOutbox := func() {
		t.Helper()
		if _, err := tools.WriteJobResultOutbox(&tools.JobFinishedPayload{
			BackgroundID: key.JobID,
			AgentID:      "worker-test",
			TaskID:       key.TaskID,
			TaskAttempt:  key.Attempt,
			SessionDir:   key.SessionDir,
			Status:       "completed",
			Message:      "completed",
		}); err != nil {
			t.Fatalf("WriteJobResultOutbox: %v", err)
		}
	}
	row := message.Message{
		Role:       message.RoleTool,
		ToolCallID: "call-job-output-compaction",
		ToolStatus: string(message.ToolStatusSuccess),
		JobOutputReceipt: &message.JobOutputReceipt{
			JobID:   key.JobID,
			TaskID:  key.TaskID,
			Attempt: key.Attempt,
		},
	}

	writeOutbox()
	if err := settleDroppedJobOutputReceipts(sessionDir, key.TaskID, true, []message.Message{row}, nil); err != nil {
		t.Fatalf("settle dropped receipt: %v", err)
	}
	if tools.JobResultOutboxExists(sessionDir, key.JobID) {
		t.Fatal("dropped persisted receipt must clean its matching outbox before rewrite")
	}

	writeOutbox()
	if err := settleDroppedJobOutputReceipts(sessionDir, key.TaskID, true, []message.Message{row}, []message.Message{row}); err != nil {
		t.Fatalf("settle retained receipt: %v", err)
	}
	if !tools.JobResultOutboxExists(sessionDir, key.JobID) {
		t.Fatal("retained receipt must not be confirmed before rewritten history is published")
	}
	confirmRetainedJobOutputReceipts(sessionDir, key.TaskID, true, []message.Message{row})
	if tools.JobResultOutboxExists(sessionDir, key.JobID) {
		t.Fatal("published retained receipt must retry its outbox cleanup")
	}
}

func TestRestoredWaitingJobReceiptMatchesExactOwnerAttempt(t *testing.T) {
	restoreJobs := tools.ResetJobRegistryForTest()
	defer restoreJobs()

	a := newTestMainAgent(t, t.TempDir())
	taskID := "task-receipt-restore"
	jobID := "job-receipt-restore"
	attempt := uint64(3)
	a.setTaskRecords(map[string]*DurableTaskRecord{
		taskID: {
			TaskID:        taskID,
			Attempt:       attempt,
			State:         string(SubAgentStateWaitingJob),
			PendingJobIDs: []string{jobID},
		},
	})
	receipt := tools.JobResultOutboxKey{
		SessionDir: a.SessionDir(),
		TaskID:     taskID,
		Attempt:    attempt,
		JobID:      jobID,
	}

	a.reconcileRestoredWaitingJobTasks(a.SessionDir(), nil, nil, nil, []tools.JobResultOutboxKey{receipt}, nil)
	record := waitingJobRecordForTest(t, a, taskID)
	if record.State != string(SubAgentStateIdle) || len(record.PendingJobIDs) != 0 {
		t.Fatalf("exact receipt left task state=%q pending=%v, want idle with no pending jobs", record.State, record.PendingJobIDs)
	}
	wrongAttempt := receipt
	wrongAttempt.Attempt++
	if restoredWaitingJobReceiptDurable([]tools.JobResultOutboxKey{receipt}, a.SessionDir(), taskID, wrongAttempt.Attempt, jobID) {
		t.Fatal("receipt from an older attempt matched the current wait")
	}
}

func TestRestoreReceiptSuppressesMatchingOutboxReplay(t *testing.T) {
	restoreJobs := tools.ResetJobRegistryForTest()
	defer restoreJobs()

	a := newTestMainAgent(t, t.TempDir())
	key := tools.JobResultOutboxKey{
		SessionDir: a.SessionDir(),
		TaskID:     "task-receipt-replay",
		Attempt:    1,
		JobID:      "job-receipt-replay",
	}
	entry, err := tools.WriteJobResultOutbox(&tools.JobFinishedPayload{
		BackgroundID: key.JobID,
		AgentID:      "worker-test",
		TaskID:       key.TaskID,
		TaskAttempt:  key.Attempt,
		SessionDir:   key.SessionDir,
		Status:       "completed",
		Message:      "completed",
	})
	if err != nil {
		t.Fatalf("WriteJobResultOutbox: %v", err)
	}

	a.replayRestoredJobResultOutbox(nil, []tools.JobResultOutboxEntry{entry}, []tools.JobResultOutboxKey{key}, nil)
	if tools.JobResultOutboxExists(key.SessionDir, key.JobID) {
		t.Fatal("receipt-covered outbox was not cleaned")
	}
	rows, err := loadSubAgentMailboxMessages(key.SessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("receipt-covered outbox was replayed as %d mailbox rows", len(rows))
	}
}

func TestSubAgentJobOutputReceiptNotConfirmedAfterSessionFreeze(t *testing.T) {
	restoreJobs := tools.ResetJobRegistryForTest()
	defer restoreJobs()

	sessionDir := t.TempDir()
	key := tools.JobResultOutboxKey{
		SessionDir: sessionDir,
		TaskID:     "task-frozen",
		Attempt:    1,
		JobID:      "job-frozen",
	}
	if _, err := tools.WriteJobResultOutbox(&tools.JobFinishedPayload{
		BackgroundID: key.JobID,
		AgentID:      "worker-test",
		TaskID:       key.TaskID,
		TaskAttempt:  key.Attempt,
		SessionDir:   key.SessionDir,
		Status:       "completed",
		Message:      "completed",
	}); err != nil {
		t.Fatalf("WriteJobResultOutbox: %v", err)
	}

	a := &MainAgent{
		persist:      newPersistencePump(2),
		stoppingCh:   make(chan struct{}),
		sessionEpoch: 1,
	}
	a.installRecoveryManager(nil)
	a.startPersistLoop()
	t.Cleanup(func() {
		a.persist.closeUntil(nil)
		<-a.persist.done
	})
	sub := &SubAgent{parent: a, instanceID: "worker-test", sessionEpoch: 0}
	msg := message.Message{
		Role:       message.RoleTool,
		ToolCallID: "call-job-output-frozen",
		ToolStatus: string(message.ToolStatusSuccess),
		JobOutputReceipt: &message.JobOutputReceipt{
			JobID:   key.JobID,
			TaskID:  key.TaskID,
			Attempt: key.Attempt,
		},
	}
	after := jobOutputReceiptAfterPersistence(msg, &key)
	persisted := make(chan error, 1)
	if !sub.parent.persistAsyncForEpochWithJobOutputReceipt(sub.sessionEpoch, sub.instanceID, msg, &key, func(err error) {
		after(err)
		persisted <- err
	}) {
		t.Fatal("frozen SubAgent receipt was not queued for fail-closed persistence")
	}
	select {
	case err := <-persisted:
		if err == nil {
			t.Fatal("receipt writer callback error = nil without a manager after session freeze")
		}
	case <-time.After(time.Second):
		t.Fatal("receipt writer did not report the frozen-session persistence failure")
	}
	if !tools.JobResultOutboxExists(sessionDir, key.JobID) {
		t.Fatal("receipt outbox was removed without a durable transcript write")
	}
}
