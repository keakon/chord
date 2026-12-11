package agent

import (
	"fmt"
	"strings"
	"time"

	"github.com/keakon/golog/log"
)

func isTerminalSubAgentState(state SubAgentState) bool {
	switch state {
	case SubAgentStateCompleted, SubAgentStateFailed, SubAgentStateCancelled:
		return true
	default:
		return false
	}
}

// terminalStatusAfterCommit returns the state to report after attempting a
// terminal commit: the requested state on success, or the record's actual
// terminal state when an existing settlement won the conflict — reporting the
// requested state then would contradict the record (for example announcing a
// cancel for a task that had already completed).
func (a *MainAgent) terminalStatusAfterCommit(sub *SubAgent, requested SubAgentState, err error) SubAgentState {
	if err == nil {
		return requested
	}
	taskID := ""
	if sub != nil {
		taskID = strings.TrimSpace(sub.taskID)
	}
	rec := a.taskRecordByTaskID(taskID)
	if rec != nil {
		status := SubAgentState(strings.TrimSpace(rec.State))
		summary := rec.LastSummary
		if settlement := rec.LatestSettlement; settlement != nil &&
			settlement.TaskID == taskID && rec.Attempt != 0 && settlement.Attempt == rec.Attempt {
			settledState := SubAgentState(settlement.Outcome)
			if isTerminalSubAgentState(settledState) {
				status = settledState
				summary = settlement.Summary
			}
		}
		if !isTerminalSubAgentState(status) {
			return requested
		}
		// A conflicting settlement returns before updating the runtime. Pin it
		// to the immutable winner, including when the registry's state
		// projection is stale but its current-attempt settlement is present.
		if sub != nil {
			if sub.State() != status && !sub.setState(status, summary) {
				log.Warnf("terminal winner could not be applied to runtime agent=%v task_id=%v state=%v", sub.instanceID, taskID, status)
			}
			if sub.State() == status &&
				(rec.State != string(status) ||
					rec.LastSummary != summary ||
					rec.ResumePolicy != durableTaskResumePolicy(status)) {
				a.syncTaskRecordFromSub(sub, rec.ClosedReason)
			}
		}
		return status
	}
	return requested
}

func (a *MainAgent) commitTerminalTask(sub *SubAgent, state SubAgentState, summary, closedReason string, completion *CompletionEnvelope) (*TaskSettlement, bool, error) {
	return a.commitTerminalTaskFrom(sub, "", state, summary, closedReason, completion)
}

func (a *MainAgent) commitTerminalTaskFrom(sub *SubAgent, from, state SubAgentState, summary, closedReason string, completion *CompletionEnvelope) (*TaskSettlement, bool, error) {
	settlement, durable, err := a.commitTerminalTaskFromCommit(sub, from, state, summary, closedReason, completion)
	if sub != nil && (state == SubAgentStateCancelled ||
		(settlement != nil && settlement.Outcome == string(SubAgentStateCancelled) && durable)) {
		a.appendSubAgentCancellationNotice(sub.instanceID, sub.taskID, 0)
	}
	return settlement, durable, err
}

