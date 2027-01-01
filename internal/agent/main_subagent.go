package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/tools"
)

// AgentUsage is the cumulative usage one subagent task has reported. Tokens
// keeps message.TokenUsage normalization: InputTokens already includes cache
// reads and excludes cache writes, so a display total is Input + Output +
// CacheWrite. CostUSD carries the external backend's own cumulative cost
// report; native runtimes leave CostKnown false.
type AgentUsage struct {
	Tokens    message.TokenUsage `json:"tokens"`
	CostUSD   float64            `json:"cost_usd,omitzero"`
	CostKnown bool               `json:"cost_known,omitzero"`
}

// TotalTokens returns the display total over every billable class: input
// (already including cache reads), output, and cache writes.
func (u AgentUsage) TotalTokens() int {
	return u.Tokens.InputTokens + u.Tokens.OutputTokens + u.Tokens.CacheWriteTokens
}

// Zero reports whether the task has reported no usage yet.
func (u AgentUsage) Zero() bool {
	return u.TotalTokens() == 0 && !u.CostKnown
}

// SubAgentInfo carries read-only information about a running SubAgent for TUI
// display (sidebar listing). The fields are snapshot values safe to read from
// any goroutine.
type SubAgentInfo struct {
	InstanceID       string
	TaskID           string
	CreatedAt        time.Time
	OwnerAgentID     string
	OwnerTaskID      string
	Depth            int
	AgentDefName     string
	TaskDesc         string
	ModelName        string
	Backend          string
	Persistence      PersistenceHealth
	SelectedRef      string
	RunningRef       string
	State            string
	Color            string // optional ANSI color code from agent config
	LastSummary      string
	UrgentInboxCount int
	LastArtifact     tools.ArtifactRef
	Usage            AgentUsage

	CompletedBeforeClarificationCancel bool
}

type delegationCaller struct {
	AgentID    string
	TaskID     string
	Depth      int
	Delegation config.DelegationConfig
	Ruleset    permission.Ruleset
	WorkDir    string
	// WorkDirState is the caller's active checkout binding. A worker that
	// inherits the caller's directory inherits this
	// identity too, so its environment block names the worktree it is in.
	WorkDirState WorkDirState
	IsMain       bool
}

func (a *MainAgent) subAgentWorkDir() string {
	if a == nil {
		return ""
	}
	workDir := strings.TrimSpace(a.workDir())
	if workDir != "" {
		return workDir
	}
	workDir, _ = os.Getwd()
	return workDir
}

func (a *MainAgent) baseSubAgentConfig(agentDef *config.AgentConfig, instanceID string, client *llm.Client, parentCtx context.Context, cancel context.CancelFunc, extraMCPTools []tools.Tool) SubAgentConfig {
	return SubAgentConfig{
		InstanceID:        instanceID,
		AgentDefName:      agentDef.Name,
		Delegation:        agentDef.Delegation,
		Color:             agentDef.Color,
		SystemPrompt:      agentDef.SystemPrompt,
		LLMClient:         client,
		LSPFollowupSource: a.lspFollowupSourceSnapshot(),
		Recovery:          a.recoveryManager(),
		SessionEpoch:      a.recoverySessionEpoch(),
		Parent:            a,
		ParentCtx:         parentCtx,
		Cancel:            cancel,
		BaseTools:         a.tools,
		ExtraMCPTools:     extraMCPTools,
		MCPPreparation: func(ctx context.Context, rules permission.Ruleset) (MCPRequestSnapshot, error) {
			a.stateMu.RLock()
			current := a.agentConfigs[agentDef.Name]
			var currentMCP config.MCPConfig
			if current != nil {
				currentMCP = current.MCP
			}
			a.stateMu.RUnlock()
			return a.prepareSubAgentMCP(ctx, agentDef.Name, currentMCP, rules)
		},
		Ruleset:       a.buildSubAgentRuleset(agentDef),
		WorkDir:       a.subAgentWorkDir(),
		VenvPath:      a.cachedVenvPathSnapshot(),
		SessionDir:    a.sessionDir,
		Skills:        a.loadedSkillsSnapshot(),
		ModelName:     a.ModelName(),
		Orchestration: effectiveOrchestrationConfig(a.globalConfig, a.projectConfig),
	}
}

func controlPlaneAgentID(agentID string) string {
	if strings.TrimSpace(agentID) == "" {
		return identity.MainAgentID
	}
	return strings.TrimSpace(agentID)
}

type subAgentDelegateCreator struct {
	parent  *MainAgent
	ruleset func() permission.Ruleset
}

func (c subAgentDelegateCreator) CreateSubAgent(ctx context.Context, req tools.SubAgentRequest) (tools.TaskHandle, error) {
	return c.parent.CreateSubAgent(ctx, req)
}

func (c subAgentDelegateCreator) AvailableSubAgents() []tools.AgentInfo {
	if c.parent == nil {
		return nil
	}
	var ruleset permission.Ruleset
	if c.ruleset != nil {
		ruleset = c.ruleset()
	}
	return c.parent.availableSubAgentInfosForRuleset(ruleset, "")
}

func (a *MainAgent) delegationCallerFromContext(ctx context.Context) (delegationCaller, error) {
	callerAgentID := strings.TrimSpace(tools.AgentIDFromContext(ctx))
	if callerAgentID == "" || callerAgentID == a.instanceID {
		cfg := a.CurrentRoleConfig()
		if cfg == nil {
			cfg = config.DefaultBuilderAgent()
		}
		return delegationCaller{
			AgentID:    "",
			TaskID:     "",
			Depth:      0,
			Delegation: cfg.Delegation,
			// Admission checks directory membership against the configured
			// ruleset: scoped delegate denies stay bound under YOLO, so the
			// admission decision never follows the toggle.
			Ruleset:      a.effectiveRuleset(),
			WorkDir:      a.subAgentWorkDir(),
			WorkDirState: a.workDirState.load(),
			IsMain:       true,
		}, nil
	}
	sub := a.subAgentByID(callerAgentID)
	if sub == nil {
		return delegationCaller{}, fmt.Errorf("unknown caller agent %q", callerAgentID)
	}
	_, _, depth, _ := sub.ownerSnapshot()
	return delegationCaller{
		AgentID:    sub.instanceID,
		TaskID:     sub.taskID,
		Depth:      depth,
		Delegation: sub.delegation,
		Ruleset:    sub.currentRuleset(),
		// The caller's *current* checkout, not the directory it was created
		// in: a caller whose session adopted a different checkout must
		// delegate into the checkout it is actually working in.
		WorkDir:      sub.effectiveToolBaseDir(),
		WorkDirState: sub.workDirState.load(),
		IsMain:       false,
	}, nil
}

func isNonTerminalTaskState(state string) bool {
	switch strings.TrimSpace(state) {
	case "", string(SubAgentStateCompleted), string(SubAgentStateCancelled), string(SubAgentStateFailed):
		return false
	default:
		return true
	}
}

// effectiveDirectActiveChildLimit is the per-owner fan-out cap. It honours the
// configured value instead of silently clamping it to the default: the ceiling
// that keeps the task tree bounded is MaxDelegationMaxChildren, already applied
// by EffectiveMaxChildren and rejected at config load when exceeded, and live
// concurrency is separately bounded by the runtime slot pool.
func effectiveDirectActiveChildLimit(cfg config.DelegationConfig) int {
	return cfg.EffectiveMaxChildren()
}

func (a *MainAgent) directNonTerminalChildCountLocked(ownerAgentID, ownerTaskID string) int {
	count := 0
	seenTaskIDs := make(map[string]struct{})
	for _, rec := range a.subs.taskRecords {
		if rec == nil {
			continue
		}
		if strings.TrimSpace(rec.OwnerAgentID) != strings.TrimSpace(ownerAgentID) {
			continue
		}
		if strings.TrimSpace(rec.OwnerTaskID) != strings.TrimSpace(ownerTaskID) {
			continue
		}
		if isNonTerminalTaskState(rec.State) {
			count++
			seenTaskIDs[strings.TrimSpace(rec.TaskID)] = struct{}{}
		}
	}
	for _, sub := range a.subs.subAgentsLocked() {
		if sub == nil {
			continue
		}
		subOwnerAgentID, subOwnerTaskID, _, _ := sub.ownerSnapshot()
		if subOwnerAgentID != strings.TrimSpace(ownerAgentID) || subOwnerTaskID != strings.TrimSpace(ownerTaskID) {
			continue
		}
		if _, ok := seenTaskIDs[strings.TrimSpace(sub.taskID)]; ok {
			continue
		}
		if isNonTerminalTaskState(string(sub.State())) {
			count++
		}
	}
	for taskID, admission := range a.subs.admissions {
		if admission == nil || strings.TrimSpace(admission.ownerAgentID) != strings.TrimSpace(ownerAgentID) || strings.TrimSpace(admission.ownerTaskID) != strings.TrimSpace(ownerTaskID) {
			continue
		}
		if _, ok := seenTaskIDs[strings.TrimSpace(taskID)]; ok {
			continue
		}
		count++
	}
	return count
}

