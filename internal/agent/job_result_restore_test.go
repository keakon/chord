package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
)

func writeBackgroundResultMailboxRow(t *testing.T, sessionDir, messageID, summary string) {
	t.Helper()
	path := filepath.Join(sessionDir, "subagents", "mailbox.jsonl")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("OpenFile(mailbox.jsonl): %v", err)
	}
	err = json.NewEncoder(f).Encode(SubAgentMailboxMessage{
		MessageID:   messageID,
		Kind:        SubAgentMailboxKindBackgroundResult,
		Priority:    SubAgentMailboxPriorityNotify,
		MessageType: AgentMessageTypeNotice,
		Summary:     summary,
		CreatedAt:   time.Now(),
	})
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatalf("append background_result mailbox row: %v", err)
	}
}

// A background result queued behind a busy turn is durable before it is shown,
// so a restart replays it instead of dropping it.
func TestRestoreReplaysUndeliveredBackgroundResult(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "background-result-replay")
	if err := os.MkdirAll(filepath.Join(sessionDir, "subagents"), 0o755); err != nil {
		t.Fatalf("MkdirAll(subagents): %v", err)
	}
	rm := recovery.NewRecoveryManager(sessionDir)
	if err := rm.PersistMessage("main", message.Message{Role: message.RoleUser, Content: "Investigate the flaky test"}); err != nil {
		t.Fatalf("PersistMessage(main): %v", err)
	}
	rm.Close()
	writeBackgroundResultMailboxRow(t, sessionDir, "background-job-1", "Run production build")

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}
	queued := append([]SubAgentMailboxMessage{}, a.subAgentInbox.urgent...)
	queued = append(queued, a.subAgentInbox.normal...)
	if len(queued) != 1 || queued[0].Kind != SubAgentMailboxKindBackgroundResult {
		t.Fatalf("restored main inbox = %#v, want the undelivered background result", queued)
	}

	if !a.stageNextSubAgentMailboxBatch() {
		// Restore parks delivery until the next user interaction; unpause to
		// exercise the boundary delivery the parked state allows.
		a.mailboxDeliveryPaused.Store(false)
		if !a.stageNextSubAgentMailboxBatch() {
			t.Fatal("staging the restored background result failed")
		}
	}
	overlays := a.buildTurnOverlayMessages()
	if len(overlays) != 1 || overlays[0].Kind != message.KindBackgroundResult {
		t.Fatalf("restored delivery overlays = %#v, want one KindBackgroundResult message", overlays)
	}
	if !containsBackgroundResultContent(a.ctxMgr.Snapshot(), "Run production build") {
		t.Fatalf("context = %#v, want the replayed background result", a.ctxMgr.Snapshot())
	}
}

// A background result whose transcript row is already durable was seen by the
// model; restoring must not replay it even though its consumed ack never
// landed before the crash.
func TestRestoreSkipsDeliveredBackgroundResult(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "background-result-delivered")
	if err := os.MkdirAll(filepath.Join(sessionDir, "subagents"), 0o755); err != nil {
		t.Fatalf("MkdirAll(subagents): %v", err)
	}
	const messageID = "background-job-1"
	const content = "[Background job background-job-1 finished]\n\nDescription: Run production build\nStatus: completed (exit code 0)"
	rm := recovery.NewRecoveryManager(sessionDir)
	for _, msg := range []message.Message{
		{Role: message.RoleUser, Content: "Investigate the flaky test"},
		{
			Role:    message.RoleUser,
			Kind:    message.KindBackgroundResult,
			Content: content,
			Mailbox: &message.MailboxMetadata{MessageID: messageID, Kind: string(SubAgentMailboxKindBackgroundResult)},
		},
	} {
		if err := rm.PersistMessage("main", msg); err != nil {
			t.Fatalf("PersistMessage(main): %v", err)
		}
	}
	rm.Close()
	writeBackgroundResultMailboxRow(t, sessionDir, messageID, "Run production build")

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}
	queued := append([]SubAgentMailboxMessage{}, a.subAgentInbox.urgent...)
	queued = append(queued, a.subAgentInbox.normal...)
	if len(queued) != 0 {
		t.Fatalf("restored main inbox = %#v, want nothing: the result is already durable in the transcript", queued)
	}
}

