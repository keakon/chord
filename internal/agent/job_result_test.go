package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

func backgroundResultPayload(agentID, backgroundID, description string) *tools.JobFinishedPayload {
	return &tools.JobFinishedPayload{
		BackgroundID: backgroundID,
		AgentID:      agentID,
		Status:       "completed (exit code 0)",
		Message:      "[Background job " + backgroundID + " finished]\n\nStatus: completed (exit code 0)\nPurpose: " + description,
	}
}

func mainInboxBackgroundResults(a *MainAgent) []SubAgentMailboxMessage {
	var out []SubAgentMailboxMessage
	for _, msg := range a.subAgentInbox.normal {
		if msg.Kind == SubAgentMailboxKindBackgroundResult {
			out = append(out, msg)
		}
	}
	return out
}

func TestHandleBackgroundObjectFinishedForMainIdleStartsTurnAndDelivers(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: a.instanceID, Payload: backgroundResultPayload(a.instanceID, "job-1", "Run production build")})

	if a.turn == nil {
		t.Fatal("expected new turn to start after main background result")
	}
	if got := len(a.pendingUserMessages); got != 0 {
		t.Fatalf("len(pendingUserMessages) = %d, want 0: a background result is queued durably, not in memory", got)
	}
	if got := len(a.pendingSubAgentMailboxes); got != 1 {
		t.Fatalf("len(pendingSubAgentMailboxes) = %d, want the durable result staged for the boundary", got)
	}

	overlays := a.buildTurnOverlayMessages()
	if len(overlays) != 1 {
		t.Fatalf("overlay count = %d, want 1", len(overlays))
	}
	delivered := overlays[0]
	if delivered.Role != message.RoleUser || delivered.Kind != message.KindBackgroundResult {
		t.Fatalf("overlay = %#v, want a user KindBackgroundResult message", delivered)
	}
	if delivered.Mailbox == nil || delivered.Mailbox.Kind != string(SubAgentMailboxKindBackgroundResult) {
		t.Fatalf("overlay mailbox metadata = %#v", delivered.Mailbox)
	}
	if !strings.Contains(delivered.Content, "Run production build") {
		t.Fatalf("overlay content = %q, want build description", delivered.Content)
	}
	ctx := a.ctxMgr.Snapshot()
	if len(ctx) != 1 || ctx[0].Kind != message.KindBackgroundResult {
		t.Fatalf("context = %#v, want the durable background result", ctx)
	}
	// The durable row is recognized as delivered, so a restore does not replay
	// a result the model already saw.
	if _, ok := conversationMailboxIDs(ctx)[delivered.Mailbox.MessageID]; !ok {
		t.Fatalf("conversationMailboxIDs = %v, want the delivered background result", conversationMailboxIDs(ctx))
	}
	a.flushPersist()
	persisted, err := a.recoveryManager().LoadMessages("main")
	if err != nil {
		t.Fatalf("LoadMessages(main): %v", err)
	}
	if len(persisted) != 1 || persisted[0].Kind != message.KindBackgroundResult {
		t.Fatalf("persisted = %#v, want a durable background result", persisted)
	}
}

func TestHandleBackgroundObjectFinishedForMainQueuesDurablyWhileBusy(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.newTurn("")
	if a.turn == nil {
		t.Fatal("expected active turn")
	}
	turnID := a.turn.ID
	assistant := message.Message{
		Role: "assistant",
		ToolCalls: []message.ToolCall{
			{ID: "grep-1", Name: "grep", Args: []byte(`{"pattern":"TODO","paths":["internal"],"includes":["**/*.go"]}`)},
		},
	}
	a.ctxMgr.Append(assistant)
	a.persistAsync("main", assistant)
	a.flushPersist()
	a.turn.PendingToolCalls.Store(1)
	a.turn.TotalToolCalls.Store(1)
	a.turn.recordPendingToolCall(PendingToolCall{CallID: "grep-1", Name: "grep", ArgsJSON: `{"pattern":"TODO","paths":["internal"],"includes":["**/*.go"]}`})

	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: a.instanceID, Payload: backgroundResultPayload(a.instanceID, "job-1", "Run production build")})
	a.flushPersist()

	if a.turn == nil || a.turn.ID != turnID {
		t.Fatalf("turn = %+v, want original active turn %d", a.turn, turnID)
	}
	if got := len(a.pendingUserMessages); got != 0 {
		t.Fatalf("len(pendingUserMessages) = %d, want 0", got)
	}
	if got := len(a.pendingSubAgentMailboxes); got != 0 {
		t.Fatalf("len(pendingSubAgentMailboxes) = %d, want nothing staged mid-batch", got)
	}
	if got := len(mainInboxBackgroundResults(a)); got != 1 {
		t.Fatalf("main inbox background results = %d, want 1", got)
	}
	msgs := a.ctxMgr.Snapshot()
	if len(msgs) != 1 {
		t.Fatalf("len(ctx snapshot) = %d, want 1 assistant tool-call message only", len(msgs))
	}
	if got := a.turn.PendingToolCalls.Load(); got != 1 {
		t.Fatalf("PendingToolCalls = %d, want 1", got)
	}
	restored, err := a.recoveryManager().LoadMessages("main")
	if err != nil {
		t.Fatalf("LoadMessages(main): %v", err)
	}
	if len(restored) != 1 {
		t.Fatalf("len(restored) = %d, want 1 assistant tool-call message only", len(restored))
	}
	// The result is durable in the mailbox log before it is shown, so a restart
	// or a session switch replays it instead of dropping it.
	rows, err := loadSubAgentMailboxMessages(a.sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	backgroundRows := 0
	for _, row := range rows {
		if row.Kind == SubAgentMailboxKindBackgroundResult {
			backgroundRows++
			if !strings.Contains(row.Summary, "Run production build") {
				t.Fatalf("durable row summary = %q, want build description", row.Summary)
			}
		}
	}
	if backgroundRows != 1 {
		t.Fatalf("durable background_result rows = %d, want 1", backgroundRows)
	}
}

func TestHandleBackgroundObjectFinishedForMainKeepsDistinctDurableRows(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")

	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: a.instanceID, Payload: backgroundResultPayload(a.instanceID, "job-1", "Run production build")})
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: a.instanceID, Payload: backgroundResultPayload(a.instanceID, "job-2", "Upload release bundle")})

	// One durable row per finished job: a JOB RESULT card without its own
	// backing transcript slot would make the live view disagree with a restored
	// session about how many results exist.
	rows := mainInboxBackgroundResults(a)
	if len(rows) != 2 {
		t.Fatalf("main inbox background results = %d, want 2 distinct entries", len(rows))
	}
	if !strings.Contains(rows[0].Summary, "Run production build") {
		t.Fatalf("first row = %q, want job-1", rows[0].Summary)
	}
	if !strings.Contains(rows[1].Summary, "Upload release bundle") {
		t.Fatalf("second row = %q, want job-2", rows[1].Summary)
	}
	if rows[0].MessageID == "" || rows[0].MessageID == rows[1].MessageID {
		t.Fatalf("message ids = (%q, %q), want two distinct durable ids", rows[0].MessageID, rows[1].MessageID)
	}
}

func TestHandleBackgroundObjectFinishedForMainDoesNotCoalesceAcrossUserInput(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")

	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: a.instanceID, Payload: backgroundResultPayload(a.instanceID, "job-1", "Run production build")})
	a.handleUserMessage(Event{Payload: "queued user follow-up"})
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: a.instanceID, Payload: backgroundResultPayload(a.instanceID, "job-2", "Upload release bundle")})

	finishDeliveryWrites(t, a)
	if got := a.delivery.committed.Inputs; len(got) != 1 || got[0].Content != "queued user follow-up" {
		t.Fatalf("durable inputs = %#v, want only the queued user follow-up", got)
	}
	rows := mainInboxBackgroundResults(a)
	if len(rows) != 2 {
		t.Fatalf("main inbox background results = %d, want 2 distinct entries", len(rows))
	}
	if !strings.Contains(rows[0].Summary, "Run production build") || !strings.Contains(rows[1].Summary, "Upload release bundle") {
		t.Fatalf("rows = (%q, %q), want job-1 then job-2", rows[0].Summary, rows[1].Summary)
	}
}

func TestHandleBackgroundObjectFinishedForMainDeliversAfterToolBatch(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	assistant := message.Message{
		Role: "assistant",
		ToolCalls: []message.ToolCall{
			{ID: "grep-1", Name: "grep", Args: []byte(`{"pattern":"TODO","paths":["internal"],"includes":["**/*.go"]}`)},
		},
	}
	a.ctxMgr.Append(assistant)
	a.turn.PendingToolCalls.Store(1)
	a.turn.TotalToolCalls.Store(1)
	a.turn.recordPendingToolCall(PendingToolCall{CallID: "grep-1", Name: "grep", ArgsJSON: `{"pattern":"TODO","paths":["internal"],"includes":["**/*.go"]}`})

	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: a.instanceID, Payload: backgroundResultPayload(a.instanceID, "job-1", "Run production build")})

	// A result that arrives while a tool batch is open must never land between
	// the assistant tool_calls message and the tool result that closes it.
	if msgs := a.ctxMgr.Snapshot(); len(msgs) != 1 {
		t.Fatalf("len(ctx snapshot) = %d, want only the assistant tool-call message", len(msgs))
	}

	a.handleToolResult(Event{Type: EventToolResult, TurnID: a.turn.ID, Payload: &ToolResultPayload{
		CallID:   "grep-1",
		Name:     "grep",
		ArgsJSON: `{"pattern":"TODO","paths":["internal"],"includes":["**/*.go"]}`,
		Result:   "No matches found.",
		TurnID:   a.turn.ID,
	}})
	a.prepareSubAgentMailboxBatchForTurnContinuation()
	a.buildTurnOverlayMessages()

	msgs := a.ctxMgr.Snapshot()
	if len(msgs) != 3 {
		t.Fatalf("len(ctx snapshot) = %d, want 3", len(msgs))
	}
	if msgs[1].Role != "tool" || msgs[1].ToolCallID != "grep-1" {
		t.Fatalf("tool result message = %#v, want grep-1 tool result", msgs[1])
	}
	if msgs[2].Role != "user" || msgs[2].Kind != message.KindBackgroundResult {
		t.Fatalf("delivered background completion = %#v, want user KindBackgroundResult", msgs[2])
	}
	if !strings.Contains(msgs[2].Content, "Run production build") {
		t.Fatalf("delivered content = %q, want build description", msgs[2].Content)
	}
	if got := len(a.pendingUserMessages); got != 0 {
		t.Fatalf("len(pendingUserMessages) = %d, want 0", got)
	}
}

