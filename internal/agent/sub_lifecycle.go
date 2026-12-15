package agent

import (
	"fmt"
	"strings"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/message"
)

// ---------------------------------------------------------------------------
// Public API
// ---------------------------------------------------------------------------

// InjectUserMessage receives user messages directly (non-blocking enqueue).
// Overflow is preserved in-memory so older messages are not silently dropped.
// This is safe to call from any goroutine (typically MainAgent's event loop).
func (s *SubAgent) InjectUserMessage(content string) bool {
	return s.enqueueUserMessage(pendingUserMessage{Content: content})
}

func (s *SubAgent) InjectManualUserMessage(content string, drainContextAppends bool) bool {
	return s.enqueueUserMessage(pendingUserMessage{Content: content, FromUser: true, DrainContextAppends: drainContextAppends})
}

func (s *SubAgent) InjectUserMessageWithMailboxAck(content, mailboxAckID string, mailbox *message.MailboxMetadata) bool {
	return s.enqueueUserMessage(pendingUserMessage{Content: content, MailboxAckID: strings.TrimSpace(mailboxAckID), Mailbox: mailbox})
}

// InjectUserMessageWithParts enqueues a multi-part user message for the SubAgent.
func (s *SubAgent) InjectUserMessageWithParts(parts []message.ContentPart) bool {
	return s.enqueueUserMessage(pendingUserMessageFromDraft("", parts))
}

func (s *SubAgent) InjectManualUserMessageWithParts(parts []message.ContentPart, requestID string, drainContextAppends bool) bool {
	input := pendingUserMessageFromDraft("", parts)
	input.RequestID = requestID
	input.FromUser = true
	input.DrainContextAppends = drainContextAppends
	return s.enqueueUserMessage(input)
}

// QueuePendingUserDraft enqueues a TUI draft with its identity preserved so
// the transcript can reveal it only when the SubAgent actually consumes it.
func (s *SubAgent) QueuePendingUserDraft(draftID string, parts []message.ContentPart) bool {
	return s.enqueueUserMessage(pendingUserMessageFromDraft(draftID, parts))
}

func (s *SubAgent) UpdatePendingUserDraft(draftID string, parts []message.ContentPart) bool {
	updated := pendingUserMessageFromDraft(draftID, parts)
	return s.mutatePendingUserDraft(draftID, func(old pendingUserMessage) (pendingUserMessage, bool) {
		old.Content, old.Parts = updated.Content, updated.Parts
		old.Revision++
		return old, true
	})
}

func (s *SubAgent) RemovePendingUserDraft(draftID string) bool {
	return s.mutatePendingUserDraft(draftID, func(input pendingUserMessage) (pendingUserMessage, bool) {
		return input, false
	})
}

func (s *SubAgent) mutatePendingUserDraft(draftID string, mutate func(pendingUserMessage) (pendingUserMessage, bool)) bool {
	if s == nil || strings.TrimSpace(draftID) == "" {
		return false
	}
	s.inputQueueMu.Lock()
	defer s.inputQueueMu.Unlock()
	if s.sessionExecutionPaused() {
		return false
	}

	queued := make([]pendingUserMessage, 0, len(s.inputCh)+len(s.inputOverflow))
	for {
		select {
		case input := <-s.inputCh:
			queued = append(queued, input)
		default:
			goto drained
		}
	}

drained:
	queued = append(queued, s.inputOverflow...)
	s.inputOverflow = nil
	found := false
	queuedBytes := 0
	for _, input := range queued {
		if !found && input.DraftID == draftID {
			updated, keep := mutate(input)
			input = updated
			found = true
			if !keep {
				continue
			}
		}
		queuedBytes += pendingUserMessageBytes(input)
		select {
		case s.inputCh <- input:
		default:
			s.inputOverflow = append(s.inputOverflow, input)
		}
	}
	s.inputQueueBytes = queuedBytes
	return found
}

func (s *SubAgent) enqueueUserMessage(input pendingUserMessage) bool {
	return s.enqueueUserMessageWithAdmission(input, false)
}

// InjectAdmittedInitialInput completes the durable registration of a worker
// whose creation was admitted before freeze, without starting model execution.
func (s *SubAgent) InjectAdmittedInitialInput(content string) bool {
	if s == nil || s.started.Load() {
		return false
	}
	return s.enqueueUserMessageWithAdmission(pendingUserMessage{Content: content}, true)
}

