package agent

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/tools"
)

const (
	waitingJobReason        = "Waiting for background job"
	waitingJobResumeReason  = "Background job finished; resuming"
	waitingJobReleaseReason = "background job finished"
)

// waitingJobResultRetry is one job completion whose owned-mailbox append
// failed. The durable wait ID and the unacked notification stay in place until
// the retry lands, so the result can never be acked away or staged into the
// main transcript first.
type waitingJobResultRetry struct {
	payload *tools.JobFinishedPayload
	mailbox SubAgentMailboxMessage
}

// enterWaitingJobIfActive parks the task instead of rejecting a plain-text
// response when this exact durable task attempt still owns an active
// background job or a terminal one whose result is still owed. The wait is a
// durable, nonterminal state: the worker intends to continue from the job
// result, so the gate must not ask for a coordination tool, end the turn, or
// stop the task. Jobs of another task, another attempt, another session, or
// the main agent do not qualify.
func (s *SubAgent) enterWaitingJobIfActive() bool {
	if s == nil || s.parent == nil {
		return false
	}
	taskID := strings.TrimSpace(s.taskID)
	attempt := s.Attempt()
	if taskID == "" || attempt == 0 {
		return false
	}
	if len(waitableJobIDs(taskID, attempt, s.sessionDir)) == 0 {
		return false
	}
	a := s.parent
	// A job can finish between the scan above and the registration below. The
	// finish handler takes the same lock before deciding to wake, so the wait
	// record must be durable before this lock is released: then either the
	// finish sees the wait or this gate sees that the job already ended.
	a.jobWaitMu.Lock()
	ids := waitableJobIDs(taskID, attempt, s.sessionDir)
	if len(ids) == 0 || s.Attempt() != attempt || s.State() != SubAgentStateRunning {
		a.jobWaitMu.Unlock()
		return false
	}
	// A joined child is the waiting_descendant park's obligation. Waiting on a
	// job here would report the task settled while the child still runs.
	if len(a.outstandingJoinChildTaskIDs(taskID)) > 0 {
		a.jobWaitMu.Unlock()
		return false
	}
	s.setPendingJobIDs(ids)
	if !s.setState(SubAgentStateWaitingJob, waitingJobReason) {
		s.setPendingJobIDs(nil)
		a.jobWaitMu.Unlock()
		return false
	}
	// Persist the nonterminal wait and its exact job set before the finish
	// handler can observe a running (and therefore attributable-to-main) task.
	a.persistWaitingJobState(s)
	a.jobWaitMu.Unlock()
	if !a.releaseWaitingJobRuntimeSlot(s) {
		// A finish converged between registration and here and already woke
		// the runtime; parking or repainting it as waiting would undo that.
		return true
	}

	a.emitActivity(s.instanceID, ActivityIdle, "")
	a.emitToTUI(AgentStatusEvent{
		AgentID: s.instanceID,
		Status:  string(SubAgentStateWaitingJob),
		Message: waitingJobReason,
	})
	a.saveRecoverySnapshot()
	a.parkSubAgent(s.instanceID)
	// Parking can lose the race with the last job finishing between the
	// registration and the runtime leaving; converge here instead of leaving a
	// parked task whose obligation already ended.
	a.reconcileWaitingJobWait(taskID, attempt)
	return true
}

func (a *MainAgent) releaseWaitingJobRuntimeSlot(sub *SubAgent) bool {
	if sub == nil {
		return false
	}
	sub.lifecycleMu.Lock()
	defer sub.lifecycleMu.Unlock()
	if sub.State() != SubAgentStateWaitingJob {
		return false
	}
	a.noteSubAgentStateTransition(sub, SubAgentStateWaitingJob)
	a.releaseSubAgentSlot(sub)
	return true
}

