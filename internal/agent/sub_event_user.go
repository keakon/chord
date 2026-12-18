package agent

import (
	"strings"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
)

func (s *SubAgent) handleUserInput(input pendingUserMessage) {
	if s.rejectsNewTurns() {
		s.dropLateUserInput(input)
		return
	}
	if input.DrainContextAppends {
		s.drainContextAppendsBeforeTurn()
	}
	s.recoverTranscriptBeforeNextTurn()
	turn := s.newTurn()
	s.ownerReplyWake = input.Mailbox != nil && input.Mailbox.MessageType == string(AgentMessageTypeResponse)
	s.llmRequestInFlight.Store(true)
	s.consumeRestoredPauseInputs()
	s.appendPendingUserMessage(input)

	s.asyncCallLLMWithFlightMarked(turn)
}

// dropLateUserInput discards a message that reached the loop after the task
// stopped accepting turns (a stop request landed, or the runtime already
// settled). Starting a turn for it is exactly what ran a full LLM request 72
// seconds after the owner cancelled the task.
//
// The message never reaches the transcript, so nothing will ever ack its
// mailbox. Release the acceptance mark as well: leaving it set would make every
// later delivery of that message look like a duplicate and drop it for good,
// turning a cancelled turn into silent instruction loss.
func (s *SubAgent) dropLateUserInput(input pendingUserMessage) {
	if s == nil {
		return
	}
	if mailboxID := pendingUserMailboxID(input); mailboxID != "" {
		s.inputQueueMu.Lock()
		delete(s.acceptedMailboxIDs, mailboxID)
		s.inputQueueMu.Unlock()
	}
	log.Warnf("SubAgent dropped queued input that arrived after the task stopped accepting turns agent=%v task_id=%v state=%v mailbox_id=%v", s.instanceID, s.taskID, s.State(), pendingUserMailboxID(input))
}

func (s *SubAgent) appendPendingUserMessage(input pendingUserMessage) {

	// A message from the owner/user is real progress: the next plain-text stop
	// starts a fresh idle-nudge budget. Internal recovery prompts deliberately
	// do not clear it.
	if input.FromUser || input.Mailbox != nil {
		s.resetIdleNudgeBudget()
	}
	content := pendingUserMessageText(input)
	msg := message.Message{InputID: input.InputID, InputRequestID: input.RequestID, Role: "user", Content: content, Mailbox: input.Mailbox, Kind: input.Kind}
	if input.InputID != "" {
		input.Stage = recovery.PendingInputStageTranscriptStaged
	}
	alreadyAppended := input.Stage == recovery.PendingInputStageTranscriptStaged && s.pauseInputAlreadyAppended(input.InputID)
	if len(input.Parts) > 0 {
		msg.Parts = cloneContentParts(input.Parts)
	}
	if alreadyAppended {
		if input.InputID != "" {
			s.stagedPauseInputs = append(s.stagedPauseInputs, clonePauseInput(input))
		}
		return
	}
	if input.ContextOnly {
		s.stagedPauseInputs = append(s.stagedPauseInputs, clonePauseInput(input))
		msg.MailboxAckID = input.MailboxAckID
		s.appendContextOnly(msg)
		return
	}
	msg.Content, msg.Parts = s.filterUnsupportedParts(msg.Content, msg.Parts)
	msg.Parts = s.normalizeUserAttachmentParts(msg.Parts)
	input.Parts = cloneContentParts(msg.Parts)
	if input.InputID != "" {
		s.stagedPauseInputs = append(s.stagedPauseInputs, clonePauseInput(input))
	}
	if input.Mailbox != nil && msg.Kind == "" {
		msg.Kind = message.KindSubAgentMailbox
	}
	messageIndex := s.ctxMgr.MessageCount()
	s.ctxMgr.Append(msg)
	if input.DraftID != "" {
		s.parent.emitToTUI(PendingDraftConsumedEvent{
			DraftID: input.DraftID,
			Parts:   messagePartsForTUI(msg),
			AgentID: s.instanceID,
		})
	} else if input.FromUser {
		s.parent.emitUserMessageCommitted(msg, messageIndex, s.instanceID)
	}

	s.persistMessageAsync(msg, "user message", func() {
		if ackID := strings.TrimSpace(input.MailboxAckID); ackID != "" {
			if err := s.parent.markSubAgentMailboxConsumed(ackID); err != nil {
				log.Warnf("SubAgent failed to persist mailbox consumption agent=%v message_id=%v error=%v", s.instanceID, ackID, err)
			}
		}
		if input.Mailbox != nil && strings.TrimSpace(input.Mailbox.MessageID) != "" && s.parent != nil {
			s.parent.emitToTUI(MailboxTranscriptAppendedEvent{Message: msg, TargetAgentID: s.instanceID, MessageIndex: messageIndex})
		}
	})

	// An explicit `/skill <name> [args]` load commits the pair right after the
	// worker's user message, so its next request carries the skill instructions.
	s.appendUserSkillInvocation(msg)
}

