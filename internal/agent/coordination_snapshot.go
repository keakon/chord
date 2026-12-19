package agent

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/keakon/chord/internal/tools"
)

const (
	coordinationSnapshotMaxTasks        = 8
	coordinationSnapshotSummaryMaxRunes = 160
	// Per-list cap for the completion lists a task contributes to the
	// coordination snapshot. One task's file evidence and reports supplement
	// the terminal state, so a small bound keeps a
	// single verbose completion from dominating the overlay token budget under
	// the 8-task ceiling; the truncated tail stays visible through the
	// "...N more" hint.
	coordinationSnapshotMaxListItems    = 3
	coordinationSnapshotStallAfter      = 10 * time.Minute
	coordinationSnapshotRecentTaskTurns = uint64(1)
	// subAgentToolHeartbeatInterval is how often the activity heartbeat is
	// refreshed while a SubAgent tool call executes. A single long-running
	// tool (a slow build, a full test run) can exceed the stall threshold on
	// its own; the interval stays far under coordinationSnapshotStallAfter so
	// the watchdog never sees a stale heartbeat mid-tool.
	subAgentToolHeartbeatInterval = coordinationSnapshotStallAfter / 6
	// SubAgentStallResolvedSubtype marks the risk_alert that closes a stall
	// episode whose earlier alert the owner was shown; the TUI renders it
	// distinctly from the still-active AGENT BLOCKED alert.
	SubAgentStallResolvedSubtype = "stall_resolved"
)

func truncateCoordinationSnapshotText(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}

// joinCoordinationSnapshotItems joins a reported completion list for the
// coordination snapshot under the per-list length cap, mirroring the style of
// the rune-truncated summary: the retained head is joined verbatim and an
// explicit "...N more" hint reports how many items were cut, so the reader
// still knows the list continues past the cap.
func joinCoordinationSnapshotItems(items []string) string {
	if len(items) == 0 {
		return ""
	}
	if len(items) <= coordinationSnapshotMaxListItems {
		return strings.Join(items, ", ")
	}
	joined := strings.Join(items[:coordinationSnapshotMaxListItems], ", ")
	return joined + fmt.Sprintf(", ...%d more", len(items)-coordinationSnapshotMaxListItems)
}

// completionAlreadyDeliveredByMailbox reports whether a terminal completion's
// fact is already expressed in the current request by its own completed
// mailbox text. When the mailbox that recorded the completion is already part
// of the request (delivered as a pending batch now or durable in the
// conversation), re-listing the task in the coordination snapshot would bill
// the same completion fact to the model twice. Non-terminal tasks are never
// elided here: their snapshot entry is ongoing coordination state, not a
// delivered mailbox fact.
func completionAlreadyDeliveredByMailbox(rec *DurableTaskRecord, injectedMailboxIDs map[string]struct{}) bool {
	if len(injectedMailboxIDs) == 0 {
		return false
	}
	if rec == nil || strings.TrimSpace(rec.State) != string(SubAgentStateCompleted) {
		return false
	}
	mailboxID := strings.TrimSpace(rec.LastMailboxID)
	if mailboxID == "" {
		return false
	}
	_, ok := injectedMailboxIDs[mailboxID]
	return ok
}

// isRelevantCoordinationTask reports whether a task record carries something
// the owner must act on or be told about. A worker that is merely running is
// not coordination state: like a native SubAgent, an external worker reports
// only through Notify, a terminal outcome, or a stall alert, so listing its
// progress would turn the owner into a poller and bill routine tool activity to
// every request. The same rule hides the turns counters below, which only ever
// measured that polling.
func isRelevantCoordinationTask(rec *DurableTaskRecord, currentTurn uint64) bool {
	if rec == nil || strings.TrimSpace(rec.TaskID) == "" {
		return false
	}
	switch SubAgentState(strings.TrimSpace(rec.State)) {
	case SubAgentStateWaitingOwner, SubAgentStateWaitingDescendant:
		return true
	}
	if strings.TrimSpace(rec.SuspectedStallReason) != "" {
		return true
	}
	if strings.TrimSpace(rec.LastMailboxID) != "" && rec.LastUpdatedTurn+coordinationSnapshotRecentTaskTurns >= currentTurn {
		return true
	}
	if strings.TrimSpace(rec.State) == string(SubAgentStateCompleted) && rec.ResumePolicy == taskResumePolicyNotify && rec.LastUpdatedTurn+coordinationSnapshotRecentTaskTurns >= currentTurn {
		return true
	}
	return false
}