func TestHandleBackgroundObjectFinishedRoutesToOwnerSubAgentOnly(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sub := &SubAgent{
		instanceID:  "builder-2",
		taskID:      "task-owner-only",
		parent:      a,
		parentCtx:   ctx,
		cancel:      cancel,
		ctxAppendCh: make(chan message.Message, 1),
		continueCh:  make(chan continueMsg, 1),
	}
	sub.setAttempt(1)
	a.subs.mu.Lock()
	a.subs.subAgents[sub.instanceID] = sub
	a.subs.mu.Unlock()

	payload := backgroundResultPayload(sub.instanceID, "job-7", "Run production build")
	payload.TaskID = sub.taskID
	payload.TaskAttempt = sub.Attempt()

	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: sub.instanceID, Payload: payload})

	select {
	case msg := <-sub.ctxAppendCh:
		if !strings.Contains(msg.Content, "Run production build") {
			t.Fatalf("subagent append msg = %q, want build description", msg.Content)
		}
		if msg.Kind != message.KindBackgroundResult {
			t.Fatalf("subagent append kind = %q, want %q", msg.Kind, message.KindBackgroundResult)
		}
	default:
		t.Fatal("expected subagent to receive background completion context append")
	}
	select {
	case <-sub.continueCh:
		// ok
	default:
		t.Fatal("expected subagent continue signal after background completion")
	}
	for _, msg := range a.ctxMgr.Snapshot() {
		if strings.Contains(msg.Content, "Run production build") {
			t.Fatalf("main context should not receive subagent background result: %q", msg.Content)
		}
	}
}

func TestHandleBackgroundObjectFinishedOrphanOwnerFallsBackToMain(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")

	payload := backgroundResultPayload("builder-gone", "job-9", "Run production build")
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: payload.AgentID, Payload: payload})

	// A terminated owner must not leave a card with no backing transcript slot:
	// the result falls back to the main transcript like a main-owned result.
	if got := len(a.pendingUserMessages); got != 0 {
		t.Fatalf("len(pendingUserMessages) = %d, want 0", got)
	}
	rows := mainInboxBackgroundResults(a)
	if len(rows) != 1 || !strings.Contains(rows[0].Summary, "Run production build") {
		t.Fatalf("main inbox background results = %#v, want one main fallback row", rows)
	}
}

func TestHandleBackgroundObjectFinishedSubOwnerQueueFullSpoolsDurably(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sub := &SubAgent{
		instanceID:        "builder-2",
		taskID:            "task-owner-queue-full",
		parent:            a,
		parentCtx:         ctx,
		cancel:            cancel,
		ctxAppendCh:       make(chan message.Message, 1),
		continueCh:        make(chan continueMsg, 1),
		queueMessageLimit: 1,
	}
	sub.setAttempt(1)
	// Fill the one-message queue so routing the result to the owner is rejected.
	if !sub.TryEnqueueContextAppend(message.Message{Role: message.RoleUser, Content: "already queued", Kind: message.KindBackgroundResult}) {
		t.Fatal("precondition enqueue rejected")
	}
	a.subs.mu.Lock()
	a.subs.subAgents[sub.instanceID] = sub
	a.subs.mu.Unlock()

	payload := backgroundResultPayload(sub.instanceID, "job-8", "Run production build")
	payload.TaskID = sub.taskID
	payload.TaskAttempt = sub.Attempt()
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: sub.instanceID, Payload: payload})
	a.flushPersist()

	// A full owner queue must not drop the result: it stays a durable mailbox
	// row and is spooled under the owner for a later drain.
	rows, err := loadSubAgentMailboxMessages(a.sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	durable := 0
	for _, row := range rows {
		if row.Kind == SubAgentMailboxKindBackgroundResult && strings.Contains(row.Summary, "Run production build") {
			durable++
		}
	}
	if durable != 1 {
		t.Fatalf("durable background_result rows = %d, want 1", durable)
	}
	a.subAgentMailboxIDsMu.Lock()
	owned := len(a.ownedSubAgentMailboxes[sub.instanceID]) + len(a.ownedMailboxSpool[sub.instanceID])
	a.subAgentMailboxIDsMu.Unlock()
	if owned != 1 {
		t.Fatalf("owned queue depth = %d, want the rejected result queued durably under the owner", owned)
	}
	if got := len(sub.ctxAppendCh) + len(sub.ctxAppendOverflow); got != 1 {
		t.Fatalf("owner context append depth = %d, want only the precondition message (no silent drop, no double delivery)", got)
	}
}

func TestBackgroundCompletionToastLevelFollowsTerminalStatus(t *testing.T) {
	tests := []struct {
		status string
		want   string
	}{
		{status: "completed (exit code 0)", want: "info"},
		{status: "failed (exit code 7)", want: "error"},
		{status: "killed (timed out after 120s)", want: "error"},
		{status: "killed (cancelled by job_kill)", want: "warn"},
	}
	for _, tt := range tests {
		if got := backgroundCompletionToastLevel(tt.status); got != tt.want {
			t.Errorf("backgroundCompletionToastLevel(%q) = %q, want %q", tt.status, got, tt.want)
		}
	}
}

// TestHandleJobFinishedDropsCrossSessionCompletion pins the session-identity
// guard: a job that finished after a session switch carries its origin session,
// and its result must not be written into the new session's transcript.
func TestHandleJobFinishedDropsCrossSessionCompletion(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	payload := backgroundResultPayload(a.instanceID, "job-cross-session-drop", "late build")
	payload.SessionDir = a.SessionDir() + "-previous"
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: a.instanceID, Payload: payload})

	if a.turn != nil {
		t.Fatal("a completion from another session must not start a turn")
	}
	if got := len(a.pendingSubAgentMailboxes); got != 0 {
		t.Fatalf("len(pendingSubAgentMailboxes) = %d, want 0 for a dropped completion", got)
	}
	// The drop happens before the reported claim, so the result stays claimable
	// rather than being silently marked delivered.
	if !tools.ClaimJobReported(payload.SessionDir, payload.EffectiveID()) {
		t.Fatal("a dropped cross-session completion must remain claimable")
	}
}

func TestHandleJobFinishedDeliversMatchingSessionCompletion(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	payload := backgroundResultPayload(a.instanceID, "job-cross-session-match", "build")
	payload.SessionDir = a.SessionDir()
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: a.instanceID, Payload: payload})

	if a.turn == nil {
		t.Fatal("a completion from the active session must deliver")
	}
	if got := len(a.pendingSubAgentMailboxes); got != 1 {
		t.Fatalf("len(pendingSubAgentMailboxes) = %d, want 1 for a matching-session completion", got)
	}
}

// drainCompletionToasts returns the completion toasts emitted for one background
// id, so a test can assert on the UI notification independently of the mailbox
// traffic that accompanies it.
func drainCompletionToasts(a *MainAgent, backgroundID string) []ToastEvent {
	var out []ToastEvent
	for {
		select {
		case evt := <-a.outputCh:
			toast, ok := evt.(ToastEvent)
			if !ok || !strings.Contains(toast.Message, backgroundID) {
				continue
			}
			out = append(out, toast)
		default:
			return out
		}
	}
}

// A user-initiated stop must not raise the completion toast: the operator just
// did it, so the notification would only restate their action. The result must
// still reach the transcript so the model learns the job stopped.
func TestHandleJobFinishedSuppressesToastForUserStoppedJob(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	payload := backgroundResultPayload(a.instanceID, "job-1", "Run production build")
	payload.UserStopped = true
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: a.instanceID, Payload: payload})
	a.flushPersist()

	if toasts := drainCompletionToasts(a, "job-1"); len(toasts) != 0 {
		t.Fatalf("user-stopped completion toasts = %v, want none", toasts)
	}
	rows, err := loadSubAgentMailboxMessages(a.sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	durable := 0
	for _, row := range rows {
		if row.Kind == SubAgentMailboxKindBackgroundResult && strings.Contains(row.Summary, "Run production build") {
			durable++
		}
	}
	if durable != 1 {
		t.Fatalf("durable background_result rows = %d, want the stopped result delivered", durable)
	}
}

func TestHandleJobFinishedToastsForNormalCompletion(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: a.instanceID, Payload: backgroundResultPayload(a.instanceID, "job-1", "Run production build")})

	if toasts := drainCompletionToasts(a, "job-1"); len(toasts) != 1 {
		t.Fatalf("completion toasts = %v, want exactly one", toasts)
	}
}

