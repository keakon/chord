package agent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/keakon/chord/internal/recovery"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/tools"
)

// ---------------------------------------------------------------------------
// Confirm/Question response types for the Event+Resolve interaction path.
// ---------------------------------------------------------------------------

// ErrAgentShutdown is returned when the agent is shutting down and can no
// longer process interactive requests.
var ErrAgentShutdown = fmt.Errorf("agent is shutting down")

// ConfirmResponse carries the user's response to a ConfirmRequestEvent.
type ConfirmResponse struct {
	Approved      bool
	FinalArgsJSON string
	EditSummary   string
	DenyReason    string
	RuleIntent    *ConfirmRuleIntent // nil = no new rule
}

// ConfirmRuleIntent captures the user's intent to add permission rules. Each
// rule may name a tool other than the confirmed one: an apply_patch
// confirmation, for example, is often blocked by a delete rule covering a
// moved source path, and only a delete allow rule stops the repeat prompt.
type ConfirmRuleIntent struct {
	Rules     []ConfirmRule
	Scope     int // 0=session, 1=project, 2=userGlobal (matches permission.RuleScope)
	RequestID string
}

// ConfirmRule is one rule to install after a confirmed tool call. An empty
// Tool means the confirmed tool.
type ConfirmRule struct {
	Tool    string
	Pattern string
}

// ConfirmFunc is the callback the agent invokes when a tool call requires user
// confirmation (permission action "ask"). The TUI (or test harness) supplies
// the implementation.
//
//   - ctx:          context for cancellation (e.g. turn cancelled while waiting)
//   - toolName:     the name of the tool being invoked (e.g. "Shell")
//   - args:         the raw JSON arguments string
//   - needsApproval: explicit arguments covered by this approval prompt
//   - alreadyAllowed: explicit arguments already allowed by rules in the same batch
//   - needsApprovalRules: rule patterns that matched ask items in this prompt
//   - alreadyAllowedRules: rule patterns that matched allowed items in the same batch
//   - ConfirmResponse: approved decision plus the final args JSON chosen by the user
//   - err:          non-nil if the confirmation flow itself fails
type ConfirmFunc func(ctx context.Context, toolName string, args string, needsApproval []string, alreadyAllowed []string, needsApprovalRules []permission.Rule, alreadyAllowedRules []permission.Rule) (ConfirmResponse, error)

// ResolveConfirm sends the user's confirmation response back to the waiting
// ConfirmFunc goroutine via the broker's requestID→channel map. The resolve
// path acquires only the map lock (never a flow lock) to avoid deadlock.
func (a *MainAgent) ResolveConfirm(action, finalArgsJSON, editSummary, denyReason, requestID string) {
	a.ResolveConfirmWithRuleIntent(action, finalArgsJSON, editSummary, denyReason, requestID, nil)
}

// ResolveConfirmWithRuleIntent sends the confirmation response with an optional
// rule intent for adding a permission overlay rule.
func (a *MainAgent) ResolveConfirmWithRuleIntent(action, finalArgsJSON, editSummary, denyReason, requestID string, ruleIntent *ConfirmRuleIntent) {
	var copiedRuleIntent *ConfirmRuleIntent
	if ruleIntent != nil {
		intentCopy := *ruleIntent
		intentCopy.Rules = append([]ConfirmRule(nil), ruleIntent.Rules...)
		intentCopy.RequestID = requestID
		copiedRuleIntent = &intentCopy
	}
	a.interaction.resolveConfirm(requestID, ConfirmResponse{
		Approved:      action == "allow",
		FinalArgsJSON: finalArgsJSON,
		EditSummary:   editSummary,
		DenyReason:    denyReason,
		RuleIntent:    copiedRuleIntent,
	})
}

// ClearPendingInteractions removes requestID mappings for any in-flight
// confirm and handoff requests. It does not close the per-request channels; any
// waiters are expected to exit via ctx cancellation or stoppingCh during
// shutdown.
func (a *MainAgent) ClearPendingInteractions() {
	a.interaction.clearPending()
}

// AgentContextUsage holds input-context stats for one agent (main or sub) for sidebar display.
type AgentContextUsage struct {
	AgentID             string
	ContextCurrent      int
	ContextLimit        int
	ContextMessageCount int
}

