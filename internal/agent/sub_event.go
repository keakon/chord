package agent

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/message"
)

// runLoop is the SubAgent's event loop. It runs in an independent goroutine.
// All state modifications happen in this single thread; user messages arrive
// via the inputCh channel.
func (s *SubAgent) runLoop() {
	log.Debugf("SubAgent event loop started instance=%v task_id=%v agent_def=%v", s.instanceID, s.taskID, s.agentDefName)
	defer func() {
		s.directoryInstructions.Load().clearTurnDiscovery()
		// Stop the silence watchdog before joining request goroutines: an
		// aborted-but-still-exiting request goroutine may still signal wake.
		s.stopLLMSilenceTimer()
		// Join any in-flight LLM-request goroutine before signalling done. The
		// loop below returns as soon as parentCtx is cancelled, but a request
		// goroutine unblocking concurrently still performs post-call synchronous
		// writes (usage ledger, hooks) into the session directory. Closing done
		// first would let shutdown return while those writes are in progress,
		// racing session-directory removal. Every Add originates from this
		// goroutine, whose body has returned by the time this defer runs, so no
		// Add can race this Wait.
		s.llmWG.Wait()
		s.doneOnce.Do(func() { close(s.done) })
		log.Debugf("SubAgent event loop stopped instance=%v", s.instanceID)
	}()

	for {
		if s.pauseStopped {
			return
		}
		var turnDone <-chan struct{}
		if s.turn != nil {
			if s.turn.Ctx.Err() != nil {
				s.directoryInstructions.Load().clearTurnDiscovery()
			} else {
				turnDone = s.turn.Ctx.Done()
			}
		}
		s.trySessionPauseCaptures()
		// A stop request makes every queued message unreadable, and a non-empty
		// queue keeps canPark false forever. Re-drain here as well: turn.Cancel
		// wakes this loop synchronously, but the select that was already armed
		// can consume one message before the drain that the stopper ran.
		if s.isStopping() {
			s.drainStoppedUserInput()
		}
		s.refillInputChannelFromOverflow()
		s.refillContextAppendChannelFromOverflow()
		// Issue a queued silence-recovery request as soon as the aborted
		// request goroutine releases the in-flight gate. Bound the wait by the
		// watchdog grace window below in case the goroutine ignores
		// cancellation entirely.
		if !s.sessionExecutionPaused() && s.pendingLLMSilenceRecovery != "" {
			if s.parentCtx.Err() != nil {
				s.pendingLLMSilenceRecovery = ""
				s.llmSilenceEscalatedAt = time.Time{}
			} else if !s.isStopping() && !s.llmRequestInFlight.Load() && s.State() == SubAgentStateRunning && s.turn != nil {
				s.issueLLMSilenceRecovery()
				continue
			}
		}
		if s.handleLLMSilenceIfDue() {
			// A silent request was escalated (bounded recovery is pending) or
			// abandoned with a terminal error. Re-evaluate from the top so a
			// freed in-flight gate issues the recovery request immediately.
			continue
		}
		// Context appends must not be applied while an open tool batch still
		// has results outstanding (see openToolBatchDefersContextAppends): the
		// appended user message would land between the assistant tool_calls
		// message and the tool results that close the batch. They stay queued
		// and are drained once the batch closes.
		if !s.sessionExecutionPaused() && !s.openToolBatchDefersContextAppends() {
			if msg, ok := s.tryReceiveContextAppend(); ok {
				s.appendContextOnly(msg)
				continue
			}
		}
		if s.canStartUserTurn() {
			if input, ok := s.tryReceiveUserInput(); ok {
				s.handleUserInput(input)
				continue
			}
		}
		if s.tryHandleContinueSignal() {
			continue
		}
		if s.tryHandlePendingContinue() {
			continue
		}
		if result, ok := s.dequeuePromotedToolResult(); ok {
			s.handleToolResult(result)
			continue
		}

		var inputCh <-chan pendingUserMessage
		if s.canStartUserTurn() {
			inputCh = s.inputCh
		}
		var ctxAppendCh <-chan message.Message
		if !s.sessionExecutionPaused() && !s.openToolBatchDefersContextAppends() {
			ctxAppendCh = s.ctxAppendCh
		}
		// Arm the in-flight LLM silence watchdog for the current deadline; the
		// case below fires when the request stays silent past its budget.
		var silenceCh <-chan time.Time
		if deadline, armed := s.llmSilenceWatchdogDeadline(); armed {
			if d := time.Until(deadline); d > 0 {
				s.armLLMSilenceTimer(d)
				silenceCh = s.llmSilenceTimer.C
			} else {
				// Deadline crossed between the top-of-loop check and arming;
				// loop again so handleLLMSilenceIfDue escalates it.
				s.stopLLMSilenceTimer()
				continue
			}
		} else {
			s.stopLLMSilenceTimer()
		}

		select {
		case evt := <-s.skillPublishCh:
			s.handleSkillDiscoveryPublish(evt)
		case input := <-inputCh:
			s.accountDequeuedUserMessage(input)
			s.handleUserInput(input)
			s.refillInputChannelFromOverflow()

		case msg := <-ctxAppendCh:
			s.accountDequeuedContextAppend(msg)
			s.appendContextOnly(msg)
			s.refillContextAppendChannelFromOverflow()

		case msg := <-s.continueCh:
			s.handleContinueSignal(msg)

		case <-s.wakeCh:
			// State transitions and queue producers use wakeCh to make this
			// select rebuild state-gated channels such as inputCh.

		case <-turnDone:
			// Clear discovery on the owner even when cancellation produces no
			// LLM or tool result. The next iteration disables this closed case.

		case prepared := <-s.directoryPreparedCh:
			s.handleDirectoryInstructionsPrepared(prepared)
		case result := <-s.llmCh:
			if s.pendingLLMSilenceRecovery != "" || (s.llmSilenceAbandonedTurnID != 0 && result.turnID == s.llmSilenceAbandonedTurnID) {
				// A result posted by a request this loop already aborted for
				// silence (for example the provider surfaced the cancellation
				// as an error). Drop it: the pending bounded recovery or the
				// terminal failure owns the outcome, and handling this late
				// result would double-recover or double-fail.
				s.finishLLMRequest()
				continue
			}
			s.finishLLMRequest()
			s.handleLLMResponse(result)
			if s.canStartUserTurn() {
				s.refillInputChannelFromOverflow()
			}

		case result := <-s.toolCh:
			s.handleToolResult(result)

		case <-silenceCh:
			s.stopLLMSilenceTimer()
			s.handleLLMSilenceIfDue()

		case <-s.parentCtx.Done():
			s.stopLLMSilenceTimer()
			if s.turn != nil {
				s.discardPendingModelDrivenCompactionOnTurn(s.turn)
				evidence := s.collectToolSettlement(s.turn)
				cancelledExec := s.turn.cancelPendingToolCalls()
				cancelledStream := s.turn.drainStreamingToolCalls()
				merged := mergePendingToolCalls(cancelledExec, cancelledStream)
				merged = s.turn.filterCompletedToolCalls(merged)
				synthetic, _ := s.settleInterruptedSubToolCalls(s.turn, evidence, merged, message.ToolStatusCancelled, subModelDrivenSkipTurnEnded)
				if len(synthetic) > 0 {
					persistedResults := finalizeInterruptedToolCalls(s.ctxMgr, s.parent.emitToTUI, s.persistInterruptedToolResults, synthetic, message.ToolStatusCancelled, context.Canceled)
					if persistedResults > 0 {
						log.Debugf("SubAgent: persisted interrupted tool-call results during shutdown agent=%v count=%v", s.instanceID, persistedResults)
					}
					s.parent.emitActivity(s.instanceID, ActivityIdle, "")
				}
			}
			return
		}
	}
}