// A waiting_owner task is parked until its owner decides, so the jobs it
// detached keep finishing without a live runtime. Such a result still belongs
// to that task's own queue: attributing it to main would surface a parked
// owner's result in the wrong transcript and drop it from the queue the owner
// drains on its next activation.
func TestHandleJobFinishedAttributesParkedWaitingOwnerResult(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	const (
		taskID        = "task-parked-waiting-owner"
		instanceID    = "worker-parked-waiting-owner"
		parentTaskID  = "task-parked-waiting-owner-parent"
		parentAgentID = "worker-parked-waiting-owner-parent"
		jobID         = "job-parked-waiting-owner-attribution"
	)
	a.setTaskRecords(map[string]*DurableTaskRecord{
		parentTaskID: {
			TaskID:           parentTaskID,
			Attempt:          1,
			LatestInstanceID: parentAgentID,
			State:            string(SubAgentStateRunning),
		},
		taskID: {
			TaskID:           taskID,
			Attempt:          2,
			LatestInstanceID: instanceID,
			OwnerAgentID:     parentAgentID,
			OwnerTaskID:      parentTaskID,
			State:            string(SubAgentStateWaitingOwner),
			RuntimeParked:    true,
			ResumePolicy:     taskResumePolicyNotify,
		},
	})
	payload := backgroundResultPayload(instanceID, jobID, "Run production build")
	payload.TaskID = taskID
	payload.TaskAttempt = 2

	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: instanceID, Payload: payload})

	if a.turn != nil {
		t.Fatal("a parked owner's job result must not start a main turn")
	}
	if got := len(a.pendingSubAgentMailboxes); got != 0 {
		t.Fatalf("len(pendingSubAgentMailboxes) = %d, want the result kept out of the main delivery path", got)
	}
	if got := len(mainInboxBackgroundResults(a)); got != 0 {
		t.Fatalf("main inbox background results = %d, want the result owned by the parked task", got)
	}
	wantMessageID := tools.JobResultMessageID(jobID)
	rows, err := loadSubAgentMailboxMessages(a.sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	var row *SubAgentMailboxMessage
	for i := range rows {
		if rows[i].MessageID == wantMessageID {
			row = &rows[i]
			break
		}
	}
	if row == nil {
		t.Fatalf("durable rows = %#v, want the parked owner's result under %s", rows, wantMessageID)
	}
	if row.TaskID != taskID || row.Attempt != 2 || row.BackgroundID != jobID || row.OwnerTaskID != taskID || row.OwnerAgentID != instanceID {
		t.Fatalf("attributed row = %#v, want task %s attempt 2 job %s owned by %s", row, taskID, jobID, instanceID)
	}
	if row.RetainForOwner {
		t.Fatalf("attributed row = %#v, want no retention flag", row)
	}
	if !strings.Contains(row.Summary, "Run production build") {
		t.Fatalf("attributed summary = %q, want the job completion report", row.Summary)
	}
	if route, _, _ := a.resolveOwnedMailboxRoute(*row); route != ownedMailboxRouteNone {
		t.Fatalf("parked owner route = %v, want the result queued until a legal activation", route)
	}
	if a.ownedMailboxMessageRoutable(*row) {
		t.Fatal("parked owner result reported as immediately routable")
	}
	a.subAgentMailboxIDsMu.Lock()
	queued := append([]SubAgentMailboxMessage(nil), a.ownedSubAgentMailboxes[instanceID]...)
	spooled := len(a.ownedMailboxSpool[instanceID])
	a.subAgentMailboxIDsMu.Unlock()
	if len(queued) != 1 || queued[0].MessageID != wantMessageID || spooled != 0 {
		t.Fatalf("owned queue for %s = %#v (spooled %d), want only the durable result", instanceID, queued, spooled)
	}
	rec := a.taskRecordByTaskID(taskID)
	if rec == nil {
		t.Fatalf("task record for %s = nil", taskID)
	}
	if rec.OwnerAgentID != parentAgentID || rec.OwnerTaskID != parentTaskID {
		t.Fatalf("child record owner = %s/%s, want the self-owned result to keep the parent relationship", rec.OwnerAgentID, rec.OwnerTaskID)
	}
	if !strings.Contains(rec.LastSummary, "Run production build") {
		t.Fatalf("child record summary = %q, want the result summary synced", rec.LastSummary)
	}
}

// A record whose latest instance is unknown still attributes the result to the
// instance the completion names, so the row lands the same way a recorded
// owner would receive it instead of falling back to main.
func TestHandleJobFinishedAttributesParkedWaitingOwnerFromPayloadInstance(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	const (
		taskID     = "task-parked-owner-payload-instance"
		instanceID = "worker-parked-owner-payload-instance"
		jobID      = "job-parked-owner-payload-instance"
	)
	a.setTaskRecords(map[string]*DurableTaskRecord{
		taskID: {
			TaskID:        taskID,
			Attempt:       5,
			State:         string(SubAgentStateWaitingOwner),
			RuntimeParked: true,
			ResumePolicy:  taskResumePolicyNotify,
		},
	})
	payload := backgroundResultPayload(instanceID, jobID, "Run production build")
	payload.TaskID = taskID
	payload.TaskAttempt = 5

	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: instanceID, Payload: payload})

	if a.turn != nil {
		t.Fatal("a parked owner's job result must not start a main turn")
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
		t.Fatalf("durable rows = %#v, want the parked owner's result", rows)
	}
	if row.TaskID != taskID || row.Attempt != 5 || row.OwnerTaskID != taskID || row.OwnerAgentID != instanceID {
		t.Fatalf("attributed row = %#v, want owner %s taken from the payload instance", row, instanceID)
	}
	a.subAgentMailboxIDsMu.Lock()
	queued := append([]SubAgentMailboxMessage(nil), a.ownedSubAgentMailboxes[instanceID]...)
	a.subAgentMailboxIDsMu.Unlock()
	if len(queued) != 1 || queued[0].MessageID != row.MessageID {
		t.Fatalf("owned queue for %s = %#v, want the result queued under the payload instance", instanceID, queued)
	}
}

// A completion that only looks like a parked owner's result — wrong task or
// wrong attempt — keeps the generic fallback: it reaches main like any other
// orphaned result instead of borrowing the parked owner's queue.
func TestHandleJobFinishedKeepsGenericFallbackForWaitingOwnerMismatch(t *testing.T) {
	const (
		parkedTaskID = "task-parked-waiting-owner-mismatch"
		instanceID   = "worker-parked-waiting-owner-mismatch"
	)
	tests := []struct {
		name    string
		taskID  string
		attempt uint64
		jobID   string
	}{
		{name: "task mismatch", taskID: "task-other-parked-owner", attempt: 2, jobID: "job-waiting-owner-task-mismatch"},
		{name: "attempt mismatch", taskID: parkedTaskID, attempt: 3, jobID: "job-waiting-owner-attempt-mismatch"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newTestMainAgent(t, t.TempDir())
			a.setTaskRecords(map[string]*DurableTaskRecord{
				parkedTaskID: {
					TaskID:           parkedTaskID,
					Attempt:          2,
					LatestInstanceID: instanceID,
					State:            string(SubAgentStateWaitingOwner),
					RuntimeParked:    true,
					ResumePolicy:     taskResumePolicyNotify,
				},
			})
			payload := backgroundResultPayload(instanceID, tt.jobID, "Run production build")
			payload.TaskID = tt.taskID
			payload.TaskAttempt = tt.attempt

			a.handleJobFinished(Event{Type: EventJobFinished, SourceID: instanceID, Payload: payload})

			if a.turn == nil {
				t.Fatal("an unattributed result must fall back to the idle main drain")
			}
			if got := len(a.pendingSubAgentMailboxes); got != 1 {
				t.Fatalf("len(pendingSubAgentMailboxes) = %d, want the generic main delivery", got)
			}
			rows, err := loadSubAgentMailboxMessages(a.sessionDir)
			if err != nil {
				t.Fatalf("loadSubAgentMailboxMessages: %v", err)
			}
			var row *SubAgentMailboxMessage
			for i := range rows {
				if rows[i].MessageID == tools.JobResultMessageID(tt.jobID) {
					row = &rows[i]
					break
				}
			}
			if row == nil {
				t.Fatalf("durable rows = %#v, want the generic main fallback row", rows)
			}
			if row.TaskID != "" || row.Attempt != 0 || row.OwnerTaskID != "" || row.OwnerAgentID != "" {
				t.Fatalf("fallback row = %#v, want no parked-owner attribution", row)
			}
			a.subAgentMailboxIDsMu.Lock()
			queued := len(a.ownedSubAgentMailboxes[instanceID]) + len(a.ownedMailboxSpool[instanceID])
			a.subAgentMailboxIDsMu.Unlock()
			if queued != 0 {
				t.Fatalf("owned queue for %s depth = %d, want the mismatch left out of the parked owner's queue", instanceID, queued)
			}
		})
	}
}