// duplicateTaskHandle builds the hard already_exists handle for a delegation
// that collided with a confirmed duplicate — an identical explicit
// semantic_task_key. A probable duplicate (a plan_task_ref reuse) must never be
// rejected; it gets a started handle annotated by duplicateHintedTaskHandle
// instead.
func duplicateTaskHandle(existing *DurableTaskRecord) tools.TaskHandle {
	handle := tools.TaskHandle{
		Status:            "already_exists",
		TaskID:            existing.TaskID,
		AgentID:           existing.LatestInstanceID,
		Message:           "a task with the same explicit semantic_task_key already exists; continue it with `" + tools.NameNotify + "` instead of creating a duplicate delegate",
		PlanTaskRef:       existing.PlanTaskRef,
		SemanticTaskKey:   existing.SemanticTaskKey,
		SuggestedTaskID:   existing.TaskID,
		SuggestedAgentID:  existing.LatestInstanceID,
		SuggestedAction:   "notify_existing",
		DuplicateDetected: true,
	}
	return handle
}

// duplicateHintedTaskHandle annotates a started handle when the new task
// collided with a probable duplicate: a plan_task_ref points at another task
// (or in-flight admission) from the same delegation context, but that collision
// is a heuristic, not proof that both are one deliverable. The new task is kept
// and the caller is told about the other task so the model can decide: continue
// the existing task with notify and cancel the fresh copy if they really are
// the same deliverable, or keep both if they are not.
func duplicateHintedTaskHandle(started tools.TaskHandle, existing *DurableTaskRecord, pending *subAgentAdmission) tools.TaskHandle {
	taskID := ""
	if existing != nil {
		taskID = strings.TrimSpace(existing.TaskID)
	} else if pending != nil {
		taskID = strings.TrimSpace(pending.taskID)
	}
	if taskID == "" {
		return started
	}
	started.DuplicateDetected = true
	started.SuggestedTaskID = taskID
	if existing != nil {
		started.SuggestedAgentID = strings.TrimSpace(existing.LatestInstanceID)
	}
	started.SuggestedAction = "notify_existing_if_same_deliverable"
	started.Message = fmt.Sprintf(
		"task started, but it may duplicate an earlier task %s from the same caller: if both are the same deliverable, continue that task with %s (target_task_id=%s) and %s this new one instead of running both; otherwise ignore this note and let the new task run",
		taskID, tools.NameNotify, taskID, tools.NameCancel)
	return started
}

// findPendingDuplicateTaskLocked is the admissions equivalent of
// findDuplicateTaskLocked: it screens still-admitting tasks (subAgentAdmission
// entries) as if they were running records, using the same disposition rules.
// A caller may only wait for and reuse a pending task's admission result when
// the match is taskDuplicateExplicitKey — the pending call asserted the same
// explicit semantic_task_key, so both really are the same deliverable. A
// probable match must never block the caller on another admission's handle.
func (a *MainAgent) findPendingDuplicateTaskLocked(ownerAgentID, ownerTaskID, agentType, planTaskRef, semanticTaskKey string) (*DurableTaskRecord, taskDuplicateDisposition, *subAgentAdmission) {
	var probable *DurableTaskRecord
	var probableAdmission *subAgentAdmission
	for _, pending := range a.subs.admissions {
		if pending == nil {
			continue
		}
		rec := &DurableTaskRecord{
			TaskID:          pending.taskID,
			AgentDefName:    pending.agentType,
			PlanTaskRef:     pending.planTaskRef,
			SemanticTaskKey: pending.semanticTaskKey,
			OwnerAgentID:    pending.ownerAgentID,
			OwnerTaskID:     pending.ownerTaskID,
			State:           string(SubAgentStateRunning),
		}
		disposition := a.duplicateTaskRecord(rec, ownerAgentID, ownerTaskID, agentType, planTaskRef, semanticTaskKey)
		if disposition == taskDuplicateExplicitKey {
			// The identical explicit semantic_task_key is the only pending
			// match a caller may wait on.
			return rec, disposition, pending
		}
		if disposition == taskDuplicateProbable && probable == nil {
			probable = rec
			probableAdmission = pending
		}
	}
	if probable != nil {
		return probable, taskDuplicateProbable, probableAdmission
	}
	return nil, taskDuplicateNone, nil
}

func (a *MainAgent) releaseSubAgentAdmission(admission *subAgentAdmission) {
	if a == nil || admission == nil {
		return
	}
	releaseSlot := false
	a.subs.mu.Lock()
	if current := a.subs.admissions[admission.taskID]; current == admission {
		a.subs.removeAdmissionLocked(admission.taskID)
		releaseSlot = admission.slotHeld
		admission.slotHeld = false
	}
	a.subs.mu.Unlock()
	if !releaseSlot {
		return
	}
	if a.governor != nil {
		a.governor.releaseRuntime(false)
		a.notifyWorkflowCapacity()
	}
}

func (a *MainAgent) cancelSubAgentAdmissions() {
	if a == nil {
		return
	}
	a.subs.mu.Lock()
	slots := a.subs.cancelAdmissionsLocked()
	a.subs.mu.Unlock()
	for range slots {
		if a.governor != nil {
			a.governor.releaseRuntime(false)
		}
	}
}

// countRuntimeSlotHolders returns how many pending admissions and live
// SubAgents are recorded as holding a runtime-pool token. Borrowed and bypass
// grants are excluded because they occupy the governor's borrow/bypass
// counters, not the runtime channel. The count is a best-effort signal rather
// than a lock-step invariant: park/close release their slot in two phases
// (registry removal, then flag clear), so a snapshot taken in that window can
// transiently under-count while the token is still in the channel.
func (a *MainAgent) countRuntimeSlotHolders() int {
	if a == nil {
		return 0
	}
	a.subs.mu.RLock()
	defer a.subs.mu.RUnlock()
	holders := 0
	for _, admission := range a.subs.admissions {
		if admission != nil && admission.slotHeld {
			holders++
		}
	}
	for _, sub := range a.subs.subAgentsLocked() {
		if sub == nil {
			continue
		}
		sub.semMu.Lock()
		held := sub.semHeld && !sub.semBorrowed && !sub.semBypassed
		sub.semMu.Unlock()
		if held {
			holders++
		}
	}
	return holders
}

// warnOnRuntimeSlotDrift logs an anomaly when the runtime pool holds tokens
// that no admission or live SubAgent is recorded as owning (or holder
// bookkeeping ran ahead of the pool). A leaked slot is only directly
// observable when it makes a later acquisition refuse, so the capacity-refusal
// path of CreateSubAgent is its alarm point; the underlying delta stays
// available on resourceGovernorSnapshot for any sampler via
// runtimeGovernorSnapshot.
func (a *MainAgent) warnOnRuntimeSlotDrift(where string) {
	snap := a.runtimeGovernorSnapshot()
	if snap.RuntimeSlotDrift == 0 {
		return
	}
	log.Warnf("runtime slot accounting drift during %s runtime_in_use=%d runtime_holders=%d drift=%d; a leaked or over-released SubAgent slot is suspected", where, snap.RuntimeInUse, snap.RuntimeHolders, snap.RuntimeSlotDrift)
}

// runtimeGovernorSnapshot fills the runtime-pool holder count and its drift
// from the raw channel occupancy into a governor snapshot. RuntimeHolders is
// only computable from the admission/SubAgent registries this agent owns, so
// it is filled here instead of in (*resourceGovernor).snapshot. A positive
// RuntimeSlotDrift means runtime tokens are held by no recorded owner (a
// leaked slot, e.g. the CreateSubAgent failure branch that used to drop a
// committed sub without releasing its slot); a negative drift means holder
// bookkeeping ran ahead of the pool.
func (a *MainAgent) runtimeGovernorSnapshot() resourceGovernorSnapshot {
	snap := resourceGovernorSnapshot{}
	if a.governor != nil {
		snap = a.governor.snapshot()
	} else {
		snap.RuntimeCapacity = cap(a.sem)
		snap.RuntimeInUse = len(a.sem)
	}
	snap.RuntimeHolders = a.countRuntimeSlotHolders()
	snap.RuntimeSlotDrift = snap.RuntimeInUse - snap.RuntimeHolders
	return snap
}

func (a *MainAgent) outstandingJoinChildTaskIDsLocked(taskID string) []string {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil
	}
	var out []string
	for _, rec := range a.subs.taskRecords {
		if rec == nil || !rec.JoinToOwner {
			continue
		}
		if strings.TrimSpace(rec.OwnerTaskID) != taskID {
			continue
		}
		if !isNonTerminalTaskState(rec.State) {
			continue
		}
		out = append(out, strings.TrimSpace(rec.TaskID))
	}
	sort.Strings(out)
	return out
}

func (a *MainAgent) outstandingJoinChildTaskIDs(taskID string) []string {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil
	}
	a.subs.mu.RLock()
	defer a.subs.mu.RUnlock()
	return a.outstandingJoinChildTaskIDsLocked(taskID)
}

func (a *MainAgent) directChildTaskIDs(taskID string) []string {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil
	}
	a.subs.mu.RLock()
	defer a.subs.mu.RUnlock()
	var out []string
	for _, rec := range a.subs.taskRecords {
		if rec == nil {
			continue
		}
		if strings.TrimSpace(rec.OwnerTaskID) != taskID {
			continue
		}
		if !isNonTerminalTaskState(rec.State) {
			continue
		}
		out = append(out, strings.TrimSpace(rec.TaskID))
	}
	sort.Strings(out)
	return out
}

