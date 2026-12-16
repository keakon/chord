package agent

import (
	"context"
	"testing"
	"time"

	"github.com/keakon/chord/internal/tools"
)

// capturingJobEventSender holds completion events so a test can drive the
// agent-side delivery explicitly. The queue stays unacked, which is what a
// running event loop would see right before it dispatches the result.
type capturingJobEventSender struct {
	ch chan *tools.JobFinishedPayload
}

func (s *capturingJobEventSender) SendAgentEvent(_ string, _ string, payload any) {
	if p, ok := payload.(*tools.JobFinishedPayload); ok && p != nil {
		s.ch <- p
	}
}

func startJobWithSenderForTest(t *testing.T, a *MainAgent, sub *SubAgent, command string) (string, *capturingJobEventSender) {
	t.Helper()
	sender := &capturingJobEventSender{ch: make(chan *tools.JobFinishedPayload, 1)}
	ctx := tools.WithAgentID(context.Background(), sub.instanceID)
	ctx = tools.WithTaskID(ctx, sub.taskID)
	ctx = tools.WithTaskAttempt(ctx, sub.Attempt())
	ctx = tools.WithSessionDir(ctx, a.SessionDir())
	ctx = tools.WithEventSender(ctx, sender)
	jobID, err := tools.ExecuteJobForTest(ctx, command, "test job", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}
	return jobID, sender
}

func takeJobFinishedPayload(t *testing.T, sender *capturingJobEventSender) *tools.JobFinishedPayload {
	t.Helper()
	select {
	case payload := <-sender.ch:
		return payload
	case <-time.After(5 * time.Second):
		t.Fatal("job did not report its completion")
		return nil
	}
}

func backgroundResultRowForJob(rows []SubAgentMailboxMessage, taskID string, attempt uint64, jobID string) *SubAgentMailboxMessage {
	stableID := tools.JobResultMessageID(jobID)
	for i := range rows {
		row := &rows[i]
		if row.Kind != SubAgentMailboxKindBackgroundResult {
			continue
		}
		// The generic owner path names the job in its stable MessageID; the
		// wait handshake also carries BackgroundID.
		if row.BackgroundID != jobID && row.MessageID != stableID {
			continue
		}
		if row.TaskID == taskID && (row.Attempt == 0 || row.Attempt == attempt) {
			return row
		}
		// The generic owner path attributes the row by owner identity instead
		// of the exact durable attempt.
		if row.OwnerTaskID == taskID {
			return row
		}
	}
	return nil
}

// A standalone job_kill is an operator stop, not an owner cancel: a task parked
// on that exact job must receive the durable stopped result and wake instead of
// waiting forever for a notification the old suppress path never sent.
func TestJobKillWakesParkedWaitingJobOwner(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	a.activateLoadedSession(&loadedSessionState{SessionPath: a.SessionDir()})
	sub := newControllableTestSubAgent(t, a, "task-kill-wait")
	if !sub.setState(SubAgentStateRunning, "working") {
		t.Fatal("failed to set runtime running")
	}
	a.syncTaskRecordFromSub(sub, "")
	jobID, sender := startJobWithSenderForTest(t, a, sub, "sleep 60")

	rec := waitingJobRecordForTest(t, a, sub.taskID)
	rec.State = string(SubAgentStateWaitingJob)
	rec.RuntimeParked = true
	rec.PendingJobIDs = []string{jobID}
	rec.ResumePolicy = taskResumePolicyNotify
	a.setTaskRecords(map[string]*DurableTaskRecord{sub.taskID: rec})

	if !tools.StopJobByUser(a.SessionDir(), jobID, "no longer needed") {
		t.Fatal("StopJobByUser on a running job must report true")
	}
	payload := takeJobFinishedPayload(t, sender)
	if !payload.UserStopped || payload.RetainForOwner || payload.ParentCancelled {
		t.Fatalf("payload = %+v, want a user stop that is neither retained nor a parent cancel", payload)
	}
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: sub.instanceID, Payload: payload})

	rec = waitingJobRecordForTest(t, a, sub.taskID)
	if len(rec.PendingJobIDs) != 0 {
		t.Fatalf("PendingJobIDs = %v, want the stopped result to clear the wait", rec.PendingJobIDs)
	}
	if rec.State == string(SubAgentStateCancelled) {
		t.Fatal("job_kill cancelled the owner task")
	}
	rows, err := loadSubAgentMailboxMessages(a.SessionDir())
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	if row := backgroundResultRowForJob(rows, sub.taskID, sub.Attempt(), jobID); row == nil {
		t.Fatalf("durable user-stopped result row missing from %#v", rows)
	}
}

// A running owner is not cancelled either: its stopped result becomes a durable
// mailbox row that reaches its transcript before the next request.
func TestJobKillResultReachesRunningOwnerWithoutCancelling(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	a.activateLoadedSession(&loadedSessionState{SessionPath: a.SessionDir()})
	sub := newControllableTestSubAgent(t, a, "task-kill-running")
	if !sub.setState(SubAgentStateRunning, "working") {
		t.Fatal("failed to set runtime running")
	}
	a.syncTaskRecordFromSub(sub, "")
	jobID, sender := startJobWithSenderForTest(t, a, sub, "sleep 60")

	if !tools.StopJobByUser(a.SessionDir(), jobID, "no longer needed") {
		t.Fatal("StopJobByUser on a running job must report true")
	}
	payload := takeJobFinishedPayload(t, sender)
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: sub.instanceID, Payload: payload})

	rec := waitingJobRecordForTest(t, a, sub.taskID)
	if rec.State == string(SubAgentStateCancelled) {
		t.Fatal("job_kill cancelled the owner task")
	}
	if len(rec.PendingJobIDs) != 0 {
		t.Fatalf("PendingJobIDs = %v, want none outside a wait", rec.PendingJobIDs)
	}
	rows, err := loadSubAgentMailboxMessages(a.SessionDir())
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	if row := backgroundResultRowForJob(rows, sub.taskID, sub.Attempt(), jobID); row == nil {
		t.Fatalf("durable result row missing from %#v", rows)
	}
	route, _, _ := a.resolveOwnedMailboxRoute(rows[0])
	if route != ownedMailboxRouteLiveOwner && route != ownedMailboxRouteNone {
		t.Fatalf("resolveOwnedMailboxRoute() = %v, want the running owner (or a deferred spool entry)", route)
	}
}
