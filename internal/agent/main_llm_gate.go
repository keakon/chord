package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/executiongate"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
)

type compactionContinuationKind string

type continuationPlan struct {
	deliveryWorkID   string
	kind             compactionContinuationKind
	turnID           uint64
	turnEpoch        uint64
	agentErrSourceID string
}

type compactionTarget struct {
	turnID       uint64
	turnEpoch    uint64
	sessionEpoch uint64
}

type compactionState struct {
	running           bool
	planID            uint64
	target            compactionTarget
	trigger           compactionTrigger
	discard           bool
	continuation      continuationPlan
	oversizeSuspended bool // main LLM call hit oversize while compaction running

	// Async compaction fields
	headSplit  int                // Snapshot boundary: len(messages) at compaction start
	cancel     context.CancelFunc // Cancel function for the compaction goroutine
	readyDraft *compactionDraft   // Draft waiting for continuation barrier to apply
}

const (
	compactionResumeMainLLM        compactionContinuationKind = "main_llm"
	compactionResumeLengthRecovery compactionContinuationKind = "length_recovery"
	compactionResumeIdle           compactionContinuationKind = "idle"
	// compactionResumeModelDriven resumes the same turn after a model-driven
	// checkpoint applies (or fails/skips). Unlike compactionResumeAutoContinue
	// it never creates a new logical turn and keeps the original turn epoch:
	// the reset was requested mid-turn by the tool batch, so the continuation
	// belongs to that turn.
	compactionResumeModelDriven compactionContinuationKind = "model_driven"
	// compactionResumeAutoContinue is used by threshold-based / usage-driven
	// auto compaction: once the durable summary is applied, the agent should
	// proactively start a new turn with the compacted context so the model
	// can continue progressing the task without user prompting. Manual
	// /compact still uses compactionResumeIdle (no auto continue).
	compactionResumeAutoContinue compactionContinuationKind = "auto_continue"
)

// pendingMainLLMCall remembers which continuation should resume after async compaction.
type pendingMainLLMCall struct {
	deliveryWorkID    string
	turnID            uint64
	turnEpoch         uint64
	agentErrSourceID  string
	planID            uint64
	sessionEpoch      uint64
	continuation      compactionContinuationKind
	oversizeSuspended bool
	selectedModelRef  string
	runningModelRef   string
}

func (s *compactionState) isRunning() bool {
	return s != nil && s.running
}

func (s *compactionState) pendingCall() *pendingMainLLMCall {
	if s == nil || !s.running {
		return nil
	}
	return &pendingMainLLMCall{
		deliveryWorkID:    s.continuation.deliveryWorkID,
		turnID:            s.continuation.turnID,
		turnEpoch:         s.continuation.turnEpoch,
		agentErrSourceID:  s.continuation.agentErrSourceID,
		planID:            s.planID,
		sessionEpoch:      s.target.sessionEpoch,
		continuation:      s.continuation.kind,
		oversizeSuspended: s.oversizeSuspended,
	}
}

func (a *MainAgent) currentCompactionPendingCall() *pendingMainLLMCall {
	return a.compactionState.pendingCall()
}

func (a *MainAgent) resetCompactionState() {
	a.compactionState = compactionState{}
	a.compactionSlotActive.Store(false)
}

func (a *MainAgent) beginCompactionState(planID uint64, target compactionTarget, trigger compactionTrigger, continuation continuationPlan, headSplit int, cancel context.CancelFunc) {
	continuation.deliveryWorkID = a.delivery.currentWorkID
	a.compactionState = compactionState{
		running:      true,
		planID:       planID,
		target:       target,
		trigger:      trigger,
		discard:      false,
		continuation: continuation,
		headSplit:    headSplit,
		cancel:       cancel,
	}
	a.compactionSlotActive.Store(true)
}

func (a *MainAgent) finishCompactionState() (pending *pendingMainLLMCall, discard bool) {
	pending = a.currentCompactionPendingCall()
	discard = a.compactionState.discard
	if a.compactionState.cancel != nil {
		a.compactionState.cancel()
	}
	a.resetCompactionState()
	if discard {
		pending = nil
	}
	return pending, discard
}

// resumeModelDrivenTurnAfterDiscard continues a turn whose next request the
// model-driven barrier deferred, when the compaction was then discarded rather
// than applied. finishCompactionState drops the pending call for a discarded
// compaction, so without this the deferred request has no consumer left: the
// turn stays alive with no LLM call in flight, every later user message queues
// behind it, and the session looks frozen until the turn is cancelled.
//
// The settle path has already emitted the compact_context tool result, so the
// turn only needs its request restarted on the unchanged context. It reports
// whether it took over settling the turn.
//
// Queued user messages are deliberately NOT merged into the restarted request,
// unlike the applied/skip/failure continuations in
// resumePendingMainLLMAfterCompaction: every discard is a user abort of the
// checkpoint (cancelling it, or ESC on the requesting turn), and the same
// explicit-interruption convention that keeps queued input from auto-running
// after a cancel holds here — fresh input waits for the next user-driven round
// instead of riding along behind a continuation the user just stopped. This is
// what distinguishes this path from the failure resume, so it must not be
// "fixed" into a merge without revisiting the abort semantics.
//
// The same abort convention covers SubAgent mailbox delivery: this path does not
// call prepareSubAgentMailboxBatchForTurnContinuation, so a pending mailbox
// batch is not staged onto the restarted request and waits for the next request
// boundary (a later continuation, or the idle drain) instead. That is deliberate
// and symmetric with the queued-input rule above, not a gap.
func (a *MainAgent) resumeModelDrivenTurnAfterDiscard(plan continuationPlan) bool {
	if a == nil || a.turn == nil || plan.kind != compactionResumeModelDriven {
		return false
	}
	if plan.turnID == 0 || plan.turnID != a.turn.ID || plan.turnEpoch != a.turn.Epoch {
		return false
	}
	log.Infof("resuming turn deferred by a discarded model-driven checkpoint turn_id=%v", plan.turnID)
	a.appendModelDrivenContinuationNotice()
	a.beginMainLLMAfterPreparation(a.turn.Ctx, a.turn.ID, plan.agentErrSourceID)
	return true
}

func (a *MainAgent) markCompactionDiscard() {
	if a.compactionState.running {
		a.compactionState.discard = true
	}
}

// IsCompactionRunning reports whether a compaction goroutine is currently
// in flight, or a draft is waiting to be applied at the continuation barrier.
// This is the public API for TUI to query compaction state.
func (a *MainAgent) IsCompactionRunning() bool {
	return a.compactionSlotActive.Load()
}

// CancelCompaction requests cancellation on the main event loop. It returns
// true when there was active compaction work to cancel.
func (a *MainAgent) CancelCompaction() bool {
	if !a.compactionSlotActive.Load() {
		return false
	}
	a.queueLoopEvent(Event{Type: EventCompactionCancel})
	return true
}

// cancelCompactionOnLoop performs compaction cancellation on the event-loop
// goroutine. The public CancelCompaction method only queues the request so the
// TUI never races the event-loop-owned compaction state.
func (a *MainAgent) cancelCompactionOnLoop() bool {
	if !a.compactionState.isRunning() && a.compactionState.readyDraft == nil {
		return false
	}
	a.markCompactionDiscard()
	// The user is stopping the compaction they requested: the manual intent
	// dies with it. Read the trigger before the reset below.
	manualTrigger := a.compactionState.trigger == compactionTriggerManual
	// Clear the ready draft (waiting for barrier)
	readyDraft := a.compactionState.readyDraft
	a.compactionState.readyDraft = nil
	if readyDraft != nil {
		cleanupOrphanCompactionFiles(readyDraft.AbsHistoryPath)
		if manualTrigger {
			a.clearManualCompactionIntentAndWithdrawNotice()
		}
		// Build the terminal event before reset: compactionStatusEvent reads
		// the trigger from the still-live compaction state.
		cancelled := a.compactionStatusEvent(CompactionStatusCancelled, "cancelled by the user")
		a.resetCompactionState()
		a.emitToTUI(cancelled)
		a.emitActivity("main", ActivityIdle, "")
		return true
	}
	if manualTrigger {
		a.clearManualCompactionIntentAndWithdrawNotice()
	}
	if a.compactionState.cancel != nil {
		a.compactionState.cancel()
	}
	return true
}