func (a *MainAgent) canCallerDelegate(ctx context.Context) (delegationCaller, error) {
	caller, err := a.delegationCallerFromContext(ctx)
	if err != nil {
		return delegationCaller{}, err
	}
	// EffectiveMaxDepth already clamps to MaxDelegationMaxDepth, so a caller
	// definition cannot lift its own ceiling: a parent's limit does not bind its
	// children (each worker evaluates its own delegation policy), which without
	// a global ceiling would let one self-delegating definition grow the chain
	// without bound.
	maxDepth := caller.Delegation.EffectiveMaxDepth()
	if !caller.IsMain && caller.Depth >= maxDepth {
		return delegationCaller{}, fmt.Errorf("nested Delegate is not available at depth %d (max_depth=%d, ceiling=%d)", caller.Depth, maxDepth, config.MaxDelegationMaxDepth)
	}
	return caller, nil
}

// handleAgentDone processes a SubAgent completion event. It releases resources,
// injects the completion result into the MainAgent's conversation for LLM
// review, and triggers a new LLM call so the MainAgent can decide next steps
// (e.g. mark todo as done, request revisions, start next task).
func (a *MainAgent) buildCompletionEnvelope(artifact tools.ArtifactRef, result *AgentResult) *CompletionEnvelope {
	if result != nil && result.Envelope != nil {
		env := normalizeCompletionEnvelope(result.Envelope)
		if env != nil {
			return env
		}
	}
	summary := ""
	if result != nil {
		summary = result.Summary
	}
	env := &CompletionEnvelope{Summary: strings.TrimSpace(summary)}
	if strings.TrimSpace(artifact.RelPath) != "" || strings.TrimSpace(artifact.ID) != "" {
		env.Artifacts = tools.NormalizeArtifactRefs([]tools.ArtifactRef{artifact})
	}
	return normalizeCompletionEnvelope(env)
}

// supersededTerminalOutcome reports the different terminal outcome this attempt
// already settled as, or "" when the completion is the first terminal fact. The
// owner needs it because a completion that supersedes a cancel contradicts the
// receipt it already received for the same task.
func (a *MainAgent) supersededTerminalOutcome(taskID string) string {
	record := a.taskRecordByTaskID(taskID)
	if record == nil || record.Attempt == 0 || record.LatestSettlement == nil ||
		record.LatestSettlement.Attempt != record.Attempt {
		return ""
	}
	outcome := SubAgentState(strings.TrimSpace(record.LatestSettlement.Outcome))
	if !isTerminalSubAgentState(outcome) || outcome == SubAgentStateCompleted {
		return ""
	}
	return string(outcome)
}

func (a *MainAgent) handleAgentDone(evt Event) {
	result, ok := evt.Payload.(*AgentResult)
	if !ok {
		log.Errorf("handleAgentDone: invalid payload type payload_type=%v", fmt.Sprintf("%T", evt.Payload))
		return
	}

	sub := a.subs.runtime(evt.SourceID)
	if sub == nil {
		log.Warnf("handleAgentDone: unknown SubAgent source=%v", evt.SourceID)
		return
	}
	if worker, ok := sub.(*externalWorker); ok {
		if worker.sessionEpoch != a.recoverySessionEpoch() {
			return
		}
		select {
		case <-worker.done:
		default:
			go func() {
				<-worker.done
				a.sendEvent(evt)
			}()
			return
		}
		worker.promptMu.Lock()
		ended := worker.processEnded
		worker.promptMu.Unlock()
		if !ended {
			a.closeExternalWorker(worker, SubAgentStateFailed, "External process termination is not proven", "external process termination is not proven", nil, 0, false)
			return
		}
		if worker.closing.Load() {
			a.closeExternalWorker(worker, SubAgentStateCancelled, "external agent cancelled", "external agent cancelled", nil, 0, false)
			return
		}
	}
	replyMessageID := sub.LastReplyMessageID()
	ownerAgentID, ownerTaskID, _, _ := sub.OwnerSnapshot()
	completion := a.buildCompletionEnvelope(sub.LastArtifact(), result)
	summary := result.Summary
	if superseded := a.supersededTerminalOutcome(sub.TaskID()); superseded != "" {
		// The owner already received a receipt for a different terminal
		// outcome on this attempt (a cancel that lost to this completion). Say
		// so in the notice, otherwise the completion reads as a duplicate of a
		// task the owner believes was cancelled. Only the notice text carries
		// it: the report and the record's summary stay verbatim.
		summary = fmt.Sprintf("Completion supersedes the earlier %s settlement: %s", superseded, result.Summary)
	}

	a.releaseRuntimeSlot(sub)
	a.emitActivity(evt.SourceID, ActivityIdle, "")
	mailbox := &SubAgentMailboxMessage{
		AgentID:      evt.SourceID,
		TaskID:       sub.TaskID(),
		OwnerAgentID: ownerAgentID,
		OwnerTaskID:  ownerTaskID,
		InReplyTo:    replyMessageID,
		Kind:         SubAgentMailboxKindCompleted,
		MessageType:  AgentMessageTypeNotice,
		Subtype:      agentMessageSubtypeTaskCompletion,
		Priority:     SubAgentMailboxPriorityUrgent,
		Summary:      summary,
		Payload:      result.Summary,
		Completion:   completion,
		RequiresAck:  false,
	}
	a.normalizeSubAgentMailboxMessage(mailbox)
	// Terminal-commit ordering: the completion mailbox must be persisted and
	// applied before commitTerminalTask (invoked through the close handler
	// below) makes the task terminal. The queued mailbox event below only
	// delivers it afterwards, so a crash after the settlement/registry write
	// can no longer lose the completion; restore then re-delivers it from the
	// mailbox log. Persistence stays best-effort: a failure is retried through
	// the queued event's own persist path and must never block the terminal
	// commit or leave the task stuck in a non-terminal state.
	if err := a.prepareSubAgentMailboxMessage(mailbox); err != nil {
		log.Warnf("completion mailbox durability degraded task_id=%v agent_id=%v error=%v (will retry through the mailbox queue)", sub.TaskID(), evt.SourceID, err)
		mailbox.noteUncertainAppend(err)
	} else if messageID := strings.TrimSpace(mailbox.MessageID); messageID != "" {
		// Already durably recorded and applied here; the mailbox event must
		// only deliver it, not write or apply it a second time.
		a.markSubAgentMailboxSeen(messageID)
	}
	a.queueLoopEvent(Event{Type: EventSubAgentMailbox, SourceID: evt.SourceID, Payload: mailbox})
	mailboxMessage := a.formatSubAgentMailboxForOwner(mailbox)
	if ownerAgentID == "" {
		mailboxMessage = message.SystemReminderOverlayText(mailboxMessage)
	}

	a.emitToTUI(AgentDoneEvent{
		AgentID:       evt.SourceID,
		TaskID:        sub.TaskID(),
		AgentType:     sub.AgentDefName(),
		ParentAgentID: controlPlaneAgentID(ownerAgentID),
		ParentTaskID:  ownerTaskID,
		Summary:       result.Summary,
		Message:       mailboxMessage,
	})
	a.handleSubAgentCloseRequestedEvent(Event{
		Type:     EventSubAgentCloseRequested,
		SourceID: evt.SourceID,
		Payload: &SubAgentCloseRequestedPayload{
			Reason:       result.Summary,
			ClosedReason: "task completed",
			FinalState:   SubAgentStateCompleted,
			Completion:   completion,
		},
	})
}

// agentMessageSubtypeDecision is the mailbox subtype of an escalation mailbox:
// the worker parked waiting on a decision the owner must make.
const agentMessageSubtypeDecision = "decision"

