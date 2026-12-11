package agent

import (
	"fmt"
	"strings"

	"github.com/keakon/golog/log"
)

func (a *MainAgent) handleSubAgentStateChangedEvent(evt Event) {
	payload, ok := evt.Payload.(*SubAgentStateChangedPayload)
	if !ok || payload == nil {
		return
	}
	sub := a.subAgentByID(evt.SourceID)
	if sub == nil {
		return
	}
	if payload.InstanceID != "" && payload.InstanceID != sub.instanceID {
		log.Debugf("dropping stale subagent state event instance=%v current=%v", payload.InstanceID, sub.instanceID)
		return
	}
	if payload.TaskID != "" && payload.TaskID != sub.taskID {
		log.Debugf("dropping stale subagent state event task=%v current=%v", payload.TaskID, sub.taskID)
		return
	}
	if payload.Attempt != 0 {
		record := a.taskRecordByTaskID(sub.taskID)
		if record == nil || record.Attempt != payload.Attempt {
			log.Debugf("dropping stale subagent state event task=%v attempt=%v", sub.taskID, payload.Attempt)
			return
		}
	}
	if !sub.setState(payload.State, payload.Summary) {
		return
	}
	a.noteSubAgentStateTransition(sub, payload.State)
	switch payload.State {
	// Terminal states persist synchronously: the final state must be durable
	// before the event loop moves on. Everything else coalesces through the
	// debounced flush so bursts of worker events do not stall dispatch.
	case SubAgentStateCompleted, SubAgentStateFailed, SubAgentStateCancelled:
		a.persistSubAgentMeta(sub)
		a.syncTaskRecordFromSub(sub, "")
	default:
		a.syncSubAgentPersists(sub, "")
	}
	a.emitToTUI(SubAgentDisplayChangedEvent{})
	if strings.TrimSpace(payload.Summary) == "" {
		return
	}
	switch payload.State {
	case SubAgentStateCompleted:
		a.loopState.markProgress()
		a.emitToTUI(AgentStatusEvent{AgentID: evt.SourceID, Status: "done", Message: payload.Summary})
	case SubAgentStateWaitingOwner:
		a.emitToTUI(AgentStatusEvent{AgentID: evt.SourceID, Status: "waiting_owner", Message: payload.Summary})
	case SubAgentStateWaitingDescendant:
		a.emitToTUI(AgentStatusEvent{AgentID: evt.SourceID, Status: string(SubAgentStateWaitingDescendant), Message: payload.Summary})
	case SubAgentStateWaitingJob:
		a.emitToTUI(AgentStatusEvent{AgentID: evt.SourceID, Status: string(SubAgentStateWaitingJob), Message: payload.Summary})
	case SubAgentStateRunning:
		a.emitToTUI(AgentStatusEvent{AgentID: evt.SourceID, Status: "running", Message: payload.Summary})
	case SubAgentStateFailed:
		a.loopState.markProgress()
		a.emitToTUI(AgentStatusEvent{AgentID: evt.SourceID, Status: "error", Message: payload.Summary})
	case SubAgentStateCancelled:
		a.loopState.markProgress()
		a.emitToTUI(AgentStatusEvent{AgentID: evt.SourceID, Status: string(SubAgentStateCancelled), Message: payload.Summary})
	}
}

func (a *MainAgent) handleSubAgentProgressUpdatedEvent(evt Event) {
	payload, ok := evt.Payload.(*SubAgentProgressUpdatedPayload)
	if !ok || payload == nil {
		return
	}
	sub := a.subAgentByID(evt.SourceID)
	if sub == nil {
		log.Debugf("dropping subagent progress update from abandoned agent agent_id=%v", evt.SourceID)
		return
	}
	summary := strings.TrimSpace(payload.Summary)
	if summary == "" {
		return
	}
	if !sub.updateProgress(summary) {
		return
	}
	a.syncSubAgentPersists(sub, "")
	log.Debugf("SubAgent progress updated agent=%v summary_len=%v", evt.SourceID, len(summary))
}

