package agent

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/keakon/chord/internal/agent/requesttrim"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

// coordinationStallReminderTitle titles the durable reminder main receives
// when nothing else can make progress while workers it owns still wait for its
// answer. It is also the status card title, live and restored.
const coordinationStallReminderTitle = "COORDINATION"

// coordinationStallKeyLinePrefix starts the reminder line naming the pending
// correlation ids it covers. That line is the reminder's dedup key, read back
// from the persisted message, so a restored session keeps the same
// one-reminder-per-set decision as the live one.
const coordinationStallKeyLinePrefix = "Pending correlation_ids: "

const coordinationStallRequestSnippetChars = 240

// stalledOwnerRequest is an unanswered request from a waiting_owner worker
// that main owns.
type stalledOwnerRequest struct {
	taskID        string
	correlationID string
	message       string
	createdAt     time.Time
}

// remindMainOfStalledRequests starts a main turn with a durable reminder when
// every agent is idle and workers main owns still wait on requests main has
// not answered. Nothing else would wake main: the requests were already
// delivered, so without the reminder the session sits idle until the
// waiting_owner expiry cancels those workers.
//
// It stays quiet while anything else can move the session (a main turn,
// running worker, background job, or question waiting for the user) and
// during the deliberate holds: a restore waiting for the user to continue, a
// handoff decision, and delivery paused by a user cancel. One reminder covers
// one set of pending correlation ids; the same set is not reminded again, a
// changed set is. That is idempotence over state, not a count or rate budget.
func (a *MainAgent) remindMainOfStalledRequests() bool {
	if a.currentTurn() != nil || a.hasActiveSubAgentWork() {
		return false
	}
	if a.mailboxDeliveryPaused.Load() || a.delivery.restoredHeld || a.handoffDeliveryHeld() || a.pendingHandoff != nil {
		return false
	}
	if a.questionWaiting.Load() || a.hasPendingQuestion() {
		return false
	}
	if tools.PendingWakeJobs(a.SessionDir()) > 0 {
		return false
	}
	requests := a.stalledMainOwnedRequests()
	if len(requests) == 0 {
		return false
	}
	key := coordinationStallReminderKey(requests)
	if key == a.lastCoordinationStallReminderKey() {
		return false
	}
	text := coordinationStallReminderText(requests, key, time.Now())
	a.appendLoopNoticeMessage(coordinationStallReminderTitle, text)
	a.emitToTUI(LoopNoticeEvent{Title: coordinationStallReminderTitle, Text: text, DedupKey: "coordination-stall:" + key})
	a.newTurn("")
	turn := a.currentTurn()
	if turn == nil {
		return true
	}
	a.flushParkedPendingUserMessages()
	a.beginMainLLMAfterPreparation(turn.Ctx, turn.ID, "main")
	return true
}

// hasPendingQuestion reports whether any question in the current scope still
// waits for the user. It reads event-loop-owned question state.
func (a *MainAgent) hasPendingQuestion() bool {
	r := &a.questions
	for _, q := range r.records {
		if q.pending() && q.ScopeID == r.scope {
			return true
		}
	}
	return false
}

// stalledMainOwnedRequests lists the pending requests main owns whose source
// task attempt is still waiting_owner, oldest first.
func (a *MainAgent) stalledMainOwnedRequests() []stalledOwnerRequest {
	a.subs.mu.RLock()
	defer a.subs.mu.RUnlock()
	var out []stalledOwnerRequest
	for _, request := range a.subs.agentRequests {
		if request == nil || request.State != agentRequestStatePending || strings.TrimSpace(request.TargetTaskID) != "" {
			continue
		}
		rec := a.subs.taskRecords[request.SourceTaskID]
		if rec == nil || rec.Attempt != request.SourceAttempt || strings.TrimSpace(rec.OwnerTaskID) != "" ||
			SubAgentState(strings.TrimSpace(rec.State)) != SubAgentStateWaitingOwner {
			continue
		}
		out = append(out, stalledOwnerRequest{
			taskID:        request.SourceTaskID,
			correlationID: request.CorrelationID,
			message:       request.Message,
			createdAt:     request.CreatedAt,
		})
	}
	slices.SortFunc(out, func(x, y stalledOwnerRequest) int {
		if c := x.createdAt.Compare(y.createdAt); c != 0 {
			return c
		}
		return strings.Compare(x.correlationID, y.correlationID)
	})
	return out
}

// coordinationStallReminderKey is the sorted correlation id set the reminder
// covers.
func coordinationStallReminderKey(requests []stalledOwnerRequest) string {
	ids := make([]string, 0, len(requests))
	for _, request := range requests {
		ids = append(ids, request.correlationID)
	}
	slices.Sort(ids)
	return strings.Join(ids, ", ")
}

// lastCoordinationStallReminderKey returns the key of the newest reminder in
// main's history, or "" when there is none.
func (a *MainAgent) lastCoordinationStallReminderKey() string {
	key := ""
	a.ctxMgr.ScanBackward(func(msg *message.Message) bool {
		if msg.Kind != message.KindLoopNotice || !strings.HasPrefix(msg.Content, coordinationStallReminderTitle+"\n") {
			return false
		}
		for line := range strings.SplitSeq(msg.Content, "\n") {
			if rest, ok := strings.CutPrefix(line, coordinationStallKeyLinePrefix); ok {
				key = strings.TrimSpace(rest)
				break
			}
		}
		return true
	})
	return key
}

func coordinationStallReminderText(requests []stalledOwnerRequest, key string, now time.Time) string {
	lines := []string{
		"Every agent is idle, but these workers are still waiting for your answer, and nothing else will wake them. " +
			"Answer each request with " + toolPromptName(tools.NameNotify) + " (target_task_id, message_type=response, correlation_id); " +
			"set " + tools.NotifyParamWake + "=false when the worker should keep waiting and you have no new instruction. " +
			"If the work is no longer needed, cancel the task with " + toolPromptName(tools.NameCancel) + ".",
	}
	for _, request := range requests {
		waiting := "unknown"
		if !request.createdAt.IsZero() {
			waiting = now.Sub(request.createdAt).Round(time.Second).String()
		}
		snippet := strings.ReplaceAll(requesttrim.TextSnippet(strings.TrimSpace(request.message), coordinationStallRequestSnippetChars), "\n", " ")
		lines = append(lines, fmt.Sprintf("- task_id=%s | correlation_id=%s | waiting=%s | request=%s", request.taskID, request.correlationID, waiting, snippet))
	}
	lines = append(lines, coordinationStallKeyLinePrefix+key)
	return strings.Join(lines, "\n")
}