func (a *MainAgent) handleAgentNotify(evt Event) {
	payload, ok := evt.Payload.(tools.AgentNotifyPayload)
	if !ok {
		log.Errorf("handleAgentNotify: invalid payload type payload_type=%v", fmt.Sprintf("%T", evt.Payload))
		return
	}
	msg := strings.TrimSpace(payload.Message)
	sub := a.subAgentByID(evt.SourceID)
	if sub == nil {
		log.Debugf("dropping report from abandoned subagent agent_id=%v", evt.SourceID)
		return
	}
	if isTerminalSubAgentState(sub.State()) {
		// A settled runtime must not be resurrected by a queued or late
		// progress notice. Durable terminal outcomes (completion, failure,
		// user cancel) are absorbing: they are committed on this runtime, so
		// accepting the notice would revive a cancelled/completed attempt
		// without the explicit new-attempt machinery (resetForAttempt and the
		// task-record attempt bump) that terminal reuse requires.
		log.Debugf("dropping notify from settled subagent agent_id=%v state=%v", evt.SourceID, sub.State())
		return
	}
	if !sub.setState(SubAgentStateRunning, msg) {
		return
	}
	a.noteSubAgentStateTransition(sub, SubAgentStateRunning)
	a.persistSubAgentMeta(sub)
	ownerAgentID, ownerTaskID, _, _ := sub.ownerSnapshot()
	messageType := AgentMessageType(strings.TrimSpace(payload.MessageType))
	if messageType == "" {
		messageType = AgentMessageTypeProgress
	}
	// The durable mailbox row and the AgentNotifyEvent share one (kind,
	// subtype) source so a restored session badges the notice exactly as the
	// live card did (see the TUI's subAgentMailboxCardTitle). Progress stays
	// the default: kind is an optional hint, and without a value the row must
	// keep its progress snapshot routing.
	kind := SubAgentMailboxKind(strings.TrimSpace(payload.Kind))
	if kind == "" {
		kind = SubAgentMailboxKindProgress
	}
	notifyMsg := &SubAgentMailboxMessage{
		AgentID:        evt.SourceID,
		TaskID:         taskIDForSub(sub),
		OwnerAgentID:   ownerAgentID,
		OwnerTaskID:    ownerTaskID,
		InReplyTo:      firstReplyMessageID(sub),
		Kind:           kind,
		MessageType:    messageType,
		Subtype:        strings.TrimSpace(payload.Subtype),
		CorrelationID:  strings.TrimSpace(payload.CorrelationID),
		MessagePayload: append(json.RawMessage(nil), payload.Payload...),
		Priority:       SubAgentMailboxPriorityNotify,
		Summary:        msg,
		Payload:        msg,
		RequiresAck:    false,
		// A notify's kind/subtype describe what the worker says about itself;
		// they are display metadata, never a trusted lifecycle event. Mark the
		// row report-only so the registry keeps mirroring the notice's text but
		// never flips the task to completed/blocked/decision_required on a
		// running worker's say-so (see syncTaskRecordFromMailbox).
		ReportOnly: true,
	}
	a.queueLoopEvent(Event{Type: EventSubAgentMailbox, SourceID: evt.SourceID, Payload: notifyMsg})
	if strings.TrimSpace(notifyMsg.MessageID) == "" {
		notifyMsg.MessageID = a.nextSubAgentMailboxMessageID(evt.SourceID)
	}
	a.emitToTUI(AgentNotifyEvent{
		AgentID:       evt.SourceID,
		TaskID:        sub.taskID,
		AgentType:     sub.agentDefName,
		ParentAgentID: controlPlaneAgentID(ownerAgentID),
		ParentTaskID:  ownerTaskID,
		TargetAgentID: controlPlaneAgentID(ownerAgentID),
		TargetTaskID:  ownerTaskID,
		Kind:          string(kind),
		Subtype:       strings.TrimSpace(payload.Subtype),
		Message:       msg,
	})
	a.emitToTUI(AgentStatusEvent{AgentID: evt.SourceID, Status: "running", Message: msg})
	log.Debugf("SubAgent report received agent=%v message_len=%v", evt.SourceID, len(msg))
}

func (a *MainAgent) handleEscalate(evt Event) {
	payload, ok := evt.Payload.(tools.AgentRequestPayload)
	if !ok {
		log.Errorf("handleEscalate: invalid payload type payload_type=%v", fmt.Sprintf("%T", evt.Payload))
		return
	}
	reason := strings.TrimSpace(payload.Reason)
	log.Infof("SubAgent escalated to owner agent source=%v reason=%v", evt.SourceID, reason)
	sub := a.subAgentByID(evt.SourceID)
	if sub == nil {
		log.Debugf("dropping escalate from abandoned subagent agent_id=%v", evt.SourceID)
		return
	}
	if sub.reparkAfterOwnerReply.Swap(false) {
		a.reparkSubAgentAfterOwnerReply(sub, reason)
		return
	}
	request, err := a.createAgentRequest(sub, payload)
	if err != nil {
		a.queueLoopEvent(Event{Type: EventAgentError, SourceID: evt.SourceID, Payload: fmt.Errorf("persist agent request: %w", err)})
		return
	}
	// Count the escalation against the durable task before the worker parks: the
	// budget that refuses a repeated unanswered escalation is read from this
	// record by the worker itself.
	a.recordSubAgentEscalation(sub, request.RequestMessageID)
	a.handleSubAgentStateChangedEvent(Event{
		Type:     EventSubAgentStateChanged,
		SourceID: evt.SourceID,
		Payload:  &SubAgentStateChangedPayload{State: SubAgentStateWaitingOwner, Summary: reason, InstanceID: sub.instanceID, TaskID: sub.taskID},
	})
	ownerAgentID, ownerTaskID, _, _ := sub.ownerSnapshot()
	a.releaseSubAgentSlot(sub)
	a.emitActivity(evt.SourceID, ActivityIdle, "")
	a.queueLoopEvent(Event{Type: EventSubAgentMailbox, SourceID: evt.SourceID, Payload: &SubAgentMailboxMessage{
		AgentID:       evt.SourceID,
		TaskID:        taskIDForSub(sub),
		OwnerAgentID:  ownerAgentID,
		OwnerTaskID:   ownerTaskID,
		MessageID:     request.RequestMessageID,
		Kind:          SubAgentMailboxKindDecisionRequired,
		MessageType:   AgentMessageTypeRequest,
		Subtype:       agentMessageSubtypeDecision,
		CorrelationID: request.CorrelationID,
		Priority:      SubAgentMailboxPriorityInterrupt,
		Summary:       reason,
		Payload:       reason,
		RequiresAck:   true,
	}})
	a.parkSubAgent(evt.SourceID)
}

func (a *MainAgent) handleAgentLog(evt Event) {
	msg, _ := evt.Payload.(string)
	log.Debugf("SubAgent log agent=%v message=%v", evt.SourceID, msg)
	a.emitToTUI(InfoEvent{Message: msg, AgentID: evt.SourceID})
}

func (a *MainAgent) handleJobFinished(evt Event) {
	payload, ok := evt.Payload.(*tools.JobFinishedPayload)
	if !ok || payload == nil {
		log.Errorf("handleJobFinished: invalid payload type payload_type=%v", fmt.Sprintf("%T", evt.Payload))
		return
	}
	backgroundID := payload.EffectiveID()
	// The notification is consumed here, or deliberately kept pending below;
	// either way it stops being a pending wake once this handler has made its
	// decision, which is what lets headless running_jobs report the final count
	// after the JOB RESULT is durable.
	ackNotification := true
	defer func() {
		if ackNotification {
			tools.AckJobFinishedNotification(payload.SessionDir, backgroundID)
		}
	}()

	// A job that finished after a session switch must not be written into the
	// new session's transcript. The completion event carries the session the
	// job was started in; an empty value means the sender could not determine
	// it, in which case delivery proceeds rather than dropping the result.
	if payload.SessionDir != "" && payload.SessionDir != a.SessionDir() {
		log.Debugf("handleJobFinished: dropping cross-session completion background_id=%v job_session=%v active_session=%v", backgroundID, payload.SessionDir, a.SessionDir())
		return
	}

	// A terminal result already surfaced to the model (a foreground result or a
	// terminal job_output read) must not be delivered again as a background
	// completion. An unknown id still claims successfully so a replayed or
	// evicted notification is never silently dropped.
	if !tools.ClaimJobReported(payload.SessionDir, backgroundID) {
		return
	}

	// A parent-cancelled job stops because its task is about to settle, so its
	// terminal result must not wake that task or forward its full output into
	// main. Keep it in the task's owned mailbox for a later legal activation.
	if payload.RetainForOwner && payload.ParentCancelled {
		if retained, durable := a.retainParentCancelledJobResult(payload, backgroundID); retained {
			if !durable {
				ackNotification = false
			}
			return
		}
	}

	// This exact job may be what a waiting_job task is parked on. Its result
	// belongs to that task's own transcript — not to the main inbox and not to
	// another owner — and the wait is over only once every pending job has
	// finished. The mailbox row must be durable before the pending ID is
	// removed or the notification is acked; a failed append keeps both and
	// parks the result for retry.
	if waitRecord := a.waitingJobRecordFor(payload, backgroundID); waitRecord != nil {
		if !a.deliverWaitingJobResult(payload, backgroundID, waitRecord) {
			ackNotification = false
		}
		return
	}

	// Resolve the owner: "" and the main agent's own instanceID belong to the
	// main transcript, a live sub-agent owns its own AgentID, and an owner that
	// already terminated falls back to the main transcript below.
	var sub *SubAgent
	if payload.AgentID != "" && payload.AgentID != a.instanceID {
		sub = a.subs.subAgent(payload.AgentID)
	}
	// A waiting_owner task is parked until its owner decides, so it has no live
	// runtime while the jobs it detached keep finishing. A completion that
	// names that task's exact attempt is still the task's own result: it belongs
	// in the owner's durable queue, where a later activation drains it, instead
	// of being forwarded into main's transcript as an orphaned result.
	waitingOwner := a.waitingOwnerJobRecord(payload, sub)
	// An owner reply rehydrates the same task and attempt under a new instance,
	// so a job the previous instance detached still reports that old AgentID.
	// Attribute it to the current runtime instead of main, but only when the old
	// instance belongs to this exact task attempt's durable history and the
	// replacement runtime still accepts the result at the same attempt.
	var rehydratedOwner *SubAgent
	if sub == nil && waitingOwner == nil {
		rehydratedOwner = a.rehydratedOwnerRuntimeForJobResult(payload)
	}
	if sub == nil && waitingOwner == nil && rehydratedOwner == nil && payload.AgentID != "" && payload.AgentID != a.instanceID {
		// A parked owner has no live runtime by design; its detached job
		// outlives the park and the completion reports here. Only an
		// unexpectedly missing owner (no durable record either) stays a
		// warning.
		if a.taskRecordByInstanceID(payload.AgentID) != nil {
			log.Infof("handleJobFinished: owner subagent parked or settled, attributing to main agent_id=%v background_id=%v", payload.AgentID, backgroundID)
		} else {
			log.Warnf("handleJobFinished: owner subagent not found, attributing to main agent_id=%v background_id=%v", payload.AgentID, backgroundID)
		}
	}

	// Every finished job becomes one durable background_result mailbox row,
	// persisted before it is shown. The owner's transcript receives it at the
	// next request boundary (immediately when the owner is idle), so a result
	// queued behind a busy turn survives a restart or a session switch and is
	// replayed by restore. The JOB RESULT card is emitted only once that
	// transcript append is durable, so a queued-but-undelivered result shows up
	// in the pending area instead of as a card with no backing message.
	mailbox := SubAgentMailboxMessage{
		MessageID:     tools.JobResultMessageID(backgroundID),
		Kind:          SubAgentMailboxKindBackgroundResult,
		Priority:      SubAgentMailboxPriorityNotify,
		MessageType:   AgentMessageTypeNotice,
		Summary:       backgroundResultContent(payload),
		SourceTaskID:  strings.TrimSpace(payload.TaskID),
		SourceAttempt: payload.TaskAttempt,
	}
	if sub != nil {
		// The job producer stamps the durable task attempt that started the
		// job from the runtime's own tool context, so this live runtime is
		// self-owned only when the payload names its exact task and attempt.
		// A mismatch means an older attempt's completion arrived after the same
		// runtime was revived in place: it has no live-owner route (which would
		// bypass the current wait via ContinueFromContext) and falls back to the
		// generic main inbox without borrowing the current attempt's identity.
		payloadTaskID := strings.TrimSpace(payload.TaskID)
		if payloadTaskID != "" && payloadTaskID == strings.TrimSpace(sub.taskID) &&
			payload.TaskAttempt != 0 && payload.TaskAttempt == sub.Attempt() {
			mailbox.OwnerAgentID = sub.instanceID
			mailbox.OwnerTaskID = taskIDForSub(sub)
			mailbox.TaskID = payloadTaskID
			mailbox.Attempt = sub.Attempt()
			mailbox.BackgroundID = backgroundID
		}
	}
	if waitingOwner != nil {
		mailbox.TaskID = waitingOwner.TaskID
		mailbox.Attempt = waitingOwner.Attempt
		mailbox.BackgroundID = backgroundID
		mailbox.OwnerTaskID = waitingOwner.TaskID
		mailbox.OwnerAgentID = strings.TrimSpace(waitingOwner.LatestInstanceID)
		if mailbox.OwnerAgentID == "" {
			mailbox.OwnerAgentID = strings.TrimSpace(payload.AgentID)
		}
	}
	if rehydratedOwner != nil {
		mailbox.TaskID = strings.TrimSpace(payload.TaskID)
		mailbox.Attempt = payload.TaskAttempt
		mailbox.BackgroundID = backgroundID
		mailbox.OwnerAgentID = rehydratedOwner.instanceID
		mailbox.OwnerTaskID = strings.TrimSpace(payload.TaskID)
	}
	if !payload.UserStopped && !payload.RetainForOwner {
		// The operator already knows they stopped it, so the completion toast
		// would only repeat what they just did; the result still lands in the
		// transcript as a mailbox row below.
		a.emitToTUI(ToastEvent{Message: fmt.Sprintf("Background job %s finished", backgroundID), Level: backgroundCompletionToastLevel(payload.Status), AgentID: payload.AgentID})
	}
	a.enqueueSubAgentMailbox(mailbox)
	if strings.TrimSpace(mailbox.OwnerAgentID) == "" && a.turn == nil && !a.mailboxDeliveryPaused.Load() {
		a.drainSubAgentInbox()
	}
}