// cancelCompactionForTurnCancellation cancels an in-flight model-driven
// checkpoint whose requesting turn is being cancelled. Turn cancellation is a
// user abort of that turn's work: the checkpoint's whole purpose was to
// continue that turn on the compacted context, so the draft must not apply
// later and rewrite history for abandoned work. The worker's context is
// parented on parentCtx (not the turn context), so without this cancellation
// the worker keeps running after ESC and a late EventCompactionReady could
// still reach apply.
func (a *MainAgent) cancelCompactionForTurnCancellation(turnID uint64) {
	if !a.compactionState.isRunning() && a.compactionState.readyDraft == nil {
		return
	}
	if a.compactionState.continuation.kind != compactionResumeModelDriven {
		return
	}
	// Only the checkpoint armed by the cancelled turn itself. A usage-driven
	// compaction started before this turn must survive it; a model-driven
	// checkpoint armed by an earlier turn is already stale (the barrier guard
	// in handleCompactionReady settles it).
	if a.compactionState.continuation.turnID != turnID {
		return
	}
	a.markCompactionDiscard()
	readyDraft := a.compactionState.readyDraft
	a.compactionState.readyDraft = nil
	if readyDraft != nil {
		// The worker already reached its terminal event for this plan; settle
		// here (no further worker event will arrive) and clean its orphan files.
		// The settle runs before resetCompactionState: its terminal status
		// event is built from the still-live compaction state (trigger and
		// plan id), the same order every other model-driven settle path uses.
		cleanupOrphanCompactionFiles(readyDraft.AbsHistoryPath)
		a.settleModelDrivenCancelled("the requesting turn was cancelled by the user")
		a.resetCompactionState()
		return
	}
	// Running worker: mark discard and cancel its context; the worker's
	// cancellation failure event performs the settlement via
	// handleCompactionFailed's model-driven cancellation branch. Settling here
	// as well would double-record the lifecycle event.
	if a.compactionState.cancel != nil {
		a.compactionState.cancel()
	}
}

func (a *MainAgent) handleCompactionCancel() {
	a.cancelCompactionOnLoop()
}

type compactionFailure struct {
	planID         uint64
	target         compactionTarget
	err            error
	absHistoryPath string // For orphan cleanup on cancel/failure
}

func (a *MainAgent) currentTurnEpoch() uint64 {
	if a.turn == nil {
		return 0
	}
	return a.turn.Epoch
}

func (a *MainAgent) mainLLMToolDefinitions() []message.ToolDefinition {
	if frozen := a.frozenToolDefs.Load(); frozen != nil {
		return mergeMainSessionCapabilityDefinitions(*frozen, a.mainSessionCapabilityToolDefinitions())
	}
	return llmToolDefinitionsFromVisibleTools(a.mainVisibleLLMTools())
}

func (a *MainAgent) mainSessionCapabilityToolDefinitions() []message.ToolDefinition {
	visible := a.mainVisibleLLMTools()
	candidates := make([]tools.Tool, 0, len(visible))
	for _, tool := range visible {
		if isMainSessionCapabilityTool(tool.Name()) {
			candidates = append(candidates, tool)
		}
	}
	visibleNames := visibleToolNamesIfNeeded(visible)
	defs := make([]message.ToolDefinition, len(candidates))
	for i, tool := range candidates {
		defs[i] = message.ToolDefinition{
			Name:        tools.NormalizeName(tool.Name()),
			Description: llmToolDefinitionDescription(tool, visibleNames),
			InputSchema: tool.Parameters(),
		}
	}
	return defs
}

func (a *MainAgent) mainSessionCapabilityVisibleTools() []tools.Tool {
	visible := a.mainVisibleLLMTools()
	candidates := make([]tools.Tool, 0, len(visible))
	for _, tool := range visible {
		if isMainSessionCapabilityTool(tool.Name()) {
			candidates = append(candidates, tool)
		}
	}
	return candidates
}

func mergeMainSessionCapabilityDefinitions(frozen, dynamic []message.ToolDefinition) []message.ToolDefinition {
	merged := make([]message.ToolDefinition, 0, len(frozen)+len(dynamic))
	for _, def := range frozen {
		if !isMainSessionCapabilityTool(def.Name) {
			merged = append(merged, def)
		}
	}
	return append(merged, dynamic...)
}

// freezeToolSurface captures the current visible tool definitions as the
// agent's frozen surface. Called once by ensureSessionBuilt after MCP tools
// (if any) are registered. Runtime MCP tools are excluded only while their
// provider-specific fixed-anchor mount remains usable.
func (a *MainAgent) freezeToolSurface() {
	defs := llmToolDefinitionsFromVisibleTools(a.stableVisibleLLMTools())
	a.freezeToolSurfaceFromDefinitions(defs)
}

func (a *MainAgent) freezeToolSurfaceFromDefinitions(defs []message.ToolDefinition) {
	snapshot := append([]message.ToolDefinition(nil), defs...)
	a.frozenToolDefs.Store(&snapshot)
}

// clearFrozenToolSurface drops the frozen snapshot so the next
// ensureSessionBuilt re-captures it. Called on session-head resets.
func (a *MainAgent) clearFrozenToolSurface() {
	a.frozenToolDefs.Store(nil)
}

func (a *MainAgent) nextCompactionPlan() (uint64, compactionTarget) {
	a.nextCompactionPlanID++
	return a.nextCompactionPlanID, compactionTarget{
		turnID:       a.currentTurnID(),
		turnEpoch:    a.currentTurnEpoch(),
		sessionEpoch: a.sessionEpoch,
	}
}

func compactionDraftMatchesPending(draft *compactionDraft, pending *pendingMainLLMCall) bool {
	if draft == nil || pending == nil {
		return false
	}
	if pending.planID != 0 && draft.PlanID != pending.planID {
		return false
	}
	if pending.sessionEpoch != 0 && draft.Target.sessionEpoch != pending.sessionEpoch {
		return false
	}
	if pending.turnID != 0 && draft.Target.turnID != pending.turnID {
		return false
	}
	if pending.turnEpoch != 0 && draft.Target.turnEpoch != pending.turnEpoch {
		return false
	}
	return true
}

func compactionFailureMatchesPending(payload *compactionFailure, pending *pendingMainLLMCall) bool {
	if payload == nil || pending == nil {
		return false
	}
	if pending.planID != 0 && payload.planID != pending.planID {
		return false
	}
	if pending.sessionEpoch != 0 && payload.target.sessionEpoch != pending.sessionEpoch {
		return false
	}
	if pending.turnID != 0 && payload.target.turnID != pending.turnID {
		return false
	}
	if pending.turnEpoch != 0 && payload.target.turnEpoch != pending.turnEpoch {
		return false
	}
	return true
}

// beginMainLLMAfterPreparation runs the automatic durable-compaction gate
// (async worker) and eventually spawns the main LLM goroutine. Call only from
// the event-loop goroutine after any context mutations for this round
// (e.g. processPendingUserMessagesBeforeLLMInTurn).
func (a *MainAgent) applyMainLLMRequestTuningOverride(tuning llm.RequestTuning) {
	if a == nil || a.llmClient == nil {
		return
	}
	tuning = a.applyLoopToolChoiceRequirement(tuning)
	a.llmClient.MergeNextRequestTuningOverride(tuning)
}

// applyAnthropicCacheHints records the one-shot Anthropic prompt-cache
// placement hints for the next main-model request.
//
// stableLen is the prepared-surface prefix length before the session-context
// reminder and key-file overlay were inserted; metaPrefixCount is the number of
// meta messages prepended before the first user message, so the frozen-prefix
// boundary index is stableLen - 1 + metaPrefixCount. stableLen <= 0 means no
// frozen prefix is available this request.
//
// durableLen is the request's message count excluding transient tail overlays,
// so durableLen - 1 is the newest message that will still be present
// byte-identically in the next request. Pointing the newest breakpoint there
// keeps the cache entry readable next request instead of wasting it on an
// overlay that disappears.
//
// Anthropic resolves both source indices after provider-specific message
// merging. Only main-model requests carrying an Anthropic-compatible provider
// consume the hints.
func (a *MainAgent) applyAnthropicCacheHints(stableLen, metaPrefixCount, durableLen int) {
	if a == nil || a.llmClient == nil {
		return
	}
	if stableLen <= 0 && durableLen <= 0 {
		return
	}
	if !a.llmClient.SupportsAnthropicPromptCache(a.llmClient.NextRequestModelRef()) {
		return
	}
	var tuning llm.AnthropicTuning
	if stableLen > 0 {
		tuning.CacheBoundary = llm.AnthropicCacheBoundary{
			MessageIndex: stableLen - 1 + metaPrefixCount,
			Valid:        true,
		}
	}
	if durableLen > 0 {
		tuning.CacheLatestBoundary = llm.AnthropicCacheBoundary{
			MessageIndex: durableLen - 1,
			Valid:        true,
		}
	}
	a.applyMainLLMRequestTuningOverride(llm.RequestTuning{Anthropic: tuning})
}

// modelDrivenDenyDiagnosticMessage describes the usage-driven automatic
// compaction state when model_driven is enabled but compact_context is denied
// by the permission rules. Automatic compaction is a configurable feature and
// its failure breaker can pause it temporarily, so the diagnostic must report
// the current state instead of promising that it always runs.
func (a *MainAgent) modelDrivenDenyDiagnosticMessage() string {
	if a == nil || a.ctxMgr == nil {
		return "automatic compaction availability depends on the current configuration and failure policy"
	}
	decision := a.ctxMgr.AutoCompactDecision()
	if decision.Threshold <= 0 || decision.UsableCompactionBudget <= 0 {
		return "automatic compaction is disabled by configuration"
	}
	if a.isUsageDrivenAutoCompactSuppressed() {
		return "automatic compaction is temporarily paused after recent failures"
	}
	return "automatic compaction remains available without model cooperation"
}