// waitableJobIDs returns the exact task attempt's jobs in sessionDir that must
// keep the task waiting: active jobs plus terminal jobs whose result is still
// owed (a queued completion notification or a durable outbox commit in
// flight). A result already claimed for delivery does not start a wait: a
// foreground read already surfaced it, and the completion handler owns
// delivering a claimed one, so waiting here could park on an ack that never
// becomes a new notification. The session is part of the identity: a replaced
// session rebuilds the same adhoc task ID and attempt, and its job results are
// never delivered to this one.
func waitableJobIDs(taskID string, attempt uint64, sessionDir string) []string {
	active := tools.ActiveJobIDsForTask(taskID, attempt, sessionDir)
	ids := active
	for _, jobID := range tools.PendingResultJobIDsForTask(taskID, attempt, sessionDir) {
		if state, ok := tools.JobStateByID(sessionDir, jobID); ok && state.Reported {
			continue
		}
		ids = append(ids, jobID)
	}
	if len(ids) > len(active) {
		slices.Sort(ids)
	}
	return ids
}

// reconcileWaitingJobWait keeps the wait until every pending job has a durable
// result. A job being absent from ActiveJobIDs is not enough: a terminal job
// whose outbox commit is still retrying, or whose completion row already exists
// and is waiting to wake the task, must keep its id and must not wake yet. Only
// a terminal job that owes no completion at all (a suppressed stop) or a job
// whose result was durably delivered is cleared here.
func (a *MainAgent) reconcileWaitingJobWait(taskID string, attempt uint64) {
	if a == nil {
		return
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" || attempt == 0 {
		return
	}
	a.jobWaitMu.Lock()
	rec := a.waitingJobRecordLocked(taskID, attempt)
	if rec == nil {
		a.jobWaitMu.Unlock()
		return
	}
	pending := normalizePendingJobIDs(rec.PendingJobIDs)
	remaining := make([]string, 0, len(pending))
	for _, jobID := range pending {
		state, known := tools.JobStateByID(a.SessionDir(), jobID)
		outbox := a.waitingJobResultOutboxExists(jobID)
		switch {
		case !known:
			// The registry cannot prove this result is gone. Keep the wait and let
			// restore settle it explicitly instead of waking without the result.
			remaining = append(remaining, jobID)
			log.Warnf("waiting job is unknown and stays pending task_id=%v job_id=%v outbox=%v", taskID, jobID, outbox)
		case state.Reported && a.subAgentMailboxPersisted(tools.JobResultMessageID(jobID)):
			// The terminal result was already claimed and its durable mailbox row
			// landed before this wait existed, so the completion handler is past
			// its wait handshake and the mailbox pipeline owns delivery. Waiting
			// for a notification that was already consumed would hang the task.
			log.Infof("waiting job result was already delivered task_id=%v job_id=%v status=%v", taskID, jobID, state.Status)
		case state.Reported:
			// Claimed but not durably delivered yet (for example a failed mailbox
			// append whose outbox retry still owes the result): keep the wait.
			remaining = append(remaining, jobID)
		case state.Active() || state.NotificationPending || state.ResultPending || outbox:
			// Running, completion still owed, or a durable result is waiting to be
			// delivered/claimed: the durable handshake owns clearing this id.
			remaining = append(remaining, jobID)
		default:
			// Terminal and no completion is owed (for example the job was stopped
			// without a notification): this id can never produce a result.
			log.Infof("waiting job no longer owes a completion task_id=%v job_id=%v status=%v", taskID, jobID, state.Status)
		}
	}
	if len(remaining) != len(pending) {
		rec.PendingJobIDs = remaining
		rec.LifecycleRevision++
		rec.UpdatedAt = time.Now()
		live := a.subs.subAgentByTaskID(taskID)
		if live != nil && live.Attempt() == attempt && live.State() == SubAgentStateWaitingJob {
			live.setPendingJobIDs(remaining)
		}
		if err := a.persistTaskRegistryRecord(a.SessionDir(), taskID, rec); err != nil {
			log.Warnf("failed to persist waiting_job job set task_id=%v error=%v", taskID, err)
		}
		a.subs.mu.Lock()
		if current := a.subs.taskRecords[taskID]; current != nil && current.Attempt == attempt &&
			SubAgentState(strings.TrimSpace(current.State)) == SubAgentStateWaitingJob {
			current.PendingJobIDs = slices.Clone(remaining)
			a.subs.notifyTaskChangeLocked()
		}
		a.subs.mu.Unlock()
	}
	converged := len(remaining) == 0
	a.jobWaitMu.Unlock()
	if converged {
		a.convergeWaitingJobWait(taskID, attempt)
	}
}