// waitingOwnerJobRecord returns the durable record of the exact waiting_owner
// task and attempt that owns a finished background job, or nil. The record may
// be parked or may already have a context-only rehydrated runtime that still
// reports waiting_owner; either way the job's missing original runtime is not
// evidence that the result belongs to main. Attribution requires the payload
// to name the record's exact task and attempt, which keeps a stale, replayed,
// or foreign completion from borrowing the owner's queue.
func (a *MainAgent) waitingOwnerJobRecord(payload *tools.JobFinishedPayload, live *SubAgent) *DurableTaskRecord {
	if a == nil || payload == nil || live != nil {
		return nil
	}
	taskID := strings.TrimSpace(payload.TaskID)
	if taskID == "" || payload.TaskAttempt == 0 {
		return nil
	}
	rec := a.taskRecordByTaskID(taskID)
	if rec == nil || strings.TrimSpace(rec.TaskID) != taskID || rec.Attempt != payload.TaskAttempt {
		return nil
	}
	if SubAgentState(strings.TrimSpace(rec.State)) != SubAgentStateWaitingOwner {
		return nil
	}
	return rec
}

// rehydratedOwnerRuntimeForJobResult returns the current runtime of the exact
// task attempt that produced a finished job when the job's original instance is
// gone but remains in the task's durable instance history. An owner reply
// rehydrates the same task and attempt under a new instance, so a job the
// previous instance detached still reports the old AgentID; that result belongs
// in the current runtime's queue instead of main. Stale, replayed, or foreign
// completions are rejected: the payload must name the record's exact task and
// attempt, its AgentID must be part of that record's history, and the
// replacement runtime must still be at the same attempt. A waiting_owner
// runtime is handled by waitingOwnerJobRecord instead; terminal runtimes reject
// the result, and the owned-mailbox router holds a self-owned result while the
// runtime is waiting on a descendant or job.
func (a *MainAgent) rehydratedOwnerRuntimeForJobResult(payload *tools.JobFinishedPayload) *SubAgent {
	if a == nil || payload == nil {
		return nil
	}
	taskID := strings.TrimSpace(payload.TaskID)
	if taskID == "" || payload.TaskAttempt == 0 {
		return nil
	}
	rec := a.taskRecordByTaskID(taskID)
	if rec == nil || strings.TrimSpace(rec.TaskID) != taskID || rec.Attempt != payload.TaskAttempt {
		return nil
	}
	if !durableTaskRecordIncludesInstance(rec, payload.AgentID) {
		return nil
	}
	runtime := a.subs.subAgentByTaskID(taskID)
	if runtime == nil || strings.TrimSpace(runtime.taskID) != taskID || runtime.Attempt() != payload.TaskAttempt {
		return nil
	}
	switch runtime.State() {
	case SubAgentStateRunning, SubAgentStateIdle, SubAgentStateWaitingDescendant, SubAgentStateWaitingJob:
		return runtime
	default:
		return nil
	}
}

// backgroundResultContent is the exact text stored on the durable
// background_result row and later appended to the owner's transcript, so the
// live card and the restored card derive from the same raw text. The job
// registry is the only producer and always fills Message with the completion
// report, so there is no fallback format to reconcile.
func backgroundResultContent(payload *tools.JobFinishedPayload) string {
	return strings.TrimSpace(payload.Message)
}

func backgroundCompletionToastLevel(status string) string {
	lower := strings.ToLower(strings.TrimSpace(status))
	if strings.Contains(lower, "cancel") {
		return "warn"
	}
	if strings.Contains(lower, "error") || strings.Contains(lower, "failed") || strings.Contains(lower, "timed out") || strings.Contains(lower, "exit status") {
		return "error"
	}
	return "info"
}