// noteModelDrivenDenyDiagnosticOnce reports once per agent lifetime when
// model-driven compaction is enabled but the permission rules explicitly deny
// compact_context: the model-driven checkpoint path is unavailable even
// though the user enabled the feature. Runs on the event loop before the
// compaction gate; idempotent and cheap.
func (a *MainAgent) noteModelDrivenDenyDiagnosticOnce() {
	if a == nil || !a.modelDrivenCompactionEnabled.Load() || a.compactContextVisible() {
		return
	}
	a.modelDrivenDenyDiagnosticOnce.Do(func() {
		log.Warnf("model_driven compaction enabled but compact_context is denied by the permission rules; model-driven checkpoints unavailable")
		a.emitToTUI(ToastEvent{
			Message: "context.compaction.model_driven is enabled, but the permission rules deny compact_context, so model-driven checkpoints are unavailable; " + a.modelDrivenDenyDiagnosticMessage() + ".",
			Level:   "warn",
		})
	})
}

func (a *MainAgent) beginMainLLMAfterPreparation(turnCtx context.Context, turnID uint64, agentErrSourceID string) {
	// A transcript rewrite whose publication could not be proven leaves the
	// in-memory history potentially older than main.jsonl. No request may be
	// built from it: the turn is parked (and settled by the next user action)
	// until a restore replays the prepared transaction.
	if err := a.transcriptPublicationUncertain(); err != nil {
		a.mainLLMRequestInFlight.Store(false)
		a.compactionContinuationStalled = true
		log.Errorf("main LLM request blocked by an unresolved compaction transcript turn_id=%v error=%v", turnID, err)
		a.emitToTUI(ErrorEvent{Err: err})
		return
	}
	if a.prepareDeliveryRequest(turnCtx, turnID, agentErrSourceID) {
		return
	}
	if !a.ensureDirectoryInstructionsBeforeRequest(turnCtx, turnID, agentErrSourceID) {
		return
	}
	if a.sessionExecutionPaused() {
		a.mainLLMRequestInFlight.Store(false)
		return
	}

	// A pre-request barrier failure is recoverable once this request is about
	// to be launched on the live context; do not let a later user message
	// mistake the now-progressing turn for the original stall.
	a.compactionContinuationStalled = false
	a.applyPendingModelPoolSwitchesAtRequestBoundary()
	// Apply the new threshold after the switch. Only a reading from the model
	// that will run (for example, a fallback that already answered) can arm it.
	a.applyModelCompactionConfig()
	a.noteModelDrivenDenyDiagnosticOnce()
	// Continuation barrier: apply any ready compaction draft first. When the
	// apply path resumes a saved continuation (handled=true), it owns control
	// flow from here; otherwise this fresh pre-request path should continue on
	// the compacted context. A failed apply must not park the turn: this gate
	// owes the active turn its next request, so it continues on the uncompacted
	// context and leaves the failure to the oversize path or the
	// auto-compaction failure breaker.
	if a.compactionState.readyDraft != nil {
		applySucceeded, handled := a.applyReadyDraft()
		if handled {
			return
		}
		if !applySucceeded {
			// Parking here used to emit idle and return with the turn still
			// active and no request in flight; the active-turn guard then
			// swallowed every later user action and the session could not
			// continue. A stale draft failing provenance validation is the
			// observed trigger: compaction ran in parallel with the turn, tool
			// results kept changing the transcript generation, and the draft no
			// longer covered the messages it wanted to archive.
			log.Warnf("compaction draft did not apply at the pre-request gate; continuing on the uncompacted context turn_id=%v", turnID)
			a.compactionContinuationStalled = true
			// An unresolved publication (the staged apply could not prove which
			// transcript main.jsonl holds) invalidates the in-memory history
			// this gate was about to build a request from. Fail closed: settle
			// the request-in-flight state and leave the turn parked for the
			// next user action instead of dispatching against the stale
			// transcript.
			if err := a.transcriptPublicationUncertain(); err != nil {
				a.mainLLMRequestInFlight.Store(false)
				log.Errorf("main LLM request blocked by an unresolved compaction transcript turn_id=%v error=%v", turnID, err)
				a.emitToTUI(ErrorEvent{Err: err})
				return
			}
		}
	}

	// Manual /compact intent (compaction_manual_intent.go): inject the
	// imperative notice while the armed intent's own worker is still running,
	// or restart the worker a settled model checkpoint displaced. Runs after
	// the apply above (which clears a satisfied intent) and before the
	// usage-driven trigger evaluation below.
	a.handleManualCompactionIntentAtGate()

	if a.ensureSkillDiscoveryBeforeRequest(a.turn, func() { a.beginMainLLMAfterPreparation(turnCtx, turnID, agentErrSourceID) }) != skillDiscoveryReady {
		return
	}

	input := snapshotLLMRequest(a.ctxMgr)
	snapshot := input.Messages
	// Withdraw a stale crossing before the trigger is captured: an armed
	// usage-driven request whose live decision has fallen back below the
	// reminder line is no longer justified — the queue's below-line branch
	// clears the arm, so this gate must take the not-needed path instead of
	// starting a compaction whose staged warning the same branch would
	// immediately clear. The decision reads observed provider usage, so this
	// is not the forbidden local-estimate cancellation of an armed request;
	// and AutoCompactDecision is stable within one gate pass — usage updates
	// only land with a completed response on this same event loop — so the
	// later queue calls cannot re-enter the branch with a different verdict.
	if a.contextPressureBelowReminderLine(a.ctxMgr.AutoCompactDecision(), -1) {
		a.queueContextPressureReminderForNextRequest()
		a.applyMainLLMRequestTuningOverride(llm.RequestTuning{})
		a.spawnMainLLMResponseGoroutine(turnCtx, turnID, input, agentErrSourceID)
		return
	}
	trigger := a.compactionTriggerForMainLLM()
	// The context-pressure reminder is sticky (re-queued on every request above
	// the reminder line until the model calls compact_context or the window
	// resets), with the post-response AutoCompactDecision as its usage baseline
	// rather than the prepared surface being assembled for this request. It is
	// the lowest-pressure notice: when this gate already crossed the threshold,
	// the request carries the higher-pressure notice instead — the grace
	// countdown while the start is deferred, or the externalization warning on
	// the request that starts the compaction — so queuing the reminder here
	// would stack two pressure notices on one request.
	if !trigger.needed() {
		a.queueContextPressureReminderForNextRequest()
		a.applyMainLLMRequestTuningOverride(llm.RequestTuning{})
		a.spawnMainLLMResponseGoroutine(turnCtx, turnID, input, agentErrSourceID)
		return
	}
	// Threshold grace period: while compact_context is visible, the first
	// crossing in a compaction window defers the usage-driven start for
	// minCompactionGracePeriodBatches requests and keeps the "compaction
	// imminent" notice attached to every deferred request, so the model can
	// wrap up the phase and request a
	// model-driven checkpoint (or externalize state) first. The grace is
	// bypassed above the hard ceiling and spent once per window; the oversize
	// safety valve below is unaffected.
	if trigger.isUsageDriven() && !a.IsCompactionRunning() && a.usageDrivenCompactionGraceDefers(snapshot) {
		log.Debugf("beginMainLLMAfterPreparation: usage-driven compaction deferred by the threshold grace period turn_id=%v", turnID)
		a.applyMainLLMRequestTuningOverride(llm.RequestTuning{})
		a.spawnMainLLMResponseGoroutine(turnCtx, turnID, input, agentErrSourceID)
		return
	}

	// Threshold crossed: the usage-driven compaction starts below (or is
	// already running from an earlier gate), so this request is the one that
	// actually runs in parallel with it. Queue the per-generation
	// externalization warning here — the queue runs before the compaction
	// state changes, but the armed request it refers to is exactly the one
	// this gate is about to start.
	a.queueCompactionWarning()
	// The warning is claimed once per armed generation, so a later request
	// behind the same generation — the compaction already running in parallel
	// — carries no higher-pressure notice. The reminder is the sticky floor
	// for every request above the reminder line, and the queue drops it
	// whenever a higher-pressure notice is already staged for this request.
	a.queueContextPressureReminderForNextRequest()

	// Threshold crossed: start background compaction WITHOUT blocking the LLM
	// call.  The compaction runs asynchronously with a lightweight idle
	// continuation; the LLM call is spawned in parallel immediately below.
	// If the LLM response returns a context_length_exceeded error, the
	// existing handleCompactionOversizeSuspend path will suspend the turn
	// until the compaction draft is ready and applied.
	// The draft is sized against the window captured here; a fallback that
	// narrows the budgets mid-round does not re-size it. A request that still
	// misses the narrower window surfaces through the same oversize path, and
	// a line the applied draft leaves crossed re-arms at the next gate.
	//
	// Guard: if a compaction is already running (e.g. started earlier in this
	// turn or inherited from a previous turn), do not start a second one;
	// just spawn the LLM call and let the oversize-suspend mechanism handle
	// any context_length_exceeded error that may arise.
	if a.IsCompactionRunning() {
		log.Debugf("beginMainLLMAfterPreparation: compaction already running, spawning LLM in parallel turn_id=%v", turnID)
		a.applyMainLLMRequestTuningOverride(llm.RequestTuning{})
		a.spawnMainLLMResponseGoroutine(turnCtx, turnID, input, agentErrSourceID)
		return
	}
	a.fireBeforeCompressHook(snapshot, false)
	planID, target := a.nextCompactionPlan()
	target.turnID = turnID
	target.turnEpoch = a.currentTurnEpoch()
	a.startCompactionAsyncWithContinuation(snapshot, planID, target, trigger, continuationPlan{
		// Threshold-based compaction is automatic: once the durable summary
		// applies we want the agent to keep working on the compacted context.
		// resumePendingMainLLMAfterCompaction's compactionResumeAutoContinue
		// branch is responsible for spawning the next LLM call when the turn
		// has already finished.
		kind:             compactionResumeAutoContinue,
		turnID:           turnID,
		turnEpoch:        target.turnEpoch,
		agentErrSourceID: agentErrSourceID,
	}, false, "")

	// Spawn LLM call in parallel with background compaction.
	// If the call hits oversize, handleCompactionOversizeSuspend will pause
	// the turn until the compaction draft is applied.
	a.applyMainLLMRequestTuningOverride(llm.RequestTuning{})
	a.spawnMainLLMResponseGoroutine(turnCtx, turnID, input, agentErrSourceID)
}