// ---------------------------------------------------------------------------
// In-flight LLM silence watchdog
// ---------------------------------------------------------------------------

// llmSilenceWatchdogDeadline returns the next instant the silence watchdog
// must fire, or (time.Time{}, false) when nothing is being watched. While a
// request is in flight the deadline trails the last real activity (request
// start, stream delta, response handling); once a recovery is pending it
// bounds the wait for the aborted request goroutine to release the in-flight
// gate, so a provider that ignores context cancellation still terminates.
func (s *SubAgent) llmSilenceWatchdogDeadline() (time.Time, bool) {
	if s == nil || s.sessionExecutionPaused() || s.llmSilenceBudget <= 0 || s.parentCtx.Err() != nil {
		return time.Time{}, false
	}
	if s.pendingLLMSilenceRecovery != "" {
		return s.llmSilenceEscalatedAt.Add(s.llmSilenceBudget), true
	}
	if !s.llmRequestInFlight.Load() || s.turn == nil || s.State() != SubAgentStateRunning {
		return time.Time{}, false
	}
	lastActivity, attemptDeadline := s.llmAttemptActivity()
	deadline := lastActivity.Add(s.llmSilenceBudget)
	if attemptDeadline.After(lastActivity) {
		// Let the transport handle its own timeout and retry first, but keep
		// a bounded watchdog for a request that never returns after expiry.
		deadline = attemptDeadline.Add(s.llmSilenceBudget)
	}
	// A request sleeping out an API key cooldown is silent by design, and the
	// cooldown can legitimately outlast the silence budget. Push the deadline
	// past the reported recovery instant plus one budget: the extra budget
	// gives the request that resumes at the deadline the same grace window a
	// fresh request gets, instead of racing the watchdog the moment it wakes.
	if coolingUntil := s.llmCoolingWaitDeadline(); !coolingUntil.IsZero() {
		if extended := coolingUntil.Add(s.llmSilenceBudget); extended.After(deadline) {
			deadline = extended
		}
	}
	return deadline, true
}

