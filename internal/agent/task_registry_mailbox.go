package agent

import (
	"strings"
	"time"
)

func (a *MainAgent) syncTaskRecordFromMailbox(msg SubAgentMailboxMessage) {
	if a == nil {
		return
	}
	if msg.RetainForOwner {
		// A retained parent-cancel result is addressed to the task that
		// produced the job: TaskID and OwnerTaskID are the same by design. Its
		// owner fields describe the destination queue, not the task's parent,
		// so syncing them would make the task own itself and break every later
		// control call. The mailbox log remains the durable record.
		return
	}
	taskID := strings.TrimSpace(msg.TaskID)
	if taskID == "" {
		return
	}
	now := time.Now()
	currentTurn := a.explicitUserTurnCount.Load()
	a.subs.mu.Lock()
	if a.subs.taskRecords == nil {
		a.subs.taskRecords = make(map[string]*DurableTaskRecord)
	}
	rec := cloneDurableTaskRecord(a.subs.taskRecords[taskID])
	if rec == nil {
		rec = &DurableTaskRecord{TaskID: taskID, CreatedAt: now, CreatedTurn: currentTurn}
	}
	if msg.Attempt != 0 && msg.Attempt != rec.Attempt {
		a.subs.mu.Unlock()
		return
	}
	if strings.TrimSpace(msg.AgentID) != "" {
		rec.LatestInstanceID = strings.TrimSpace(msg.AgentID)
		rec.InstanceHistory = append(rec.InstanceHistory, rec.LatestInstanceID)
		rec.InstanceHistory = dedupeTaskInstanceHistory(rec.InstanceHistory)
	}
	// A background_result produced by the task itself (a waiting_job or
	// waiting_owner job) addresses its own queue: TaskID and OwnerTaskID are
	// the same by design, so the owner fields describe routing, not the task's
	// parent. Projecting them would overwrite the record's real parent
	// ownership and make later control calls treat the task as its own owner.
	selfOwnedResult := msg.Kind == SubAgentMailboxKindBackgroundResult &&
		taskID == strings.TrimSpace(msg.OwnerTaskID)
	if !selfOwnedResult {
		if strings.TrimSpace(msg.OwnerAgentID) != "" {
			rec.OwnerAgentID = strings.TrimSpace(msg.OwnerAgentID)
		}
		if strings.TrimSpace(msg.OwnerTaskID) != "" {
			rec.OwnerTaskID = strings.TrimSpace(msg.OwnerTaskID)
		}
	}
	// A mailbox row is evidence, not the authority for a terminal outcome: the
	// settlement commit decides that. Once this attempt has a durable
	// settlement, letting a mailbox flip the record would put the projection
	// ahead of (or against) the journal — the shape where a record showed
	// completed while its settlement said cancelled. Before the settlement is
	// durable the write is the pending-terminal signal a crash recovery reads
	// (mailbox durable, settlement lost), so it stays.
	settledOutcome := rec.SettlementDurable && rec.LatestSettlement != nil &&
		rec.LatestSettlement.Attempt != 0 && rec.LatestSettlement.Attempt == rec.Attempt
	// A completion/blocked row carries the same terminal facts the settlement
	// owns, so it must not overwrite them once the settlement is durable; the
	// commit that follows writes them. Progress and notice rows keep their
	// summary: those are live descriptions, not terminal outcomes.
	terminalRow := msg.Kind == SubAgentMailboxKindCompleted ||
		msg.Kind == SubAgentMailboxKindBlocked || msg.Kind == SubAgentMailboxKindDecisionRequired
	applyTerminalFacts := !terminalRow || !settledOutcome
	if strings.TrimSpace(msg.Summary) != "" && applyTerminalFacts {
		rec.LastSummary = strings.TrimSpace(msg.Summary)
	}
	if strings.TrimSpace(msg.MessageID) != "" {
		rec.LastMailboxID = strings.TrimSpace(msg.MessageID)
	}
	if msg.Completion != nil && applyTerminalFacts {
		rec.LastCompletion = normalizeCompletionEnvelope(msg.Completion)
		if rec.LastCompletion != nil {
			rec.LastArtifactRefs = mergeArtifactRefs(rec.LastArtifactRefs, rec.LastCompletion.Artifacts)
		}
	}
	switch msg.Kind {
	case SubAgentMailboxKindCompleted:
		if msg.ReportOnly {
			// A notify may describe itself as "completed", but a running
			// worker's self-report is display text, not a terminal event: only
			// the genuine completion mailbox (built by handleAgentDone from a
			// real Complete) may move the record to completed. Honoring the
			// forged kind here would let join skip a still-running child and
			// let a later restore synthesize a settlement for work that never
			// finished.
			break
		}
		if settledOutcome {
			break
		}
		// The attempt gate above already returned on a mismatched non-zero
		// attempt, so the message is authoritative for this record here.
		rec.State = string(SubAgentStateCompleted)
		rec.ResumePolicy = taskResumePolicyNotify
		rec.PendingJobIDs = nil
	case SubAgentMailboxKindBlocked, SubAgentMailboxKindDecisionRequired:
		if msg.ReportOnly {
			// Same report-only rule: kind=blocked/decision_required on a
			// notify is the worker describing itself, not the escalation state
			// change handleEscalate records.
			break
		}
		if settledOutcome {
			break
		}
		rec.State = string(SubAgentStateWaitingOwner)
		rec.ResumePolicy = taskResumePolicyNotify
		rec.PendingJobIDs = nil
	case SubAgentMailboxKindProgress:
		// A registration written before startRuntime records the runtime's
		// default idle state. Real progress is authoritative: promote it (and
		// a legacy empty record) so a running external task is never persisted
		// as idle.
		if rec.State == "" || rec.State == string(SubAgentStateIdle) {
			rec.State = string(SubAgentStateRunning)
			rec.ResumePolicy = taskResumePolicyLiveOnly
		}
	}
	rec.LastUpdatedTurn = currentTurn
	rec.UpdatedAt = now
	rec.LifecycleRevision++
	if live := a.subs.runtimeLocked(rec.LatestInstanceID); live == nil {
		rec.RuntimeParked = true
	}
	a.subs.taskRecords[taskID] = rec
	a.subs.notifyTaskChangeLocked()
	a.subs.mu.Unlock()
	a.persistTaskRegistry()
}
