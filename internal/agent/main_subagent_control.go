package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/executiongate"
	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

func (a *MainAgent) subAgentByTaskID(taskID string) *SubAgent {
	return a.subs.subAgentByTaskID(taskID)
}

func (a *MainAgent) acquireSubAgentSlot(sub *SubAgent) error {
	return a.acquireSubAgentSlotWithBypass(sub, false)
}

func (a *MainAgent) acquireWakeReactivationSlot(sub *SubAgent) error {
	return a.acquireSubAgentSlotWithBypass(sub, true)
}

func (a *MainAgent) acquireSubAgentSlotWithBypass(sub *SubAgent, allowBypass bool) error {
	if sub == nil {
		return nil
	}
	sub.semMu.Lock()
	defer sub.semMu.Unlock()
	if sub.semHeld {
		return nil
	}
	governor := a.governor
	if governor == nil {
		governor = newResourceGovernor(config.OrchestrationConfig{})
		a.governor = governor
		a.sem = governor.runtimeSlots
	}
	if governor.tryAcquireRuntime() {
		sub.semHeld, sub.semBorrowed, sub.semBypassed = true, false, false
		return nil
	}
	if !allowBypass {
		return fmt.Errorf("max concurrent agents reached (cap=%d), wait for a running agent to complete", cap(a.sem))
	}
	if governor.tryBorrowRuntime() {
		sub.semHeld, sub.semBorrowed, sub.semBypassed = true, true, false
		return nil
	}
	// Both pools are exhausted. Wake reactivations run on the main event loop,
	// and the releases that would free capacity are processed by that same
	// loop, so blocking here can deadlock the whole agent. Fall back to a
	// bounded pool of uncounted bypass grants and surface the overflow through
	// metrics.
	if governor.tryBypassRuntime() {
		sub.semHeld, sub.semBorrowed, sub.semBypassed = true, false, true
		a.orchestrationMetrics.acquireRuntimeBypass()
		log.Warnf("SubAgent wake reactivation exceeded runtime and borrow capacity; granting bounded bypass agent_id=%v task_id=%v bypass_limit=%v", sub.instanceID, sub.taskID, governor.maxBypassed)
		return nil
	}
	// Every pool is exhausted, including the safety valve. Refuse instead of
	// exceeding the configured ceiling: the caller leaves the durable message
	// queued (owned mailbox / spool keeps FIFO order) and the next release
	// drains it.
	a.orchestrationMetrics.rejectRuntimeBypass()
	log.Warnf("SubAgent wake reactivation refused; runtime, borrow, and bypass pools exhausted agent_id=%v task_id=%v", sub.instanceID, sub.taskID)
	return fmt.Errorf("max concurrent agents reached (cap=%d) and the wake bypass pool is exhausted (cap=%d), wait for a running agent to complete", cap(a.sem), governor.maxBypassed)
}

func (a *MainAgent) releaseSubAgentSlot(sub *SubAgent) {
	if sub == nil {
		return
	}
	a.releaseRuntimeSlot(sub)
}

// releaseRuntimeSlot returns a worker's runtime slot, whichever backend owns
// it. The slot flags are taken under the runtime's own lock so a concurrent
// release is a no-op rather than a double release.
func (a *MainAgent) releaseRuntimeSlot(rt subAgentRuntime) {
	if rt == nil {
		return
	}
	if w, ok := rt.(*externalWorker); ok && w.started.Load() {
		select {
		case <-w.done:
		default:
			return
		}
		w.promptMu.Lock()
		ended := w.processEnded
		w.promptMu.Unlock()
		if !ended && !w.releaseUnproven.Load() {
			return
		}
	}
	held, borrowed, bypassed := rt.releaseSlot()
	if !held {
		return
	}
	if bypassed {
		a.orchestrationMetrics.releaseRuntimeBypass()
		a.governor.releaseBypassRuntime()
		return
	}
	if a.governor == nil {
		return
	}
	a.governor.releaseRuntime(borrowed)
	a.notifyWorkflowCapacity()
	if a.pause.takeoverPending.Load() {
		a.queueLoopEvent(Event{Type: eventSessionTakeoverCapacity})
	}
}

func (a *MainAgent) markSubAgentReactivated(sub *SubAgent, summary string) {
	if !sub.setState(SubAgentStateRunning, summary) {
		return
	}
	a.emitSubAgentReactivated(sub, summary)
}

func (a *MainAgent) emitSubAgentReactivated(sub *SubAgent, summary string) {
	a.noteSubAgentStateTransition(sub, SubAgentStateRunning)
	a.emitActivity(sub.instanceID, ActivityExecuting, "resumed")
	a.emitToTUI(AgentStatusEvent{
		AgentID: sub.instanceID,
		Status:  "running",
		Message: summary,
	})
}

func (a *MainAgent) transferSubAgentSlot(from, to *SubAgent) bool {
	if from == nil || to == nil || from == to {
		return false
	}
	first, second := from, to
	if first.instanceID > second.instanceID {
		first, second = second, first
	}
	first.semMu.Lock()
	second.semMu.Lock()
	defer second.semMu.Unlock()
	defer first.semMu.Unlock()
	if !from.semHeld || to.semHeld {
		return false
	}
	to.semHeld = true
	to.semBorrowed = from.semBorrowed
	to.semBypassed = from.semBypassed
	from.semHeld = false
	from.semBorrowed = false
	from.semBypassed = false
	return true
}

func normalizeSubAgentMessage(kind, message string) string {
	message = strings.TrimSpace(message)
	kind = strings.TrimSpace(kind)
	if kind == "" {
		return message
	}
	return fmt.Sprintf("[%s] %s", kind, message)
}

func respondSubAgentControl(reply chan subAgentControlResult, handle tools.TaskHandle, err error) {
	if reply == nil {
		return
	}
	reply <- subAgentControlResult{Handle: handle, Err: err}
}

func (a *MainAgent) canCallerControlTask(callerAgentID, callerTaskID, taskID string) (*DurableTaskRecord, error) {
	taskID = strings.TrimSpace(taskID)
	callerAgentID = strings.TrimSpace(callerAgentID)
	callerTaskID = strings.TrimSpace(callerTaskID)
	if taskID == "" {
		return nil, fmt.Errorf("task_id is required")
	}
	rec := a.taskRecordByTaskID(taskID)
	if rec == nil {
		return nil, fmt.Errorf("unknown task_id %q", taskID)
	}
	ownerAgentID := strings.TrimSpace(rec.OwnerAgentID)
	ownerTaskID := strings.TrimSpace(rec.OwnerTaskID)
	if ownerTaskID != "" {
		if ownerTaskID != callerTaskID {
			return nil, fmt.Errorf("task %s is owned by task %s; caller task %s is not allowed", taskID, ownerTaskID, blankToDefault(callerTaskID, "main"))
		}
		return rec, nil
	}
	if callerAgentID == "" {
		if ownerAgentID != "" {
			return nil, fmt.Errorf("task %s is owned by %s; only the direct owner may control it", taskID, ownerAgentID)
		}
		return rec, nil
	}
	if ownerAgentID != callerAgentID {
		return nil, fmt.Errorf("task %s is not owned by caller %s", taskID, callerAgentID)
	}
	return rec, nil
}

func (a *MainAgent) sendMessageToSubAgentNow(callerAgentID, callerTaskID, taskID, message, kind string) (tools.TaskHandle, error) {
	return a.sendMessageToSubAgentWithTrigger(callerAgentID, callerTaskID, taskID, message, kind, taskResumeByTargetedNotify)
}

func (a *MainAgent) parkRehydratedSubAfterDeliveryFailure(sub *SubAgent) {
	if sub == nil {
		return
	}
	if a.parkSubAgent(sub.instanceID) {
		return
	}
	// Parking can be refused while the session is paused or persistence is
	// failing. A quiescent rehydrated runtime then still holds its runtime slot
	// even though it cannot consume input; release the slot while keeping the
	// registered runtime controllable. Running runtimes and ones with pending
	// or reserved input keep their slot.
	sub.lifecycleMu.Lock()
	quiescent := a.subs.withSubAgent(sub.instanceID, func(current *SubAgent) bool {
		return current == sub && sub.canPark()
	})
	if quiescent {
		a.releaseSubAgentSlot(sub)
	}
	sub.lifecycleMu.Unlock()
	log.Warnf("failed to park rehydrated SubAgent after delivery failure; keeping live runtime agent_id=%v task_id=%v slot_released=%v", sub.instanceID, sub.taskID, quiescent)
}

