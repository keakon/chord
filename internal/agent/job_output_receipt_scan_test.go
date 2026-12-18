package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
)

func receiptScanLogLine(t *testing.T, msg message.Message) []byte {
	t.Helper()
	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("Marshal(log record): %v", err)
	}
	return append(data, '\n')
}

func receiptScanReceiptLine(t *testing.T, key tools.JobResultOutboxKey) []byte {
	t.Helper()
	return receiptScanLogLine(t, message.Message{
		Role:       message.RoleTool,
		ToolCallID: "call-" + key.JobID,
		ToolStatus: message.ToolStatusSuccess,
		JobOutputReceipt: &message.JobOutputReceipt{
			JobID: key.JobID, TaskID: key.TaskID, Attempt: key.Attempt,
		},
	})
}

func writeReceiptScanLog(t *testing.T, sessionDir, instanceID string, records ...[]byte) {
	t.Helper()
	agentsDir := filepath.Join(sessionDir, "agents")
	if err := os.MkdirAll(agentsDir, 0o700); err != nil {
		t.Fatalf("MkdirAll(agents): %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentsDir, instanceID+".jsonl"), slices.Concat(records...), 0o600); err != nil {
		t.Fatalf("WriteFile(%s log): %v", instanceID, err)
	}
}

func writeReceiptScanMeta(t *testing.T, sessionDir, instanceID, taskID string) {
	t.Helper()
	path := subAgentMetaPath(sessionDir, instanceID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("MkdirAll(meta dir): %v", err)
	}
	data, err := json.Marshal(subAgentMeta{InstanceID: instanceID, TaskID: taskID})
	if err != nil {
		t.Fatalf("Marshal(meta): %v", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("WriteFile(meta): %v", err)
	}
}

func receiptScanKey(sessionDir, taskID, jobID string) tools.JobResultOutboxKey {
	return tools.JobResultOutboxKey{SessionDir: sessionDir, TaskID: taskID, Attempt: 1, JobID: jobID}
}

func registryTaskRecord(taskID string, instances ...string) map[string]*DurableTaskRecord {
	return map[string]*DurableTaskRecord{taskID: {
		TaskID:           taskID,
		LatestInstanceID: instances[len(instances)-1],
		InstanceHistory:  instances,
	}}
}

// A torn tail is a write that never reported success, so it can hide no
// receipt: the committed prefix decides the row.
func TestCollectRestoredJobOutputReceiptsReadsCommittedPrefixBeforeTornTail(t *testing.T) {
	const taskID = "task-torn-tail"
	torn := []byte(`{"role":"assistant","content":"partial`)
	t.Run("no receipt replays", func(t *testing.T) {
		sessionDir := t.TempDir()
		key := receiptScanKey(sessionDir, taskID, "job-torn-unconsumed")
		writeReceiptScanLog(t, sessionDir, "builder-1",
			receiptScanLogLine(t, message.Message{Role: message.RoleUser, Content: "work"}), torn)
		rm := recovery.NewRecoveryManager(sessionDir)
		defer rm.Close()

		receipts, failures := collectRestoredJobOutputReceipts(sessionDir, rm, nil, nil, nil,
			registryTaskRecord(taskID, "builder-1"), []tools.JobResultOutboxEntry{{Key: key}})
		if len(receipts) != 0 || len(failures) != 0 {
			t.Fatalf("receipt scan = (receipts=%+v, failures=%v), want a replayable row", receipts, failures)
		}
	})
	t.Run("committed receipt confirms", func(t *testing.T) {
		sessionDir := t.TempDir()
		key := receiptScanKey(sessionDir, taskID, "job-torn-consumed")
		writeReceiptScanLog(t, sessionDir, "builder-1", receiptScanReceiptLine(t, key), torn)
		rm := recovery.NewRecoveryManager(sessionDir)
		defer rm.Close()

		receipts, failures := collectRestoredJobOutputReceipts(sessionDir, rm, nil, nil, nil,
			nil, []tools.JobResultOutboxEntry{{Key: key}})
		if len(failures) != 0 || !slices.Contains(receipts, key) {
			t.Fatalf("receipt scan = (receipts=%+v, failures=%v), want the committed receipt", receipts, failures)
		}
	})
}

// Without a registry, instance meta still scopes an unreadable log to its own
// task; only a log nobody owns can hide another task's receipt.
func TestCollectRestoredJobOutputReceiptsScopesUnreadableLogsToTheirOwner(t *testing.T) {
	const (
		taskID      = "task-pending"
		otherTaskID = "task-other"
	)
	for _, tc := range []struct {
		name        string
		brokenOwner string
		wantDefer   bool
	}{
		{name: "other task log", brokenOwner: otherTaskID},
		{name: "unowned log", wantDefer: true},
		{name: "own log", brokenOwner: taskID, wantDefer: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessionDir := t.TempDir()
			key := receiptScanKey(sessionDir, taskID, "job-pending")
			writeReceiptScanLog(t, sessionDir, "builder-1",
				receiptScanLogLine(t, message.Message{Role: message.RoleUser, Content: "work"}))
			writeReceiptScanMeta(t, sessionDir, "builder-1", taskID)
			writeReceiptScanLog(t, sessionDir, "builder-9", []byte("not json\n"),
				receiptScanLogLine(t, message.Message{Role: message.RoleUser, Content: "after damage"}))
			if tc.brokenOwner != "" {
				writeReceiptScanMeta(t, sessionDir, "builder-9", tc.brokenOwner)
			}
			rm := recovery.NewRecoveryManager(sessionDir)
			defer rm.Close()

			receipts, failures := collectRestoredJobOutputReceipts(sessionDir, rm, nil, nil, nil,
				nil, []tools.JobResultOutboxEntry{{Key: key}})
			if len(receipts) != 0 {
				t.Fatalf("receipts = %+v, want none", receipts)
			}
			if _, deferred := failures[taskID]; deferred != tc.wantDefer {
				t.Fatalf("failures = %v, want deferred=%v for %q", failures, tc.wantDefer, taskID)
			}
		})
	}
}

// The registry may lag a newly allocated instance; its meta still names the
// task, so a receipt written there settles the row.
func TestCollectRestoredJobOutputReceiptsReadsInstanceMissingFromRegistry(t *testing.T) {
	const taskID = "task-registry-lag"
	sessionDir := t.TempDir()
	key := receiptScanKey(sessionDir, taskID, "job-registry-lag")
	writeReceiptScanLog(t, sessionDir, "builder-1",
		receiptScanLogLine(t, message.Message{Role: message.RoleUser, Content: "work"}))
	writeReceiptScanLog(t, sessionDir, "builder-2", receiptScanReceiptLine(t, key))
	writeReceiptScanMeta(t, sessionDir, "builder-2", taskID)
	rm := recovery.NewRecoveryManager(sessionDir)
	defer rm.Close()

	receipts, failures := collectRestoredJobOutputReceipts(sessionDir, rm, nil, nil, nil,
		registryTaskRecord(taskID, "builder-1"), []tools.JobResultOutboxEntry{{Key: key}})
	if len(failures) != 0 || !slices.Contains(receipts, key) {
		t.Fatalf("receipt scan = (receipts=%+v, failures=%v), want the meta-owned receipt", receipts, failures)
	}
}

func writeWaitingJobRestoreFixture(t *testing.T, projectRoot, name string, logTail []byte) (string, string) {
	t.Helper()
	restoreJobs := tools.ResetJobRegistryForTest()
	t.Cleanup(restoreJobs)
	sessionDir := testProjectSessionDir(t, projectRoot, name)
	const taskID, jobID, instanceID = "task-waiting-restore", "job-waiting-restore", "builder-1"
	rm := recovery.NewRecoveryManager(sessionDir)
	if err := rm.PersistMessage("main", message.Message{Role: message.RoleUser, Content: "Resume"}); err != nil {
		t.Fatalf("PersistMessage(main): %v", err)
	}
	if err := rm.PersistMessage(instanceID, message.Message{Role: message.RoleUser, Content: "Wait for the job"}); err != nil {
		t.Fatalf("PersistMessage(%s): %v", instanceID, err)
	}
	if err := rm.Close(); err != nil {
		t.Fatalf("Close recovery manager: %v", err)
	}
	f, err := os.OpenFile(filepath.Join(sessionDir, "agents", instanceID+".jsonl"), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("OpenFile(%s log): %v", instanceID, err)
	}
	if _, err := f.Write(logTail); err != nil {
		t.Fatalf("append log tail: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close log: %v", err)
	}
	if err := persistDurableTaskRecords(sessionDir, map[string]*DurableTaskRecord{taskID: {
		TaskID:           taskID,
		TaskDesc:         "wait for a background job",
		State:            string(SubAgentStateWaitingJob),
		ResumePolicy:     durableTaskResumePolicy(SubAgentStateWaitingJob),
		LatestInstanceID: instanceID,
		InstanceHistory:  []string{instanceID},
		Attempt:          1,
		PendingJobIDs:    []string{jobID},
	}}); err != nil {
		t.Fatalf("persist durable task records: %v", err)
	}
	if _, err := tools.WriteJobResultOutbox(&tools.JobFinishedPayload{
		BackgroundID: jobID, AgentID: instanceID, TaskID: taskID, TaskAttempt: 1,
		SessionDir: sessionDir, Status: "completed", Message: "completed",
	}); err != nil {
		t.Fatalf("WriteJobResultOutbox: %v", err)
	}
	return sessionDir, taskID
}

// A crash mid-append must not strand a waiting task's durable result.
func TestRestoreReplaysWaitingJobResultPastTornTail(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir, taskID := writeWaitingJobRestoreFixture(t, projectRoot, "waiting-torn-tail", []byte(`{"role":"assistant","content":"partial`))

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}
	mailbox, err := loadSubAgentMailboxMessages(sessionDir)
	if err != nil {
		t.Fatalf("load mailbox: %v", err)
	}
	if len(mailbox) != 1 || mailbox[0].TaskID != taskID {
		t.Fatalf("mailbox = %#v, want the waiting task's result replayed", mailbox)
	}
}

