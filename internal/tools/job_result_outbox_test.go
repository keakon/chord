package tools

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

type outboxTestSender struct {
	count atomic.Int64
}

func (s *outboxTestSender) SendAgentEvent(string, string, any) {
	s.count.Add(1)
}

func TestJobResultOutboxWriteLoadConsume(t *testing.T) {
	sessionDir := t.TempDir()
	payload := &JobFinishedPayload{
		BackgroundID: "job-outbox-1",
		AgentID:      "worker-1",
		TaskID:       "task-1",
		TaskAttempt:  1,
		SessionDir:   sessionDir,
		Status:       "completed (exit code 0)",
		Message:      "sample result",
	}
	entry, err := WriteJobResultOutbox(payload)
	if err != nil {
		t.Fatalf("WriteJobResultOutbox: %v", err)
	}
	if entry.MessageID != JobResultMessageID("job-outbox-1") {
		t.Fatalf("MessageID = %q, want %q", entry.MessageID, JobResultMessageID("job-outbox-1"))
	}
	again, err := WriteJobResultOutbox(payload)
	if err != nil {
		t.Fatalf("WriteJobResultOutbox retry: %v", err)
	}
	if !again.CommittedAt.Equal(entry.CommittedAt) {
		t.Fatalf("idempotent write replaced the entry: %v vs %v", again.CommittedAt, entry.CommittedAt)
	}

	conflict := *payload
	conflict.Message = "different result"
	if _, err := WriteJobResultOutbox(&conflict); err == nil {
		t.Fatal("WriteJobResultOutbox conflict error = nil, want fail-closed")
	} else {
		if _, ok := errors.AsType[*JobResultOutboxConflictError](err); !ok {
			t.Fatalf("conflict error = %v, want *JobResultOutboxConflictError", err)
		}
	}

	entries, err := LoadJobResultOutbox(sessionDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("LoadJobResultOutbox() = %d entries, %v; want one", len(entries), err)
	}
	if entries[0].Payload.Message != "sample result" {
		t.Fatalf("durable payload = %#v, want the first committed result", entries[0].Payload)
	}
	if !JobResultOutboxExists(sessionDir, "job-outbox-1") {
		t.Fatal("JobResultOutboxExists() = false after write")
	}
	if err := MarkJobResultConsumed(sessionDir, "job-outbox-1"); err != nil {
		t.Fatalf("MarkJobResultConsumed: %v", err)
	}
	if JobResultOutboxExists(sessionDir, "job-outbox-1") {
		t.Fatal("outbox row still exists after consumed cleanup")
	}
	entries, err = LoadJobResultOutbox(sessionDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("LoadJobResultOutbox() after consume = %d entries, %v; want none", len(entries), err)
	}
}