func (a *MainAgent) waitingJobResultOutboxExists(jobID string) bool {
	if a == nil {
		return false
	}
	return tools.JobResultOutboxExists(a.SessionDir(), jobID)
}

// subAgentMailboxPersisted reports whether a mailbox row with this message ID is
// already durable in memory. It is the delivery proof a waiting-job reconcile
// needs without reading the mailbox log: a claimed result whose append failed
// is not in the set and therefore still owes its result.
func (a *MainAgent) subAgentMailboxPersisted(messageID string) bool {
	messageID = strings.TrimSpace(messageID)
	if a == nil || messageID == "" {
		return false
	}
	a.subAgentMailboxIDsMu.Lock()
	defer a.subAgentMailboxIDsMu.Unlock()
	_, ok := a.subAgentMailboxIDs[messageID]
	return ok
}

// convergeWaitingJobWait delivers the queued job results and reactivates the
// task once its wait is over. It is idempotent: every racing path (finish
// handler, post-park reconcile, restore replay) may call it, but only a record
// still waiting_job with an empty pending set can move.
func (a *MainAgent) convergeWaitingJobWait(taskID string, attempt uint64) {
	if a == nil {
		return
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" || attempt == 0 {
		return
	}
	a.jobWaitMu.Lock()
	rec := a.waitingJobRecordLocked(taskID, attempt)
	if rec == nil {
		a.jobWaitMu.Unlock()
		return
	}
	// Remaining jobs mean the wait is not over; a finish that removed one ID
	// must not let this path wake the task ahead of its last result.
	if len(rec.PendingJobIDs) > 0 {
		a.jobWaitMu.Unlock()
		return
	}
	// Joined children are the waiting_descendant obligation. The gate never
	// registers a job wait while they are outstanding, so this only guards a
	// record repaired or hand-edited into that shape.
	if len(a.outstandingJoinChildTaskIDs(taskID)) > 0 {
		a.jobWaitMu.Unlock()
		return
	}
	live := a.subs.subAgentByTaskID(taskID)
	a.jobWaitMu.Unlock()
	if live != nil {
		// The finish arrived while the runtime was still on its way to park
		// (or parking was refused). Reactivating in place is safe: the runtime
		// is nonterminal, and its queued result proves the wait ended.
		a.wakeWaitingJobRuntime(live)
		return
	}
	// No live runtime: the queued background result routes to the parked
	// record and performs the rehydration wake itself. When nothing is
	// deliverable (delivery paused, or the result was already consumed), the
	// task stays parked with an empty wait; restore clears it to idle.
	a.drainOwnedSubAgentMailboxes(strings.TrimSpace(rec.LatestInstanceID))
}

func (a *MainAgent) wakeWaitingJobRuntime(sub *SubAgent) {
	if sub == nil {
		return
	}
	sub.lifecycleMu.Lock()
	if sub.State() == SubAgentStateWaitingJob {
		held, _ := sub.slotState()
		if err := a.acquireWakeReactivationSlot(sub); err != nil {
			taskID, attempt := sub.taskID, sub.Attempt()
			sub.lifecycleMu.Unlock()
			a.rememberWaitingJobWakeRetry(taskID, attempt)
			log.Warnf("failed to acquire runtime slot for waiting_job task task_id=%v error=%v", taskID, err)
			return
		}
		if !sub.setState(SubAgentStateRunning, waitingJobResumeReason) {
			if !held {
				a.releaseSubAgentSlot(sub)
			}
			sub.lifecycleMu.Unlock()
			a.forgetWaitingJobWakeRetry(sub.taskID, sub.Attempt())
			return
		}
		sub.lifecycleMu.Unlock()
		a.forgetWaitingJobWakeRetry(sub.taskID, sub.Attempt())
		a.noteSubAgentStateTransition(sub, SubAgentStateRunning)
		a.emitActivity(sub.instanceID, ActivityExecuting, waitingJobReleaseReason)
		a.emitToTUI(AgentStatusEvent{
			AgentID: sub.instanceID,
			Status:  string(SubAgentStateRunning),
			Message: waitingJobResumeReason,
		})
		sub.armStartupWatchdog()
		a.persistWaitingJobState(sub)
		a.saveRecoverySnapshot()
	} else {
		state := sub.State()
		sub.lifecycleMu.Unlock()
		if state != SubAgentStateWaitingJob {
			a.forgetWaitingJobWakeRetry(sub.taskID, sub.Attempt())
		}
	}
	a.drainOwnedSubAgentMailboxes(sub.instanceID)
}