// commitTerminalTaskFromCommit is commitTerminalTask with an optional runtime-state
// precondition: when from is non-empty the runtime must still be in that state
// for the commit to land. A guarded terminal commit — the live WaitingOwner
// expiry — must not cancel a worker that a concurrent manual reactivation
// already moved back to Running: losing that race would cancel a freshly
// resumed attempt and report an expiry that never happened. The
// compare-and-transition runs under the runtime's own state lock, so it cannot
// be interleaved with the reactivation's own state write.
func (a *MainAgent) commitTerminalTaskFromCommit(sub *SubAgent, from, state SubAgentState, summary, closedReason string, completion *CompletionEnvelope) (*TaskSettlement, bool, error) {
	if a == nil || sub == nil {
		return nil, false, fmt.Errorf("missing task runtime")
	}
	if !isTerminalSubAgentState(state) {
		return nil, false, fmt.Errorf("state %q is not terminal", state)
	}
	taskID := strings.TrimSpace(sub.taskID)
	if taskID == "" {
		return nil, false, fmt.Errorf("missing task ID")
	}
	summary = strings.TrimSpace(summary)
	completion = normalizeCompletionEnvelope(completion)
	if completion != nil && summary == "" {
		summary = completion.Summary
	}

	a.settlementJournalMu.Lock()
	defer a.settlementJournalMu.Unlock()
	sessionDir := a.SessionDir()

	a.subs.mu.RLock()
	previous := cloneDurableTaskRecord(a.subs.taskRecords[taskID])
	a.subs.mu.RUnlock()
	if previous == nil {
		previous = buildTaskRecordFromSub(sub, nil, "", a.explicitUserTurnCount.Load(), time.Now())
	}
	if previous.Attempt == 0 {
		previous.Attempt = 1
	}
	key := taskAttemptKey{TaskID: taskID, Attempt: previous.Attempt}
	a.subs.mu.RLock()
	existing := cloneTaskSettlement(a.subs.settlements[key])
	a.subs.mu.RUnlock()
	terminalRevision := previous.LifecycleRevision + 1
	if existing != nil {
		terminalRevision = existing.TerminalRevision
	}
	settlement := &TaskSettlement{
		TaskID:           taskID,
		Attempt:          previous.Attempt,
		TerminalRevision: terminalRevision,
		Outcome:          string(state),
		Summary:          summary,
		Completion:       completion,
		SettledAt:        time.Now(),
	}
	if completion != nil {
		settlement.ArtifactRefs = completion.Artifacts
		if completion.ResultRef != nil {
			ref := *completion.ResultRef
			settlement.ResultRef = &ref
		}
	}
	// A rejected Complete submission is part of the terminal evidence even
	// though it is not a result: keep its snapshot on the settlement so resume,
	// headless, and the owner can read what was rejected.
	settlement.ArtifactRefs = mergeCompletionRejectionRef(settlement.ArtifactRefs, sub.completionRejectionSnapshot())
	// A terminal result-contract failure carries its machine-readable diagnosis
	// into the settlement, the durable surface resume and headless read.
	if failure := sub.resultContractFailure(); failure != nil {
		settlement.Contract = failure
	}

	durable := false
	var persistErr error
	journalRollbackOffset := int64(-1)
	switch {
	case existing != nil && taskSettlementContentEqual(existing, settlement):
		// Re-committing the same outcome: no new terminal fact, so nothing is
		// appended. The candidate carries the existing revision, which is what
		// makes the comparison above ignore a re-derived revision.
		settlement = existing
		durable = previous.SettlementDurable
		if !durable {
			journalRollbackOffset, persistErr = appendTaskSettlementWithRollbackOffset(sessionDir, settlement)
			durable = persistErr == nil
		}
	case existing != nil && state == SubAgentStateCancelled:
		// A cancel is a request, not an observation: it only applies while the
		// attempt has no terminal outcome. Rewriting a settled outcome here is
		// how a real completion (and its report) turned into a cancel.
		return a.keepSettledTaskOutcome(sub, existing, previous.SettlementDurable)
	default:
		if existing != nil {
			settlement.TerminalRevision = existing.TerminalRevision + 1
		}
		journalRollbackOffset, persistErr = appendTaskSettlementWithRollbackOffset(sessionDir, settlement)
		durable = persistErr == nil
	}
	// The task lifecycle hook fires only when this call's journal append landed:
	// a duplicate of an already-durable settlement appended nothing, and a
	// guarded append that later loses its compare-and-transition is rolled back
	// below, so neither is a new terminal outcome.
	journalAppended := journalRollbackOffset >= 0 && persistErr == nil

	// The settlement journal append is durable before the runtime transitions.
	// A guarded commit that then loses (a concurrent reactivation already moved
	// the runtime out of the expected state, or the attempt changed under us)
	// must roll that append back, exactly like the detached guarded path below;
	// otherwise the journal carries a terminal outcome the runtime never
	// accepted and a restore would read a phantom Cancelled. committed turns
	// true only once the record itself carries the settlement, so a durability
	// degradation of the registry write never triggers the rollback.
	committed := false
	defer func() {
		if !committed {
			rollbackAppendedSettlement(sessionDir, taskID, journalRollbackOffset, persistErr)
		}
	}()
	if hook := a.terminalCommitGuardHook; hook != nil {
		// Test-only deterministic interleaving point: the settlement journal
		// append has landed and the runtime compare-and-transition has not run
		// yet, which is exactly where a concurrent reactivation slips in.
		hook()
	}

	stateChanged := false
	switch {
	case existing != nil && from == "" && sub.State() != state && isTerminalSubAgentState(sub.State()):
		// The settlement, not the state machine, is the authority for terminal
		// outcomes: a later observation (a completion that raced a cancel)
		// supersedes the settled one. The runtime stays inside the terminal set,
		// so forcing the transition cannot resurrect the attempt.
		sub.restoreState(state, summary)
		stateChanged = true
	case from != "":
		stateChanged = sub.setStateFrom(from, state, summary)
	default:
		stateChanged = sub.setState(state, summary)
	}
	if !stateChanged {
		if from != "" {
			return nil, false, fmt.Errorf("terminal state transition for task %s refused: runtime no longer in %q", taskID, from)
		}
		return nil, false, fmt.Errorf("invalid terminal state transition for task %s", taskID)
	}
	a.noteSubAgentStateTransition(sub, state)
	a.persistSubAgentMeta(sub)
	now := time.Now()
	skillSnapshot := sub.parkedSkillSnapshot()
	a.subs.mu.Lock()
	current := a.subs.taskRecords[taskID]
	if current != nil && current.Attempt != 0 && current.Attempt != settlement.Attempt {
		a.subs.mu.Unlock()
		return nil, false, fmt.Errorf("task %s attempt changed during terminal commit", taskID)
	}
	rec := buildTaskRecordFromSub(sub, current, closedReason, a.explicitUserTurnCount.Load(), now)
	rec.skillSnapshot = skillSnapshot
	rec.Attempt = settlement.Attempt
	if rec.LifecycleRevision < settlement.TerminalRevision {
		rec.LifecycleRevision = settlement.TerminalRevision
	}
	rec.State = settlement.Outcome
	rec.ResumePolicy = durableTaskResumePolicy(state)
	rec.PendingJobIDs = nil
	rec.LastSummary = settlement.Summary
	rec.LastCompletion = normalizeCompletionEnvelope(settlement.Completion)
	rec.LastArtifactRefs = mergeArtifactRefs(rec.LastArtifactRefs, settlement.ArtifactRefs)
	rec.LatestSettlement = cloneTaskSettlement(settlement)
	rec.SettlementDurable = durable
	a.subs.taskRecords[taskID] = rec
	a.subs.settlements[key] = cloneTaskSettlement(settlement)
	change := a.workflowTaskChange(rec, a.subs.sessionEpoch)
	a.subs.notifyTaskChangeLocked()
	a.subs.mu.Unlock()

	// The terminal state is committed now: the runtime transitioned, the
	// settlement is in the journal, and the in-memory record carries it. A
	// registry write failure below must not roll the settlement back — it only
	// degrades durability (persistErr is returned so callers can tell a real
	// refusal from a committed-but-degraded outcome).
	committed = true
	if journalAppended {
		a.fireTaskCompleteHook(sessionDir, rec, settlement)
	}
	if err := a.persistTaskRegistry(); err != nil && persistErr == nil {
		persistErr = err
	}
	if persistErr != nil {
		log.Warnf("task settlement durability degraded task_id=%v attempt=%v error=%v", taskID, settlement.Attempt, persistErr)
	}
	if durable {
		a.retireSubTakeoverTask(sub.sessionEpoch, taskID)
	}
	a.notifyWorkflowTaskChanged(change)
	return cloneTaskSettlement(settlement), durable, persistErr
}

