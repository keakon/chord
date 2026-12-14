package agent

import (
	"fmt"
	"strings"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
)

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

// handleUserMessage processes a new user message. When the agent is busy
// (turn != nil), the message is queued and processed later when the agent
// becomes idle (with any other queued messages in one batch). When idle,
// slash commands are handled immediately; otherwise a new turn is started.
func (a *MainAgent) handleUserMessage(evt Event) {
	requestID := ""
	inputID := ""
	var content string
	var parts []message.ContentPart
	acceptedOrder := int64(0)
	switch p := evt.Payload.(type) {
	case acceptedUserMessage:
		inputID = p.InputID
		requestID = p.RequestID
		content = p.Content
		parts = p.Parts
		acceptedOrder = p.AcceptedOrder
		a.markRawUserMessageDispatched(acceptedOrder)
	case string:
		content = p
	case []message.ContentPart:
		parts = p
		// Extract text parts for slash-command detection.
		for _, part := range parts {
			if part.Type == message.ContentPartText {
				content += part.Text
			}
		}
	default:
		log.Errorf("handleUserMessage: invalid payload type payload_type=%v", fmt.Sprintf("%T", evt.Payload))
		return
	}

	hasNonTextParts := false
	for _, part := range parts {
		if part.Type != message.ContentPartText {
			hasNonTextParts = true
			break
		}
	}
	if a.handleResponsesSteerControlCommand(content, requestID, hasNonTextParts) {
		return
	}
	steerPrompt, steerCommand := parseResponsesSteerCommand(content)
	steerTurn := false
	if steerCommand {
		if steerPrompt == "" || hasNonTextParts {
			a.emitInputResult(requestID, InputRejected, "usage: /steer <text>; steer accepts text only", 0)
			a.emitToTUI(ToastEvent{Message: "Use /steer <text> with text only", Level: "warn"})
			return
		}
		if a.turn != nil {
			if a.turn.ResponsesSteer == nil {
				a.emitInputResult(requestID, InputRejected, "steering was not selected before this response started", a.turn.ID)
				a.emitToTUI(ToastEvent{Message: "Steering must be selected with /steer <task> before the turn starts", Level: "warn"})
				return
			}
			a.startResponsesSteerSubmission(a.turn, steerPrompt, requestID)
			return
		}
		if a.sessionExecutionPaused() || a.delivery.inflight != nil || len(a.delivery.pending) > 0 || a.pendingUserDrainSuspended {
			a.emitInputResult(requestID, InputRejected, "steer mode requires an unpaused session with no queued input", 0)
			a.emitToTUI(ToastEvent{Message: "Cannot start a steer turn while input is queued or the session is paused", Level: "warn"})
			return
		}
		if a.currentRecoveryOwnership() == nil {
			a.emitInputResult(requestID, InputRejected, "steering requires durable session recovery", 0)
			a.emitToTUI(ToastEvent{Message: "Cannot start a steer turn without durable session recovery", Level: "warn"})
			return
		}
		a.llmMu.RLock()
		llmClient := a.llmClient
		a.llmMu.RUnlock()
		if llmClient == nil || !llmClient.ResponsesSteerEnabled() {
			const reason = "Responses steering is not verified for this endpoint, model, project and credential"
			a.emitInputResult(requestID, InputRejected, reason, 0)
			a.emitToTUI(ToastEvent{Message: reason, Level: "warn"})
			return
		}
		a.emitToTUI(ToastEvent{Message: "Steering selected. Once a write starts, this turn will not retry automatically.", Level: "info"})
		content = steerPrompt
		parts = nil
		steerTurn = true
	}

	log.Debugf("handling user message content_len=%v", len(content))
	if a.sessionExecutionPaused() && a.pause.restored && !IsTUILocalOnlySlashCommand(content) && !IsIdleOnlySlashCommand(content) {
		a.handleDeliveryOperation(&deliveryOperation{inputID: inputID, acceptedOrder: acceptedOrder, submit: &SubmitInput{OperationID: makeRequestID(), RequestID: requestID, Target: a.InputDeliveryTarget(), DeliveryPolicy: recovery.InputDeliveryNextRequest, Content: content, Parts: parts}})
		return
	}
	if a.handlePausedSessionInput(content, parts, inputID, requestID, acceptedOrder) {
		return
	}

	// /export, /models, /tier, and /compact are local-only: never queue or send to the model.
	// Pass busy = (a.turn != nil) so handlers skip setIdleAndDrainPending and
	// don't clobber the active turn while it's mid-retry.
	if a.handleLocalOnlySlashCommands(content, parts, a.turn != nil) {
		a.emitInputResult(requestID, InputHandled, "", 0)
		return
	}
	if a.handleQuestionUserCommand(content, requestID) {
		return
	}
	if !a.cancelCoversAcceptedOrder(acceptedOrder) {
		a.mailboxDeliveryPaused.Store(false)
	}
	if a.questions.paused {
		a.handleQuestionCommand(&questionCommand{operation: QuestionOperation{Operation: questionOpResume, OperationID: makeRequestID()}, ctx: a.parentCtx})
	}
	a.interruptQuestionWaits()

	a.explicitUserTurnCount.Add(1)
	a.sweepSubAgentLifecycle()

	trimmedContent := strings.TrimSpace(content)
	isMCPCommand := trimmedContent == "/mcp" || strings.HasPrefix(trimmedContent, "/mcp ")

	// A turn with no pending work can never consume queued input: settle it so
	// this message starts real work instead of queueing behind the stall.
	a.settleStalledTurn("user message")

	// A transcript whose publication is unresolved admits no new model work:
	// reject the message before it can be queued or committed to the stale
	// history. Local commands stay available because a session switch is one of
	// the recovery paths and clears the gate.
	if err := a.transcriptPublicationUncertain(); err != nil && !IsTUILocalOnlySlashCommand(content) && !IsIdleOnlySlashCommand(content) {
		a.emitInputResult(requestID, InputRejected, "session transcript must be restored before new work: "+err.Error(), 0)
		a.emitToTUI(ErrorEvent{Err: err})
		return
	}

	// When busy (turn != nil) or an MCP transition is in flight, queue the message;
	// it will be drained and sent in one batch when idle.
	if a.turn != nil || a.mcpTransitionActive.Load() {
		if a.turn != nil {
			if a.tryHandleBusySlashCommand(content) {
				a.emitInputResult(requestID, InputHandled, "", 0)
				return
			}
		}
		if a.mcpTransitionActive.Load() && isMCPCommand {
			a.emitInputResult(requestID, InputRejected, "MCP change already in progress", 0)
			a.emitToTUI(ToastEvent{Message: "MCP change already in progress", Level: "warn"})
			return
		}
		if !IsIdleOnlySlashCommand(strings.TrimSpace(content)) {
			a.handleDeliveryOperation(&deliveryOperation{userIntentApplied: true, inputID: inputID, acceptedOrder: acceptedOrder, submit: &SubmitInput{OperationID: makeRequestID(), RequestID: requestID, Target: a.InputDeliveryTarget(), DeliveryPolicy: recovery.InputDeliveryNextRequest, Content: content, Parts: parts}})
			return
		}
		a.pendingUserMessages = enqueuePendingUserMessage(a.pendingUserMessages, pendingUserMessage{
			InputID: inputID, RequestID: requestID,
			AcceptedOrder: acceptedOrder,
			Content:       content,
			Parts:         parts,
			FromUser:      true,
		})
		a.emitInputResult(requestID, InputQueued, "", 0)
		return
	}

	// Idle: session and compaction commands before starting a turn.
	if a.tryHandleSlashCommand(content) {
		a.emitInputResult(requestID, InputHandled, "", 0)
		return
	}

	// This message is the user's explicit re-engagement: restored inputs it
	// is queued behind may run now.
	a.releaseRestoredHold()
	if a.delivery.inflight != nil || len(a.delivery.pending) > 0 || a.delivery.persistenceError != nil || a.deliveryHasRunnableQueue() {
		a.handleDeliveryOperation(&deliveryOperation{userIntentApplied: true, inputID: inputID, acceptedOrder: acceptedOrder, submit: &SubmitInput{OperationID: makeRequestID(), RequestID: requestID, Target: a.InputDeliveryTarget(), DeliveryPolicy: recovery.InputDeliveryNextRequest, Content: content, Parts: parts}})
		return
	}
	// A parked queue waits for this action: enqueue the new message behind it and
	// dispatch the whole batch in arrival order instead of starting a turn with
	// only the new message.
	if a.pendingUserDrainSuspended {
		a.pendingUserMessages = enqueuePendingUserMessage(a.pendingUserMessages, pendingUserMessage{
			InputID: inputID, RequestID: requestID,
			AcceptedOrder: acceptedOrder,
			Content:       content,
			Parts:         parts,
			FromUser:      true,
		})
		a.resumePendingUserDrain()
		a.drainPendingUserMessages()
		a.emitInputResult(requestID, InputQueued, "", 0)
		return
	}

	// Start a new turn and call LLM.
	if err := a.transcriptPublicationUncertain(); err != nil {
		// The in-memory history may already disagree with main.jsonl, so no new
		// turn may build on it. A stalled turn from the failed apply is settled
		// first so the session is left idle instead of pretending to run.
		a.settleStalledTurn("transcript publication uncertain")
		a.emitInputResult(requestID, InputRejected, "session transcript must be restored before new work: "+err.Error(), 0)
		a.emitToTUI(ErrorEvent{Err: err})
		return
	}
	a.tryRecoverPersistenceBeforeTurn()
	a.stageNextSubAgentMailboxBatch()
	a.newTurn(a.newDeliveryWork(recovery.DeliveryWorkUser))
	if steerTurn {
		a.turn.ResponsesSteer = a.newResponsesSteerSession(a.turn)
	}
	a.turn.originAcceptedOrder = acceptedOrder
	turnID := a.turn.ID
	turnCtx := a.turn.Ctx

	outC, outP := a.expandSlashCommandForModel(content, parts)
	outC, outP = a.filterUnsupportedParts(outC, outP)
	userMsg := message.Message{
		InputID:        inputID,
		InputRequestID: requestID,
		Role:           message.RoleUser,
		Content:        outC,
		Parts:          outP,
	}
	a.recordCommittedUserMessage(userMsg)
	a.stageSessionInput(pendingUserMessage{InputID: inputID, RequestID: requestID, AcceptedOrder: acceptedOrder, Content: outC, Parts: outP, FromUser: true})

	// A cancel request accepted before this message was dispatched keeps the
	// message but not the work: the turn exists, so the transcript and recovery
	// keep the usual shape of a cancelled turn, and the model is never called.
	if a.cancelCoversAcceptedOrder(acceptedOrder) {
		a.emitInputResult(requestID, InputRejected, "cancelled before model work started", turnID)
		log.Infof("accepted user message cancelled before its first request order=%v turn_id=%v", acceptedOrder, turnID)
		a.handleTurnCancelled(a.abortTurn(a.turn, true))
		return
	}

	a.emitInputResult(requestID, InputStarted, "", turnID)
	a.beginMainLLMAfterPreparation(turnCtx, turnID, "")
}

func (a *MainAgent) handleAppendContext(evt Event) {
	var msg message.Message
	switch p := evt.Payload.(type) {
	case message.Message:
		msg = p
	case string:
		msg = message.Message{Role: message.RoleUser, Content: p}
	default:
		return
	}
	if strings.TrimSpace(msg.Content) == "" && len(msg.Parts) == 0 {
		return
	}
	msg.Role = "user"
	msg = a.normalizeUserAttachments(msg)
	if nativeMessagesTurnPending(a.ctxMgr) {
		msg.Parts = cloneContentParts(msg.Parts)
		a.pendingNativeContextAppends = append(a.pendingNativeContextAppends, msg)
		return
	}
	a.ctxMgr.Append(msg)
	a.recordEvidenceFromMessage(msg)
	if a.recoveryManager() != nil {
		persistMsg := msg
		if strings.TrimSpace(persistMsg.Content) == "" {
			persistMsg.Content = message.UserPromptPlainText(msg)
		}
		a.persistAsync(identity.MainAgentID, persistMsg)
	}
}