func (a *MainAgent) sendMessageToSubAgentWithTrigger(callerAgentID, callerTaskID, taskID, messageText, kind string, trigger taskResumeTrigger) (tools.TaskHandle, error) {
	finish, err := a.beginSessionStructural(a.parentCtx, false)
	if err != nil {
		return tools.TaskHandle{}, err
	}
	defer finish()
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
	if err := a.settledWorkflowTaskFollowupError(record, a.subAgentByTaskID(taskID)); err != nil {
		return tools.TaskHandle{}, err
	}
	if record.ExternalSession != nil {
		return a.sendMessageToExternalTask(record, callerAgentID, callerTaskID, messageText, kind, trigger)
	}
	if isTerminalSubAgentState(SubAgentState(strings.TrimSpace(record.State))) && !record.SettlementDurable {
		record, err = a.retryTaskSettlementDurability(taskAttemptKey{TaskID: taskID, Attempt: record.Attempt})
		if err != nil {
			return tools.TaskHandle{}, fmt.Errorf("task %s cannot start a new attempt until its terminal settlement is durable: %w", taskID, err)
		}
	}
	sub := a.subAgentByTaskID(taskID)
	if trigger == taskResumeByTargetedNotify &&
		(SubAgentState(strings.TrimSpace(record.State)) == SubAgentStateWaitingJob || (sub != nil && sub.State() == SubAgentStateWaitingJob)) {
		return tools.TaskHandle{}, fmt.Errorf("task %s is waiting for its background job; a notification must not clear that wait — wait for the job result or cancel the task", taskID)
	}
	rehydrated := false
	previousAgentID := ""
	startNextAttempt := sub != nil
	// Admission is decided from the task's settlement state, not from whether a
	// runtime happens to still be live. A settled task whose worker has not been
	// parked yet must answer the same two questions a parked one does — may this
	// trigger start a new attempt at all, and has the attempt moved past the
	// immutable settlement of the previous one. Skipping them for a live runtime
	// let a message undo a cancel, and let the second attempt's completion be
	// discarded as a settlement conflict while the owner was handed the first
	// attempt's result.
	if sub == nil || taskAlreadySettled(record, sub) {
		if !record.allowsRehydrate(trigger) {
			if SubAgentState(strings.TrimSpace(record.State)) == SubAgentStateCancelled {
				return tools.TaskHandle{}, fmt.Errorf("task %s was cancelled; a message must not undo that decision — delegate the work again if it should still be done", taskID)
			}
			return tools.TaskHandle{}, fmt.Errorf("task %s is %s; follow-up is not allowed without a live worker", taskID, strings.TrimSpace(record.State))
		}
	}
	if sub == nil {
		if err := a.preflightMailboxReplyAck(mailboxTarget{taskID: record.TaskID, lastMailboxID: record.LastMailboxID}, ""); err != nil {
			return tools.TaskHandle{}, err
		}
		sub, previousAgentID, rehydrated, err = a.getOrRehydrateTaskForTrigger(record, trigger)
		if err != nil {
			return tools.TaskHandle{}, err
		}
	}

	metadata := &message.MailboxMetadata{
		AgentID: controlPlaneAgentID(callerAgentID),
		TaskID:  callerTaskID,
		Kind:    kind,
	}
	var status, statusMessage string
	if startNextAttempt {
		status, statusMessage, err = a.deliverMessageToSubAgentWithNewAttempt(sub, messageText, kind, metadata)
	} else {
		status, statusMessage, err = a.deliverMessageToSubAgentWithMetadata(sub, messageText, kind, false, metadata)
	}
	if err != nil {
		if rehydrated {
			a.parkRehydratedSubAfterDeliveryFailure(sub)
		}
		return tools.TaskHandle{}, err
	}

	handle := tools.TaskHandle{
		Status:  status,
		TaskID:  sub.taskID,
		AgentID: sub.instanceID,
		Message: statusMessage,
	}
	if rehydrated {
		handle.Status = "rehydrated"
		handle.PreviousAgentID = previousAgentID
		handle.Rehydrated = true
		handle.Message = "message delivered and task rehydrated"
	}
	a.emitTargetedNotifyEvent(callerAgentID, callerTaskID, sub.instanceID, sub.taskID, kind, messageText)
	return handle, nil
}

// emitTargetedNotifyEvent reports a delivered targeted message on the control
// plane, naming its sender and the worker that received it.
func (a *MainAgent) emitTargetedNotifyEvent(callerAgentID, callerTaskID, targetAgentID, targetTaskID, kind, messageText string) {
	sourceAgentType := ""
	sourceParentAgentID := ""
	sourceParentTaskID := ""
	if callerAgentID != "" {
		if caller := a.subAgentByID(callerAgentID); caller != nil {
			sourceAgentType = caller.agentDefName
			ownerAgentID, ownerTaskID, _, _ := caller.ownerSnapshot()
			sourceParentAgentID = controlPlaneAgentID(ownerAgentID)
			sourceParentTaskID = ownerTaskID
		}
	}
	a.emitToTUI(AgentNotifyEvent{
		AgentID:       controlPlaneAgentID(callerAgentID),
		TaskID:        callerTaskID,
		AgentType:     sourceAgentType,
		ParentAgentID: sourceParentAgentID,
		ParentTaskID:  sourceParentTaskID,
		TargetAgentID: targetAgentID,
		TargetTaskID:  targetTaskID,
		Kind:          kind,
		Message:       messageText,
	})
}

func (a *MainAgent) deliverManualMessageToSubAgent(sub *SubAgent, message, kind string) (string, string, error) {
	return a.deliverMessageToSubAgentWithMode(sub, message, kind, true)
}

// subAgentDeliveryPrep carries the state prepared under sub.lifecycleMu that
// the unlocked delivery tail (owned-mailbox drain + commit + bookkeeping)
// still needs.
type subAgentDeliveryPrep struct {
	reservation      *subAgentInputReservation
	alreadyDelivered bool
	replyRecord      SubAgentMailboxAckRecord
	replyArtifact    tools.ArtifactRef
	replyMessageID   string
	replySummary     string
	replyKind        string
	needsResume      bool
	previousState    SubAgentState
	previousSummary  string
	drainOwned       bool
	status           string
	statusMessage    string
	mailboxMetadata  *message.MailboxMetadata
	trackReply       bool
}

func mailboxMetadataWithArtifactRefs(metadata *message.MailboxMetadata, refs ...tools.ArtifactRef) (*message.MailboxMetadata, error) {
	updated := &message.MailboxMetadata{}
	if metadata != nil {
		*updated = *metadata
		updated.ArtifactRefs = append(json.RawMessage(nil), metadata.ArtifactRefs...)
	}
	var existing []tools.ArtifactRef
	if len(updated.ArtifactRefs) > 0 {
		if err := json.Unmarshal(updated.ArtifactRefs, &existing); err != nil {
			return nil, fmt.Errorf("decode existing ArtifactRefs: %w", err)
		}
	}
	raw, err := jsonx.Marshal(mergeArtifactRefs(existing, refs))
	if err != nil {
		return nil, fmt.Errorf("encode ArtifactRefs: %w", err)
	}
	updated.ArtifactRefs = raw
	return updated, nil
}

func (a *MainAgent) deliverMessageToSubAgentWithMode(sub *SubAgent, message, kind string, manual bool) (string, string, error) {
	return a.deliverMessageToSubAgentWithMetadata(sub, message, kind, manual, nil)
}

func (a *MainAgent) deliverMessageToSubAgentWithMetadata(sub *SubAgent, message, kind string, manual bool, metadata *message.MailboxMetadata) (string, string, error) {
	return a.deliverMessageToSubAgentWithMetadataMode(sub, message, kind, manual, metadata, true)
}

func (a *MainAgent) deliverMessageToSubAgentWithMetadataMode(sub *SubAgent, message, kind string, manual bool, metadata *message.MailboxMetadata, trackReply bool) (string, string, error) {
	return a.deliverMessageToSubAgentWithMetadataModeAndAttempt(sub, message, kind, manual, metadata, trackReply, false)
}

func (a *MainAgent) deliverMessageToSubAgentWithNewAttempt(sub *SubAgent, message, kind string, metadata *message.MailboxMetadata) (string, string, error) {
	return a.deliverMessageToSubAgentWithMetadataModeAndAttempt(sub, message, kind, false, metadata, true, true)
}

