package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/message"
)

// mailboxInputFor builds a queued user message that carries a durable mailbox
// identity, so the drop path can be checked for the acceptance mark it must
// release.
func mailboxInputFor(messageID, content string) pendingUserMessage {
	return pendingUserMessage{
		Content:      content,
		MailboxAckID: messageID,
		Mailbox: &message.MailboxMetadata{
			MessageID:   messageID,
			AgentID:     "worker-1",
			TaskID:      "task-cancel-queued",
			MessageType: string(AgentMessageTypeResponse),
		},
	}
}

// A cancel must stop the worker, not just its current turn: the message that
// was already queued for the cancelled task is dropped (and reported as
// dropped), and no further turn starts.
func TestStopSubAgentDropsQueuedInputAndStartsNoTurn(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-cancel-queued")
	if !sub.setState(SubAgentStateRunning, "working") {
		t.Fatal("failed to set runtime running")
	}
	queued := mailboxInputFor("mb-queued-1", "check the status")
	if !sub.enqueueUserMessage(queued) {
		t.Fatal("failed to queue the message")
	}
	if !sub.hasAcceptedMailbox("mb-queued-1") {
		t.Fatal("queued mailbox was not marked accepted")
	}
	// A request is in flight, which is what lets the message sit in the queue.
	sub.llmRequestInFlight.Store(true)

	handle, err := a.stopSubAgentNow("", "", sub.taskID, "stopped by main agent")
	if err != nil {
		t.Fatalf("stopSubAgentNow: %v", err)
	}
	if handle.Status != string(SubAgentStateCancelled) {
		t.Fatalf("handle status = %q, want cancelled", handle.Status)
	}
	if sub.nextTurnID != 0 {
		t.Fatalf("next turn id = %d, want no turn started for the cancelled task", sub.nextTurnID)
	}
	if dropped := sub.hasPendingUserInput(); dropped {
		t.Fatal("queued input survived the cancel")
	}
	if sub.hasAcceptedMailbox("mb-queued-1") {
		t.Fatal("dropped mailbox stayed marked accepted; a later delivery would be dropped as a duplicate")
	}

	record := a.taskRecordByTaskID(sub.taskID)
	if record == nil || record.State != string(SubAgentStateCancelled) || !record.SettlementDurable {
		t.Fatalf("task record = %#v, want a durable cancellation", record)
	}
	if record.CancellationDroppedInputs != 1 {
		t.Fatalf("cancellation_dropped_inputs = %d, want 1", record.CancellationDroppedInputs)
	}
	assertCancellationNotice(t, a, sub.instanceID, sub.taskID, "stopped by main agent", "stopped by main agent", 1)

	sub.llmRequestInFlight.Store(false)
	if !sub.canPark() {
		t.Fatal("cancelled worker cannot park; its run loop and LLM client would leak")
	}
}

// The parent-cancel gate must close before the task-tree job stop: that stop
// waits on process teardown, and a message already queued for the task must not
// start a fresh turn (whose completion could then rewrite the cancellation).
func TestParentCancelClosesTurnAdmissionBeforeJobStop(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-cancel-gate-order")
	if !sub.setState(SubAgentStateRunning, "working") {
		t.Fatal("failed to set runtime running")
	}
	a.syncTaskRecordFromSub(sub, "")
	// The job ignores SIGTERM, so the tree stop stays blocked after signalling
	// until the SIGKILL escalation, which is the window this test inspects.
	jobID := startTaskJobForTest(t, sub, "trap '' TERM; sleep 60")

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		if _, err := a.stopSubAgentNow("", "", sub.taskID, "stopped by main agent"); err != nil {
			t.Errorf("stopSubAgentNow: %v", err)
		}
	}()

	deadline := time.Now().Add(5 * time.Second)
	for jobStateForTest(t, a.SessionDir(), jobID).Status != "stopping" {
		if time.Now().After(deadline) {
			t.Fatal("job never entered stopping")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !sub.rejectsNewTurns() {
		t.Fatal("turn admission stayed open while the job stop was in progress")
	}
	sub.handleUserInput(mailboxInputFor("mb-gate-order", "late status check"))
	if sub.nextTurnID != 0 {
		t.Fatalf("late input started turn %d while the cancel was in progress", sub.nextTurnID)
	}

	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("stopSubAgentNow did not finish")
	}
	record := a.taskRecordByTaskID(sub.taskID)
	if record == nil || record.State != string(SubAgentStateCancelled) {
		t.Fatalf("record = %#v, want a cancelled settlement", record)
	}
}

