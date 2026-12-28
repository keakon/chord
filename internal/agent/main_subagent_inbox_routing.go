package agent

import (
	"slices"
	"strconv"
	"strings"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

// ownedMailboxRoute is where an owned-queue message can go right now.
type ownedMailboxRoute uint8

const ownedMailboxDrainMarkerPrefix = "\x00owned-mailbox-drain:"

func ownedMailboxDrainMarker(messageID string) bool {
	return strings.HasPrefix(messageID, ownedMailboxDrainMarkerPrefix)
}

// subAgentMailboxOwnerQueueIDLocked resolves an owner alias to the latest
// instance of the addressed task. Callers hold subAgentMailboxIDsMu and at
// least subs.mu.RLock; owner identity migration takes both locks in that order.
func (a *MainAgent) subAgentMailboxOwnerQueueIDLocked(ownerAgentID, ownerTaskID string) string {
	ownerAgentID = strings.TrimSpace(ownerAgentID)
	if ownerAgentID == "" {
		return ""
	}
	ownerTaskID = strings.TrimSpace(ownerTaskID)
	if ownerTaskID != "" {
		if rec := a.subs.taskRecords[ownerTaskID]; rec != nil {
			if durableTaskRecordIncludesInstance(rec, ownerAgentID) {
				if latest := strings.TrimSpace(rec.LatestInstanceID); latest != "" {
					return latest
				}
			}
			return ownerAgentID
		}
	}
	for _, rec := range a.subs.taskRecords {
		if durableTaskRecordIncludesInstance(rec, ownerAgentID) {
			if latest := strings.TrimSpace(rec.LatestInstanceID); latest != "" {
				return latest
			}
		}
	}
	return ownerAgentID
}

func (a *MainAgent) nextOwnedMailboxDrainMarker() string {
	return ownedMailboxDrainMarkerPrefix + strconv.FormatUint(a.subAgentMailboxSeq.Add(1), 10)
}

const (
	// ownedMailboxRouteNone covers the only-temporarily-unroutable case: a
	// message spooled under a parked owner that this mailbox may not wake. It
	// must never be reported as runnable mailbox work, or a stranded message
	// would suppress global idle forever.
	ownedMailboxRouteNone ownedMailboxRoute = iota
	ownedMailboxRouteLiveOwner
	ownedMailboxRouteWakeParkedOwner
	// ownedMailboxRouteWakeOwnJob wakes a parked task for a background job
	// result that belongs to the task itself (not to a descendant owner).
	ownedMailboxRouteWakeOwnJob
	// ownedMailboxRouteWakeOwnJobNotification wakes a parked idle task for a
	// Shell job notification from one of its own jobs.
	ownedMailboxRouteWakeOwnJobNotification
	ownedMailboxRouteForwardToMain
	ownedMailboxRouteDiscard
)

// resolveOwnedMailboxRoute decides where an owned-queue message goes, with no
// delivery side effects. It is the single answer to that question:
// routeOwnedSubAgentMailbox performs the route it returns and
// ownedMailboxMessageRoutable only asks whether a route exists, so the
// "is this deliverable" predicate cannot drift from the delivery itself.
func (a *MainAgent) resolveOwnedMailboxRoute(msg SubAgentMailboxMessage) (ownedMailboxRoute, *SubAgent, *DurableTaskRecord) {
	ownerAgentID := strings.TrimSpace(msg.OwnerAgentID)
	if ownerAgentID == "" {
		return ownedMailboxRouteNone, nil, nil
	}
	if msg.RetainForOwner {
		rec := a.taskRecordByInstanceID(ownerAgentID)
		if rec == nil && strings.TrimSpace(msg.OwnerTaskID) != "" {
			rec = a.taskRecordByTaskID(msg.OwnerTaskID)
		}
		if rec != nil && isTerminalSubAgentState(SubAgentState(strings.TrimSpace(rec.State))) {
			// The task was cancelled while this result was being produced. The
			// row is durable retention, not a wake request: it stays queued until
			// a later activation drains it before the first request.
			return ownedMailboxRouteNone, nil, rec
		}
	}
	switch msg.Kind {
	case SubAgentMailboxKindBlocked, SubAgentMailboxKindDecisionRequired, SubAgentMailboxKindRiskAlert, SubAgentMailboxKindDirectionChange:
		// A settled child cannot act on an old request. Its actual failure,
		// expiry, or notice of unread input still matters to its parent.
		a.subs.mu.RLock()
		sender := a.subs.taskRecords[msg.TaskID]
		settled := sender != nil && isTerminalSubAgentState(SubAgentState(sender.State))
		settlement := a.subs.settlements[taskAttemptKey{TaskID: msg.TaskID, Attempt: msg.Attempt}]
		terminalNotice := !msg.ReportOnly && (terminalMailboxMatchesSettlement(msg, settlement) ||
			(msg.Kind == SubAgentMailboxKindRiskAlert && msg.Subtype == agentMessageSubtypeUndeliveredInput))
		a.subs.mu.RUnlock()
		if settled && !terminalNotice {
			return ownedMailboxRouteDiscard, nil, nil
		}
	}
	// A self-owned background result must not resume a task that is waiting on
	// a joined descendant or on its own pending jobs: live-owner delivery
	// appends context and calls ContinueFromContext, bypassing those waits. Keep
	// the durable row in the owned queue; the child completion or the exact
	// pending job result wakes the task, and the next drain retries this row.
	if msg.Kind == SubAgentMailboxKindBackgroundResult &&
		strings.TrimSpace(msg.TaskID) != "" &&
		strings.TrimSpace(msg.TaskID) == strings.TrimSpace(msg.OwnerTaskID) &&
		msg.Attempt != 0 {
		if live := a.subAgentByID(ownerAgentID); live != nil && live.Attempt() == msg.Attempt &&
			strings.TrimSpace(live.taskID) == strings.TrimSpace(msg.TaskID) {
			switch live.State() {
			case SubAgentStateWaitingDescendant, SubAgentStateWaitingJob:
				return ownedMailboxRouteNone, nil, nil
			}
		}
	}
	if owner := unsettledMailboxOwner(a.subAgentByID(ownerAgentID)); owner != nil {
		if scriptNotificationFromOtherAttempt(&msg, owner) {
			return ownedMailboxRouteForwardToMain, nil, nil
		}
		if scriptNotificationHeldByWait(&msg, owner) {
			return ownedMailboxRouteNone, nil, nil
		}
		return ownedMailboxRouteLiveOwner, owner, nil
	}
	rec := a.taskRecordByInstanceID(ownerAgentID)
	if rec == nil {
		return ownedMailboxRouteNone, nil, nil
	}
	// A background job result belongs to the task that started the job, not to
	// a descendant owner and not to main. Once the wait has no pending jobs,
	// that result may wake its parked owner even though sender and owner are
	// the same task; while jobs remain pending the row stays queued so a
	// partial set cannot resume the task early.
	if msg.Kind == SubAgentMailboxKindBackgroundResult &&
		strings.TrimSpace(msg.TaskID) == strings.TrimSpace(rec.TaskID) &&
		(msg.Attempt == 0 || msg.Attempt == rec.Attempt) &&
		isNonTerminalTaskState(rec.State) {
		// waiting_owner is a deliberate pause: even the task's own job result
		// waits for the owner's reply instead of waking the worker.
		if SubAgentState(strings.TrimSpace(rec.State)) == SubAgentStateWaitingOwner || len(rec.PendingJobIDs) > 0 {
			return ownedMailboxRouteNone, nil, rec
		}
		return ownedMailboxRouteWakeOwnJob, nil, rec
	}
	if !rec.RuntimeParked {
		// The owner may have been rehydrated under a new instance ID.
		if owner := unsettledMailboxOwner(a.subAgentByTaskID(rec.TaskID)); owner != nil {
			if scriptNotificationFromOtherAttempt(&msg, owner) {
				return ownedMailboxRouteForwardToMain, nil, rec
			}
			if scriptNotificationHeldByWait(&msg, owner) {
				return ownedMailboxRouteNone, nil, rec
			}
			return ownedMailboxRouteLiveOwner, owner, rec
		}
	}
	// A Shell job notification wakes a parked task only when the task is idle
	// and the job is its own. Any other parked nonterminal state is a wait the
	// notification must not clear (waiting_job, waiting_descendant) or a
	// deliberate pause (waiting_owner): the row stays queued and drains on the
	// next activation. A job left by an earlier attempt reports to main, like
	// that attempt's job result; a terminal owner falls through to main too.
	if isScriptNotificationMailbox(&msg) && rec.RuntimeParked && isNonTerminalTaskState(rec.State) {
		if msg.SourceAttempt != rec.Attempt {
			return ownedMailboxRouteForwardToMain, nil, rec
		}
		// Rehydration loads the whole transcript before it asks for a runtime
		// slot, so a full pool would repeat that work on every drain. Without a
		// free slot the row is not deliverable yet and stays queued.
		if SubAgentState(strings.TrimSpace(rec.State)) == SubAgentStateIdle && scriptNotificationFromOwnTask(&msg, rec) &&
			a.subAgentRuntimeSlotFree() {
			return ownedMailboxRouteWakeOwnJobNotification, nil, rec
		}
		return ownedMailboxRouteNone, nil, rec
	}
	// A parked owner may be woken by a descendant mailbox (child completion or
	// child decision request); only genuine descendant messages wake it, so
	// unrelated messages spooled under its queue stay queued instead.
	if rec.RuntimeParked && msg.Kind != SubAgentMailboxKindProgress &&
		rec.allowsRehydrate(taskResumeByDescendantMailbox) && a.ownedMailboxIsFromDescendant(msg, rec) {
		return ownedMailboxRouteWakeParkedOwner, nil, rec
	}
	if !isNonTerminalTaskState(rec.State) {
		return ownedMailboxRouteForwardToMain, nil, rec
	}
	return ownedMailboxRouteNone, nil, rec
}

// unsettledMailboxOwner drops a runtime whose task already settled: a child
// mailbox must not resurrect a finished owner just because its runtime has not
// been parked yet. Such a message is forwarded to the main inbox, exactly as it
// is once only the owner's terminal record remains.
func unsettledMailboxOwner(sub *SubAgent) *SubAgent {
	if sub == nil || isTerminalSubAgentState(sub.State()) || sub.State() == SubAgentStateWaitingOwner {
		return nil
	}
	return sub
}

func (a *MainAgent) routeOwnedSubAgentMailbox(msg SubAgentMailboxMessage) bool {
	finish, err := a.beginSessionStructural(a.parentCtx, false)
	if err != nil {
		return false
	}
	defer finish()
	route, owner, rec := a.resolveOwnedMailboxRoute(msg)
	switch route {
	case ownedMailboxRouteDiscard:
		if err := a.markSubAgentMailboxConsumed(msg.MessageID); err != nil {
			log.Warnf("acknowledge stale owned mailbox message_id=%v error=%v", msg.MessageID, err)
			return false
		}
		a.emitToTUI(MailboxDeliveryDroppedEvent{MessageID: msg.MessageID})
		return true
	case ownedMailboxRouteLiveOwner:
	case ownedMailboxRouteWakeParkedOwner:
		var err error
		if owner, _, _, err = a.activateTask(rec, taskResumeByDescendantMailbox); err != nil {
			return false
		}
	case ownedMailboxRouteWakeOwnJob:
		var err error
		if owner, _, _, err = a.activateTask(rec, ""); err != nil {
			log.Warnf("failed to wake waiting_job task task_id=%v error=%v", rec.TaskID, err)
			return false
		}
		if owner != nil {
			a.markSubAgentReactivated(owner, waitingJobResumeReason)
			owner.armStartupWatchdog()
			a.persistWaitingJobState(owner)
			a.saveRecoverySnapshot()
		}
	case ownedMailboxRouteWakeOwnJobNotification:
		var err error
		// Activation only restores the runtime; enqueueForProcessing below
		// reserves the input and moves it to running, as for a parked owner
		// woken by a descendant mailbox.
		if owner, _, _, err = a.activateTask(rec, ""); err != nil {
			log.Warnf("failed to wake task for shell job notification task_id=%v source_job=%v error=%v", rec.TaskID, msg.SourceJob, err)
			return false
		}
	case ownedMailboxRouteForwardToMain:
		// Forward to main as a main-owned message: clear both owner fields so
		// the mailbox metadata, injection text, and durable task-record sync
		// cannot re-associate it with the finished owner. The record is already
		// durable — it was persisted before it entered the owned queue — so it
		// is routed into the main inbox without being written again: routing it
		// back through enqueueSubAgentMailbox would append a second mailbox.jsonl
		// row for the same MessageID. Clearing the owner makes the re-resolve
		// inside deliverSubAgentMailbox return a non-owned route, so this cannot
		// recurse.
		msg.OwnerAgentID = ""
		msg.OwnerTaskID = ""
		a.deliverSubAgentMailbox(msg)
		return true
	default:
		return false
	}
	if owner == nil {
		return false
	}
	// The owner receives the same <system-reminder>-wrapped injection text the
	// main transcript uses (message.SystemReminderOverlayText via
	// appendMailboxMessageToContext): the content-trust prompt only recognizes
	// that wrapper as the harness-message marker, and wrapping here keeps the
	// pending user message and the durable context row on one identical text.
	text := message.SystemReminderOverlayText(a.formatSubAgentMailboxForOwner(&msg))
	reactivateLive := func(live *SubAgent, messageText string, statusMsg string, allowWakeBypass bool) bool {
		input := pendingUserMessage{Content: messageText, MailboxAckID: strings.TrimSpace(msg.MessageID), Mailbox: mailboxMetadata(&msg)}
		reservation := live.reserveUserMessage(input)
		if reservation == nil {
			return false
		}
		defer reservation.Cancel()
		held, _ := live.slotState()
		if !held {
			var err error
			if allowWakeBypass {
				err = a.acquireWakeReactivationSlot(live)
			} else {
				err = a.acquireSubAgentSlot(live)
			}
			if err != nil {
				return false
			}
		}
		if !reservation.Commit() {
			if !held {
				a.releaseSubAgentSlot(live)
			}
			return false
		}
		if !live.setState(SubAgentStateRunning, statusMsg) {
			if !held {
				a.releaseSubAgentSlot(live)
			}
			return false
		}
		a.noteSubAgentStateTransition(live, SubAgentStateRunning)
		a.emitActivity(live.instanceID, ActivityExecuting, "child event")
		a.emitToTUI(AgentStatusEvent{AgentID: live.instanceID, Status: "running", Message: statusMsg})
		a.orchestrationMetrics.recordMailboxDelivery(msg.MessageID, msg.CreatedAt)
		live.armStartupWatchdog()
		a.syncSubAgentPersists(live, "")
		a.saveRecoverySnapshot()
		return true
	}
	reactivateOwner := func(messageText string, statusMsg string, allowWakeBypass bool) bool {
		return a.withRegisteredSubAgent(owner, func(live *SubAgent) bool {
			return reactivateLive(live, messageText, statusMsg, allowWakeBypass)
		})
	}
	enqueueContext := func(messageText string) bool {
		return a.withRegisteredSubAgent(owner, func(live *SubAgent) bool {
			contextMessage := subAgentMailboxConversationMessage(&msg, messageText)
			contextMessage.MailboxAckID = msg.MessageID
			if !live.TryEnqueueContextAppend(contextMessage) {
				return false
			}
			a.orchestrationMetrics.recordMailboxDelivery(msg.MessageID, msg.CreatedAt)
			return true
		})
	}
	// A background result reaches its owner as the KindBackgroundResult message
	// the main transcript uses — still not a mailbox notice, and it continues
	// the owner's context without a user turn — wrapped in the same
	// <system-reminder> harness marker as the main-side durable row.
	enqueueBackgroundContext := func() bool {
		return a.withRegisteredSubAgent(owner, func(live *SubAgent) bool {
			content := strings.TrimSpace(msg.Summary)
			if content == "" {
				return false
			}
			contextMessage := message.Message{
				Role:         message.RoleUser,
				Kind:         message.KindBackgroundResult,
				Content:      message.SystemReminderOverlayText(content),
				MailboxAckID: strings.TrimSpace(msg.MessageID),
				Mailbox:      mailboxMetadata(&msg),
			}
			if !live.TryEnqueueContextAppend(contextMessage) {
				return false
			}
			a.orchestrationMetrics.recordMailboxDelivery(msg.MessageID, msg.CreatedAt)
			live.ContinueFromContext()
			return true
		})
	}
	enqueueForProcessing := func(messageText, statusMsg string) bool {
		return a.withRegisteredSubAgent(owner, func(live *SubAgent) bool {
			if live.State() != SubAgentStateRunning {
				return reactivateLive(live, messageText, statusMsg, false)
			}
			if !live.InjectUserMessageWithMailboxAck(messageText, msg.MessageID, mailboxMetadata(&msg)) {
				return false
			}
			a.orchestrationMetrics.recordMailboxDelivery(msg.MessageID, msg.CreatedAt)
			live.armStartupWatchdog()
			return true
		})
	}
	if isScriptNotificationMailbox(&msg) {
		return enqueueForProcessing(text, scriptNotificationResumeReason)
	}
	switch msg.Kind {
	case SubAgentMailboxKindBackgroundResult:
		return enqueueBackgroundContext()
	case SubAgentMailboxKindProgress:
		return enqueueContext(text)
	case SubAgentMailboxKindCompleted:
		remaining := a.outstandingJoinChildTaskIDs(owner.taskID)
		finalChildCompletion := len(remaining) == 0 && msg.AgentID != ""
		if owner.State() == SubAgentStateWaitingDescendant && finalChildCompletion {
			var transferredFrom *SubAgent
			if child := a.subAgentByID(msg.AgentID); child != nil {
				childHeld, _ := child.slotState()
				ownerHeld, _ := owner.slotState()
				if childHeld && !ownerHeld && a.transferSubAgentSlot(child, owner) {
					transferredFrom = child
				}
			}
			a.attachPendingCompleteIntent(owner, &msg, &text)
			if reactivateOwner(text, "Child task completed; resuming", true) {
				return true
			}
			if transferredFrom != nil {
				a.transferSubAgentSlot(owner, transferredFrom)
			}
			return false
		}
		if finalChildCompletion {
			a.attachPendingCompleteIntent(owner, &msg, &text)
		}
		return enqueueForProcessing(text, "Child task completed; resuming")
	case SubAgentMailboxKindBlocked, SubAgentMailboxKindDecisionRequired, SubAgentMailboxKindRiskAlert, SubAgentMailboxKindDirectionChange:
		if owner.State() == SubAgentStateWaitingDescendant {
			return reactivateOwner(text, "Child task requires parent decision", true)
		}
		return enqueueForProcessing(text, "Child task requires parent decision")
	default:
		return enqueueForProcessing(text, "Child task sent an update")
	}
}

func (a *MainAgent) attachPendingCompleteIntent(owner *SubAgent, msg *SubAgentMailboxMessage, text *string) {
	pendingComplete := owner.PendingCompleteIntent()
	if pendingComplete == nil || strings.TrimSpace(pendingComplete.Summary) == "" {
		return
	}
	if msg != nil && pendingComplete.Envelope != nil {
		msg.ArtifactRefs = mergeArtifactRefs(msg.ArtifactRefs, pendingComplete.Envelope.Artifacts)
	}
	pendingText := "Parent pending completion intent (worker report, not final file evidence):\n- summary: " + pendingComplete.Summary
	if env := normalizeCompletionEnvelope(pendingComplete.Envelope); env != nil {
		if len(env.ReportedFilesChanged) > 0 {
			pendingText += "\n- reported_files_changed: " + strings.Join(env.ReportedFilesChanged, ", ")
		}
		if len(env.Artifacts) > 0 {
			refs := make([]string, 0, len(env.Artifacts))
			for _, ref := range env.Artifacts {
				ref = tools.NormalizeArtifactRef(ref)
				if citation := formatSubAgentArtifactRefCitation(owner, ref); citation != "" {
					refs = append(refs, citation)
				}
			}
			if len(refs) > 0 {
				pendingText += "\n- artifact_refs:\n  - " + strings.Join(refs, "\n  - ")
			}
		}
	}
	*text = pendingText + "\n\n" + *text
	owner.clearPendingCompleteIntent()
}

// ownedMailboxIsFromDescendant reports whether an owned mailbox message is a
// genuine descendant mailbox of a parked owner record: each worker addresses
// its completion and decision requests to its direct parent, so the sender's
// durable task record and the message itself must both name this owner's task,
// and the owner instance the message was addressed to must be the instance the
// sender records as its owner. Only such messages may wake a parked owner; an
// unrelated message that happens to be spooled under the owner's queue must
// stay queued instead of rehydrating the owner.
func (a *MainAgent) ownedMailboxIsFromDescendant(msg SubAgentMailboxMessage, owner *DurableTaskRecord) bool {
	if owner == nil || strings.TrimSpace(owner.TaskID) == "" {
		return false
	}
	sender := a.taskRecordByTaskID(strings.TrimSpace(msg.TaskID))
	if sender == nil {
		return false
	}
	return a.mailboxOwnerIdentityMatchesTask(owner.TaskID, sender.OwnerAgentID, msg.OwnerAgentID) &&
		strings.TrimSpace(sender.OwnerTaskID) == strings.TrimSpace(owner.TaskID) &&
		strings.TrimSpace(msg.OwnerTaskID) == strings.TrimSpace(owner.TaskID)
}

// ownedMailboxMessageRoutable reports whether an owned queue message could be
// delivered right now, without delivering it.
func (a *MainAgent) ownedMailboxMessageRoutable(msg SubAgentMailboxMessage) bool {
	route, _, _ := a.resolveOwnedMailboxRoute(msg)
	return route != ownedMailboxRouteNone
}

func (a *MainAgent) ownedMailboxHasQueuedMessagesLocked(ownerAgentIDs ...string) bool {
	for _, ownerAgentID := range ownerAgentIDs {
		ownerAgentID = strings.TrimSpace(ownerAgentID)
		if ownerAgentID != "" &&
			(len(a.ownedSubAgentMailboxes[ownerAgentID]) > 0 || len(a.ownedMailboxSpool[ownerAgentID]) > 0) {
			return true
		}
	}
	return false
}

// enqueueOwnedSubAgentMailboxIfQueued atomically resolves the current owner
// instance, checks the canonical and raw alias queues, and appends behind an
// existing queue barrier. Owner migration uses the same lock order, so its
// publication cannot split the identity lookup from the barrier decision.
func (a *MainAgent) enqueueOwnedSubAgentMailboxIfQueued(msg SubAgentMailboxMessage) bool {
	ownerAgentID := strings.TrimSpace(msg.OwnerAgentID)
	if ownerAgentID == "" {
		return false
	}
	a.subAgentMailboxIDsMu.Lock()
	a.subs.mu.RLock()
	ownerQueueID := a.subAgentMailboxOwnerQueueIDLocked(ownerAgentID, msg.OwnerTaskID)
	queued := a.ownedMailboxHasQueuedMessagesLocked(ownerQueueID, ownerAgentID)
	if queued {
		a.enqueueOwnedSubAgentMailboxLocked(ownerQueueID, msg)
	}
	a.subs.mu.RUnlock()
	a.subAgentMailboxIDsMu.Unlock()
	return queued
}

func (a *MainAgent) releaseWaitingDescendantOwnerForMailbox(msg SubAgentMailboxMessage) bool {
	if msg.Kind != SubAgentMailboxKindCompleted || strings.TrimSpace(msg.AgentID) == "" {
		return false
	}
	owner := a.subAgentByID(strings.TrimSpace(msg.OwnerAgentID))
	if owner == nil || owner.State() != SubAgentStateWaitingDescendant ||
		len(a.outstandingJoinChildTaskIDs(owner.taskID)) != 0 {
		return false
	}
	finish, err := a.beginSessionStructural(a.parentCtx, false)
	if err != nil {
		return false
	}
	defer finish()

	var transferredFrom *SubAgent
	if child := a.subAgentByID(msg.AgentID); child != nil {
		childHeld, _ := child.slotState()
		ownerHeld, _ := owner.slotState()
		if childHeld && !ownerHeld && a.transferSubAgentSlot(child, owner) {
			transferredFrom = child
		}
	}
	const statusMsg = "Child task completed; resuming"
	released := a.withRegisteredSubAgent(owner, func(live *SubAgent) bool {
		if live.State() != SubAgentStateWaitingDescendant {
			return false
		}
		held, _ := live.slotState()
		if !held {
			if err := a.acquireWakeReactivationSlot(live); err != nil {
				log.Warnf("failed to acquire runtime slot for waiting_descendant task task_id=%v error=%v", live.taskID, err)
				return false
			}
		}
		if !live.setState(SubAgentStateRunning, statusMsg) {
			if !held {
				a.releaseSubAgentSlot(live)
			}
			return false
		}
		a.emitSubAgentReactivated(live, statusMsg)
		live.armStartupWatchdog()
		a.syncSubAgentPersists(live, "")
		a.saveRecoverySnapshot()
		return true
	})
	if !released && transferredFrom != nil {
		a.transferSubAgentSlot(owner, transferredFrom)
	}
	return released
}

func (a *MainAgent) enqueueOwnedSubAgentMailbox(msg SubAgentMailboxMessage) {
	if strings.TrimSpace(msg.OwnerAgentID) == "" {
		return
	}
	a.subAgentMailboxIDsMu.Lock()
	a.subs.mu.RLock()
	ownerQueueID := a.subAgentMailboxOwnerQueueIDLocked(msg.OwnerAgentID, msg.OwnerTaskID)
	a.enqueueOwnedSubAgentMailboxLocked(ownerQueueID, msg)
	a.subs.mu.RUnlock()
	a.subAgentMailboxIDsMu.Unlock()
}

// enqueueOwnedSubAgentMailboxLocked appends to an already-resolved owner queue.
// The caller holds subAgentMailboxIDsMu; message identity is left untouched.
func (a *MainAgent) enqueueOwnedSubAgentMailboxLocked(ownerAgentID string, msg SubAgentMailboxMessage) {
	ownerAgentID = strings.TrimSpace(ownerAgentID)
	if ownerAgentID == "" {
		return
	}
	if a.ownedSubAgentMailboxes == nil {
		a.ownedSubAgentMailboxes = make(map[string][]SubAgentMailboxMessage)
	}
	messageLimit, byteLimit := a.mailboxMemoryLimits()
	size := mailboxMessageBytes(msg)
	// FIFO per owner: once anything is spooled for this owner, later messages
	// must join the spool behind it rather than jump ahead through memory.
	if len(a.ownedMailboxSpool[ownerAgentID]) == 0 &&
		a.mailboxMemoryCount() < messageLimit && a.subAgentInbox.memoryBytes+size <= byteLimit {
		a.ownedSubAgentMailboxes[ownerAgentID] = append(a.ownedSubAgentMailboxes[ownerAgentID], msg)
		a.subAgentInbox.memoryBytes += size
		return
	}
	if a.ownedMailboxSpool == nil {
		a.ownedMailboxSpool = make(map[string][]string)
	}
	a.ownedMailboxSpool[ownerAgentID] = append(a.ownedMailboxSpool[ownerAgentID], msg.MessageID)
	a.orchestrationMetrics.mailboxSpoolQueued.Add(1)
}

// migrateSubAgentOwnerIdentityLocked migrates all mailbox queue keys and
// descendant task owner references. The caller holds subAgentMailboxIDsMu
// followed by subs.mu.
func (a *MainAgent) migrateSubAgentOwnerIdentityLocked(previousAgentID, nextAgentID string) {
	previousAgentID = strings.TrimSpace(previousAgentID)
	nextAgentID = strings.TrimSpace(nextAgentID)
	if previousAgentID == "" || nextAgentID == "" || previousAgentID == nextAgentID {
		return
	}
	if queued, exists := a.ownedSubAgentMailboxes[previousAgentID]; exists {
		if len(queued) > 0 {
			for i := range queued {
				queued[i].OwnerAgentID = nextAgentID
			}
			a.ownedSubAgentMailboxes[nextAgentID] = append(a.ownedSubAgentMailboxes[nextAgentID], queued...)
		}
		delete(a.ownedSubAgentMailboxes, previousAgentID)
	}
	if queued, exists := a.ownedMailboxSpool[previousAgentID]; exists {
		if len(queued) > 0 {
			a.ownedMailboxSpool[nextAgentID] = append(a.ownedMailboxSpool[nextAgentID], queued...)
		}
		delete(a.ownedMailboxSpool, previousAgentID)
	}
	for _, rec := range a.subs.taskRecords {
		if rec != nil && strings.TrimSpace(rec.OwnerAgentID) == previousAgentID {
			rec.OwnerAgentID = nextAgentID
		}
	}
}

// ownedSubAgentMailboxHasRetained reports whether an owner has a durable
// parent-cancel result waiting in its owned queue. A retained result must be
// injected before a resumed owner's first request; ordinary descendant
// mailboxes do not get that treatment because they must not overtake the
// targeted notification that woke the owner.
func (a *MainAgent) ownedSubAgentMailboxHasRetained(ownerAgentID string) bool {
	ownerAgentID = strings.TrimSpace(ownerAgentID)
	if ownerAgentID == "" {
		return false
	}
	a.subAgentMailboxIDsMu.Lock()
	queued := append([]SubAgentMailboxMessage(nil), a.ownedSubAgentMailboxes[ownerAgentID]...)
	spooled := append([]string(nil), a.ownedMailboxSpool[ownerAgentID]...)
	a.subAgentMailboxIDsMu.Unlock()
	for _, msg := range queued {
		if msg.RetainForOwner {
			return true
		}
	}
	for _, messageID := range spooled {
		if ownedMailboxDrainMarker(messageID) {
			continue
		}
		msg, found, err := a.loadSpooledMailbox(messageID)
		if err != nil {
			log.Warnf("failed to inspect spooled SubAgent mailbox owner_agent_id=%v message_id=%v error=%v", ownerAgentID, messageID, err)
			// Let the drain report the row instead of losing the retained
			// result behind an unread spool entry.
			return true
		}
		if found && msg.RetainForOwner {
			return true
		}
	}
	return false
}

// drainOwnedSubAgentMailboxes routes each owner's queue in order. A later
// completion may release a waiting-descendant owner, but remains queued until
// every older message has been delivered.
func (a *MainAgent) drainOwnedSubAgentMailboxes(ownerAgentID string) bool {
	if a.mailboxDeliveryPaused.Load() || a.sessionExecutionPaused() {
		return false
	}
	ownerAgentID = strings.TrimSpace(ownerAgentID)
	if ownerAgentID == "" {
		return false
	}
	a.subAgentMailboxIDsMu.Lock()
	if slices.ContainsFunc(a.ownedMailboxSpool[ownerAgentID], ownedMailboxDrainMarker) {
		a.subAgentMailboxIDsMu.Unlock()
		return false
	}
	queue := append([]SubAgentMailboxMessage(nil), a.ownedSubAgentMailboxes[ownerAgentID]...)
	spooled := append([]string(nil), a.ownedMailboxSpool[ownerAgentID]...)
	if a.ownedSubAgentMailboxes == nil {
		a.ownedSubAgentMailboxes = make(map[string][]SubAgentMailboxMessage)
	}
	a.ownedSubAgentMailboxes[ownerAgentID] = nil
	if a.ownedMailboxSpool == nil {
		a.ownedMailboxSpool = make(map[string][]string)
	}
	drainMarker := a.nextOwnedMailboxDrainMarker()
	a.ownedMailboxSpool[ownerAgentID] = []string{drainMarker}
	a.subAgentMailboxIDsMu.Unlock()

	progressed := false
	var remaining []SubAgentMailboxMessage
	var spoolRemaining []string
	for {
		passProgress := false
		blocked := false
		remaining = queue[:0]
		for _, msg := range queue {
			if blocked {
				if a.releaseWaitingDescendantOwnerForMailbox(msg) {
					passProgress = true
					progressed = true
				}
				remaining = append(remaining, msg)
				continue
			}
			if a.routeOwnedSubAgentMailbox(msg) {
				a.subAgentMailboxIDsMu.Lock()
				a.releaseMailboxMemory(msg)
				a.subAgentMailboxIDsMu.Unlock()
				passProgress = true
				progressed = true
				continue
			}
			remaining = append(remaining, msg)
			// A held Shell job notification is report-only and has no ordering
			// obligation, so it must not hold back the job result or child
			// completion that ends the owner's wait.
			if !msg.IsScriptNotification() {
				blocked = true
			}
		}
		queue = remaining
		spoolRemaining = spooled[:0]
		for i, messageID := range spooled {
			msg, found, err := a.loadSpooledMailbox(messageID)
			if err != nil {
				log.Warnf("failed to reload owned spooled SubAgent mailbox message owner_agent_id=%v message_id=%v error=%v", ownerAgentID, messageID, err)
				spoolRemaining = append(spoolRemaining, spooled[i:]...)
				break
			}
			if !found {
				// A missing spool row is benign only when the message was already
				// consumed (the delivery path removed its waiting row). Otherwise
				// the index is ready and the row really is gone: this process can
				// no longer deliver it, so the drop is reported instead of the
				// silent skip that left the waiting row stuck forever.
				if a.isSubAgentMailboxConsumed(messageID) {
					log.Debugf("skipping consumed owned spooled SubAgent mailbox message owner_agent_id=%v message_id=%v", ownerAgentID, messageID)
					continue
				}
				a.reportSubAgentMailboxDropped(messageID, ownerAgentID, "", "spooled owned mailbox row is missing and not consumed")
				continue
			}
			if blocked {
				if a.releaseWaitingDescendantOwnerForMailbox(*msg) {
					passProgress = true
					progressed = true
				}
				spoolRemaining = append(spoolRemaining, messageID)
				continue
			}
			if a.routeOwnedSubAgentMailbox(*msg) {
				passProgress = true
				progressed = true
				continue
			}
			spoolRemaining = append(spoolRemaining, messageID)
			if !msg.IsScriptNotification() {
				blocked = true
			}
		}
		spooled = spoolRemaining
		if !passProgress {
			break
		}
	}
	a.subAgentMailboxIDsMu.Lock()
	drainOwnerID := ownerAgentID
	for candidateOwnerID, candidateQueue := range a.ownedMailboxSpool {
		if slices.Contains(candidateQueue, drainMarker) {
			drainOwnerID = candidateOwnerID
		}
		if drainOwnerID != ownerAgentID {
			break
		}
	}
	current := a.ownedSubAgentMailboxes[drainOwnerID]
	merged := make([]SubAgentMailboxMessage, 0, len(remaining)+len(current))
	merged = append(merged, remaining...)
	merged = append(merged, current...)
	if len(merged) == 0 {
		delete(a.ownedSubAgentMailboxes, drainOwnerID)
	} else {
		a.ownedSubAgentMailboxes[drainOwnerID] = merged
	}
	var currentSpooled []string
	for _, messageID := range a.ownedMailboxSpool[drainOwnerID] {
		if messageID != drainMarker {
			currentSpooled = append(currentSpooled, messageID)
		}
	}
	mergedSpooled := make([]string, 0, len(spoolRemaining)+len(currentSpooled))
	mergedSpooled = append(mergedSpooled, spoolRemaining...)
	mergedSpooled = append(mergedSpooled, currentSpooled...)
	if len(mergedSpooled) == 0 {
		delete(a.ownedMailboxSpool, drainOwnerID)
	} else {
		a.ownedMailboxSpool[drainOwnerID] = mergedSpooled
	}
	a.subAgentMailboxIDsMu.Unlock()
	return progressed
}