func (a *MainAgent) rememberWaitingJobWakeRetry(taskID string, attempt uint64) {
	if a == nil || strings.TrimSpace(taskID) == "" || attempt == 0 {
		return
	}
	a.jobWaitMu.Lock()
	if a.waitingJobWakeRetries == nil {
		a.waitingJobWakeRetries = make(map[taskAttemptKey]struct{})
	}
	a.waitingJobWakeRetries[taskAttemptKey{TaskID: taskID, Attempt: attempt}] = struct{}{}
	a.jobWaitMu.Unlock()
}

func (a *MainAgent) forgetWaitingJobWakeRetry(taskID string, attempt uint64) {
	if a == nil || attempt == 0 {
		return
	}
	a.jobWaitMu.Lock()
	delete(a.waitingJobWakeRetries, taskAttemptKey{TaskID: strings.TrimSpace(taskID), Attempt: attempt})
	a.jobWaitMu.Unlock()
}

func (a *MainAgent) retryWaitingJobWakes() {
	if a == nil {
		return
	}
	a.jobWaitMu.Lock()
	if len(a.waitingJobWakeRetries) == 0 {
		a.jobWaitMu.Unlock()
		return
	}
	retries := make([]taskAttemptKey, 0, len(a.waitingJobWakeRetries))
	for key := range a.waitingJobWakeRetries {
		retries = append(retries, key)
	}
	a.jobWaitMu.Unlock()
	for _, key := range retries {
		rec := a.taskRecordByTaskID(key.TaskID)
		live := a.subAgentByTaskID(key.TaskID)
		if rec == nil || rec.Attempt != key.Attempt || rec.State != string(SubAgentStateWaitingJob) ||
			len(rec.PendingJobIDs) != 0 || live == nil || live.Attempt() != key.Attempt ||
			live.State() != SubAgentStateWaitingJob {
			a.forgetWaitingJobWakeRetry(key.TaskID, key.Attempt)
			continue
		}
		a.convergeWaitingJobWait(key.TaskID, key.Attempt)
	}
}

// claimWaitingJobFinished reconciles one finished job with the exact waiting
// task attempt and returns the updated record when the result belongs to its
// wait. The job ID is removed and persisted under jobWaitMu before the caller
// acks the notification, so the durable record never outlives its last result.
func (a *MainAgent) claimWaitingJobFinished(payload *tools.JobFinishedPayload, jobID string) *DurableTaskRecord {
	if a == nil || payload == nil {
		return nil
	}
	taskID := strings.TrimSpace(payload.TaskID)
	attempt := payload.TaskAttempt
	if taskID == "" || attempt == 0 {
		return nil
	}
	a.jobWaitMu.Lock()
	defer a.jobWaitMu.Unlock()
	rec := a.waitingJobRecordLocked(taskID, attempt)
	if rec == nil || !slices.Contains(rec.PendingJobIDs, jobID) {
		return nil
	}
	rec.PendingJobIDs = removePendingJobID(rec, jobID)
	rec.LifecycleRevision++
	rec.UpdatedAt = time.Now()
	if err := a.persistTaskRegistryRecord(a.SessionDir(), taskID, rec); err != nil {
		log.Warnf("failed to persist waiting_job completion task_id=%v job_id=%v error=%v", taskID, jobID, err)
	}
	a.subs.mu.Lock()
	if current := a.subs.taskRecords[taskID]; current != nil && current.Attempt == attempt &&
		SubAgentState(strings.TrimSpace(current.State)) == SubAgentStateWaitingJob {
		current.PendingJobIDs = slices.Clone(rec.PendingJobIDs)
		current.LifecycleRevision = rec.LifecycleRevision
		current.UpdatedAt = rec.UpdatedAt
		a.subs.notifyTaskChangeLocked()
	}
	a.subs.mu.Unlock()
	if live := a.subs.subAgentByTaskID(taskID); live != nil && live.Attempt() == attempt && live.State() == SubAgentStateWaitingJob {
		live.setPendingJobIDs(rec.PendingJobIDs)
	}
	return rec
}