func (a *MainAgent) spawnMainLLMResponseGoroutine(turnCtx context.Context, turnID uint64, input llmRequestInput, agentErrSourceID string) {
	if a.sessionExecutionPaused() {
		return
	}
	a.stageSubAgentMailboxesForRequest()
	turnCtx = llm.WithRequestStarted(turnCtx, func() {
		count := a.requestStarts.Add(1)
		a.sendEvent(Event{Type: eventSessionInputDispatched, Payload: count})
	})
	questionObservation := &questionRequestObservation{projection: a.snapshotQuestionRequest()}
	turnCtx = context.WithValue(turnCtx, questionRequestContextKey{}, questionObservation)
	if a.turn != nil && a.turn.ID == turnID {
		a.turn.questionRequestScope = questionObservation.projection.scope
	}
	a.questions.resumeNeeded = false
	a.mainLLMRequestInFlight.Store(true)
	a.mainRequestSeq++
	requestSeq := a.mainRequestSeq
	turnEpoch := a.currentTurnEpoch()
	sessionEpoch := a.sessionEpoch
	input.sessionEpoch = sessionEpoch
	input.hasSessionEpoch = true
	input.stageBoundary = a.snapshotStageBoundaryRequest()
	a.outputWg.Go(func() {
		// Report the segment end last: callLLM below emits this request's final
		// text flush before returning, and the TUI settles the streaming card on
		// this event rather than on a scheduling idle signal that can overtake
		// that flush (see StreamSegmentEndedEvent).
		defer a.emitToTUI(StreamSegmentEndedEvent{TurnID: turnID, RequestSeq: requestSeq})
		resp, err := a.callLLMForRequest(turnCtx, input, requestSeq)
		if executiongate.IsPaused(err) {
			if resp == nil {
				a.sendEvent(Event{Type: eventSessionLLMPaused, TurnID: turnID})
				return
			}
			err = nil // settle the already-received response through the normal owner path
		}
		if err != nil {
			if turnCtx.Err() != nil {
				return
			}
			// Context-length exhaustion either joins an active compaction or
			// asks the event loop to start one before retrying this call.
			if IsContextLengthExceededPendingCompaction(err) {
				pendingErr, _ := errors.AsType[*contextLengthExceededPendingCompactionError](err)
				a.sendEvent(Event{
					Type:   EventCompactionOversizeSuspend,
					TurnID: turnID,
					Payload: &pendingMainLLMCall{
						continuation:      compactionResumeMainLLM,
						turnID:            turnID,
						turnEpoch:         turnEpoch,
						sessionEpoch:      sessionEpoch,
						agentErrSourceID:  agentErrSourceID,
						oversizeSuspended: true,
						selectedModelRef:  pendingErr.selectedModelRef,
						runningModelRef:   pendingErr.runningModelRef,
					},
				})
				return
			}
			ev := Event{
				Type:    EventAgentError,
				TurnID:  turnID,
				Payload: err,
			}
			if agentErrSourceID != "" {
				ev.SourceID = agentErrSourceID
			}
			a.sendEvent(ev)
			return
		}
		// Strip zero-width format characters from the model-generated text of the
		// response before any downstream consumer (tool execution, history,
		// replay) observes it, so the payload cloned below stays the single
		// consistent form everywhere downstream.

		a.llmMu.RLock()
		// callLLM already updated runningModelRef to the model that actually
		// produced this response (selected or a fallback it switched to);
		// modelName still reflects the selected model and would misattribute
		// orphan/zero-width diagnostics when a fallback produced the response.
		modelRef := a.runningModelRef
		if modelRef == "" {
			modelRef = a.modelName
		}
		a.llmMu.RUnlock()
		if counts := sanitizeResponseZeroWidth(resp); len(counts) > 0 {
			log.Warnf("sanitized zero-width format characters from LLM response model=%v turn=%v fields=%v", modelRef, turnID, formatInvisibleCounts(counts))
		}
		if orphans := countOrphanVariationSelectors(resp); len(orphans) > 0 {
			log.Warnf("orphan variation selectors in LLM response (kept verbatim, report-only): model=%v turn=%v fields=%v", modelRef, turnID, formatInvisibleCounts(orphans))
		}
		// Commit even empty content: a successful terminal response can retract
		// text that streamed earlier. Tool-only rounds simply have no card.
		resp.Content = message.NormalizeInvisibleText(resp.Content)
		if turnCtx.Err() == nil {
			a.emitToTUI(StreamTextCommitEvent{Text: resp.Content, TurnID: turnID, RequestSeq: requestSeq})
		}
		payload := &LLMResponsePayload{
			streamRequestSeq:            requestSeq,
			NativeTools:                 resp.NativeTools,
			QuestionResults:             questionObservation.results,
			Content:                     resp.Content,
			ThinkingBlocks:              resp.ThinkingBlocks,
			ResponsesOutput:             resp.ResponsesOutput,
			ResponsesProviderResponseID: resp.ProviderResponseID,
			GeminiParts:                 resp.GeminiParts,
			ToolCalls:                   resp.ToolCalls,
			StopReason:                  resp.StopReason,
			ThinkingToolcallMarkerHit:   resp.ThinkingToolcallMarkerHit,
			ReasoningContent:            resp.ReasoningContent,
			Usage:                       resp.Usage,
			RequestBatch:                resp.RequestBatch,
		}
		now := time.Now()
		a.recordToolTraceLLMResponseEventSent(payload, now)
		a.sendEvent(Event{
			Type:    EventLLMResponse,
			TurnID:  turnID,
			Payload: payload,
		})
	})
}

