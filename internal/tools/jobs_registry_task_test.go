package tools

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestTaskTreeCancelRetainsResultAndRejectsCancelledAttempt(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })

	sessionDir := t.TempDir()
	sender := &recordingEventSender{ch: make(chan any, 1)}
	ctx := WithAgentID(context.Background(), "worker-task-tree")
	ctx = WithTaskID(ctx, "task-tree-cancel")
	ctx = WithTaskAttempt(ctx, 1)
	ctx = WithSessionDir(ctx, sessionDir)
	ctx = WithEventSender(ctx, sender)

	jobID, err := ExecuteJobForTest(ctx, "sleep 60", "task-tree job", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}
	if stopped := StopAllJobsForTaskTree([]TaskAttempt{{TaskID: "task-tree-cancel", Attempt: 1}}, "parent cancelled", true); stopped != 1 {
		t.Fatalf("StopAllJobsForTaskTree() = %d, want 1", stopped)
	}

	var payload *JobFinishedPayload
	select {
	case raw := <-sender.ch:
		payload, _ = raw.(*JobFinishedPayload)
	case <-time.After(5 * time.Second):
		t.Fatal("parent-cancelled job did not report its result")
	}
	if payload == nil {
		t.Fatal("completion event did not carry a JobFinishedPayload")
	}
	if payload.BackgroundID != jobID || !payload.RetainForOwner || !payload.ParentCancelled {
		t.Fatalf("payload = %#v, want retained parent-cancelled result for %s", payload, jobID)
	}
	if !JobResultOutboxExists(sessionDir, jobID) {
		t.Fatal("parent-cancelled result was not written to the durable outbox")
	}

	if _, err := ExecuteJobForTest(ctx, "sleep 60", "late job", nil); err == nil || !strings.Contains(err.Error(), "was cancelled") {
		t.Fatalf("same-attempt start error = %v, want a cancellation rejection", err)
	}

	nextAttempt := WithTaskAttempt(ctx, 2)
	if _, err := ExecuteJobForTest(nextAttempt, "sleep 60", "next attempt job", nil); err != nil {
		t.Fatalf("next-attempt start: %v", err)
	}
	if stopped := StopAllJobsForTaskTree([]TaskAttempt{{TaskID: "task-tree-cancel", Attempt: 2}}, "cleanup", false); stopped != 1 {
		t.Fatalf("cleanup StopAllJobsForTaskTree() = %d, want 1", stopped)
	}
}