// waitingJobRecordFor returns the exact waiting record that owns jobID, or nil
// when the job no longer belongs to a live wait. The record is a copy; the
// finish handshake revalidates it under jobWaitMu before mutating anything.
func (a *MainAgent) waitingJobRecordFor(payload *tools.JobFinishedPayload, jobID string) *DurableTaskRecord {
	if a == nil || payload == nil {
		return nil
	}
	taskID := strings.TrimSpace(payload.TaskID)
	attempt := payload.TaskAttempt
	if taskID == "" || attempt == 0 {
		return nil
	}
	a.jobWaitMu.Lock()
	defer a.jobWaitMu.Unlock()
	rec := a.waitingJobRecordLocked(taskID, attempt)
	if rec == nil || !slices.Contains(rec.PendingJobIDs, jobID) {
		return nil
	}
	return rec
}

// deliverWaitingJobResult performs the durable-first completion handshake for a
// job that belongs to a parked wait. The result row is appended to the task's
// owned mailbox before the pending ID is removed and the task is woken, and
// the completion notification is acked only after that append lands. A failed
// append keeps the pending ID, leaves the notification unacked, and parks the
// result for retry, so a transient mailbox error cannot lose or misroute the
// only copy of the result.
func (a *MainAgent) deliverWaitingJobResult(payload *tools.JobFinishedPayload, backgroundID string, waitRecord *DurableTaskRecord) bool {
	if a == nil || payload == nil || waitRecord == nil {
		return false
	}
	mailbox := SubAgentMailboxMessage{
		MessageID:    tools.JobResultMessageID(backgroundID),
		Kind:         SubAgentMailboxKindBackgroundResult,
		Priority:     SubAgentMailboxPriorityNotify,
		MessageType:  AgentMessageTypeNotice,
		Summary:      backgroundResultContent(payload),
		TaskID:       waitRecord.TaskID,
		Attempt:      waitRecord.Attempt,
		BackgroundID: backgroundID,
		OwnerAgentID: strings.TrimSpace(waitRecord.LatestInstanceID),
		OwnerTaskID:  waitRecord.TaskID,
	}
	if err := a.prepareWaitingJobResultMailbox(&mailbox); err != nil {
		log.Warnf("failed to persist SubAgent mailbox message message_id=%v task_id=%v kind=%v error=%v", mailbox.MessageID, mailbox.TaskID, mailbox.Kind, err)
		a.emitToTUI(ErrorEvent{Err: fmt.Errorf("SubAgent mailbox durability degraded: %w", err)})
		a.deferWaitingJobResult(payload, mailbox, err)
		return false
	}
	if !payload.UserStopped {
		a.emitToTUI(ToastEvent{Message: fmt.Sprintf("Background job %s finished", backgroundID), Level: backgroundCompletionToastLevel(payload.Status), AgentID: payload.AgentID})
	}
	claimed := a.claimWaitingJobFinished(payload, backgroundID)
	if claimed == nil {
		// The wait converged while the append was in flight. The durable row
		// still knows its original owner, so routing decides what happens next.
		a.deliverSubAgentMailbox(mailbox)
		return true
	}
	if strings.TrimSpace(mailbox.OwnerAgentID) == "" {
		a.deliverSubAgentMailbox(mailbox)
	} else {
		a.enqueueOwnedSubAgentMailbox(mailbox)
	}
	a.convergeWaitingJobWait(claimed.TaskID, claimed.Attempt)
	return true
}

func (a *MainAgent) prepareWaitingJobResultMailbox(msg *SubAgentMailboxMessage) error {
	if a.waitingJobResultPersistHook != nil {
		if err := a.waitingJobResultPersistHook(msg); err != nil {
			return err
		}
	}
	return a.prepareSubAgentMailboxMessage(msg)
}

