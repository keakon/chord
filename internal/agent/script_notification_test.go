package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/notify"
	"github.com/keakon/chord/internal/tools"
)

func startScriptNotifyTestJob(t *testing.T, sessionDir, agentID, taskID string, attempt uint64) string {
	t.Helper()
	ctx := tools.WithSessionDir(context.Background(), sessionDir)
	ctx = tools.WithAgentID(ctx, agentID)
	ctx = tools.WithTaskID(ctx, taskID)
	ctx = tools.WithTaskAttempt(ctx, attempt)
	// The source job must still be running: a notification from a finished
	// job is rejected.
	jobID, err := tools.ExecuteJobForTest(ctx, "sleep 30", "script notification test", nil)
	if err != nil {
		t.Fatalf("start script notification source job: %v", err)
	}
	t.Cleanup(func() {
		// A restore in the test may already have stopped the job.
		tools.StopJobByUser(sessionDir, jobID, "test cleanup")
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if state, ok := tools.JobStateByID(sessionDir, jobID); !ok || !state.Active() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Errorf("source job %s still active after cleanup", jobID)
	})
	return jobID
}

func TestHandleScriptNotificationAcknowledgesDurableMailboxAppend(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "notify-ack")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	a.SetScriptNotifyIssuer(nil, "runtime-1")
	binding := notify.CapabilityBinding{
		RuntimeID: "runtime-1", SessionDir: sessionDir, SessionEpoch: a.currentSessionEpoch(),
		OwnerID: identity.MainAgentID, SourceJob: startScriptNotifyTestJob(t, sessionDir, identity.MainAgentID, "", 0),
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := a.HandleScriptNotification(ctx, binding, notify.Request{
			Version: notify.ProtocolVersion, Type: notify.RequestType,
			EventID: "event-1", Kind: notify.KindNotice, Summary: "Checkpoint",
		})
		result <- err
	}()
	var event Event
	select {
	case event = <-a.eventCh:
	case <-ctx.Done():
		t.Fatal("script notification event was not queued before timeout")
	}
	if event.Type != EventScriptNotification {
		t.Fatalf("event type = %q, want %q", event.Type, EventScriptNotification)
	}
	a.handleScriptNotificationEvent(event.Payload.(scriptNotificationEvent))
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("HandleScriptNotification: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("script notification was not acknowledged before timeout")
	}
	rows, err := loadSubAgentMailboxMessages(sessionDir)
	if err != nil {
		t.Fatalf("load durable mailbox after acknowledgement: %v", err)
	}
	if len(rows) != 1 || rows[0].EventID != "event-1" {
		t.Fatalf("durable mailbox rows after acknowledgement = %+v", rows)
	}
	if !a.hasRunnableMailboxWork() {
		t.Fatal("idle MainAgent has no runnable mailbox work after script notification")
	}
}