func (a *MainAgent) CreateSubAgent(ctx context.Context, req tools.SubAgentRequest) (result tools.TaskHandle, resultErr error) {
	finish, err := a.beginSessionStructural(ctx, true)
	if err != nil {
		return tools.TaskHandle{}, err
	}
	defer finish()
	description := req.Description
	agentType := req.AgentType
	planTaskRef := req.PlanTaskRef
	semanticTaskKey := req.SemanticTaskKey
	requestCtx := ctx
	caller, err := a.canCallerDelegate(ctx)
	if err != nil {
		return tools.TaskHandle{}, err
	}
	if a.shuttingDown.Load() || a.admissionPaused.Load() {
		return tools.TaskHandle{}, fmt.Errorf("cannot delegate during shutdown or session transition")
	}
	admissionEpoch := a.admissionEpoch.Load()
	agentType = strings.TrimSpace(agentType)
	if !delegateAgentAvailable(caller.Ruleset, agentType) {
		return tools.TaskHandle{}, fmt.Errorf("agent type %q is denied by Delegate permission policy", agentType)
	}
	maxChildren := effectiveDirectActiveChildLimit(caller.Delegation)
	n := a.adhocSeq.Add(1)
	taskID := fmt.Sprintf("adhoc-%d", n)
	planTaskRef = strings.TrimSpace(planTaskRef)
	semanticTaskKey = strings.TrimSpace(semanticTaskKey)
	agentDef, err := a.resolveAgentDef(agentType)
	if err != nil {
		return tools.TaskHandle{}, err
	}
	selectedModelPool := strings.TrimSpace(req.ModelPool)
	var models []string
	if selectedModelPool != "" {
		models, err = workflowPoolModels(agentDef, selectedModelPool)
		if err != nil {
			return tools.TaskHandle{}, err
		}
	} else {
		// Capture the role default once and derive both the initial fallback
		// chain and the durable task selection from that snapshot. A role
		// default may change while admission is in progress; the new task must
		// not combine a pool name from one read with models from another.
		selectedModelPool = a.effectiveSubAgentPool(agentDef)
		if selectedModelPool != "" {
			models = agentDef.PoolModels(selectedModelPool)
		}
	}
	// Delegate already refused an unusable contract, but CreateSubAgent is the
	// admission point for every caller and recompiles from the canonical bytes
	// it was handed, so an invalid contract never reaches a worker.
	resultSchema, resultSchemaJSON, err := tools.CompileResultSchema(req.ResultSchema)
	if err != nil {
		return tools.TaskHandle{}, fmt.Errorf("invalid result_schema: %w", err)
	}
	// Resolve the caller's working directory before any admission work: it
	// drives both the worker's tools and its initial binding.
	requestedWorkDir := caller.WorkDir
	admission := &subAgentAdmission{
		taskID:          taskID,
		ownerAgentID:    caller.AgentID,
		ownerTaskID:     caller.TaskID,
		agentType:       agentType,
		planTaskRef:     planTaskRef,
		semanticTaskKey: semanticTaskKey,
	}
	admissionStartedAt := time.Now()
	a.admissionMu.Lock()
	a.orchestrationMetrics.recordAdmissionWait(time.Since(admissionStartedAt))
	if a.shuttingDown.Load() || a.admissionPaused.Load() || a.admissionEpoch.Load() != admissionEpoch || requestCtx.Err() != nil {
		a.admissionMu.Unlock()
		if err := requestCtx.Err(); err != nil {
			return tools.TaskHandle{}, err
		}
		return tools.TaskHandle{}, fmt.Errorf("delegate invalidated by session or lifecycle change")
	}
	a.subs.mu.Lock()
	if !caller.IsMain {
		owner := a.subs.runtimeLocked(caller.AgentID)
		if owner == nil || strings.TrimSpace(owner.TaskID()) != strings.TrimSpace(caller.TaskID) || !isNonTerminalTaskState(string(owner.State())) {
			a.subs.mu.Unlock()
			a.admissionMu.Unlock()
			return tools.TaskHandle{}, fmt.Errorf("delegate owner task is no longer active")
		}
	}
	existing, duplicate := a.findDuplicateTaskLocked(caller.AgentID, caller.TaskID, agentType, planTaskRef, semanticTaskKey)
	// Only a confirmed duplicate — the identical explicit semantic_task_key —
	// rejects the delegation here. A probable duplicate (a plan_task_ref match)
	// falls through and creates a real task: whether the two tasks really are
	// one deliverable is the model's decision. A probable match must also never
	// join a pending admission, so it never waits for another task's handle.
	rejected := existing != nil && duplicate == taskDuplicateExplicitKey
	var pendingDuplicate *subAgentAdmission
	if !rejected {
		// A probable registry match (or no registry match at all) still leaves
		// pending admissions to screen: a rejecting pending admission — the
		// identical explicit semantic_task_key — dominates, and only such a
		// pending match may later be waited on. A pending probable match
		// annotates the started handle instead.
		var pendingExisting *DurableTaskRecord
		var pendingDup taskDuplicateDisposition
		pendingExisting, pendingDup, pendingDuplicate = a.findPendingDuplicateTaskLocked(caller.AgentID, caller.TaskID, agentType, planTaskRef, semanticTaskKey)
		if pendingExisting != nil && pendingDup == taskDuplicateExplicitKey {
			rejected = true
		} else if pendingExisting != nil && existing == nil {
			existing, duplicate = pendingExisting, pendingDup
		}
	}
	probableDuplicate := !rejected && existing != nil && duplicate == taskDuplicateProbable
	if rejected {
		a.subs.mu.Unlock()
		a.admissionMu.Unlock()
		if pendingDuplicate != nil {
			select {
			case <-pendingDuplicate.done:
				return pendingDuplicate.result, pendingDuplicate.err
			case <-requestCtx.Done():
				return tools.TaskHandle{}, requestCtx.Err()
			case <-a.parentCtx.Done():
				return tools.TaskHandle{}, a.parentCtx.Err()
			}
		}
		return duplicateTaskHandle(existing), nil
	}
	if a.directNonTerminalChildCountLocked(caller.AgentID, caller.TaskID) >= maxChildren {
		a.subs.mu.Unlock()
		a.admissionMu.Unlock()
		return tools.TaskHandle{
			Status:  "child_limit_reached",
			Message: fmt.Sprintf("direct non-terminal child limit reached (max_children=%d)", maxChildren),
		}, nil
	}
	if !agentDef.IsExternalBackend() && a.llmFactory == nil {
		a.subs.mu.Unlock()
		a.admissionMu.Unlock()
		return tools.TaskHandle{}, fmt.Errorf("LLM client factory not configured; call SetLLMFactory before creating SubAgents")
	}
	if a.governor != nil && a.governor.tryAcquireRuntime() {
		admission.slotHeld = true
	} else {
		a.subs.mu.Unlock()
		a.admissionMu.Unlock()
		a.warnOnRuntimeSlotDrift("CreateSubAgent capacity refusal")
		return tools.TaskHandle{}, fmt.Errorf("%w (cap=%d), wait for a running agent to complete", errWorkflowRuntimeCapacity, cap(a.sem))
	}
	a.subs.addAdmissionLocked(admission)
	a.subs.mu.Unlock()
	a.admissionMu.Unlock()
	admissionCommitted := false
	defer func() {
		if !admissionCommitted {
			a.releaseSubAgentAdmission(admission)
		}
		admission.complete(result, resultErr)
	}()
	var subLLMClient *llm.Client
	clientCommitted := false
	defer func() {
		if !clientCommitted && subLLMClient != nil {
			subLLMClient.Close()
		}
	}()
	var extraMCPTools []tools.Tool
	instanceID := NextInstanceID(agentDef.Name)
	subCtx, cancel := context.WithCancel(a.parentCtx)
	var rt subAgentRuntime
	if agentDef.IsExternalBackend() {
		worker, workerErr := a.newExternalWorker(externalWorkerConfig{
			agentDef:         agentDef,
			instanceID:       instanceID,
			taskID:           taskID,
			taskDesc:         description,
			planTaskRef:      planTaskRef,
			semanticTaskKey:  semanticTaskKey,
			resultSchemaJSON: resultSchemaJSON,
			caller:           caller,
			workDir:          requestedWorkDir,
			ctx:              subCtx,
			cancel:           cancel,
		})
		if workerErr != nil {
			cancel()
			return tools.TaskHandle{}, workerErr
		}
		rt = worker
	} else {
		subLLMClient, err = a.llmFactory("", models, agentDef.Variant)
		if err != nil {
			cancel()
			return tools.TaskHandle{}, modelPoolInitError(agentDef.Name, selectedModelPool, err)
		}
		a.applyServiceTierToClient(subLLMClient)
		if len(agentDef.MCP) > 0 {
			extraMCPTools, err = a.getOrCreateAgentMCP(agentDef.Name, agentDef.MCP)
			if err != nil {
				cancel()
				return tools.TaskHandle{}, err
			}
		}
		subCfg := a.baseSubAgentConfig(agentDef, instanceID, subLLMClient, subCtx, cancel, extraMCPTools)
		if strings.TrimSpace(requestedWorkDir) != "" {
			subCfg.WorkDir = requestedWorkDir
		}
		// A worker that inherits a caller working in a managed checkout must record
		// it: the environment block and completion report name the checkout its
		// relative paths belong to.
		if caller.WorkDirState.WorktreeID != "" {
			inherited := caller.WorkDirState
			inherited.Generation = 0
			subCfg.WorkDirState = inherited
		}
		// The instructions follow the checkout the worker starts in, not the
		// snapshot its parent froze.
		subCfg.TaskID = taskID
		subCfg.TaskDesc = description
		subCfg.PlanTaskRef = planTaskRef
		subCfg.SemanticKey = semanticTaskKey
		subCfg.ModelPool = req.ModelPool
		subCfg.SelectedModelPool = selectedModelPool
		subCfg.OwnerAgentID = caller.AgentID
		subCfg.OwnerTaskID = caller.TaskID
		subCfg.Depth = caller.Depth + 1
		subCfg.JoinToOwner = !caller.IsMain && caller.Delegation.ChildJoinEnabled()
		subCfg.ResultSchema = resultSchema
		subCfg.ResultSchemaJSON = resultSchemaJSON
		rt = NewSubAgent(subCfg)
	}
	admissionStartedAt = time.Now()
	a.admissionMu.Lock()
	a.orchestrationMetrics.recordAdmissionWait(time.Since(admissionStartedAt))
	if a.shuttingDown.Load() || a.admissionPaused.Load() || a.admissionEpoch.Load() != admissionEpoch || requestCtx.Err() != nil {
		a.admissionMu.Unlock()
		rt.abortStartup()
		if err := requestCtx.Err(); err != nil {
			return tools.TaskHandle{}, err
		}
		return tools.TaskHandle{}, fmt.Errorf("delegate invalidated by session or lifecycle change")
	}
	a.subs.mu.Lock()
	if a.subs.admissions[taskID] != admission {
		a.subs.mu.Unlock()
		a.admissionMu.Unlock()
		rt.abortStartup()
		return tools.TaskHandle{}, fmt.Errorf("delegate admission was cancelled")
	}
	if !caller.IsMain {
		owner := a.subs.runtimeLocked(caller.AgentID)
		ownerSub := asSubAgent(owner)
		if ownerSub == nil || strings.TrimSpace(ownerSub.TaskID()) != strings.TrimSpace(caller.TaskID) ||
			!isNonTerminalTaskState(string(ownerSub.State())) || ownerSub.rejectsNewTurns() {
			a.subs.mu.Unlock()
			a.admissionMu.Unlock()
			rt.abortStartup()
			return tools.TaskHandle{}, fmt.Errorf("delegate owner task is no longer active")
		}
	}
	if !rt.injectInitialInput(description) {
		a.subs.mu.Unlock()
		a.admissionMu.Unlock()
		rt.abortStartup()
		return tools.TaskHandle{}, fmt.Errorf("SubAgent %s rejected its initial task", rt.InstanceID())
	}
	initialMessageCommitted := false
	defer func() {
		if !initialMessageCommitted {
			rt.removeInitialInput()
		}
	}()
	registrationSessionDir := a.sessionDir
	registrationRecord := rt.buildTaskRecord(nil, "", a.explicitUserTurnCount.Load(), time.Now())
	a.subs.mu.Unlock()

	persistErr := rt.persistRegistration(registrationSessionDir, registrationRecord)
	if persistErr != nil {
		_ = os.Remove(subAgentMetaPath(registrationSessionDir, rt.InstanceID()))
		a.admissionMu.Unlock()
		rt.abortStartup()
		return tools.TaskHandle{}, fmt.Errorf("persist initial durable task registration: %w", persistErr)
	}

	a.subs.mu.Lock()
	if a.subs.admissions[taskID] != admission || requestCtx.Err() != nil {
		a.subs.mu.Unlock()
		rt.removeRegistration(registrationSessionDir, taskID)
		a.admissionMu.Unlock()
		rt.abortStartup()
		if err := requestCtx.Err(); err != nil {
			return tools.TaskHandle{}, err
		}
		return tools.TaskHandle{}, fmt.Errorf("delegate admission was cancelled after persistence")
	}
	a.subs.removeAdmissionLocked(taskID)
	admission.slotHeld = false
	rt.takeSlot()
	a.publishSubAgentLocked(rt, taskID, registrationRecord)
	a.subs.mu.Unlock()
	if sub := asSubAgent(rt); sub != nil {
		sub.persistRecoverySnapshot(taskID)
	}
	admissionCommitted = true
	clientCommitted = true
	initialMessageCommitted = true
	// Registration and slot transfer are final. Capture the start before
	// launching the worker or letting a session switch replace its owner.
	a.fireTaskStartHook(registrationSessionDir, registrationRecord, agentDef.IsExternalBackend())
	// Start while still holding admissionMu: a session switch's
	// external-worker snapshot takes the same lock, and a runtime that is
	// registered but not yet started would be skipped there as "no process
	// exists" — the switch would then abandon a running worker and drop its
	// deferred settlement.
	rt.startRuntime()
	a.admissionMu.Unlock()

	log.Infof("SubAgent created and started instance=%v task_id=%v agent_def=%v", instanceID, taskID, agentDef.Name)
	a.emitToTUI(AgentStartedEvent{
		AgentID:       instanceID,
		TaskID:        taskID,
		AgentType:     agentDef.Name,
		Description:   description,
		ParentAgentID: controlPlaneAgentID(caller.AgentID),
		ParentTaskID:  caller.TaskID,
	})
	a.emitToTUI(AgentStatusEvent{AgentID: instanceID, Status: "running", Message: fmt.Sprintf("Started task %s: %s", taskID, truncateString(description, 80))})
	handle := tools.TaskHandle{
		Status:          "started",
		TaskID:          taskID,
		AgentID:         instanceID,
		Message:         "running in background",
		PlanTaskRef:     planTaskRef,
		SemanticTaskKey: semanticTaskKey,
	}
	if probableDuplicate {
		handle = duplicateHintedTaskHandle(handle, existing, pendingDuplicate)
	}
	return handle, nil
}

