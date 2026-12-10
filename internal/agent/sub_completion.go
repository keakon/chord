package agent

import (
	"errors"
	"fmt"
	"strings"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

// finishCompletion is shared by every accepted Complete call, after any
// sibling tools settle. New input invalidates delivery before checking child
// joins.
func (s *SubAgent) finishCompletion(callID string, result *AgentResult) {
	if s.rejectsNewTurns() {
		// The task is settling (cancel or close requested) or already settled.
		// Accepting the completion here is what produced a successful Complete
		// and a `completed` notice for a task the owner had cancelled, so the
		// call is refused instead. The text must forbid a retry: the model sees
		// an error result and would otherwise keep calling Complete.
		reason := "the task is being stopped"
		if state := s.State(); isTerminalSubAgentState(state) {
			reason = "the task already ended as " + string(state)
		}
		s.appendCompleteToolResult(callID, "Completion rejected: "+reason+" and no longer accepts a completion; do not retry.", message.ToolStatusError)
		s.clearPendingCompleteIntent()
		return
	}
	if s.sessionExecutionPaused() && s.hasQueuedPauseInput() {
		// Accepted inputs stay queued for the target's first request.
		s.appendCompleteToolResult(callID, "Completion deferred: received new user input before completion.", message.ToolStatusSuccess)
		s.clearPendingCompleteIntent()
		return
	}
	if pending := s.takePendingUserMessagesForContinuation(); len(pending) > 0 {
		s.appendCompleteToolResult(callID, "Completion deferred: received new user input before completion.", message.ToolStatusSuccess)
		s.clearPendingCompleteIntent()
		s.drainContextAppendsBeforeTurn()
		s.appendPendingUserMessages(pending)
		s.asyncCallLLMWithFlightMarked(s.turn)
		return
	}
	if outstanding := s.parent.outstandingJoinChildTaskIDs(s.taskID); len(outstanding) > 0 {
		s.appendCompleteToolResult(callID, deferredCompleteResult(len(outstanding)), message.ToolStatusSuccess)
		s.setPendingCompleteIntent(result)
		s.enterWaitingDescendant(deferredCompleteResult(len(outstanding)))
		return
	}
	s.clearPendingCompleteIntent()
	result = s.enrichCompletionResult(result)
	if result.Envelope != nil && result.Envelope.BlockedReason != "" {
		s.clearCompletionRejection()
		s.appendCompleteToolResult(callID, "Task ended as blocked: "+result.Envelope.BlockedReason, message.ToolStatusError)
		s.sendEvent(Event{Type: EventAgentError, Payload: &blockedCompletionError{result: result}})
		return
	}
	s.clearCompletionRejection()
	s.appendCompleteToolResult(callID, result.Summary, message.ToolStatusSuccess)
	s.sendEvent(Event{Type: EventAgentDone, Payload: result})
}

func (s *SubAgent) hasQueuedPauseInput() bool {
	s.inputQueueMu.Lock()
	defer s.inputQueueMu.Unlock()
	return len(s.pauseInputs)+len(s.restoredPauseInputs)+len(s.inputCh)+len(s.inputOverflow)+s.inputQueueReservedMessages != 0
}

type blockedCompletionError struct {
	result *AgentResult
}

func (e *blockedCompletionError) Error() string {
	return "task blocked: " + e.result.Envelope.BlockedReason
}

// rejectInvalidCompleteArguments handles a Complete call the engine refused —
// malformed arguments, an empty summary, an artifact outside the session, an
// invalid typed result, or a result that violates the task's declared contract.
// Every repairable rejection first snapshots the complete submission and
// advances the durable per-attempt repair budget; only then is a correction
// request dispatched. Once the budget is spent the rejection is terminal: a
// rejected Complete is never degraded into a successful delivery.
//
// A result-store integrity failure is terminal without spending the repair
// budget, because a retry cannot repair the store.
func (s *SubAgent) rejectInvalidCompleteArguments(callID, submission string, originalAvailable bool, cause error) {
	if s == nil || s.turn == nil {
		return
	}
	if integrity, ok := errors.AsType[*ResultContractIntegrityError](cause); ok {
		s.failResultContractIntegrity(callID, integrity)
		return
	}
	if errors.Is(cause, tools.ErrResultStoreIO) {
		s.failResultStoreIO(callID, cause)
		return
	}
	violation, isContract := errors.AsType[*ResultContractViolationError](cause)
	// The snapshot, the pending record, the rejected tool result, and the
	// correction prompt all carry this exact reason. Trimming once here keeps a
	// recovered repair byte-identical to the live one.
	reason := strings.TrimSpace(cause.Error())
	_, repairAllowed, storeErr := s.prepareCompletionRejection(callID, submission, originalAvailable, isContract, reason)
	if storeErr != nil {
		if isContract {
			s.setResultContractFailure(violation.Diagnostics())
		}
		failure := fmt.Errorf("completion was rejected and the rejection could not be recorded (accepted=false): %w", errors.Join(cause, storeErr))
		s.appendCompleteToolResult(callID, "Completion rejected: "+failure.Error(), message.ToolStatusError)
		s.sendEvent(Event{Type: EventAgentError, Payload: failure})
		return
	}
	if repairAllowed {
		// The rejection result and the correction prompt must both be durable
		// before the next request can ask the model to fix the call. A crash in
		// that window is recovered from the pending record on rehydration.
		instruction := completionRepairInstruction(reason, isContract, s.completionRepairCountSnapshot())
		if err := s.appendCompletionRejectionRepair(callID, reason, instruction); err != nil {
			failure := fmt.Errorf("completion was rejected and the correction request could not be persisted (accepted=false): %w", errors.Join(cause, err))
			s.sendEvent(Event{Type: EventAgentError, Payload: failure})
			return
		}
		s.asyncCallLLMWithFlightMarked(s.turn)
		return
	}
	if isContract {
		s.setResultContractFailure(violation.Diagnostics())
	}
	s.appendCompleteToolResult(callID, "Completion rejected: "+cause.Error(), message.ToolStatusError)
	s.sendEvent(Event{Type: EventAgentError, Payload: fmt.Errorf("completion was rejected after %d repair requests and is not accepted: %w", maxCompleteRepairFollowUps, cause)})
}

// failResultStoreIO closes a completion whose typed result could not be
// persisted or read back. The store is outside the argument-repair loop: a
// different Complete payload cannot fix a disk/write failure, so this is
// terminal and does not spend the repair budget.
func (s *SubAgent) failResultStoreIO(callID string, cause error) {
	if s == nil || s.turn == nil {
		return
	}
	failure := fmt.Errorf("completion was rejected because the result store failed and retrying cannot repair it: %w", cause)
	s.appendCompleteToolResult(callID, "Completion rejected: "+failure.Error(), message.ToolStatusError)
	s.sendEvent(Event{Type: EventAgentError, Payload: failure})
}

// failResultContractIntegrity closes a task whose validated result_ref could not
// be read back. The store is outside the tool chain at that point, so a retry
// cannot repair anything and the contract budget is not spent.
func (s *SubAgent) failResultContractIntegrity(callID string, integrity *ResultContractIntegrityError) {
	if s == nil || s.turn == nil {
		return
	}
	s.setResultContractFailure(integrity.Diagnostics())
	s.appendCompleteToolResult(callID, "Completion rejected: "+integrity.Error(), message.ToolStatusError)
	s.sendEvent(Event{Type: EventAgentError, Payload: integrity})
}
