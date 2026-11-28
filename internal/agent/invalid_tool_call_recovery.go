package agent

import (
	"context"
	"fmt"
	"strings"

	"github.com/keakon/chord/internal/llm"
)

// invalidToolCallRecoveryPrompt is a one-shot request overlay for a
// non-truncated response whose client tool calls were all rejected. Asking for
// a single call keeps the retry easy to validate and prevents the model from
// repeating the same all-or-nothing batch.
func invalidToolCallRecoveryPrompt(toolName string) string {
	toolName = strings.TrimSpace(toolName)
	if toolName == "" {
		return "The previous tool arguments were not accepted. Continue directly. If a tool is still needed, return exactly one tool call with a single complete JSON object for its arguments."
	}
	return fmt.Sprintf("The previous arguments for %q were not accepted. Continue directly. If a tool is still needed, return exactly one tool call with a single complete JSON object for its arguments.", toolName)
}

func invalidToolCallRetryToast(agentID string, attempt int) ToastEvent {
	return ToastEvent{AgentID: agentID, Level: "warn", Category: "invalid_tool_call_retry",
		Message: fmt.Sprintf("Invalid tool arguments; retrying with one call (%d/%d)", attempt, maxMalformedToolCalls-1)}
}

func malformedToolCallAbortReason(total, truncated, noValidCall int) string {
	other := total - truncated - noValidCall
	switch {
	case truncated == total:
		return fmt.Sprintf("the model produced malformed tool call arguments %d times in a row (output truncation)", total)
	case noValidCall == total:
		return fmt.Sprintf("the model returned no valid client tool call %d times in a row: every tool call had malformed or incomplete JSON arguments and was not accepted", total)
	default:
		var causes []string
		if truncated > 0 {
			causes = append(causes, fmt.Sprintf("%d with output truncation", truncated))
		}
		if noValidCall > 0 {
			causes = append(causes, fmt.Sprintf("%d with no valid client tool call", noValidCall))
		}
		if other > 0 {
			causes = append(causes, fmt.Sprintf("%d with other malformed arguments", other))
		}
		return fmt.Sprintf("the model produced malformed tool-call responses %d times in a row: %s", total, strings.Join(causes, ", "))
	}
}

// beginInvalidToolCallRetry retries a non-truncated response that produced no
// valid client tool call. It deliberately clears length-recovery state: the
// response was not truncated, so a length-recovery prompt and its resume state
// would misdiagnose the failure.
func (a *MainAgent) beginInvalidToolCallRetry(prompt string, turnID uint64, turnCtx context.Context) {
	a.emitToTUI(invalidToolCallRetryToast("", a.turn.MalformedCount))
	a.turn.InLengthRecovery = false
	a.turn.LengthRecoveryCount = 0
	a.turn.LastTruncatedToolName = ""
	a.clearPendingCompactionResume()
	a.pendingRecoveryPrompt = prompt
	a.applyMainLLMRequestTuningOverride(llm.RequestTuning{
		OpenAI: llm.OpenAITuning{ParallelToolCalls: new(false)},
	})
	a.discardSpeculativeStreamToolsAndClearToolTrace(a.turn, "args_invalid")
	a.mergePendingInputsForTurnContinuation()
	a.beginMainLLMAfterPreparation(turnCtx, turnID, "")
}

// beginInvalidToolCallRetry mirrors the main path for a SubAgent. The prompt is
// stored on the turn and consumed as a request-scoped overlay by the next
// request assembly so it never enters the durable transcript or a later turn.
func (s *SubAgent) beginInvalidToolCallRetry(prompt string) {
	if s.parent.shouldEmitSubAgentStreaming(s.instanceID) {
		s.parent.emitToTUI(invalidToolCallRetryToast(s.instanceID, s.turn.MalformedCount))
	}
	s.turn.pendingInvalidToolCallPrompt = prompt
	s.parent.discardSpeculativeStreamToolsAndClearToolTrace(s.turn, "args_invalid")
	s.continueLLMWithPendingUserMessages()
}

// takeInvalidToolCallPrompt consumes the one-shot correction overlay for this
// turn.
func (t *Turn) takeInvalidToolCallPrompt() string {
	prompt := t.pendingInvalidToolCallPrompt
	t.pendingInvalidToolCallPrompt = ""
	return prompt
}