func TestJobResultOutboxCorruptEntryReported(t *testing.T) {
	sessionDir := t.TempDir()
	if _, err := WriteJobResultOutbox(&JobFinishedPayload{
		BackgroundID: "job-outbox-valid",
		SessionDir:   sessionDir,
		Status:       "completed",
		Message:      "sample result",
	}); err != nil {
		t.Fatalf("WriteJobResultOutbox: %v", err)
	}
	corruptPath := filepath.Join(sessionDir, "subagents", "job-results", "job-outbox-bad.json")
	if err := os.WriteFile(corruptPath, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	entries, err := LoadJobResultOutbox(sessionDir)
	if err == nil {
		t.Fatal("LoadJobResultOutbox() error = nil, want corruption reported")
	}
	if _, ok := errors.AsType[*JobResultOutboxCorruptionError](err); !ok {
		t.Fatalf("error = %v, want *JobResultOutboxCorruptionError", err)
	}
	if len(entries) != 1 || entries[0].Key.JobID != "job-outbox-valid" {
		t.Fatalf("entries = %#v, want the valid row still returned", entries)
	}
}

func TestJobRegistryFinishRetriesOutboxBeforeEvent(t *testing.T) {
	dir := t.TempDir()
	// A regular file where the session directory should be makes the outbox
	// commit fail (its parent cannot be created).
	sessionDir := filepath.Join(dir, "session")
	if err := os.WriteFile(sessionDir, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	sender := &outboxTestSender{}
	r := &JobRegistry{jobs: make(map[jobKey]*job)}
	j := &job{
		ID:           "job-outbox-retry",
		AgentID:      "worker-1",
		TaskID:       "task-1",
		TaskAttempt:  1,
		SessionDir:   sessionDir,
		eventSender:  sender,
		detached:     true,
		status:       jobStatusRunning,
		done:         make(chan struct{}),
		settled:      make(chan struct{}),
		groupPending: make(chan struct{}),
	}
	r.jobs[keyForJob(j.SessionDir, j.ID)] = j

	r.finish(j, jobStatusCompleted, "", nil)

	if got := sender.count.Load(); got != 0 {
		t.Fatalf("completion events sent before the durable outbox commit = %d, want 0", got)
	}
	if !j.notifyPending || !j.outboxPending {
		t.Fatalf("notifyPending=%v outboxPending=%v, want the completion kept pending", j.notifyPending, j.outboxPending)
	}
	r.outboxMu.Lock()
	retries := len(r.outboxRetries)
	r.outboxMu.Unlock()
	if retries != 1 {
		t.Fatalf("outbox retries = %d, want 1", retries)
	}

	// Stop the background retrier so the test controls the retry timing.
	r.stopOutboxRetrier()
	if err := os.Remove(sessionDir); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	r.retryJobResultOutboxOnce()
	if got := sender.count.Load(); got != 1 {
		t.Fatalf("completion events after retry = %d, want exactly 1", got)
	}
	if !JobResultOutboxExists(sessionDir, j.ID) {
		t.Fatal("outbox row missing after successful retry")
	}
	if j.outboxPending {
		t.Fatal("outboxPending = true after a successful retry")
	}
	if !j.notifyPending {
		t.Fatal("notifyPending = false before the agent acked the notification")
	}
	r.retryJobResultOutboxOnce()
	if got := sender.count.Load(); got != 1 {
		t.Fatalf("completion events after second retry = %d, want the retry to be idempotent", got)
	}
}

func TestConfirmJobOutputReceiptRequiresExactAttemptAndIsIdempotent(t *testing.T) {
	restoreJobs := ResetJobRegistryForTest()
	defer restoreJobs()

	key := JobResultOutboxKey{
		SessionDir: t.TempDir(),
		TaskID:     "task-receipt",
		Attempt:    2,
		JobID:      "job-receipt",
	}
	liveJob := &job{
		ID:            key.JobID,
		SessionDir:    key.SessionDir,
		TaskID:        key.TaskID,
		TaskAttempt:   key.Attempt,
		outboxPending: true,
		notifyPending: true,
	}
	globalJobRegistry.mu.Lock()
	globalJobRegistry.jobs[keyForJob(key.SessionDir, key.JobID)] = liveJob
	globalJobRegistry.mu.Unlock()
	if _, err := WriteJobResultOutbox(&JobFinishedPayload{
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

	wrongAttempt := key
	wrongAttempt.Attempt++
	if err := ConfirmJobOutputReceipt(wrongAttempt); err == nil {
		t.Fatal("ConfirmJobOutputReceipt with a different attempt error = nil, want conflict")
	}
	if !JobResultOutboxExists(key.SessionDir, key.JobID) {
		t.Fatal("mismatched attempt removed the durable outbox row")
	}
	if err := ConfirmJobOutputReceipt(key); err != nil {
		t.Fatalf("ConfirmJobOutputReceipt: %v", err)
	}
	liveJob.mu.Lock()
	reported := liveJob.reported
	resultConsumed := liveJob.resultConsumed
	outboxPending := liveJob.outboxPending
	notifyPending := liveJob.notifyPending
	liveJob.mu.Unlock()
	if !reported || !resultConsumed || outboxPending || notifyPending {
		t.Fatalf("live state reported=%v resultConsumed=%v outboxPending=%v notifyPending=%v, want confirmed and fully settled",
			reported, resultConsumed, outboxPending, notifyPending)
	}
	if JobResultOutboxExists(key.SessionDir, key.JobID) {
		t.Fatal("matching receipt did not clean its outbox row")
	}
	if err := ConfirmJobOutputReceipt(key); err != nil {
		t.Fatalf("idempotent ConfirmJobOutputReceipt: %v", err)
	}
}
