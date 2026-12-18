package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
)

func startTaskJobForTest(t *testing.T, sub *SubAgent, command string) string {
	t.Helper()
	ctx := tools.WithAgentID(context.Background(), sub.instanceID)
	ctx = tools.WithTaskID(ctx, sub.taskID)
	ctx = tools.WithTaskAttempt(ctx, sub.Attempt())
	ctx = tools.WithSessionDir(ctx, sub.sessionDir)
	jobID, err := tools.ExecuteJobForTest(ctx, command, "test job", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}
	return jobID
}

func stopTestJobAndWaitInactive(t *testing.T, sessionDir, jobID string) {
	t.Helper()
	if !tools.StopJobByUser(sessionDir, jobID, "test cleanup") {
		t.Fatalf("StopJobByUser(%q) = false", jobID)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		active := false
		for _, state := range tools.SnapshotJobsForSession(sessionDir) {
			if state.ID == jobID && state.Active() {
				active = true
				break
			}
		}
		if !active {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("job %q did not become inactive", jobID)
}

func waitingJobRecordForTest(t *testing.T, a *MainAgent, taskID string) *DurableTaskRecord {
	t.Helper()
	rec := a.taskRecordByTaskID(taskID)
	if rec == nil {
		t.Fatalf("task %q has no durable record", taskID)
	}
	return rec
}

func stopAllJobsForTest(t *testing.T) {
	t.Helper()
	t.Cleanup(tools.ResetJobRegistryForTest())
	t.Cleanup(func() { tools.StopAllJobsForShutdown() })
}

func TestEnterWaitingJobParksOnExactActiveJob(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-wait")
	sub.setState(SubAgentStateRunning, "working")
	jobID := startTaskJobForTest(t, sub, "sleep 60")

	if !sub.enterWaitingJobIfActive() {
		t.Fatal("enterWaitingJobIfActive() = false, want the exact active job to park the task")
	}
	if got := sub.State(); got != SubAgentStateWaitingJob {
		t.Fatalf("sub.State() = %q, want %q", got, SubAgentStateWaitingJob)
	}
	if got := a.subAgentByID(sub.instanceID); got != nil {
		t.Fatal("waiting_job runtime was not parked")
	}
	rec := waitingJobRecordForTest(t, a, sub.taskID)
	if rec.State != string(SubAgentStateWaitingJob) {
		t.Fatalf("record state = %q, want waiting_job", rec.State)
	}
	if !rec.RuntimeParked {
		t.Fatal("record RuntimeParked = false, want the durable wait to survive without a runtime")
	}
	if !slices.Equal(rec.PendingJobIDs, []string{jobID}) {
		t.Fatalf("record PendingJobIDs = %v, want [%s]", rec.PendingJobIDs, jobID)
	}
	if again := sub.enterWaitingJobIfActive(); again {
		t.Fatal("enterWaitingJobIfActive() = true for an already waiting task")
	}
}

func TestTargetedNotifyDoesNotClearWaitingJobWait(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-notify")
	sub.setState(SubAgentStateRunning, "working")
	jobID := startTaskJobForTest(t, sub, "sleep 60")
	if !sub.enterWaitingJobIfActive() {
		t.Fatal("enterWaitingJobIfActive() = false, want the exact active job to park the task")
	}

	_, err := a.sendMessageToSubAgentNow("", "", sub.taskID, "a courtesy update", string(SubAgentMailboxKindNotice))
	if err == nil {
		t.Fatal("sendMessageToSubAgentNow() = nil error, want a refusal that keeps the wait")
	}
	if !strings.Contains(err.Error(), "waiting for its background job") {
		t.Fatalf("sendMessageToSubAgentNow() error = %v, want the waiting-job refusal", err)
	}
	rec := waitingJobRecordForTest(t, a, sub.taskID)
	if rec.State != string(SubAgentStateWaitingJob) || !rec.RuntimeParked {
		t.Fatalf("record after notify = state %q parked %v, want a parked waiting_job", rec.State, rec.RuntimeParked)
	}
	if !slices.Equal(rec.PendingJobIDs, []string{jobID}) {
		t.Fatalf("record PendingJobIDs = %v, want [%s]", rec.PendingJobIDs, jobID)
	}
	if got := a.subAgentByID(sub.instanceID); got != nil {
		t.Fatal("notify rehydrated the parked waiting_job runtime")
	}
}

func TestEnterWaitingJobExcludesForeignAndInactiveJobs(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ctx   func(sub *SubAgent) context.Context
		setup func(t *testing.T)
	}{
		{
			name: "other task",
			ctx: func(sub *SubAgent) context.Context {
				ctx := tools.WithAgentID(context.Background(), sub.instanceID)
				ctx = tools.WithTaskID(ctx, "other-task")
				return tools.WithTaskAttempt(ctx, sub.Attempt())
			},
		},
		{
			name: "other attempt",
			ctx: func(sub *SubAgent) context.Context {
				ctx := tools.WithAgentID(context.Background(), sub.instanceID)
				ctx = tools.WithTaskID(ctx, sub.taskID)
				return tools.WithTaskAttempt(ctx, sub.Attempt()+1)
			},
		},
		{
			name: "main agent job",
			ctx: func(sub *SubAgent) context.Context {
				return tools.WithAgentID(context.Background(), sub.instanceID)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stopAllJobsForTest(t)
			a := newTestMainAgent(t, t.TempDir())
			sub := newControllableTestSubAgent(t, a, "task-wait")
			sub.setState(SubAgentStateRunning, "working")
			if _, err := tools.ExecuteJobForTest(tc.ctx(sub), "sleep 60", "foreign job", nil); err != nil {
				t.Fatalf("ExecuteJobForTest: %v", err)
			}
			if sub.enterWaitingJobIfActive() {
				t.Fatal("enterWaitingJobIfActive() = true for a job outside this task attempt")
			}
			if got := sub.State(); got != SubAgentStateRunning {
				t.Fatalf("sub.State() = %q, want the task to keep running", got)
			}
		})
	}

	t.Run("terminal job", func(t *testing.T) {
		stopAllJobsForTest(t)
		a := newTestMainAgent(t, t.TempDir())
		sub := newControllableTestSubAgent(t, a, "task-wait")
		sub.setState(SubAgentStateRunning, "working")
		jobID := startTaskJobForTest(t, sub, "sleep 60")
		stopTestJobAndWaitInactive(t, sub.sessionDir, jobID)
		// The job is terminal before finish() commits its durable result row, so
		// wait for the handshake to settle before asserting nothing is owed.
		deadline := time.Now().Add(5 * time.Second)
		for {
			state, ok := tools.JobStateByID(sub.sessionDir, jobID)
			if ok && !state.Active() && !state.ResultPending {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("job result handshake did not settle: %+v", state)
			}
			time.Sleep(10 * time.Millisecond)
		}
		if active := tools.ActiveJobIDsForTask(sub.taskID, sub.Attempt(), sub.sessionDir); len(active) != 0 {
			t.Fatalf("ActiveJobIDsForTask() = %v, want no active obligation", active)
		}
		if pending := tools.PendingResultJobIDsForTask(sub.taskID, sub.Attempt(), sub.sessionDir); len(pending) != 0 {
			states := tools.SnapshotJobsForSession(sub.sessionDir)
			t.Fatalf("PendingResultJobIDsForTask() = %v, want no delivery owed; states=%+v", pending, states)
		}
		if sub.enterWaitingJobIfActive() {
			t.Fatal("enterWaitingJobIfActive() = true for a terminal job")
		}
	})
}

func TestEnterWaitingJobIgnoresReplacedSessionJob(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-session-wait")
	sub.setState(SubAgentStateRunning, "working")

	// A replaced session rebuilds the same adhoc task ID and attempt, so a job
	// from the old session must neither park the new session's task nor be
	// persisted as its pending job ID.
	oldSession := t.TempDir()
	ctx := tools.WithAgentID(context.Background(), sub.instanceID)
	ctx = tools.WithTaskID(ctx, sub.taskID)
	ctx = tools.WithTaskAttempt(ctx, sub.Attempt())
	ctx = tools.WithSessionDir(ctx, oldSession)
	if _, err := tools.ExecuteJobForTest(ctx, "sleep 60", "old session job", nil); err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}

	if sub.enterWaitingJobIfActive() {
		t.Fatal("enterWaitingJobIfActive() = true for the same task attempt in a replaced session")
	}
	if got := sub.State(); got != SubAgentStateRunning {
		t.Fatalf("sub.State() = %q, want the task to keep running", got)
	}
	rec := waitingJobRecordForTest(t, a, sub.taskID)
	if rec.State != string(SubAgentStateRunning) {
		t.Fatalf("record state = %q, want running", rec.State)
	}
	if len(rec.PendingJobIDs) != 0 {
		t.Fatalf("record PendingJobIDs = %v, want the replaced session's job ID not persisted", rec.PendingJobIDs)
	}
}