// An owner reply rehydrates the same task and attempt under a new instance, so
// a job the previous instance detached still reports the old AgentID. The
// result must land in the current runtime's queue instead of main.
func TestHandleJobFinishedAttributesRehydratedWaitingOwnerResult(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 2)
	const (
		taskID        = "task-owner-reply-job"
		parentAgentID = "worker-owner-reply-job-parent"
		parentTaskID  = "task-owner-reply-job-parent"
	)
	a.setTaskRecords(map[string]*DurableTaskRecord{
		parentTaskID: {
			TaskID:           parentTaskID,
			Attempt:          1,
			LatestInstanceID: parentAgentID,
			State:            string(SubAgentStateRunning),
		},
	})
	sub := newControllableTestSubAgent(t, a, taskID)
	sub.ownerAgentID = parentAgentID
	sub.ownerTaskID = parentTaskID
	if !sub.setState(SubAgentStateWaitingOwner, "need the owner decision") {
		t.Fatal("setState(waiting_owner) failed")
	}
	a.syncTaskRecordFromSub(sub, "")
	oldInstanceID := sub.instanceID
	attempt := sub.Attempt()
	jobID := startTaskJobForTest(t, sub, "sleep 60")
	if !a.parkSubAgent(oldInstanceID) {
		t.Fatal("parkSubAgent() = false, want the waiting_owner runtime parked")
	}
	if got := a.subAgentByID(oldInstanceID); got != nil {
		t.Fatal("waiting_owner runtime was not parked")
	}

	// A context-only rehydrate keeps waiting_owner while attaching a new
	// runtime; the owner's old job result is already attributable to that
	// replacement instance.
	record := a.taskRecordByTaskID(taskID)
	rehydrated, previousAgentID, err := a.rehydrateTask(cloneDurableTaskRecord(record))
	if err != nil {
		t.Fatalf("rehydrateTask: %v", err)
	}
	if previousAgentID != oldInstanceID || rehydrated.instanceID == oldInstanceID {
		t.Fatalf("rehydrated instance = %s (previous %s), want a new instance replacing %s", rehydrated.instanceID, previousAgentID, oldInstanceID)
	}
	if got := rehydrated.State(); got != SubAgentStateWaitingOwner {
		t.Fatalf("rehydrated state = %q, want waiting_owner until the owner reply", got)
	}
	rec := a.taskRecordByTaskID(taskID)
	if rec == nil || rec.Attempt != attempt || rec.LatestInstanceID != rehydrated.instanceID || !durableTaskRecordIncludesInstance(rec, oldInstanceID) {
		t.Fatalf("record after context-only rehydrate = %#v, want new latest %s and old instance in history", rec, rehydrated.instanceID)
	}
	payload := &tools.JobFinishedPayload{
		BackgroundID: jobID,
		AgentID:      oldInstanceID,
		TaskID:       taskID,
		TaskAttempt:  attempt,
		SessionDir:   a.sessionDir,
		Status:       "completed (exit code 0)",
		Message:      "sample owner-reply result",
	}
	if owner := a.waitingOwnerJobRecord(payload, nil); owner == nil || owner.LatestInstanceID != rehydrated.instanceID {
		t.Fatalf("waitingOwnerJobRecord() = %#v, want the rehydrated instance %s while the record is still waiting_owner", owner, rehydrated.instanceID)
	}

	ctx := tools.WithAgentID(context.Background(), parentAgentID)
	ctx = tools.WithTaskID(ctx, parentTaskID)
	handle, err := a.NotifySubAgent(ctx, taskID, "continue with the result", "correction")
	if err != nil {
		t.Fatalf("NotifySubAgent: %v", err)
	}
	if handle.Rehydrated || handle.AgentID != rehydrated.instanceID {
		t.Fatalf("owner reply handle = %#v, want the context-only runtime resumed in place", handle)
	}
	live := a.subAgentByTaskID(taskID)
	if live == nil || live.instanceID != rehydrated.instanceID || live.State() != SubAgentStateRunning || live.Attempt() != attempt {
		t.Fatalf("live runtime = %#v, want instance %s running attempt %d", live, rehydrated.instanceID, attempt)
	}
	rec = a.taskRecordByTaskID(taskID)
	if rec == nil || rec.State != string(SubAgentStateRunning) || rec.LatestInstanceID != rehydrated.instanceID || rec.Attempt != attempt {
		t.Fatalf("record after owner reply = %#v, want running attempt %d on %s", rec, attempt, rehydrated.instanceID)
	}

	stopTestJobAndWaitInactive(t, a.SessionDir(), jobID)
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: oldInstanceID, Payload: payload})

	if a.turn != nil {
		t.Fatal("a rehydrated owner's job result must not start a main turn")
	}
	if got := len(a.pendingSubAgentMailboxes); got != 0 {
		t.Fatalf("len(pendingSubAgentMailboxes) = %d, want the result kept out of main", got)
	}
	if got := mainInboxBackgroundResults(a); len(got) != 0 {
		t.Fatalf("main inbox background results = %d, want the result owned by the rehydrated task", len(got))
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
		t.Fatalf("durable rows = %#v, want the rehydrated owner's result", rows)
	}
	if row.TaskID != taskID || row.Attempt != attempt || row.BackgroundID != jobID ||
		row.AgentID != "" || row.OwnerAgentID != live.instanceID || row.OwnerTaskID != taskID {
		t.Fatalf("attributed row = %#v, want task %s attempt %d routed to %s", row, taskID, attempt, live.instanceID)
	}
	if row.RetainForOwner {
		t.Fatalf("attributed row = %#v, want no retention flag", row)
	}
	if !strings.Contains(row.Summary, "sample owner-reply result") {
		t.Fatalf("attributed summary = %q, want the job completion report", row.Summary)
	}
	if route, routed, _ := a.resolveOwnedMailboxRoute(*row); route != ownedMailboxRouteLiveOwner || routed == nil || routed.instanceID != live.instanceID {
		t.Fatalf("route = %v owner=%#v, want the live replacement runtime %s", route, routed, live.instanceID)
	}
	rec = a.taskRecordByTaskID(taskID)
	if rec == nil || rec.OwnerAgentID != parentAgentID || rec.OwnerTaskID != parentTaskID {
		t.Fatalf("record owner = %#v, want the parent relationship preserved", rec)
	}
	if rec.LatestInstanceID != live.instanceID || !durableTaskRecordIncludesInstance(rec, oldInstanceID) {
		t.Fatalf("record instances = latest %s history %v, want %s with old %s retained", rec.LatestInstanceID, rec.InstanceHistory, live.instanceID, oldInstanceID)
	}
	// The event loop may drain the context append before this assertion runs,
	// so the durable owner context is the authoritative delivery. Wait, bounded,
	// for the runtime to append the row exactly once.
	deliveryDeadline, cancelDelivery := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelDelivery()
	var delivered []message.Message
	for {
		delivered = delivered[:0]
		for _, msg := range live.ctxMgr.Snapshot() {
			if msg.MailboxAckID == row.MessageID && msg.Kind == message.KindBackgroundResult {
				delivered = append(delivered, msg)
			}
		}
		if len(delivered) > 0 {
			break
		}
		select {
		case <-deliveryDeadline.Done():
			t.Fatalf("owner context did not receive the job result: ctx_append=%d overflow=%d ctx_messages=%d",
				len(live.ctxAppendCh), len(live.ctxAppendOverflow), live.ctxMgr.MessageCount())
		case <-time.After(10 * time.Millisecond):
		}
	}
	if len(delivered) != 1 {
		t.Fatalf("owner context received %d copies of the job result, want exactly one", len(delivered))
	}
	if delivered[0].Role != message.RoleUser || !strings.Contains(delivered[0].Content, "sample owner-reply result") {
		t.Fatalf("delivered job result = %#v, want the completion report as a user context message", delivered[0])
	}
}

// A completion whose old instance is not part of the task's durable history
// must keep the generic main fallback even when a replacement runtime is live.
func TestHandleJobFinishedKeepsMainFallbackForUnrecordedInstance(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 2)
	const (
		taskID        = "task-owner-reply-unrecorded"
		parentAgentID = "worker-owner-reply-unrecorded-parent"
		parentTaskID  = "task-owner-reply-unrecorded-parent"
		oldInstanceID = "worker-owner-reply-unrecorded-old"
		jobID         = "job-owner-reply-unrecorded"
	)
	live := newControllableTestSubAgent(t, a, taskID)
	live.ownerAgentID = parentAgentID
	live.ownerTaskID = parentTaskID
	if !live.setState(SubAgentStateRunning, "working") {
		t.Fatal("setState(running) failed")
	}
	a.syncTaskRecordFromSub(live, "")
	rec := a.taskRecordByTaskID(taskID)
	if rec == nil || durableTaskRecordIncludesInstance(rec, oldInstanceID) {
		t.Fatalf("record instances = %#v, want the unrecorded old instance absent", rec)
	}
	payload := &tools.JobFinishedPayload{
		BackgroundID: jobID,
		AgentID:      oldInstanceID,
		TaskID:       taskID,
		TaskAttempt:  live.Attempt(),
		SessionDir:   a.sessionDir,
		Status:       "completed (exit code 0)",
		Message:      "sample unrecorded result",
	}

	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: oldInstanceID, Payload: payload})

	if a.turn == nil {
		t.Fatal("an unrecorded old instance must keep the main fallback")
	}
	if got := len(a.pendingSubAgentMailboxes); got != 1 {
		t.Fatalf("len(pendingSubAgentMailboxes) = %d, want the generic main delivery", got)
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
		t.Fatalf("durable rows = %#v, want the generic main fallback row", rows)
	}
	if row.TaskID != "" || row.Attempt != 0 || row.OwnerTaskID != "" || row.OwnerAgentID != "" {
		t.Fatalf("fallback row = %#v, want no rehydrated-owner attribution", row)
	}
	if live.hasPendingUserInput() {
		t.Fatal("the live replacement runtime received a result from an unrecorded instance")
	}
	rec = a.taskRecordByTaskID(taskID)
	if rec == nil || rec.OwnerAgentID != parentAgentID || rec.OwnerTaskID != parentTaskID {
		t.Fatalf("record owner = %#v, want the parent relationship unchanged", rec)
	}
}

type rehydratedOwnerJobResultFixture struct {
	agent   *MainAgent
	live    *SubAgent
	payload *tools.JobFinishedPayload
	attempt uint64
	jobID   string
}

