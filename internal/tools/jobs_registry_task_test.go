package tools

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

type taskJobQueryEventSender struct {
	ch chan any
}

func (s *taskJobQueryEventSender) SendAgentEvent(_ string, _ string, payload any) {
	s.ch <- payload
}

func TestTaskTreeCancelRetainsResultAndRejectsCancelledAttempt(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })

	sessionDir := t.TempDir()
	sender := &recordingEventSender{ch: make(chan any, 1)}
	taskCtx, cancelTask := context.WithCancel(context.Background())
	defer cancelTask()
	ctx := WithAgentID(taskCtx, "worker-task-tree")
	ctx = WithTaskID(ctx, "task-tree-cancel")
	ctx = WithTaskAttempt(ctx, 1)
	ctx = WithSessionDir(ctx, sessionDir)
	ctx = WithEventSender(ctx, sender)

	jobID, err := ExecuteJobForTest(ctx, "sleep 60", "task-tree job", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}
	stopped, cancellation := StopAllJobsForTaskTree([]TaskAttempt{{TaskID: "task-tree-cancel", Attempt: 1, SessionDir: sessionDir}}, "parent cancelled", true)
	if stopped != 1 {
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

	_, err = ExecuteJobForTest(ctx, "sleep 60", "late job", nil)
	if err == nil || !strings.Contains(err.Error(), "was cancelled") {
		t.Fatalf("same-attempt start error = %v, want a cancellation rejection", err)
	}

	cancelTask()
	cancellation.Release()
	cancellation.Release()
	_, err = ExecuteJobForTest(ctx, "sleep 60", "cancelled context job", nil)
	if err == nil {
		t.Fatal("cancelled task context started a job after its cancellation lease was released")
	}

	nextCtx, cancelNext := context.WithCancel(context.Background())
	defer cancelNext()
	nextAttempt := WithAgentID(nextCtx, "worker-task-tree")
	nextAttempt = WithTaskID(nextAttempt, "task-tree-cancel")
	nextAttempt = WithSessionDir(nextAttempt, sessionDir)
	nextAttempt = WithEventSender(nextAttempt, sender)
	nextAttempt = WithTaskAttempt(nextAttempt, 2)
	if _, err := ExecuteJobForTest(nextAttempt, "sleep 60", "next attempt job", nil); err != nil {
		t.Fatalf("next-attempt start: %v", err)
	}
	stopped, cancellation = StopAllJobsForTaskTree([]TaskAttempt{{TaskID: "task-tree-cancel", Attempt: 2, SessionDir: sessionDir}}, "cleanup", false)
	if stopped != 1 {
		t.Fatalf("cleanup StopAllJobsForTaskTree() = %d, want 1", stopped)
	}
	cancelNext()
	cancellation.Release()

	// A replaced session rebuilds the same adhoc task IDs, so cancellation state
	// from one session must neither reject another session's job nor let a tree
	// cancel stop it.
	otherSession := t.TempDir()
	otherCtx := WithAgentID(context.Background(), "worker-task-tree")
	otherCtx = WithTaskID(otherCtx, "task-tree-cancel")
	otherCtx = WithTaskAttempt(otherCtx, 1)
	otherCtx = WithSessionDir(otherCtx, otherSession)
	otherCtx = WithEventSender(otherCtx, sender)
	otherJobID, err := ExecuteJobForTest(otherCtx, "sleep 60", "other session job", nil)
	if err != nil {
		t.Fatalf("cross-session start for a cancelled task attempt: %v", err)
	}
	stopped, cancellation = StopAllJobsForTaskTree([]TaskAttempt{{TaskID: "task-tree-cancel", Attempt: 1, SessionDir: sessionDir}}, "cleanup", false)
	if stopped != 0 {
		t.Fatalf("cross-session StopAllJobsForTaskTree() = %d, want 0", stopped)
	}
	cancellation.Release()
	if _, ok := JobStateByID(otherSession, otherJobID); !ok {
		t.Fatalf("other session's job %s disappeared", otherJobID)
	}
	globalJobRegistry.mu.RLock()
	cancelledCount := len(globalJobRegistry.cancelledTasks)
	globalJobRegistry.mu.RUnlock()
	if cancelledCount != 0 {
		t.Fatalf("cancelled task attempts = %d, want no retained cancellation state", cancelledCount)
	}
}