// handleLLMSilenceIfDue escalates a wedged in-flight request when its silence
// deadline has already passed, and reports whether the loop must restart its
// evaluation so a queued recovery is issued the moment the gate clears.
func (s *SubAgent) handleLLMSilenceIfDue() bool {
	return s.handleLLMSilenceDeadline(time.Now())
}

// handleLLMSilenceDeadline runs when an in-flight request has produced nothing
// (no stream delta, no completion) for the full silence budget. It cancels the
// wedged request and either queues one bounded recovery attempt or abandons
// the turn with EventAgentError once the recovery budget is exhausted. It
// reports whether it changed state (so the caller re-evaluates the loop).
func (s *SubAgent) handleLLMSilenceDeadline(now time.Time) bool {
	deadline, armed := s.llmSilenceWatchdogDeadline()
	if !armed || now.Before(deadline) {
		return false
	}
	if s.pendingLLMSilenceRecovery != "" {
		if s.llmRequestInFlight.Load() {
			// The earlier escalation cancelled the turn, yet the request
			// goroutine never released the in-flight gate — it is ignoring
			// context cancellation. Recovering again cannot help; fail.
			s.failTurnForLLMSilence("request goroutine did not abort after cancellation within the silence budget")
		} else if s.State() != SubAgentStateRunning || s.turn == nil {
			s.pendingLLMSilenceRecovery = ""
			s.llmSilenceEscalatedAt = time.Time{}
		}
		// When the timer wins the select against the request-exit wake,
		// leave a runnable worker's recovery queued for the top of the loop.
		return true
	}
	if !s.llmRequestInFlight.Load() || s.State() != SubAgentStateRunning || s.turn == nil {
		return false
	}
	silentFor := now.Sub(s.StateChangedAt())
	if silentFor < s.llmSilenceBudget {
		// A delta or boundary arrived between arming and firing, so the
		// request is alive again; re-arm against the fresh deadline.
		return false
	}
	if s.turn.Ctx.Err() != nil {
		s.failTurnForLLMSilence("request goroutine did not abort after cancellation within the silence budget")
		return true
	}
	if s.llmSilenceRecoveries >= maxSubAgentLLMSilentRecoveries {
		s.failTurnForLLMSilence(fmt.Sprintf("no output within %s across %d recovery attempt(s)", s.llmSilenceBudget.Round(time.Second), s.llmSilenceRecoveries))
		return true
	}
	s.llmSilenceRecoveries++
	turn := s.turn
	log.Warnf("SubAgent LLM request silent agent=%v turn_id=%v silent_for=%v recovery=%v budget=%v", s.instanceID, turn.ID, silentFor.Round(time.Second), s.llmSilenceRecoveries, s.llmSilenceBudget)
	s.directoryInstructions.Load().clearTurnDiscovery()
	turn.Cancel()
	// Never drop text the request did manage to stream before stalling.
	s.preserveInterruptedPartial()
	s.pendingLLMSilenceRecovery = subAgentLLMSilenceRecoveryInstruction()
	s.llmSilenceEscalatedAt = time.Now()
	return true
}