func TestScriptNotificationPersistsReportAndDeduplicatesAcrossRestore(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "notify")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	a.SetScriptNotifyIssuer(nil, "runtime-1")
	binding := notify.CapabilityBinding{
		RuntimeID:    "runtime-1",
		SessionDir:   sessionDir,
		SessionEpoch: a.currentSessionEpoch(),
		OwnerID:      identity.MainAgentID,
		SourceJob:    startScriptNotifyTestJob(t, sessionDir, identity.MainAgentID, "", 0),
	}
	request := notify.Request{
		Version: notify.ProtocolVersion,
		Type:    notify.RequestType,
		EventID: "event-1",
		Kind:    notify.KindNeedsAttention,
		Summary: "The script reached a checkpoint",
		Path:    "artifacts/checkpoint.txt",
	}
	first, err := a.persistScriptNotification(binding, request)
	if err != nil {
		t.Fatalf("persistScriptNotification: %v", err)
	}
	if first.Duplicate {
		t.Fatal("first delivery marked duplicate")
	}
	duplicate, err := a.persistScriptNotification(binding, request)
	if err != nil {
		t.Fatalf("duplicate persistScriptNotification: %v", err)
	}
	if !duplicate.Duplicate {
		t.Fatal("same event was not recognized as duplicate")
	}
	conflict := request
	conflict.Summary = "Different content"
	if _, err := a.persistScriptNotification(binding, conflict); err == nil || !strings.Contains(err.Error(), "conflicts") {
		t.Fatalf("conflicting event error = %v, want conflict rejection", err)
	}

	rows, err := loadSubAgentMailboxMessages(sessionDir)
	if err != nil {
		t.Fatalf("load mailbox: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("mailbox rows = %d, want 1", len(rows))
	}
	row := rows[0]
	if row.MessageID != "script-notify:"+binding.SourceJob+":event-1" || row.Kind != SubAgentMailboxKindNotice ||
		row.Subtype != string(notify.KindNeedsAttention) || !row.ReportOnly ||
		row.SourceJob != binding.SourceJob || row.SourcePath != request.Path ||
		row.EventID != request.EventID || row.Fingerprint == "" {
		t.Fatalf("script mailbox row = %+v", row)
	}
	if len(row.ArtifactRefs) != 0 {
		t.Fatalf("script notification granted artifact refs = %+v", row.ArtifactRefs)
	}

	restored := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	restored.SetScriptNotifyIssuer(nil, "runtime-1")
	binding.SessionEpoch = restored.currentSessionEpoch()
	replayed, err := restored.persistScriptNotification(binding, request)
	if err != nil {
		t.Fatalf("replay after restore: %v", err)
	}
	if !replayed.Duplicate {
		t.Fatal("replay after restore was not recognized as duplicate")
	}
	rows, err = loadSubAgentMailboxMessages(sessionDir)
	if err != nil {
		t.Fatalf("reload mailbox: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("mailbox rows after replay = %d, want 1", len(rows))
	}
}

func TestScriptNotificationMailboxAppendFailureDoesNotAcknowledge(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "notify-failure")
	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	a.SetScriptNotifyIssuer(nil, "runtime-1")
	binding := notify.CapabilityBinding{
		RuntimeID: "runtime-1", SessionDir: sessionDir, SessionEpoch: a.currentSessionEpoch(),
		OwnerID: identity.MainAgentID, SourceJob: startScriptNotifyTestJob(t, sessionDir, identity.MainAgentID, "", 0),
	}
	if err := os.MkdirAll(filepath.Join(sessionDir, "subagents", "mailbox.jsonl"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := a.persistScriptNotification(binding, notify.Request{
		Version: notify.ProtocolVersion, Type: notify.RequestType,
		EventID: "event-1", Kind: notify.KindNotice, Summary: "Checkpoint",
	})
	if err == nil || !strings.Contains(err.Error(), "mailbox") {
		t.Fatalf("persistScriptNotification error = %v, want durable append failure", err)
	}
}

func TestScriptNotificationRoutesThroughOwnerMailbox(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "notify-owner")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	owner := newControllableTestSubAgent(t, a, "task-owner")
	owner.setState(SubAgentStateRunning, "working")
	a.SetScriptNotifyIssuer(nil, "runtime-1")
	binding := notify.CapabilityBinding{
		RuntimeID:    "runtime-1",
		SessionDir:   sessionDir,
		SessionEpoch: a.currentSessionEpoch(),
		OwnerID:      owner.taskID,
		TaskID:       owner.taskID,
		Attempt:      owner.Attempt(),
		SourceJob:    startScriptNotifyTestJob(t, sessionDir, "worker-before-rehydrate", owner.taskID, owner.Attempt()),
	}
	if _, err := a.persistScriptNotification(binding, notify.Request{
		Version: notify.ProtocolVersion, Type: notify.RequestType,
		EventID: "event-1", Kind: notify.KindNotice, Summary: "Checkpoint",
	}); err != nil {
		t.Fatalf("persistScriptNotification: %v", err)
	}
	select {
	case pending := <-owner.inputCh:
		if got := pendingUserMessageText(pending); !strings.Contains(got, "Checkpoint") {
			t.Fatalf("owner message = %q, want checkpoint summary", got)
		}
	default:
		t.Fatal("owner mailbox did not route the script notification")
	}
	rows, err := loadSubAgentMailboxMessages(sessionDir)
	if err != nil {
		t.Fatalf("load owner mailbox: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("owner mailbox rows = %d, want 1", len(rows))
	}
	row := rows[0]
	if row.OwnerAgentID != owner.instanceID || row.OwnerTaskID != owner.taskID ||
		row.SourceTaskID != owner.taskID || row.SourceAttempt != owner.Attempt() ||
		row.TaskID != "" || row.AgentID != "" {
		t.Fatalf("script notification ownership metadata = %+v", row)
	}
}

func TestFormatScriptNotificationTextIncludesUntrustedPath(t *testing.T) {
	got := formatScriptNotificationText(&SubAgentMailboxMessage{
		SourceJob:  "job-1",
		SourcePath: "artifacts/report.txt",
		Summary:    "Checkpoint",
	})
	if !strings.Contains(got, "\n- path: \"artifacts/report.txt\"") {
		t.Fatalf("formatted script notification = %q, want untrusted path line", got)
	}
}

func TestScriptNotificationRejectsStaleSessionBinding(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "notify-stale")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	a.SetScriptNotifyIssuer(nil, "runtime-1")
	binding := notify.CapabilityBinding{
		RuntimeID: "runtime-1", SessionDir: sessionDir, SessionEpoch: a.currentSessionEpoch() + 1,
		OwnerID: identity.MainAgentID, SourceJob: startScriptNotifyTestJob(t, sessionDir, identity.MainAgentID, "", 0),
	}
	if _, err := a.persistScriptNotification(binding, notify.Request{
		Version: notify.ProtocolVersion, Type: notify.RequestType,
		EventID: "event-1", Kind: notify.KindNotice, Summary: "Checkpoint",
	}); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("persistScriptNotification error = %v, want stale binding rejection", err)
	}
}