// Every turn-admission entry shares the stop gate, so a queued continue signal
// cannot start a request on a task that is being settled.
func TestStoppedSubAgentRefusesEveryTurnAdmission(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-cancel-gate")
	if !sub.setState(SubAgentStateRunning, "working") {
		t.Fatal("failed to set runtime running")
	}
	pending := continueMsg{restartStoppedTurn: true}
	sub.pendingContinue = &pending

	sub.requestStop()

	if sub.canStartUserTurn() {
		t.Fatal("canStartUserTurn() = true after a stop request")
	}
	sub.handleContinue(false)
	sub.handleContinueSignal(continueMsg{})
	if sub.pendingContinue != nil {
		t.Fatal("pending continue survived the stop request")
	}
	if sub.nextTurnID != 0 {
		t.Fatalf("next turn id = %d, want no turn started", sub.nextTurnID)
	}
	if reservation := sub.reserveUserMessage(pendingUserMessage{Content: "late"}); reservation != nil {
		t.Fatal("reservation accepted for a stopped task")
	}
}

// A reservation taken before the stop must not commit afterwards: committing
// would queue the message and mark its mailbox accepted on a task that can
// never read it.
func TestStoppedSubAgentRefusesReservationCommit(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-cancel-reservation")
	if !sub.setState(SubAgentStateRunning, "working") {
		t.Fatal("failed to set runtime running")
	}
	reservation := sub.reserveUserMessage(mailboxInputFor("mb-reserved", "late delivery"))
	if reservation == nil {
		t.Fatal("reservation rejected while running")
	}

	sub.requestStop()

	if reservation.Commit() {
		t.Fatal("reservation committed after the stop request")
	}
	sub.inputQueueMu.Lock()
	reserved := sub.inputQueueReservedMessages
	reservedBytes := sub.inputQueueReservedBytes
	sub.inputQueueMu.Unlock()
	if reserved != 0 || reservedBytes != 0 {
		t.Fatalf("reservation accounting = %d messages / %d bytes, want released", reserved, reservedBytes)
	}
	if sub.hasPendingUserInput() {
		t.Fatal("refused reservation still queued the message")
	}
	if sub.hasAcceptedMailbox("mb-reserved") {
		t.Fatal("refused reservation marked its mailbox accepted")
	}
}

// A queued message that reaches the loop after the stop is dropped instead of
// starting a turn, and its mailbox is released for a later delivery.
func TestLateUserInputAfterStopIsDropped(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	sub.requestStop()

	sub.handleUserInput(mailboxInputFor("mb-late", "status check"))

	if sub.nextTurnID != 0 {
		t.Fatalf("next turn id = %d, want no turn started", sub.nextTurnID)
	}
	if sub.llmRequestInFlight.Load() {
		t.Fatal("dropped input started an LLM request")
	}
	for _, msg := range sub.ctxMgr.Snapshot() {
		if strings.Contains(msg.Content, "status check") {
			t.Fatalf("dropped input reached the transcript: %#v", msg)
		}
	}
	select {
	case evt := <-parent.eventCh:
		t.Fatalf("dropped input emitted %q", evt.Type)
	default:
	}
}

// A Complete that arrives after the task stopped accepting turns is refused
// with an error result that forbids a retry, and never produces a completion.
func TestFinishCompletionRejectedAfterStop(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	sub.requestStop()

	sub.finishCompletion("call-complete", &AgentResult{Summary: "done"})

	var result *message.Message
	snapshot := sub.ctxMgr.Snapshot()
	for i := range snapshot {
		if snapshot[i].Role == message.RoleTool && snapshot[i].ToolCallID == "call-complete" {
			result = &snapshot[i]
		}
	}
	if result == nil {
		t.Fatalf("no tool result recorded for the refused completion: %#v", snapshot)
	}
	if result.ToolStatus != string(message.ToolStatusError) || !strings.Contains(result.Content, "do not retry") {
		t.Fatalf("refused completion result = %#v, want an error that forbids a retry", result)
	}
	select {
	case evt := <-parent.eventCh:
		t.Fatalf("refused completion emitted %q", evt.Type)
	default:
	}
}