// deferWaitingJobResult parks a result whose owned-mailbox append failed. The
// pending job ID stays in the durable wait and the notification stays unacked;
// retryPendingWaitingJobResults re-runs the same handshake until it lands.
func (a *MainAgent) deferWaitingJobResult(payload *tools.JobFinishedPayload, mailbox SubAgentMailboxMessage, err error) {
	if a == nil || payload == nil {
		return
	}
	backgroundID := strings.TrimSpace(payload.EffectiveID())
	if backgroundID == "" {
		return
	}
	mailbox.persistPending = true
	mailbox.noteUncertainAppend(err)
	a.waitingJobResultsMu.Lock()
	if a.waitingJobResults == nil {
		a.waitingJobResults = make(map[string]*waitingJobResultRetry)
	}
	entry := a.waitingJobResults[backgroundID]
	if entry == nil {
		entry = &waitingJobResultRetry{payload: payload}
		a.waitingJobResults[backgroundID] = entry
	}
	entry.mailbox = mailbox
	a.waitingJobResultsMu.Unlock()
}

func (a *MainAgent) clearPendingWaitingJobResult(backgroundID string) {
	if a == nil {
		return
	}
	a.waitingJobResultsMu.Lock()
	delete(a.waitingJobResults, strings.TrimSpace(backgroundID))
	a.waitingJobResultsMu.Unlock()
}

// retryPendingWaitingJobResults re-runs the durable-first completion handshake
// for job results whose mailbox append failed. It runs between turns, so a
// transient append error can neither ack the notification away nor stage the
// result into the main transcript, and a successful retry reaches the job's
// original task attempt.
func (a *MainAgent) retryPendingWaitingJobResults() {
	if a == nil {
		return
	}
	a.waitingJobResultsMu.Lock()
	if len(a.waitingJobResults) == 0 {
		a.waitingJobResultsMu.Unlock()
		return
	}
	// Claim the whole backlog so a second drain cannot retry the same
	// completion concurrently; a failed handshake re-adds its entry below.
	pending := a.waitingJobResults
	a.waitingJobResults = nil
	a.waitingJobResultsMu.Unlock()
	for id, entry := range pending {
		if entry == nil || entry.payload == nil {
			a.clearPendingWaitingJobResult(id)
			continue
		}
		waitRecord := a.waitingJobRecordFor(entry.payload, id)
		if waitRecord == nil {
			// The wait is gone (cancelled or settled). Persist a normal
			// main-owned row so the result still lands in a transcript.
			mailbox := entry.mailbox
			mailbox.OwnerAgentID = ""
			mailbox.OwnerTaskID = ""
			mailbox.persistPending = true
			if err := a.prepareWaitingJobResultMailbox(&mailbox); err != nil {
				log.Warnf("retrying SubAgent mailbox persistence failed message_id=%v task_id=%v error=%v", mailbox.MessageID, mailbox.TaskID, err)
				a.emitToTUI(ErrorEvent{Err: fmt.Errorf("SubAgent mailbox durability still degraded: %w", err)})
				a.deferWaitingJobResult(entry.payload, mailbox, err)
				continue
			}
			a.deliverSubAgentMailbox(mailbox)
			a.clearPendingWaitingJobResult(id)
			tools.AckJobFinishedNotification(entry.payload.SessionDir, id)
			continue
		}
		if !a.deliverWaitingJobResult(entry.payload, id, waitRecord) {
			continue
		}
		a.clearPendingWaitingJobResult(id)
		tools.AckJobFinishedNotification(entry.payload.SessionDir, id)
	}
}