func (a *MainAgent) deliverMessageToSubAgentWithMetadataModeAndAttempt(sub *SubAgent, message, kind string, manual bool, metadata *message.MailboxMetadata, trackReply, startNextAttempt bool) (string, string, error) {
	if sub == nil {
		return "", "", fmt.Errorf("missing worker")
	}
	prep, err := a.prepareSubAgentDelivery(sub, message, kind, manual, metadata, trackReply, startNextAttempt)
	if err != nil {
		return "", "", err
	}
	if prep.alreadyDelivered {
		return prep.status, prep.statusMessage, nil
	}
	defer prep.reservation.Cancel()

	// Drain owned child mailboxes before the manual message becomes visible so
	// the worker sees child reports first and its turn-start context drain
	// cannot race ahead of this routing. This must run outside sub.lifecycleMu
	// because routing re-enters the owner's lifecycle lock; parking stays
	// excluded because the outstanding reservation blocks canPark.
	if prep.drainOwned {
		a.drainOwnedSubAgentMailboxes(sub.instanceID)
	}
	if !prep.reservation.Commit() {
		if prep.needsResume {
			if !sub.rollbackState(SubAgentStateRunning, prep.previousState, prep.previousSummary) {
				a.releaseSubAgentSlot(sub)
				return "", "", fmt.Errorf("SubAgent %s cannot restore state %q", sub.instanceID, prep.previousState)
			}
			a.noteSubAgentStateTransition(sub, prep.previousState)
			a.releaseSubAgentSlot(sub)
		}
		return "", "", fmt.Errorf("SubAgent %s is shutting down; message not delivered", sub.instanceID)
	}
	if prep.replyRecord.MessageID != "" {
		a.applySubAgentMailboxReply(sub.instanceID, prep.replyRecord, prep.replyArtifact)
		a.emitToTUI(MailboxDeliveryResolvedEvent{MessageID: prep.replyRecord.MessageID})
	} else if prep.trackReply {
		sub.setReplyThread(prep.replyMessageID, "", prep.replyKind, prep.replySummary)
		if prep.replyArtifact.RelPath != "" {
			sub.setLastArtifact(prep.replyArtifact)
		}
	}
	if prep.needsResume {
		sub.armStartupWatchdog()
	}

	a.saveRecoverySnapshot()
	a.persistSubAgentMeta(sub)
	a.syncTaskRecordFromSub(sub, "")
	return prep.status, prep.statusMessage, nil
}

// subAgentMessageAlreadyDelivered is the delivery status message for a
// mailbox message the SubAgent already accepted in this runtime.
const subAgentMessageAlreadyDelivered = "message already delivered"

// prepareSubAgentDelivery performs the lifecycleMu-guarded half of a delivery:
// liveness check, optional new-attempt admission, slot acquisition, mailbox
// targeting, reply preparation, input reservation, ack persistence, and
// reactivation. On success the caller owns the returned reservation and must
// Commit or Cancel it.
func (a *MainAgent) prepareSubAgentDelivery(sub *SubAgent, message, kind string, manual bool, metadata *message.MailboxMetadata, trackReply, startNextAttempt bool) (*subAgentDeliveryPrep, error) {
	sub.lifecycleMu.Lock()
	defer sub.lifecycleMu.Unlock()
	if !a.subs.withSubAgent(sub.instanceID, func(current *SubAgent) bool { return current == sub }) {
		return nil, fmt.Errorf("SubAgent %s is no longer live; retry through task %s", sub.instanceID, sub.taskID)
	}
	if metadata != nil && sub.hasAcceptedMailbox(metadata.MessageID) {
		return &subAgentDeliveryPrep{
			alreadyDelivered: true,
			status:           "delivered",
			statusMessage:    subAgentMessageAlreadyDelivered,
		}, nil
	}
	if trackReply {
		if err := a.preflightMailboxReplyAck(mailboxTargetFromSub(sub), replyPreferredMailboxID(metadata)); err != nil {
			return nil, err
		}
	}
	if startNextAttempt {
		if err := a.beginNextTaskAttemptForLiveSub(sub); err != nil {
			return nil, err
		}
	}
	state := sub.State()
	// A terminal runtime must never be reactivated by a plain delivery. Only
	// the explicit new-attempt machinery (resetForAttempt plus the task-record
	// attempt bump, run before this point by sendMessageToSubAgentWithTrigger
	// and the resume paths) may prepare a settled runtime for reuse; any other
	// late or manual message reaching a settled worker is a resurrection of
	// the finished attempt, so it is refused here at the shared delivery gate.
	if isTerminalSubAgentState(state) {
		return nil, fmt.Errorf("task %s has already finished as %s; a follow-up must delegate the work again or start a new attempt", strings.TrimSpace(sub.taskID), state)
	}

	a.subAgentMailboxIDsMu.Lock()
	queuedOwned := len(a.ownedSubAgentMailboxes[sub.instanceID]) > 0 || len(a.ownedMailboxSpool[sub.instanceID]) > 0
	a.subAgentMailboxIDsMu.Unlock()
	// A retained parent-cancel result must reach a resumed owner before its
	// first request, including a targeted notify that is not a manual user
	// delivery. Manual delivery keeps draining the whole queue in FIFO order;
	// this narrow case drains only because a retained row is waiting.
	drainOwned := queuedOwned && (manual || a.ownedSubAgentMailboxHasRetained(sub.instanceID))

	prep := &subAgentDeliveryPrep{
		replyKind:       normalizeReplyKind(kind),
		needsResume:     state != SubAgentStateRunning,
		previousState:   state,
		previousSummary: sub.LastSummary(),
		drainOwned:      drainOwned,
		status:          "queued",
		statusMessage:   "message delivered to running worker",
		mailboxMetadata: metadata,
		trackReply:      trackReply,
	}
	payload := normalizeSubAgentMessage(kind, message)
	if manual {
		payload = message
	}

	if prep.needsResume {
		if err := a.acquireSubAgentSlot(sub); err != nil {
			return nil, err
		}
	}
	if manual {
		a.mailboxDeliveryPaused.Store(false)
	}

	var targetMailboxID string
	var targetMailbox *SubAgentMailboxMessage
	if trackReply {
		targetMailbox, targetMailboxID = a.takeOutstandingMailboxForSub(sub, replyPreferredMailboxID(metadata))
	}
	if targetMailbox != nil {
		if !a.ensureSubAgentMailboxPersisted(targetMailbox) {
			a.requeueSubAgentMailboxInMemory(*targetMailbox)
			if prep.needsResume {
				a.releaseSubAgentSlot(sub)
			}
			return nil, fmt.Errorf("persist target mailbox before reply acknowledgement")
		}
	}

	if targetMailboxID != "" {
		prep.replyRecord, prep.replyArtifact = a.prepareSubAgentMailboxReply(sub.instanceID, targetMailboxID, 0, message, prep.replyKind)
		if prep.replyArtifact.RelPath != "" && !manual {
			payload = fmt.Sprintf("[%s] Summary: %s\nDetailed instruction %s", prep.replyKind, truncateMailboxReplySummary(message), formatSubAgentArtifactRefCitation(sub, prep.replyArtifact))
		}
	} else if trackReply {
		prep.replyMessageID = a.nextSubAgentReplyMessageID(sub.instanceID)
		prep.replySummary = truncateMailboxReplySummary(message)
		if len(strings.TrimSpace(message)) > replyArtifactPayloadThreshold {
			artifactType := "execution_spec"
			replyArtifact, err := persistSubAgentArtifact(a.parentCtx, a.sessionDir, sub.instanceID, prep.replyMessageID, artifactType, "MainAgent follow-up", message)
			if err == nil && replyArtifact.RelPath != "" {
				prep.replyArtifact = replyArtifact
				if !manual {
					payload = fmt.Sprintf("[%s] Summary: %s\nDetailed instruction %s", prep.replyKind, truncateMailboxReplySummary(message), formatSubAgentArtifactRefCitation(sub, prep.replyArtifact))
				}
			}
		}
	}
	if prep.replyArtifact.RelPath != "" && !manual {
		updatedMetadata, metadataErr := mailboxMetadataWithArtifactRefs(prep.mailboxMetadata, prep.replyArtifact)
		if metadataErr != nil {
			if targetMailbox != nil {
				a.requeueSubAgentMailboxInMemory(*targetMailbox)
			}
			if prep.needsResume {
				a.releaseSubAgentSlot(sub)
			}
			return nil, fmt.Errorf("attach follow-up artifact metadata: %w", metadataErr)
		}
		prep.mailboxMetadata = updatedMetadata
	}
	prep.reservation = sub.reserveUserMessage(pendingUserMessage{Content: payload, FromUser: manual, DrainContextAppends: prep.drainOwned, Mailbox: prep.mailboxMetadata})
	if prep.reservation == nil {
		if targetMailbox != nil {
			a.requeueSubAgentMailboxInMemory(*targetMailbox)
		}
		if prep.needsResume {
			a.releaseSubAgentSlot(sub)
		}
		return nil, fmt.Errorf("SubAgent %s rejected the message during resume", sub.instanceID)
	}

	if prep.replyRecord.MessageID != "" {
		if err := a.appendSubAgentMailboxAck(prep.replyRecord); err != nil {
			prep.reservation.Cancel()
			if targetMailbox != nil {
				a.requeueSubAgentMailboxInMemory(*targetMailbox)
			}
			if prep.needsResume {
				a.releaseSubAgentSlot(sub)
			}
			return nil, fmt.Errorf("persist mailbox reply acknowledgement: %w", err)
		}
	}

	if prep.needsResume {
		a.markSubAgentReactivated(sub, message)
		prep.status = "resumed"
		prep.statusMessage = "message delivered and worker resumed"
	}
	return prep, nil
}