func TestAdvanceSessionIdentityRevokesScriptNotificationCapabilities(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "notify-switch")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	const runtimeID = "runtime-1"
	receiver, err := notify.NewReceiver(t.Context(), notify.ReceiverOptions{
		RuntimeID: runtimeID,
		Handler:   a.HandleScriptNotification,
	})
	if err != nil {
		t.Fatalf("NewReceiver: %v", err)
	}
	defer receiver.Close()
	a.SetScriptNotifyIssuer(receiver, runtimeID)
	capability, err := receiver.Issue(notify.CapabilityBinding{
		RuntimeID: runtimeID, SessionDir: sessionDir, SessionEpoch: a.currentSessionEpoch(),
		OwnerID: identity.MainAgentID, SourceJob: "job-1",
	})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	a.advanceSessionIdentity(filepath.Join(projectRoot, "next-session"))
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	err = notify.Send(ctx, capability.Endpoint, capability.Token, notify.Request{
		EventID: "event-1", Kind: notify.KindNotice, Summary: "Checkpoint",
	})
	if err == nil || !strings.Contains(err.Error(), "invalid or revoked") {
		t.Fatalf("Send with previous-session capability error = %v, want revocation", err)
	}
}

func scriptNotifyMainBinding(t *testing.T, a *MainAgent, sessionDir string) notify.CapabilityBinding {
	t.Helper()
	a.SetScriptNotifyIssuer(nil, "runtime-1")
	return notify.CapabilityBinding{
		RuntimeID: "runtime-1", SessionDir: sessionDir, SessionEpoch: a.currentSessionEpoch(),
		OwnerID: identity.MainAgentID, SourceJob: startScriptNotifyTestJob(t, sessionDir, identity.MainAgentID, "", 0),
	}
}

func scriptNotifyRequest(eventID string) notify.Request {
	return notify.Request{
		Version: notify.ProtocolVersion, Type: notify.RequestType,
		EventID: eventID, Kind: notify.KindNotice, Summary: "Checkpoint",
	}
}