func TestTaskTreeCancellationReleaseRetainsOverlappingStop(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	attempt := []TaskAttempt{{TaskID: "task-lease", Attempt: 1, SessionDir: t.TempDir()}}
	_, first := StopAllJobsForTaskTree(attempt, "first stop", false)
	_, second := StopAllJobsForTaskTree(attempt, "second stop", false)

	first.Release()
	globalJobRegistry.mu.RLock()
	remaining := len(globalJobRegistry.cancelledTasks)
	globalJobRegistry.mu.RUnlock()
	if remaining != 1 {
		t.Fatalf("cancelled task attempts after first release = %d, want one active lease", remaining)
	}

	second.Release()
	globalJobRegistry.mu.RLock()
	remaining = len(globalJobRegistry.cancelledTasks)
	globalJobRegistry.mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("cancelled task attempts after final release = %d, want none", remaining)
	}
}

func TestTaskJobQueriesRequireExactSession(t *testing.T) {
	resetJobRegistryOnlyForTest(t)
	t.Cleanup(func() { StopAllJobsForShutdown() })

	sessionA := t.TempDir()
	sessionB := t.TempDir()
	sender := &taskJobQueryEventSender{ch: make(chan any, 8)}
	base := WithAgentID(context.Background(), "worker-session-scope")
	base = WithTaskID(base, "task-session-scope")
	base = WithTaskAttempt(base, 1)
	base = WithEventSender(base, sender)
	ctxA := WithSessionDir(base, sessionA)
	ctxB := WithSessionDir(base, sessionB)

	runningA, err := ExecuteJobForTest(ctxA, "sleep 60", "session A running job", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest running: %v", err)
	}
	finishedA, err := ExecuteJobForTest(ctxA, "printf done", "session A finished job", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest session A finished: %v", err)
	}
	runningB, err := ExecuteJobForTest(ctxB, "sleep 60", "session B running job", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest session B running: %v", err)
	}
	finishedB, err := ExecuteJobForTest(ctxB, "printf done", "session B finished job", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest session B finished: %v", err)
	}

	pending := func(sessionDir, jobID string) (bool, JobState) {
		state, ok := JobStateByID(sessionDir, jobID)
		return ok && !state.Active() && (state.NotificationPending || state.ResultPending), state
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		readyA, stateA := pending(sessionA, finishedA)
		readyB, stateB := pending(sessionB, finishedB)
		if readyA && readyB {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("finished jobs did not leave their results owed: session A=%+v, session B=%+v", stateA, stateB)
		}
		time.Sleep(10 * time.Millisecond)
	}

	if got := ActiveJobIDsForTask("task-session-scope", 1, sessionA); !slices.Equal(got, []string{runningA}) {
		t.Fatalf("ActiveJobIDsForTask(session A) = %v, want [%s]", got, runningA)
	}
	if got := ActiveJobIDsForTask("task-session-scope", 1, sessionB); !slices.Equal(got, []string{runningB}) {
		t.Fatalf("ActiveJobIDsForTask(session B) = %v, want [%s]", got, runningB)
	}
	if got := PendingResultJobIDsForTask("task-session-scope", 1, sessionA); !slices.Equal(got, []string{finishedA}) {
		t.Fatalf("PendingResultJobIDsForTask(session A) = %v, want [%s]", got, finishedA)
	}
	if got := PendingResultJobIDsForTask("task-session-scope", 1, sessionB); !slices.Equal(got, []string{finishedB}) {
		t.Fatalf("PendingResultJobIDsForTask(session B) = %v, want [%s]", got, finishedB)
	}

	// An empty requested session is its own identity: it matches only jobs
	// started without one, never every session.
	sessionlessID, err := ExecuteJobForTest(base, "sleep 60", "session-less running job", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest session-less: %v", err)
	}
	if got := ActiveJobIDsForTask("task-session-scope", 1, ""); !slices.Equal(got, []string{sessionlessID}) {
		t.Fatalf("ActiveJobIDsForTask(empty session) = %v, want only [%s]", got, sessionlessID)
	}
	if got := ActiveJobIDsForTask("task-session-scope", 1, sessionA); !slices.Equal(got, []string{runningA}) {
		t.Fatalf("ActiveJobIDsForTask(session A) = %v, want [%s] and the session-less job excluded", got, runningA)
	}
	if got := ActiveJobIDsForTask("task-session-scope", 1, sessionB); !slices.Equal(got, []string{runningB}) {
		t.Fatalf("ActiveJobIDsForTask(session B) = %v, want [%s] and the session-less job excluded", got, runningB)
	}
}
