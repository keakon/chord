package agent

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/message"
)

const (
	modelDrivenTurnEndedBeforeBarrier     = "the turn ended before the model-driven checkpoint could start; no reset occurred"
	modelDrivenTurnReplacedBeforeBarrier  = "the turn was replaced before the model-driven checkpoint could apply"
	modelDrivenTurnFailedBeforeBarrier    = "the turn failed before the model-driven checkpoint could apply"
	modelDrivenTurnCancelledBeforeBarrier = "the requesting turn was cancelled by the user"
)

// modelDrivenNotAppliedText is the terminal tool-result text every unapplied
// checkpoint path shares. The same wording reaches the model through the
// durable tool message and the user through the tool card.
func modelDrivenNotAppliedText(reason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "the checkpoint request did not apply"
	}
	if !strings.HasSuffix(reason, ".") {
		reason += "."
	}
	return "Context checkpoint not applied: " + reason + " The session continues on the previous context."
}

// compactContextToolResultRecorded reports whether callID already has a
// durable tool result.
func compactContextToolResultRecorded(mgr *ctxmgr.Manager, callID string) bool {
	if mgr == nil || strings.TrimSpace(callID) == "" {
		return false
	}
	found := false
	mgr.ScanBackward(func(msg *message.Message) bool {
		if msg.Role == message.RoleTool && msg.ToolCallID == callID {
			found = true
			return true
		}
		return false
	})
	return found
}

// toolCallDeclared reports whether callID's assistant declaration is still in
// the live transcript. A durable rewrite may have archived the declaration
// together with the call it answers, in which case the pair needs no result.
func (a *MainAgent) toolCallDeclared(callID string) bool {
	if a == nil || a.ctxMgr == nil || strings.TrimSpace(callID) == "" {
		return false
	}
	found := false
	a.ctxMgr.ScanBackward(func(msg *message.Message) bool {
		if msg.Role != message.RoleAssistant {
			return false
		}
		for _, call := range msg.ToolCalls {
			if call.ID == callID {
				found = true
				return true
			}
		}
		return false
	})
	return found
}

// discardArmedModelDrivenBeforeTurnEnd settles a checkpoint request that was
// accepted but never handed to the worker. Turn closeout paths call it before
// dropping the turn so the call cannot stay pending or read as a success.
// A request already consumed by the barrier is owned by the worker and is not
// touched here.
func (a *MainAgent) discardArmedModelDrivenBeforeTurnEnd(reason string) {
	if a == nil || a.pendingModelDriven == nil {
		return
	}
	a.pendingModelDriven = nil
	a.settleModelDrivenOutcome(CompactionStatusCancelled, reason, nil, 0)
}