func (a *MainAgent) handleCompactionReady(evt Event) {
	draft, ok := evt.Payload.(*compactionDraft)
	if !ok || draft == nil {
		log.Errorf("handleCompactionReady: invalid payload type=%v", fmt.Sprintf("%T", evt.Payload))
		a.emitToTUI(a.compactionStatusEvent(CompactionStatusFailed, "invalid compaction draft payload"))
		a.resetCompactionState()
		return
	}
	// Draft production reached its terminal event for this plan; settle the
	// walltime segment idempotently (a watchdog failure racing this Ready is a
	// no-op).
	if a.walltime != nil {
		a.walltime.finishCompaction(draft.PlanID)
	}
	if draft.Target.sessionEpoch != 0 && draft.Target.sessionEpoch != a.sessionEpoch {
		log.Debugf("ignoring compaction ready event from another session draft_plan_id=%v draft_session_epoch=%v current_session_epoch=%v", draft.PlanID, draft.Target.sessionEpoch, a.sessionEpoch)
		cleanupOrphanCompactionFiles(draft.AbsHistoryPath)
		return
	}

	pending := a.currentCompactionPendingCall()
	// Match against the running plan itself before consulting the continuation
	// snapshot, mirroring handleCompactionFailed: oversize-suspend rewrites the
	// continuation's turn fields while the compaction goroutine keeps its
	// original target. Treating that drift as stale would discard a
	// successfully produced draft, leave IsCompactionRunning() true forever
	// (silently disabling every future automatic compaction), and never resume
	// the suspended LLM call.
	matchesRunningPlan := a.compactionState.isRunning() && draft.PlanID != 0 && draft.PlanID == a.compactionState.planID
	if !matchesRunningPlan && !compactionDraftMatchesPending(draft, pending) {
		log.Debugf("ignoring stale compaction ready event draft_plan_id=%v pending_plan_id=%v draft_session_epoch=%v draft_turn=%v draft_turn_epoch=%v", draft.PlanID, func() uint64 {
			if pending == nil {
				return 0
			}
			return pending.planID
		}(), draft.Target.sessionEpoch, draft.Target.turnID, draft.Target.turnEpoch)
		cleanupOrphanCompactionFiles(draft.AbsHistoryPath)
		return
	}

	discard := a.compactionState.discard
	// Clear cancel function before applying
	if a.compactionState.cancel != nil {
		a.compactionState.cancel()
	}
	a.compactionState.discard = false

	// Determine whether to apply now or defer to the continuation barrier.
	// Apply immediately when there is no active turn or the continuation has
	// suspended foreground work; otherwise defer until live LLM/tool work
	// reaches a barrier.
	asyncPath := draft.HeadSplit > 0 && a.compactionState.headSplit > 0
	turnActive := a.turn != nil
	modelDriven := a.compactionState.continuation.kind == compactionResumeModelDriven
	// A model-driven checkpoint belongs to the turn that requested it: the
	// barrier deferred that turn's next request. If the turn is gone or was
	// replaced, applying would rewrite history for work the user already
	// abandoned, and the resume guard would silently drop the continuation.
	// Settle as cancelled instead of applying a stale draft.
	if modelDriven && (a.turn == nil ||
		a.compactionState.continuation.turnID != a.turn.ID ||
		a.compactionState.continuation.turnEpoch != a.turn.Epoch) {
		log.Infof("discarding model-driven compaction draft: requesting turn is no longer active plan_id=%v continuation_turn=%v continuation_epoch=%v",
			draft.PlanID, a.compactionState.continuation.turnID, a.compactionState.continuation.turnEpoch)
		a.settleModelDrivenCancelled("the requesting turn is no longer active")
		pending, _ = a.finishCompactionState()
		a.emitActivity("main", ActivityIdle, "")
		if pending == nil {
			a.restartManualCompactionIfArmedIdle()
			a.drainPendingUserMessages()
			return
		}
		if a.resumePendingMainLLMAfterCompaction(pending, false) {
			return
		}
		// The turn is gone and no continuation consumed the settle: the armed
		// manual intent restarts its worker here as an idle compaction.
		a.restartManualCompactionIfArmedIdle()
		return
	}
	canApplyNow := !turnActive ||
		a.compactionState.oversizeSuspended ||
		a.compactionState.continuation.kind == compactionResumeLengthRecovery ||
		modelDriven

	// A discard request must never be parked: the flag was cleared above, so a
	// parked draft would lose the cancellation and still rewrite history at the
	// next barrier. Fall through to the immediate path, whose `if !discard`
	// branch settles the draft as cancelled and cleans its archive files.
	if asyncPath && !canApplyNow && !discard {
		// Case C: Turn is active and no pending call means we're mid-LLM/tool.
		// Defer application to the next continuation barrier.
		a.compactionState.readyDraft = draft

		// Store pending call info for resume after application.
		// Do NOT overwrite an existing oversize-suspend / main_llm continuation
		// here: handleCompactionOversizeSuspend (and other paths that arm a
		// stronger resume kind) may have already set it and the pending
		// snapshot for this deferred branch is weaker. Preserving the stronger
		// kind ensures the suspended LLM call gets resumed after apply.
		if pending != nil {
			preserve := a.compactionState.oversizeSuspended ||
				a.compactionState.continuation.kind == compactionResumeMainLLM ||
				a.compactionState.continuation.kind == compactionResumeLengthRecovery
			if !preserve {
				a.compactionState.continuation = continuationPlan{
					kind:             pending.continuation,
					turnID:           pending.turnID,
					turnEpoch:        pending.turnEpoch,
					agentErrSourceID: pending.agentErrSourceID,
				}
			}
		}

		// The pill freezes its elapsed here: the summarize work is done and the
		// remaining wait belongs to the foreground request's continuation
		// barrier, not to compaction.
		a.emitToTUI(a.compactionStatusEvent(CompactionStatusReady, ""))
		// Emit activity to show compaction is ready but waiting for barrier.
		// Guarded: a live foreground request keeps the slot, the pill already
		// carries the compaction state.
		a.emitCompactionSlotActivity()
		log.Infof("compaction ready, waiting for continuation barrier plan_id=%v turn_active=%v pending_llm_call=%v has_pending_user=%v", draft.PlanID, turnActive, pending != nil, len(a.pendingUserMessages) > 0)
		return
	}

	// Apply immediately
	applySucceeded := false
	if !discard {
		if draft.Skip && modelDriven {
			// Model-driven skips settle independently: unlike the generic skip
			// branch they must NOT clear LastTokenUsage, autoCompactRequested,
			// or the usage-driven failure state — the safety net stays armed.
			// applySucceeded stays false so the resume path queues the notice
			// and re-enters beginMainLLMAfterPreparation, letting the
			// usage-driven gate run normally on the old context.
			a.settleModelDrivenSkip(draft)
		} else if err := a.applyCompactionDraft(draft); err != nil {
			// A question commit still in flight blocks history rewrites
			// transiently: park the draft for the next barrier instead of
			// failing a paid-for draft. The compaction state keeps its
			// continuation, so applyReadyDraft applies and resumes the same
			// resume plan once the commit settles. The permanent
			// questions.failed case falls through to the failure branch.
			if errors.Is(err, errQuestionHistoryRewriteUnsettled) && a.questions.active != nil {
				a.compactionState.readyDraft = draft
				log.Infof("compaction apply deferred: question commit unsettled plan_id=%v", draft.PlanID)
				a.emitToTUI(a.compactionStatusEvent(CompactionStatusReady, ""))
				a.emitCompactionSlotActivity()
				return
			}
			class := classifyCompactionFailure(err)
			a.recordCompactionFailureAnalyticsEvent(err, class, "apply")
			// The question barrier is not a compaction defect and must not
			// feed the usage-driven breaker: suppression would not make the
			// question state settle, and the root cause is already recorded
			// by the persistence-failure path that set it.
			if !errors.Is(err, errQuestionHistoryRewriteUnsettled) {
				a.noteCompactionFailure(err)
			}
			log.Warnf("apply compaction draft failed error=%v", err)
			if errors.Is(err, errCompactionTranscriptUncertain) {
				// The transcript may already hold the new checkpoint. The archive,
				// the prepared manifest, the backup and the staging file are the
				// evidence a restart replays, so none of them may be deleted, and
				// the model-driven proposal stays preparing so the recovery can
				// settle it as applied.
				a.emitToTUI(ToastEvent{
					Message: "Context compaction could not confirm the transcript rewrite; restart Chord to recover the session",
					Level:   "error",
				})
				a.emitToTUI(a.compactionStatusEvent(CompactionStatusFailed, shortCompactionFailureReason(err)))
				pending, _ := a.finishCompactionState()
				// The suspended request goroutine already returned on the
				// pending-compaction error (the oversize-suspend ordering)
				// without clearing this flag; leaving it set would make
				// settleStalledTurn refuse the turn the stall marker just
				// parked.
				a.mainLLMRequestInFlight.Store(false)
				a.emitActivity("main", ActivityIdle, "")
				// Any active turn must stay settleable by the next user action.
				// A saved continuation would otherwise keep the stall marker
				// false while the transcript gate rejects every input, leaving
				// the turn parked with no way to end it.
				a.compactionContinuationStalled = a.turn != nil || pending == nil
				return
			}
			// Apply left main.jsonl untouched, so the exported archive is an
			// orphan. Without this it survives until the next restore sweep.
			cleanupOrphanCompactionFiles(draft.AbsHistoryPath)
			if modelDriven {
				// Same-turn continuation with the real reason: the model must
				// not misread an apply failure as a low-gain skip.
				a.settleModelDrivenFailure(err)
			} else {
				a.emitToTUI(ToastEvent{
					Message: fmt.Sprintf("Context compaction failed: %v", err),
					Level:   "warn",
				})
				a.emitToTUI(a.compactionStatusEvent(CompactionStatusFailed, shortCompactionFailureReason(err)))
			}
		} else {
			applySucceeded = true
			if draft.Skip {
				a.emitToTUI(a.compactionStatusEvent(CompactionStatusSkipped, ""))
			}
		}
	} else {
		// The discard flag is only ever set by the two cancellation paths, both
		// of which are the user abandoning this work (ESC, or cancelling the
		// turn that armed the checkpoint).
		log.Infof("discarding ready compaction draft cancelled by the user turn_id=%v instance=%v plan_id=%v", evt.TurnID, a.instanceID, draft.PlanID)
		// The draft never reaches main.jsonl, so its archive is an orphan: the
		// live history still holds every message it exported.
		cleanupOrphanCompactionFiles(draft.AbsHistoryPath)
		if modelDriven {
			a.settleModelDrivenCancelled("the checkpoint draft was cancelled by the user")
		} else {
			a.emitToTUI(a.compactionStatusEvent(CompactionStatusCancelled, ""))
		}
	}

	settledPlan := a.compactionState.continuation
	pending, _ = a.finishCompactionState()
	a.emitActivity("main", ActivityIdle, "")
	if pending == nil {
		if a.resumeModelDrivenTurnAfterDiscard(settledPlan) {
			return
		}
		a.restartManualCompactionIfArmedIdle()
		a.drainPendingUserMessages()
		return
	}
	if a.resumePendingMainLLMAfterCompaction(pending, applySucceeded) {
		return
	}
	// No continuation consumed the settle (e.g. a dead turn): the armed manual
	// intent restarts its worker here as an idle compaction.
	a.restartManualCompactionIfArmedIdle()
}

