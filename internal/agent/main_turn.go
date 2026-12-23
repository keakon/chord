package agent

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/recovery"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
)

// processPendingUserMessagesBeforeLLMInTurn appends queued user messages to the
// conversation so the next LLM call sees tool results and user input together.
// Slash commands that require idle (/loop*, /resume*, /new, /mcp*) are left on the
// queue for the next idle drain. /compact is local-only and schedules background
// compaction immediately, even while a turn is active.
func (a *MainAgent) processPendingUserMessagesBeforeLLMInTurn() {
	a.consumePendingUserMessagesForRequest(nil, 0)
}

// mergePendingInputsForTurnContinuation carries every queued input to the next
// request of the active turn: queued user messages plus the pending mailbox
// batch (including JOB RESULT background rows). It is the single dispatch
// boundary for turn continuations (tool-batch closeout, malformed retry,
// length-recovery retry, routing-invalidation resume, compaction resumes), so
// a mailbox-only arrival without user input is staged exactly like a queued
// follow-up.
//
// Order is user first, then mailbox: consumePendingUserMessagesForRequest
// already stages newly arrived mailbox rows when it merges manual input, and
// prepareSubAgentMailboxBatchForTurnContinuation is a no-op when that stage
// already filled the pending batch, so the second step only covers the
// mailbox-only case without double-draining.
func (a *MainAgent) mergePendingInputsForTurnContinuation() {
	a.processPendingUserMessagesBeforeLLMInTurn()
	a.prepareSubAgentMailboxBatchForTurnContinuation()
}

func (a *MainAgent) consumePendingUserMessagesForRequest(messages []message.Message, tailOverlayCount int) []message.Message {
	if a.sessionExecutionPaused() {
		return messages
	}
	messages = a.flushPendingNativeContextAppends(messages, tailOverlayCount)
	if len(a.pendingUserMessages) == 0 || nativeMessagesTurnPending(a.ctxMgr) {
		return messages
	}
	// This request injects the queue, so a parked state ends here: the injected
	// entries (and any idle-only slash command re-queued below) return to normal
	// drain semantics.
	a.resumePendingUserDrain()
	pending := a.pendingUserMessages
	a.pendingUserMessages = nil
	var deferred []pendingUserMessage
	type consumedPendingDraft struct {
		draftID string
		msg     message.Message
	}
	var consumed []consumedPendingDraft
	manualInputConsumed := false
	for _, p := range pending {
		if p.Stage == "transcript_staged" {
			a.stageSessionInput(p)
			a.emitPendingDraftConsumed(p.DraftID, message.Message{Role: message.RoleUser, InputID: p.InputID, Content: p.Content, Parts: p.Parts, Kind: p.Kind})
			continue
		}
		content := pendingUserMessageText(p)
		c := strings.TrimSpace(content)
		if IsIdleOnlySlashCommand(c) {
			deferred = append(deferred, p)
			continue
		}
		m, ok := a.pendingUserMessageToConversationMessage(p)
		if !ok {
			continue
		}
		consumed = append(consumed, consumedPendingDraft{draftID: p.DraftID, msg: m})
		a.stageSessionInput(p)
		manualInputConsumed = manualInputConsumed || p.FromUser
	}
	// Re-queue /resume* and anything that arrived concurrently (should be rare).
	a.pendingUserMessages = append(deferred, a.pendingUserMessages...)
	if len(consumed) == 0 {
		return messages
	}
	if manualInputConsumed {
		// Merge any mailbox that arrived since the continuation staging ran;
		// staging appends to (never overwrites) the pending batch, so a batch
		// already prepared for this request is preserved.
		a.stageNextSubAgentMailboxBatch()
	}
	log.Debugf("injecting pending user messages with tool results count=%v", len(consumed))
	tailOverlayCount = min(max(tailOverlayCount, 0), len(messages))
	insertionAt := len(messages) - tailOverlayCount
	requestMessages := make([]message.Message, 0, len(messages)+len(consumed))
	requestMessages = append(requestMessages, messages[:insertionAt]...)
	for _, item := range consumed {
		item.msg = a.normalizeUserAttachments(item.msg)
		a.ctxMgr.Append(item.msg)
		requestMessages = append(requestMessages, item.msg)
		a.recordEvidenceFromMessage(item.msg)
		msgIndex := a.ctxMgr.MessageCount() - 1
		if a.recoveryManager() != nil {
			a.persistAsync(identity.MainAgentID, item.msg)
		}
		a.emitUserMessageCommitted(item.msg, msgIndex, "")
		a.emitPendingDraftConsumed(item.draftID, item.msg)
		// The pair must ride this request too: the slice was built before the
		// consume loop, so appending only to ctxMgr would leave the model
		// without the skill instructions until the next request.
		requestMessages = append(requestMessages, a.appendUserSkillInvocation(item.msg)...)
	}
	requestMessages = append(requestMessages, messages[insertionAt:]...)
	return requestMessages
}