// publishSubAgentLocked makes sub visible to the runtime (the live-agent
// registry, the durable task record, and the task-change signal). The caller
// must hold a.subs.mu. This is the shared commit step of CreateSubAgent and
// rehydrateTaskAsActivationLeader: both call it only after their durable
// registration writes have succeeded and their admission/activation slot
// ownership has been transferred, so from this point on nothing is rolled back
// and the two failure paths stay symmetric by construction.
func (a *MainAgent) publishSubAgentLocked(rt subAgentRuntime, taskID string, record *DurableTaskRecord) {
	a.subs.subAgents[rt.InstanceID()] = rt
	a.subs.taskRecords[taskID] = cloneDurableTaskRecord(record)
}

// persistSubAgentRecoverySnapshot best-effort persists a recovery snapshot
// that reflects sub's publish. A write failure must not fail the surrounding
// creation or reactivation: the task registry and the instance meta file are
// the durable source of truth for restore, and the next saveRecoverySnapshot
// rewrites the snapshot from live state, so the only cost of a failed write is
// a wider pre-existing crash-to-next-snapshot window. Log instead of rolling
// the already-published sub back (rolling back would also need to release the
// runtime slot, which is exactly the asymmetric path that used to leak it).
func (a *MainAgent) persistSubAgentRecoverySnapshot(sub *SubAgent, taskID string) {
	if a.recoveryManager() == nil {
		return
	}
	if err := a.persistSnapshotLocked(a.buildRecoverySnapshot); err != nil {
		log.Warnf("failed to persist recovery snapshot after publishing SubAgent instance=%v task_id=%v error=%v", sub.instanceID, taskID, err)
	}
}

func (a *MainAgent) subAgentByID(agentID string) *SubAgent {
	return a.subs.subAgent(agentID)
}

func taskIDForSub(sub *SubAgent) string {
	if sub == nil {
		return ""
	}
	return sub.taskID
}

func (a *MainAgent) resolveAgentDef(agentType string) (*config.AgentConfig, error) {
	if agentType == "" {
		available := a.resolveAvailableAgents()
		names := make([]string, 0, len(available))
		for _, ac := range available {
			names = append(names, ac.Name)
		}
		return nil, fmt.Errorf("agent_type is required; available types: %v", names)
	}
	var cfg *config.AgentConfig
	if a.agentConfigs != nil {
		if c, ok := a.agentConfigs[agentType]; ok {
			cfg = c
		}
	}
	if cfg == nil {
		builtins := config.BuiltinAgentConfigs()
		if c, ok := builtins[agentType]; ok {
			cfg = c
		}
	}
	if cfg == nil {
		available := a.resolveAvailableAgents()
		names := make([]string, 0, len(available))
		for _, ac := range available {
			names = append(names, ac.Name)
		}
		return nil, fmt.Errorf("unknown agent type %q; available subagent types: %v", agentType, names)
	}
	if !cfg.IsSubAgent() {
		return nil, fmt.Errorf("agent %q has mode %q and cannot be used as a SubAgent; only subagent-mode agents are allowed", agentType, cfg.Mode)
	}
	return cfg, nil
}

func (a *MainAgent) SetLLMFactory(fn func(systemPrompt string, agentModels []string, variant string) (*llm.Client, error)) {
	a.llmFactory = fn
}

func (a *MainAgent) HasAvailableSubAgents() bool {
	return len(a.resolveAvailableAgents()) > 0
}

func (a *MainAgent) AvailableSubAgents() []tools.AgentInfo {
	activeName := ""
	if cfg := a.currentActiveConfig(); cfg != nil {
		activeName = cfg.Name
	}
	// Directory membership: the delegate catalog always reflects the
	// configured ruleset and never the YOLO transformation.
	return a.availableSubAgentInfosForRuleset(a.effectiveRuleset(), activeName)
}

// delegateAgentAvailable answers directory membership: does this ruleset admit
// the agent type at all. It always evaluates the configured ruleset — the YOLO
// transformation keeps scoped delegate denies bound (they name the catalog, not
// path friction), so the admission decision is toggle-independent.
func delegateAgentAvailable(ruleset permission.Ruleset, agentType string) bool {
	if len(ruleset) == 0 {
		return true
	}
	return ruleset.Evaluate(tools.NameDelegate, strings.TrimSpace(agentType)) != permission.ActionDeny
}

func (a *MainAgent) availableSubAgentInfosForRuleset(ruleset permission.Ruleset, excludedName string) []tools.AgentInfo {
	agents := a.availableSubAgentsForRuleset(ruleset, excludedName)
	infos := make([]tools.AgentInfo, 0, len(agents))
	for _, ac := range agents {
		infos = append(infos, tools.AgentInfo{
			Name:        ac.Name,
			Description: ac.Description,
		})
	}
	return infos
}

func (a *MainAgent) resolveAvailableAgents() []*config.AgentConfig {
	agents := make([]*config.AgentConfig, 0, len(a.agentConfigs))
	for _, cfg := range a.agentConfigs {
		if cfg != nil && cfg.IsSubAgent() {
			agents = append(agents, cfg)
		}
	}
	return agents
}

func (a *MainAgent) rebuildCachedSubAgents() {
	agents := a.resolveAvailableAgents()
	result := make([]*config.AgentConfig, 0, len(agents))
	result = append(result, agents...)
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	a.cachedSubMu.Lock()
	a.cachedSubAgents = result
	a.cachedSubMu.Unlock()
}