// taskAlreadySettled reports whether the task's current attempt has reached a
// terminal outcome, whether that outcome is recorded on the durable record, on
// the still-live runtime, or on both. Parking is what usually removes such a
// runtime, so any window before it — and any park that was refused — leaves a
// settled task with a live worker attached.
func taskAlreadySettled(record *DurableTaskRecord, sub *SubAgent) bool {
	if record != nil && isTerminalSubAgentState(SubAgentState(strings.TrimSpace(record.State))) {
		return true
	}
	return sub != nil && isTerminalSubAgentState(sub.State())
}

// beginNextTaskAttemptForLiveSub opens a new attempt on a task whose runtime is
// still live but whose current attempt already settled. A settlement is
// immutable per attempt: without the bump the worker's second completion is
// rejected as a conflicting settlement, terminalStatusAfterCommit pins the
// runtime back to the first outcome, and the owner receives the first attempt's
// summary and artifacts for work it asked to have redone. Parked tasks get the
// same treatment from rehydrateTaskAsActivationLeader; this is the live half of
// that rule.
func (a *MainAgent) beginNextTaskAttemptForLiveSub(sub *SubAgent) error {
	if a == nil || sub == nil {
		return nil
	}
	taskID := strings.TrimSpace(sub.taskID)
	if taskID == "" {
		return nil
	}
	a.subs.mu.RLock()
	settled := cloneDurableTaskRecord(a.subs.taskRecords[taskID])
	a.subs.mu.RUnlock()
	if taskAlreadySettled(settled, sub) {
		// A pending repair belongs to the attempt that is about to end, and its
		// transcript writes must be durable before the bump clears the pending
		// record and prunes the snapshot ref. The settle path takes
		// settlementJournalMu through the registry clear, so it has to run
		// before this function locks that journal.
		if err := sub.ensureCompletionRejectionSettled(); err != nil {
			return fmt.Errorf("settle pending Complete rejection before starting a new attempt for task %s: %w", taskID, err)
		}
	}
	a.settlementJournalMu.Lock()
	defer a.settlementJournalMu.Unlock()
	sessionDir := a.SessionDir()
	a.subs.mu.RLock()
	previous := cloneDurableTaskRecord(a.subs.taskRecords[taskID])
	a.subs.mu.RUnlock()
	if !taskAlreadySettled(previous, sub) {
		return nil
	}
	if previous != nil && previous.PendingRejection != nil {
		// The settle found nothing to carry or lost a race with a newer
		// pending. The bump would discard that unrepaired rejection, so keep
		// the settled attempt instead.
		return fmt.Errorf("task %s still has an unsettled Complete rejection; refusing to start a new attempt", taskID)
	}
	bumped := false
	var next *DurableTaskRecord
	if previous != nil {
		next = cloneDurableTaskRecord(previous)
		next.Attempt = previous.Attempt + 1
		next.LatestSettlement = nil
		next.SettlementDurable = false
		next.LastCompletion = nil
		next.completedBeforeClarificationCancel = false
		next.ClosedReason = ""
		next.State = string(SubAgentStateIdle)
		next.ResumePolicy = durableTaskResumePolicy(SubAgentStateIdle)
		next.PendingJobIDs = nil
		next.LifecycleRevision = previous.LifecycleRevision + 1
		next.LastUpdatedTurn = a.explicitUserTurnCount.Load()
		next.UpdatedAt = time.Now()
		// A new attempt starts with a fresh Complete repair budget; the
		// previous attempt's rejection snapshots are no longer actionable.
		next.CompletionRecoveryCount = 0
		next.PendingRejection = nil
		next.LastArtifactRefs = pruneCompletionRejectionRefs(next.LastArtifactRefs)
		// Persist before publishing: a failed write must not leave memory
		// claiming an attempt the journal never saw.
		if err := a.persistTaskRegistryRecord(sessionDir, taskID, next); err != nil {
			return fmt.Errorf("persist new attempt for task %s: %w", taskID, err)
		}
		a.subs.mu.Lock()
		if current := a.subs.taskRecords[taskID]; current != nil && current.Attempt != previous.Attempt {
			a.subs.mu.Unlock()
			return fmt.Errorf("task %s attempt changed while starting a new one", taskID)
		}
		a.subs.taskRecords[taskID] = next
		a.subs.mu.Unlock()
		bumped = true
	}
	// A runtime left in a terminal state can never accept a turn again
	// (canStartUserTurn requires Running), so the fresh attempt starts from the
	// same idle state a rehydrated one does.
	if isTerminalSubAgentState(sub.State()) {
		if !sub.resetForAttempt(sub.LastSummary()) {
			return fmt.Errorf("SubAgent %s cannot prepare terminal runtime for reuse", sub.instanceID)
		}
		a.noteSubAgentStateTransition(sub, SubAgentStateIdle)
	}
	if bumped {
		sub.setAttempt(next.Attempt)
		sub.resetCompletionRecovery()
		// The new attempt is durably committed and the runtime is ready for it:
		// announce the attempt start like a fresh admission.
		a.fireTaskStartHook(sessionDir, next, false)
	}
	return nil
}

func (a *MainAgent) getOrRehydrateTask(record *DurableTaskRecord) (*SubAgent, string, bool, error) {
	return a.activateTask(record, "")
}

func (a *MainAgent) getOrRehydrateTaskForTrigger(record *DurableTaskRecord, trigger taskResumeTrigger) (*SubAgent, string, bool, error) {
	return a.activateTask(record, trigger)
}

func (a *MainAgent) activateTask(record *DurableTaskRecord, trigger taskResumeTrigger) (*SubAgent, string, bool, error) {
	finish, err := a.beginSessionStructural(a.parentCtx, false)
	if err != nil {
		return nil, "", false, err
	}
	defer finish()
	if record == nil {
		return nil, "", false, fmt.Errorf("missing task record")
	}
	if record.ExternalSession != nil {
		return nil, "", false, fmt.Errorf("external tasks require the external worker resume path")
	}
	if a.shuttingDown.Load() || a.admissionPaused.Load() {
		return nil, "", false, fmt.Errorf("cannot reactivate task during shutdown or session transition")
	}
	admissionEpoch := a.admissionEpoch.Load()
	taskID := strings.TrimSpace(record.TaskID)
	if taskID == "" {
		return nil, "", false, fmt.Errorf("missing task ID")
	}
	for {
		if rt, activation, leader := a.subs.beginTaskActivation(taskID); rt != nil {
			return asSubAgent(rt), "", false, nil
		} else if !leader {
			select {
			case <-activation.done:
				// The slot was held only to record an owner message in the
				// parked transcript; the task is still parked, so activate it.
				if errors.Is(activation.err, errTaskActivationYielded) {
					continue
				}
				return asSubAgent(activation.runtime), activation.previousAgentID, false, activation.err
			case <-a.parentCtx.Done():
				return nil, "", false, a.parentCtx.Err()
			}
		} else {
			return a.rehydrateTaskAsActivationLeader(record, activation, admissionEpoch, trigger)
		}
	}
}

func (a *MainAgent) rehydrateTask(record *DurableTaskRecord) (*SubAgent, string, error) {
	sub, previousAgentID, _, err := a.getOrRehydrateTask(record)
	return sub, previousAgentID, err
}