// CancelCurrentTurn cancels the agent's active turn (if any), aborting any
// in-flight LLM call or tool execution. It is safe to call from any goroutine
// (typically the TUI's Ctrl+C handler). Returns true if a turn was active and
// cancelled, false if the agent was already idle.
//
// A message that is accepted but whose turn does not exist yet is cancelled too:
// the message keeps its place in the transcript (the usual shape of a cancelled
// turn) but no model request runs for it. Without that, a cancel landing between
// acceptance and turn creation would be dropped and the turn would run as if the
// user never asked to stop.
//
// If the turn had pending tool calls, synthetic terminal tool-result messages
// are appended when the cancellation event is handled so the conversation and
// persisted session keep a matching output for each tool call.
func (a *MainAgent) CancelCurrentTurn() bool {
	a.delivery.cancelGeneration.Add(1)
	a.raiseCancelUpTo(a.acceptedRawMessages.Load())
	a.turnMu.Lock()
	t := a.turn
	a.turnMu.Unlock()

	cancelled := false
	if t != nil {
		a.sendEvent(a.abortTurn(t, true))
		cancelled = true
	} else {
		// No turn yet, but messages may already be accepted and waiting in the
		// event queues. Record the watermark they are compared against and let
		// the loop apply it, so the turn a covered message starts closes as
		// cancelled instead of running. A request that finds nothing accepted is
		// still queued (harmless: any later message outranks the watermark) but
		// reports false, so callers keep seeing an idle agent.
		watermark := a.acceptedRawMessages.Load()
		a.raiseCancelUpTo(watermark)
		a.sendEvent(Event{Type: EventTurnCancelRequested, Payload: &turnCancelRequestPayload{AcceptedUpTo: watermark}})
		cancelled = watermark > a.dispatchedRawMessages.Load()
	}
	if a.interruptSubAgentTurnsForUserCancel() {
		cancelled = true
	}
	return cancelled
}

// abortTurn stops the given turn and returns the event that closes it out on the
// event loop: it cancels the turn context and any in-flight tool batch, collects
// the tool calls that were cancelled with it, and reports them for synthetic
// terminal results. Off-loop callers must send the event; the loop may hand it
// to handleTurnCancelled directly.
func (a *MainAgent) abortTurn(t *Turn, pauseMailboxDelivery bool) Event {
	pending := t.PendingToolCalls.Load()
	// Cancel the whole turn before cancelling any narrower tool-batch context.
	// Tool goroutines use turn.Ctx.Err() to distinguish a user turn cancellation
	// from an ordinary batch cancellation; doing this in the opposite order can
	// let a racing goroutine emit EventToolResult before EventTurnCancelled.
	// Admissions close first: the closeout that follows uses them to prove which
	// calls may already have run.
	t.closeToolAdmissions()
	t.Cancel()
	if t.activeToolBatchCancel != nil {
		t.activeToolBatchCancel()
		t.activeToolBatchCancel = nil
	}
	cancelledExec := t.cancelPendingToolCalls()
	cancelledStream := t.drainStreamingToolCalls()
	merged := mergePendingToolCalls(cancelledExec, cancelledStream)
	merged = t.filterCompletedToolCalls(merged)
	a.clearToolTraceForCalls(merged)
	log.Infof("current turn interrupted by user turn_id=%v instance=%v pending_tools=%v failed_tools=%v", t.ID, a.instanceID, pending, len(merged))
	return Event{
		Type:   EventTurnCancelled,
		TurnID: t.ID,
		Payload: &TurnCancelledPayload{
			TurnID:                               t.ID,
			Calls:                                merged,
			MarkToolCallsFailed:                  true,
			KeepPendingUserMessagesQueued:        true,
			PauseMailboxDelivery:                 pauseMailboxDelivery,
			CommitPendingUserMessagesWithoutTurn: true,
		},
	}
}

// turnHasNoPendingWork reports whether a turn parked by a pre-request
// compaction barrier failure is still waiting for a user-driven action. The
// marker alone is not enough: it stays set until the next request starts, so
// a turn that is already progressing (in-flight request, running tool batch,
// active compaction or live question) must not be settled as stalled.
func (a *MainAgent) turnHasNoPendingWork() bool {
	if a.turn == nil || !a.compactionContinuationStalled {
		return false
	}
	if a.mainLLMRequestInFlight.Load() || a.turn.PendingToolCalls.Load() > 0 || a.IsCompactionRunning() {
		return false
	}
	if a.questions.active != nil || len(a.questions.waits) > 0 {
		return false
	}
	return true
}

// settleStalledTurn ends an active turn that has no pending work so a
// user-driven action (continue or new input) can proceed. It is a no-op for a
// turn that is actually running, so callers keep their existing busy behavior.
func (a *MainAgent) settleStalledTurn(reason string) {
	if !a.turnHasNoPendingWork() {
		return
	}
	log.Warnf("settling stalled turn with no pending work turn_id=%v reason=%v", a.turn.ID, reason)
	a.handleTurnCancelled(a.abortTurn(a.turn, false))
	a.compactionContinuationStalled = false
}

// cancelCoversAcceptedOrder reports whether a cancel request covers the message
// accepted at this order: arrival orders only grow, and the watermark only
// rises, so a covered message never starts work.
func (a *MainAgent) cancelCoversAcceptedOrder(order int64) bool {
	return order > 0 && order <= a.cancelUpTo.Load()
}