func (a *MainAgent) handleSubAgentCloseRequestedEvent(evt Event) {
	payload, ok := evt.Payload.(*SubAgentCloseRequestedPayload)
	if !ok || payload == nil {
		return
	}
	finalState := payload.FinalState
	if finalState == "" {
		finalState = SubAgentStateCancelled
	}
	reason := strings.TrimSpace(payload.Reason)
	if reason == "" {
		reason = fmt.Sprintf("SubAgent %s closed", evt.SourceID)
	}
	closedReason := strings.TrimSpace(payload.ClosedReason)
	if closedReason == "" {
		closedReason = reason
	}
	rt := a.subs.runtime(evt.SourceID)
	if rt == nil {
		// A session switch can remove a still-running external worker's
		// runtime before its deferred close event arrives; the payload then
		// carries the worker, and closeExternalWorker re-checks the session
		// epoch before settling or releasing the runtime slot.
		if payload.worker != nil {
			a.closeExternalWorker(payload.worker, finalState, reason, closedReason, payload.Completion, payload.CleanupAttempt, payload.ForceRelease)
		}
		return
	}
	if worker, ok := rt.(*externalWorker); ok {
		a.closeExternalWorker(worker, finalState, reason, closedReason, payload.Completion, payload.CleanupAttempt, payload.ForceRelease)
		return
	}
	sub := asSubAgent(rt)
	if sub == nil {
		return
	}
	statusState := finalState
	if isTerminalSubAgentState(finalState) {
		settlement, _, err := a.commitTerminalTask(sub, finalState, reason, closedReason, payload.Completion)
		if err != nil {
			log.Warnf("terminal settlement failed agent=%v task_id=%v error=%v", sub.instanceID, sub.taskID, err)
			statusState = a.terminalStatusAfterCommit(sub, finalState, err)
		} else if settlement != nil && settlement.Outcome != string(finalState) {
			// The commit kept an outcome that already settled this attempt (a
			// cancel request that lost to a real completion). Reporting the
			// requested state would contradict the record the owner reads and
			// reconcile the children against an outcome that never happened.
			statusState = SubAgentState(settlement.Outcome)
		}
	} else {
		if !sub.setState(finalState, reason) {
			return
		}
		a.noteSubAgentStateTransition(sub, finalState)
		a.persistSubAgentMeta(sub)
		a.syncTaskRecordFromSub(sub, closedReason)
	}
	a.reconcileTerminalTaskChildren(sub.taskID, statusState, closedReason)
	status := string(statusState)
	switch statusState {
	case SubAgentStateCompleted:
		status = "done"
	case SubAgentStateFailed:
		status = "error"
	}
	a.emitToTUI(AgentStatusEvent{AgentID: evt.SourceID, Status: status, Message: reason})
	a.releaseSubAgentSlot(sub)
	a.fileTrack.ReleaseAll(evt.SourceID)
	// A generic close is not a parent cancel. Detached jobs the worker chose
	// not to kill keep running; only the explicit cancel entry point stops a
	// task subtree's jobs.
	a.parkSubAgent(evt.SourceID)
}

func (a *MainAgent) handleSubAgentIdleNudgesExhaustedEvent(evt Event) {
	payload, ok := evt.Payload.(*SubAgentIdleNudgesExhaustedPayload)
	if !ok || payload == nil {
		return
	}
	sub := a.subAgentByID(evt.SourceID)
	if sub == nil {
		return
	}
	if payload.InstanceID != "" && payload.InstanceID != sub.instanceID {
		return
	}
	if payload.TaskID != "" && payload.TaskID != sub.taskID {
		return
	}
	if payload.Attempt != 0 && payload.Attempt != sub.Attempt() {
		return
	}
	// The event is only actionable for the turn whose exhausted budget it
	// reports. A newer turn or a request already in flight means the worker
	// moved on (an owner message or a background result arrived), so a stale
	// exhaustion must not park it or raise an alert that contradicts live work.
	turn := sub.currentTurn()
	if payload.TurnID == 0 || turn == nil || turn.ID != payload.TurnID {
		return
	}
	if turn.SubAgentIdleNudgeCount < maxSubAgentIdleNudges {
		return
	}
	if sub.llmRequestInFlight.Load() || sub.hasPendingUserInput() {
		return
	}
	reason := strings.TrimSpace(payload.Reason)
	if reason == "" {
		reason = fmt.Sprintf("stopped without completing or reporting a blocker after %d idle prompts", maxSubAgentIdleNudges)
	}
	if !sub.setStateFrom(SubAgentStateRunning, SubAgentStateIdle, reason) {
		return
	}
	a.noteSubAgentStateTransition(sub, SubAgentStateIdle)
	a.releaseSubAgentSlot(sub)
	a.emitActivity(sub.instanceID, ActivityIdle, "")
	a.emitToTUI(AgentStatusEvent{AgentID: sub.instanceID, Status: string(SubAgentStateIdle), Message: reason})
	a.emitToTUI(SubAgentDisplayChangedEvent{})
	a.syncSubAgentPersists(sub, "")
	if a.recoveryManager() != nil {
		a.saveRecoverySnapshot()
	}
	mailbox := sub.idleNudgeRiskAlert(reason)
	if err := a.prepareSubAgentMailboxMessage(mailbox); err != nil {
		log.Warnf("idle-nudge risk alert durability degraded task_id=%v agent_id=%v error=%v", sub.taskID, sub.instanceID, err)
		mailbox.noteUncertainAppend(err)
	} else if messageID := strings.TrimSpace(mailbox.MessageID); messageID != "" {
		a.markSubAgentMailboxSeen(messageID)
	}
	a.queueLoopEvent(Event{Type: EventSubAgentMailbox, SourceID: sub.instanceID, Payload: mailbox})
	a.parkSubAgent(sub.instanceID)
}

func firstReplyMessageID(sub *SubAgent) string {
	if sub == nil {
		return ""
	}
	replyMessageID, _, _, _ := sub.LastReplyThread()
	return replyMessageID
}