// applyReadyDraft applies the compaction draft that was waiting for the continuation barrier.
// This is called from barrier events (beginMainLLMAfterPreparation, IdleEvent).
func (a *MainAgent) applyReadyDraft() (applySucceeded bool, handledIdleBarrier bool) {
	if a.compactionState.readyDraft == nil || a.questions.active != nil || a.delivery.inflight != nil || len(a.delivery.pending) > 0 {
		return false, false
	}

	draft := a.compactionState.readyDraft
	a.compactionState.readyDraft = nil // Clear before applying

	// Session switch check
	if draft.Target.sessionEpoch != a.sessionEpoch {
		log.Debug("compaction draft discarded due to session switch")
		cleanupOrphanCompactionFiles(draft.AbsHistoryPath)
		// Build the terminal event before reset: compactionStatusEvent reads
		// the trigger from the still-live compaction state.
		cancelled := a.compactionStatusEvent(CompactionStatusCancelled, "session switched")
		a.resetCompactionState()
		a.emitToTUI(cancelled)
		return false, false
	}

	log.Infof("applying compaction draft at continuation barrier plan_id=%v has_pending_llm=%v", draft.PlanID, a.compactionState.continuation.kind != "")

	uncertainPublication := false
	if err := a.applyCompactionDraft(draft); err != nil {
		class := classifyCompactionFailure(err)
		a.recordCompactionFailureAnalyticsEvent(err, class, "apply_barrier")
		// See handleCompactionReady: the question barrier is not a compaction
		// defect and must not feed the usage-driven breaker.
		if !errors.Is(err, errQuestionHistoryRewriteUnsettled) {
			a.noteCompactionFailure(err)
		}
		log.Warnf("apply compaction draft at barrier failed error=%v", err)
		uncertainPublication = errors.Is(err, errCompactionTranscriptUncertain)
		if !uncertainPublication {
			// See handleCompactionReady: a failed apply leaves the archive orphaned.
			// An unresolved publication keeps it: the transaction may be committed.
			cleanupOrphanCompactionFiles(draft.AbsHistoryPath)
		}
		a.emitToTUI(ToastEvent{
			Message: fmt.Sprintf("Context compaction failed: %v", err),
			Level:   "warn",
		})
		a.emitToTUI(a.compactionStatusEvent(CompactionStatusFailed, shortCompactionFailureReason(err)))
	} else {
		applySucceeded = true
		if draft.Skip {
			a.emitToTUI(a.compactionStatusEvent(CompactionStatusSkipped, ""))
		}
	}

	// Capture pending call before clearing state.
	pendingCall := a.currentCompactionPendingCall()

	// Clear all compaction state, including running flag.
	// This is critical: without this, compactionState.running stays true
	// and blocks all future compaction scheduling.
	a.resetCompactionState()

	if uncertainPublication {
		// The transcript may already hold the new checkpoint while the
		// in-memory history still holds the old one. Fail closed: no pending
		// request may be resumed on the stale transcript, and the request-in-
		// flight state is settled so the next user action can settle the parked
		// turn. A restore or a successful session switch clears the gate.
		a.mainLLMRequestInFlight.Store(false)
		a.compactionContinuationStalled = true
		log.Errorf("compaction draft apply left the transcript publication unresolved; not resuming the pending request plan_id=%v", draft.PlanID)
		return false, false
	}

	// Resume pending call, if any.
	if pendingCall != nil {
		handledIdleBarrier = a.resumePendingMainLLMAfterCompaction(pendingCall, applySucceeded)
	}

	log.Infof("compaction draft applied at barrier plan_id=%v apply_succeeded=%v handled_idle_barrier=%v", draft.PlanID, applySucceeded, handledIdleBarrier)

	return applySucceeded, handledIdleBarrier
}

// handleCompactionOversizeSuspend routes an oversized LLM call behind active or
// newly started compaction. The call resumes after the compacted context applies.
func (a *MainAgent) handleCompactionOversizeSuspend(evt Event) {
	pending, ok := evt.Payload.(*pendingMainLLMCall)
	if !ok || pending == nil {
		log.Errorf("handleCompactionOversizeSuspend: invalid payload type=%v", fmt.Sprintf("%T", evt.Payload))
		return
	}
	if a.turn == nil || pending.turnID == 0 || a.turn.ID != pending.turnID {
		log.Debugf("discarding stale oversize compaction request turn_id=%v current_turn_id=%v", pending.turnID, a.currentTurnID())
		return
	}
	// The failed request round suspended for compaction breaks the job_list run;
	// forced-shape length-recovery rounds neither count nor break it.
	a.turn.Efficiency.NoteJobListRound(nil, false, a.turn.InLengthRecovery)
	if !a.IsCompactionRunning() {
		if a.turn.OversizeRecoveryCount >= maxOversizeRecoveryAttempts {
			a.recordOversizeRecoveryAnalyticsEvent(
				"abort_retry_limit",
				"main_llm_error",
				pending.selectedModelRef,
				pending.runningModelRef,
				map[string]string{"trigger": "oversize_driven", "attempts": fmt.Sprintf("%d", a.turn.OversizeRecoveryCount), "action": "abort"},
			)
			a.mainLLMRequestInFlight.Store(false)
			a.emitToTUI(ErrorEvent{Err: fmt.Errorf("LLM stream failed: automatic context compaction already retried %d times and context length recovery is still required; try /compact or reduce the active context", a.turn.OversizeRecoveryCount)})
			if a.turn != nil {
				a.settleDeliveryWork(a.turn.DeliveryWorkID, recovery.DeliveryWorkFailed)
			}
			a.setIdleAndDrainPending()
			return
		}
		if !a.ensureOversizeDrivenCompaction() {
			a.mainLLMRequestInFlight.Store(false)
			a.emitToTUI(ErrorEvent{Err: fmt.Errorf("automatic context compaction could not start; please try /compact or reduce the active context")})
			if a.turn != nil {
				a.settleDeliveryWork(a.turn.DeliveryWorkID, recovery.DeliveryWorkFailed)
			}
			a.setIdleAndDrainPending()
			return
		}
		a.recordOversizeRecoveryAnalyticsEvent(
			"trigger_compaction",
			"main_llm_error",
			pending.selectedModelRef,
			pending.runningModelRef,
			map[string]string{"trigger": "oversize_driven"},
		)
		a.emitToTUI(InfoEvent{Message: "Context length recovery required; compacting context before retry"})
	}
	log.Infof("LLM call suspended due to oversize while compaction running turn_id=%v continuation=%v", evt.TurnID, pending.continuation)
	// Store as the compaction continuation so it will be resumed after apply
	a.compactionState.continuation = continuationPlan{
		kind:             pending.continuation,
		turnID:           pending.turnID,
		turnEpoch:        pending.turnEpoch,
		agentErrSourceID: pending.agentErrSourceID,
	}
	a.compactionState.oversizeSuspended = true
	// The provider response has reached the event loop and is now suspended;
	// only now may the background compaction reclaim the shared activity slot.
	a.handoffMainActivityToCompaction()
	a.applyDraftParkedAtBarrier()
}

// applyDraftParkedAtBarrier applies a draft that handleCompactionReady parked
// because the turn was still active when it became ready. Arming a suspension
// is exactly the condition that barrier was waiting for: the turn's request has
// come off the wire and is now held by the compaction continuation, so the
// draft can be applied and the request resumed on the compacted context.
//
// Without this the parked draft has no remaining consumer. The LLM goroutine
// already returned with the pending-compaction error and emits no further
// event, and the compaction slot stays claimed, so neither the pre-request gate
// nor setIdleAndDrainPending is reached again and the turn never settles.
func (a *MainAgent) applyDraftParkedAtBarrier() {
	if a.compactionState.readyDraft == nil {
		return
	}
	log.Infof("applying compaction draft parked at barrier after suspension plan_id=%v", a.compactionState.readyDraft.PlanID)
	a.applyReadyDraft()
}