// raiseCancelUpTo records a cancel watermark, keeping the highest one seen: a
// request only ever covers more, never less. Cancel requests arrive from any
// goroutine, so the update is a CAS loop rather than a plain store.
func (a *MainAgent) raiseCancelUpTo(order int64) {
	for {
		current := a.cancelUpTo.Load()
		if order <= current || a.cancelUpTo.CompareAndSwap(current, order) {
			return
		}
	}
}

// markRawUserMessageDispatched moves the loop's high-water mark past a message
// it has consumed, whether or not a turn was started for it. CancelCurrentTurn
// compares the two marks to tell an already-idle agent from one holding a
// message that has no turn yet.
func (a *MainAgent) markRawUserMessageDispatched(order int64) {
	if order <= 0 {
		return
	}
	for {
		current := a.dispatchedRawMessages.Load()
		if order <= current || a.dispatchedRawMessages.CompareAndSwap(current, order) {
			return
		}
	}
}

func cloneContentParts(parts []message.ContentPart) []message.ContentPart {
	if len(parts) == 0 {
		return nil
	}
	cloned := make([]message.ContentPart, len(parts))
	copy(cloned, parts)
	for i := range cloned {
		if cloned[i].Data != nil {
			cloned[i].Data = append([]byte(nil), cloned[i].Data...)
		}
	}
	return cloned
}

func pendingUserMessageFromDraft(draftID string, parts []message.ContentPart) pendingUserMessage {
	cloned := cloneContentParts(parts)
	var b strings.Builder
	for _, part := range cloned {
		if part.Type == message.ContentPartText {
			b.WriteString(part.Text)
		}
	}
	return pendingUserMessage{
		DraftID:  draftID,
		Content:  b.String(),
		Parts:    cloned,
		FromUser: true,
	}
}

func pendingUserMessageText(p pendingUserMessage) string {
	if strings.TrimSpace(p.Content) != "" {
		return p.Content
	}
	var sb strings.Builder
	for _, part := range p.Parts {
		if part.Type == message.ContentPartText {
			sb.WriteString(part.Text)
		}
	}
	return sb.String()
}

// normalizeUserAttachments re-homes inline attachment bytes into session-owned
// files before the message becomes durable, so ctxmgr, the JSONL record and the
// TUI all reference the same path instead of holding separate copies of the
// bytes. It must run at the commit boundary (after the input's target is known),
// not when the input is merely queued.
//
// Best effort: with no recovery manager or on a write error the message is
// returned unchanged with Data intact, because Data is then the only copy.
func (a *MainAgent) normalizeUserAttachments(msg message.Message) message.Message {
	if a == nil || len(msg.Parts) == 0 {
		return msg
	}
	manager := a.recoveryManager()
	if manager == nil {
		return msg
	}
	parts, err := manager.NormalizeAttachmentParts(msg.Parts)
	if err != nil {
		log.Warnf("keeping inline attachment data: %v", err)
		return msg
	}
	msg.Parts = parts
	return msg
}

func (a *MainAgent) recordCommittedUserMessage(userMsg message.Message) message.Message {
	userMsg = a.normalizeUserAttachments(userMsg)
	a.recordCommittedUserMessageInMemory(userMsg)
	msgIndex := a.ctxMgr.MessageCount() - 1
	if a.recoveryManager() != nil {
		a.persistAsync(identity.MainAgentID, userMsg)
	}
	a.emitUserMessageCommitted(userMsg, msgIndex, "")
	// An explicit `/skill <name> [args]` load commits the user's line and then
	// the skill pair, so the model sees the skill instructions in the same turn.
	a.appendUserSkillInvocation(userMsg)
	return userMsg
}

// emitUserMessageCommitted lets the TUI replace its live inline attachment
// copies with the durable session paths, or release dropped input attachments.
func (a *MainAgent) emitUserMessageCommitted(msg message.Message, msgIndex int, agentID string) {
	if msgIndex < 0 {
		return
	}
	hasBinary := false
	for _, part := range msg.Parts {
		if part.IsBinary() {
			hasBinary = true
			break
		}
	}
	if !hasBinary && msg.InputRequestID == "" {
		return
	}
	a.emitToTUI(UserMessageCommittedEvent{AgentID: agentID, RequestID: msg.InputRequestID, MessageIndex: msgIndex, Parts: messagePartsForTUI(msg)})
}

// recordCommittedUserMessageInMemory applies the local side effects of a user
// message whose durable write is owned by the caller.
func (a *MainAgent) recordCommittedUserMessageInMemory(userMsg message.Message) {
	a.ctxMgr.Append(userMsg)
	a.trackObservedFileParts(userMsg.Parts)
	a.recordEvidenceFromMessage(userMsg)
	if a.usageLedger != nil {
		preview := message.UserPromptPlainText(userMsg)
		if err := a.usageLedger.SetFirstUserMessage(preview); err != nil {
			log.Warnf("failed to update usage summary first user message error=%v", err)
		}
		a.seedSessionSummaryFirstUser(preview, userMsg.IsCompactionSummary)
	}
}