func TestRestoreWaitingJobIgnoresReplacedSessionJob(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	oldSession := t.TempDir()
	// The old session's job is still live while the new session restores a wait
	// that reuses its task ID and attempt. Its completion is dropped as
	// cross-session, so treating it as this wait's obligation would hang the
	// restored task forever; the wait must settle as lost instead.
	ctx := tools.WithAgentID(context.Background(), "worker-old")
	ctx = tools.WithTaskID(ctx, "task-replaced-session")
	ctx = tools.WithTaskAttempt(ctx, 1)
	ctx = tools.WithSessionDir(ctx, oldSession)
	jobID, err := tools.ExecuteJobForTest(ctx, "sleep 60", "old session job", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}
	a.setTaskRecords(map[string]*DurableTaskRecord{
		"task-replaced-session": {
			TaskID:            "task-replaced-session",
			Attempt:           1,
			State:             string(SubAgentStateWaitingJob),
			RuntimeParked:     true,
			PendingJobIDs:     []string{jobID},
			LifecycleRevision: 1,
			ResumePolicy:      taskResumePolicyNotify,
		},
	})

	a.reconcileRestoredWaitingJobTasks(a.SessionDir(), nil, nil, nil, nil, nil)

	got := waitingJobRecordForTest(t, a, "task-replaced-session")
	if got.State != string(SubAgentStateFailed) {
		t.Fatalf("record state = %q, want a replaced session's live job not to keep the wait", got.State)
	}
	if len(got.PendingJobIDs) != 0 {
		t.Fatalf("record PendingJobIDs = %v, want cleared", got.PendingJobIDs)
	}
	if !got.SettlementDurable || got.LatestSettlement == nil || got.LatestSettlement.Outcome != string(SubAgentStateFailed) {
		t.Fatalf("record settlement = %#v durable=%v, want a durable failed settlement", got.LatestSettlement, got.SettlementDurable)
	}
	if !strings.Contains(got.LastSummary, "lost before it could be persisted") {
		t.Fatalf("record LastSummary = %q, want the lost-result reason", got.LastSummary)
	}
}

func TestEnterWaitingJobDefersToJoinedChild(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-wait")
	sub.setState(SubAgentStateRunning, "working")
	startTaskJobForTest(t, sub, "sleep 60")
	a.subs.mu.Lock()
	a.subs.taskRecords["child-task"] = &DurableTaskRecord{
		TaskID:      "child-task",
		OwnerTaskID: sub.taskID,
		JoinToOwner: true,
		State:       string(SubAgentStateRunning),
		Attempt:     1,
	}
	a.subs.mu.Unlock()

	if sub.enterWaitingJobIfActive() {
		t.Fatal("enterWaitingJobIfActive() = true while a joined child is outstanding; waiting_descendant owns that wait")
	}
	if got := sub.State(); got != SubAgentStateRunning {
		t.Fatalf("sub.State() = %q, want the joined-child wait to be left to its own path", got)
	}
}

func TestConvergeWaitingJobWakesLiveRuntimeInPlace(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-wait")
	if !sub.setState(SubAgentStateWaitingJob, waitingJobReason) {
		t.Fatal("setState(waiting_job) failed")
	}
	a.syncTaskRecordFromSub(sub, "")

	a.convergeWaitingJobWait(sub.taskID, sub.Attempt())

	if got := sub.State(); got != SubAgentStateRunning {
		t.Fatalf("sub.State() = %q, want the converged wait to resume the live runtime", got)
	}
	rec := waitingJobRecordForTest(t, a, sub.taskID)
	if rec.State != string(SubAgentStateRunning) {
		t.Fatalf("record state = %q, want running after convergence", rec.State)
	}
	if len(rec.PendingJobIDs) != 0 {
		t.Fatalf("record PendingJobIDs = %v, want cleared on the state transition", rec.PendingJobIDs)
	}
}

func TestWaitingJobFinishRemovesOnlyExactIDBeforeConvergence(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 2)
	sub := newControllableTestSubAgent(t, a, "task-wait")
	sub.setState(SubAgentStateRunning, "working")
	first := startTaskJobForTest(t, sub, "sleep 60")
	second := startTaskJobForTest(t, sub, "sleep 60")
	if !sub.enterWaitingJobIfActive() {
		t.Fatal("enterWaitingJobIfActive() = false")
	}

	finish := func(jobID string) {
		stopTestJobAndWaitInactive(t, a.SessionDir(), jobID)
		a.handleJobFinished(Event{Type: EventJobFinished, SourceID: sub.instanceID, Payload: &tools.JobFinishedPayload{
			BackgroundID: jobID,
			AgentID:      sub.instanceID,
			TaskID:       sub.taskID,
			TaskAttempt:  sub.Attempt(),
			Status:       "completed (exit code 0)",
			Message:      "[Background job " + jobID + " finished]\n\nStatus: completed (exit code 0)",
		}})
	}

	finish(first)
	rec := waitingJobRecordForTest(t, a, sub.taskID)
	if rec.State != string(SubAgentStateWaitingJob) {
		t.Fatalf("record state after first finish = %q, want the wait to stay", rec.State)
	}
	if !slices.Equal(rec.PendingJobIDs, []string{second}) {
		t.Fatalf("record PendingJobIDs after first finish = %v, want only [%s]", rec.PendingJobIDs, second)
	}
	if got := mainInboxBackgroundResults(a); len(got) != 0 {
		t.Fatalf("waiting task result was downgraded to the main inbox: %#v", got)
	}

	finish(second)
	rec = waitingJobRecordForTest(t, a, sub.taskID)
	if rec.State == string(SubAgentStateWaitingJob) {
		t.Fatal("record still waiting_job after every pending job finished")
	}
	if len(rec.PendingJobIDs) != 0 {
		t.Fatalf("record PendingJobIDs = %v, want cleared", rec.PendingJobIDs)
	}
}