func (a *MainAgent) resumePendingMainLLMAfterCompaction(pending *pendingMainLLMCall, recheckGate bool) (handledIdleBarrier bool) {
	if pending == nil {
		return false
	}
	if pending.sessionEpoch != a.sessionEpoch {
		return false
	}
	if pending.continuation == compactionResumeIdle {
		if a.turn != nil {
			return false
		}
		if recheckGate {
			a.maybeRunAutoCompaction()
			if a.IsCompactionRunning() {
				return true
			}
		}
		a.emitInteractiveToTUI(a.parentCtx, IdleEvent{})
		a.drainPendingUserMessages()
		return true
	}
	if pending.continuation == compactionResumeModelDriven {
		if a.turn == nil || a.turn.ID != pending.turnID || a.turn.Epoch != pending.turnEpoch {
			return false
		}
		if pending.sessionEpoch != a.sessionEpoch {
			return false
		}
		// A real user message that arrived while the checkpoint was pending is
		// the current request, not a follow-up to the archived objective: merge
		// it into this same first continuation request so the model sees it as
		// a fresh request on the compacted context (context summary first, then
		// the queued user message) and acts on it immediately. Leaving it
		// queued would keep the message invisible to the user and make the
		// model finish the checkpoint's older objective before addressing it —
		// the message would then be appended behind the continuation's own
		// reply instead of leading the request, exactly like the other
		// compaction continuations that merge queued input before resuming.
		//
		// mergedUserInput must mean "a genuine user message actually joined
		// this request", which a shrinking queue does not prove:
		// consumePendingUserMessagesForRequest also drains system-generated
		// entries (e.g. background-task completions) that append as context
		// without being fresh user input, and a queued local-only slash
		// command is executed and dropped by the drain rather than appended.
		// So only an entry the drain itself really appends counts: a FromUser
		// message that is neither an idle-only slash command (re-queued for
		// the idle drain) nor a local-only slash command. The two filters
		// below mirror the drain's own, so the flag cannot drift from what
		// actually lands in the request.
		mergedUserInput := false
		if len(a.pendingUserMessages) > 0 {
			for _, p := range a.pendingUserMessages {
				if !p.FromUser {
					continue
				}
				c := strings.TrimSpace(pendingUserMessageText(p))
				if IsIdleOnlySlashCommand(c) {
					continue // idle-only slash: deferred, never appended here.
				}
				if IsTUILocalOnlySlashCommand(c) {
					continue // local-only slash: executed by the drain and dropped.
				}
				mergedUserInput = true
				break
			}
			a.processPendingUserMessagesBeforeLLMInTurn()
		}
		if a.turn == nil || a.turn.ID != pending.turnID || a.turn.Epoch != pending.turnEpoch {
			return false
		}
		a.prepareSubAgentMailboxBatchForTurnContinuation()
		if a.turn == nil || a.turn.ID != pending.turnID || a.turn.Epoch != pending.turnEpoch {
			return false
		}
		if pending.sessionEpoch != a.sessionEpoch {
			return false
		}
		if recheckGate {
			// Apply succeeded: continue the same turn on the compacted context
			// through the normal pre-request gate (usage-driven gate runs on the
			// compacted context). No new logical turn is created.
			if !mergedUserInput {
				// Without a fresh user message the continuation needs the
				// explicit instruction: the compacted transcript ends in the
				// summary message itself, which the model must not mistake for
				// a fresh request to execute. When queued input was merged it
				// already leads the request, so no instruction is appended.
				// The instruction is transient, so the same intent is also
				// persisted: a crash before this continuation's response lands
				// must still resume on an instruction, not a bare checkpoint.
				a.pendingModelDrivenNotice = appendContextPressureVerificationGuidance("A model-driven context checkpoint was applied; continue the current task on the compacted context, processing any new input or task results first. If only the final response remains, deliver it without another checkpoint.")
				a.armModelDrivenAutoContinueResume()
			}
			a.beginMainLLMAfterPreparation(a.turn.Ctx, pending.turnID, pending.agentErrSourceID)
			return true
		}
		// Model-driven skip/failure: the requested checkpoint did not apply,
		// but this is still an automatic continuation of the same turn on the
		// old context, so queued input merges into it exactly as it does on
		// the applied path — a message typed while the checkpoint was pending
		// leads this request instead of trailing the continuation's reply.
		// Cancelled/discarded checkpoints never reach this branch: those
		// user-abort settles drop the pending call and restart the turn
		// through resumeModelDrivenTurnAfterDiscard, which preserves queued
		// input for the next explicit round instead of auto-running it. The
		// notice below only explains why the requested checkpoint did not
		// apply; the usage-driven safety net stays armed (the settle paths
		// never touch it).
		a.appendModelDrivenContinuationNotice()
		a.beginMainLLMAfterPreparation(a.turn.Ctx, a.turn.ID, pending.agentErrSourceID)
		return true
	}
	if pending.continuation == compactionResumeAutoContinue {
		// An oversize resume that found nothing to replay surfaces idle and
		// only drains genuinely queued fresh input — it must not re-fire the
		// last user message in a new turn.
		if a.pendingCompactionResume != nil && a.pendingCompactionResume.AwaitUserInput {
			if a.pendingCompactionResume != nil {
				a.clearPendingCompactionResume()
			}
			a.emitActivity("main", ActivityIdle, "")
			if a.turn == nil {
				a.emitInteractiveToTUI(a.parentCtx, IdleEvent{})
				a.drainPendingUserMessages()
				return true
			}
			return false
		}
		// Automatic compaction just applied (or failed). Unlike the idle
		// continuation we want the agent to keep going, because auto
		// compaction was triggered by the agent itself with no fresh user
		// input queued to wake the loop on its own.
		if !recheckGate {
			// Compaction failed/cancelled: surface idle state and let the
			// user take over. Do not restart the loop on a failed snapshot.
			a.emitActivity("main", ActivityIdle, "")
			if a.turn == nil {
				a.emitInteractiveToTUI(a.parentCtx, IdleEvent{})
				a.drainPendingUserMessages()
				return true
			}
			return false
		}
		if a.turn != nil {
			// A parallel LLM/tool turn is still running; its own finalize
			// path (setIdleAndDrainPending) will invoke applyReadyDraft
			// and re-enter this function once turn becomes nil. Just
			// refresh the activity so the spinner reflects reality.
			a.emitActivity("main", ActivityIdle, "")
			return false
		}
		// Guard against competing automatic compaction re-arming.
		a.maybeRunAutoCompaction()
		if a.IsCompactionRunning() {
			return true
		}
		// Spawn a fresh turn on the compacted context so the model keeps
		// making progress. Mirrors handleContinueFromContext.
		a.armOversizeAutoContinueResume()
		if a.pendingCompactionResume != nil && a.pendingCompactionResume.AwaitUserInput {
			a.clearPendingCompactionResume()
			a.emitActivity("main", ActivityIdle, "")
			a.emitInteractiveToTUI(a.parentCtx, IdleEvent{})
			a.drainPendingUserMessages()
			return true
		}
		if a.pendingCompactionResume != nil {
			a.pendingCompactionResume.Mode = a.chooseCompactionResumeMode(a.pendingCompactionResume.UserIntent)
		}
		a.applyPendingCompactionResumeOverlaysForContinue()
		if a.loopState.Enabled {
			a.loopState.State = LoopStateExecuting
			a.emitLoopStateChanged()
		}
		a.newTurn(pending.deliveryWorkID)
		a.mergePendingInputsForTurnContinuation()
		if a.turn == nil {
			return true
		}
		turnID := a.turn.ID
		turnCtx := a.turn.Ctx
		a.beginMainLLMAfterPreparation(turnCtx, turnID, "")
		return true
	}
	if pending.continuation == compactionResumeLengthRecovery {
		if a.turn == nil || a.turn.ID != pending.turnID || a.turn.Epoch != pending.turnEpoch {
			return false
		}
		if pending.sessionEpoch != a.sessionEpoch {
			return false
		}
		if !recheckGate {
			// Compaction failed: abort with guidance instead of retrying recovery.
			log.Warnf("length recovery auto compaction failed; aborting turn turn_id=%v", pending.turnID)
			a.emitToTUI(ErrorEvent{
				Err: fmt.Errorf(
					"automatic context compaction failed during output-limit recovery; " +
						"the context may be too large for automatic recovery; " +
						"please start a new conversation or try /compact before continuing",
				),
			})
			a.emitToTUI(ToastEvent{
				Message: "Try /compact to compress context, or start a new session.",
				Level:   "warn",
			})
			a.discardSpeculativeStreamToolsAndClearToolTrace(a.turn, "length_recovery")
			if a.turn != nil {
				a.settleDeliveryWork(a.turn.DeliveryWorkID, recovery.DeliveryWorkFailed)
			}
			a.setIdleAndDrainPending()
			return true
		}
		// Keep length-recovery continuation aligned with regular main continuation:
		// merge deferred user input first so recovery request sees the same prompt surface.
		a.processPendingUserMessagesBeforeLLMInTurn()
		if a.turn == nil || a.turn.ID != pending.turnID || a.turn.Epoch != pending.turnEpoch {
			return false
		}
		if pending.sessionEpoch != a.sessionEpoch {
			return false
		}
		// Compaction succeeded: resume recovery request with single-tool constraint.
		// Only the malformed-tool-args shape schedules compaction, so the
		// tool-argument prompt is always the right one here.
		a.beginLengthRecoveryRetry(lengthRecoveryPrompt(a.turn.LastTruncatedToolName), pending.turnID, a.turn.Ctx)
		return true
	}
	if a.turn == nil || a.turn.ID != pending.turnID || a.turn.Epoch != pending.turnEpoch {
		return false
	}
	// Deferred events may have queued additional user input for the same turn.
	// Merge that input before deciding how to resume the main-agent continuation.
	a.mergePendingInputsForTurnContinuation()
	if a.turn == nil || a.turn.ID != pending.turnID || a.turn.Epoch != pending.turnEpoch {
		return false
	}
	if pending.sessionEpoch != a.sessionEpoch {
		return false
	}
	if pending.continuation == compactionResumeIdle {
		if a.turn != nil {
			return false
		}
		a.emitInteractiveToTUI(a.parentCtx, IdleEvent{})
		a.drainPendingUserMessages()
		return true
	}
	if recheckGate {
		// Queued user input or reports can still change the prompt surface after a
		// successful compaction commit. Re-enter the same pre-request compaction gate so
		// any newly armed automatic request is still honored on resume.
		if pending.oversizeSuspended && a.pendingCompactionResume != nil {
			a.applyPendingCompactionResumeOverlays(a.pendingCompactionResume)
			a.clearPendingCompactionResume()
			a.saveRecoverySnapshot()
		}
		a.beginMainLLMAfterPreparation(a.turn.Ctx, pending.turnID, pending.agentErrSourceID)
		return true
	}
	// If compaction itself failed for an oversize-suspended main request, retrying
	// the same prompt would just repeat the same context_length_exceeded loop.
	// Surface actionable guidance instead of immediately reissuing the request.
	if pending.oversizeSuspended {
		log.Warnf("oversize-driven compaction failed; aborting suspended main LLM continuation turn_id=%v", pending.turnID)
		a.recordOversizeRecoveryAnalyticsEvent(
			"abort_after_compaction_failure",
			"resume_pending_main_llm",
			a.ProviderModelRef(),
			a.RunningModelRef(),
			map[string]string{"trigger": "oversize_driven", "action": "abort"},
		)
		a.emitToTUI(ErrorEvent{
			Err: fmt.Errorf(
				"automatic context compaction failed during context-length recovery; " +
					"please try /compact or reduce the active context before retrying",
			),
		})
		a.emitToTUI(ToastEvent{
			Message: "Current context still does not fit. Try /compact or reduce active context.",
			Level:   "warn",
		})
		a.discardSpeculativeStreamToolsAndClearToolTrace(a.turn, "oversize_compaction_failed")
		if a.turn != nil {
			a.settleDeliveryWork(a.turn.DeliveryWorkID, recovery.DeliveryWorkFailed)
		}
		a.setIdleAndDrainPending()
		return true
	}
	// If compaction itself failed for a regular main continuation, do not
	// immediately retry the same gate; resume the pending continuation directly.
	a.applyMainLLMRequestTuningOverride(llm.RequestTuning{})
	if !a.prepareDeliveryRequest(a.turn.Ctx, pending.turnID, pending.agentErrSourceID) {
		a.spawnMainLLMResponseGoroutine(a.turn.Ctx, pending.turnID, snapshotLLMRequest(a.ctxMgr), pending.agentErrSourceID)
	}
	return true
}