// setupRehydratedOwnerJobResult recreates the post-owner-reply lifecycle: the
// same task attempt runs under a new instance while the job its previous
// instance detached is still active. The replacement runtime's first request
// is held so a test can install another wait and finish the old job without the
// event loop changing either state underneath it.
func setupRehydratedOwnerJobResult(t *testing.T, taskID, parentAgentID, parentTaskID string) *rehydratedOwnerJobResultFixture {
	t.Helper()
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 2)
	a.setTaskRecords(map[string]*DurableTaskRecord{
		parentTaskID: {
			TaskID:           parentTaskID,
			Attempt:          1,
			LatestInstanceID: parentAgentID,
			State:            string(SubAgentStateRunning),
		},
	})
	sub := newControllableTestSubAgent(t, a, taskID)
	sub.ownerAgentID = parentAgentID
	sub.ownerTaskID = parentTaskID
	if !sub.setState(SubAgentStateWaitingOwner, "need the owner decision") {
		t.Fatal("setState(waiting_owner) failed")
	}
	a.syncTaskRecordFromSub(sub, "")
	oldInstanceID := sub.instanceID
	attempt := sub.Attempt()
	jobID := startTaskJobForTest(t, sub, "sleep 60")
	if !a.parkSubAgent(oldInstanceID) {
		t.Fatal("parkSubAgent() = false, want the waiting_owner runtime parked")
	}
	record := a.taskRecordByTaskID(taskID)
	rehydrated, _, err := a.rehydrateTask(cloneDurableTaskRecord(record))
	if err != nil {
		t.Fatalf("rehydrateTask: %v", err)
	}
	provider := &blockingStreamProvider{
		calls:      []scriptedStreamCall{{resp: &message.Response{}, holdAfterStreams: true}},
		streamedCh: make(chan struct{}),
	}
	rehydrated.llmMu.Lock()
	oldClient := rehydrated.llmClient
	rehydrated.llmClient = testLLMClientWithProvider(provider)
	rehydrated.llmMu.Unlock()
	if oldClient != nil {
		oldClient.Close()
	}
	t.Cleanup(func() {
		rehydrated.cancel()
		waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rehydrated.waitDone(waitCtx)
	})
	ctx := tools.WithAgentID(context.Background(), parentAgentID)
	ctx = tools.WithTaskID(ctx, parentTaskID)
	if _, err := a.NotifySubAgent(ctx, taskID, "continue with the result", "correction"); err != nil {
		t.Fatalf("NotifySubAgent: %v", err)
	}
	select {
	case <-provider.streamedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("replacement runtime did not start its blocked request")
	}
	live := a.subAgentByTaskID(taskID)
	if live == nil || live.instanceID != rehydrated.instanceID || live.Attempt() != attempt || live.State() != SubAgentStateRunning {
		t.Fatalf("live replacement = %#v, want %s running attempt %d", live, rehydrated.instanceID, attempt)
	}
	return &rehydratedOwnerJobResultFixture{
		agent:   a,
		live:    live,
		attempt: attempt,
		jobID:   jobID,
		payload: &tools.JobFinishedPayload{
			BackgroundID: jobID,
			AgentID:      oldInstanceID,
			TaskID:       taskID,
			TaskAttempt:  attempt,
			SessionDir:   a.sessionDir,
			Status:       "completed (exit code 0)",
			Message:      "sample old-instance result",
		},
	}
}