func (a *MainAgent) pendingUserMessageToConversationMessage(p pendingUserMessage) (message.Message, bool) {
	content := pendingUserMessageText(p)
	if a.handleLocalOnlySlashCommands(content, p.Parts, a.turn != nil) {
		return message.Message{}, false
	}
	outC, outP := a.expandSlashCommandForModel(content, p.Parts)
	outC, outP = a.filterUnsupportedParts(outC, outP)
	return message.Message{Role: message.RoleUser, InputID: p.InputID, InputRequestID: p.RequestID, Content: outC, Parts: outP, Kind: p.Kind}, true
}

func messagePartsForTUI(msg message.Message) []message.ContentPart {
	if len(msg.Parts) > 0 {
		return cloneContentParts(msg.Parts)
	}
	if msg.Content == "" {
		return nil
	}
	return []message.ContentPart{{Type: message.ContentPartText, Text: msg.Content}}
}

func (a *MainAgent) emitPendingDraftConsumed(draftID string, msg message.Message) {
	if strings.TrimSpace(draftID) == "" && msg.InputID == "" {
		return
	}
	revision := uint64(0)
	if state := a.delivery.committed; state != nil {
		for _, input := range state.Inputs {
			if input.InputID == msg.InputID {
				revision = input.Revision
			}
		}
	}
	a.emitToTUI(PendingDraftConsumedEvent{
		Target: a.InputDeliveryTarget(), InputID: msg.InputID, Revision: revision, WorkID: a.delivery.currentWorkID,
		DraftID: draftID,
		Parts:   messagePartsForTUI(msg),
	})
}

func (a *MainAgent) commitPendingUserMessagesWithoutTurn() {
	if len(a.pendingUserMessages) == 0 {
		return
	}
	pending := a.pendingUserMessages
	a.pendingUserMessages = nil

	deferred := make([]pendingUserMessage, 0, len(pending))
	committed := 0
	for _, p := range pending {
		if !p.FromUser {
			deferred = append(deferred, p)
			continue
		}
		content := strings.TrimSpace(pendingUserMessageText(p))
		if strings.HasPrefix(content, "/") {
			deferred = append(deferred, p)
			continue
		}
		userMsg, ok := a.pendingUserMessageToConversationMessage(p)
		if !ok {
			continue
		}
		committedMsg := a.recordCommittedUserMessage(userMsg)
		a.emitPendingDraftConsumed(p.DraftID, committedMsg)
		committed++
	}
	if len(deferred) > 0 {
		a.pendingUserMessages = deferred
	}
	if committed > 0 {
		log.Debugf("committed pending user messages without starting llm turn count=%v deferred=%v", committed, len(deferred))
	}
}

// suspendPendingUserDrain parks the pendingUserMessages queue so its entries
// wait for the next request that actually dispatches instead of auto-draining
// on idle. It is the single entry point for the parked state, replacing the
// former one-shot pause flag.
func (a *MainAgent) suspendPendingUserDrain() {
	a.pendingUserDrainSuspended = true
}

// resumePendingUserDrain clears the parked state so normal drain semantics
// apply again. Called by explicit user actions (new input, Handoff decision,
// continue) and once the parked queue was injected into a dispatching request.
func (a *MainAgent) resumePendingUserDrain() {
	if a.sessionExecutionPaused() {
		return
	}
	a.pendingUserDrainSuspended = false
}

// flushParkedPendingUserMessages injects a parked queue into the request being
// assembled for the just-dispatched turn and ends the parked state, so a turn
// started for another reason (for example mailbox delivery) still carries the
// waiting user input. It is a no-op when nothing is parked.
func (a *MainAgent) flushParkedPendingUserMessages() {
	if !a.pendingUserDrainSuspended {
		return
	}
	a.resumePendingUserDrain()
	a.processPendingUserMessagesBeforeLLMInTurn()
}

// latestRecoverableUserIntent returns the newest user-authored request or, when
// a Done rejection is newer, that rejection: a Done rejected reason is the
// user's latest feedback and outranks the request it rejected. A request made
// of attachments or file references alone is present but has no replay text.
func (a *MainAgent) latestRecoverableUserIntent() (text string, found bool) {
	if a == nil || a.ctxMgr == nil {
		return "", false
	}
	msgs := a.ctxMgr.Snapshot()
	for i, msg := range slices.Backward(msgs) {
		if msg.Role == message.RoleTool {
			if _, ok := extractUserDoneRejectedReason(msg.Content); !ok {
				continue
			}
			if reason, ok := doneRejectedToolResult(msgs, i); ok {
				return userDoneRejectedPrefix + " " + reason, true
			}
			continue
		}
		if !message.IsUserAuthored(msg) {
			continue
		}
		if text := message.UserPromptPlainText(msg); text != "" || len(msg.Parts) > 0 {
			return text, true
		}
	}
	return "", false
}

func upsertPendingDraft(queue []pendingUserMessage, pending pendingUserMessage) []pendingUserMessage {
	if pending.DraftID != "" {
		for i := range queue {
			if queue[i].DraftID == pending.DraftID {
				pending.InputID = queue[i].InputID
				pending.AcceptedOrder = queue[i].AcceptedOrder
				pending.Revision = queue[i].Revision + 1
				queue[i] = pending
				return queue
			}
		}
	}
	return append(queue, pending)
}