// issueLLMSilenceRecovery starts one bounded recovery turn carrying the
// silence instruction once the aborted request goroutine has released the
// in-flight gate.
func (s *SubAgent) issueLLMSilenceRecovery() {
	instruction := s.pendingLLMSilenceRecovery
	s.pendingLLMSilenceRecovery = ""
	s.llmSilenceEscalatedAt = time.Time{}
	log.Infof("SubAgent issuing bounded recovery after silent LLM request agent=%v recovery=%v", s.instanceID, s.llmSilenceRecoveries)
	turn := s.newTurn()
	s.appendPendingUserMessage(pendingUserMessage{Content: instruction})
	s.llmRequestInFlight.Store(true)
	s.asyncCallLLMWithFlightMarked(turn)
}

// subAgentRecoveryNotePrefix marks runtime recovery instructions sent to a
// SubAgent. They are persisted as ordinary user messages and shown verbatim in
// the TUI, so they cannot use <system-reminder> tags; without the prefix they
// would read like an owner-agent or user message.
const subAgentRecoveryNotePrefix = "System note: "

// subAgentLLMSilenceRecoveryInstruction tells the model the previous request
// was abandoned after a silent timeout so it resumes the work instead of
// duplicating it.
func subAgentLLMSilenceRecoveryInstruction() string {
	return subAgentRecoveryNotePrefix + "the previous model request produced no output for an extended period and was abandoned. Re-check the current task state and continue the delegated work now, then finish coordination — `complete` when done, otherwise the route in your SubAgent Coordination section — instead of stopping after plain text."
}

// failTurnForLLMSilence abandons the silent request with a terminal
// EventAgentError, which the main agent surfaces as a risk alert to the
// worker's owner. Bounded, conservative: the worker is not killed here.
func (s *SubAgent) failTurnForLLMSilence(detail string) {
	if s == nil {
		return
	}
	log.Errorf("SubAgent abandoning silent LLM request agent=%v detail=%v", s.instanceID, detail)
	s.pendingLLMSilenceRecovery = ""
	s.llmSilenceEscalatedAt = time.Time{}
	if s.turn != nil {
		s.llmSilenceAbandonedTurnID = s.turn.ID
		s.directoryInstructions.Load().clearTurnDiscovery()
		s.turn.Cancel()
	}
	s.llmRequestInFlight.Store(false)
	s.llmSilenceRecoveries = 0
	s.sendEvent(Event{
		Type:    EventAgentError,
		Payload: fmt.Errorf("SubAgent %s: LLM request stalled silently (%s)", s.instanceID, detail),
	})
}

func (s *SubAgent) armLLMSilenceTimer(d time.Duration) {
	if d <= 0 {
		d = time.Nanosecond
	}
	if s.llmSilenceTimer == nil {
		s.llmSilenceTimer = time.NewTimer(d)
		return
	}
	if !s.llmSilenceTimer.Stop() {
		select {
		case <-s.llmSilenceTimer.C:
		default:
		}
	}
	s.llmSilenceTimer.Reset(d)
}

func (s *SubAgent) stopLLMSilenceTimer() {
	if s.llmSilenceTimer == nil {
		return
	}
	if !s.llmSilenceTimer.Stop() {
		select {
		case <-s.llmSilenceTimer.C:
		default:
		}
	}
}

func (s *SubAgent) finishLLMRequest() {
	if s == nil {
		return
	}
	s.llmRequestInFlight.Store(false)
	if s.pauseRequestStarted.Load() {
		s.stagedPauseInputs = nil
	}
	s.parent.sendEvent(Event{Type: EventSubAgentRequestBoundary, SourceID: s.instanceID})
}

func (s *SubAgent) canStartUserTurn() bool {
	if s == nil || s.sessionExecutionPaused() || s.rejectsNewTurns() ||
		s.State() != SubAgentStateRunning || s.llmRequestInFlight.Load() {
		return false
	}
	if s.turn == nil {
		return true
	}
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	return !s.turn.deliveryPending.Load() && s.turn.PendingToolCalls.Load() == 0 && s.turn.activeToolBatchCancel == nil
}