// buildCoordinationSnapshotOverlayForRequest formats the relevant task records
// for the request being assembled. It is deliberately side-effect free: stall
// markers are refreshed by the caller at the request-dispatch boundary
// (buildTurnOverlayMessages) before this formatter runs, and
// injectedMailboxIDs carries the mailbox message IDs already part of the
// request's context so a terminal completion whose mailbox text is in the same
// request is not listed a second time.
func (a *MainAgent) buildCoordinationSnapshotOverlayForRequest(injectedMailboxIDs map[string]struct{}) string {
	block, _ := a.buildCoordinationSnapshotOverlayForRequestWithArtifactRefs(injectedMailboxIDs)
	return block
}

func (a *MainAgent) buildCoordinationSnapshotOverlayForRequestWithArtifactRefs(injectedMailboxIDs map[string]struct{}) (string, []tools.ArtifactRef) {
	if a == nil {
		return "", nil
	}
	currentTurn := a.explicitUserTurnCount.Load()
	a.subs.mu.RLock()
	records := make([]*DurableTaskRecord, 0, len(a.subs.taskRecords))
	for _, rec := range a.subs.taskRecords {
		if clone := cloneDurableTaskRecord(rec); clone != nil && isRelevantCoordinationTask(clone, currentTurn) {
			if completionAlreadyDeliveredByMailbox(clone, injectedMailboxIDs) {
				continue
			}
			records = append(records, clone)
		}
	}
	a.subs.mu.RUnlock()
	if len(records) == 0 {
		return "", nil
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].LastUpdatedTurn != records[j].LastUpdatedTurn {
			return records[i].LastUpdatedTurn > records[j].LastUpdatedTurn
		}
		return records[i].TaskID < records[j].TaskID
	})
	if len(records) > coordinationSnapshotMaxTasks {
		records = records[:coordinationSnapshotMaxTasks]
	}

	var b strings.Builder
	var artifactRefs []tools.ArtifactRef
	readerVisible := a.MainToolVisible(tools.NameReadArtifact)
	b.WriteString("SubAgent coordination snapshot (runtime task state and worker reports; use for orchestration, do not expose internal ids unless needed):")
	for _, rec := range records {
		b.WriteString("\n- task_id: ")
		b.WriteString(rec.TaskID)
		if strings.TrimSpace(rec.AgentDefName) != "" {
			b.WriteString(" agent_type: ")
			b.WriteString(rec.AgentDefName)
		}
		if strings.TrimSpace(rec.LatestInstanceID) != "" {
			b.WriteString(" agent_id: ")
			b.WriteString(rec.LatestInstanceID)
		}
		if strings.TrimSpace(rec.State) != "" {
			b.WriteString(" state: ")
			b.WriteString(rec.State)
		}
		if strings.TrimSpace(rec.OwnerAgentID) != "" {
			b.WriteString(" owner_agent_id: ")
			b.WriteString(rec.OwnerAgentID)
		}
		if strings.TrimSpace(rec.OwnerTaskID) != "" {
			b.WriteString(" owner_task_id: ")
			b.WriteString(rec.OwnerTaskID)
		}
		if strings.TrimSpace(rec.PlanTaskRef) != "" {
			b.WriteString(" plan_ref: ")
			b.WriteString(rec.PlanTaskRef)
		}
		if strings.TrimSpace(rec.SemanticTaskKey) != "" {
			b.WriteString(" semantic_key: ")
			b.WriteString(rec.SemanticTaskKey)
		}
		if strings.TrimSpace(rec.LastSummary) != "" {
			b.WriteString("\n  summary: ")
			b.WriteString(truncateCoordinationSnapshotText(rec.LastSummary, coordinationSnapshotSummaryMaxRunes))
		}
		if rec.LastCompletion != nil {
			if rec.LastCompletion.BlockedReason != "" {
				b.WriteString("\n  blocked_reason: ")
				b.WriteString(truncateCoordinationSnapshotText(rec.LastCompletion.BlockedReason, coordinationSnapshotSummaryMaxRunes))
			}
			if rec.LastCompletion.ResultType != "" {
				b.WriteString("\n  result_type: ")
				b.WriteString(rec.LastCompletion.ResultType)
			}
			if rec.LastCompletion.FileAttributionIncomplete {
				b.WriteString("\n  file_attribution_incomplete: true")
			}
			if rec.LastCompletion.ResultRef != nil {
				if citation := formatResultRefCitation(rec.LastCompletion.ResultRef, rec.LastCompletion.ResultType, readerVisible); citation != "" {
					b.WriteString("\n  result_ref: ")
					b.WriteString(citation)
					artifactRefs = append(artifactRefs, tools.ArtifactRefFromResult(*rec.LastCompletion.ResultRef))
				}
			}
			if len(rec.LastCompletion.ActualFilesChanged) > 0 {
				b.WriteString("\n  actual_files_changed: ")
				b.WriteString(joinCoordinationSnapshotItems(rec.LastCompletion.ActualFilesChanged))
			}
			if len(rec.LastCompletion.ReportedFilesChanged) > 0 {
				b.WriteString("\n  reported_files_changed: ")
				b.WriteString(joinCoordinationSnapshotItems(rec.LastCompletion.ReportedFilesChanged))
			}
			for _, line := range completionFileDiffLines(rec.LastCompletion, "  ") {
				b.WriteString("\n")
				b.WriteString(line)
			}
			if len(rec.LastCompletion.RemainingLimitations) > 0 {
				b.WriteString("\n  remaining_limitations: ")
				b.WriteString(joinCoordinationSnapshotItems(rec.LastCompletion.RemainingLimitations))
			}
			if len(rec.LastCompletion.KnownRisks) > 0 {
				b.WriteString("\n  known_risks: ")
				b.WriteString(joinCoordinationSnapshotItems(rec.LastCompletion.KnownRisks))
			}
		}
		refs := tools.NormalizeArtifactRefs(rec.LastArtifactRefs)
		if len(refs) > 0 {
			parts := make([]string, 0, len(refs))
			for _, ref := range refs {
				if citation := formatArtifactRefCitation(ref, readerVisible); citation != "" {
					parts = append(parts, citation)
					artifactRefs = append(artifactRefs, ref)
				}
			}
			if len(parts) > 0 {
				b.WriteString("\n  artifact_refs: ")
				b.WriteString(strings.Join(parts, ", "))
			}
		}
		if strings.TrimSpace(rec.SuspectedStallReason) != "" {
			b.WriteString("\n  suspected_stall: ")
			b.WriteString(rec.SuspectedStallReason)
		}
	}
	return b.String(), tools.NormalizeArtifactRefs(artifactRefs)
}