func (s *SubAgent) takePendingUserMessagesLocked() []pendingUserMessage {
	pending := make([]pendingUserMessage, 0, len(s.inputCh)+len(s.inputOverflow))
	dequeuedBytes := 0
	for {
		select {
		case input := <-s.inputCh:
			pending = append(pending, input)
			dequeuedBytes += pendingUserMessageBytes(input)
		default:
			pending = append(pending, s.inputOverflow...)
			for _, input := range s.inputOverflow {
				dequeuedBytes += pendingUserMessageBytes(input)
			}
			s.inputOverflow = nil
			s.inputQueueBytes -= dequeuedBytes
			if s.inputQueueBytes < 0 {
				s.inputQueueBytes = 0
			}
			return pending
		}
	}
}

func (s *SubAgent) appendPendingUserMessages(pending []pendingUserMessage) {
	for _, input := range pending {
		if input.DrainContextAppends {
			s.drainContextAppendsBeforeTurn()
		}
		s.appendPendingUserMessage(input)
	}
}

func (s *SubAgent) messagesForLLMContinuation() llmRequestInput {
	if s.sessionExecutionPaused() {
		return llmRequestInput{}
	}
	s.inputQueueMu.Lock()
	var pending []pendingUserMessage
	if !nativeMessagesTurnPending(s.ctxMgr) {
		pending = s.takePendingUserMessagesLocked()
	}
	s.llmRequestInFlight.Store(true)
	s.inputQueueMu.Unlock()
	s.appendPendingUserMessages(pending)
	return s.prepareContextForLLM(snapshotLLMRequest(s.ctxMgr))
}

func (s *SubAgent) continueLLMWithPendingUserMessages() {
	s.messagesForLLMContinuation()
	s.asyncCallLLMWithFlightMarked(s.turn)
}

func (s *SubAgent) continueLLMIfPendingUserMessages() bool {
	if s.sessionExecutionPaused() {
		return false
	}
	s.inputQueueMu.Lock()
	pending := s.takePendingUserMessagesLocked()
	if len(pending) == 0 {
		s.inputQueueMu.Unlock()
		return false
	}
	s.llmRequestInFlight.Store(true)
	s.inputQueueMu.Unlock()

	s.appendPendingUserMessages(pending)
	s.asyncCallLLMWithFlightMarked(s.turn)
	return true
}

func (s *SubAgent) takePendingUserMessagesForContinuation() []pendingUserMessage {
	if s.sessionExecutionPaused() {
		return nil
	}
	s.inputQueueMu.Lock()
	defer s.inputQueueMu.Unlock()

	pending := s.takePendingUserMessagesLocked()
	if len(pending) > 0 {
		s.llmRequestInFlight.Store(true)
	}
	return pending
}

// openToolBatchDefersContextAppends reports whether context-only appends must
// stay queued instead of being drained into ctxmgr. While the current turn has
// dispatched tool calls whose results have not been backfilled, appending a
// user message would place it between the assistant tool_calls message and the
// tool results that close the batch — a sequence strict chat APIs reject
// (OpenAI chat requires the tool results to follow their tool_calls message;
// Anthropic keys block ordering off the same pairing). The queue itself is the
// deferral buffer, so FIFO order is preserved and an ack still only fires once
// the append is really applied (and persisted) at the batch-closure boundary.
func (s *SubAgent) openToolBatchDefersContextAppends() bool {
	if s == nil {
		return false
	}
	if nativeMessagesTurnPending(s.ctxMgr) {
		return true
	}
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	return s.turn != nil && s.turn.PendingToolCalls.Load() > 0
}

func (s *SubAgent) drainContextAppendsBeforeTurn() {
	if s.sessionExecutionPaused() {
		return
	}
	if nativeMessagesTurnPending(s.ctxMgr) {
		return
	}
	for {
		s.refillContextAppendChannelFromOverflow()
		pending, ok := s.tryReceiveContextAppend()
		if !ok {
			return
		}
		s.appendContextOnly(pending)
	}
}