func (s *SubAgent) enqueueUserMessageWithAdmission(input pendingUserMessage, admitted bool) bool {
	if s == nil {
		return false
	}
	s.inputQueueMu.Lock()
	defer s.inputQueueMu.Unlock()
	if !admitted && s.sessionExecutionPaused() {
		return false
	}
	s.assignPauseInputIdentity(&input)
	mailboxID := pendingUserMailboxID(input)
	if mailboxID != "" {
		if _, accepted := s.acceptedMailboxIDs[mailboxID]; accepted {
			return true
		}
	}
	inputBytes := pendingUserMessageBytes(input)
	messageLimit, byteLimit := s.effectiveQueueLimits()
	if len(s.inputCh)+len(s.inputOverflow)+s.inputQueueReservedMessages >= messageLimit || s.inputQueueBytes+s.inputQueueReservedBytes+inputBytes > byteLimit {
		if s.parent != nil {
			s.parent.orchestrationMetrics.subAgentQueueRejected.Add(1)
		}
		return false
	}
	s.inputQueueBytes += inputBytes
	if len(s.inputOverflow) > 0 {
		s.inputOverflow = append(s.inputOverflow, input)
		s.markMailboxAcceptedLocked(mailboxID)
		s.signalWake()
		return true
	}
	select {
	case s.inputCh <- input:
		s.markMailboxAcceptedLocked(mailboxID)
		s.signalWake()
		return true
	case <-s.parentCtx.Done():
		s.inputQueueBytes -= inputBytes
		return false
	default:
		s.inputOverflow = append(s.inputOverflow, input)
		s.markMailboxAcceptedLocked(mailboxID)
		s.signalWake()
		return true
	}
}

type subAgentInputReservation struct {
	sub       *SubAgent
	input     pendingUserMessage
	bytes     int
	done      bool
	duplicate bool
}

func (s *SubAgent) reserveUserMessage(input pendingUserMessage) *subAgentInputReservation {
	if s == nil || s.rejectsNewTurns() {
		return nil
	}
	s.inputQueueMu.Lock()
	defer s.inputQueueMu.Unlock()
	if s.sessionExecutionPaused() {
		return nil
	}
	s.assignPauseInputIdentity(&input)
	if mailboxID := pendingUserMailboxID(input); mailboxID != "" {
		if _, accepted := s.acceptedMailboxIDs[mailboxID]; accepted {
			return &subAgentInputReservation{sub: s, duplicate: true}
		}
	}
	inputBytes := pendingUserMessageBytes(input)
	messageLimit, byteLimit := s.effectiveQueueLimits()
	if len(s.inputCh)+len(s.inputOverflow)+s.inputQueueReservedMessages >= messageLimit || s.inputQueueBytes+s.inputQueueReservedBytes+inputBytes > byteLimit {
		if s.parent != nil {
			s.parent.orchestrationMetrics.subAgentQueueRejected.Add(1)
		}
		return nil
	}
	s.inputQueueReservedMessages++
	s.inputQueueReservedBytes += inputBytes
	return &subAgentInputReservation{sub: s, input: input, bytes: inputBytes}
}

func (r *subAgentInputReservation) Commit() bool {
	if r == nil || r.sub == nil || r.done {
		return false
	}
	if r.duplicate {
		r.done = true
		return true
	}
	s := r.sub
	s.inputQueueMu.Lock()
	defer s.inputQueueMu.Unlock()
	r.done = true
	s.inputQueueReservedMessages--
	s.inputQueueReservedBytes -= r.bytes
	s.signalWake()
	if mailboxID := pendingUserMailboxID(r.input); mailboxID != "" {
		if _, accepted := s.acceptedMailboxIDs[mailboxID]; accepted {
			return true
		}
	}
	if s.parentCtx.Err() != nil {
		return false
	}
	// A reservation is taken while the task still accepts turns and committed
	// later. Refuse here as well: committing would enqueue the message and mark
	// its mailbox accepted on a task that can never read it, which both blocks
	// parking and hides the message from every later delivery attempt.
	if s.rejectsNewTurns() {
		return false
	}
	s.inputQueueBytes += r.bytes
	s.markMailboxAcceptedLocked(pendingUserMailboxID(r.input))
	if len(s.inputOverflow) > 0 {
		s.inputOverflow = append(s.inputOverflow, r.input)
		s.signalWake()
		return true
	}
	select {
	case s.inputCh <- r.input:
	default:
		s.inputOverflow = append(s.inputOverflow, r.input)
	}
	s.signalWake()
	return true
}

