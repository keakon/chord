package agent

import (
	"fmt"

	"github.com/keakon/golog/log"
)

// maxSubAgentIdleNudges bounds how many times the harness reminds a worker that
// stopped without completing, blocking, or leaving any obligation to wait on.
// Exhaustion is not a task failure: the task is parked as idle and the owner
// gets a risk alert, so it can send the next step or cancel explicitly.
const maxSubAgentIdleNudges = 3

// agentMessageSubtypeIdleNudgesExhausted marks the owner-visible risk alert for
// a worker that stopped after every idle nudge was spent.
const agentMessageSubtypeIdleNudgesExhausted = "idle_nudges_exhausted"

func subAgentIdleNudgeInstruction(attempt int) string {
	return fmt.Sprintf(
		"%sno work is in flight and no background job or joined child is keeping this task open, but the delegated task is not complete. This is idle prompt %d of %d. Continue the task now: call `complete` with a concise summary if the work is done; otherwise use the blocker route in your SubAgent Coordination section, or make concrete progress with tools instead of stopping after plain text.",
		subAgentRecoveryNotePrefix, attempt, maxSubAgentIdleNudges,
	)
}

// enterIdleNudge handles a text-only stop that has no job, child, user message,
// or completion obligation to wait on. It injects a bounded continuation prompt
// and returns true; after the budget is spent it parks the task as idle and
// raises an owner risk alert instead of failing the task.
func (s *SubAgent) enterIdleNudge() bool {
	if s == nil || s.turn == nil {
		return false
	}
	if s.turn.SubAgentIdleNudgeCount >= maxSubAgentIdleNudges {
		s.exhaustIdleNudges()
		return true
	}
	s.turn.SubAgentIdleNudgeCount++
	s.parent.discardSpeculativeStreamToolsAndClearToolTrace(s.turn, "idle_nudge")
	s.appendPendingUserMessage(pendingUserMessage{Content: subAgentIdleNudgeInstruction(s.turn.SubAgentIdleNudgeCount)})
	s.asyncCallLLMWithFlightMarked(s.turn)
	return true
}

// resetIdleNudgeBudget marks real progress so a later plain-text stop starts a
// fresh nudge budget. Tool calls, owner/user messages, and delivered background
// results all land here; the nudge prompt itself must not.
func (s *SubAgent) resetIdleNudgeBudget() {
	if s == nil || s.turn == nil {
		return
	}
	s.turn.SubAgentIdleNudgeCount = 0
}

// exhaustIdleNudges asks the main loop to park this attempt without a terminal
// failure. The task record stays nonterminal (idle) so the owner can resume it,
// any background jobs it owns keep running, and the owner gets a risk alert
// rather than a failed-task notice.
func (s *SubAgent) exhaustIdleNudges() {
	if s == nil || s.parent == nil {
		return
	}
	reason := fmt.Sprintf("stopped without completing or reporting a blocker after %d idle prompts", maxSubAgentIdleNudges)
	log.Warnf("SubAgent idle nudge budget exhausted agent=%v task_id=%v", s.instanceID, s.taskID)
	s.sendEvent(Event{
		Type: EventSubAgentIdleNudgesExhausted,
		Payload: &SubAgentIdleNudgesExhaustedPayload{
			TaskID:     s.taskID,
			Attempt:    s.Attempt(),
			InstanceID: s.instanceID,
			TurnID:     s.turn.ID,
			Count:      s.turn.SubAgentIdleNudgeCount,
			Reason:     reason,
		},
	})
}

func (s *SubAgent) idleNudgeRiskAlert(reason string) *SubAgentMailboxMessage {
	ownerAgentID, ownerTaskID, _, _ := s.ownerSnapshot()
	payload := fmt.Sprintf(
		"SubAgent stopped without completing or reporting a blocker after %d idle prompts.\n- task_id: %s\n- agent_id: %s\n- state: idle (nonterminal)\n- background jobs: left running\n- required_action: send the worker its next step, or cancel the task explicitly. Do not treat it as completed or failed.",
		maxSubAgentIdleNudges, s.taskID, s.instanceID,
	)
	return &SubAgentMailboxMessage{
		AgentID:      s.instanceID,
		TaskID:       s.taskID,
		OwnerAgentID: ownerAgentID,
		OwnerTaskID:  ownerTaskID,
		Kind:         SubAgentMailboxKindRiskAlert,
		MessageType:  AgentMessageTypeNotice,
		Subtype:      agentMessageSubtypeIdleNudgesExhausted,
		Priority:     SubAgentMailboxPriorityInterrupt,
		Summary:      reason,
		Payload:      payload,
		RequiresAck:  false,
	}
}