// GetSubAgents returns live and parked SubAgents for TUI sidebar display.
// Safe to call from any goroutine.
func (a *MainAgent) GetSubAgents() []SubAgentInfo {
	a.subs.mu.RLock()
	sessionEpoch := a.subs.sessionEpoch
	live := a.subs.snapshotRuntimesLocked()
	infos := make([]SubAgentInfo, 0, len(live)+len(a.subs.taskRecords))
	seenTasks := make(map[string]struct{}, len(live))
	for _, runtime := range live {
		selectedRef := ""
		runningRef := ""
		modelName := ""
		if sub, ok := runtime.(*SubAgent); ok {
			client, name := sub.llmSnapshot()
			modelName = name
			if client != nil {
				selectedRef = client.PrimaryModelRef()
				if v := client.ActiveVariant(); v != "" {
					selectedRef += "@" + v
				}
				runningRef = formatModelRefForNotification(client.RunningModelRef(), selectedRef, client.ActiveVariant())
			}
		}
		state := runtime.State()
		summary := runtime.LastSummary()
		artifact := runtime.LastArtifact()
		ownerAgentID, ownerTaskID, depth, _ := runtime.OwnerSnapshot()
		backend := ""
		usage := AgentUsage{}
		switch rt := runtime.(type) {
		case *SubAgent:
			usage = rt.UsageSnapshot()
		case *externalWorker:
			usage = rt.UsageSnapshot()
		}
		if _, ok := runtime.(*externalWorker); ok {
			backend = config.BackendKindClaudeCode
		}
		rec := a.subs.taskRecords[runtime.TaskID()]
		createdAt := time.Time{}
		if rec != nil {
			createdAt = rec.CreatedAt
		}
		infos = append(infos, SubAgentInfo{
			InstanceID:       runtime.InstanceID(),
			TaskID:           runtime.TaskID(),
			CreatedAt:        createdAt,
			OwnerAgentID:     ownerAgentID,
			OwnerTaskID:      ownerTaskID,
			Depth:            depth,
			AgentDefName:     runtime.AgentDefName(),
			TaskDesc:         runtime.TaskDescription(),
			ModelName:        modelName,
			Backend:          backend,
			Persistence:      runtime.PersistenceHealth(),
			SelectedRef:      selectedRef,
			RunningRef:       runningRef,
			State:            string(state),
			Color:            runtime.ColorCode(),
			LastSummary:      summary,
			UrgentInboxCount: a.subAgentUrgentInboxCountLocked(runtime.InstanceID()),
			LastArtifact:     artifact,
			Usage:            usage,

			CompletedBeforeClarificationCancel: state == SubAgentStateCancelled && rec != nil && rec.completedBeforeClarificationCancel,
		})
		seenTasks[runtime.TaskID()] = struct{}{}
	}
	for taskID, rec := range a.subs.taskRecords {
		if rec == nil || !rec.RuntimeParked || strings.TrimSpace(rec.LatestInstanceID) == "" {
			continue
		}
		if _, ok := seenTasks[taskID]; ok {
			continue
		}
		infos = append(infos, a.parkedSubAgentInfo(rec))
		seenTasks[taskID] = struct{}{}
	}
	a.subs.mu.RUnlock()
	if focused := a.focusedDurableTask(); focused != nil && focused.RuntimeParked {
		a.subs.mu.RLock()
		rec := a.subs.taskRecords[focused.TaskID]
		// Archived terminal tasks remain visible while focused, without reviving
		// an old active task.
		if rec == nil && isTerminalSubAgentState(SubAgentState(focused.State)) {
			rec = focused
		}
		if _, ok := seenTasks[focused.TaskID]; !ok && sessionEpoch == a.subs.sessionEpoch && rec != nil && rec.RuntimeParked && strings.TrimSpace(rec.LatestInstanceID) != "" {
			infos = append(infos, a.parkedSubAgentInfo(rec))
		}
		a.subs.mu.RUnlock()
	}
	return infos
}

// HasRunningSubAgent reports whether GetSubAgents would list a SubAgent in the
// running state, without building the display snapshot. A parked record counts
// only when no live runtime owns its task, matching GetSubAgents; the focused
// archived task it may add is terminal and never running. Safe from any
// goroutine.
func (a *MainAgent) HasRunningSubAgent() bool {
	a.subs.mu.RLock()
	defer a.subs.mu.RUnlock()
	for _, runtime := range a.subs.subAgents {
		if runtime != nil && runtime.State() == SubAgentStateRunning {
			return true
		}
	}
	for taskID, rec := range a.subs.taskRecords {
		if rec == nil || !rec.RuntimeParked || strings.TrimSpace(rec.LatestInstanceID) == "" ||
			rec.State != string(SubAgentStateRunning) {
			continue
		}
		if !a.subs.hasLiveRuntimeForTaskLocked(taskID) {
			return true
		}
	}
	return false
}

