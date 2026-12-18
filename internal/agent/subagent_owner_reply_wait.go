package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

// errTaskActivationYielded closes an activation slot that was held only to
// keep a parked task from being rehydrated while an owner message was written
// into its transcript. It is not an activation failure: waiters retry.
var errTaskActivationYielded = errors.New("task activation yielded without a runtime")

// taskHandleStatusRecorded reports a targeted message that reached a parked
// worker's transcript without resuming the worker (wake=false).
const taskHandleStatusRecorded = "recorded"

const unwakingReplyRecordedMessage = "message recorded; the worker stays parked waiting for its owner and reads it before its next wake"

// unwakingOwnerMessage is an owner message delivered with wake=false.
type unwakingOwnerMessage struct {
	text     string
	kind     string
	metadata *message.MailboxMetadata
	// attempt is the task attempt the message answers; 0 accepts the current
	// attempt.
	attempt uint64
}

// recordOwnerMessageForParkedTask delivers an owner message to a parked
// waiting_owner task without starting a runtime: the message is appended to the
// task's own transcript, so the next activation of the task, whatever wakes it,
// restores the message before its wake input. The owner's mailbox the message
// answers is acknowledged exactly as a live delivery acknowledges it.
//
// It reports recorded=false with a nil error when the task has, or just got, a
// live runtime; the caller then delivers through the ordinary live path, which
// does not start anything new.
func (a *MainAgent) recordOwnerMessageForParkedTask(taskID string, msg unwakingOwnerMessage) (tools.TaskHandle, bool, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return tools.TaskHandle{}, false, fmt.Errorf("task_id is required")
	}
	finish, err := a.beginSessionStructural(a.parentCtx, false)
	if err != nil {
		return tools.TaskHandle{}, false, err
	}
	defer finish()
	if a.shuttingDown.Load() || a.admissionPaused.Load() {
		return tools.TaskHandle{}, false, fmt.Errorf("cannot record a message for task %s during shutdown or session transition", taskID)
	}
	for {
		// Holding the task's activation slot keeps a concurrent wake from
		// loading the transcript before this message lands in it.
		rt, activation, leader := a.subs.beginTaskActivation(taskID)
		if rt != nil {
			return tools.TaskHandle{}, false, nil
		}
		if !leader {
			select {
			case <-activation.done:
				continue
			case <-a.parentCtx.Done():
				return tools.TaskHandle{}, false, a.parentCtx.Err()
			}
		}
		handle, err := a.recordOwnerMessageForParkedTaskLeader(taskID, msg)
		a.subs.completeTaskActivation(taskID, activation, nil, "", errTaskActivationYielded)
		if err != nil {
			return tools.TaskHandle{}, false, err
		}
		return handle, true, nil
	}
}

func (a *MainAgent) recordOwnerMessageForParkedTaskLeader(taskID string, msg unwakingOwnerMessage) (tools.TaskHandle, error) {
	record := a.taskRecordByTaskID(taskID)
	if record == nil {
		return tools.TaskHandle{}, fmt.Errorf("unknown task_id %q", taskID)
	}
	if record.ExternalSession != nil {
		return tools.TaskHandle{}, fmt.Errorf("%s=false is unavailable for external worker task %s", tools.NotifyParamWake, taskID)
	}
	if state := SubAgentState(strings.TrimSpace(record.State)); state != SubAgentStateWaitingOwner {
		return tools.TaskHandle{}, fmt.Errorf("task %s is %s, not waiting for its owner; %s=false only applies to a worker waiting for your reply, so send the message without it", taskID, state, tools.NotifyParamWake)
	}
	if msg.attempt != 0 && record.Attempt != msg.attempt {
		return tools.TaskHandle{}, fmt.Errorf("task %s attempt changed while recording the message", taskID)
	}
	instanceID := strings.TrimSpace(record.LatestInstanceID)
	if instanceID == "" {
		return tools.TaskHandle{}, fmt.Errorf("task %s has no transcript to record the message in", taskID)
	}
	manager := a.recoveryManager()
	if manager == nil {
		return tools.TaskHandle{}, fmt.Errorf("task %s transcript is unavailable", taskID)
	}
	ack, err := a.acknowledgeOwnerMailboxForParkedTask(record, msg)
	if err != nil {
		return tools.TaskHandle{}, err
	}
	// Refresh the record before the append: a waiting_owner expiry racing this
	// reply re-checks the record's update clock and backs off.
	a.noteOwnerReplyOnParkedTask(taskID, ack)
	transcript := message.Message{
		Role:    message.RoleUser,
		Kind:    message.KindSubAgentMailbox,
		Content: normalizeSubAgentMessage(msg.kind, msg.text),
		Mailbox: msg.metadata,
	}
	if err := manager.PersistMessageDurable(instanceID, transcript); err != nil {
		return tools.TaskHandle{}, fmt.Errorf("record message in task %s transcript: %w", taskID, err)
	}
	if msg.metadata != nil && strings.TrimSpace(msg.metadata.MessageID) != "" {
		messageIndex := -1
		if history, err := loadTaskHistoryMessages(manager, record, loadToolActivityStarted(manager)); err != nil {
			log.Warnf("cannot index recorded owner message task_id=%v agent_id=%v error=%v", taskID, instanceID, err)
		} else {
			messageIndex = len(history) - 1
		}
		a.emitToTUI(MailboxTranscriptAppendedEvent{Message: transcript, TargetAgentID: instanceID, MessageIndex: messageIndex})
	}
	return tools.TaskHandle{Status: taskHandleStatusRecorded, TaskID: taskID, AgentID: instanceID, Message: unwakingReplyRecordedMessage}, nil
}