func enqueuePendingUserMessage(queue []pendingUserMessage, pending pendingUserMessage) []pendingUserMessage {
	if pending.DraftID != "" {
		return upsertPendingDraft(queue, pending)
	}
	return append(queue, pending)
}

// interruptCurrentTurnForReplacement terminates any still-active main-agent turn
// because another runtime control path is about to replace it with a fresh turn
// (e.g. background completion, wake-main, session switch). Unlike explicit user
// cancellation, this path persists interruption-style terminal tool results for
// already-declared pending calls so transcript/recovery remain valid for strict
// tool-call APIs.
func (a *MainAgent) interruptCurrentTurnForReplacement() {
	if a.turn == nil {
		return
	}
	turn := a.turn
	// A compact_context call still waiting for its barrier is not terminal yet;
	// the closeout below appends its terminal result once the call is included
	// in the cancelled set. Drop the armed request so no later barrier can run,
	// but keep the deferred result for the closeout to settle as not applied.
	if a.pendingModelDriven != nil {
		a.pendingModelDriven = nil
	}
	pending := turn.PendingToolCalls.Load()
	a.savePartialAssistantMsgForTurn(turn)

	// Close admissions before draining so a tool that has not started cannot
	// begin behind the replacement, then collect every result that already
	// finished so it outranks the interruption.
	turn.closeToolAdmissions()
	evidence := turn.takeToolSettlement()
	if turn.streamingToolExec != nil {
		for callID, result := range turn.streamingToolExec.DrainCompletedResults() {
			evidence.addReadyResult(callID, result)
		}
	}

	cancelledExec := turn.cancelPendingToolCalls()
	cancelledStream := turn.drainStreamingToolCalls()
	merged := mergePendingToolCalls(cancelledExec, cancelledStream)
	merged = turn.filterCompletedToolCalls(merged)

	reallyInterrupted, completedCount := closeInterruptedToolCalls(turn, evidence, merged, func(call PendingToolCall, ready any) bool {
		payload, ok := ready.(*ToolResultPayload)
		if !ok {
			return false
		}
		return a.handleCompletedInterruptedToolResult(call, payload, message.ToolStatusError, modelDrivenTurnReplacedBeforeBarrier, "not_in_context")
	})
	if len(reallyInterrupted) > 0 {
		persistedResults := finalizeInterruptedToolCalls(a.ctxMgr, a.emitToTUI, a.persistInterruptedToolResults, reallyInterrupted, message.ToolStatusError, context.Canceled)
		if persistedResults > 0 {
			log.Infof("persisted interrupted tool-call results before starting replacement turn turn_id=%v interrupted=%v completed=%v pending_tools=%v", turn.ID, persistedResults, completedCount, pending)
		}
	} else if completedCount > 0 {
		log.Infof("preserved completed tool results before starting replacement turn turn_id=%v completed=%v pending_tools=%v", turn.ID, completedCount, pending)
	}

	turn.PendingToolCalls.Store(0)
	turn.TotalToolCalls.Store(0)
	turn.toolExecutionBatches = nil
	turn.nextToolBatch = 0
	if turn.activeToolBatchCancel != nil {
		turn.activeToolBatchCancel()
		turn.activeToolBatchCancel = nil
	}
	turn.Cancel()
	if turn.ResponsesSteer != nil {
		if err := turn.ResponsesSteer.Close(); err != nil {
			log.Warnf("failed to close replaced Responses steer connection turn_id=%v error=%v", turn.ID, err)
		}
	}
}

// newTurn cancels any in-flight work and creates a fresh Turn.
func (a *MainAgent) newTurn(workID string) {
	a.rolloverDeliveryWaits(workID)
	a.directoryInstructions.Load().clearTurnDiscovery()
	// Policy roots are re-listed once per turn so a checkout created since the
	// previous turn (by the user, or by a resume that adopted a recorded
	// checkout) is in scope for this turn.
	a.refreshPathRoots()
	// A replay prefix belongs only to the recovery request of the turn that
	// produced it. Clear it before replacing an idle or interrupted turn so a
	// later user message cannot inherit stale model reasoning.
	a.clearPendingThinkingReplay()
	a.markRealWorkStarted()
	a.clearContextReductionWrapUpGrace()
	// Foreground priority: a new user turn cancels an in-flight background
	// memory extraction that shares the main model pool.
	a.preemptMemoryExtractionForTurn()
	a.turnMu.Lock()
	if a.turn != nil {
		a.interruptCurrentTurnForReplacement()
	}
	a.abandonPendingHandoff() // clear stale deferred Handoff from previous turn, settling its user-wait
	a.nextTurnID++
	a.turnEpoch++
	// A fresh turn must not inherit the previous turn's edit-match failure
	// history: a new user message targets new work, so stale streaks would
	// mis-advise the model.
	a.editMatchFailStreak = nil
	a.applyPatchRetry.reset()
	ctx, cancel := context.WithCancel(a.parentCtx)
	a.turn = &Turn{
		progress:              &progressNarration{since: time.Now()},
		DeliveryWorkID:        workID,
		ID:                    a.nextTurnID,
		Epoch:                 a.turnEpoch,
		Ctx:                   ctx,
		Cancel:                cancel,
		LLMResponsesState:     llm.NewResponsesTurnState(),
		PendingToolMeta:       make(map[string]PendingToolCall),
		toolExecutionBatches:  nil,
		nextToolBatch:         0,
		activeToolBatchCancel: nil,
		OversizeRecoveryCount: a.newTurnOversizeRecoveryCount,
	}
	a.newTurnOversizeRecoveryCount = 0
	a.turn.Ctx = contextWithTurn(ctx, a.turn)
	a.turn.streamingToolExec = NewStreamingToolExecutor(a.turn.ID, a.turn.Ctx, a.emitToTUI, a.executeToolCallSpeculative)
	a.turn.streamingToolExec.SetExecutionGate(a.sessionExecutionGate())
	a.turn.streamingToolExec.SetEntryBinder(a.bindSpeculativeEntry)
	a.turn.streamingToolExec.SetWorkDir(a.effectiveToolBaseDir())
	a.turn.streamingToolExec.SetTraceCallbacks(a.recordToolTraceSpeculativeStart, a.recordToolTraceFirstVisibleResult, a.recordToolTraceSpeculativeDiscard)
	a.emitToTUI(RequestCycleStartedEvent{AgentID: identity.MainAgentID, TurnID: a.turn.ID})
	a.turnMu.Unlock()
	log.Debugf("new turn created turn_id=%v", a.turn.ID)
}