func TestRestoreDefersOnlyTheTaskWhoseInstanceLogIsUnreadable(t *testing.T) {
	restoreJobs := tools.ResetJobRegistryForTest()
	defer restoreJobs()

	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "receipt-scan-failure")
	rm := recovery.NewRecoveryManager(sessionDir)
	if err := rm.PersistMessage("main", message.Message{Role: message.RoleUser, Content: "Resume this session"}); err != nil {
		t.Fatalf("PersistMessage(main): %v", err)
	}
	const (
		taskID         = "task-receipt-scan-failure"
		oldInstance    = "builder-1"
		latestInstance = "builder-2"
		jobID          = "job-receipt-scan-failure"
		callID         = "call-job-receipt-scan-failure"
	)
	if err := rm.PersistMessage(oldInstance, message.Message{
		Role: message.RoleTool, ToolCallID: callID, ToolStatus: message.ToolStatusSuccess,
		JobOutputReceipt: &message.JobOutputReceipt{JobID: jobID, TaskID: taskID, Attempt: 1},
	}); err != nil {
		t.Fatalf("PersistMessage(old instance receipt): %v", err)
	}
	if err := rm.Close(); err != nil {
		t.Fatalf("Close recovery manager: %v", err)
	}
	latestTranscriptPath := filepath.Join(sessionDir, "agents", latestInstance+".jsonl")
	if err := os.Symlink(latestTranscriptPath, latestTranscriptPath); err != nil {
		t.Fatalf("create latest transcript symlink loop: %v", err)
	}
	if err := persistDurableTaskRecords(sessionDir, map[string]*DurableTaskRecord{
		taskID: {
			TaskID:           taskID,
			TaskDesc:         "resume prior work",
			State:            string(SubAgentStateIdle),
			ResumePolicy:     taskResumePolicyNotify,
			LatestInstanceID: latestInstance,
			InstanceHistory:  []string{oldInstance, latestInstance},
			Attempt:          1,
		},
	}); err != nil {
		t.Fatalf("persist durable task records: %v", err)
	}
	probeManager := recovery.NewRecoveryManager(sessionDir)
	records, err := loadDurableTaskRecords(sessionDir)
	if err != nil {
		t.Fatalf("load durable task records for probe: %v", err)
	}
	if _, err := loadTaskHistoryMessages(probeManager, records[taskID], nil); err == nil {
		t.Fatal("loadTaskHistoryMessages succeeded despite the unreadable latest instance")
	}
	if err := probeManager.Close(); err != nil {
		t.Fatalf("close probe recovery manager: %v", err)
	}
	entry, err := tools.WriteJobResultOutbox(&tools.JobFinishedPayload{
		BackgroundID: jobID,
		AgentID:      oldInstance,
		TaskID:       taskID,
		TaskAttempt:  1,
		SessionDir:   sessionDir,
		Status:       "completed",
		Message:      "confirmed result",
	})
	if err != nil {
		t.Fatalf("WriteJobResultOutbox: %v", err)
	}
	deferredEntry, err := tools.WriteJobResultOutbox(&tools.JobFinishedPayload{
		BackgroundID: "job-receipt-scan-deferred",
		AgentID:      latestInstance,
		TaskID:       taskID,
		TaskAttempt:  1,
		SessionDir:   sessionDir,
		Status:       "completed",
		Message:      "deferred result",
	})
	if err != nil {
		t.Fatalf("WriteJobResultOutbox(deferred): %v", err)
	}
	unrelatedEntry, err := tools.WriteJobResultOutbox(&tools.JobFinishedPayload{
		BackgroundID: "job-receipt-scan-unrelated",
		AgentID:      "builder-other",
		TaskID:       "task-receipt-scan-unrelated",
		TaskAttempt:  1,
		SessionDir:   sessionDir,
		Status:       "completed",
		Message:      "unrelated result",
	})
	if err != nil {
		t.Fatalf("WriteJobResultOutbox(unrelated): %v", err)
	}

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}
	mailbox, err := loadSubAgentMailboxMessages(sessionDir)
	if err != nil {
		t.Fatalf("load mailbox after restore: %v", err)
	}
	if len(mailbox) != 1 || mailbox[0].MessageID != unrelatedEntry.MessageID {
		t.Fatalf("restore mailbox = %#v, want only the unrelated task's result replayed", mailbox)
	}
	if tools.JobResultOutboxExists(sessionDir, entry.Key.JobID) {
		t.Fatal("exact receipt found in an older transcript must confirm its outbox despite another unreadable transcript")
	}
	if !tools.JobResultOutboxExists(sessionDir, deferredEntry.Key.JobID) {
		t.Fatal("an outbox row whose task has an unreadable instance log must remain pending")
	}
	for _, content := range []string{"confirmed result", "deferred result"} {
		if containsBackgroundResultContent(a.ctxMgr.Snapshot(), content) {
			t.Fatalf("restore exposed %q from the task with an unreadable log to the main conversation", content)
		}
	}
}