func (a *MainAgent) rehydrateTaskAsActivationLeader(record *DurableTaskRecord, activation *subAgentActivation, admissionEpoch uint64, trigger taskResumeTrigger) (sub *SubAgent, previousAgentID string, rehydrated bool, err error) {
	taskID := strings.TrimSpace(record.TaskID)
	defer func() {
		a.subs.completeTaskActivation(taskID, activation, sub, previousAgentID, err)
	}()
	if roleErr := a.validateWorkflowTaskRole(record); roleErr != nil {
		return nil, "", false, roleErr
	}
	a.recoverySnapshotMu.Lock()
	strictWorkDir := a.pause.checkpoint != nil
	a.recoverySnapshotMu.Unlock()
	var savedWorkDir WorkDirState
	if strictWorkDir {
		savedWorkDir, err = a.restorePausedTaskWorkDir(a.parentCtx, a.sessionDir, record)
		if err != nil {
			return nil, "", false, err
		}
	}
	// The revived worker's file access comes from its role's permission rules;
	// the durable record carries no per-task write-boundary declaration.
	agentDef, err := a.resolveAgentDef(record.AgentDefName)
	if err != nil {
		return nil, "", false, err
	}
	if a.llmFactory == nil {
		return nil, "", false, fmt.Errorf("LLM client factory not configured; call SetLLMFactory before rehydrating SubAgents")
	}
	manager := a.recoveryManager()
	msgs, err := loadTaskHistoryMessages(manager, record, loadToolActivityStarted(manager))
	if err != nil {
		return nil, "", false, fmt.Errorf("load task history for %s: %w", record.TaskID, err)
	}

	msgs, err = restoreNativeTranscript(manager, a.sessionDir, record.TaskID, record.LatestInstanceID, msgs)
	if err != nil {
		return nil, "", false, fmt.Errorf("restore native task receipts: %w", err)
	}

	a.subs.mu.RLock()
	restoredBaseRecord := cloneDurableTaskRecord(a.subs.taskRecords[taskID])
	a.subs.mu.RUnlock()
	if restoredBaseRecord == nil {
		restoredBaseRecord = cloneDurableTaskRecord(record)
	}
	var restoredRejection *completionRejectionContext
	terminalAttempt := isTerminalSubAgentState(SubAgentState(strings.TrimSpace(restoredBaseRecord.State)))
	if restoredBaseRecord.PendingRejection != nil {
		// A pending repair means a crash landed between the durable record and
		// its transcript writes, or between those writes and the clear. Repair
		// the owning instance log, verify a compaction archive when the call is
		// gone, and clear the pending record before the runtime starts. A
		// terminal attempt needs the same settle before its bookkeeping (which
		// clears the pending and prunes the snapshot ref) may run, but its
		// rejection belongs to the attempt being closed: the context must not
		// be installed on the next attempt.
		msgs, restoredRejection, err = a.reconcilePendingCompletionRejectionOnRestore(manager, msgs, restoredBaseRecord)
		if err != nil {
			return nil, "", false, fmt.Errorf("restore pending Complete rejection: %w", err)
		}
		if terminalAttempt {
			restoredRejection = nil
		}
	} else if !terminalAttempt {
		if ref, ok := lastCompletionRejectionRef(restoredBaseRecord.LastArtifactRefs); ok {
			// The rejection already reached the transcript; this context is for
			// a later terminal failure report. Unreadable evidence is withheld
			// instead of being rendered as a trusted rejection reason.
			restoredRejection, err = loadCompletionRejectionContext(a.sessionDir, restoredBaseRecord.TaskID, restoredBaseRecord.Attempt, ref)
			if err != nil {
				log.Warnf("ignoring unreadable restored Complete rejection task_id=%v error=%v", restoredBaseRecord.TaskID, err)
				restoredRejection = nil
			}
		}
	}

	selectedModelPool := selectedTaskModelPool(record, agentDef)
	clientModelPool := strings.TrimSpace(record.ModelPool)
	if clientModelPool == "" {
		clientModelPool = selectedModelPool
	}
	models, err := a.taskModels(agentDef, clientModelPool)
	if err != nil {
		return nil, "", false, err
	}
	subLLMClient, err := a.llmFactory("", models, agentDef.Variant)
	if err != nil {
		return nil, "", false, modelPoolInitError(agentDef.Name, clientModelPool, err)
	}
	clientCommitted := false
	defer func() {
		if !clientCommitted {
			subLLMClient.Close()
		}
	}()
	a.applyServiceTierToClient(subLLMClient)
	var extraMCPTools []tools.Tool
	if len(agentDef.MCP) > 0 {
		extraMCPTools, err = a.getOrCreateAgentMCP(agentDef.Name, agentDef.MCP)
		if err != nil {
			return nil, "", false, err
		}
	}
	instanceID := NextInstanceID(agentDef.Name)
	ctx, cancel := context.WithCancel(a.parentCtx)
	subCfg := a.baseSubAgentConfig(agentDef, instanceID, subLLMClient, ctx, cancel, extraMCPTools)
	subCfg.TaskID = record.TaskID
	subCfg.TaskDesc = record.TaskDesc
	subCfg.PlanTaskRef = record.PlanTaskRef
	subCfg.SemanticKey = record.SemanticTaskKey
	subCfg.ModelPool = record.ModelPool
	subCfg.SelectedModelPool = selectedModelPool
	if len(record.ResultSchema) > 0 {
		// The contract is recompiled from its canonical bytes so a restored
		// worker validates exactly what it was admitted with. Uncompilable
		// bytes mean the record was damaged outside the tool chain; dropping
		// the contract is honest (nothing can enforce it) but must be loud,
		// because the task then keeps running without its declared contract.
		schema, canonical, err := tools.CompileResultSchema(record.ResultSchema)
		if err != nil {
			log.Warnf("dropping unreadable result contract task_id=%v error=%v", record.TaskID, err)
		} else {
			subCfg.ResultSchema = schema
			subCfg.ResultSchemaJSON = canonical
		}
	}
	subCfg.OwnerAgentID = record.OwnerAgentID
	subCfg.OwnerTaskID = record.OwnerTaskID
	subCfg.Depth = record.Depth
	subCfg.JoinToOwner = record.JoinToOwner
	subCfg.CompletionRecoveryCount = record.CompletionRecoveryCount
	// A resumed task continues in the directory its last instance was working
	// in. A chord-managed worktree comes back with its identity so the worker's
	// environment block and completion report still name it; a plain directory
	// inside this repository (the main checkout, or a subdirectory of it) comes
	// back as a directory. Paused sessions require the durable binding checked
	// above; ordinary history retains best-effort directory recovery.
	if strictWorkDir {
		subCfg.WorkDir = savedWorkDir.Path
		subCfg.WorkDirState = savedWorkDir
	} else if meta, metaErr := loadSubAgentMeta(a.sessionDir, record.LatestInstanceID); metaErr != nil {
		log.Warnf("load subagent meta for workdir failed instance=%v error=%v", record.LatestInstanceID, metaErr)
	} else if meta != nil {
		if info := a.resolveRestoredWorktree(ctx, meta.WorkDir); info != nil {
			subCfg.WorkDir = info.Path
			// Resume in the recorded checkout with its identity intact: the
			// worker's environment block, completion report, and worktree
			// current-marking all read this binding.
			subCfg.WorkDirState = WorkDirState{
				Path:       info.Path,
				WorktreeID: info.Name,
				Branch:     info.Branch,
				BaseSHA:    info.BaseSHA,
			}
		} else if dir, ok := a.restoredPlainWorkDir(meta.WorkDir); ok {
			subCfg.WorkDir = dir
		}
	}
	// A resumed worker reads its checkout's instructions for the same reason a
	// fresh spawn does: it is not the checkout its parent's snapshot describes.
	sub = NewSubAgent(subCfg)
	sub.RestoreMessages(msgs)
	if restoredRejection != nil {
		sub.setCompletionRejection(restoredRejection)
	}
	if record.Usage != nil {
		// The task's usage count spans attempts: the fresh runtime's context
		// manager starts empty, so restore the counts the record already
		// persisted before this attempt reports more.
		sub.ctxMgr.RestoreStats(record.Usage.Tokens)
	}
	sub.ctxMgr.RestoreContextReading(record.ContextReading)
	// Durable pressure-notice rows after the newest checkpoint already told
	// the model what the runtime now would re-tell: rebuild the delivery
	// marks from the transcript so a restored worker does not re-notice.
	sub.restoreContextNoticeState(msgs)
	var restoredInputs []pendingUserMessage
	for _, input := range a.PendingSessionInputs() {
		if input.OwnerTaskID == record.TaskID {
			restoredInputs = append(restoredInputs, restorePauseInput(input))
		}
	}
	if len(restoredInputs) > 0 {
		sub.RestorePauseInputs(restoredInputs)
	}
	state := SubAgentState(strings.TrimSpace(record.State))
	if state == "" || state == SubAgentStateRunning || isTerminalSubAgentState(state) {
		// A terminal record only reaches rehydration through a resume trigger
		// that already authorized a new attempt (see allowsRehydrate), and the
		// attempt bookkeeping below clears the previous settlement. Carrying the
		// terminal state into the fresh runtime would leave a worker that can
		// never accept work.
		state = SubAgentStateIdle
	}
	sub.restoreState(state, strings.TrimSpace(record.LastSummary))
	if record.PendingCompletion != nil {
		sub.setPendingCompleteIntent(&AgentResult{Summary: record.PendingCompletion.Summary, Envelope: record.PendingCompletion})
	}
	if record.LastMailboxID != "" {
		sub.setLastMailboxID(record.LastMailboxID)
	}
	if record.LastReplyMessageID != "" || record.LastReplySummary != "" {
		sub.setReplyThread(record.LastReplyMessageID, record.LastReplyToMailboxID, record.LastReplyKind, record.LastReplySummary)
	}
	if len(record.LastArtifactRefs) > 0 {
		sub.setLastArtifact(record.LastArtifactRefs[0])
	}
	sub.persistenceHealth.restore(record.Persistence)
	admissionStartedAt := time.Now()
	a.admissionMu.Lock()
	a.orchestrationMetrics.recordAdmissionWait(time.Since(admissionStartedAt))
	if a.shuttingDown.Load() || a.admissionPaused.Load() || a.admissionEpoch.Load() != admissionEpoch {
		a.admissionMu.Unlock()
		cancel()
		return nil, "", false, fmt.Errorf("task reactivation invalidated by session or lifecycle change")
	}
	if err := a.acquireSubAgentSlotWithBypass(sub, trigger == taskResumeByDescendantMailbox); err != nil {
		a.admissionMu.Unlock()
		cancel()
		return nil, "", false, err
	}
	previousAgentID = strings.TrimSpace(record.LatestInstanceID)
	a.subs.mu.Lock()
	if a.subs.activations[taskID] != activation || activation.cancelled {
		live := a.subs.subAgentByTaskIDLocked(taskID)
		a.subs.mu.Unlock()
		a.releaseSubAgentSlot(sub)
		a.admissionMu.Unlock()
		cancel()
		if live == nil {
			return nil, "", false, fmt.Errorf("task %s activation was superseded", taskID)
		}
		return live, "", false, nil
	}
	registrationSessionDir := a.sessionDir
	// The caller's record may be a stale snapshot: the WaitingOwner expiry sweep
	// or a cascade cancel can settle this task between that snapshot and this
	// point, and deciding the attempt from the snapshot would resurrect an
	// attempt that already has a terminal settlement — its real completion
	// could then never be recorded. Decide from the current record instead.
	currentRecord := a.subs.taskRecords[taskID]
	baseRecord := currentRecord
	if baseRecord == nil {
		baseRecord = record
	}
	triggerAttemptChanged := currentRecord == nil || baseRecord.Attempt != record.Attempt
	triggerAllowed := currentRecord != nil && baseRecord.allowsRehydrate(trigger)
	if trigger != "" && (triggerAttemptChanged || !triggerAllowed) {
		a.subs.mu.Unlock()
		a.releaseSubAgentSlot(sub)
		a.admissionMu.Unlock()
		cancel()
		if triggerAttemptChanged {
			return nil, "", false, fmt.Errorf("task %s attempt changed while reactivating", taskID)
		}
		if trigger == taskResumeByDescendantMailbox {
			return nil, "", false, fmt.Errorf("task %s no longer accepts a descendant wake", taskID)
		}
		return nil, "", false, fmt.Errorf("task %s no longer accepts a targeted notification", taskID)
	}
	baseAttempt := baseRecord.Attempt
	baseWasTerminal := isTerminalSubAgentState(SubAgentState(strings.TrimSpace(baseRecord.State)))
	rehydratedRecord := buildTaskRecordFromSub(sub, a.subs.taskRecords[taskID], "", a.explicitUserTurnCount.Load(), time.Now())
	if baseWasTerminal {
		rehydratedRecord.Attempt = baseRecord.Attempt + 1
		rehydratedRecord.LatestSettlement = nil
		rehydratedRecord.SettlementDurable = false
		rehydratedRecord.LastCompletion = nil
		rehydratedRecord.completedBeforeClarificationCancel = false
		// A new attempt starts with a fresh Complete repair budget; the
		// previous attempt's rejection snapshots are no longer actionable.
		rehydratedRecord.CompletionRecoveryCount = 0
		rehydratedRecord.PendingRejection = nil
		rehydratedRecord.LastArtifactRefs = pruneCompletionRejectionRefs(rehydratedRecord.LastArtifactRefs)
	}
	sub.setAttempt(rehydratedRecord.Attempt)
	a.subs.mu.Unlock()
	if baseWasTerminal {
		sub.resetCompletionRecovery()
	}
	if a.rehydrateCommitHook != nil {
		a.rehydrateCommitHook()
	}
	persistErr := a.persistSubAgentRegistration(registrationSessionDir, sub, rehydratedRecord)
	if persistErr != nil {
		_ = os.Remove(subAgentMetaPath(registrationSessionDir, sub.instanceID))
		a.releaseSubAgentSlot(sub)
		a.admissionMu.Unlock()
		cancel()
		return nil, "", false, fmt.Errorf("persist rehydrated durable task registration: %w", persistErr)
	}
	a.subAgentMailboxIDsMu.Lock()
	a.subs.mu.Lock()
	// Re-check the record at the commit point: the sweep or a cascade cancel
	// may have settled this attempt while the registration was being persisted.
	// Publishing the runtime then would overwrite a terminal record whose
	// settlement already exists, so back off and let the caller retry — the
	// retry sees the terminal record and starts a fresh attempt.
	currentRecord = a.subs.taskRecords[taskID]
	settledDuringRehydrate := false
	if !baseWasTerminal && currentRecord != nil &&
		isTerminalSubAgentState(SubAgentState(strings.TrimSpace(currentRecord.State))) {
		settledDuringRehydrate = true
	}
	triggerAttemptChanged = currentRecord == nil || currentRecord.Attempt != baseAttempt
	triggerInvalidated := trigger != "" && (triggerAttemptChanged || !currentRecord.allowsRehydrate(trigger))
	if a.subs.activations[taskID] != activation || activation.cancelled || a.subs.subAgentByTaskIDLocked(taskID) != nil || settledDuringRehydrate || triggerInvalidated {
		live := a.subs.subAgentByTaskIDLocked(taskID)
		restoreRecord := record
		if settledDuringRehydrate || triggerInvalidated {
			restoreRecord = cloneDurableTaskRecord(currentRecord)
		}
		a.subs.mu.Unlock()
		a.subAgentMailboxIDsMu.Unlock()
		_ = os.Remove(subAgentMetaPath(registrationSessionDir, sub.instanceID))
		if restoreRecord != nil {
			_ = a.persistTaskRegistryRecord(registrationSessionDir, taskID, restoreRecord)
		}
		a.releaseSubAgentSlot(sub)
		a.admissionMu.Unlock()
		cancel()
		if live != nil {
			return live, "", false, nil
		}
		if settledDuringRehydrate {
			return nil, "", false, fmt.Errorf("task %s settled as %s while reactivating; retry to start a new attempt", taskID, restoreRecord.State)
		}
		if triggerInvalidated {
			if triggerAttemptChanged {
				return nil, "", false, fmt.Errorf("task %s attempt changed while reactivating", taskID)
			}
			if trigger == taskResumeByDescendantMailbox {
				return nil, "", false, fmt.Errorf("task %s no longer accepts a descendant wake", taskID)
			}
			return nil, "", false, fmt.Errorf("task %s no longer accepts a targeted notification", taskID)
		}
		return nil, "", false, fmt.Errorf("task %s activation was superseded after persistence", taskID)
	}
	rehydratedRecord = a.reconcileRehydratedSubAgentModelPoolLocked(sub, rehydratedRecord)
	a.publishSubAgentLocked(sub, taskID, rehydratedRecord)
	a.migrateSubAgentOwnerIdentityLocked(previousAgentID, sub.instanceID)
	a.subs.mu.Unlock()
	a.subAgentMailboxIDsMu.Unlock()
	a.persistSubAgentRecoverySnapshot(sub, taskID)
	clientCommitted = true
	if baseWasTerminal {
		a.fireTaskStartHook(registrationSessionDir, rehydratedRecord, false)
	}
	a.focusedTaskMu.RLock()
	focusedTaskID := a.focusedTaskID
	a.focusedTaskMu.RUnlock()
	if focusedTaskID == sub.taskID {
		a.focusedAgent.Store(sub)
	}
	sub.startRunLoop()
	a.emitToTUI(AgentStartedEvent{
		AgentID:         sub.instanceID,
		PreviousAgentID: previousAgentID,
		TaskID:          sub.taskID,
		AgentType:       sub.agentDefName,
		Description:     sub.taskDesc,
		ParentAgentID:   controlPlaneAgentID(sub.OwnerAgentID()),
		ParentTaskID:    sub.OwnerTaskID(),
	})
	a.orchestrationMetrics.recordRehydrate(taskID, time.Now())
	a.subs.completeTaskActivation(taskID, activation, sub, previousAgentID, nil)
	a.admissionMu.Unlock()
	if a.rehydratePublishedHook != nil {
		a.rehydratePublishedHook()
	}
	return sub, previousAgentID, true, nil
}