func (s *SubAgent) canPark() bool {
	if s == nil || s.llmRequestInFlight.Load() {
		return false
	}
	switch s.State() {
	case SubAgentStateIdle, SubAgentStateWaitingOwner, SubAgentStateWaitingDescendant, SubAgentStateWaitingJob, SubAgentStateCompleted, SubAgentStateFailed, SubAgentStateCancelled:
	default:
		return false
	}
	if len(s.inputCh) > 0 || len(s.ctxAppendCh) > 0 || len(s.llmCh) > 0 || len(s.toolCh) > 0 || len(s.continueCh) > 0 {
		return false
	}
	s.inputQueueMu.Lock()
	inputOverflow := len(s.inputOverflow)
	reservedInputs := s.inputQueueReservedMessages
	s.inputQueueMu.Unlock()
	s.ctxAppendQueueMu.Lock()
	contextOverflow := len(s.ctxAppendOverflow)
	s.ctxAppendQueueMu.Unlock()
	if inputOverflow > 0 || contextOverflow > 0 || reservedInputs > 0 {
		return false
	}
	return true
}

func (s *SubAgent) dequeuePromotedToolResult() (*toolResult, bool) {
	if s == nil || len(s.promotedToolQueue) == 0 {
		return nil, false
	}
	result := s.promotedToolQueue[0]
	s.promotedToolQueue[0] = nil
	s.promotedToolQueue = s.promotedToolQueue[1:]
	return result, true
}

func (s *SubAgent) refillInputChannelFromOverflow() {
	if s == nil {
		return
	}
	s.inputQueueMu.Lock()
	defer s.inputQueueMu.Unlock()
	for len(s.inputOverflow) > 0 {
		select {
		case s.inputCh <- s.inputOverflow[0]:
			s.inputOverflow = s.inputOverflow[1:]
		default:
			return
		}
	}
}

func (s *SubAgent) refillContextAppendChannelFromOverflow() {
	if s == nil {
		return
	}
	s.ctxAppendQueueMu.Lock()
	defer s.ctxAppendQueueMu.Unlock()
	for len(s.ctxAppendOverflow) > 0 {
		select {
		case s.ctxAppendCh <- s.ctxAppendOverflow[0]:
			s.ctxAppendOverflow = s.ctxAppendOverflow[1:]
		default:
			return
		}
	}
}

func (s *SubAgent) tryReceiveUserInput() (pendingUserMessage, bool) {
	if s == nil {
		return pendingUserMessage{}, false
	}
	select {
	case input := <-s.inputCh:
		s.accountDequeuedUserMessage(input)
		return input, true
	default:
		return pendingUserMessage{}, false
	}
}

func (s *SubAgent) tryReceiveContextAppend() (message.Message, bool) {
	if s == nil {
		return message.Message{}, false
	}
	select {
	case msg := <-s.ctxAppendCh:
		s.accountDequeuedContextAppend(msg)
		return msg, true
	default:
		return message.Message{}, false
	}
}

func (s *SubAgent) tryHandleContinueSignal() bool {
	if s == nil {
		return false
	}
	select {
	case msg := <-s.continueCh:
		s.handleContinueSignal(msg)
		return true
	default:
		return false
	}
}

func (s *SubAgent) handleContinueSignal(msg continueMsg) {
	if s.handleSessionPauseControl(msg) {
		return
	}
	if s.rejectsNewTurns() {
		// The signal is consumed here so continueCh empties out and the runtime
		// can park; honoring it would start a request on a settled task.
		s.pendingContinue = nil
		return
	}
	if msg.takeover && !slices.Contains(s.parent.takeoverTaskMarkers(), s.taskID) {
		return
	}
	if msg.cancelCurrentTurn {
		s.pendingContinue = nil
		s.cancelCurrentTurnFromLoop()
		return
	}
	if s.llmRequestInFlight.Load() || (s.turn != nil && s.turn.deliveryPending.Load()) {
		if msg.restartStoppedTurn {
			pending := msg
			s.pendingContinue = &pending
		}
		return
	}
	if s.turn == nil || msg.restartStoppedTurn {
		s.handleContinueMessage(msg)
	}
}

func (s *SubAgent) tryHandlePendingContinue() bool {
	if s.sessionExecutionPaused() || s.rejectsNewTurns() || s.pendingContinue == nil || s.llmRequestInFlight.Load() || (s.turn != nil && s.turn.deliveryPending.Load()) {
		return false
	}
	msg := *s.pendingContinue
	s.pendingContinue = nil
	s.handleContinueMessage(msg)
	return true
}

func (s *SubAgent) handleContinueMessage(msg continueMsg) {
	if msg.drainContextAppends {
		s.drainContextAppendsBeforeTurn()
	}
	s.handleContinue(msg.takeover)
}