// When the task's own log is damaged before any receipt could be read, the
// result cannot replay safely; the wait must stay visible instead of waking
// the task without its result.
func TestRestoreKeepsWaitVisibleWhenResultReplayIsDeferred(t *testing.T) {
	projectRoot := t.TempDir()
	damage := []byte("not json\n")
	sessionDir, taskID := writeWaitingJobRestoreFixture(t, projectRoot, "waiting-deferred", damage)

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}
	mailbox, err := loadSubAgentMailboxMessages(sessionDir)
	if err != nil {
		t.Fatalf("load mailbox: %v", err)
	}
	if len(mailbox) != 0 {
		t.Fatalf("mailbox = %#v, want the deferred result kept out of the mailbox", mailbox)
	}
	if !tools.JobResultOutboxExists(sessionDir, "job-waiting-restore") {
		t.Fatal("deferred result must stay in the outbox")
	}
	rec := a.taskRecordByTaskID(taskID)
	if rec == nil || SubAgentState(rec.State) != SubAgentStateWaitingJob || !slices.Contains(rec.PendingJobIDs, "job-waiting-restore") {
		t.Fatalf("task record = %+v, want the wait and its pending job kept", rec)
	}
	var reported error
	for _, event := range drainAgentEvents(a.outputCh) {
		if errEvent, ok := event.(ErrorEvent); ok && strings.Contains(errEvent.Err.Error(), "waiting-job recovery is blocked") {
			reported = errEvent.Err
		}
	}
	if reported == nil || !strings.Contains(reported.Error(), "job output receipt scan is incomplete") ||
		!strings.Contains(reported.Error(), "read message log") {
		t.Fatalf("reported error = %v, want the blocked wait surfaced with the transcript read failure", reported)
	}
}