func durableJobResultRow(t *testing.T, a *MainAgent, jobID string) *SubAgentMailboxMessage {
	t.Helper()
	rows, err := loadSubAgentMailboxMessages(a.sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	want := tools.JobResultMessageID(jobID)
	for i := range rows {
		if rows[i].MessageID == want {
			return &rows[i]
		}
	}
	t.Fatalf("durable rows = %#v, want %s", rows, want)
	return nil
}

func ownedMailboxQueueSnapshot(a *MainAgent, ownerAgentID string) (queued []SubAgentMailboxMessage, spooled []string) {
	a.subAgentMailboxIDsMu.Lock()
	defer a.subAgentMailboxIDsMu.Unlock()
	queued = append(queued, a.ownedSubAgentMailboxes[ownerAgentID]...)
	spooled = append(spooled, a.ownedMailboxSpool[ownerAgentID]...)
	return queued, spooled
}

func waitForBackgroundResultDelivery(t *testing.T, live *SubAgent, messageID string) []message.Message {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var delivered []message.Message
		for _, msg := range live.ctxMgr.Snapshot() {
			if msg.MailboxAckID == messageID && msg.Kind == message.KindBackgroundResult {
				delivered = append(delivered, msg)
			}
		}
		if len(delivered) > 0 {
			return delivered
		}
		if time.Now().After(deadline) {
			t.Fatalf("owner context did not receive job result %s: ctx_append=%d overflow=%d ctx_messages=%d",
				messageID, len(live.ctxAppendCh), len(live.ctxAppendOverflow), live.ctxMgr.MessageCount())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A task that rehydrated into waiting_descendant before the old instance's job
// completes must keep that result in its durable queue without waking. The
// joined child's completion releases the wait; only then is the result
// delivered, and only once.
func TestHandleJobFinishedDefersRehydratedOwnerResultDuringWaitingDescendant(t *testing.T) {
	const (
		taskID        = "task-owner-reply-descendant"
		parentAgentID = "worker-owner-reply-descendant-parent"
		parentTaskID  = "task-owner-reply-descendant-parent"
		childTaskID   = "task-owner-reply-descendant-child"
		childAgentID  = "worker-owner-reply-descendant-child"
	)
	fixture := setupRehydratedOwnerJobResult(t, taskID, parentAgentID, parentTaskID)
	a, live := fixture.agent, fixture.live
	a.subs.mu.Lock()
	a.subs.taskRecords[childTaskID] = &DurableTaskRecord{
		TaskID:           childTaskID,
		Attempt:          1,
		LatestInstanceID: childAgentID,
		InstanceHistory:  []string{childAgentID},
		OwnerAgentID:     live.instanceID,
		OwnerTaskID:      taskID,
		JoinToOwner:      true,
		State:            string(SubAgentStateRunning),
	}
	a.subs.mu.Unlock()
	if !live.setState(SubAgentStateWaitingDescendant, deferredCompleteResult(1)) {
		t.Fatal("setState(waiting_descendant) failed")
	}
	a.syncTaskRecordFromSub(live, "")
	rec := a.taskRecordByTaskID(taskID)
	if rec == nil || rec.State != string(SubAgentStateWaitingDescendant) || len(rec.PendingJobIDs) != 0 {
		t.Fatalf("record before old job result = %#v, want waiting_descendant with no pending jobs", rec)
	}
	ctxAppendBefore := len(live.ctxAppendCh) + len(live.ctxAppendOverflow)
	continuesBefore := len(live.continueCh)

	stopTestJobAndWaitInactive(t, a.SessionDir(), fixture.jobID)
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: fixture.payload.AgentID, Payload: fixture.payload})

	if a.turn != nil {
		t.Fatal("a waiting_descendant owner's job result must not start a main turn")
	}
	if got := len(mainInboxBackgroundResults(a)); got != 0 {
		t.Fatalf("main inbox background results = %d, want the result kept in the owned queue", got)
	}
	if got := len(a.pendingSubAgentMailboxes); got != 0 {
		t.Fatalf("len(pendingSubAgentMailboxes) = %d, want the result kept out of main", got)
	}
	row := durableJobResultRow(t, a, fixture.jobID)
	if row.TaskID != taskID || row.Attempt != fixture.attempt || row.BackgroundID != fixture.jobID ||
		row.OwnerAgentID != live.instanceID || row.OwnerTaskID != taskID || row.RetainForOwner {
		t.Fatalf("deferred row = %#v, want self-owned task %s attempt %d under %s", row, taskID, fixture.attempt, live.instanceID)
	}
	if route, _, _ := a.resolveOwnedMailboxRoute(*row); route != ownedMailboxRouteNone {
		t.Fatalf("resolveOwnedMailboxRoute() = %v, want the result held while waiting_descendant", route)
	}
	queued, spooled := ownedMailboxQueueSnapshot(a, live.instanceID)
	if len(queued) != 1 || queued[0].MessageID != row.MessageID || len(spooled) != 0 {
		t.Fatalf("owned queue for %s = %#v (spooled %v), want only the deferred result", live.instanceID, queued, spooled)
	}
	if got := live.State(); got != SubAgentStateWaitingDescendant {
		t.Fatalf("live state = %q, want waiting_descendant before the child completes", got)
	}
	rec = a.taskRecordByTaskID(taskID)
	if rec == nil || rec.State != string(SubAgentStateWaitingDescendant) || len(rec.PendingJobIDs) != 0 {
		t.Fatalf("record after old job result = %#v, want waiting_descendant unchanged", rec)
	}
	if got := a.subAgentByTaskID(taskID); got != live {
		t.Fatalf("live runtime = %#v, want the same replacement instance %s (no wake)", got, live.instanceID)
	}
	if got := len(live.ctxAppendCh) + len(live.ctxAppendOverflow); got > ctxAppendBefore {
		t.Fatalf("context append queue grew from %d to %d, want no delivery while waiting_descendant", ctxAppendBefore, got)
	}
	if got := len(live.continueCh); got > continuesBefore {
		t.Fatalf("continue queue grew from %d to %d, want no Continue while waiting_descendant", continuesBefore, got)
	}
	for _, msg := range live.ctxMgr.Snapshot() {
		if msg.MailboxAckID == row.MessageID {
			t.Fatalf("job result was delivered while waiting_descendant: %#v", msg)
		}
	}

	// Release the real wait: the joined child settles, and its completion
	// reactivates the owner. The event dispatch then retries the held row.
	a.subs.mu.Lock()
	child := a.subs.taskRecords[childTaskID]
	child.State = string(SubAgentStateCompleted)
	child.LastSummary = "child task finished"
	child.LatestSettlement = &TaskSettlement{
		TaskID:  childTaskID,
		Attempt: 1,
		Outcome: string(SubAgentStateCompleted),
		Summary: "child task finished",
	}
	child.SettlementDurable = true
	a.subs.settlements[taskAttemptKey{TaskID: childTaskID, Attempt: 1}] = cloneTaskSettlement(child.LatestSettlement)
	a.subs.mu.Unlock()
	a.enqueueSubAgentMailbox(SubAgentMailboxMessage{
		MessageID:    "mailbox-owner-reply-descendant-child-completed",
		AgentID:      childAgentID,
		TaskID:       childTaskID,
		Attempt:      1,
		OwnerAgentID: live.instanceID,
		OwnerTaskID:  taskID,
		Kind:         SubAgentMailboxKindCompleted,
		Priority:     SubAgentMailboxPriorityUrgent,
		MessageType:  AgentMessageTypeNotice,
		Summary:      "child task finished",
		Payload:      "child task finished",
	})
	if got := live.State(); got != SubAgentStateRunning {
		t.Fatalf("live state after child completion = %q, want running", got)
	}
	if !a.drainOwnedSubAgentMailboxes(live.instanceID) {
		t.Fatal("drainOwnedSubAgentMailboxes() = false, want the held result delivered after the wait released")
	}
	delivered := waitForBackgroundResultDelivery(t, live, row.MessageID)
	if len(delivered) != 1 {
		t.Fatalf("owner context received %d copies of the old job result, want exactly one", len(delivered))
	}
	if delivered[0].Role != message.RoleUser || !strings.Contains(delivered[0].Content, "sample old-instance result") {
		t.Fatalf("delivered job result = %#v, want the completion report as a user context message", delivered[0])
	}
}

// takeContextAppendMessages collects the context-append queue of a runtime
// whose event loop is not running in the test, so delivery can be asserted
// without a bounded wait on a consumer that does not exist.
func takeContextAppendMessages(live *SubAgent) []message.Message {
	var out []message.Message
	for {
		select {
		case msg := <-live.ctxAppendCh:
			out = append(out, msg)
		default:
			return append(out, live.ctxAppendOverflow...)
		}
	}
}

// A live runtime's own detached job must not wake it while it is waiting on a
// joined descendant: live-owner delivery would append the result to its
// context and call ContinueFromContext, bypassing the wait. The row stays
// self-owned and durable in the owned queue until the child completion
// releases the wait, and is then delivered exactly once.
func TestHandleJobFinishedDefersLiveOwnerResultDuringWaitingDescendant(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 2)
	const (
		taskID       = "task-live-descendant"
		childTaskID  = "task-live-descendant-child"
		childAgentID = "worker-live-descendant-child"
	)
	live := newControllableTestSubAgent(t, a, taskID)
	if !live.setState(SubAgentStateRunning, "working") {
		t.Fatal("setState(running) failed")
	}
	jobID := startTaskJobForTest(t, live, "sleep 60")
	a.subs.mu.Lock()
	a.subs.taskRecords[childTaskID] = &DurableTaskRecord{
		TaskID:           childTaskID,
		Attempt:          1,
		LatestInstanceID: childAgentID,
		InstanceHistory:  []string{childAgentID},
		OwnerAgentID:     live.instanceID,
		OwnerTaskID:      taskID,
		JoinToOwner:      true,
		State:            string(SubAgentStateRunning),
	}
	a.subs.mu.Unlock()
	if !live.setState(SubAgentStateWaitingDescendant, deferredCompleteResult(1)) {
		t.Fatal("setState(waiting_descendant) failed")
	}
	a.syncTaskRecordFromSub(live, "")
	if rec := a.taskRecordByTaskID(taskID); rec == nil || rec.State != string(SubAgentStateWaitingDescendant) {
		t.Fatalf("record before job result = %#v, want waiting_descendant", rec)
	}
	payload := &tools.JobFinishedPayload{
		BackgroundID: jobID,
		AgentID:      live.instanceID,
		TaskID:       taskID,
		TaskAttempt:  live.Attempt(),
		SessionDir:   a.sessionDir,
		Status:       "completed (exit code 0)",
		Message:      "sample live owner result",
	}
	if got := a.waitingJobRecordFor(payload, jobID); got != nil {
		t.Fatalf("waitingJobRecordFor() = %#v, want a waiting_descendant runtime outside the exact job wait", got)
	}
	ctxAppendBefore := len(live.ctxAppendCh) + len(live.ctxAppendOverflow)
	continuesBefore := len(live.continueCh)

	stopTestJobAndWaitInactive(t, a.SessionDir(), jobID)
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: live.instanceID, Payload: payload})

	if a.turn != nil {
		t.Fatal("a waiting_descendant owner's job result must not start a main turn")
	}
	if got := len(mainInboxBackgroundResults(a)); got != 0 {
		t.Fatalf("main inbox background results = %d, want the result kept in the owned queue", got)
	}
	if got := len(a.pendingSubAgentMailboxes); got != 0 {
		t.Fatalf("len(pendingSubAgentMailboxes) = %d, want the result kept out of main", got)
	}
	row := durableJobResultRow(t, a, jobID)
	if row.MessageID != tools.JobResultMessageID(jobID) || row.TaskID != taskID || row.Attempt != live.Attempt() ||
		row.BackgroundID != jobID || row.OwnerAgentID != live.instanceID || row.OwnerTaskID != taskID || row.RetainForOwner {
		t.Fatalf("deferred row = %#v, want self-owned task %s attempt %d under %s", row, taskID, live.Attempt(), live.instanceID)
	}
	if route, _, _ := a.resolveOwnedMailboxRoute(*row); route != ownedMailboxRouteNone {
		t.Fatalf("resolveOwnedMailboxRoute() = %v, want the result held while waiting_descendant", route)
	}
	queued, spooled := ownedMailboxQueueSnapshot(a, live.instanceID)
	if len(queued) != 1 || queued[0].MessageID != row.MessageID || len(spooled) != 0 {
		t.Fatalf("owned queue for %s = %#v (spooled %v), want only the deferred result", live.instanceID, queued, spooled)
	}
	if got := live.State(); got != SubAgentStateWaitingDescendant {
		t.Fatalf("live state = %q, want waiting_descendant before the child completes", got)
	}
	if rec := a.taskRecordByTaskID(taskID); rec == nil || rec.State != string(SubAgentStateWaitingDescendant) || len(rec.PendingJobIDs) != 0 {
		t.Fatalf("record after job result = %#v, want waiting_descendant unchanged", rec)
	}
	if got := a.subAgentByTaskID(taskID); got != live {
		t.Fatalf("live runtime = %#v, want the same runtime %s (no wake)", got, live.instanceID)
	}
	if got := len(live.ctxAppendCh) + len(live.ctxAppendOverflow); got > ctxAppendBefore {
		t.Fatalf("context append queue grew from %d to %d, want no delivery while waiting_descendant", ctxAppendBefore, got)
	}
	if got := len(live.continueCh); got > continuesBefore {
		t.Fatalf("continue queue grew from %d to %d, want no Continue while waiting_descendant", continuesBefore, got)
	}
	for _, msg := range live.ctxMgr.Snapshot() {
		if msg.MailboxAckID == row.MessageID {
			t.Fatalf("job result was delivered while waiting_descendant: %#v", msg)
		}
	}

	// Release the real wait: the joined child settles, and its completion
	// reactivates the owner. The owned-queue drain then retries the held row.
	a.subs.mu.Lock()
	child := a.subs.taskRecords[childTaskID]
	child.State = string(SubAgentStateCompleted)
	child.LastSummary = "child task finished"
	child.LatestSettlement = &TaskSettlement{
		TaskID:  childTaskID,
		Attempt: 1,
		Outcome: string(SubAgentStateCompleted),
		Summary: "child task finished",
	}
	child.SettlementDurable = true
	a.subs.settlements[taskAttemptKey{TaskID: childTaskID, Attempt: 1}] = cloneTaskSettlement(child.LatestSettlement)
	a.subs.mu.Unlock()
	if rec := a.taskRecordByTaskID(childTaskID); rec == nil || rec.State != string(SubAgentStateCompleted) || !rec.SettlementDurable {
		t.Fatalf("child record after settlement = %#v, want durable completed settlement", rec)
	}
	a.enqueueSubAgentMailbox(SubAgentMailboxMessage{
		MessageID:    "mailbox-live-descendant-child-completed",
		AgentID:      childAgentID,
		TaskID:       childTaskID,
		Attempt:      1,
		OwnerAgentID: live.instanceID,
		OwnerTaskID:  taskID,
		Kind:         SubAgentMailboxKindCompleted,
		Priority:     SubAgentMailboxPriorityUrgent,
		MessageType:  AgentMessageTypeNotice,
		Summary:      "child task finished",
		Payload:      "child task finished",
	})
	if got := len(live.inputCh); got != 0 {
		t.Fatalf("child completion became owner-visible with %d queued inputs before the older job result was delivered", got)
	}
	if got := live.State(); got != SubAgentStateRunning {
		t.Fatalf("live state after child completion = %q, want running", got)
	}
	if !a.drainOwnedSubAgentMailboxes(live.instanceID) {
		t.Fatal("drainOwnedSubAgentMailboxes() = false, want the held result delivered after the wait released")
	}
	delivered := takeContextAppendMessages(live)
	if len(delivered) != 1 || delivered[0].MailboxAckID != row.MessageID || delivered[0].Kind != message.KindBackgroundResult {
		t.Fatalf("delivered context messages = %#v, want the held result exactly once", delivered)
	}
	if !strings.Contains(delivered[0].Content, "sample live owner result") {
		t.Fatalf("delivered job result = %#v, want the completion report as a user context message", delivered[0])
	}
	select {
	case completion := <-live.inputCh:
		if completion.MailboxAckID != "mailbox-live-descendant-child-completed" {
			t.Fatalf("owner-visible completion = %#v, want the later child notification after the job result", completion)
		}
	default:
		t.Fatal("child completion was not delivered after the older job result")
	}
	if a.drainOwnedSubAgentMailboxes(live.instanceID) {
		t.Fatal("second drain delivered duplicate mailbox messages")
	}
	if duplicate := takeContextAppendMessages(live); len(duplicate) != 0 {
		t.Fatalf("context append messages after second drain = %#v, want exactly-once delivery", duplicate)
	}
}