// rollbackAppendedSettlement truncates a task-settlement journal append whose
// guarded terminal commit lost after the append landed. The live and detached
// guarded commits share the shape: they append/fsync the settlement before the
// compare-and-transition, so an append whose transition backs off (the runtime
// left the expected state, the attempt changed, or the record guard failed)
// must be rolled back or a restore would read a terminal outcome the runtime
// never accepted. persistErr guards the case where the append itself failed
// (no line landed, offset is -1) and must not be "rolled back" into earlier
// rows.
func rollbackAppendedSettlement(sessionDir, taskID string, journalRollbackOffset int64, persistErr error) {
	if journalRollbackOffset < 0 || persistErr != nil {
		return
	}
	if err := truncateTaskSettlementJournal(sessionDir, journalRollbackOffset); err != nil {
		// The journal now carries a settlement the registry never saw; a
		// later restore reconciles it, but flag the divergence loudly.
		log.Errorf("failed to roll back guarded task settlement task_id=%v error=%v", taskID, err)
	}
}

// taskCommittedToState reports whether the in-memory durable record already
// carries the given terminal outcome as its settlement, independent of whether
// the registry write succeeded. commitTerminalTaskFrom commits the runtime and
// the record before attempting persistTaskRegistry, so a caller that must tell
// a refused commit apart from a committed-but-durability-degraded one reads the
// record instead of treating any non-nil error as "nothing was committed".
func (a *MainAgent) taskCommittedToState(taskID string, state SubAgentState) bool {
	taskID = strings.TrimSpace(taskID)
	if a == nil || taskID == "" {
		return false
	}
	a.subs.mu.RLock()
	rec := cloneDurableTaskRecord(a.subs.taskRecords[taskID])
	a.subs.mu.RUnlock()
	return rec != nil && rec.State == string(state) && rec.LatestSettlement != nil
}