func (a *MainAgent) stopSubAgentNow(callerAgentID, callerTaskID, taskID, reason string) (tools.TaskHandle, error) {
	taskID = strings.TrimSpace(taskID)
	reason = strings.TrimSpace(reason)
	if taskID == "" {
		return tools.TaskHandle{}, fmt.Errorf("task_id is required")
	}
	if _, err := a.canCallerControlTask(callerAgentID, callerTaskID, taskID); err != nil {
		return tools.TaskHandle{}, err
	}
	reasonText := blankToDefault(reason, "stopped by main agent")
	// Close the turn-admission gate before any step that can block. Stopping
	// the task-tree jobs waits on process teardown and cancelling descendants
	// recurses into their own stop, so a message already queued for this task
	// would otherwise start a fresh turn while the cancellation is in flight.
	// The same gate refuses a late completion, which keeps the accepted
	// cancellation authoritative instead of letting it be rewritten.
	worker, _ := a.subs.runtimeByTaskID(taskID).(*externalWorker)
	if worker != nil {
		a.handleSubAgentCloseRequestedEvent(Event{
			Type:     EventSubAgentCloseRequested,
			SourceID: worker.instanceID,
			Payload: &SubAgentCloseRequestedPayload{
				Reason:       reasonText,
				ClosedReason: "stopped by main agent",
				FinalState:   SubAgentStateCancelled,
			},
		})
	} else if live := a.subAgentByTaskID(taskID); live != nil && !isTerminalSubAgentState(live.State()) {
		live.requestStop()
	}
	stoppedJobs, cancellation := a.stopTaskTreeJobs(taskID, reasonText)
	defer cancellation.Release()
	if worker != nil {
		cascadeFailures := a.cancelDescendantTasks(worker.instanceID, worker.taskID)
		a.emitActivity(worker.instanceID, ActivityIdle, "")
		a.saveRecoverySnapshot()
		return tools.TaskHandle{
			Status:  "cancelled",
			TaskID:  worker.taskID,
			AgentID: worker.instanceID,
			Message: appendCascadeFailures(withStoppedJobsSummary("worker stopped", stoppedJobs), cascadeFailures),
		}, nil
	}
	sub := a.subAgentByTaskID(taskID)
	if sub == nil {
		record := a.taskRecordByTaskID(taskID)
		if record != nil && record.RuntimeParked {
			cascadeFailures := a.cancelDescendantTasks(record.LatestInstanceID, taskID)
			reasonText := blankToDefault(reason, "stopped by main agent")
			outcome := a.settleDetachedTerminalTask(taskID, SubAgentStateCancelled, reasonText, reasonText)
			if outcome == "" {
				// Settle bails for two distinct reasons: the record vanished, or
				// its attempt changed inside the settlement window (the task was
				// revived concurrently). Only the former means "disappeared".
				if current := a.taskRecordByTaskID(taskID); current != nil {
					return tools.TaskHandle{}, fmt.Errorf("task %s changed while stopping parked worker; retry the stop", taskID)
				}
				return tools.TaskHandle{}, fmt.Errorf("task %s disappeared while stopping parked worker", taskID)
			}
			handleMessage := "parked worker stopped"
			eventMessage := blankToDefault(reason, "Stopped by MainAgent")
			if outcome != SubAgentStateCancelled {
				handleMessage = fmt.Sprintf("parked worker already %s", outcome)
				if current := a.taskRecordByTaskID(taskID); current != nil {
					eventMessage = blankToDefault(current.LastSummary, handleMessage)
				} else {
					eventMessage = handleMessage
				}
			}
			a.emitToTUI(AgentStatusEvent{AgentID: record.LatestInstanceID, Status: string(outcome), Message: eventMessage})
			return tools.TaskHandle{Status: string(outcome), TaskID: taskID, AgentID: record.LatestInstanceID, Message: appendCascadeFailures(withStoppedJobsSummary(handleMessage, stoppedJobs), cascadeFailures)}, nil
		}
		return tools.TaskHandle{}, fmt.Errorf("unknown task_id %q; cannot stop a missing worker", taskID)
	}

	state := sub.State()
	if isTerminalSubAgentState(state) {
		// A cancel is a request with a precondition: it only applies to a task
		// that has not settled. Committing here would rewrite a real completion
		// (and its report) into a cancel, so report the actual outcome instead.
		if state == SubAgentStateCancelled {
			a.appendSubAgentCancellationNotice(sub.instanceID, sub.taskID, 0)
		}
		return tools.TaskHandle{
			Status:  string(state),
			TaskID:  sub.taskID,
			AgentID: sub.instanceID,
			Message: withStoppedJobsSummary(fmt.Sprintf("worker already %s", state), stoppedJobs),
		}, nil
	}
	if reason == "" {
		reason = "Stopped by MainAgent"
	}

	cascadeFailures := a.cancelDescendantTasks(sub.instanceID, sub.taskID)

	// The turn-admission gate was closed before the job-tree stop above;
	// drop what the task can no longer read. turn.Cancel() wakes the run loop
	// synchronously, so a message already sitting in inputCh must not survive
	// into the settlement.
	if dropped := sub.drainStoppedUserInput(); dropped > 0 {
		log.Warnf("dropping messages queued for a cancelled SubAgent agent_id=%v task_id=%v dropped=%v", sub.instanceID, sub.taskID, dropped)
		a.noteCancellationDroppedInputs(sub.taskID, dropped)
	}

	// Cancel synchronously for deterministic shutdown and tests.
	sub.cancelCurrentTurnFromLoop()
	a.releaseSubAgentSlot(sub)
	a.emitActivity(sub.instanceID, ActivityIdle, "")
	a.emitToTUI(ToastEvent{
		Message: reason,
		Level:   "warn",
		AgentID: sub.instanceID,
	})
	a.handleSubAgentCloseRequestedEvent(Event{
		Type:     EventSubAgentCloseRequested,
		SourceID: sub.instanceID,
		Payload: &SubAgentCloseRequestedPayload{
			Reason:       reason,
			ClosedReason: "stopped by main agent",
			FinalState:   SubAgentStateCancelled,
		},
	})
	a.saveRecoverySnapshot()

	// Report the committed outcome rather than the requested one: a completion
	// that landed concurrently wins, and announcing a cancel for it would
	// contradict the record the owner reads.
	status := SubAgentStateCancelled
	message := appendCascadeFailures("worker stopped", cascadeFailures)
	if record := a.taskRecordByTaskID(sub.taskID); record != nil {
		if committed := SubAgentState(strings.TrimSpace(record.State)); isTerminalSubAgentState(committed) && committed != SubAgentStateCancelled {
			status = committed
			message = appendCascadeFailures(fmt.Sprintf("worker already %s", committed), cascadeFailures)
		}
	}
	return tools.TaskHandle{
		Status:  string(status),
		TaskID:  sub.taskID,
		AgentID: sub.instanceID,
		Message: withStoppedJobsSummary(message, stoppedJobs),
	}, nil
}