// runningRuntimeStallReason reports why a live Running runtime is suspected of
// stalling, or "" while it is healthy. It works through the shared runtime
// interface so an external coding-agent worker is watched under the same
// threshold as a SubAgent. It compares the worker's activity heartbeat —
// refreshed on state transitions AND real progress — against the wall clock, so
// a busy worker that merely stays in Running is never flagged, while one that
// has produced no state change and no activity for the full threshold is. Only
// slot holders are coordination-tracked work.
func runningRuntimeStallReason(rt subAgentRuntime, now time.Time) string {
	if rt == nil || !rt.slotHeld() {
		return ""
	}
	var lastActivity time.Time
	if sub := asSubAgent(rt); sub != nil {
		var attemptDeadline time.Time
		lastActivity, attemptDeadline = sub.llmAttemptActivity()
		if now.Before(attemptDeadline) || !sub.llmCoolingWaitDeadline().IsZero() {
			return ""
		}
	} else {
		lastActivity = rt.StateChangedAt()
	}
	if now.Sub(lastActivity) > coordinationSnapshotStallAfter {
		return "running with no recent state/progress update"
	}
	return ""
}

// updateSubAgentStallMarkers recomputes the SuspectedStallReason stored on each
// coordination task record from the live worker's current state and activity
// heartbeat. It is the only writer of that marker and is invoked at the main
// request-dispatch boundary (buildTurnOverlayMessages) so the coordination
// snapshot that reads the marker for relevance and rendering always sees a
// fresh evaluation; buildCoordinationSnapshotOverlayForRequest itself stays
// read-only.
func (a *MainAgent) updateSubAgentStallMarkers() {
	if a == nil {
		return
	}
	now := time.Now()
	a.subs.mu.Lock()
	defer a.subs.mu.Unlock()
	for taskID, rec := range a.subs.taskRecords {
		if rec == nil {
			continue
		}
		reason := ""
		if rt := a.subs.runtimeLocked(rec.LatestInstanceID); rt != nil {
			switch rt.State() {
			case SubAgentStateWaitingOwner:
				reason = ""
			case SubAgentStateWaitingDescendant:
				if len(a.outstandingJoinChildTaskIDsLocked(rt.TaskID())) == 0 && now.Sub(rt.StateChangedAt()) > coordinationSnapshotStallAfter {
					reason = "waiting_descendant without active child progress"
				}
			case SubAgentStateRunning:
				reason = runningRuntimeStallReason(rt, now)
			}
		}
		if rec.SuspectedStallReason != reason {
			next := cloneDurableTaskRecord(rec)
			next.SuspectedStallReason = reason
			next.UpdatedAt = now
			a.subs.taskRecords[taskID] = next
		}
	}
}