func TestRestoreScansOldTranscriptReceiptWhenTaskRegistryIsUnreadable(t *testing.T) {
	restoreJobs := tools.ResetJobRegistryForTest()
	defer restoreJobs()

	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "registry-receipt-scan-failure")
	if err := os.MkdirAll(filepath.Dir(durableTaskRegistryPath(sessionDir)), 0o700); err != nil {
		t.Fatalf("MkdirAll(subagents): %v", err)
	}
	const (
		taskID      = "task-registry-receipt-scan-failure"
		oldInstance = "builder-1"
		jobID       = "job-registry-receipt-scan-failure"
		callID      = "call-job-registry-receipt-scan-failure"
	)
	rm := recovery.NewRecoveryManager(sessionDir)
	if err := rm.PersistMessage("main", message.Message{Role: message.RoleUser, Content: "Resume this session"}); err != nil {
		t.Fatalf("PersistMessage(main): %v", err)
	}
	if err := rm.PersistMessage(oldInstance, message.Message{
		Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: callID, Name: tools.NameJobOutput}},
	}); err != nil {
		t.Fatalf("PersistMessage(old instance job_output call): %v", err)
	}
	if err := rm.PersistMessage(oldInstance, message.Message{
		Role: message.RoleTool, ToolCallID: callID, ToolStatus: message.ToolStatusSuccess,
		JobOutputReceipt: &message.JobOutputReceipt{JobID: jobID, TaskID: taskID, Attempt: 1},
	}); err != nil {
		t.Fatalf("PersistMessage(old instance receipt): %v", err)
	}
	if err := rm.Close(); err != nil {
		t.Fatalf("Close recovery manager: %v", err)
	}
	registryPath := durableTaskRegistryPath(sessionDir)
	if err := os.WriteFile(registryPath, []byte("{"), 0o600); err != nil {
		t.Fatalf("write malformed task registry: %v", err)
	}
	if _, err := loadDurableTaskRecords(sessionDir); err == nil {
		t.Fatal("loadDurableTaskRecords succeeded despite malformed registry")
	}
	entry, err := tools.WriteJobResultOutbox(&tools.JobFinishedPayload{
		BackgroundID: jobID,
		AgentID:      oldInstance,
		TaskID:       taskID,
		TaskAttempt:  1,
		SessionDir:   sessionDir,
		Status:       "completed",
		Message:      "completed",
	})
	if err != nil {
		t.Fatalf("WriteJobResultOutbox: %v", err)
	}

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup with corrupt registry: %v", err)
	}
	mailbox, err := loadSubAgentMailboxMessages(sessionDir)
	if err != nil {
		t.Fatalf("load mailbox after corrupt-registry restore: %v", err)
	}
	for _, row := range mailbox {
		if row.MessageID == entry.MessageID {
			t.Fatalf("corrupt registry restore replayed matching outbox as mailbox row: %#v", row)
		}
	}
	if tools.JobResultOutboxExists(sessionDir, jobID) {
		t.Fatal("receipt found in an older transcript did not acknowledge the outbox")
	}
	mailbox, err = loadSubAgentMailboxMessages(sessionDir)
	if err != nil {
		t.Fatalf("load mailbox after registry-corruption restore: %v", err)
	}
	if len(mailbox) != 0 {
		t.Fatalf("registry-corruption restore added mailbox rows = %#v, want no replay", mailbox)
	}
}