func (r *subAgentInputReservation) Cancel() {
	if r == nil || r.sub == nil || r.done {
		return
	}
	if r.duplicate {
		r.done = true
		return
	}
	s := r.sub
	s.inputQueueMu.Lock()
	defer s.inputQueueMu.Unlock()
	if r.done {
		return
	}
	r.done = true
	if s.inputQueueReservedMessages > 0 {
		s.inputQueueReservedMessages--
	}
	s.inputQueueReservedBytes -= r.bytes
	s.signalWake()
	if s.inputQueueReservedBytes < 0 {
		s.inputQueueReservedBytes = 0
	}
}

func (s *SubAgent) effectiveQueueLimits() (int, int) {
	messages := s.queueMessageLimit
	if messages <= 0 {
		messages = config.DefaultSubAgentQueueMessages
	}
	bytes := s.queueByteLimit
	if bytes <= 0 {
		bytes = config.DefaultSubAgentQueueBytes
	}
	return messages, bytes
}

func pendingUserMessageBytes(input pendingUserMessage) int {
	data, err := jsonx.Marshal(input)
	if err == nil {
		return len(data)
	}
	return len(input.Content)
}

func pendingUserMailboxID(input pendingUserMessage) string {
	if input.Mailbox == nil || input.Mailbox.MessageType != string(AgentMessageTypeResponse) {
		return ""
	}
	return strings.TrimSpace(input.Mailbox.MessageID)
}

func (s *SubAgent) markMailboxAcceptedLocked(messageID string) {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return
	}
	if s.acceptedMailboxIDs == nil {
		s.acceptedMailboxIDs = make(map[string]struct{})
	}
	s.acceptedMailboxIDs[messageID] = struct{}{}
}

func (s *SubAgent) hasAcceptedMailbox(messageID string) bool {
	if s == nil {
		return false
	}
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return false
	}
	s.inputQueueMu.Lock()
	_, accepted := s.acceptedMailboxIDs[messageID]
	s.inputQueueMu.Unlock()
	return accepted
}

func messageQueueBytes(msg message.Message) int {
	data, err := jsonx.Marshal(msg)
	if err == nil {
		return len(data)
	}
	return len(msg.Content)
}

func (s *SubAgent) accountDequeuedUserMessage(input pendingUserMessage) {
	s.inputQueueMu.Lock()
	s.inputQueueBytes -= pendingUserMessageBytes(input)
	if s.inputQueueBytes < 0 {
		s.inputQueueBytes = 0
	}
	s.inputQueueMu.Unlock()
}

func (s *SubAgent) accountDequeuedContextAppend(msg message.Message) {
	s.ctxAppendQueueMu.Lock()
	s.ctxAppendBytes -= messageQueueBytes(msg)
	if s.ctxAppendBytes < 0 {
		s.ctxAppendBytes = 0
	}
	s.ctxAppendQueueMu.Unlock()
	s.inputQueueMu.Lock()
	delete(s.pauseContextSequences, msg.InputID)
	s.inputQueueMu.Unlock()
}