func (s *SubAgent) TryEnqueueContextAppend(msg message.Message) bool {
	if strings.TrimSpace(msg.Content) == "" && len(msg.Parts) == 0 {
		return true
	}
	msg.Role = "user"
	if err := s.parentCtx.Err(); err != nil {
		return false
	}
	s.ctxAppendQueueMu.Lock()
	defer s.ctxAppendQueueMu.Unlock()
	if s.pauseContextClosed {
		return false
	}
	s.inputQueueMu.Lock()
	input := pendingUserMessage{InputID: msg.InputID}
	s.assignPauseInputIdentity(&input)
	if input.AcceptedOrder == 0 {
		s.inputSequence++
		input.AcceptedOrder = s.inputSequence
	}
	msg.InputID = input.InputID
	if s.pauseContextSequences == nil {
		s.pauseContextSequences = make(map[string]int64)
	}
	s.pauseContextSequences[msg.InputID] = input.AcceptedOrder
	s.inputQueueMu.Unlock()
	msgBytes := messageQueueBytes(msg)
	messageLimit, byteLimit := s.effectiveQueueLimits()
	if len(s.ctxAppendCh)+len(s.ctxAppendOverflow) >= messageLimit || s.ctxAppendBytes+msgBytes > byteLimit {
		s.inputQueueMu.Lock()
		delete(s.pauseContextSequences, msg.InputID)
		s.inputQueueMu.Unlock()
		if s.parent != nil {
			s.parent.orchestrationMetrics.subAgentQueueRejected.Add(1)
		}
		return false
	}
	s.ctxAppendBytes += msgBytes
	if len(s.ctxAppendOverflow) > 0 {
		s.ctxAppendOverflow = append(s.ctxAppendOverflow, msg)
		return true
	}
	select {
	case s.ctxAppendCh <- msg:
		return true
	default:
		s.ctxAppendOverflow = append(s.ctxAppendOverflow, msg)
		return true
	}
}

func (s *SubAgent) appendContextOnly(msg message.Message) {
	if strings.TrimSpace(msg.Content) == "" && len(msg.Parts) == 0 {
		return
	}
	ackID := strings.TrimSpace(msg.MailboxAckID)
	msg.Role = "user"
	msg.Parts = s.normalizeUserAttachmentParts(msg.Parts)
	messageIndex := s.ctxMgr.MessageCount()
	s.ctxMgr.Append(msg)
	persistMsg := msg
	if strings.TrimSpace(persistMsg.Content) == "" {
		persistMsg.Content = message.UserPromptPlainText(msg)
	}
	s.persistMessageAsync(persistMsg, "context-append message", func() {
		if ackID != "" {
			if err := s.parent.markSubAgentMailboxConsumed(ackID); err != nil {
				log.Warnf("SubAgent failed to persist context mailbox consumption agent=%v message_id=%v error=%v", s.instanceID, ackID, err)
			}
		}
		if s.parent == nil {
			return
		}
		// A background result is rendered as a JOB RESULT card, not as a
		// SubAgent mailbox card, so its durable append reports itself through
		// the background-result event even though it carries mailbox metadata.
		if msg.Kind == message.KindBackgroundResult {
			s.parent.emitToTUI(BackgroundResultAppendedEvent{Message: msg, TargetAgentID: s.instanceID, MessageIndex: messageIndex})
			return
		}
		if msg.Mailbox != nil && strings.TrimSpace(msg.Mailbox.MessageID) != "" {
			s.parent.emitToTUI(MailboxTranscriptAppendedEvent{Message: msg, TargetAgentID: s.instanceID, MessageIndex: messageIndex})
		}
	})
}

func (s *SubAgent) normalizeUserAttachmentParts(parts []message.ContentPart) []message.ContentPart {
	if len(parts) == 0 {
		return parts
	}
	manager := s.recoveryManager()
	if manager == nil {
		return parts
	}
	normalized, err := manager.NormalizeAttachmentParts(parts)
	if err != nil {
		log.Warnf("SubAgent keeping inline attachment data agent=%v error=%v", s.instanceID, err)
		return parts
	}
	return normalized
}

func (s *SubAgent) filterUnsupportedParts(content string, parts []message.ContentPart) (string, []message.ContentPart) {
	if len(parts) == 0 {
		return content, parts
	}
	llmClient, modelName := s.llmSnapshot()
	if llmClient == nil {
		return content, parts
	}

	filtered, dropped := filterUserInputParts(content, parts, llmClient)
	if dropped.any() && s.unsupportedPartToast.first(modelName, toastCategoryInput, dropped.summary()) {
		s.parent.emitToTUI(ToastEvent{
			Level:   "warn",
			Message: "Input dropped (unsupported): " + dropped.summary(),
			AgentID: s.instanceID,
		})
	}
	return filtered.Content, filtered.Parts
}

func (s *SubAgent) toolResultParts(text string, images []message.ContentPart) []message.ContentPart {
	llmClient, modelName := s.llmSnapshot()
	// Binary parts always stay in the durable transcript; the request wire
	// strips modalities the resolved target cannot accept, so they survive a
	// later switch to a model that can see them. See MainAgent.toolResultParts.
	if dropped := unsupportedToolResultParts(images, llmClient); dropped.any() && s.unsupportedPartToast.first(modelName, toastCategoryToolResult, dropped.summary()) {
		s.parent.emitToTUI(ToastEvent{
			Level:   "warn",
			Message: "Tool-result attachments stay in the transcript but this model will not see them (unsupported): " + dropped.summary(),
			AgentID: s.instanceID,
		})
	}
	return toolResultParts(text, images)
}