// noteCancellationDroppedInputs records how many messages a cancel discarded so
// the cancellation notice can tell the owner they were never read. It must run
// before the terminal commit: the notice is appended from the committed record,
// and a later write would never reach it.
func (a *MainAgent) noteCancellationDroppedInputs(taskID string, dropped int) {
	if a == nil || dropped <= 0 {
		return
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return
	}
	a.subs.mu.Lock()
	if rec := a.subs.taskRecords[taskID]; rec != nil && rec.CancellationDroppedInputs < dropped {
		rec.CancellationDroppedInputs = dropped
	}
	a.subs.mu.Unlock()
}

// stopTaskTreeJobs stops every background job owned by taskID or one of its
// descendants. A parent cancel is the only SubAgent lifecycle path that stops
// jobs: the task did not kill them itself, so the parent is taking ownership of
// the cleanup. Results stay durable (retain=true) for the task's later
// activation; they must not wake the cancelled task. Attempts are registered
// before the scan so a concurrent start is either caught by the scan or
// rejected until the task-tree stop releases its lease.
func (a *MainAgent) stopTaskTreeJobs(taskID, reason string) (int, *tools.TaskTreeCancellation) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return 0, nil
	}
	targetAttempt := uint64(0)
	if record := a.taskRecordByTaskID(taskID); record != nil {
		targetAttempt = record.Attempt
	}
	if sub := a.subAgentByTaskID(taskID); sub != nil && sub.Attempt() > targetAttempt {
		targetAttempt = sub.Attempt()
	}
	if targetAttempt == 0 {
		return 0, nil
	}
	return tools.StopAllJobsForTaskTree(a.taskTreeAttempts(taskID, targetAttempt), reason, true)
}