// acknowledgeOwnerMailboxForParkedTask claims and acknowledges the worker
// mailbox the owner message answers, the same claim prepareSubAgentDelivery
// makes for a live worker: a response answers its exact request mailbox, a
// plain message the oldest outstanding mailbox of the task.
func (a *MainAgent) acknowledgeOwnerMailboxForParkedTask(record *DurableTaskRecord, msg unwakingOwnerMessage) (SubAgentMailboxAckRecord, error) {
	target := mailboxTarget{taskID: record.TaskID, lastMailboxID: record.LastMailboxID}
	preferredID := replyPreferredMailboxID(msg.metadata)
	if err := a.preflightMailboxReplyAck(target, preferredID); err != nil {
		return SubAgentMailboxAckRecord{}, err
	}
	a.subAgentMailboxIDsMu.Lock()
	claimed, targetID := a.selectOutstandingMailboxForSubLocked(target, preferredID, true)
	a.subAgentMailboxIDsMu.Unlock()
	if claimed != nil {
		a.refreshSubAgentInboxSummary()
		if !a.ensureSubAgentMailboxPersisted(claimed) {
			a.requeueSubAgentMailboxInMemory(*claimed)
			return SubAgentMailboxAckRecord{}, fmt.Errorf("persist target mailbox before reply acknowledgement")
		}
	}
	if targetID == "" {
		return SubAgentMailboxAckRecord{}, nil
	}
	ack, _ := a.prepareSubAgentMailboxReply(record.LatestInstanceID, targetID, 0, msg.text, normalizeReplyKind(msg.kind))
	if err := a.appendSubAgentMailboxAck(ack); err != nil {
		if claimed != nil {
			a.requeueSubAgentMailboxInMemory(*claimed)
		}
		return SubAgentMailboxAckRecord{}, fmt.Errorf("persist mailbox reply acknowledgement: %w", err)
	}
	a.emitToTUI(MailboxDeliveryResolvedEvent{MessageID: ack.MessageID})
	return ack, nil
}

// noteOwnerReplyOnParkedTask records the owner's reply thread on the parked
// task and refreshes its update clock: the owner just acted on this wait, so
// the waiting_owner expiry must not treat it as abandoned.
func (a *MainAgent) noteOwnerReplyOnParkedTask(taskID string, ack SubAgentMailboxAckRecord) {
	a.subs.mu.Lock()
	rec := a.subs.taskRecords[taskID]
	if rec == nil {
		a.subs.mu.Unlock()
		return
	}
	if ack.ReplyMessageID != "" {
		rec.LastReplyMessageID = ack.ReplyMessageID
		rec.LastReplyToMailboxID = ack.ReplyToMailboxID
		rec.LastReplyKind = ack.ReplyKind
		rec.LastReplySummary = ack.ReplySummary
	}
	rec.LastUpdatedTurn = a.explicitUserTurnCount.Load()
	rec.UpdatedAt = time.Now()
	a.subs.notifyTaskChangeLocked()
	a.subs.mu.Unlock()
	if err := a.persistTaskRegistry(); err != nil {
		log.Warnf("persist task registry after recorded owner message task_id=%v error=%v", taskID, err)
	}
}

// NotifySubAgentWithoutWake is targeted notify with wake=false. A worker parked
// waiting for its owner records the message and stays parked; a live worker
// receives it as an ordinary targeted message.
func (a *MainAgent) NotifySubAgentWithoutWake(ctx context.Context, taskID, message, kind string) (tools.TaskHandle, error) {
	return a.notifySubAgent(ctx, taskID, message, kind, true)
}