func TestOwnedMailboxArrivalQueuesBehindInFlightDrain(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	const taskID = "task-mailbox-drain-barrier"
	live := newControllableTestSubAgent(t, a, taskID)
	if !live.setState(SubAgentStateRunning, "working") {
		t.Fatal("setState(running) failed")
	}
	a.enqueueOwnedSubAgentMailbox(SubAgentMailboxMessage{
		MessageID:    "mailbox-drain-older",
		TaskID:       taskID,
		Attempt:      live.Attempt(),
		OwnerAgentID: live.instanceID,
		OwnerTaskID:  taskID,
		Kind:         SubAgentMailboxKindBackgroundResult,
		Summary:      "older result",
	})

	live.lifecycleMu.Lock()
	unlocked := false
	unlockOwner := func() {
		if !unlocked {
			live.lifecycleMu.Unlock()
			unlocked = true
		}
	}
	defer unlockOwner()
	drainDone := make(chan bool, 1)
	go func() {
		drainDone <- a.drainOwnedSubAgentMailboxes(live.instanceID)
	}()
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		a.subAgentMailboxIDsMu.Lock()
		claimed := len(a.ownedSubAgentMailboxes[live.instanceID]) == 0
		a.subAgentMailboxIDsMu.Unlock()
		if claimed {
			break
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			unlockOwner()
			select {
			case <-drainDone:
			case <-time.After(time.Second):
			}
			t.Fatal("drain did not claim the older mailbox before timeout")
		}
	}

	later := SubAgentMailboxMessage{
		MessageID:    "mailbox-drain-later",
		TaskID:       taskID,
		Attempt:      live.Attempt(),
		OwnerAgentID: live.instanceID,
		OwnerTaskID:  taskID,
		Kind:         SubAgentMailboxKindProgress,
		Summary:      "later notification",
	}
	deliveryDone := make(chan struct{})
	go func() {
		a.enqueueSubAgentMailbox(later)
		close(deliveryDone)
	}()
	select {
	case <-deliveryDone:
	case <-time.After(time.Second):
		unlockOwner()
		select {
		case <-drainDone:
		case <-time.After(time.Second):
		}
		select {
		case <-deliveryDone:
		case <-time.After(time.Second):
		}
		t.Fatal("later mailbox delivery tried to route directly instead of queueing behind the in-flight drain")
	}
	_, inFlightSpool := ownedMailboxQueueSnapshot(a, live.instanceID)
	if !slices.Contains(inFlightSpool, later.MessageID) {
		unlockOwner()
		select {
		case <-drainDone:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for the drain after releasing the owner lock")
		}
		t.Fatalf("in-flight spool = %v, want later mailbox %s queued behind the drain marker", inFlightSpool, later.MessageID)
	}

	unlockOwner()
	select {
	case progressed := <-drainDone:
		if !progressed {
			t.Fatal("drainOwnedSubAgentMailboxes() = false, want the older result delivered")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for drainOwnedSubAgentMailboxes()")
	}
	queued, spooled := ownedMailboxQueueSnapshot(a, live.instanceID)
	if len(queued) != 0 || len(spooled) != 1 || spooled[0] != later.MessageID {
		t.Fatalf("owned queue after drain = %#v (spooled %v), want only the later mailbox retained", queued, spooled)
	}
}

func TestOwnedMailboxDrainMarkerMovesWithOwnerIdentity(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	const taskID = "task-mailbox-drain-migration"
	oldOwner := newControllableTestSubAgent(t, a, taskID)
	if !oldOwner.setState(SubAgentStateRunning, "working") {
		t.Fatal("setState(running) failed for old owner")
	}
	const oldOwnerID = "worker-mailbox-drain-old"
	a.subs.mu.Lock()
	delete(a.subs.subAgents, oldOwner.instanceID)
	oldOwner.instanceID = oldOwnerID
	a.subs.subAgents[oldOwnerID] = oldOwner
	a.subs.mu.Unlock()
	a.syncTaskRecordFromSub(oldOwner, "")

	newOwner := newControllableTestSubAgent(t, a, taskID)
	if !newOwner.setState(SubAgentStateRunning, "resumed") {
		t.Fatal("setState(running) failed for replacement owner")
	}
	const newOwnerID = "worker-mailbox-drain-new"
	a.subs.mu.Lock()
	delete(a.subs.subAgents, newOwner.instanceID)
	newOwner.instanceID = newOwnerID
	a.subs.subAgents[newOwnerID] = newOwner
	a.subs.mu.Unlock()
	a.syncTaskRecordFromSub(newOwner, "")

	older := SubAgentMailboxMessage{
		MessageID:    "mailbox-migration-older",
		TaskID:       taskID,
		Attempt:      oldOwner.Attempt(),
		OwnerAgentID: oldOwnerID,
		OwnerTaskID:  taskID,
		Kind:         SubAgentMailboxKindProgress,
		Summary:      "older notification",
	}
	a.subAgentMailboxIDsMu.Lock()
	a.enqueueOwnedSubAgentMailboxLocked(oldOwnerID, older)
	a.subAgentMailboxIDsMu.Unlock()
	oldOwner.lifecycleMu.Lock()
	unlocked := false
	unlockOldOwner := func() {
		if !unlocked {
			oldOwner.lifecycleMu.Unlock()
			unlocked = true
		}
	}
	defer unlockOldOwner()
	drainDone := make(chan bool, 1)
	go func() {
		drainDone <- a.drainOwnedSubAgentMailboxes(oldOwnerID)
	}()
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		_, spooled := ownedMailboxQueueSnapshot(a, oldOwnerID)
		markerFound := false
		for _, messageID := range spooled {
			if ownedMailboxDrainMarker(messageID) {
				markerFound = true
				break
			}
		}
		if markerFound {
			break
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			unlockOldOwner()
			select {
			case <-drainDone:
			case <-time.After(time.Second):
			}
			t.Fatal("drain did not claim the old owner's queue before timeout")
		}
	}

	a.subAgentMailboxIDsMu.Lock()
	a.subs.mu.Lock()
	a.migrateSubAgentOwnerIdentityLocked(oldOwnerID, newOwnerID)
	a.subs.mu.Unlock()
	a.subAgentMailboxIDsMu.Unlock()
	later := SubAgentMailboxMessage{
		MessageID:    "mailbox-migration-later",
		TaskID:       taskID,
		Attempt:      newOwner.Attempt(),
		OwnerAgentID: newOwnerID,
		OwnerTaskID:  taskID,
		Kind:         SubAgentMailboxKindProgress,
		Summary:      "later notification",
	}
	a.enqueueSubAgentMailbox(later)
	_, migratedSpool := ownedMailboxQueueSnapshot(a, newOwnerID)
	if !slices.Contains(migratedSpool, later.MessageID) {
		unlockOldOwner()
		select {
		case <-drainDone:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for old owner drain after unlocking")
		}
		t.Fatalf("migrated spool = %v, want the later message queued behind the in-flight drain", migratedSpool)
	}

	unlockOldOwner()
	select {
	case progressed := <-drainDone:
		if !progressed {
			t.Fatal("old owner drain = false, want its older message delivered")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for old owner drain")
	}
	oldDelivered := takeContextAppendMessages(oldOwner)
	if len(oldDelivered) != 1 || oldDelivered[0].MailboxAckID != older.MessageID {
		t.Fatalf("old owner context messages = %#v, want the in-flight older notification", oldDelivered)
	}
	_, migratedSpool = ownedMailboxQueueSnapshot(a, newOwnerID)
	if len(migratedSpool) != 1 || migratedSpool[0] != later.MessageID {
		t.Fatalf("migrated spool after old drain = %v, want only the later message without a stale drain marker", migratedSpool)
	}
	if !a.drainOwnedSubAgentMailboxes(newOwnerID) {
		t.Fatal("new owner drain = false, want the migrated queue to be drainable")
	}
	newDelivered := takeContextAppendMessages(newOwner)
	if len(newDelivered) != 1 || newDelivered[0].MailboxAckID != later.MessageID {
		t.Fatalf("new owner context messages = %#v, want the later notification delivered once", newDelivered)
	}
}