// keepSettledTaskOutcome returns the settlement that already decided this
// attempt's outcome and pins the runtime to it. A cancel request that loses to a
// settled outcome must not touch the journal: the earlier observation is the
// truth, and a second line would only make a restore re-derive the same
// decision.
func (a *MainAgent) keepSettledTaskOutcome(sub *SubAgent, settled *TaskSettlement, durable bool) (*TaskSettlement, bool, error) {
	outcome := SubAgentState(settled.Outcome)
	if sub != nil && sub.State() != outcome && !sub.setState(outcome, settled.Summary) {
		log.Warnf("settled task outcome could not be applied to runtime agent=%v task_id=%v state=%v", sub.instanceID, sub.TaskID(), outcome)
	}
	return cloneTaskSettlement(settled), durable, nil
}

// settleDetachedTerminalTask commits a terminal outcome for a task whose
// SubAgent runtime is gone (parked or already released). It maintains the
// invariant that a terminal record state always has a matching settlement —
// collect and retention only trust settlements, so a bare record-state flip
// would leave waiters blocked until timeout and the record unarchivable. If
// the attempt was already settled, the existing settlement wins and the record
// mirrors its outcome instead of the requested state: an earlier real
// completion must not be rewritten into a cancel, and restore-time repair
// would revert such a rewrite anyway.
func (a *MainAgent) settleDetachedTerminalTask(taskID string, state SubAgentState, summary, closedReason string) SubAgentState {
	return a.settleDetachedTerminalTaskGuarded(taskID, state, summary, closedReason, nil)
}

func (a *MainAgent) settleDetachedTerminalTaskGuarded(taskID string, state SubAgentState, summary, closedReason string, guard func(*DurableTaskRecord) bool) SubAgentState {
	outcome, _ := a.settleDetachedTerminalTaskCommit(taskID, state, summary, closedReason, guard, false)
	if outcome == SubAgentStateCancelled {
		if record := a.taskRecordByTaskID(taskID); record != nil {
			a.appendSubAgentCancellationNotice(record.LatestInstanceID, taskID, record.CancellationDroppedInputs)
		}
	}
	return outcome
}