func (s *SubAgent) signalWake() {
	if s == nil || s.wakeCh == nil {
		return
	}
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

func (s *SubAgent) armStartupWatchdog() {
	if s == nil || s.startupTimeout <= 0 {
		return
	}
	seq := s.startupWatchdogSeq.Add(1)
	time.AfterFunc(s.startupTimeout, func() { s.checkStartupWatchdog(seq, false) })
}

func (s *SubAgent) checkStartupWatchdog(seq uint64, wakeRetried bool) {
	if s.parentCtx.Err() != nil || s.startupWatchdogSeq.Load() != seq || s.State() != SubAgentStateRunning {
		return
	}
	if s.hasActiveTurn() || s.llmRequestInFlight.Load() || !s.hasPendingUserInput() {
		return
	}
	if !wakeRetried {
		log.Warnf("SubAgent startup watchdog retrying wake agent=%v timeout=%v", s.instanceID, s.startupTimeout)
		s.signalWake()
		time.AfterFunc(s.startupTimeout, func() { s.checkStartupWatchdog(seq, true) })
		return
	}
	s.sendEvent(Event{
		Type:    EventAgentError,
		Payload: fmt.Errorf("SubAgent startup stalled after automatic wake retry: queued input was not consumed within %s", 2*s.startupTimeout),
	})
}

func (s *SubAgent) hasActiveTurn() bool {
	if s == nil {
		return false
	}
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	return s.turn != nil
}

func (s *SubAgent) hasPendingUserInput() bool {
	if s == nil {
		return false
	}
	s.inputQueueMu.Lock()
	defer s.inputQueueMu.Unlock()
	return len(s.inputCh) > 0 || len(s.inputOverflow) > 0 || s.inputQueueReservedMessages > 0
}

// discardPendingUserInput drops every queued user message and reports how many
// were dropped. It exists for the one case where the queue can no longer be
// consumed at all: a task that has already settled. Its runtime never starts
// another turn (canStartUserTurn requires Running), so leaving the queue in
// place would keep the worker unparkable — leaking its run loop and LLM client
// and pinning global idle to false — while the messages were never going to be
// read either way. The caller is responsible for telling the sender.
func (s *SubAgent) discardPendingUserInput() int {
	if s == nil {
		return 0
	}
	s.inputQueueMu.Lock()
	defer s.inputQueueMu.Unlock()
	return len(s.takePendingUserMessagesLocked())
}

// drainStoppedUserInput drops every message a stopped task can no longer read
// and reports how many were dropped. It differs from discardPendingUserInput in
// the mailbox contract: these messages were dropped by a cancel, not because the
// task had already settled and its owner was told so, so the acceptance mark is
// released too. A dropped message never reaches the transcript, so nothing will
// ever ack its mailbox; keeping the mark would make every later delivery of that
// message look like a duplicate and drop it for good.
func (s *SubAgent) drainStoppedUserInput() int {
	if s == nil {
		return 0
	}
	s.inputQueueMu.Lock()
	defer s.inputQueueMu.Unlock()
	dropped := s.takePendingUserMessagesLocked()
	for _, input := range dropped {
		if mailboxID := pendingUserMailboxID(input); mailboxID != "" {
			delete(s.acceptedMailboxIDs, mailboxID)
		}
	}
	return len(dropped)
}

func (s *SubAgent) removeInitialUserMessage() {
	if s == nil {
		return
	}
	s.inputQueueMu.Lock()
	defer s.inputQueueMu.Unlock()
	select {
	case input := <-s.inputCh:
		s.inputQueueBytes -= pendingUserMessageBytes(input)
		if s.inputQueueBytes < 0 {
			s.inputQueueBytes = 0
		}
		return
	default:
	}
	if len(s.inputOverflow) > 0 {
		s.inputQueueBytes -= pendingUserMessageBytes(s.inputOverflow[0])
		if s.inputQueueBytes < 0 {
			s.inputQueueBytes = 0
		}
		s.inputOverflow = s.inputOverflow[1:]
	}
}

// drainPendingToolFailureSets clears speculative stream tools and execution
// pending tools after a terminal error. emit is the union (for TUI); persist is
// execution-phase only (for JSONL — stream-only IDs are absent from assistant).
func (s *SubAgent) drainPendingToolFailureSets(err error) (emit []PendingToolCall, persist []PendingToolCall) {
	if s == nil || s.turn == nil {
		return nil, nil
	}
	// The acceptance result is already terminal; a terminal failure only drops
	// the pending checkpoint request.
	s.discardPendingModelDrivenCompactionOnTurn(s.turn)
	// Close admissions and collect every result that already finished before the
	// failure: a completed result outranks the synthetic failure, while an
	// admitted call without a result must report outcome_unknown.
	evidence := s.collectToolSettlement(s.turn)
	streaming := s.turn.drainStreamingToolCalls()
	failedExec := s.turn.cancelPendingToolCalls()
	merged := mergePendingToolCalls(streaming, failedExec)
	merged = s.turn.filterCompletedToolCalls(merged)
	synthetic, _ := s.settleInterruptedSubToolCalls(s.turn, evidence, merged, message.ToolStatusError, subModelDrivenSkipTurnFailed)
	if len(merged) == 0 {
		return nil, nil
	}
	pending := s.turn.PendingToolCalls.Load()
	if s.turn.activeToolBatchCancel != nil {
		s.turn.activeToolBatchCancel()
		s.turn.activeToolBatchCancel = nil
	}
	s.turn.PendingToolCalls.Store(0)
	s.turn.TotalToolCalls.Store(0)
	s.turn.toolExecutionBatches = nil
	s.turn.nextToolBatch = 0
	execSet := make(map[string]struct{}, len(failedExec))
	for _, call := range failedExec {
		execSet[call.CallID] = struct{}{}
	}
	persist = make([]PendingToolCall, 0, len(synthetic))
	for _, call := range synthetic {
		if _, ok := execSet[call.CallID]; ok {
			persist = append(persist, call)
		}
	}
	log.Warnf("SubAgent: failing pending tool calls after terminal error agent=%v turn_id=%v pending_tools=%v failed_tools=%v error=%v", s.instanceID, s.turn.ID, pending, len(synthetic), err)
	return synthetic, persist
}

func (s *SubAgent) persistInterruptedToolResults(calls []PendingToolCall, status message.ToolResultStatus, cause error) int {
	return persistInterruptedToolResultsInto(s.ctxMgr, calls, status, cause,
		func(dropped int) {
			log.Warnf("SubAgent: skipping synthetic tool persistence for call_ids absent from assistant history agent=%v dropped=%v", s.instanceID, dropped)
		},
		func(toolMsg message.Message) bool {
			if s.parent != nil {
				return s.notePersistenceEnqueue(s.parent.persistAsyncForEpoch(s.sessionEpoch, s.instanceID, toolMsg, func(err error) {
					if err != nil {
						s.notePersistenceFailure(err)
					}
				}))
			}
			if manager := s.recoveryManager(); manager != nil {
				if err := manager.PersistMessage(s.instanceID, toolMsg); err != nil {
					log.Warnf("SubAgent: failed to persist interrupted tool result agent=%v call_id=%v error=%v", s.instanceID, toolMsg.ToolCallID, err)
					return false
				}
			}
			return true
		},
	)
}

// CancelCurrentTurn cancels the SubAgent's active turn and persists synthetic
// terminal tool results for any pending calls so session restore shows them as
// cancelled instead of pending forever.
func (s *SubAgent) CancelCurrentTurn() bool {
	if s == nil {
		return false
	}
	select {
	case s.continueCh <- continueMsg{cancelCurrentTurn: true}:
		return true
	default:
		return false
	}
}

// GetMessages returns a thread-safe snapshot of the SubAgent's conversation
// history (for TUI display when the user tabs to this agent).
func (s *SubAgent) GetMessages() []message.Message {
	return s.ctxMgr.Snapshot()
}

// RestoreMessages loads a previously persisted message history into the
// SubAgent's context manager. Used during session restore to rebuild a
// SubAgent's conversation without replaying LLM calls.
func (s *SubAgent) RestoreMessages(msgs []message.Message) {
	if r := s.directoryInstructions.Swap(nil); r != nil {
		r.cancel()
	}
	s.directoryPreparation = nil
	s.ctxMgr.RestoreMessages(msgs)
	s.inputQueueMu.Lock()
	s.acceptedMailboxIDs = make(map[string]struct{})
	for _, msg := range msgs {
		if msg.Mailbox != nil && msg.Mailbox.MessageType == string(AgentMessageTypeResponse) {
			s.markMailboxAcceptedLocked(msg.Mailbox.MessageID)
		}
	}
	s.inputQueueMu.Unlock()
	s.restoreTaskToolChanges(msgs)
	s.restoreInvokedSkills(msgs)
}

// ContinueFromContext signals the SubAgent to re-run the LLM with its
// existing context without appending a new user message. Non-blocking.
func (s *SubAgent) ContinueFromContext() {
	s.continueWithContextAppends(false, false)
}

func (s *SubAgent) continueAfterTakeover() bool {
	select {
	case s.continueCh <- continueMsg{takeover: true}:
		return true
	default:
		return false
	}
}

func (s *SubAgent) continueWithContextAppends(drainContextAppends, restartStoppedTurn bool) {
	select {
	case s.continueCh <- continueMsg{drainContextAppends: drainContextAppends, restartStoppedTurn: restartStoppedTurn}:
	default: // already pending
	}
}

// handleContinue starts a new turn and calls LLM without appending a new
// user message. Runs on the SubAgent's event loop goroutine.
func (s *SubAgent) handleContinue(takeover bool) {
	if s.rejectsNewTurns() {
		return
	}
	var recoveryNote string
	if takeover {
		switch s.State() {
		case SubAgentStateIdle:
			// Rehydration installs an idle runtime, which the parent can park
			// between the model response and terminal tool settlement.
			summary := s.LastSummary()
			if !s.setStateFrom(SubAgentStateIdle, SubAgentStateRunning, summary) {
				return
			}
			s.parent.emitSubAgentReactivated(s, summary)
		case SubAgentStateRunning:
		default:
			return
		}
		if last, ok := lastConversationAssistant(s.ctxMgr); ok && len(last.ToolCalls) == 0 && last.NativeTools == nil {
			recoveryNote = subAgentTakeoverRecoveryInstruction(last)
		}
	}
	s.recoverTranscriptBeforeNextTurn()
	if err := s.prepareContextContinuation(takeover); err != nil {
		log.Warnf("SubAgent continue could not prepare transcript agent=%v error=%v", s.instanceID, err)
		s.notePersistenceFailure(err)
		s.sendEvent(Event{Type: EventAgentError, Payload: fmt.Errorf("prepare SubAgent continuation: %w", err)})
		return
	}
	s.consumeRestoredPauseInputs()
	s.drainQueuedContextAppendsForContinue()
	if recoveryNote != "" {
		s.appendPendingUserMessage(pendingUserMessage{Content: recoveryNote})
	}
	s.newTurn()
	s.continueLLMWithPendingUserMessages()
}

func (s *SubAgent) drainQueuedContextAppendsForContinue() {
	for {
		msg, ok := s.tryReceiveContextAppend()
		if !ok {
			break
		}
		s.appendContextOnly(msg)
		s.refillContextAppendChannelFromOverflow()
	}
}

// GetContextStats returns the context-usage level shown for this SubAgent and
// its usable input budget, mirroring the main agent's usage-only frame: the
// observed post-response baseline, the frozen estimate when the latest response
// missed usage, or 0 when unknown.
func (s *SubAgent) GetContextStats() (current, limit int) {
	return s.ctxMgr.EffectiveContextTokens(), s.ctxMgr.GetUsableCompactionBudget()
}

// UsageSnapshot returns the cumulative token usage this SubAgent has consumed.
// The context manager normalizes usage before it accumulates, so the snapshot
// needs no further adjustment. Bare-literal SubAgents in tests carry no context
// manager and report zero.
func (s *SubAgent) UsageSnapshot() AgentUsage {
	usage, _ := s.usageAndContextSnapshot()
	return usage
}

func (s *SubAgent) usageAndContextSnapshot() (AgentUsage, int) {
	if s == nil || s.ctxMgr == nil {
		return AgentUsage{}, 0
	}
	tokens, contextReading := s.ctxMgr.GetStatsAndContextReading()
	return AgentUsage{Tokens: tokens}, contextReading
}

// GetContextUsageState reports the observation state behind GetContextStats.
func (s *SubAgent) GetContextUsageState() ctxmgr.ContextUsageState {
	state := s.ctxMgr.ContextUsageState()
	if state == ctxmgr.ContextUsageUnknown || state == ctxmgr.ContextUsageRestored || state == ctxmgr.ContextUsageStale {
		return state
	}
	s.llmMu.RLock()
	observationModelRef := s.usageObservationModelRef
	client := s.llmClient
	s.llmMu.RUnlock()
	if client == nil {
		return ctxmgr.ContextUsageStale
	}
	runningModelRef := client.RunningModelRef()
	if runningModelRef == "" {
		runningModelRef = client.PrimaryModelRef()
	}
	if observationModelRef == "" || runningModelRef == "" || observationModelRef != runningModelRef {
		return ctxmgr.ContextUsageStale
	}
	return state
}

// GetContextMessageCount returns the number of messages in this agent's context (for sidebar).
func (s *SubAgent) GetContextMessageCount() int {
	return s.ctxMgr.MessageCount()
}

func (s *SubAgent) GetContextBytes() int {
	s.llmMu.RLock()
	toolDefs := append([]message.ToolDefinition(nil), s.frozenToolDefs...)
	s.llmMu.RUnlock()
	return s.ctxMgr.ContextPayloadBytes() + toolDefinitionBytes(toolDefs)
}

// GetResidentMemoryBreakdown attributes this agent's resident heap bytes to
// categories for diagnostics. Path-only attachments count zero here.
func (s *SubAgent) GetResidentMemoryBreakdown() ctxmgr.MessageBytes {
	if s == nil {
		return ctxmgr.MessageBytes{}
	}
	return s.ctxMgr.ResidentBytesBreakdown()
}

func (s *SubAgent) GetContextReductionStats() ContextReductionStats {
	if s == nil {
		return ContextReductionStats{}
	}
	s.reductionMu.RLock()
	defer s.reductionMu.RUnlock()
	return cloneContextReductionStats(s.reductionStats)
}