// sendMessageToSubAgentWithoutWake is the event-loop half of
// NotifySubAgentWithoutWake.
func (a *MainAgent) sendMessageToSubAgentWithoutWake(callerAgentID, callerTaskID, taskID, messageText, kind string) (tools.TaskHandle, error) {
	taskID = strings.TrimSpace(taskID)
	messageText = strings.TrimSpace(messageText)
	kind = strings.TrimSpace(kind)
	if taskID == "" {
		return tools.TaskHandle{}, fmt.Errorf("task_id is required")
	}
	if messageText == "" {
		return tools.TaskHandle{}, fmt.Errorf("message is required")
	}
	record, err := a.canCallerControlTask(callerAgentID, callerTaskID, taskID)
	if err != nil {
		return tools.TaskHandle{}, err
	}
	if record.ExternalSession != nil {
		return tools.TaskHandle{}, fmt.Errorf("%s=false is unavailable for external worker task %s", tools.NotifyParamWake, taskID)
	}
	if a.subAgentByTaskID(taskID) == nil {
		metadata := &message.MailboxMetadata{
			AgentID: controlPlaneAgentID(callerAgentID),
			TaskID:  callerTaskID,
			Kind:    kind,
		}
		handle, recorded, err := a.recordOwnerMessageForParkedTask(taskID, unwakingOwnerMessage{text: messageText, kind: kind, metadata: metadata})
		if err != nil {
			return tools.TaskHandle{}, err
		}
		if recorded {
			a.emitTargetedNotifyEvent(callerAgentID, callerTaskID, handle.AgentID, taskID, kind, messageText)
			return handle, nil
		}
	}
	return a.sendMessageToSubAgentWithTrigger(callerAgentID, callerTaskID, taskID, messageText, kind, taskResumeByTargetedNotify)
}

// agentMessageSubtypeWaiting marks the notice of a worker that went back to
// waiting for its owner without raising a new request.
const agentMessageSubtypeWaiting = "waiting"

// subAgentReparkedAfterReplyNotice is the owner-facing gist of that notice.
const subAgentReparkedAfterReplyNotice = "Worker re-parked after your reply; reply only with new information."

// reparkSubAgentAfterOwnerReply handles an escalation that was the entire first
// response of a worker woken by its owner's reply. Treating it as a new request
// would ask the owner to acknowledge the same wait again, and that reply would
// wake another runtime to restate it once more. The worker goes back to
// waiting_owner and parks exactly like an escalation, but the owner receives a
// notice that needs no acknowledgement and no request is recorded.
func (a *MainAgent) reparkSubAgentAfterOwnerReply(sub *SubAgent, reason string) {
	log.Infof("SubAgent re-parked after owner reply agent_id=%v task_id=%v", sub.instanceID, sub.taskID)
	summary := subAgentReparkedAfterReplyNotice
	if reason != "" {
		summary += " Worker message: " + reason
	}
	a.handleSubAgentStateChangedEvent(Event{
		Type:     EventSubAgentStateChanged,
		SourceID: sub.instanceID,
		Payload:  &SubAgentStateChangedPayload{State: SubAgentStateWaitingOwner, Summary: reason, InstanceID: sub.instanceID, TaskID: sub.taskID},
	})
	ownerAgentID, ownerTaskID, _, _ := sub.ownerSnapshot()
	a.releaseSubAgentSlot(sub)
	a.emitActivity(sub.instanceID, ActivityIdle, "")
	a.queueLoopEvent(Event{Type: EventSubAgentMailbox, SourceID: sub.instanceID, Payload: &SubAgentMailboxMessage{
		AgentID:      sub.instanceID,
		TaskID:       taskIDForSub(sub),
		OwnerAgentID: ownerAgentID,
		OwnerTaskID:  ownerTaskID,
		Kind:         SubAgentMailboxKindNotice,
		MessageType:  AgentMessageTypeNotice,
		Subtype:      agentMessageSubtypeWaiting,
		Priority:     SubAgentMailboxPriorityNotify,
		Summary:      summary,
		Payload: fmt.Sprintf(
			"%s\n- task_id: %s\n- agent_id: %s\n- worker_message: %s\n- required_action: none; there is no pending request to answer. Send the worker a message only when you have the dependency, a decision, or a new instruction.",
			subAgentReparkedAfterReplyNotice, sub.taskID, sub.instanceID, reason,
		),
		RequiresAck: false,
	}})
	a.parkSubAgent(sub.instanceID)
}