// settleDetachedTerminalTaskStrict commits a detached terminal settlement only
// once its journal append landed. The generic guarded commit still mutates the
// record and clears its pending job IDs when the append fails, which is
// acceptable for a task that is already settling; a recovery path that must
// keep a durable wait intact until its terminal fact is durable uses this
// strict form instead.
func (a *MainAgent) settleDetachedTerminalTaskStrict(taskID string, state SubAgentState, summary, closedReason string, guard func(*DurableTaskRecord) bool) (SubAgentState, error) {
	outcome, err := a.settleDetachedTerminalTaskCommit(taskID, state, summary, closedReason, guard, true)
	if err == nil && outcome == SubAgentStateCancelled {
		if record := a.taskRecordByTaskID(taskID); record != nil {
			a.appendSubAgentCancellationNotice(record.LatestInstanceID, taskID, record.CancellationDroppedInputs)
		}
	}
	return outcome, err
}

// settleDetachedTerminalTaskCommit is settleDetachedTerminalTask with an
// optional precondition. The guard re-runs against the current record under
// settlementJournalMu — once after the record is read and again inside the
// final registry commit — so a caller that decided to settle from a stale
// scan (the WaitingOwner expiry sweep) backs off when the task was revived
// in between instead of minting a cancel for a live attempt. strict makes
// durability a precondition instead of a degradation: a failed journal append
// leaves the record and its pending job IDs untouched and reports the error.
func (a *MainAgent) settleDetachedTerminalTaskCommit(taskID string, state SubAgentState, summary, closedReason string, guard func(*DurableTaskRecord) bool, strict bool) (SubAgentState, error) {
	taskID = strings.TrimSpace(taskID)
	if a == nil || taskID == "" || !isTerminalSubAgentState(state) {
		return "", nil
	}
	summary = strings.TrimSpace(summary)

	a.settlementJournalMu.Lock()
	defer a.settlementJournalMu.Unlock()
	sessionDir := a.SessionDir()

	a.subs.mu.RLock()
	previous := cloneDurableTaskRecord(a.subs.taskRecords[taskID])
	a.subs.mu.RUnlock()
	if previous == nil {
		return "", nil
	}
	if guard != nil && !guard(previous) {
		return "", nil
	}
	attempt := previous.Attempt
	if attempt == 0 {
		attempt = 1
	}
	key := taskAttemptKey{TaskID: taskID, Attempt: attempt}
	a.subs.mu.RLock()
	existing := cloneTaskSettlement(a.subs.settlements[key])
	a.subs.mu.RUnlock()
	if existing == nil && previous.LatestSettlement != nil && previous.LatestSettlement.Attempt == attempt {
		existing = cloneTaskSettlement(previous.LatestSettlement)
	}

	// A cancel is a request with a precondition: it only applies while the
	// attempt has no terminal outcome. A settled outcome keeps its own,
	// otherwise the sweep or a parked-worker stop would rewrite a real
	// completion into a cancel.
	settleState := state
	if state == SubAgentStateCancelled {
		if existing != nil && existing.Outcome != string(state) {
			return SubAgentState(existing.Outcome), nil
		}
		// A terminal record without a settlement is a durability gap (for
		// example a completion mailbox replayed after a crash), not a live
		// task: mint the settlement from the record's own outcome so a later
		// cancel or sweep cannot rewrite a real completion — the same rule the
		// existing settlement above gets.
		if existing == nil {
			if recorded := SubAgentState(strings.TrimSpace(previous.State)); isTerminalSubAgentState(recorded) && recorded != state {
				settleState = recorded
				summary = strings.TrimSpace(previous.LastSummary)
			}
		}
	}

	settlement := existing
	durable := previous.SettlementDurable
	minted := false
	if settlement == nil {
		settlement = &TaskSettlement{
			TaskID:           taskID,
			Attempt:          attempt,
			TerminalRevision: previous.LifecycleRevision + 1,
			Outcome:          string(settleState),
			Summary:          summary,
			SettledAt:        time.Now(),
		}
		minted = true
	} else if settlement.Outcome != string(state) {
		// The last settlement wins, but only for a real observation: the cancel
		// guard above already refused to rewrite a settled outcome, so a
		// different outcome here is a later completed/failed fact.
		settlement = &TaskSettlement{
			TaskID:           taskID,
			Attempt:          attempt,
			TerminalRevision: existing.TerminalRevision + 1,
			Outcome:          string(state),
			Summary:          summary,
			SettledAt:        time.Now(),
		}
		minted = true
		durable = false
	}
	if minted {
		// closeExternalWorker persists the completion envelope on the record
		// before minting the settlement. A new settlement must carry that
		// envelope forward: replacing it with nil would erase result_type,
		// result_ref, files_changed and the checkout baseline from the durable
		// record that restore and coordination read. This applies to a
		// superseding settlement too — an external worker that reports a
		// completion after its attempt settled as cancelled still owns the
		// report the record is holding for it.
		settlement.Completion = normalizeCompletionEnvelope(previous.LastCompletion)
		settlement.ArtifactRefs = mergeArtifactRefs(nil, previous.LastArtifactRefs)
		if settlement.Completion != nil && settlement.Completion.ResultRef != nil {
			ref := *settlement.Completion.ResultRef
			settlement.ResultRef = &ref
		}
	}
	var persistErr error
	journalRollbackOffset := int64(-1)
	// A minted settlement was never appended for this attempt, even when the
	// record still carries an older attempt's durable flag.
	if !durable || minted {
		journalRollbackOffset, persistErr = appendTaskSettlementWithRollbackOffset(sessionDir, settlement)
		durable = persistErr == nil
	}
	if strict && persistErr != nil {
		// A strict caller keeps its durable wait intact instead of replacing it
		// with a terminal fact that never landed.
		return "", fmt.Errorf("append task settlement for task %s attempt %d: %w", taskID, attempt, persistErr)
	}
	// The task lifecycle hook fires only when this call's journal append landed
	// and the record commit below accepts it: an already-durable settlement
	// appended nothing, and the guarded back-off below rolls the append back.
	journalAppended := journalRollbackOffset >= 0 && persistErr == nil

	a.subs.mu.Lock()
	rec := a.subs.taskRecords[taskID]
	if rec == nil || (rec.Attempt != 0 && rec.Attempt != attempt) || (guard != nil && !guard(rec)) {
		a.subs.mu.Unlock()
		rollbackAppendedSettlement(sessionDir, taskID, journalRollbackOffset, persistErr)
		return "", nil
	}
	next := cloneDurableTaskRecord(rec)
	next.Attempt = attempt
	if next.LifecycleRevision < settlement.TerminalRevision {
		next.LifecycleRevision = settlement.TerminalRevision
	}
	next.State = settlement.Outcome
	next.ResumePolicy = durableTaskResumePolicy(SubAgentState(settlement.Outcome))
	next.PendingJobIDs = nil
	if settlement.Summary != "" {
		next.LastSummary = settlement.Summary
	}
	next.LastCompletion = normalizeCompletionEnvelope(settlement.Completion)
	next.LastArtifactRefs = mergeArtifactRefs(next.LastArtifactRefs, settlement.ArtifactRefs)
	if settlement.Outcome == string(state) {
		next.ClosedReason = blankToDefault(closedReason, next.ClosedReason)
	} else if strings.TrimSpace(next.ClosedReason) == "" {
		next.ClosedReason = settlement.Summary
	}
	next.LatestSettlement = cloneTaskSettlement(settlement)
	next.SettlementDurable = durable
	next.RuntimeParked = true
	next.UpdatedAt = time.Now()
	a.subs.taskRecords[taskID] = next
	a.subs.settlements[key] = cloneTaskSettlement(settlement)
	epoch := a.subs.sessionEpoch
	change := a.workflowTaskChange(next, epoch)
	a.subs.notifyTaskChangeLocked()
	a.subs.mu.Unlock()

	if journalAppended {
		a.fireTaskCompleteHook(sessionDir, next, settlement)
	}
	if err := a.persistTaskRegistry(); err != nil && persistErr == nil {
		persistErr = err
	}
	if persistErr != nil {
		log.Warnf("detached task settlement durability degraded task_id=%v attempt=%v error=%v", taskID, attempt, persistErr)
	}
	if durable {
		a.retireSubTakeoverTask(epoch, taskID)
	}
	a.notifyWorkflowTaskChanged(change)
	return SubAgentState(settlement.Outcome), nil
}