// A task that rehydrated into waiting_job on a different pending job must not
// let the old instance's completion satisfy or wake that wait. Only the exact
// pending job result converges the wait and releases the held row.
func TestHandleJobFinishedDefersRehydratedOwnerResultDuringWaitingJob(t *testing.T) {
	const (
		taskID        = "task-owner-reply-waiting-job"
		parentAgentID = "worker-owner-reply-waiting-job-parent"
		parentTaskID  = "task-owner-reply-waiting-job-parent"
	)
	fixture := setupRehydratedOwnerJobResult(t, taskID, parentAgentID, parentTaskID)
	a, live := fixture.agent, fixture.live
	pendingJobID := startTaskJobForTest(t, live, "sleep 60")
	live.setPendingJobIDs([]string{pendingJobID})
	if !live.setState(SubAgentStateWaitingJob, waitingJobReason) {
		t.Fatal("setState(waiting_job) failed")
	}
	a.syncTaskRecordFromSub(live, "")
	rec := a.taskRecordByTaskID(taskID)
	if rec == nil || rec.State != string(SubAgentStateWaitingJob) || !slices.Equal(rec.PendingJobIDs, []string{pendingJobID}) {
		t.Fatalf("record before old job result = %#v, want waiting_job on %s", rec, pendingJobID)
	}
	if got := a.waitingJobRecordFor(fixture.payload, fixture.jobID); got != nil {
		t.Fatalf("waitingJobRecordFor(old job) = %#v, want the old job to stay outside the exact wait", got)
	}
	ctxAppendBefore := len(live.ctxAppendCh) + len(live.ctxAppendOverflow)
	continuesBefore := len(live.continueCh)

	stopTestJobAndWaitInactive(t, a.SessionDir(), fixture.jobID)
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: fixture.payload.AgentID, Payload: fixture.payload})

	if a.turn != nil {
		t.Fatal("a waiting_job owner's job result must not start a main turn")
	}
	if got := len(mainInboxBackgroundResults(a)); got != 0 {
		t.Fatalf("main inbox background results = %d, want the result kept in the owned queue", got)
	}
	if got := len(a.pendingSubAgentMailboxes); got != 0 {
		t.Fatalf("len(pendingSubAgentMailboxes) = %d, want the result kept out of main", got)
	}
	row := durableJobResultRow(t, a, fixture.jobID)
	if row.TaskID != taskID || row.Attempt != fixture.attempt || row.BackgroundID != fixture.jobID ||
		row.OwnerAgentID != live.instanceID || row.OwnerTaskID != taskID || row.RetainForOwner {
		t.Fatalf("deferred row = %#v, want self-owned task %s attempt %d under %s", row, taskID, fixture.attempt, live.instanceID)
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
	rec = a.taskRecordByTaskID(taskID)
	if rec == nil || rec.State != string(SubAgentStateWaitingJob) || !slices.Equal(rec.PendingJobIDs, []string{pendingJobID}) {
		t.Fatalf("record after old job result = %#v, want waiting_job on %s unchanged", rec, pendingJobID)
	}
	if got := a.subAgentByTaskID(taskID); got != live {
		t.Fatalf("live runtime = %#v, want the same replacement instance %s (no wake)", got, live.instanceID)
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

	// Release the real wait with the exact pending job result. The durable
	// handshake clears that ID, wakes the task, and drains the held old result.
	stopTestJobAndWaitInactive(t, a.SessionDir(), pendingJobID)
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: live.instanceID, Payload: &tools.JobFinishedPayload{
		BackgroundID: pendingJobID,
		AgentID:      live.instanceID,
		TaskID:       taskID,
		TaskAttempt:  fixture.attempt,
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
	delivered := waitForBackgroundResultDelivery(t, live, row.MessageID)
	if len(delivered) != 1 {
		t.Fatalf("owner context received %d copies of the old job result, want exactly one", len(delivered))
	}
	if delivered[0].Role != message.RoleUser || !strings.Contains(delivered[0].Content, "sample old-instance result") {
		t.Fatalf("delivered job result = %#v, want the completion report as a user context message", delivered[0])
	}
}

// A live runtime revived in place to a new attempt must not become the owner of
// a completion the job producer stamped with the previous attempt. That result
// has no live-owner route for the current runtime: it falls back to the generic
// main inbox without borrowing the current task/attempt identity, so it cannot
// ContinueFromContext past the runtime's current wait.
func TestHandleJobFinishedFallsBackToMainForStaleLiveOwnerAttempt(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 2)
	if err := os.MkdirAll(filepath.Join(a.sessionDir, "subagents"), 0o755); err != nil {
		t.Fatalf("MkdirAll(subagents): %v", err)
	}
	const taskID = "task-stale-live-attempt"
	live := newControllableTestSubAgent(t, a, taskID)
	if !live.setState(SubAgentStateRunning, "working") {
		t.Fatal("setState(running) failed")
	}
	staleJobID := startTaskJobForTest(t, live, "sleep 60")
	staleAttempt := live.Attempt()
	if staleAttempt == 0 {
		t.Fatal("live runtime attempt = 0, want a stamped attempt")
	}
	// Settle attempt N, then revive the same live runtime in place through the
	// real targeted-notify delivery path.
	if _, _, err := a.commitTerminalTask(live, SubAgentStateCompleted, "first pass done", "task completed", nil); err != nil {
		t.Fatalf("commitTerminalTask: %v", err)
	}
	if _, err := a.sendMessageToSubAgentWithTrigger("", "", taskID, "redo the edge cases", "follow_up", taskResumeByTargetedNotify); err != nil {
		t.Fatalf("sendMessageToSubAgentWithTrigger: %v", err)
	}
	if got := live.Attempt(); got != staleAttempt+1 {
		t.Fatalf("live attempt after revival = %d, want %d", got, staleAttempt+1)
	}
	if got := live.State(); got != SubAgentStateRunning {
		t.Fatalf("live state after revival = %q, want running", got)
	}
	// The revived attempt has its own pending job and waits on it.
	pendingJobID := startTaskJobForTest(t, live, "sleep 60")
	if pendingJobID == staleJobID {
		t.Fatalf("pending job id = %s, want a distinct job", pendingJobID)
	}
	live.setPendingJobIDs([]string{pendingJobID})
	if !live.setState(SubAgentStateWaitingJob, waitingJobReason) {
		t.Fatal("setState(waiting_job) failed")
	}
	a.syncTaskRecordFromSub(live, "")
	rec := a.taskRecordByTaskID(taskID)
	if rec == nil || rec.Attempt != staleAttempt+1 || rec.State != string(SubAgentStateWaitingJob) ||
		!slices.Equal(rec.PendingJobIDs, []string{pendingJobID}) {
		t.Fatalf("record before stale job result = %#v, want waiting_job attempt %d on %s", rec, staleAttempt+1, pendingJobID)
	}
	payload := &tools.JobFinishedPayload{
		BackgroundID: staleJobID,
		AgentID:      live.instanceID,
		TaskID:       taskID,
		TaskAttempt:  staleAttempt,
		SessionDir:   a.sessionDir,
		Status:       "completed (exit code 0)",
		Message:      "sample stale attempt result",
	}
	if got := a.waitingJobRecordFor(payload, staleJobID); got != nil {
		t.Fatalf("waitingJobRecordFor(stale job) = %#v, want the old attempt to stay outside the exact wait", got)
	}
	ctxAppendBefore := len(live.ctxAppendCh) + len(live.ctxAppendOverflow)
	continuesBefore := len(live.continueCh)
	// Keep delivery paused so the main fallback row stays observable instead of
	// starting main's turn.
	a.mailboxDeliveryPaused.Store(true)
	stopTestJobAndWaitInactive(t, a.SessionDir(), staleJobID)
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: live.instanceID, Payload: payload})

	if a.turn != nil {
		t.Fatal("a stale attempt completion must not start a main turn")
	}
	rows := mainInboxBackgroundResults(a)
	if len(rows) != 1 {
		t.Fatalf("main inbox background results = %#v, want exactly the stale result", rows)
	}
	row := rows[0]
	if row.MessageID != tools.JobResultMessageID(staleJobID) || row.OwnerAgentID != "" || row.OwnerTaskID != "" ||
		row.TaskID != "" || row.Attempt != 0 || row.BackgroundID != "" || row.RetainForOwner {
		t.Fatalf("stale attempt row = %#v, want the generic main fallback with blank identity", row)
	}
	durable := durableJobResultRow(t, a, staleJobID)
	if durable.MessageID != row.MessageID || durable.OwnerAgentID != "" || durable.OwnerTaskID != "" ||
		durable.TaskID != "" || durable.Attempt != 0 || durable.BackgroundID != "" {
		t.Fatalf("durable stale row = %#v, want blank owner/task/attempt/background", durable)
	}
	queued, spooled := ownedMailboxQueueSnapshot(a, live.instanceID)
	if len(queued) != 0 || len(spooled) != 0 {
		t.Fatalf("owned queue for %s = %#v (spooled %v), want the stale result kept out of the live owner", live.instanceID, queued, spooled)
	}
	if got := live.State(); got != SubAgentStateWaitingJob {
		t.Fatalf("live state = %q, want waiting_job unchanged", got)
	}
	rec = a.taskRecordByTaskID(taskID)
	if rec == nil || rec.Attempt != staleAttempt+1 || rec.State != string(SubAgentStateWaitingJob) ||
		!slices.Equal(rec.PendingJobIDs, []string{pendingJobID}) {
		t.Fatalf("record after stale job result = %#v, want the current attempt and pending job unchanged", rec)
	}
	if got := a.subAgentByTaskID(taskID); got != live {
		t.Fatalf("live runtime = %#v, want the same revived instance %s (no wake)", got, live.instanceID)
	}
	if got := len(live.ctxAppendCh) + len(live.ctxAppendOverflow); got > ctxAppendBefore {
		t.Fatalf("context append queue grew from %d to %d, want no delivery for the stale attempt", ctxAppendBefore, got)
	}
	if got := len(live.continueCh); got > continuesBefore {
		t.Fatalf("continue queue grew from %d to %d, want no Continue for the stale attempt", continuesBefore, got)
	}
	for _, msg := range live.ctxMgr.Snapshot() {
		if msg.MailboxAckID == row.MessageID {
			t.Fatalf("stale job result was delivered to the live runtime: %#v", msg)
		}
	}

	// Positive control: a completion stamped with the current attempt is still
	// self-owned by the same live runtime and held out of its context while the
	// wait is active.
	currentJobID := startTaskJobForTest(t, live, "sleep 60")
	stopTestJobAndWaitInactive(t, a.SessionDir(), currentJobID)
	a.handleJobFinished(Event{Type: EventJobFinished, SourceID: live.instanceID, Payload: &tools.JobFinishedPayload{
		BackgroundID: currentJobID,
		AgentID:      live.instanceID,
		TaskID:       taskID,
		TaskAttempt:  live.Attempt(),
		SessionDir:   a.sessionDir,
		Status:       "completed (exit code 0)",
		Message:      "sample current attempt result",
	}})
	current := durableJobResultRow(t, a, currentJobID)
	if current.OwnerAgentID != live.instanceID || current.OwnerTaskID != taskID ||
		current.TaskID != taskID || current.Attempt != live.Attempt() || current.BackgroundID != currentJobID {
		t.Fatalf("current attempt row = %#v, want self-owned by %s at attempt %d", current, live.instanceID, live.Attempt())
	}
	if route, _, _ := a.resolveOwnedMailboxRoute(*current); route != ownedMailboxRouteNone {
		t.Fatalf("resolveOwnedMailboxRoute(current attempt) = %v, want the result held while waiting_job", route)
	}
	if got := len(mainInboxBackgroundResults(a)); got != 1 {
		t.Fatalf("main inbox background results = %d, want only the stale fallback row", got)
	}
	if got := len(live.ctxAppendCh) + len(live.ctxAppendOverflow); got > ctxAppendBefore {
		t.Fatalf("context append queue grew from %d to %d, want the current attempt result held too", ctxAppendBefore, got)
	}
}
