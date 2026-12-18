package agent

import (
	"fmt"
	"strings"

	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/message"
)

// prepareContextContinuation runs on the owning agent's event loop, before a
// new turn. A transferred request can leave an empty assistant message even
// without thinking blocks. The selected message can precede local facts,
// which must survive the durable rewrite.
func prepareContextContinuation(manager *ctxmgr.Manager, flush func(), rewrite func([]message.Message) error, takeover bool) error {
	messages := manager.Snapshot()
	index := message.LastConversationMessageIndex(messages)
	if index < 0 {
		return nil
	}
	last := messages[index]
	if last.Role != message.RoleAssistant || (!takeover && len(last.ThinkingBlocks) == 0) || strings.TrimSpace(last.Content) != "" ||
		len(last.ToolCalls) > 0 || len(last.Parts) > 0 || last.NativeTools != nil || last.Kind != "" {
		return nil
	}
	prefix := messages[:index]
	if len(last.Question) > 0 {
		prefix = append(prefix, message.Message{
			Role: message.RoleSystem, Kind: message.KindQuestionState,
			Question: last.Question, RequestBatch: last.RequestBatch,
		})
	}
	if flush != nil {
		flush()
	}
	return manager.ReplacePrefixAtomic(index+1, prefix, func(tail []message.Message) ([]message.Message, error) {
		remaining := make([]message.Message, 0, len(prefix)+len(tail))
		remaining = append(remaining, prefix...)
		remaining = append(remaining, tail...)
		if err := rewrite(remaining); err != nil {
			return nil, fmt.Errorf("rewrite continuation transcript: %w", err)
		}
		return remaining, nil
	})
}

func lastConversationAssistant(manager *ctxmgr.Manager) (message.Message, bool) {
	messages := manager.Snapshot()
	index := message.LastConversationMessageIndex(messages)
	if index < 0 || messages[index].Role != message.RoleAssistant {
		return message.Message{}, false
	}
	return messages[index], true
}

func (a *MainAgent) prepareContextContinuation(takeover bool) error {
	return prepareContextContinuation(a.ctxMgr, a.flushPersist, func(messages []message.Message) error {
		if a.questions.failed || a.questions.active != nil {
			return errQuestionHistoryRewriteUnsettled
		}
		if manager := a.recoveryManager(); manager != nil {
			persisted, err := manager.LoadMessages(identity.MainAgentID)
			if err != nil {
				return fmt.Errorf("load main transcript before continuation rewrite: %w", err)
			}
			if err := settleDroppedJobOutputReceipts(a.sessionDir, "", false, persisted, messages); err != nil {
				return err
			}
			if err := manager.RewriteLog(identity.MainAgentID, messages); err != nil {
				return err
			}
			confirmRetainedJobOutputReceipts(a.sessionDir, "", false, messages)
		}
		return nil
	}, takeover)
}

func (a *MainAgent) prepareTakeoverContinuation() {
	last, hasAssistant := lastConversationAssistant(a.ctxMgr)
	if !hasAssistant || len(last.ToolCalls) != 0 || last.NativeTools != nil {
		return
	}
	switch last.StopReason {
	case "interrupted", "max_tokens", "length", "MAX_TOKENS":
		if strings.TrimSpace(last.Content) != "" {
			a.prepareStreamContinuation()
		}
	case "tool_calls", "tool_use":
		a.pendingRecoveryPrompt = invalidToolCallRecoveryPrompt("")
	default:
		// A provider can report a normal stop even if its tool calls were
		// discarded. Don't infer malformed arguments from that stop reason.
		if a.pendingRecoveryPrompt == "" && !a.llmClient.AllPoolTargetsSupportAssistantPrefillContinuation() {
			a.pendingRecoveryPrompt = "Continue the active task from the conversation above without repeating completed work."
		}
	}
}

func (s *SubAgent) prepareContextContinuation(takeover bool) error {
	var flush func()
	if s.parent != nil {
		flush = s.parent.flushPersist
	}
	return prepareContextContinuation(s.ctxMgr, flush, func(messages []message.Message) error {
		if manager := s.recoveryManager(); manager != nil {
			persisted, err := subAgentDurableHistoryForRewrite(s, manager)
			if err != nil {
				return fmt.Errorf("load SubAgent transcript before continuation rewrite: %w", err)
			}
			if err := settleDroppedJobOutputReceipts(s.sessionDir, s.taskID, true, persisted, messages); err != nil {
				return err
			}
			if err := manager.RewriteLog(s.instanceID, messages); err != nil {
				return err
			}
			confirmRetainedJobOutputReceipts(s.sessionDir, s.taskID, true, messages)
		}
		return nil
	}, takeover)
}