// A live waiting_job runtime can still hold jobs outside its exact pending set.
// Such a result must stay a self-owned durable row in the owned queue instead
// of being delivered live, which would append context and call
// ContinueFromContext before the pending job resolves the wait. Only the exact
// pending result converges the wait and drains the held row, exactly once.
func TestHandleJobFinishedDefersLiveOwnerResultDuringWaitingJob(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 2)
	const taskID = "task-live-waiting-job"
	live := newControllableTestSubAgent(t, a, taskID)
	if !live.setState(SubAgentStateRunning, "working") {
		t.Fatal("setState(running) failed")
	}
	heldJobID := startTaskJobForTest(t, live, "sleep 60")
	pendingJobID := startTaskJobForTest(t, live, "sleep 60")
	live.setPendingJobIDs([]string{pendingJobID})
	if !live.setState(SubAgentStateWaitingJob, waitingJobReason) {
		t.Fatal("setState(waiting_job) failed")
	}
	a.syncTaskRecordFromSub(live, "")
	rec := a.taskRecordByTaskID(taskID)
	if rec == nil || rec.State != string(SubAgentStateWaitingJob) || !slices.Equal(rec.PendingJobIDs, []string{pendingJobID}) {
		t.Fatalf("record before held job result = %#v, want waiting_job on %s", rec, pendingJobID)
	}
	payload := &tools.JobFinishedPayload{
		BackgroundID: heldJobID,
		AgentID:      live.instanceID,
		TaskID:       taskID,
		TaskAttempt:  live.Attempt(),
		SessionDir:   a.sessionDir,
		Status:       "completed (exit code 0)",
		Message:      "sample held result",
	}
	if got := a.waitingJobRecordFor(payload, heldJobID); got != nil {
		t.Fatalf("waitingJobRecordFor(held job) = %#v, want the older job outside the exact wait", got)
	}
	ctxAppendBefore := len(live.ctxAppendCh) + len(live.ctxAppendOverflow)
	continuesBefore := len(live.continueCh)

	stopTestJobAndWaitInactive(t, a.SessionDir(), heldJobID)
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: live.instanceID, Payload: payload})

	if a.turn != nil {
		t.Fatal("a waiting_job owner's job result must not start a main turn")
	}
	if got := len(mainInboxBackgroundResults(a)); got != 0 {
		t.Fatalf("main inbox background results = %d, want the result kept in the owned queue", got)
	}
	if got := len(a.pendingSubAgentMailboxes); got != 0 {
		t.Fatalf("len(pendingSubAgentMailboxes) = %d, want the result kept out of main", got)
	}
	row := durableJobResultRow(t, a, heldJobID)
	if row.MessageID != tools.JobResultMessageID(heldJobID) || row.TaskID != taskID || row.Attempt != live.Attempt() ||
		row.BackgroundID != heldJobID || row.OwnerAgentID != live.instanceID || row.OwnerTaskID != taskID || row.RetainForOwner {
		t.Fatalf("deferred row = %#v, want self-owned task %s attempt %d under %s", row, taskID, live.Attempt(), live.instanceID)
	}
	if route, _, _ := a.resolveOwnedMailboxRoute(*row); route != ownedMailboxRouteNone {
		t.Fatalf("resolveOwnedMailboxRoute() = %v, want the result held while waiting_job", route)
	}
	queued, spooled := ownedMailboxQueueSnapshot(a, live.instanceID)
	if len(queued) != 1 || queued[0].MessageID != row.MessageID || len(spooled) != 0 {
		t.Fatalf("owned queue for %s = %#v (spooled %v), want only the deferred result", live.instanceID, queued, spooled)
	}
	if got := live.State(); got != SubAgentStateWaitingJob {
		t.Fatalf("live state = %q, want waiting_job before the exact result", got)
	}
	if rec = a.taskRecordByTaskID(taskID); rec == nil || rec.State != string(SubAgentStateWaitingJob) || !slices.Equal(rec.PendingJobIDs, []string{pendingJobID}) {
		t.Fatalf("record after held job result = %#v, want waiting_job on %s unchanged", rec, pendingJobID)
	}
	if got := a.subAgentByTaskID(taskID); got != live {
		t.Fatalf("live runtime = %#v, want the same runtime %s (no wake)", got, live.instanceID)
	}
	if got := len(live.ctxAppendCh) + len(live.ctxAppendOverflow); got > ctxAppendBefore {
		t.Fatalf("context append queue grew from %d to %d, want no delivery while waiting_job", ctxAppendBefore, got)
	}
	if got := len(live.continueCh); got > continuesBefore {
		t.Fatalf("continue queue grew from %d to %d, want no Continue while waiting_job", continuesBefore, got)
	}
	for _, msg := range live.ctxMgr.Snapshot() {
		if msg.MailboxAckID == row.MessageID {
			t.Fatalf("job result was delivered while waiting_job: %#v", msg)
		}
	}

	// The exact pending result still owns the wait handshake: it clears the
	// pending ID, wakes the runtime, and drains the held row with its own.
	stopTestJobAndWaitInactive(t, a.SessionDir(), pendingJobID)
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: live.instanceID, Payload: &tools.JobFinishedPayload{
		BackgroundID: pendingJobID,
		AgentID:      live.instanceID,
		TaskID:       taskID,
		TaskAttempt:  live.Attempt(),
		SessionDir:   a.sessionDir,
		Status:       "completed (exit code 0)",
		Message:      "sample pending result",
	}})

	if got := live.State(); got != SubAgentStateRunning {
		t.Fatalf("live state after exact job result = %q, want running", got)
	}
	rec = a.taskRecordByTaskID(taskID)
	if rec == nil || len(rec.PendingJobIDs) != 0 {
		t.Fatalf("record after exact job result = %#v, want the wait cleared", rec)
	}
	delivered := takeContextAppendMessages(live)
	heldCopies, pendingCopies := 0, 0
	for _, msg := range delivered {
		switch msg.MailboxAckID {
		case row.MessageID:
			heldCopies++
			if msg.Kind != message.KindBackgroundResult || !strings.Contains(msg.Content, "sample held result") {
				t.Fatalf("held result delivery = %#v, want the completion report", msg)
			}
		case tools.JobResultMessageID(pendingJobID):
			pendingCopies++
		}
	}
	if heldCopies != 1 || pendingCopies != 1 {
		t.Fatalf("delivered context messages = %#v, want the held result once and the pending result once", delivered)
	}
}

// A waiting_job task can itself be a child of another task. Its own job result
// addresses the waiter's queue (TaskID and OwnerTaskID are the same by design),
// which is not a parent relation: the completion must still converge and route
// the result to the waiter without rewriting its parent ownership.
func TestWaitingJobCompletionPreservesParentOwnership(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 2)
	sub := newControllableTestSubAgent(t, a, "task-wait-owner")
	const (
		parentAgentID = "worker-wait-owner-parent"
		parentTaskID  = "task-wait-owner-parent"
	)
	sub.ownerAgentID = parentAgentID
	sub.ownerTaskID = parentTaskID
	sub.setState(SubAgentStateRunning, "working")
	a.syncTaskRecordFromSub(sub, "")
	jobID := startTaskJobForTest(t, sub, "sleep 60")
	if !sub.enterWaitingJobIfActive() {
		t.Fatal("enterWaitingJobIfActive() = false, want the active job to park the task")
	}
	rec := waitingJobRecordForTest(t, a, sub.taskID)
	if rec.OwnerAgentID != parentAgentID || rec.OwnerTaskID != parentTaskID {
		t.Fatalf("parked record owner = %s/%s, want the parent ownership persisted", rec.OwnerAgentID, rec.OwnerTaskID)
	}

	stopTestJobAndWaitInactive(t, a.SessionDir(), jobID)
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: sub.instanceID, Payload: &tools.JobFinishedPayload{
		BackgroundID: jobID,
		AgentID:      sub.instanceID,
		TaskID:       sub.taskID,
		TaskAttempt:  sub.Attempt(),
		SessionDir:   a.sessionDir,
		Status:       "completed (exit code 0)",
		Message:      "sample result",
	}})

	rec = waitingJobRecordForTest(t, a, sub.taskID)
	if rec.State == string(SubAgentStateWaitingJob) || len(rec.PendingJobIDs) != 0 {
		t.Fatalf("record after completion = state %q pending %v, want the wait converged", rec.State, rec.PendingJobIDs)
	}
	if rec.OwnerAgentID != parentAgentID || rec.OwnerTaskID != parentTaskID {
		t.Fatalf("record owner after completion = %s/%s, want the waiter's parent relationship preserved", rec.OwnerAgentID, rec.OwnerTaskID)
	}
	if got := mainInboxBackgroundResults(a); len(got) != 0 {
		t.Fatalf("waiter result was downgraded to the main inbox: %#v", got)
	}

	rows, err := loadSubAgentMailboxMessages(a.sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	var row *SubAgentMailboxMessage
	for i := range rows {
		if rows[i].MessageID == tools.JobResultMessageID(jobID) {
			row = &rows[i]
			break
		}
	}
	if row == nil {
		t.Fatalf("durable rows = %#v, want the waiter's job result", rows)
	}
	if row.TaskID != sub.taskID || row.OwnerTaskID != sub.taskID || row.OwnerAgentID != sub.instanceID {
		t.Fatalf("row = %#v, want the result routed to waiter %s", row, sub.taskID)
	}
	if row.RetainForOwner {
		t.Fatalf("row = %#v, want no retention flag", row)
	}
	if route, _, routed := a.resolveOwnedMailboxRoute(*row); route == ownedMailboxRouteNone || routed == nil || routed.TaskID != sub.taskID {
		t.Fatalf("resolveOwnedMailboxRoute() = %v/%#v, want the row routed to waiter %s", route, routed, sub.taskID)
	}
}

