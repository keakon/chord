package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/tools"
)

func TestWaitingJobParkAndWakeKeepRuntimeSlot(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	governor := newResourceGovernor(config.OrchestrationConfig{MaxLiveRuntimes: 1})
	a.governor = governor
	a.sem = governor.runtimeSlots

	sub := newControllableTestSubAgent(t, a, "task-wait")
	sub.setState(SubAgentStateRunning, "working")
	if err := a.acquireSubAgentSlot(sub); err != nil {
		t.Fatalf("acquire initial runtime slot: %v", err)
	}
	if !sub.setState(SubAgentStateWaitingJob, waitingJobReason) {
		t.Fatal("setState(waiting_job) failed")
	}

	start := make(chan struct{})
	parked := make(chan bool, 1)
	woken := make(chan struct{})
	go func() {
		<-start
		parked <- a.releaseWaitingJobRuntimeSlot(sub)
	}()
	go func() {
		<-start
		a.wakeWaitingJobRuntime(sub)
		close(woken)
	}()
	close(start)

	select {
	case <-woken:
	case <-time.After(time.Second):
		t.Fatal("waiting-job wake did not complete")
	}
	select {
	case <-parked:
	case <-time.After(time.Second):
		t.Fatal("waiting-job park did not complete")
	}

	if got := sub.State(); got != SubAgentStateRunning {
		t.Fatalf("sub.State() = %q, want running", got)
	}
	if held, _ := sub.slotState(); !held {
		t.Fatal("running runtime does not hold a governor slot")
	}
	if got := governor.snapshot().RuntimeInUse; got != 1 {
		t.Fatalf("RuntimeInUse = %d, want 1", got)
	}
}

func TestWaitingJobWakeRetriesAfterRuntimeCapacityIsReleased(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	governor := newResourceGovernor(config.OrchestrationConfig{MaxLiveRuntimes: 1})
	governor.maxBorrowed = 0
	governor.maxBypassed = 0
	a.governor = governor
	a.sem = governor.runtimeSlots

	sub := newControllableTestSubAgent(t, a, "task-wait")
	sub.setState(SubAgentStateRunning, "working")
	if err := a.acquireSubAgentSlot(sub); err != nil {
		t.Fatalf("acquire initial runtime slot: %v", err)
	}
	jobID := startTaskJobForTest(t, sub, "sleep 60")
	sub.setPendingJobIDs([]string{jobID})
	if !sub.setState(SubAgentStateWaitingJob, waitingJobReason) {
		t.Fatal("setState(waiting_job) failed")
	}
	a.syncTaskRecordFromSub(sub, "")
	a.releaseSubAgentSlot(sub)

	blocker := &SubAgent{}
	if err := a.acquireSubAgentSlot(blocker); err != nil {
		t.Fatalf("occupy runtime capacity: %v", err)
	}
	stopTestJobAndWaitInactive(t, a.SessionDir(), jobID)
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: sub.instanceID, Payload: &tools.JobFinishedPayload{
		BackgroundID: jobID,
		AgentID:      sub.instanceID,
		TaskID:       sub.taskID,
		TaskAttempt:  sub.Attempt(),
		Status:       "completed (exit code 0)",
		Message:      "[Background job " + jobID + " finished]\n\nStatus: completed (exit code 0)",
	}})

	if got := sub.State(); got != SubAgentStateWaitingJob {
		t.Fatalf("sub.State() after slot refusal = %q, want waiting_job", got)
	}
	if held, _ := sub.slotState(); held {
		t.Fatal("waiting runtime acquired a slot despite exhausted capacity")
	}
	rec := waitingJobRecordForTest(t, a, sub.taskID)
	if rec.State != string(SubAgentStateWaitingJob) || len(rec.PendingJobIDs) != 0 {
		t.Fatalf("record after slot refusal = state:%q pending:%v, want waiting_job with no pending job IDs", rec.State, rec.PendingJobIDs)
	}
	a.subAgentMailboxIDsMu.Lock()
	queued := len(a.ownedSubAgentMailboxes[sub.instanceID])
	a.subAgentMailboxIDsMu.Unlock()
	if queued != 1 {
		t.Fatalf("queued owned mailbox count = %d, want the durable job result retained", queued)
	}
	if got := a.OrchestrationStats().RuntimeBypassRejected; got != 1 {
		t.Fatalf("RuntimeBypassRejected = %d, want 1", got)
	}

	a.releaseSubAgentSlot(blocker)
	a.dispatch(Event{Type: eventWorkflowCapacity})

	if got := sub.State(); got != SubAgentStateRunning {
		t.Fatalf("sub.State() after capacity release = %q, want running", got)
	}
	if held, _ := sub.slotState(); !held {
		t.Fatal("resumed runtime does not hold a governor slot")
	}
	if got := governor.snapshot().RuntimeInUse; got != 1 {
		t.Fatalf("RuntimeInUse = %d, want the resumed runtime to be counted", got)
	}
	if got := len(sub.ctxAppendCh); got != 1 {
		t.Fatalf("queued context append count = %d, want the retained job result delivered once", got)
	}
	select {
	case msg := <-sub.ctxAppendCh:
		if !strings.Contains(msg.Content, jobID) {
			t.Fatalf("job result context = %q, want job ID %q", msg.Content, jobID)
		}
	default:
		t.Fatal("job result context was not queued")
	}
	a.jobWaitMu.Lock()
	retries := len(a.waitingJobWakeRetries)
	a.jobWaitMu.Unlock()
	if retries != 0 {
		t.Fatalf("waiting-job wake retries = %d, want cleared after success", retries)
	}
}