func (a *MainAgent) currentTurn() *Turn {
	if a == nil {
		return nil
	}
	a.turnMu.Lock()
	t := a.turn
	a.turnMu.Unlock()
	return t
}

func (a *MainAgent) currentTurnID() uint64 {
	turn := a.currentTurn()
	if turn == nil {
		return 0
	}
	return turn.ID
}

// currentTurnResponsesState returns the turn-scoped Responses sticky-routing
// state for the active turn, or nil when idle. The returned state is shared by
// main-model and compaction requests in the turn so the same token is replayed
// within the turn and never across turns.
func (a *MainAgent) currentTurnResponsesState() *llm.ResponsesTurnState {
	turn := a.currentTurn()
	if turn == nil {
		return nil
	}
	return turn.LLMResponsesState
}

func (a *MainAgent) rememberIdleTurn(turnID uint64) {
	if turnID == 0 {
		return
	}
	a.lastIdleTurnID.Store(turnID)
}

// setIdleAndDrainPending marks the agent idle (turn = nil), emits IdleEvent, then
// drains any queued user messages and processes them in one batch (only when the
// agent was busy and messages were queued). Call this wherever IdleEvent was previously
// emitted so that queued input is injected after the model has finished.
func (a *MainAgent) setIdleAndDrainPending() {
	// An armed checkpoint request that never reached its tool-batch barrier
	// dies with this turn: settle the originating call before the turn is
	// dropped so the transcript carries no unanswered compact_context call.
	a.discardArmedModelDrivenBeforeTurnEnd(modelDrivenTurnEndedBeforeBarrier)
	// Idle is only a chance to recheck the durable gate. It never supplies a
	// completed outcome (mailbox/control turns may have no user work).
	if a.delivery.committed != nil {
		defer a.sendEvent(Event{Type: eventInputDeliveryAdvance})
	}
	a.flushPendingNativeContextAppends(nil, 0)
	// This method runs on the main event loop. The provider goroutine may have
	// returned earlier, but the foreground slot remains claimed until the
	// corresponding response/error/cancel path reaches this point.
	if a.mainSlotForeground.Swap(false) {
		a.emitCompactionSlotActivity()
	}
	a.clearPendingThinkingReplay()
	turnID := uint64(0)
	var responsesSteerSession *llm.ResponsesSteerSession
	a.turnMu.Lock()
	if a.turn != nil {
		turnID = a.turn.ID
		responsesSteerSession = a.turn.ResponsesSteer
	}
	a.turn = nil
	a.pendingModelDriven = nil
	a.turnMu.Unlock()
	if responsesSteerSession != nil {
		if err := responsesSteerSession.Close(); err != nil {
			log.Warnf("failed to close Responses steer connection turn_id=%v error=%v", turnID, err)
		}
	}
	a.rememberIdleTurn(turnID)
	a.clearReductionCache(false)
	a.clearStageCompletionCandidate()
	skipMailboxDrain := false
	// The staged batch is shared with the TUI-facing manual-delivery path
	// (takeOutstandingMailboxForSub), so the batch snapshot and the final
	// clear run under subAgentMailboxIDsMu; the ack persistence and the
	// requeue (which locks internally) run outside it.
	a.subAgentMailboxIDsMu.Lock()
	hasActiveBatch := len(a.activeSubAgentMailboxes) > 0 || a.activeSubAgentMailbox != nil
	a.closingMailboxBatch = hasActiveBatch
	activeAck := a.activeSubAgentMailboxAck
	var batch []*SubAgentMailboxMessage
	if hasActiveBatch {
		batch = append([]*SubAgentMailboxMessage(nil), a.activeSubAgentMailboxes...)
		if len(batch) == 0 && a.activeSubAgentMailbox != nil {
			batch = append(batch, a.activeSubAgentMailbox)
		}
	}
	a.subAgentMailboxIDsMu.Unlock()
	if hasActiveBatch {
		if activeAck {
			replySummary := latestAssistantReplySummaryFromContext(a.ctxMgr)
			ackFailed := false
			for _, msg := range batch {
				if msg == nil {
					continue
				}
				if !a.stagedActiveMailbox(msg) {
					// A message claimed by the manual-delivery path (or
					// dropped by a lifecycle close) while this teardown ran is
					// no longer this batch's to ack: the claiming delivery
					// writes its own consumed ack with the worker reply.
					continue
				}
				// A failed ack keeps the message queued (requeue below) but
				// marked answered, so later drains retry the ack instead of
				// opening a new turn for a message the model already saw.
				if err := a.ackAnsweredSubAgentMailbox(msg, turnID, replySummary); err != nil {
					ackFailed = true
					log.Warnf("failed to persist consumed SubAgent mailbox ack message_id=%v error=%v", msg.MessageID, err)
				}
			}
			if ackFailed {
				a.subAgentMailboxIDsMu.Lock()
				a.activeSubAgentMailboxAck = false
				a.subAgentMailboxIDsMu.Unlock()
				a.requeueActiveSubAgentMailbox()
				skipMailboxDrain = true
			}
		} else {
			for _, msg := range batch {
				if msg == nil {
					continue
				}
				if !a.stagedActiveMailbox(msg) {
					// The claiming delivery owns this message's ack.
					continue
				}
				if err := a.markSubAgentMailboxRetryable(msg.MessageID, turnID); err != nil {
					log.Warnf("failed to persist retryable SubAgent mailbox ack message_id=%v error=%v", msg.MessageID, err)
				}
			}
			a.requeueActiveSubAgentMailbox()
			skipMailboxDrain = true
		}
		a.subAgentMailboxIDsMu.Lock()
		a.activeSubAgentMailboxes = nil
		a.activeSubAgentMailbox = nil
		a.activeSubAgentMailboxAck = false
		a.pendingSubAgentMailboxes = nil
		a.closingMailboxBatch = false
		a.subAgentMailboxIDsMu.Unlock()
		a.refreshSubAgentInboxSummary()
	}
	// A completed stop response must not start a new automatic compaction from
	// idle. The usage-driven request stays armed for the next main-LLM request;
	// an already-running compaction is still applied by the barrier below.
	// IdleEvent triggers finalizeAssistantBlock in TUI — dropping it leaves the
	// UI stuck in streaming state. Use blocking send (with shutdown guard) so it
	// is never silently discarded.

	// Continuation barrier: apply any ready compaction draft before going idle.
	// If the resume path already owns the idle barrier (for example, it emitted
	// IdleEvent/drained pending input itself or started a new turn), do not do it
	// again here.
	handledIdleBarrier := false
	if a.compactionState.readyDraft != nil {
		var applySucceeded bool
		applySucceeded, handledIdleBarrier = a.applyReadyDraft()
		if !handledIdleBarrier {
			// No continuation took ownership of the idle barrier, so make sure a
			// failed apply does not leave the TUI stuck on Compacting. Successful
			// unhandled applies can fall through to the normal idle path.
			if !applySucceeded {
				a.emitActivity("main", ActivityIdle, "")
			}
		}
		// Auto-continue and manual idle continuations emit IdleEvent and drain
		// queued input inside resumePendingMainLLMAfterCompaction once the turn
		// has settled; the helper then reports handledIdleBarrier=true.
	}

	if !handledIdleBarrier {
		a.emitInteractiveToTUI(a.parentCtx, IdleEvent{})
	}
	startedPendingUserTurn := false
	if !handledIdleBarrier {
		// drainPendingUserMessages self-guards on the parked state; a parked
		// queue must not auto-start a turn here.
		a.drainPendingUserMessages()
		startedPendingUserTurn = a.turn != nil
	}
	// The parked flag only skips this handler's own mailbox drain; it does not
	// suppress mailbox delivery. That still runs on the dispatch idle path
	// (emitGlobalIdleIfReady -> drainRunnableMailboxWork -> drainSubAgentInbox)
	// and on every mailbox event. The skip here only avoids starting a mailbox
	// turn from this idle transition while the user queue is parked.
	if !a.pendingUserDrainSuspended && !startedPendingUserTurn && a.turn == nil && !skipMailboxDrain {
		a.drainSubAgentInbox()
	}
	if a.questions.resumeNeeded && a.turn == nil && !a.questions.paused {
		a.questions.resumeNeeded = false
		if a.questions.waiting {
			a.resumeRequiredQuestionWork()
		} else {
			a.handleContinueFromContext(a.delivery.currentWorkID)
		}
	}
	// Foreground is idle again: wake the memory worker so extraction jobs that
	// were deferred while a turn was active (or requeued after preemption) get
	// a chance to run.
	a.memoryWakeIdle()
}