func TestRestoreWaitingJobLostResultSurfacesFailure(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	a.setTaskRecords(map[string]*DurableTaskRecord{
		"task-lost": {
			TaskID:            "task-lost",
			Attempt:           1,
			LatestInstanceID:  "worker-lost",
			State:             string(SubAgentStateWaitingJob),
			RuntimeParked:     true,
			PendingJobIDs:     []string{"job-lost"},
			LifecycleRevision: 2,
			ResumePolicy:      taskResumePolicyNotify,
		},
	})

	a.reconcileRestoredWaitingJobTasks(a.SessionDir(), nil, nil, nil, nil, nil)

	got := waitingJobRecordForTest(t, a, "task-lost")
	if got.State != string(SubAgentStateFailed) {
		t.Fatalf("record state = %q, want a lost result to settle as failed", got.State)
	}
	if len(got.PendingJobIDs) != 0 {
		t.Fatalf("record PendingJobIDs = %v, want cleared", got.PendingJobIDs)
	}
	if !got.RuntimeParked {
		t.Fatal("record RuntimeParked = false, want the settled task to stay parked")
	}
	if !strings.Contains(got.LastSummary, "lost before it could be persisted") {
		t.Fatalf("record LastSummary = %q, want the lost-result reason", got.LastSummary)
	}
	if got.ResumePolicy != taskResumePolicyExplicitOnly {
		t.Fatalf("record ResumePolicy = %q, want explicit-only", got.ResumePolicy)
	}
	if restored := a.subAgentByID("worker-lost"); restored != nil {
		t.Fatal("restore rehydrated the task with a lost result")
	}
	settlements, err := loadTaskSettlements(a.sessionDir)
	if err != nil {
		t.Fatalf("loadTaskSettlements: %v", err)
	}
	settled := settlements[taskAttemptKey{TaskID: "task-lost", Attempt: 1}]
	if settled == nil || settled.Outcome != string(SubAgentStateFailed) {
		t.Fatalf("settlement = %#v, want a durable failed settlement", settled)
	}
	if got.LatestSettlement == nil || got.LatestSettlement.Outcome != string(SubAgentStateFailed) || !got.SettlementDurable {
		t.Fatalf("record settlement = %#v durable=%v, want a durable failed settlement", got.LatestSettlement, got.SettlementDurable)
	}
	rows, err := loadSubAgentMailboxMessages(a.sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("durable mailbox rows = %d, want none for a lost result", len(rows))
	}
}

func TestReconcileRestoredWaitingJobTasksKeepsActiveExactAttemptJobs(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-active")
	jobID := startTaskJobForTest(t, sub, "sleep 60")
	rec := waitingJobRecordForTest(t, a, sub.taskID)
	rec.State = string(SubAgentStateWaitingJob)
	rec.PendingJobIDs = []string{jobID}
	a.setTaskRecords(map[string]*DurableTaskRecord{sub.taskID: rec})

	a.reconcileRestoredWaitingJobTasks(a.SessionDir(), nil, nil, nil, nil, nil)

	got := waitingJobRecordForTest(t, a, sub.taskID)
	if got.State != string(SubAgentStateWaitingJob) {
		t.Fatalf("record state = %q, want the live exact-attempt job to keep the wait", got.State)
	}
	if !slices.Equal(got.PendingJobIDs, []string{jobID}) {
		t.Fatalf("record PendingJobIDs = %v, want [%s]", got.PendingJobIDs, jobID)
	}

	// A pending ID that belongs to an older attempt of the same task cannot be
	// reconciled by restore even when a job with that ID is active now: the
	// result is not provably attributable, so the task must surface the loss
	// instead of silently waking as if it had the result.
	rec = waitingJobRecordForTest(t, a, sub.taskID)
	rec.Attempt = sub.Attempt() + 1
	a.setTaskRecords(map[string]*DurableTaskRecord{sub.taskID: rec})
	a.reconcileRestoredWaitingJobTasks(a.SessionDir(), nil, nil, nil, nil, nil)
	got = waitingJobRecordForTest(t, a, sub.taskID)
	if got.State != string(SubAgentStateFailed) {
		t.Fatalf("old-attempt wait state = %q, want failed", got.State)
	}
	if len(got.PendingJobIDs) != 0 {
		t.Fatalf("old-attempt wait PendingJobIDs = %v, want cleared", got.PendingJobIDs)
	}
	if !strings.Contains(got.LastSummary, "lost before it could be persisted") {
		t.Fatalf("old-attempt wait LastSummary = %q, want the lost-result reason", got.LastSummary)
	}
}

func TestBuildTaskRecordFromSubKeepsPendingJobsOnlyWhileWaitingJob(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-record")
	sub.setPendingJobIDs([]string{"job-1"})
	rec := buildTaskRecordFromSub(sub, nil, "", 0, time.Now())
	if len(rec.PendingJobIDs) != 0 {
		t.Fatalf("running record PendingJobIDs = %v, want none outside waiting_job", rec.PendingJobIDs)
	}
	if !sub.setState(SubAgentStateWaitingJob, waitingJobReason) {
		t.Fatal("setState(waiting_job) failed")
	}
	rec = buildTaskRecordFromSub(sub, nil, "", 0, time.Now())
	if !slices.Equal(rec.PendingJobIDs, []string{"job-1"}) {
		t.Fatalf("waiting record PendingJobIDs = %v, want [job-1]", rec.PendingJobIDs)
	}
	if !sub.setState(SubAgentStateCompleted, "done") {
		t.Fatal("setState(completed) failed")
	}
	rec = buildTaskRecordFromSub(sub, nil, "", 0, time.Now())
	if len(rec.PendingJobIDs) != 0 {
		t.Fatalf("terminal record PendingJobIDs = %v, want cleared", rec.PendingJobIDs)
	}
}