// settleModelDrivenOutcome is the single settlement point for model-driven
// checkpoints that did not apply (skip / failure / cancel / discard). It
// records the lifecycle analytics event exactly once, emits the terminal TUI
// status exactly once with the model_driven trigger, and queues the transient
// continuation notice. It deliberately does NOT clear LastTokenUsage,
// autoCompactRequested, or the usage-driven failure state: the safety net
// stays armed and the next gate decides.
func (a *MainAgent) settleModelDrivenOutcome(status string, reason string, preflight *modelDrivenPreflightStats, eventPlanID uint64) {
	// A checkpoint whose durable rewrite already committed is a success even
	// if a late worker event or turn teardown arrives afterwards: the call's
	// terminal result was emitted at the commit point and must not be
	// replaced by a cancellation/error.
	if a.modelDrivenProposal.status == modelDrivenProposalApplied {
		log.Debugf("ignoring model-driven settle after durable apply status=%v reason=%q", status, reason)
		return
	}
	// A terminal outcome must never survive into a later recovery snapshot as
	// an accepted request. The lifecycle event has already captured the
	// request identity before this state is cleared.
	a.transitionModelDrivenProposal(status, reason)
	a.modelDrivenSkipNotice = strings.TrimSpace(reason)
	// The model already took its shot at a checkpoint: the threshold grace
	// (if any) ends here so the usage-driven safety net is not deferred again.
	a.exhaustCompactionGraceAfterModelDriven()
	// The settle answered the armed manual /compact intent without applying:
	// the imperative notice is withdrawn (it was answered), while the intent
	// stays armed so the manual worker restarts at the next gate — or at this
	// settle point, when the turn that hosted the checkpoint is already gone.
	a.withdrawManualCompactionNotice()
	diagnostic := map[string]string{
		"trigger": compactionTriggerModelDriven.analyticsName(),
		"reason":  a.modelDrivenSkipNotice,
	}
	if requestID := strings.TrimSpace(a.modelDrivenProposal.requestID); requestID != "" {
		diagnostic["request_id"] = requestID
	}
	if preflight != nil {
		diagnostic["current_tokens"] = strconv.Itoa(preflight.CurrentTokens)
		diagnostic["projected_tokens"] = strconv.Itoa(preflight.ProjectedTokens)
		diagnostic["saved_tokens"] = strconv.Itoa(preflight.SavedTokens)
		diagnostic["saved_ratio_pct"] = strconv.Itoa(preflight.SavedRatioPct)
		if preflight.CurrentSource != "" {
			diagnostic["current_source"] = preflight.CurrentSource
		}
		diagnostic["current_bytes"] = strconv.Itoa(preflight.CurrentBytes)
		diagnostic["projected_bytes"] = strconv.Itoa(preflight.ProjectedBytes)
		diagnostic["checkpoint_bytes"] = strconv.Itoa(preflight.CheckpointBytes)
		diagnostic["anchor_bytes"] = strconv.Itoa(preflight.AnchorBytes)
		diagnostic["history_map_bytes"] = strconv.Itoa(preflight.HistoryMapBytes)
		diagnostic["continuation_tokens"] = strconv.Itoa(preflight.ContinuationTokens)
		diagnostic["retained_records"] = strconv.Itoa(preflight.RetainedRecords)
		diagnostic["retained_tokens"] = strconv.Itoa(preflight.RetainedTokens)
		diagnostic["cache_rebuild_cost"] = strconv.Itoa(preflight.CacheRebuildCost)
	}
	a.recordCompactionLifecycleEvent(status, diagnostic)
	// The terminal TUI/control-plane event always carries the model_driven
	// trigger and the settled plan id. The plan id comes from the explicit
	// argument (the worker draft's, or the state's when the draft is generic):
	// a synchronous settle that never owned the compaction slot must
	// not emit an empty id, nor borrow the id of a running automatic
	// compaction it deliberately left untouched.
	if eventPlanID == 0 {
		eventPlanID = a.compactionState.planID
	}
	evt := CompactionStatusEvent{Status: status, Reason: a.modelDrivenSkipNotice, Trigger: compactionTriggerModelDriven.analyticsName()}
	if eventPlanID > 0 {
		evt.PlanID = strconv.FormatUint(eventPlanID, 10)
	}
	a.emitToTUI(evt)
	// The analytics event is the machine record; this log line is what a
	// session post-mortem reads first. It carries the settled status, reason
	// and (when the worker ran a preflight) the estimate the verdict used.
	currentTokens, projectedTokens, savedTokens, savedRatioPct := 0, 0, 0, 0
	retainedRecords, retainedTokens := 0, 0
	if preflight != nil {
		currentTokens, projectedTokens = preflight.CurrentTokens, preflight.ProjectedTokens
		savedTokens, savedRatioPct = preflight.SavedTokens, preflight.SavedRatioPct
		retainedRecords, retainedTokens = preflight.RetainedRecords, preflight.RetainedTokens
	}
	log.Infof("model-driven checkpoint settled status=%v reason=%q plan_id=%v request_id=%v current_tokens=%v projected_tokens=%v saved_tokens=%v saved_ratio_pct=%v retained_records=%v retained_tokens=%v", status, a.modelDrivenSkipNotice, eventPlanID, a.modelDrivenProposal.requestID, currentTokens, projectedTokens, savedTokens, savedRatioPct, retainedRecords, retainedTokens)
}

// settleModelDrivenSkip records the skip and any preflight stats. Only a draft
// carrying a verdict batch and reason updates the skip-cooldown state.
func (a *MainAgent) settleModelDrivenSkip(draft *compactionDraft) {
	if draft.ModelDrivenSkipReason != "" && draft.ModelDrivenSkipBatch > 0 {
		a.lastModelDrivenSkipBatch = draft.ModelDrivenSkipBatch
		a.lastModelDrivenSkipReason = draft.ModelDrivenSkipReason
	}
	reason := strings.TrimSpace(draft.InfoMessage)
	reason = strings.TrimPrefix(reason, "Context checkpoint skipped: ")
	if reason == "" {
		reason = "projected savings were too small"
	}
	a.settleModelDrivenOutcome(CompactionStatusSkipped, reason, draft.ModelDrivenPreflight, draft.PlanID)
}

// settleModelDrivenFailure records a failed model-driven compaction without
// clearing the usage-driven safety net.
func (a *MainAgent) settleModelDrivenFailure(err error) {
	reason := "the checkpoint request failed: " + shortCompactionFailureReason(err)
	a.settleModelDrivenOutcome(CompactionStatusFailed, reason, nil, a.compactionState.planID)
	a.emitToTUI(ToastEvent{Message: fmt.Sprintf("Model-driven context checkpoint failed: %v", err), Level: "warn"})
}

// settleModelDrivenCancelled records a user-cancelled or discarded
// model-driven checkpoint.
func (a *MainAgent) settleModelDrivenCancelled(reason string) {
	if strings.TrimSpace(reason) == "" {
		reason = "the checkpoint request was cancelled"
	}
	a.settleModelDrivenOutcome(CompactionStatusCancelled, reason, nil, a.compactionState.planID)
}

// appendModelDrivenContinuationNotice queues the model-driven continuation
// notice as a one-shot transient turn overlay. It is NOT appended to ctxMgr:
// an internal diagnostic must never become a durable user message that a later
// compaction could misread as the latest user request.
func (a *MainAgent) appendModelDrivenContinuationNotice() {
	reason := strings.TrimSpace(a.modelDrivenSkipNotice)
	a.modelDrivenSkipNotice = ""
	if reason == "" {
		reason = "projected savings were too small"
	}
	if !strings.HasSuffix(reason, ".") {
		reason += "."
	}
	a.pendingModelDrivenNotice = "Context checkpoint not applied: " + reason
	a.emitToTUI(ToastEvent{Message: "Context checkpoint not applied: " + strings.TrimSuffix(reason, "."), Level: "info"})
}