func TestCollectRestoredJobOutputReceiptsIgnoresUnownedLogForRegisteredTask(t *testing.T) {
	sessionDir := t.TempDir()
	rm := recovery.NewRecoveryManager(sessionDir)
	defer rm.Close()
	if err := rm.PersistMessage("builder-1", message.Message{Role: message.RoleUser, Content: "Continue the task"}); err != nil {
		t.Fatalf("PersistMessage(builder-1): %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessionDir, "agents", "unrelated.jsonl"), []byte("not json\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(unrelated transcript): %v", err)
	}

	taskID := "task-covered-history"
	key := tools.JobResultOutboxKey{
		SessionDir: sessionDir,
		TaskID:     taskID,
		Attempt:    1,
		JobID:      "job-covered-history",
	}
	receipts, failures := collectRestoredJobOutputReceipts(
		sessionDir,
		rm,
		nil,
		nil,
		nil,
		map[string]*DurableTaskRecord{
			taskID: {
				TaskID:           taskID,
				InstanceHistory:  []string{"builder-1"},
				LatestInstanceID: "builder-1",
			},
		},
		[]tools.JobResultOutboxEntry{{Key: key}},
	)
	if len(receipts) != 0 || len(failures) != 0 {
		t.Fatalf("receipt scan = (receipts=%+v, failures=%v), want the registered history to settle the row", receipts, failures)
	}
}

func TestCollectRestoredJobOutputReceiptsDefersMalformedHistoryBeforeReceipt(t *testing.T) {
	sessionDir := t.TempDir()
	agentsDir := filepath.Join(sessionDir, "agents")
	if err := os.MkdirAll(agentsDir, 0o700); err != nil {
		t.Fatalf("MkdirAll(agents): %v", err)
	}
	const (
		taskID = "task-malformed-before-receipt"
		agent  = "builder-1"
	)
	key := tools.JobResultOutboxKey{
		SessionDir: sessionDir,
		TaskID:     taskID,
		Attempt:    1,
		JobID:      "job-malformed-before-receipt",
	}
	prefix, err := json.Marshal(message.Message{Role: message.RoleUser, Content: "before malformed row"})
	if err != nil {
		t.Fatalf("Marshal(prefix): %v", err)
	}
	receipt, err := json.Marshal(message.Message{
		Role:       message.RoleTool,
		ToolCallID: "call-malformed-before-receipt",
		ToolStatus: message.ToolStatusSuccess,
		JobOutputReceipt: &message.JobOutputReceipt{
			JobID: key.JobID, TaskID: key.TaskID, Attempt: key.Attempt,
		},
	})
	if err != nil {
		t.Fatalf("Marshal(receipt): %v", err)
	}
	logBytes := append(append(append(prefix, '\n'), []byte("not json\n")...), receipt...)
	logBytes = append(logBytes, '\n')
	if err := os.WriteFile(filepath.Join(agentsDir, agent+".jsonl"), logBytes, 0o600); err != nil {
		t.Fatalf("WriteFile(agent transcript): %v", err)
	}
	rm := recovery.NewRecoveryManager(sessionDir)
	defer rm.Close()

	receipts, failures := collectRestoredJobOutputReceipts(
		sessionDir,
		rm,
		nil,
		nil,
		nil,
		map[string]*DurableTaskRecord{
			taskID: {
				TaskID:           taskID,
				LatestInstanceID: agent,
				InstanceHistory:  []string{agent},
			},
		},
		[]tools.JobResultOutboxEntry{{Key: key}},
	)
	if len(receipts) != 0 {
		t.Fatalf("receipts = %+v, want no receipt from an incomplete history", receipts)
	}
	if _, ok := failures[taskID]; !ok {
		t.Fatalf("scan failures = %v, want task %q deferred", failures, taskID)
	}
}

func TestRestoreRepairsTornMailboxBeforeCompactingJobIDFloor(t *testing.T) {
	resetJobRegistryForAgentTests(t)
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "torn-mailbox-job-floor")
	subagentsDir := filepath.Join(sessionDir, "subagents")
	if err := os.MkdirAll(subagentsDir, 0o700); err != nil {
		t.Fatalf("MkdirAll(subagents): %v", err)
	}

	mailboxPath := filepath.Join(subagentsDir, "mailbox.jsonl")
	mailboxFile, err := os.Create(mailboxPath)
	if err != nil {
		t.Fatalf("Create(mailbox.jsonl): %v", err)
	}
	ackPath := filepath.Join(subagentsDir, "mailbox-acks.jsonl")
	ackFile, err := os.Create(ackPath)
	if err != nil {
		_ = mailboxFile.Close()
		t.Fatalf("Create(mailbox-acks.jsonl): %v", err)
	}
	mailboxEncoder := json.NewEncoder(mailboxFile)
	ackEncoder := json.NewEncoder(ackFile)
	for i := range mailboxCompactionThreshold {
		messageID := fmt.Sprintf("mailbox-%d", i+1)
		kind := SubAgentMailboxKindBackgroundResult
		consumed := true
		switch i {
		case 0:
			messageID = tools.JobResultMessageID("41")
		case 1:
			messageID = "valid-prefix-1"
			kind = SubAgentMailboxKindNotice
			consumed = false
		}
		if err := mailboxEncoder.Encode(SubAgentMailboxMessage{
			MessageID:   messageID,
			Kind:        kind,
			Priority:    SubAgentMailboxPriorityNotify,
			MessageType: AgentMessageTypeNotice,
			Summary:     "restored mailbox prefix",
			CreatedAt:   time.Now(),
		}); err != nil {
			t.Fatalf("Encode(mailbox row %d): %v", i, err)
		}
		if consumed {
			if err := ackEncoder.Encode(SubAgentMailboxAckRecord{
				MessageID: messageID,
				Outcome:   mailboxAckOutcomeConsumed,
				AckedAt:   time.Now(),
			}); err != nil {
				t.Fatalf("Encode(mailbox ack %d): %v", i, err)
			}
		}
	}
	if err := mailboxFile.Close(); err != nil {
		t.Fatalf("Close(mailbox.jsonl): %v", err)
	}
	if err := ackFile.Close(); err != nil {
		t.Fatalf("Close(mailbox-acks.jsonl): %v", err)
	}
	mailboxFile, err = os.OpenFile(mailboxPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("OpenFile(mailbox.jsonl): %v", err)
	}
	if _, err := mailboxFile.WriteString(`{"message_id":"job-result-99","kind":"background_result"`); err != nil {
		_ = mailboxFile.Close()
		t.Fatalf("WriteString(torn mailbox tail): %v", err)
	}
	if err := mailboxFile.Close(); err != nil {
		t.Fatalf("Close(torn mailbox): %v", err)
	}

	rm := recovery.NewRecoveryManager(sessionDir)
	if err := rm.PersistMessage("main", message.Message{Role: message.RoleUser, Content: "Resume this session"}); err != nil {
		t.Fatalf("PersistMessage(main): %v", err)
	}
	rm.Close()

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}
	if blocked := a.mailboxWritesBlockedError(); blocked != nil {
		t.Fatalf("mailbox writes blocked after repairing torn tail: %v", blocked)
	}
	restoredMailbox, err := loadSubAgentMailboxMessages(sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages after restore: %v", err)
	}
	foundPrefix := false
	for _, row := range restoredMailbox {
		if row.MessageID == "valid-prefix-1" {
			foundPrefix = true
		}
		if row.MessageID == tools.JobResultMessageID("41") {
			t.Fatal("consumed job result ID was not compacted from mailbox fixture")
		}
	}
	if !foundPrefix {
		t.Fatal("valid mailbox prefix was not retained through restore and compaction")
	}

	t.Cleanup(func() {
		if _, err := tools.StopAllJobsForSessionSwitch(sessionDir); err != nil {
			t.Errorf("stop job after torn-tail restore: %v", err)
		}
	})
	ctx := tools.WithSessionDir(context.Background(), sessionDir)
	jobID, err := tools.ExecuteJobForTest(ctx, "sleep 60", "restored mailbox ID floor", nil)
	if err != nil {
		t.Fatalf("start job after torn-tail restore: %v", err)
	}
	if jobID != "42" {
		t.Fatalf("job ID after torn-tail restore = %q, want 42", jobID)
	}
}

func containsBackgroundResultContent(msgs []message.Message, want string) bool {
	for _, msg := range msgs {
		if msg.Kind == message.KindBackgroundResult && strings.Contains(msg.Content, want) {
			return true
		}
	}
	return false
}