func (a *MainAgent) handleCompactionFailed(evt Event) {
	// Only *compactionFailure payloads are valid: every sender (the draft
	// workers and the watchdog) carries the plan ID, and a bare error payload
	// would carry planID=0, which the stale checks below deliberately treat
	// as "match anything" — settling whichever compaction happens to run.
	payload, ok := evt.Payload.(*compactionFailure)
	if !ok || payload == nil {
		log.Errorf("handleCompactionFailed: invalid payload type=%v", fmt.Sprintf("%T", evt.Payload))
		return
	}
	// Draft production failed (or the watchdog synthesized the failure);
	// settle the walltime segment idempotently.
	if a.walltime != nil {
		a.walltime.finishCompaction(payload.planID)
	}
	if payload.target.sessionEpoch != 0 && payload.target.sessionEpoch != a.sessionEpoch {
		log.Debugf("ignoring compaction failure event from another session failure_plan_id=%v failure_session_epoch=%v current_session_epoch=%v", payload.planID, payload.target.sessionEpoch, a.sessionEpoch)
		cleanupOrphanCompactionFiles(payload.absHistoryPath)
		return
	}

	// A ready draft parked at the continuation barrier means the worker already
	// reached its terminal event for this plan; a same-plan failure arriving now
	// can only be the watchdog racing that completion. Keep the draft.
	if a.compactionState.readyDraft != nil && payload.planID != 0 &&
		payload.planID == a.compactionState.readyDraft.PlanID {
		log.Infof("ignoring compaction failure racing a parked ready draft plan_id=%v", payload.planID)
		return
	}

	pending := a.currentCompactionPendingCall()
	// Match against the running plan itself before consulting the continuation
	// snapshot: oversize-suspend and similar paths rewrite the continuation's
	// turn fields while the compaction goroutine keeps its original target, and
	// treating that mismatch as stale would leave IsCompactionRunning() true
	// forever, silently disabling every future automatic compaction (observed
	// as ~1h of requests climbing past the threshold with no retry).
	matchesRunningPlan := a.compactionState.isRunning() && payload.planID == a.compactionState.planID
	if payload.planID != 0 && !matchesRunningPlan && !compactionFailureMatchesPending(payload, pending) {
		log.Debugf("ignoring stale compaction failure event failure_plan_id=%v pending_plan_id=%v", payload.planID, func() uint64 {
			if pending == nil {
				return 0
			}
			return pending.planID
		}())
		return
	}

	// Check if this was a cancellation (ESC key)
	isCancellation := payload.err != nil && errors.Is(payload.err, context.Canceled)

	if payload.err != nil && !isCancellation {
		if a.compactionState.continuation.kind == compactionResumeModelDriven {
			// Model-driven failures keep the usage-driven safety net armed and
			// continue the same turn with the reason surfaced as a notice.
			a.settleModelDrivenFailure(payload.err)
		} else {
			class := classifyCompactionFailure(payload.err)
			a.recordCompactionFailureAnalyticsEvent(payload.err, class, "async")
			a.noteCompactionFailure(payload.err)
			log.Warnf("async context compaction failed error=%v", payload.err)
			a.emitToTUI(ToastEvent{
				Message: fmt.Sprintf("Context compaction failed: %v", payload.err),
				Level:   "warn",
			})
			a.emitToTUI(a.compactionStatusEvent(CompactionStatusFailed, shortCompactionFailureReason(payload.err)))
			if a.compactionState.trigger == compactionTriggerManual {
				// A manual worker failure is a legitimate terminal state: the
				// intent and its notice die here (the breaker never counts
				// manual failures, so no usage semantics are touched).
				a.clearManualCompactionIntentAndWithdrawNotice()
			}
		}
	} else if isCancellation {
		log.Info("context compaction cancelled by user")
		if a.compactionState.continuation.kind == compactionResumeModelDriven {
			a.settleModelDrivenCancelled("the checkpoint request was cancelled by the user")
		} else {
			a.emitToTUI(ToastEvent{
				Message: "Context compaction cancelled",
				Level:   "info",
			})
			a.emitToTUI(a.compactionStatusEvent(CompactionStatusCancelled, "cancelled by the user"))
		}
		// Clean up orphan history files for cancelled compaction
		if payload.absHistoryPath != "" {
			cleanupOrphanCompactionFiles(payload.absHistoryPath)
		}
		// Cancellation does NOT count as a failure for breaker purposes
	}

	settledPlan := a.compactionState.continuation
	pending, _ = a.finishCompactionState()
	a.emitActivity("main", ActivityIdle, "")
	if pending == nil {
		if a.resumeModelDrivenTurnAfterDiscard(settledPlan) {
			return
		}
		a.restartManualCompactionIfArmedIdle()
		// Auto compaction (not during an LLM call): drain any pending user messages
		// to continue the conversation automatically.
		a.drainPendingUserMessages()
		return
	}
	if a.resumePendingMainLLMAfterCompaction(pending, false) {
		return
	}
	// No continuation consumed the settle (e.g. a dead turn): the armed manual
	// intent restarts its worker here as an idle compaction.
	a.restartManualCompactionIfArmedIdle()
}