func TestTerminalSettlementClearsPendingJobIDs(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.setTaskRecords(map[string]*DurableTaskRecord{
		"task-terminal-wait": {
			TaskID:            "task-terminal-wait",
			Attempt:           1,
			State:             string(SubAgentStateWaitingJob),
			RuntimeParked:     true,
			PendingJobIDs:     []string{"job-1"},
			LifecycleRevision: 2,
		},
	})
	if got := a.settleDetachedTerminalTask("task-terminal-wait", SubAgentStateCancelled, "stopped while waiting", "stopped while waiting"); got != SubAgentStateCancelled {
		t.Fatalf("settleDetachedTerminalTask = %q, want cancelled", got)
	}
	rec := a.taskRecordByTaskID("task-terminal-wait")
	if rec == nil || len(rec.PendingJobIDs) != 0 {
		t.Fatalf("terminal record PendingJobIDs = %v, want nil", rec.PendingJobIDs)
	}
}

func TestTerminalCommitClearsPendingJobIDs(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-terminal-commit")
	sub.setState(SubAgentStateRunning, "working")
	if !sub.setState(SubAgentStateWaitingJob, waitingJobReason) {
		t.Fatal("setState(waiting_job) = false")
	}
	sub.setPendingJobIDs([]string{"job-1"})
	if _, _, err := a.commitTerminalTask(sub, SubAgentStateCancelled, "stopped while waiting", "stopped while waiting", nil); err != nil {
		t.Fatalf("commitTerminalTask: %v", err)
	}
	rec := a.taskRecordByTaskID(sub.taskID)
	if rec == nil || rec.State != string(SubAgentStateCancelled) || len(rec.PendingJobIDs) != 0 {
		t.Fatalf("terminal record = %+v, want cancelled with no pending job IDs", rec)
	}
}

func TestWaitingJobResultAppendFailureRetriesToOwner(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 2)
	sub := newControllableTestSubAgent(t, a, "task-retry")
	sub.setState(SubAgentStateRunning, "working")
	jobID := startTaskJobForTest(t, sub, "sleep 60")
	if !sub.enterWaitingJobIfActive() {
		t.Fatal("enterWaitingJobIfActive() = false")
	}
	stopTestJobAndWaitInactive(t, a.SessionDir(), jobID)

	a.waitingJobResultPersistHook = func(*SubAgentMailboxMessage) error {
		return errors.New("sample mailbox append failure")
	}
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: sub.instanceID, Payload: &tools.JobFinishedPayload{
		BackgroundID: jobID,
		AgentID:      sub.instanceID,
		TaskID:       sub.taskID,
		TaskAttempt:  sub.Attempt(),
		Status:       "completed (exit code 0)",
		Message:      "[Background job " + jobID + " finished]\n\nStatus: completed (exit code 0)",
	}})

	rec := waitingJobRecordForTest(t, a, sub.taskID)
	if rec.State != string(SubAgentStateWaitingJob) || !slices.Equal(rec.PendingJobIDs, []string{jobID}) {
		t.Fatalf("record after failed append = state %q pending %v, want the wait and its job kept", rec.State, rec.PendingJobIDs)
	}
	if got := a.subAgentByID(sub.instanceID); got != nil {
		t.Fatal("failed append rehydrated or woke the parked task")
	}
	rows, err := loadSubAgentMailboxMessages(a.sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("durable mailbox rows after failed append = %d, want none", len(rows))
	}

	a.waitingJobResultPersistHook = nil
	a.retryPendingWaitingJobResults()

	rec = waitingJobRecordForTest(t, a, sub.taskID)
	if rec.State == string(SubAgentStateWaitingJob) || len(rec.PendingJobIDs) != 0 {
		t.Fatalf("record after retry = state %q pending %v, want the wait converged", rec.State, rec.PendingJobIDs)
	}
	countBackgroundRows := func() int {
		t.Helper()
		rows, err := loadSubAgentMailboxMessages(a.sessionDir)
		if err != nil {
			t.Fatalf("loadSubAgentMailboxMessages: %v", err)
		}
		n := 0
		for _, row := range rows {
			if row.Kind != SubAgentMailboxKindBackgroundResult {
				continue
			}
			n++
			if row.MessageID != tools.JobResultMessageID(jobID) {
				t.Fatalf("durable result row MessageID = %q, want the stable %q", row.MessageID, tools.JobResultMessageID(jobID))
			}
			if row.BackgroundID != jobID || row.OwnerTaskID != sub.taskID || row.Attempt != sub.Attempt() || row.OwnerAgentID != sub.instanceID {
				t.Fatalf("durable result row = %#v, want it routed to %s attempt %d", row, sub.taskID, sub.Attempt())
			}
		}
		return n
	}
	if got := countBackgroundRows(); got != 1 {
		t.Fatalf("durable background_result rows after retry = %d, want 1", got)
	}

	a.retryPendingWaitingJobResults()
	if got := countBackgroundRows(); got != 1 {
		t.Fatalf("durable background_result rows after second retry = %d, want the retry to be idempotent", got)
	}
}

func TestRestoreWaitingJobDurableResultWakesOwnTask(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	a.setTaskRecords(map[string]*DurableTaskRecord{
		"task-replay": {
			TaskID:            "task-replay",
			Attempt:           1,
			LatestInstanceID:  "worker-replay",
			State:             string(SubAgentStateWaitingJob),
			RuntimeParked:     true,
			PendingJobIDs:     []string{"job-replay"},
			LifecycleRevision: 2,
			ResumePolicy:      taskResumePolicyNotify,
		},
	})
	rows := []SubAgentMailboxMessage{{
		MessageID:    "mailbox-result-replay",
		TaskID:       "task-replay",
		Attempt:      1,
		BackgroundID: "job-replay",
		OwnerAgentID: "worker-replay",
		OwnerTaskID:  "task-replay",
		Kind:         SubAgentMailboxKindBackgroundResult,
		Priority:     SubAgentMailboxPriorityNotify,
		MessageType:  AgentMessageTypeNotice,
		Summary:      "[Background job job-replay finished]",
	}}

	a.reconcileRestoredWaitingJobTasks(a.SessionDir(), rows, nil, nil, nil, nil)

	rec := waitingJobRecordForTest(t, a, "task-replay")
	if rec.State != string(SubAgentStateIdle) {
		t.Fatalf("record state = %q, want the durable result to clear the wait to idle", rec.State)
	}
	if len(rec.PendingJobIDs) != 0 {
		t.Fatalf("record PendingJobIDs = %v, want cleared", rec.PendingJobIDs)
	}
	route, _, routed := a.resolveOwnedMailboxRoute(rows[0])
	if route != ownedMailboxRouteWakeOwnJob {
		t.Fatalf("resolveOwnedMailboxRoute() route = %v, want the durable result to wake its own task", route)
	}
	if routed == nil || routed.TaskID != "task-replay" {
		t.Fatalf("resolveOwnedMailboxRoute() record = %#v, want task-replay", routed)
	}
}