func (a *MainAgent) retryTaskSettlementDurability(key taskAttemptKey) (*DurableTaskRecord, error) {
	record, err := a.retryTaskSettlementDurabilityCommit(key)
	if err == nil && record != nil && record.State == string(SubAgentStateCancelled) && record.SettlementDurable {
		a.appendSubAgentCancellationNotice(record.LatestInstanceID, record.TaskID, record.CancellationDroppedInputs)
	}
	return record, err
}

func (a *MainAgent) retryTaskSettlementDurabilityCommit(key taskAttemptKey) (*DurableTaskRecord, error) {
	taskID := key.TaskID
	a.settlementJournalMu.Lock()
	defer a.settlementJournalMu.Unlock()
	sessionDir := a.SessionDir()
	a.subs.mu.RLock()
	rec := cloneDurableTaskRecord(a.subs.taskRecords[taskID])
	a.subs.mu.RUnlock()
	if rec == nil {
		return nil, fmt.Errorf("unknown task_id %q", taskID)
	}
	if rec.Attempt != key.Attempt {
		return rec, fmt.Errorf("task %s attempt changed before settlement checkpoint", taskID)
	}
	if rec.SettlementDurable {
		return rec, nil
	}
	settlement := cloneTaskSettlement(rec.LatestSettlement)
	if settlement == nil {
		if !isTerminalSubAgentState(SubAgentState(rec.State)) {
			return rec, fmt.Errorf("task %s has no complete terminal settlement to checkpoint", taskID)
		}
		revision := rec.LifecycleRevision
		if revision == 0 {
			revision = 1
		}
		settledAt := rec.UpdatedAt
		if settledAt.IsZero() {
			settledAt = rec.CreatedAt
		}
		if settledAt.IsZero() {
			settledAt = time.Now()
		}
		settlement = &TaskSettlement{
			TaskID:           rec.TaskID,
			Attempt:          rec.Attempt,
			TerminalRevision: revision,
			Outcome:          rec.State,
			Summary:          rec.LastSummary,
			Completion:       rec.LastCompletion,
			ArtifactRefs:     rec.LastArtifactRefs,
			SettledAt:        settledAt,
		}
		if rec.LastCompletion != nil && rec.LastCompletion.ResultRef != nil {
			ref := *rec.LastCompletion.ResultRef
			settlement.ResultRef = &ref
		}
	}
	offset, err := appendTaskSettlementWithRollbackOffset(sessionDir, settlement)
	if err != nil {
		return rec, err
	}
	a.subs.mu.Lock()
	current := cloneDurableTaskRecord(a.subs.taskRecords[taskID])
	if current == nil || current.Attempt != settlement.Attempt {
		a.subs.mu.Unlock()
		rollbackAppendedSettlement(sessionDir, taskID, offset, nil)
		return rec, fmt.Errorf("task %s attempt changed during settlement checkpoint", taskID)
	}
	current.LatestSettlement = cloneTaskSettlement(settlement)
	current.SettlementDurable = true
	if current.LifecycleRevision < settlement.TerminalRevision {
		current.LifecycleRevision = settlement.TerminalRevision
	}
	a.subs.taskRecords[taskID] = current
	a.subs.settlements[key] = cloneTaskSettlement(settlement)
	epoch := a.subs.sessionEpoch
	change := a.workflowTaskChange(current, epoch)
	a.subs.notifyTaskChangeLocked()
	a.subs.mu.Unlock()
	if offset >= 0 {
		a.fireTaskCompleteHook(sessionDir, current, settlement)
	}
	if err := a.persistTaskRegistry(); err != nil {
		log.Warnf("settlement journal recovered but task registry cache remains stale task_id=%v error=%v", taskID, err)
	}
	a.retireSubTakeoverTask(epoch, taskID)
	a.notifyWorkflowTaskChanged(change)
	return cloneDurableTaskRecord(current), nil
}