// reconcileRestoredWaitingJobTasks converges persisted waits against the
// durable mailbox log. Job identity lives in memory only, so after a restart
// every persisted pending ID is either still running in this session, already
// backed by a durable background-result row, or lost. sessionDir scopes the
// live-job lookup to the restored session: a job from a replaced session that
// reuses the same task ID and attempt cannot keep this wait alive, because its
// completion is dropped as cross-session. A lost result must not silently
// clear the wait: the task settles as failed so its owner can see what
// happened. A durable result whose replay is deferred keeps the wait and is
// reported, so the task does not wake without it.
func (a *MainAgent) reconcileRestoredWaitingJobTasks(sessionDir string, mailboxMsgs []SubAgentMailboxMessage, outbox []tools.JobResultOutboxEntry, outboxErr error, receipts []tools.JobResultOutboxKey, deferredOutbox map[string]error) {
	if a == nil {
		return
	}
	type restoredWait struct {
		attempt uint64
	}
	waits := make(map[string]restoredWait)
	a.subs.mu.RLock()
	for taskID, rec := range a.subs.taskRecords {
		if rec == nil || SubAgentState(strings.TrimSpace(rec.State)) != SubAgentStateWaitingJob {
			continue
		}
		waits[taskID] = restoredWait{attempt: rec.Attempt}
	}
	a.subs.mu.RUnlock()
	for taskID, wait := range waits {
		active := tools.ActiveJobIDsForTask(taskID, wait.attempt, sessionDir)
		a.subs.mu.Lock()
		rec := a.subs.taskRecords[taskID]
		if rec == nil || rec.Attempt != wait.attempt ||
			SubAgentState(strings.TrimSpace(rec.State)) != SubAgentStateWaitingJob {
			a.subs.mu.Unlock()
			continue
		}
		pending := normalizePendingJobIDs(rec.PendingJobIDs)
		remaining := intersectJobIDs(pending, active)
		deferredCause := deferredOutbox[taskID]
		var lost, deferred []string
		for _, id := range pending {
			if slices.Contains(remaining, id) || restoredWaitingJobResultDurable(mailboxMsgs, taskID, wait.attempt, id) ||
				restoredWaitingJobReceiptDurable(receipts, sessionDir, taskID, wait.attempt, id) {
				continue
			}
			if restoredWaitingJobOutboxDurable(outbox, taskID, wait.attempt, id) {
				if deferredCause != nil {
					deferred = append(deferred, id)
				}
				continue
			}
			lost = append(lost, id)
		}
		if len(lost) > 0 && outboxErr != nil {
			// An incomplete outbox enumeration cannot prove the result is gone.
			// Keep the wait and every pending ID intact, and surface the degraded
			// recovery instead of settling the task as failed/lost.
			a.subs.mu.Unlock()
			a.reportWaitingJobRecoveryBlocked(taskID, wait.attempt, lost, outboxErr)
			continue
		}
		if len(lost) > 0 {
			a.subs.mu.Unlock()
			a.settleLostWaitingJobResult(taskID, wait.attempt, lost)
			continue
		}
		if len(deferred) > 0 {
			// The result is durable, but this restore could not prove it was
			// never consumed, so its replay is deferred. Waking the task now
			// would leave it idle without that result.
			a.subs.mu.Unlock()
			a.reportWaitingJobRecoveryBlocked(taskID, wait.attempt, deferred, deferredCause)
			continue
		}
		if len(remaining) > 0 {
			rec.PendingJobIDs = remaining
			a.subs.mu.Unlock()
			continue
		}
		rec.State = string(SubAgentStateIdle)
		rec.ResumePolicy = durableTaskResumePolicy(SubAgentStateIdle)
		rec.PendingJobIDs = nil
		rec.LifecycleRevision++
		rec.UpdatedAt = time.Now()
		a.subs.notifyTaskChangeLocked()
		a.subs.mu.Unlock()
	}
}

func restoredWaitingJobReceiptDurable(receipts []tools.JobResultOutboxKey, sessionDir, taskID string, attempt uint64, jobID string) bool {
	wanted := tools.JobResultOutboxKey{
		SessionDir: strings.TrimSpace(sessionDir),
		TaskID:     strings.TrimSpace(taskID),
		Attempt:    attempt,
		JobID:      strings.TrimSpace(jobID),
	}
	for _, receipt := range receipts {
		if receipt == wanted {
			return true
		}
	}
	return false
}

// settleLostWaitingJobResult commits the durable failed settlement for a
// restored wait whose background result is gone. The settlement journal append
// is a precondition: a strict commit failure keeps the waiting_job record and
// its pending job IDs, so the wait stays visible and the next restore retries
// instead of waking the task without the result it was waiting for.
func (a *MainAgent) settleLostWaitingJobResult(taskID string, attempt uint64, lost []string) {
	reason := fmt.Sprintf("background job result was lost before it could be persisted: %s", strings.Join(lost, ", "))
	guard := func(rec *DurableTaskRecord) bool {
		return rec.Attempt == attempt &&
			SubAgentState(strings.TrimSpace(rec.State)) == SubAgentStateWaitingJob
	}
	if _, err := a.settleDetachedTerminalTaskStrict(taskID, SubAgentStateFailed, reason, reason, guard); err != nil {
		a.reportWaitingJobRecoveryBlocked(taskID, attempt, lost, err)
	}
}