// setIdleForComposerEdit establishes a user-input barrier after a session fork
// loads a historical message into the composer. Pending drafts and SubAgent
// mailbox results must remain queued until the user explicitly submits or
// otherwise leaves the edit flow.
func (a *MainAgent) setIdleForComposerEdit() {
	a.discardArmedModelDrivenBeforeTurnEnd(modelDrivenTurnEndedBeforeBarrier)
	a.clearPendingThinkingReplay()
	turnID := uint64(0)
	a.turnMu.Lock()
	if a.turn != nil {
		turnID = a.turn.ID
	}
	a.turn = nil
	a.pendingModelDriven = nil
	a.turnMu.Unlock()
	a.rememberIdleTurn(turnID)
	a.clearReductionCache(false)
	a.clearStageCompletionCandidate()
	a.emitInteractiveToTUI(a.parentCtx, IdleEvent{})
	// Foreground is idle again: wake the memory worker (see setIdleAndDrainPending).
	a.memoryWakeIdle()
}

// latestAssistantReplySummaryFromContext returns the trimmed content of the
// newest assistant message with non-empty text. It scans the manager backward
// under its read lock instead of cloning the whole history with Snapshot; the
// scan stops at the newest reply. The returned string is an immutable value,
// so it is safe to keep after the scan.
func latestAssistantReplySummaryFromContext(mgr *ctxmgr.Manager) string {
	var out string
	mgr.ScanBackward(func(msg *message.Message) bool {
		if msg.Role != "assistant" {
			return false
		}
		if text := strings.TrimSpace(msg.Content); text != "" {
			out = text
			return true
		}
		return false
	})
	return out
}