func TestJobFinishedLiveMailboxUsesStableMessageID(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	a.activateLoadedSession(&loadedSessionState{SessionPath: a.SessionDir()})
	payload := &tools.JobFinishedPayload{
		BackgroundID: "job-stable-live",
		SessionDir:   a.sessionDir,
		Status:       "completed (exit code 0)",
		Message:      "sample result",
	}
	if _, err := tools.WriteJobResultOutbox(payload); err != nil {
		t.Fatalf("WriteJobResultOutbox: %v", err)
	}
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: a.instanceID, Payload: payload})

	stableID := tools.JobResultMessageID("job-stable-live")
	countStableRows := func() int {
		t.Helper()
		rows, err := loadSubAgentMailboxMessages(a.sessionDir)
		if err != nil {
			t.Fatalf("loadSubAgentMailboxMessages: %v", err)
		}
		n := 0
		for _, row := range rows {
			if row.MessageID == stableID {
				n++
			}
		}
		return n
	}
	if got := countStableRows(); got != 1 {
		t.Fatalf("live mailbox rows with the stable MessageID = %d, want 1", got)
	}

	// A restart replays the durable outbox; the stable row must dedupe instead of
	// appending a second copy.
	entries, err := tools.LoadJobResultOutbox(a.sessionDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("LoadJobResultOutbox() = %d entries, %v; want one", len(entries), err)
	}
	rows, err := loadSubAgentMailboxMessages(a.sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	a.replayRestoredJobResultOutbox(rows, entries, nil, nil)
	if got := countStableRows(); got != 1 {
		t.Fatalf("mailbox rows after outbox replay = %d, want the stable row deduped", got)
	}

	// The consumed ack uses the same MessageID and must clean the outbox row.
	if err := a.markSubAgentMailboxConsumed(stableID); err != nil {
		t.Fatalf("markSubAgentMailboxConsumed: %v", err)
	}
	if tools.JobResultOutboxExists(a.sessionDir, "job-stable-live") {
		t.Fatal("outbox row still exists after its consumed ack")
	}

	// A crash between the consumed ack and the outbox unlink leaves both the
	// consumed row and the outbox file; restore finishes the cleanup without
	// replaying the result.
	if _, err := tools.WriteJobResultOutbox(payload); err != nil {
		t.Fatalf("WriteJobResultOutbox: %v", err)
	}
	rows, err = loadSubAgentMailboxMessages(a.sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	a.replayRestoredJobResultOutbox(rows, []tools.JobResultOutboxEntry{entries[0]}, nil, nil)
	if tools.JobResultOutboxExists(a.sessionDir, "job-stable-live") {
		t.Fatal("consumed outbox row was not cleaned by the restore replay")
	}
	if got := countStableRows(); got != 1 {
		t.Fatalf("mailbox rows after consumed-outbox cleanup = %d, want the result replayed only once", got)
	}
}

func TestRestoreWaitingJobOutboxEnumerationErrorKeepsWait(t *testing.T) {
	t.Run("directory read error", func(t *testing.T) {
		stopAllJobsForTest(t)
		a := newTestMainAgent(t, t.TempDir())
		a.setTaskRecords(map[string]*DurableTaskRecord{
			"task-outbox-blocked": {
				TaskID:            "task-outbox-blocked",
				Attempt:           1,
				State:             string(SubAgentStateWaitingJob),
				RuntimeParked:     true,
				PendingJobIDs:     []string{"job-missing"},
				LifecycleRevision: 1,
				ResumePolicy:      taskResumePolicyNotify,
			},
		})
		a.reconcileRestoredWaitingJobTasks(a.SessionDir(), nil, nil, errors.New("outbox directory unreadable"), nil, nil)
		rec := waitingJobRecordForTest(t, a, "task-outbox-blocked")
		if rec.State != string(SubAgentStateWaitingJob) || !slices.Equal(rec.PendingJobIDs, []string{"job-missing"}) {
			t.Fatalf("record = state %q pending %v, want the wait kept while enumeration is incomplete", rec.State, rec.PendingJobIDs)
		}
	})
	t.Run("corrupt entry", func(t *testing.T) {
		stopAllJobsForTest(t)
		a := newTestMainAgent(t, t.TempDir())
		a.setTaskRecords(map[string]*DurableTaskRecord{
			"task-outbox-blocked": {
				TaskID:            "task-outbox-blocked",
				Attempt:           1,
				State:             string(SubAgentStateWaitingJob),
				RuntimeParked:     true,
				PendingJobIDs:     []string{"job-missing"},
				LifecycleRevision: 1,
				ResumePolicy:      taskResumePolicyNotify,
			},
		})
		corruptPath := filepath.Join(a.sessionDir, "subagents", "job-results", "job-corrupt.json")
		if err := os.MkdirAll(filepath.Dir(corruptPath), 0o700); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(corruptPath, []byte("{not json"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		entries, err := tools.LoadJobResultOutbox(a.sessionDir)
		if err == nil {
			t.Fatal("LoadJobResultOutbox() error = nil, want corruption reported")
		}
		a.reconcileRestoredWaitingJobTasks(a.SessionDir(), nil, entries, err, nil, nil)
		rec := waitingJobRecordForTest(t, a, "task-outbox-blocked")
		if rec.State != string(SubAgentStateWaitingJob) || !slices.Equal(rec.PendingJobIDs, []string{"job-missing"}) {
			t.Fatalf("record = state %q pending %v, want the wait kept while enumeration is incomplete", rec.State, rec.PendingJobIDs)
		}
	})
}

func TestMergeDurableTaskRecordsKeepsClearedPendingJobs(t *testing.T) {
	base := map[string]*DurableTaskRecord{
		"task-merge": {
			TaskID:        "task-merge",
			State:         string(SubAgentStateWaitingJob),
			Attempt:       1,
			PendingJobIDs: []string{"job-1"},
		},
	}
	extra := map[string]*DurableTaskRecord{
		"task-merge": {
			TaskID:  "task-merge",
			State:   string(SubAgentStateWaitingJob),
			Attempt: 1,
		},
	}
	merged := mergeDurableTaskRecords(base, extra)["task-merge"]
	if merged == nil {
		t.Fatal("merged record = nil")
	}
	if len(merged.PendingJobIDs) != 0 {
		t.Fatalf("merged PendingJobIDs = %v, want the later cleared set to win", merged.PendingJobIDs)
	}
}

func TestRestoreWaitingJobOutboxResultWakesTask(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 2)
	a.setTaskRecords(map[string]*DurableTaskRecord{
		"task-outbox": {
			TaskID:            "task-outbox",
			Attempt:           1,
			LatestInstanceID:  "worker-outbox",
			State:             string(SubAgentStateWaitingJob),
			RuntimeParked:     true,
			PendingJobIDs:     []string{"job-outbox"},
			LifecycleRevision: 2,
			ResumePolicy:      taskResumePolicyNotify,
		},
	})
	payload := &tools.JobFinishedPayload{
		BackgroundID: "job-outbox",
		AgentID:      "worker-outbox",
		TaskID:       "task-outbox",
		TaskAttempt:  1,
		SessionDir:   a.sessionDir,
		Status:       "completed (exit code 0)",
		Message:      "sample result",
	}
	if _, err := tools.WriteJobResultOutbox(payload); err != nil {
		t.Fatalf("WriteJobResultOutbox: %v", err)
	}
	outbox, err := tools.LoadJobResultOutbox(a.sessionDir)
	if err != nil || len(outbox) != 1 {
		t.Fatalf("LoadJobResultOutbox() = %d entries, %v; want one", len(outbox), err)
	}

	a.reconcileRestoredWaitingJobTasks(a.SessionDir(), nil, outbox, nil, nil, nil)

	rec := waitingJobRecordForTest(t, a, "task-outbox")
	if rec.State != string(SubAgentStateIdle) {
		t.Fatalf("record state = %q, want the durable outbox result to clear the wait to idle", rec.State)
	}
	if len(rec.PendingJobIDs) != 0 {
		t.Fatalf("record PendingJobIDs = %v, want cleared", rec.PendingJobIDs)
	}

	a.replayRestoredJobResultOutbox(nil, outbox, nil, nil)

	rows, err := loadSubAgentMailboxMessages(a.sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	var delivered []SubAgentMailboxMessage
	for _, row := range rows {
		if row.Kind == SubAgentMailboxKindBackgroundResult {
			delivered = append(delivered, row)
		}
	}
	if len(delivered) != 1 {
		t.Fatalf("durable background_result rows = %d, want exactly one", len(delivered))
	}
	row := delivered[0]
	if row.MessageID != tools.JobResultMessageID("job-outbox") || row.BackgroundID != "job-outbox" ||
		row.OwnerTaskID != "task-outbox" || row.TaskID != "task-outbox" || row.Attempt != 1 {
		t.Fatalf("durable result row = %#v, want the original task/attempt/owner", row)
	}
	if !tools.JobResultOutboxExists(a.sessionDir, "job-outbox") {
		t.Fatal("outbox row was removed before the mailbox row was consumed")
	}
	route, _, _ := a.resolveOwnedMailboxRoute(row)
	if route != ownedMailboxRouteWakeOwnJob {
		t.Fatalf("resolveOwnedMailboxRoute() = %v, want the durable result to wake its own task", route)
	}
}

func TestWaitingJobFailedAppendReconcileKeepsWait(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 2)
	sub := newControllableTestSubAgent(t, a, "task-interleave")
	sub.setState(SubAgentStateRunning, "working")
	jobID := startTaskJobForTest(t, sub, "sleep 60")
	if !sub.enterWaitingJobIfActive() {
		t.Fatal("enterWaitingJobIfActive() = false")
	}
	stopTestJobAndWaitInactive(t, a.SessionDir(), jobID)
	deadline := time.Now().Add(5 * time.Second)
	for !tools.JobResultOutboxExists(a.sessionDir, jobID) {
		if time.Now().After(deadline) {
			entries, err := tools.LoadJobResultOutbox(a.sessionDir)
			t.Fatalf("outbox missing after finish: session=%v entries=%#v err=%v", a.sessionDir, entries, err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	a.waitingJobResultPersistHook = func(*SubAgentMailboxMessage) error {
		return errors.New("sample mailbox append failure")
	}
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: sub.instanceID, Payload: &tools.JobFinishedPayload{
		BackgroundID: jobID,
		AgentID:      sub.instanceID,
		TaskID:       sub.taskID,
		TaskAttempt:  sub.Attempt(),
		SessionDir:   a.sessionDir,
		Status:       "completed (exit code 0)",
		Message:      "sample result",
	}})

	// A post-park reconcile may run while the only durable copy is the outbox.
	// It must not wake the task or drop its wait.
	a.reconcileWaitingJobWait(sub.taskID, sub.Attempt())
	rec := waitingJobRecordForTest(t, a, sub.taskID)
	if rec.State != string(SubAgentStateWaitingJob) || !slices.Equal(rec.PendingJobIDs, []string{jobID}) {
		t.Fatalf("post-park reconcile = state %q pending %v, want the wait kept", rec.State, rec.PendingJobIDs)
	}
	if got := a.subAgentByID(sub.instanceID); got != nil {
		t.Fatal("post-park reconcile woke the task before the result was durable in its mailbox")
	}

	a.waitingJobResultPersistHook = nil
	a.retryPendingWaitingJobResults()

	rec = waitingJobRecordForTest(t, a, sub.taskID)
	if rec.State == string(SubAgentStateWaitingJob) || len(rec.PendingJobIDs) != 0 {
		t.Fatalf("record after retry = state %q pending %v, want the wait converged", rec.State, rec.PendingJobIDs)
	}
	rows, err := loadSubAgentMailboxMessages(a.sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	count := 0
	for _, row := range rows {
		if row.Kind == SubAgentMailboxKindBackgroundResult && row.OwnerTaskID == sub.taskID {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("owner background_result rows = %d, want exactly one", count)
	}
}

func TestLoadSubAgentMailboxMessagesRepairsTornTail(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "subagents", "mailbox.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	valid := `{"message_id":"m-tail-1","kind":"background_result"}` + "\n"
	if err := os.WriteFile(path, []byte(valid+`{"message_id":"m-tail-2"`), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	rows, err := loadSubAgentMailboxMessages(dir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	if len(rows) != 1 || rows[0].MessageID != "m-tail-1" {
		t.Fatalf("rows = %#v, want the valid prefix only", rows)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(data) != valid {
		t.Fatalf("repaired log = %q, want %q", data, valid)
	}
}

func TestLoadSubAgentMailboxMessagesReportsMidFileCorruption(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "subagents", "mailbox.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	content := `{"message_id":"m-mid-1"}` + "\nnot-json\n" + `{"message_id":"m-mid-3"}` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	ackPath := filepath.Join(dir, "subagents", "mailbox-acks.jsonl")
	if err := os.WriteFile(ackPath, []byte(`{"message_id":"m-mid-1","outcome":"consumed"}`+"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile acks: %v", err)
	}
	rows, err := loadSubAgentMailboxMessages(dir)
	if err == nil {
		t.Fatal("loadSubAgentMailboxMessages() error = nil, want mid-file corruption reported")
	}
	if _, ok := errors.AsType[*MailboxLogCorruptionError](err); !ok {
		t.Fatalf("error = %v, want *MailboxLogCorruptionError", err)
	}
	if len(rows) != 1 || rows[0].MessageID != "m-mid-1" {
		t.Fatalf("rows = %#v, want the valid prefix", rows)
	}
	if !rows[0].Consumed {
		t.Fatal("the valid prefix must still apply its consumed ack")
	}
	if got := maxSubAgentMailboxSeq(dir, rows); got != 1 {
		t.Fatalf("maxSubAgentMailboxSeq() = %d, want the prefix/ack watermark 1", got)
	}
	data, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatalf("ReadFile: %v", readErr)
	}
	if string(data) != content {
		t.Fatal("mid-file corruption must not delete or rewrite bytes")
	}
}

func TestCorruptMailboxBlocksAppendsUntilCleanRestore(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "corrupt-mailbox")
	path := filepath.Join(sessionDir, "subagents", "mailbox.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	content := `{"message_id":"worker-1","agent_id":"worker"}` + "\nnot-json\n" +
		`{"message_id":"worker-9","agent_id":"worker","kind":"notice","summary":"after corruption"}` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	ackPath := filepath.Join(sessionDir, "subagents", "mailbox-acks.jsonl")
	ackContent := `{"message_id":"worker-1","outcome":"consumed"}` + "\nnot-json\n" +
		`{"message_id":"worker-9","outcome":"consumed"}` + "\n"
	if err := os.WriteFile(ackPath, []byte(ackContent), 0o600); err != nil {
		t.Fatalf("WriteFile acks: %v", err)
	}
	rm := recovery.NewRecoveryManager(sessionDir)
	if err := rm.PersistMessage("main", message.Message{Role: "user", Content: "resume this session"}); err != nil {
		t.Fatalf("PersistMessage(main): %v", err)
	}
	rm.Close()

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	loaded, err := a.loadSessionState(sessionDir)
	if err != nil {
		t.Fatalf("loadSessionState: %v", err)
	}
	if loaded.MailboxWritesBlockedErr == nil {
		t.Fatal("corrupt mailbox restore did not block later writes")
	}
	if loaded.MailboxSeqMax != 1 {
		t.Fatalf("MailboxSeqMax = %d, want the valid-prefix watermark 1", loaded.MailboxSeqMax)
	}
	a.activateLoadedSession(loaded)

	messageID := a.nextSubAgentMailboxMessageID("worker")
	if messageID != "worker-2" {
		t.Fatalf("next mailbox id = %q, want worker-2 above the loaded prefix", messageID)
	}
	msg := SubAgentMailboxMessage{
		MessageID: messageID,
		AgentID:   "worker",
		Kind:      "notice",
		Summary:   "later append",
		CreatedAt: time.Now(),
	}
	if err := a.prepareSubAgentMailboxMessage(&msg); err == nil {
		t.Fatal("persistSubAgentMailboxMessage succeeded on a corrupt mailbox")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile after blocked append: %v", err)
	}
	if string(data) != content {
		t.Fatal("blocked append changed the corrupt mailbox bytes")
	}
	if err := a.appendSubAgentMailboxAck(SubAgentMailboxAckRecord{
		MessageID: messageID,
		Outcome:   mailboxAckOutcomeConsumed,
	}); err == nil {
		t.Fatal("appendSubAgentMailboxAck succeeded while mailbox state was corrupt")
	}
	ackData, err := os.ReadFile(ackPath)
	if err != nil {
		t.Fatalf("ReadFile acks after blocked append: %v", err)
	}
	if string(ackData) != ackContent {
		t.Fatal("blocked append changed the corrupt mailbox ack bytes")
	}

	repaired := `{"message_id":"worker-1","agent_id":"worker"}` + "\n" +
		`{"message_id":"worker-9","agent_id":"worker","kind":"notice","summary":"after corruption"}` + "\n"
	if err := os.WriteFile(path, []byte(repaired), 0o600); err != nil {
		t.Fatalf("WriteFile repaired: %v", err)
	}
	repairedAcks := `{"message_id":"worker-1","outcome":"consumed"}` + "\n" +
		`{"message_id":"worker-9","outcome":"consumed"}` + "\n"
	if err := os.WriteFile(ackPath, []byte(repairedAcks), 0o600); err != nil {
		t.Fatalf("WriteFile repaired acks: %v", err)
	}
	loaded, err = a.loadSessionState(sessionDir)
	if err != nil {
		t.Fatalf("loadSessionState repaired: %v", err)
	}
	if loaded.MailboxWritesBlockedErr != nil {
		t.Fatal("clean mailbox restore left writes blocked")
	}
	a.activateLoadedSession(loaded)
	messageID = a.nextSubAgentMailboxMessageID("worker")
	if messageID != "worker-10" {
		t.Fatalf("next mailbox id after clean restore = %q, want worker-10", messageID)
	}
	msg.MessageID = messageID
	if err := a.prepareSubAgentMailboxMessage(&msg); err != nil {
		t.Fatalf("prepareSubAgentMailboxMessage after clean restore: %v", err)
	}
	rows, err := loadSubAgentMailboxMessages(sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages after append: %v", err)
	}
	if len(rows) != 3 || rows[2].MessageID != messageID || rows[2].Summary != "later append" {
		t.Fatalf("rows after clean restore = %#v, want the new row persisted after both prior rows", rows)
	}
}

func TestRestoreWaitingJobLostResultKeepsWaitWhenSettlementAppendFails(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	a.setTaskRecords(map[string]*DurableTaskRecord{
		"task-lost-degraded": {
			TaskID:            "task-lost-degraded",
			Attempt:           1,
			LatestInstanceID:  "worker-lost-degraded",
			State:             string(SubAgentStateWaitingJob),
			RuntimeParked:     true,
			PendingJobIDs:     []string{"job-lost-degraded"},
			LifecycleRevision: 2,
			ResumePolicy:      taskResumePolicyNotify,
		},
	})
	// A directory at the journal path makes the durable append fail
	// deterministically.
	journalPath := taskSettlementJournalPath(a.sessionDir)
	if err := os.MkdirAll(journalPath, 0o700); err != nil {
		t.Fatalf("MkdirAll journal path: %v", err)
	}

	a.reconcileRestoredWaitingJobTasks(a.SessionDir(), nil, nil, nil, nil, nil)

	rec := waitingJobRecordForTest(t, a, "task-lost-degraded")
	if rec.State != string(SubAgentStateWaitingJob) {
		t.Fatalf("record state = %q, want the wait kept when the settlement append failed", rec.State)
	}
	if !slices.Equal(rec.PendingJobIDs, []string{"job-lost-degraded"}) {
		t.Fatalf("record PendingJobIDs = %v, want the wait kept", rec.PendingJobIDs)
	}
	if rec.LatestSettlement != nil || rec.SettlementDurable {
		t.Fatalf("record settlement = %#v durable=%v, want none", rec.LatestSettlement, rec.SettlementDurable)
	}

	// The same recovery must succeed once the journal is writable again: the
	// kept wait is what makes the retry possible.
	if err := os.Remove(journalPath); err != nil {
		t.Fatalf("Remove journal dir: %v", err)
	}
	a.reconcileRestoredWaitingJobTasks(a.SessionDir(), nil, nil, nil, nil, nil)
	rec = waitingJobRecordForTest(t, a, "task-lost-degraded")
	if rec.State != string(SubAgentStateFailed) {
		t.Fatalf("record state after retry = %q, want failed", rec.State)
	}
	if !rec.SettlementDurable || rec.LatestSettlement == nil || rec.LatestSettlement.Outcome != string(SubAgentStateFailed) {
		t.Fatalf("record settlement after retry = %#v durable=%v, want a durable failed settlement", rec.LatestSettlement, rec.SettlementDurable)
	}
}

func TestReconcileWaitingJobClearsClaimedResult(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	a.activateLoadedSession(&loadedSessionState{SessionPath: a.SessionDir()})
	sub := newControllableTestSubAgent(t, a, "task-claimed-result")
	if !sub.setState(SubAgentStateRunning, "working") {
		t.Fatal("failed to set runtime running")
	}
	jobID, sender := startJobWithSenderForTest(t, a, sub, "printf done")
	_ = takeJobFinishedPayload(t, sender)
	if !tools.ClaimJobReported(a.SessionDir(), jobID) {
		t.Fatal("first claim of the completion must deliver")
	}
	// Model the completion handler finishing its durable delivery before the
	// wait was registered: the claimed result already has its mailbox row.
	mailbox := SubAgentMailboxMessage{
		MessageID:    tools.JobResultMessageID(jobID),
		TaskID:       sub.taskID,
		Attempt:      sub.Attempt(),
		BackgroundID: jobID,
		OwnerAgentID: sub.instanceID,
		OwnerTaskID:  sub.taskID,
		Kind:         SubAgentMailboxKindBackgroundResult,
		Priority:     SubAgentMailboxPriorityNotify,
		Summary:      "sample result",
	}
	if err := a.persistSubAgentMailboxMessage(mailbox); err != nil {
		t.Fatalf("persistSubAgentMailboxMessage: %v", err)
	}
	a.markSubAgentMailboxSeen(mailbox.MessageID)
	a.setTaskRecords(map[string]*DurableTaskRecord{
		sub.taskID: {
			TaskID:            sub.taskID,
			Attempt:           sub.Attempt(),
			LatestInstanceID:  sub.instanceID,
			State:             string(SubAgentStateWaitingJob),
			RuntimeParked:     true,
			PendingJobIDs:     []string{jobID},
			LifecycleRevision: 1,
			ResumePolicy:      taskResumePolicyNotify,
		},
	})

	a.reconcileWaitingJobWait(sub.taskID, sub.Attempt())

	rec := waitingJobRecordForTest(t, a, sub.taskID)
	if len(rec.PendingJobIDs) != 0 {
		t.Fatalf("record PendingJobIDs = %v, want a claimed result with a durable row to clear the wait", rec.PendingJobIDs)
	}
}

func TestReconcileUncertainMailboxAppendSameKeySucceeds(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	msg := SubAgentMailboxMessage{
		MessageID:      "m-uncertain",
		Kind:           SubAgentMailboxKindBackgroundResult,
		TaskID:         "task-uncertain",
		Attempt:        1,
		Summary:        "sample result",
		CreatedAt:      time.Now(),
		persistPending: true,
	}
	if err := a.persistSubAgentMailboxMessage(msg); err != nil {
		t.Fatalf("persistSubAgentMailboxMessage: %v", err)
	}
	if err := a.reconcileUncertainMailboxAppend(&msg); err != nil {
		t.Fatalf("reconcileUncertainMailboxAppend() = %v, want a complete same-key row to reconcile as success", err)
	}
}