func (a *MainAgent) parkedSubAgentInfo(rec *DurableTaskRecord) SubAgentInfo {
	var artifact tools.ArtifactRef
	if len(rec.LastArtifactRefs) > 0 {
		artifact = tools.NormalizeArtifactRef(rec.LastArtifactRefs[0])
	}
	a.stateMu.RLock()
	color := ""
	if cfg := a.agentConfigs[strings.TrimSpace(rec.AgentDefName)]; cfg != nil {
		color = strings.TrimSpace(cfg.Color)
	}
	a.stateMu.RUnlock()
	selectedRef := a.restoredSubAgentModelRef(rec)
	runningRef := restoredRunningModelRef(rec, selectedRef)
	backend := ""
	usage := AgentUsage{}
	if rec.Usage != nil {
		usage = *rec.Usage
	}
	if rec.ExternalSession != nil {
		// The external CLI owns its model; the record has no Chord refs to show.
		backend = rec.ExternalSession.Backend
		selectedRef = ""
		runningRef = ""
	}
	return SubAgentInfo{
		InstanceID:       rec.LatestInstanceID,
		TaskID:           rec.TaskID,
		CreatedAt:        rec.CreatedAt,
		OwnerAgentID:     rec.OwnerAgentID,
		OwnerTaskID:      rec.OwnerTaskID,
		Depth:            rec.Depth,
		AgentDefName:     rec.AgentDefName,
		TaskDesc:         rec.TaskDesc,
		Persistence:      rec.Persistence,
		Color:            color,
		SelectedRef:      selectedRef,
		Backend:          backend,
		RunningRef:       runningRef,
		State:            rec.State,
		LastSummary:      rec.LastSummary,
		UrgentInboxCount: a.subAgentUrgentInboxCountLocked(rec.LatestInstanceID),
		LastArtifact:     artifact,
		Usage:            usage,

		CompletedBeforeClarificationCancel: rec.State == string(SubAgentStateCancelled) && rec.completedBeforeClarificationCancel,
	}
}

func (a *MainAgent) restoredSubAgentModelRef(rec *DurableTaskRecord) string {
	if rec == nil {
		return ""
	}
	if ref := strings.TrimSpace(rec.SelectedModelRef); ref != "" {
		return ref
	}
	a.stateMu.RLock()
	cfg := a.agentConfigs[strings.TrimSpace(rec.AgentDefName)]
	a.stateMu.RUnlock()
	if ref := a.defaultRoleModelRef(cfg); ref != "" {
		return ref
	}
	return strings.TrimSpace(a.ProviderModelRef())
}

func restoredRunningModelRef(rec *DurableTaskRecord, selected string) string {
	if rec != nil {
		if ref := strings.TrimSpace(rec.RunningModelRef); ref != "" {
			return ref
		}
	}
	return strings.TrimSpace(selected)
}

func (a *MainAgent) subAgentUrgentInboxCountLocked(agentID string) int {
	a.subAgentInboxSummaryMu.RLock()
	defer a.subAgentInboxSummaryMu.RUnlock()
	return a.subAgentUrgentCounts[agentID]
}

// GetMessages returns a thread-safe snapshot of the focused agent's conversation
// history. Routes to the focused SubAgent if one is active.
func (a *MainAgent) GetMessages() []message.Message {
	return a.GetMessagesForTarget(a.focusedConversationTarget())
}

// GetMessagesForTarget returns a snapshot for a previously captured target.
func (a *MainAgent) GetMessagesForTarget(conversation ConversationTarget) []message.Message {
	target, ok := a.resolveConversationTarget(conversation)
	if !ok {
		return nil
	}
	if target.sub != nil {
		return target.sub.GetMessages()
	}
	if target.external != nil {
		return target.external.messageSnapshot()
	}
	if target.parked || target.settled {
		manager := a.recoveryManager()
		msgs, err := loadTaskHistoryMessages(manager, target.task, loadToolActivityStarted(manager))
		if err != nil {
			log.Warnf("GetMessages: failed to load subagent transcript task_id=%v error=%v", target.task.TaskID, err)
			return nil
		}
		return msgs
	}
	return a.ctxMgr.Snapshot()
}

// ContinueFromContext re-runs the LLM with the existing context without
// appending a new user message. Routes to the focused SubAgent if active.
func (a *MainAgent) ContinueFromContext() {
	a.ContinueFromContextForTarget(a.focusedConversationTarget())
}