func TestScriptNotificationWakesIdleMainOnce(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "notify-wake")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	binding := scriptNotifyMainBinding(t, a, sessionDir)
	if a.currentTurn() != nil {
		t.Fatal("test MainAgent started with a turn")
	}

	if _, err := a.persistScriptNotification(binding, scriptNotifyRequest("event-1")); err != nil {
		t.Fatalf("persistScriptNotification: %v", err)
	}
	turn := a.currentTurn()
	if turn == nil {
		t.Fatal("an idle main was not woken by its job notification")
	}
	if a.hasRunnableMailboxWork() && len(a.activeSubAgentMailboxes) == 0 && a.activeSubAgentMailbox == nil {
		t.Fatal("the notification is still queued instead of riding the new turn")
	}

	duplicate, err := a.persistScriptNotification(binding, scriptNotifyRequest("event-1"))
	if err != nil || !duplicate.Duplicate {
		t.Fatalf("duplicate = %+v, %v, want a duplicate acknowledgement", duplicate, err)
	}
	if a.currentTurn() != turn {
		t.Fatal("a duplicate notification started another turn")
	}
}

func TestScriptNotificationRejectsFinishedSourceJob(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "notify-finished")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	binding := scriptNotifyMainBinding(t, a, sessionDir)
	stopTestJobAndWaitInactive(t, sessionDir, binding.SourceJob)

	if _, err := a.persistScriptNotification(binding, scriptNotifyRequest("event-1")); err == nil || !strings.Contains(err.Error(), "finished") {
		t.Fatalf("persistScriptNotification error = %v, want a finished source job rejected", err)
	}
	if rows, err := loadSubAgentMailboxMessages(sessionDir); err != nil || len(rows) != 0 {
		t.Fatalf("mailbox rows = %+v, %v, want nothing written", rows, err)
	}
}

func TestScriptNotificationRetryIsDuplicateAfterOwnerAttemptMoves(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "notify-retry")
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	owner := newControllableTestSubAgent(t, a, "task-retry-owner")
	owner.setState(SubAgentStateRunning, "working")
	a.syncTaskRecordFromSub(owner, "")
	a.SetScriptNotifyIssuer(nil, "runtime-1")
	binding := notify.CapabilityBinding{
		RuntimeID: "runtime-1", SessionDir: sessionDir, SessionEpoch: a.currentSessionEpoch(),
		OwnerID: owner.taskID, TaskID: owner.taskID, Attempt: owner.Attempt(),
		SourceJob: startScriptNotifyTestJob(t, sessionDir, owner.instanceID, owner.taskID, owner.Attempt()),
	}
	if _, err := a.persistScriptNotification(binding, scriptNotifyRequest("event-1")); err != nil {
		t.Fatalf("first persistScriptNotification: %v", err)
	}
	a.subs.mu.Lock()
	a.subs.taskRecords[owner.taskID].Attempt++
	a.subs.mu.Unlock()

	retry, err := a.persistScriptNotification(binding, scriptNotifyRequest("event-1"))
	if err != nil || !retry.Duplicate {
		t.Fatalf("retry = %+v, %v, want the durable event acknowledged as a duplicate", retry, err)
	}
	if _, err := a.persistScriptNotification(binding, scriptNotifyRequest("event-2")); err != nil {
		t.Fatalf("earlier attempt's new event: %v", err)
	}
	rows, err := loadSubAgentMailboxMessages(sessionDir)
	if err != nil {
		t.Fatalf("load mailbox: %v", err)
	}
	if len(rows) != 2 || rows[1].EventID != "event-2" || rows[1].OwnerAgentID != "" || rows[1].OwnerTaskID != "" ||
		rows[1].SourceTaskID != owner.taskID || rows[1].SourceAttempt != binding.Attempt {
		t.Fatalf("mailbox rows = %+v, want the earlier attempt's event owned by main with its source kept", rows)
	}
}

func TestSubAgentPipelineBindsNotificationsToMainSessionEpoch(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-epoch")
	sub.sessionEpoch = recoveryEpochNone
	if got, want := sub.toolExecutionPipeline().notifySessionEpoch, a.currentSessionEpoch(); got != want {
		t.Fatalf("SubAgent notifySessionEpoch = %d, want the MainAgent session epoch %d", got, want)
	}
	if got, want := a.toolExecutionPipeline().notifySessionEpoch, a.currentSessionEpoch(); got != want {
		t.Fatalf("main notifySessionEpoch = %d, want %d", got, want)
	}
}