// drainPendingUserMessages takes all queued user messages, clears the queue,
// runs slash-command handlers for any that are commands, and sends the rest
// to the model in one batch (newTurn + append all + single LLM call).
func (a *MainAgent) drainPendingUserMessages() {
	if a.delivery.inflight != nil || len(a.delivery.pending) > 0 || a.delivery.persistenceError != nil {
		return
	}
	if a.delivery.committed != nil {
		defer a.sendEvent(Event{Type: eventInputDeliveryAdvance})
	}
	if a.sessionExecutionPaused() {
		return
	}
	// A parked queue waits for the next real request / explicit user action, so
	// the idle drain must not auto-start a turn from it.
	if a.pendingUserDrainSuspended {
		return
	}
	if len(a.pendingUserMessages) == 0 {
		return
	}
	pending := a.pendingUserMessages
	a.pendingUserMessages = nil

	type consumedPendingDraft struct {
		draftID string
		msg     message.Message
	}
	var batch []message.Message
	var consumed []consumedPendingDraft
	var covered []pendingUserMessage
	manualInputConsumed := false
	for _, p := range pending {
		if p.Stage == "transcript_staged" {
			a.stageSessionInput(p)
			continue
		}
		content := pendingUserMessageText(p)
		if a.handleLocalOnlySlashCommands(content, p.Parts, false) {
			continue
		}
		if a.tryHandleSlashCommand(content) {
			continue
		}
		if a.cancelCoversAcceptedOrder(p.AcceptedOrder) {
			// A cancel request issued after this message was accepted covers it:
			// the message waits here because no turn could take it yet, so this
			// is the point where the covered work is dropped.
			covered = append(covered, p)
			continue
		}
		m, ok := a.pendingUserMessageToConversationMessage(p)
		if !ok {
			continue
		}
		batch = append(batch, m)
		a.stageSessionInput(p)
		consumed = append(consumed, consumedPendingDraft{draftID: p.DraftID, msg: m})
		manualInputConsumed = manualInputConsumed || p.FromUser
	}
	if len(covered) > 0 {
		a.closeCoveredPendingUserMessagesAsCancelled(covered)
	}
	if len(batch) == 0 {
		return
	}

	log.Debugf("draining pending user messages count=%v", len(batch))
	if manualInputConsumed {
		a.mailboxDeliveryPaused.Store(false)
		a.stageNextSubAgentMailboxBatch()
	}
	a.newTurn(a.newDeliveryWork(recovery.DeliveryWorkUser))
	turnID := a.turn.ID
	turnCtx := a.turn.Ctx
	for _, item := range consumed {
		committed := a.recordCommittedUserMessage(item.msg)
		a.emitPendingDraftConsumed(item.draftID, committed)
	}
	a.beginMainLLMAfterPreparation(turnCtx, turnID, "")
}

// closeCoveredPendingUserMessagesAsCancelled records queued user messages that a
// cancel request already covers and closes their turn as cancelled, so a message
// the user cancelled never reaches the model. The transcript keeps the usual
// shape of a cancelled turn — the busy marker and the global idle an ACP prompt
// waits on, then the message in history — for messages that could not start a
// turn when they arrived.
func (a *MainAgent) closeCoveredPendingUserMessagesAsCancelled(pending []pendingUserMessage) {
	a.tryRecoverPersistenceBeforeTurn()
	a.stageNextSubAgentMailboxBatch()
	a.newTurn("")
	turnID := a.turn.ID
	for _, p := range pending {
		userMsg, ok := a.pendingUserMessageToConversationMessage(p)
		if !ok {
			continue
		}
		committedMsg := a.recordCommittedUserMessage(userMsg)
		a.emitPendingDraftConsumed(p.DraftID, committedMsg)
	}
	log.Infof("queued user messages cancelled before their turn count=%v turn_id=%v", len(pending), turnID)
	a.handleTurnCancelled(a.abortTurn(a.turn, true))
}