func restoredWaitingJobResultDurable(mailboxMsgs []SubAgentMailboxMessage, taskID string, attempt uint64, jobID string) bool {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return false
	}
	for _, msg := range mailboxMsgs {
		if msg.Kind != SubAgentMailboxKindBackgroundResult || strings.TrimSpace(msg.BackgroundID) != jobID {
			continue
		}
		if strings.TrimSpace(msg.TaskID) != strings.TrimSpace(taskID) || msg.Attempt != attempt {
			continue
		}
		return true
	}
	return false
}

func restoredWaitingJobOutboxDurable(outbox []tools.JobResultOutboxEntry, taskID string, attempt uint64, jobID string) bool {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return false
	}
	for _, entry := range outbox {
		if entry.Key.JobID != jobID {
			continue
		}
		if strings.TrimSpace(entry.Key.TaskID) != strings.TrimSpace(taskID) || entry.Key.Attempt != attempt {
			continue
		}
		return true
	}
	return false
}

// reportWaitingJobRecoveryBlocked keeps the durable wait visible when recovery
// cannot commit its terminal fact: without a complete outbox enumeration or a
// landed settlement append, the task must not settle as lost, and while its
// durable result's replay is deferred, it must not wake without that result.
func (a *MainAgent) reportWaitingJobRecoveryBlocked(taskID string, attempt uint64, pending []string, cause error) {
	err := fmt.Errorf("SubAgent waiting-job recovery is blocked task_id=%v attempt=%d pending=%v: %w", taskID, attempt, pending, cause)
	log.Errorf("%v", err)
	a.emitToTUI(ErrorEvent{Err: err})
}

// waitingJobRecordLocked returns a mutable copy of the record only when it is
// still the exact waiting task attempt the caller observed. The caller must
// hold jobWaitMu.
func (a *MainAgent) waitingJobRecordLocked(taskID string, attempt uint64) *DurableTaskRecord {
	a.subs.mu.RLock()
	rec := cloneDurableTaskRecord(a.subs.taskRecords[taskID])
	a.subs.mu.RUnlock()
	if rec == nil || rec.Attempt != attempt || !isNonTerminalTaskState(rec.State) {
		return nil
	}
	if SubAgentState(strings.TrimSpace(rec.State)) != SubAgentStateWaitingJob {
		return nil
	}
	return rec
}

// persistWaitingJobState makes a waiting_job transition durable before another
// goroutine can act on it. syncSubAgentPersists only marks the registry dirty,
// which is enough for ordinary progress but not for the wait/finish handshake.
func (a *MainAgent) persistWaitingJobState(sub *SubAgent) {
	if a == nil || sub == nil {
		return
	}
	a.syncSubAgentPersists(sub, "")
	if err := a.persistTaskRegistry(); err != nil {
		log.Warnf("failed to persist waiting_job task state task_id=%v error=%v", sub.taskID, err)
	}
}

func intersectJobIDs(pending, active []string) []string {
	if len(pending) == 0 || len(active) == 0 {
		return nil
	}
	out := make([]string, 0, len(pending))
	for _, id := range pending {
		if slices.Contains(active, id) {
			out = append(out, id)
		}
	}
	return normalizePendingJobIDs(out)
}

// removePendingJobID removes exactly one job ID from a record and reports the
// remaining set. The caller holds jobWaitMu and persists before releasing the
// finish that delivered the result.
func removePendingJobID(rec *DurableTaskRecord, jobID string) []string {
	if rec == nil {
		return nil
	}
	jobID = strings.TrimSpace(jobID)
	remaining := make([]string, 0, len(rec.PendingJobIDs))
	for _, id := range rec.PendingJobIDs {
		if id != jobID {
			remaining = append(remaining, id)
		}
	}
	return normalizePendingJobIDs(remaining)
}