func (a *MainAgent) availableSubAgentsForPrompt() []*config.AgentConfig {
	excludedName := ""
	if cfg := a.currentActiveConfig(); cfg != nil {
		excludedName = cfg.Name
	}
	return a.availableSubAgentsForRuleset(a.effectiveRuleset(), excludedName)
}

func (a *MainAgent) availableSubAgentsForRuleset(ruleset permission.Ruleset, excludedName string) []*config.AgentConfig {
	a.cachedSubMu.RLock()
	defer a.cachedSubMu.RUnlock()
	agents := make([]*config.AgentConfig, 0, len(a.cachedSubAgents))
	for _, ac := range a.cachedSubAgents {
		if ac == nil || ac.Name == excludedName || !delegateAgentAvailable(ruleset, ac.Name) {
			continue
		}
		agents = append(agents, ac)
	}
	return agents
}

func (a *MainAgent) validFocusedSubAgent() *SubAgent {
	if a == nil {
		return nil
	}
	sub := a.focusedAgent.Load()
	if sub == nil {
		return nil
	}
	current := a.subs.subAgent(sub.instanceID)
	if current == sub {
		return sub
	}
	a.focusedAgent.CompareAndSwap(sub, nil)
	return nil
}

func (a *MainAgent) enqueueRegisteredSubAgent(sub *SubAgent, enqueue func(*SubAgent) bool) bool {
	return a.withRegisteredSubAgent(sub, enqueue)
}

func (a *MainAgent) withRegisteredSubAgent(sub *SubAgent, fn func(*SubAgent) bool) bool {
	if a == nil || sub == nil || fn == nil {
		return false
	}
	sub.lifecycleMu.Lock()
	defer sub.lifecycleMu.Unlock()
	registered := a.subs.withSubAgent(sub.instanceID, func(current *SubAgent) bool { return current == sub })
	return registered && fn(sub)
}

func (a *MainAgent) focusedDurableTask() *DurableTaskRecord {
	if a == nil {
		return nil
	}
	a.focusedTaskMu.RLock()
	taskID := a.focusedTaskID
	a.focusedTaskMu.RUnlock()
	return a.taskRecordByTaskID(taskID)
}

type focusedAgentSnapshot struct {
	sub      *SubAgent
	external *externalWorker
	task     *DurableTaskRecord
	parked   bool
	// settled marks a terminal task whose runtime is gone without ever being
	// parked (a crash between settlement and park): its transcript stays
	// readable, while actions must refuse it until the task is delegated anew.
	settled bool
}

// externalBackendForTarget names the external coding-agent backend executing a
// focused target, or "" when Chord runs it itself. An external backend owns its
// model, context, usage, and skills, so focused facades must report those as
// unavailable instead of falling back to the main agent.
func externalBackendForTarget(target focusedAgentSnapshot) string {
	if target.external != nil {
		if kind := strings.TrimSpace(target.external.backend.Kind); kind != "" {
			return kind
		}
		return config.BackendKindClaudeCode
	}
	if target.task != nil && target.task.ExternalSession != nil {
		if kind := strings.TrimSpace(target.task.ExternalSession.Backend); kind != "" {
			return kind
		}
		return config.BackendKindClaudeCode
	}
	return ""
}

func (a *MainAgent) focusedExternalBackend() string {
	return externalBackendForTarget(a.focusedAgentSnapshot())
}

func (a *MainAgent) focusedConversationTarget() ConversationTarget {
	if sub := a.validFocusedSubAgent(); sub != nil {
		return ConversationTarget{AgentID: sub.instanceID, TaskID: sub.taskID}
	}
	if rec := a.focusedDurableTask(); rec != nil {
		return ConversationTarget{AgentID: rec.LatestInstanceID, TaskID: rec.TaskID}
	}
	return ConversationTarget{AgentID: identity.MainAgentID}
}

func (a *MainAgent) resolveConversationTarget(target ConversationTarget) (focusedAgentSnapshot, bool) {
	agentID := strings.TrimSpace(target.AgentID)
	taskID := strings.TrimSpace(target.TaskID)
	if taskID == "" && (agentID == "" || agentID == identity.MainAgentID) {
		return focusedAgentSnapshot{}, true
	}

	var rec *DurableTaskRecord
	if taskID != "" {
		if agentID != "" && agentID != identity.MainAgentID {
			if sub := a.subAgentByID(agentID); sub != nil {
				if strings.TrimSpace(sub.taskID) != taskID {
					return focusedAgentSnapshot{}, false
				}
				return focusedAgentSnapshot{sub: sub, task: a.taskRecordByTaskID(taskID)}, true
			}
		}
		rec = a.taskRecordByTaskID(taskID)
		if rec == nil || (agentID != "" && agentID != identity.MainAgentID && !durableTaskRecordIncludesInstance(rec, agentID)) {
			return focusedAgentSnapshot{}, false
		}
	} else {
		if sub := a.subAgentByID(agentID); sub != nil {
			return focusedAgentSnapshot{sub: sub, task: a.taskRecordByTaskID(sub.taskID)}, true
		}
		rec = a.taskRecordByInstanceID(agentID)
		if rec == nil {
			return focusedAgentSnapshot{}, false
		}
	}
	if sub := a.subAgentByTaskID(rec.TaskID); sub != nil {
		return focusedAgentSnapshot{sub: sub, task: rec}, true
	}
	if worker, ok := a.subs.runtimeByTaskID(rec.TaskID).(*externalWorker); ok {
		return focusedAgentSnapshot{external: worker, task: rec}, true
	}
	if rec.RuntimeParked {
		return focusedAgentSnapshot{task: rec, parked: true}, true
	}
	if isTerminalSubAgentState(SubAgentState(strings.TrimSpace(rec.State))) {
		return focusedAgentSnapshot{task: rec, settled: true}, true
	}
	return focusedAgentSnapshot{}, false
}

func (a *MainAgent) focusedAgentSnapshot() focusedAgentSnapshot {
	if sub := a.validFocusedSubAgent(); sub != nil {
		return focusedAgentSnapshot{sub: sub, task: a.taskRecordByTaskID(sub.taskID)}
	}
	if rec := a.focusedDurableTask(); rec != nil {
		if worker, ok := a.subs.runtimeByTaskID(rec.TaskID).(*externalWorker); ok {
			return focusedAgentSnapshot{external: worker, task: rec}
		}
		if rec.RuntimeParked {
			return focusedAgentSnapshot{task: rec, parked: true}
		}
		if isTerminalSubAgentState(SubAgentState(strings.TrimSpace(rec.State))) {
			// A settled terminal task (runtime gone without ever being parked)
			// keeps its transcript readable. Facades must surface it explicitly —
			// falling back to the main agent here would show the main role's
			// model/context/usage data while the user views the settled worker.
			return focusedAgentSnapshot{task: rec, settled: true}
		}
	}
	return focusedAgentSnapshot{}
}

func (a *MainAgent) setFocusedTaskID(taskID string) {
	a.focusedTaskMu.Lock()
	a.focusedTaskID = strings.TrimSpace(taskID)
	a.focusedTaskMu.Unlock()
}

func (a *MainAgent) FocusedTaskID() string {
	if a == nil {
		return ""
	}
	a.focusedTaskMu.RLock()
	defer a.focusedTaskMu.RUnlock()
	return strings.TrimSpace(a.focusedTaskID)
}

func (a *MainAgent) SwitchFocus(agentID string) {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" || agentID == "main" {
		a.focusedAgent.Store(nil)
		a.setFocusedTaskID("")
		return
	}
	sub := a.subs.subAgent(agentID)
	if sub != nil {
		a.focusedAgent.Store(sub)
		a.setFocusedTaskID(sub.taskID)
		return
	}
	if worker, ok := a.subs.runtime(agentID).(*externalWorker); ok {
		a.focusedAgent.Store(nil)
		a.setFocusedTaskID(worker.taskID)
		return
	}
	a.subs.mu.RLock()
	for taskID, rec := range a.subs.taskRecords {
		if rec != nil && rec.RuntimeParked && strings.TrimSpace(rec.LatestInstanceID) == agentID {
			a.subs.mu.RUnlock()
			a.focusedAgent.Store(nil)
			a.setFocusedTaskID(taskID)
			return
		}
	}
	a.subs.mu.RUnlock()
	if rec := a.taskRecordByInstanceID(agentID); rec != nil && (rec.RuntimeParked || isTerminalSubAgentState(SubAgentState(strings.TrimSpace(rec.State)))) {
		a.focusedAgent.Store(nil)
		a.setFocusedTaskID(rec.TaskID)
		return
	}
	a.focusedAgent.Store(nil)
	a.setFocusedTaskID("")
}

func (a *MainAgent) GetAllAgentsContextUsage() []AgentContextUsage {
	out := []AgentContextUsage{{AgentID: "main", ContextCurrent: a.ctxMgr.LastTotalContextTokens(), ContextLimit: a.ctxMgr.GetUsableCompactionBudget(), ContextMessageCount: a.ctxMgr.MessageCount()}}
	a.subs.mu.RLock()
	defer a.subs.mu.RUnlock()
	for _, sub := range a.subs.subAgentsLocked() {
		cur, limit := sub.GetContextStats()
		out = append(out, AgentContextUsage{AgentID: sub.instanceID, ContextCurrent: cur, ContextLimit: limit, ContextMessageCount: sub.GetContextMessageCount()})
	}
	return out
}