// ContinueFromContextForTarget re-runs the LLM for a captured conversation.
func (a *MainAgent) ContinueFromContextForTarget(conversation ConversationTarget) {
	target, ok := a.resolveConversationTarget(conversation)
	if !ok {
		a.emitToTUI(ToastEvent{Message: "Conversation is no longer available; retry the action", Level: "warn", AgentID: conversation.AgentID})
		return
	}
	if target.external != nil || target.task != nil && target.task.ExternalSession != nil {
		a.SendUserMessageToTarget(conversation, "Continue from the existing context.")
		return
	}
	if target.settled {
		a.emitToTUI(ToastEvent{Message: fmt.Sprintf("Task %s has finished; delegate it again to continue", target.task.TaskID), Level: "warn", AgentID: target.task.LatestInstanceID})
		return
	}
	sub := target.sub
	summary := "Resumed from existing context"
	if rec := target.task; target.parked && rec != nil {
		var err error
		sub, _, err = a.rehydrateTask(rec)
		if err != nil {
			a.emitToTUI(ToastEvent{Message: err.Error(), Level: "warn", AgentID: rec.LatestInstanceID})
			return
		}
		summary = "Resumed from user input"
	}
	if sub != nil {
		restarted, err := a.reactivateFocusedSubAgentForManualInput(sub, summary)
		if err != nil {
			a.emitToTUI(ToastEvent{Message: err.Error(), Level: "warn", AgentID: sub.instanceID})
			return
		}
		a.mailboxDeliveryPaused.Store(false)
		drained := a.drainOwnedSubAgentMailboxes(sub.instanceID)
		if !a.enqueueRegisteredSubAgent(sub, func(current *SubAgent) bool {
			current.continueWithContextAppends(drained, restarted || target.parked)
			return true
		}) {
			a.emitToTUI(ToastEvent{Message: "SubAgent is no longer available; retry the action", Level: "warn", AgentID: sub.instanceID})
		}
		return
	}
	a.sendEvent(Event{Type: EventContinue})
}

// handleContinueFromContext starts a new turn and calls LLM without appending
// any new user message.
func (a *MainAgent) handleContinueFromContext(workID string) {
	a.continueMainFromContext(workID, false)
}

func (a *MainAgent) continueMainFromContext(workID string, takeover bool) {
	if workID == "" && !a.sessionExecutionPaused() && a.turn != nil && a.delivery.request != nil {
		a.resumeDeliveryRequest()
		return
	}
	if a.sessionExecutionPaused() {
		a.pause.resumeContinue = true
		if !a.resumePausedSessionForUser() {
			return
		}
	}
	// A turn that has no pending work cannot be moved by any event: settle it
	// so this continue is not swallowed by the active-turn guard below.
	a.settleStalledTurn("continue")
	if !takeover && a.resumeQuestionWork() {
		return
	}
	if a.turn != nil {
		log.Debug("handleContinueFromContext: ignored, turn already active")
		return
	}
	if !takeover {
		if err := a.prepareContextContinuation(false); err != nil {
			log.Warnf("continue could not prepare transcript error=%v", err)
			a.emitToTUI(ToastEvent{Message: "Could not prepare the conversation to continue", Level: "warn"})
			return
		}
	}
	// Every continue dispatches a request, so the pending mailbox batch must be
	// staged for it — the manual marker used to be the only path that did, which
	// left a mailbox-only queue (no FromUser message) undelivered until idle.
	// Staging here is idempotent-safe: the consume below merges rather than
	// replaces, and the request takes the pending batch at most once.
	a.questions.waiting = false
	a.questionWaiting.Store(len(a.questions.waits) > 0)
	a.stageNextSubAgentMailboxBatch()
	a.resumePendingUserDrain()
	a.applyPendingCompactionResumeOverlaysForContinue()
	if takeover {
		a.prepareTakeoverContinuation()
	}
	if a.loopState.Enabled {
		a.loopState.State = LoopStateExecuting
		a.emitLoopStateChanged()
	}
	if workID == "" {
		a.releaseRestoredHold()
		workID = a.newDeliveryWork(recovery.DeliveryWorkContext)
		a.adoptConsumedDeliveryInputs(workID)
	}
	a.newTurn(workID)
	a.processPendingUserMessagesBeforeLLMInTurn()
	if takeover {
		a.restoreTakeoverDeliveryPermit(workID)
	}
	turnID := a.turn.ID
	turnCtx := a.turn.Ctx
	a.beginMainLLMAfterPreparation(turnCtx, turnID, "")
}

// FocusedAgentName returns the agent definition name of the currently focused
// SubAgent, or "" if the main agent is focused.
func (a *MainAgent) FocusedAgentName() string {
	if sub := a.validFocusedSubAgent(); sub != nil {
		return sub.agentDefName
	}
	if rec := a.focusedDurableTask(); rec != nil {
		return rec.AgentDefName
	}
	return ""
}

// FocusedAgentID returns the instance ID of the currently focused SubAgent,
// or "" if the main agent is focused.
func (a *MainAgent) FocusedAgentID() string {
	if sub := a.validFocusedSubAgent(); sub != nil {
		return sub.instanceID
	}
	if rec := a.focusedDurableTask(); rec != nil {
		return rec.LatestInstanceID
	}
	return ""
}