// taskTreeAttempts returns the durable attempts of taskID and every descendant
// still present in the registry, including terminal records whose jobs may
// outlive the runtime that started them. The job scan also matches stale
// attempts by TaskID, so an old orphan is stopped even though only the current
// attempt is registered for the cancellation flow.
func (a *MainAgent) taskTreeAttempts(taskID string, targetAttempt uint64) []tools.TaskAttempt {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil
	}
	a.subs.mu.RLock()
	defer a.subs.mu.RUnlock()
	records := a.subs.taskRecords
	children := make(map[string][]string, len(records))
	for _, rec := range records {
		if rec == nil {
			continue
		}
		owner := strings.TrimSpace(rec.OwnerTaskID)
		child := strings.TrimSpace(rec.TaskID)
		if owner != "" && child != "" {
			children[owner] = append(children[owner], child)
		}
	}
	attempts := make(map[tools.TaskAttempt]struct{})
	sessionDir := a.SessionDir()
	add := func(id string, attempt uint64) {
		id = strings.TrimSpace(id)
		if id == "" || attempt == 0 {
			return
		}
		attempts[tools.TaskAttempt{TaskID: id, Attempt: attempt, SessionDir: sessionDir}] = struct{}{}
	}
	add(taskID, targetAttempt)
	seen := make(map[string]struct{})
	var walk func(string)
	walk = func(id string) {
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		if rec := records[id]; rec != nil {
			add(id, rec.Attempt)
		}
		for _, child := range children[id] {
			walk(child)
		}
	}
	walk(taskID)
	out := make([]tools.TaskAttempt, 0, len(attempts))
	for attempt := range attempts {
		out = append(out, attempt)
	}
	slices.SortFunc(out, func(x, y tools.TaskAttempt) int {
		if c := strings.Compare(x.TaskID, y.TaskID); c != 0 {
			return c
		}
		switch {
		case x.Attempt < y.Attempt:
			return -1
		case x.Attempt > y.Attempt:
			return 1
		default:
			return 0
		}
	})
	return out
}

func withStoppedJobsSummary(message string, stopped int) string {
	if stopped <= 0 {
		return message
	}
	return fmt.Sprintf("%s; stopped %d background job(s)", message, stopped)
}

// cancelDescendantTasks cancels every direct child of ownerTaskID and returns a
// description of the ones that could not be cancelled.
//
// A failed child must not abort the ancestor's own cancellation: doing so left
// the subtree half-cancelled with no compensation and no retry, and reported
// only the first failure. The ancestor is stopped regardless and the residue is
// surfaced on the handle so the caller can retry those task IDs explicitly.
func (a *MainAgent) cancelDescendantTasks(ownerAgentID, ownerTaskID string) []string {
	ownerTaskID = strings.TrimSpace(ownerTaskID)
	if ownerTaskID == "" {
		return nil
	}
	var failures []string
	for _, childTaskID := range a.directChildTaskIDs(ownerTaskID) {
		if childTaskID == "" || childTaskID == ownerTaskID {
			continue
		}
		if _, err := a.stopSubAgentNow(ownerAgentID, ownerTaskID, childTaskID, fmt.Sprintf("cancelled because ancestor task %s was stopped", ownerTaskID)); err != nil {
			failures = append(failures, fmt.Sprintf("%s (%v)", childTaskID, err))
			log.Warnf("cascade cancel failed for child task owner_task_id=%v child_task_id=%v error=%v", ownerTaskID, childTaskID, err)
		}
	}
	return failures
}

func appendCascadeFailures(message string, failures []string) string {
	if len(failures) == 0 {
		return message
	}
	return fmt.Sprintf("%s; %d child task(s) still need an explicit cancel: %s", message, len(failures), strings.Join(failures, ", "))
}

func (a *MainAgent) NotifySubAgent(ctx context.Context, taskID, message, kind string) (tools.TaskHandle, error) {
	return a.notifySubAgent(ctx, taskID, message, kind, false)
}

func (a *MainAgent) notifySubAgent(ctx context.Context, taskID, message, kind string, noWake bool) (tools.TaskHandle, error) {
	if ctx == nil {
		ctx = a.parentCtx
		if ctx == nil {
			ctx = context.Background()
		}
	}
	callerAgentID := strings.TrimSpace(tools.AgentIDFromContext(ctx))
	callerTaskID := strings.TrimSpace(tools.TaskIDFromContext(ctx))
	if callerAgentID == strings.TrimSpace(a.instanceID) {
		callerAgentID = ""
	}
	if !a.started.Load() {
		if noWake {
			return a.sendMessageToSubAgentWithoutWake(callerAgentID, callerTaskID, taskID, message, kind)
		}
		return a.sendMessageToSubAgentNow(callerAgentID, callerTaskID, taskID, message, kind)
	}
	reply := make(chan subAgentControlResult, 1)
	a.sendEvent(Event{
		Type: EventSubAgentSendMessage,
		Payload: &SubAgentSendMessagePayload{
			Ctx:           ctx,
			CallerAgentID: callerAgentID,
			CallerTaskID:  callerTaskID,
			TaskID:        taskID,
			Message:       message,
			Kind:          kind,
			NoWake:        noWake,
			Reply:         reply,
		},
	})
	select {
	case result := <-reply:
		return result.Handle, result.Err
	case <-ctx.Done():
		return tools.TaskHandle{}, ctx.Err()
	case <-a.parentCtx.Done():
		return tools.TaskHandle{}, a.parentCtx.Err()
	}
}

func (a *MainAgent) CancelSubAgent(ctx context.Context, taskID, reason string) (tools.TaskHandle, error) {
	if ctx == nil {
		ctx = a.parentCtx
		if ctx == nil {
			ctx = context.Background()
		}
	}
	callerAgentID := strings.TrimSpace(tools.AgentIDFromContext(ctx))
	callerTaskID := strings.TrimSpace(tools.TaskIDFromContext(ctx))
	if callerAgentID == strings.TrimSpace(a.instanceID) {
		callerAgentID = ""
	}
	if !a.started.Load() {
		return a.stopSubAgentNow(callerAgentID, callerTaskID, taskID, reason)
	}
	reply := make(chan subAgentControlResult, 1)
	a.sendEvent(Event{
		Type: EventSubAgentStop,
		Payload: &SubAgentStopPayload{
			Ctx:           ctx,
			CallerAgentID: callerAgentID,
			CallerTaskID:  callerTaskID,
			TaskID:        taskID,
			Reason:        reason,
			Reply:         reply,
		},
	})
	select {
	case result := <-reply:
		return result.Handle, result.Err
	case <-ctx.Done():
		return tools.TaskHandle{}, ctx.Err()
	case <-a.parentCtx.Done():
		return tools.TaskHandle{}, a.parentCtx.Err()
	}
}

func (a *MainAgent) handleSubAgentSendMessageEvent(evt Event) {
	payload, ok := evt.Payload.(*SubAgentSendMessagePayload)
	if !ok || payload == nil {
		return
	}
	if payload.Ctx != nil && payload.Ctx.Err() != nil {
		a.respondPausedFollowup(payload, tools.TaskHandle{}, payload.Ctx.Err())
		return
	}
	if a.sessionExecutionPaused() {
		if a.pause.restored {
			a.queuePausedFollowup(payload)
			return
		}
		a.respondPausedFollowup(payload, tools.TaskHandle{}, &executiongate.ErrSessionPaused{})
		return
	}
	if rec := a.taskRecordByTaskID(payload.TaskID); rec != nil && rec.ExternalSession != nil {
		for _, part := range payload.Parts {
			if part.Type != "text" {
				a.respondPausedFollowup(payload, tools.TaskHandle{}, fmt.Errorf("external subagents accept text input only"))
				return
			}
		}
	} else if payload.Reply == nil && payload.CallerAgentID == "" && payload.CallerTaskID == "" &&
		(len(payload.Parts) > 0 || strings.TrimSpace(payload.Message) != "") {
		// A paused follow-up may reach the owner loop after admission reopens.
		// Keep its text, parts, and receipt as manual TUI input instead of
		// falling through to agent-notification formatting.
		target := ConversationTarget{TaskID: payload.TaskID}
		if len(payload.Parts) > 0 {
			a.SendUserMessageWithPartsToTarget(target, payload.Parts, payload.RequestID)
		} else {
			a.SendUserMessageToTarget(target, payload.Message)
		}
		return
	}
	var handle tools.TaskHandle
	var err error
	if payload.NoWake {
		handle, err = a.sendMessageToSubAgentWithoutWake(payload.CallerAgentID, payload.CallerTaskID, payload.TaskID, payload.Message, payload.Kind)
	} else {
		handle, err = a.sendMessageToSubAgentNow(payload.CallerAgentID, payload.CallerTaskID, payload.TaskID, payload.Message, payload.Kind)
	}
	a.respondPausedFollowup(payload, handle, err)
}

func (a *MainAgent) handleSubAgentStopEvent(evt Event) {
	payload, ok := evt.Payload.(*SubAgentStopPayload)
	if !ok || payload == nil {
		return
	}
	if payload.Ctx != nil && payload.Ctx.Err() != nil {
		respondSubAgentControl(payload.Reply, tools.TaskHandle{}, payload.Ctx.Err())
		return
	}
	handle, err := a.stopSubAgentNow(payload.CallerAgentID, payload.CallerTaskID, payload.TaskID, payload.Reason)
	respondSubAgentControl(payload.Reply, handle, err)
}
