package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/executiongate"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/texttruncate"
	"github.com/keakon/chord/internal/tools"
)

func (s *SubAgent) handleLLMResponse(result *llmResult) {
	// Turn isolation: discard stale responses.
	if s.turn == nil || result.turnID != s.turn.ID {
		log.Debugf("SubAgent: discarding stale LLM response agent=%v result_turn=%v current_turn=%v", s.instanceID, result.turnID, s.currentTurnID())
		return
	}
	if result.modelRef == "" {
		if client, _ := s.llmSnapshot(); client != nil {
			result.modelRef = client.RunningModelRef()
			if result.modelRef == "" {
				result.modelRef = client.PrimaryModelRef()
			}
		}
	}
	// A completed request is real worker progress: refresh the heartbeat and
	// clear the silence-watchdog recovery tally so a healthy round trip never
	// counts against future watchdog budgets.
	s.markActivity()
	s.llmSilenceRecoveries = 0

	// The request that produced this result has ended. Realign the displayed
	// worker identity with the sticky cursor before any recovery restart: an
	// attempt that never emitted visible output must not keep defining it.
	s.syncRunningModelRefToCursorHead()
	s.invalidateContextUsageForModel(result.modelRef)
	if executiongate.IsPaused(result.err) {
		if result.resp == nil {
			s.preserveInterruptedPartial()
			return
		}
	}
	if result.err != nil && !executiongate.IsPaused(result.err) {
		// A failed request round that recovers and restarts in this turn is not
		// a completed job_list round; it breaks the run.
		s.turn.Efficiency.NoteJobListRound(nil, false, false)
		if llm.IsNativeToolError(result.err) {
			s.sendEvent(Event{Type: EventAgentError, Payload: result.err})
			return
		}
		if !llm.IsTerminalResponsesWebSocketError(result.err) && s.recoverFromContextLength(result.err) {
			return
		}
		if llm.IsRoutingInvalidated(result.err) {
			// Model routing changed mid-request (e.g. this sub-agent's model pool
			// was switched while the request was in flight). Abandon the stale
			// request and restart with the latest client instead of failing the
			// turn. Mirrors MainAgent.handleAgentError's routing-invalidated path.
			log.Infof("SubAgent routing invalidated during active turn; restarting request agent=%v turn_id=%v", s.instanceID, result.turnID)
			s.parent.discardSpeculativeStreamToolsAndClearToolTrace(s.turn, "routing_invalidated")
			// The restart can land on a different model or backend, and a
			// finalized reasoning item only replays to the one that produced
			// it. The partial text is provider-neutral and stays.
			s.turn.drainPartialResponsesOutput()
			s.continueLLMWithPendingUserMessages()
			return
		}
		if result.requestTimedOut {
			s.noteMissingContextUsageForModel(result.requestTimedOutModelRef)
		}
		if !llm.IsContextLengthExceeded(result.err) && s.recoverTransportResponse(s.interruptedRequestRecoveryInstruction(), result.err) {
			return
		}
		if isTransientSubAgentTransportError(result.err) {
			// Out of resume budget: the turn ends here, but the text the reply
			// already streamed still belongs in history rather than being
			// dropped on the floor. The condition matches the one that decides
			// a resume, so a given transport failure preserves the same way on
			// the last round as on the ones that resumed — a timeout used to
			// save its partial for three rounds and then discard the fourth.
			s.preserveInterruptedPartial()
		}
		s.sendEvent(Event{
			Type:    EventAgentError,
			Payload: result.err,
		})
		return
	}
	// A successful response contains the authoritative full content. Discard
	// the streaming accumulator so terminal recovery cannot append it twice.
	// The successful response also carries its own reasoning, so drop any
	// reasoning items the stream callback accumulated for this round.
	s.turn.drainPartialText()
	s.turn.drainPartialResponsesOutput()

	// Only the first model response after an owner reply can be a bare
	// restatement of the wait that reply already answered.
	firstResponseAfterOwnerReply := s.ownerReplyWake
	s.ownerReplyWake = false

	resp := result.resp
	turn := s.turn
	completeCalls := resp.ToolCalls
	jobListRoundSettled := false
	defer func() {
		if !jobListRoundSettled {
			turn.Efficiency.NoteJobListRound(completeCalls, false, false)
		}
	}()
	paused := s.sessionExecutionPaused()
	if orphans := countOrphanVariationSelectors(resp); len(orphans) > 0 {
		log.Warnf("SubAgent: orphan variation selectors in response (kept verbatim, report-only): agent=%v turn_id=%v fields=%v", s.instanceID, s.turn.ID, formatInvisibleCounts(orphans))
	}

	// --- Classify tool calls as valid or malformed ---
	var validCalls, malformedCalls []message.ToolCall
	malformedComplete := make(map[string]message.ToolCall)
	for _, tc := range resp.ToolCalls {
		if isMalformedToolCall(tc, s.tools) {
			// A malformed Complete is still a Complete attempt by the model. Keep
			// it in the finalized response (sanitized args) so its rejection has a
			// tool-call to pair with, and route it through the same durable repair
			// path as any other invalid Complete. The raw provider bytes, when the
			// parser captured them, travel in the in-memory-only RawArgs field.
			if tools.NormalizeName(tc.Name) == tools.NameComplete && strings.TrimSpace(tc.ID) != "" {
				malformedComplete[tc.ID] = tc
				validCalls = append(validCalls, tc)
				continue
			}
			malformedCalls = append(malformedCalls, tc)
		} else {
			validCalls = append(validCalls, tc)
		}
	}

	// --- Diagnostic logging (Fix 5) ---
	var responseErr error
	if resp.NativeTools != nil && len(malformedCalls) > 0 {
		resp.NativeTools.OutcomeUnknown = true
		responseErr = &llm.NativeToolError{Cause: fmt.Errorf("native response contains malformed client tool arguments; inspect the saved receipt")}
		if !paused {
			s.persistNativeFailure(resp.NativeTools)
			s.sendEvent(Event{Type: EventAgentError, Payload: responseErr})
			return
		}
		validCalls = nil
	}
	isTruncated := resp.StopReason == "max_tokens" || resp.StopReason == "length"
	malformedToolNames := make([]string, 0, len(malformedCalls))
	for _, tc := range malformedCalls {
		malformedToolNames = append(malformedToolNames, tc.Name)
	}
	if len(malformedCalls) > 0 {
		log.Warnf("SubAgent: malformed tool calls detected in LLM response agent=%v total_tool_calls=%v malformed_count=%v valid_count=%v stop_reason=%v last_input_tokens=%v", s.instanceID, len(resp.ToolCalls), len(malformedCalls), len(validCalls), resp.StopReason, s.ctxMgr.LastInputTokens())
	}

	// --- Break feedback loop (Fix 2) ---
	// If the response was truncated and has malformed calls, or if ALL calls
	// are malformed, discard the entire response and retry the LLM call.
	if !paused && len(malformedCalls) > 0 && (isTruncated || len(validCalls) == 0) {
		if resp.Content != "" {
			s.parent.emitToTUI(StreamTextCommitEvent{AgentID: s.instanceID, TurnID: result.turnID, RequestSeq: result.requestSeq})
		}
		s.turn.MalformedCount++
		if isTruncated {
			s.turn.malformedTruncatedCallCount++
		} else {
			s.turn.malformedNoValidCallCount++
		}

		if isTruncated {
			log.Warnf("SubAgent: LLM output truncated with malformed tool calls; discarding response and retrying agent=%v malformed_count=%v valid_count=%v consecutive_rounds=%v stop_reason=%v", s.instanceID, len(malformedCalls), len(validCalls), s.turn.MalformedCount, resp.StopReason)
		} else {
			log.Warnf("SubAgent: all tool calls malformed; discarding response and retrying agent=%v malformed_count=%v consecutive_rounds=%v", s.instanceID, len(malformedCalls), s.turn.MalformedCount)
		}

		// Abort if too many consecutive retries.
		if s.turn.MalformedCount >= maxMalformedToolCalls {
			log.Warnf("SubAgent: aborting turn due to repeated malformed tool call args agent=%v count=%v threshold=%v", s.instanceID, s.turn.MalformedCount, maxMalformedToolCalls)
			s.parent.discardSpeculativeStreamToolsAndClearToolTrace(s.turn, "args_invalid")
			err := fmt.Errorf(
				"SubAgent %s aborted: %s",
				s.instanceID, malformedToolCallAbortReason(s.turn.MalformedCount, s.turn.malformedTruncatedCallCount, s.turn.malformedNoValidCallCount),
			)
			s.sendEvent(Event{Type: EventAgentError, Payload: err})
			return
		}

		if !isTruncated {
			s.beginInvalidToolCallRetry(invalidToolCallRecoveryPrompt(firstToolName(malformedToolNames)))
			return
		}
		s.parent.discardSpeculativeStreamToolsAndClearToolTrace(s.turn, "args_invalid")
		// Retry without storing the malformed response.
		s.continueLLMWithPendingUserMessages()
		return
	}

	compatCfg := s.thinkingToolcallCompat()
	compatEnabled := compatCfg != nil && compatCfg.EnabledValue()
	driftDetected := responseErr == nil && compatEnabled &&
		resp.ThinkingToolcallMarkerHit &&
		len(validCalls) == 0 &&
		resp.StopReason == "stop"

	if driftDetected {
		parsed := parseThinkingToolcalls(resp.ReasoningContent)
		if len(parsed) > 0 {
			log.Warnf("SubAgent: thinking-toolcall format drift detected; parsed pseudo tool calls from reasoning agent=%v compat_thinking_toolcall_enabled=%v thinking_toolcall_marker_hit=%v parsed_tool_calls=%v", s.instanceID, compatEnabled, resp.ThinkingToolcallMarkerHit, len(parsed))
			validCalls = parsed
			completeCalls = parsed
			s.parent.discardSpeculativeStreamToolsAndClearToolTrace(s.turn, "provider_drift")

			// Emit ToolCallStartEvent for each parsed tool call to update the TUI.
			// Standard tool calls emit this during streaming; pseudo calls must
			// emit it now after parsing completes.
			for _, tc := range validCalls {
				s.parent.emitToTUI(ToolCallStartEvent{
					ID:       tc.ID,
					Name:     tc.Name,
					ArgsJSON: string(tc.Args),
					AgentID:  s.instanceID,
				})
			}
		} else {
			log.Warnf("SubAgent: thinking-toolcall format drift detected; could not parse pseudo tool calls, entering bounded terminal recovery agent=%v compat_thinking_toolcall_enabled=%v thinking_toolcall_marker_hit=%v", s.instanceID, compatEnabled, resp.ThinkingToolcallMarkerHit)
			// Debug: log the raw reasoning content for troubleshooting
			if resp.ReasoningContent != "" {
				reasoningLen := len(resp.ReasoningContent)
				preview := texttruncate.Runes(resp.ReasoningContent, 500, "...(truncated)")
				log.Debugf("SubAgent: unparseable reasoning content agent=%v reasoning_len=%v reasoning_preview=%v", s.instanceID, reasoningLen, preview)
			}
			s.sendEvent(Event{
				Type:    EventAgentLog,
				Payload: "SubAgent detected provider thinking pseudo tool-call drift but could not parse it; entering bounded terminal recovery.",
			})
		}
	}
	if len(validCalls) > maxToolCallsPerResponse {
		responseErr = fmt.Errorf("SubAgent %s received %d tool calls; maximum per response is %d", s.instanceID, len(validCalls), maxToolCallsPerResponse)
		log.Warnf("SubAgent: rejecting oversized tool-call response agent=%v count=%v limit=%v", s.instanceID, len(validCalls), maxToolCallsPerResponse)
		if s.parent != nil {
			s.parent.discardSpeculativeStreamToolsAndClearToolTrace(s.turn, "tool_call_limit")
		}
		if !paused {
			s.sendEvent(Event{Type: EventAgentError, Payload: responseErr})
			return
		}
		validCalls = nil
	}

	// Append assistant message to context with valid calls only.
	// Sanitize remaining calls as a safety net (no-op for valid calls).
	sanitizedCalls := sanitizeToolCallArgs(validCalls)
	thinkingBlocks := resp.ThinkingBlocks
	responsesOutput := resp.ResponsesOutput
	geminiParts := resp.GeminiParts
	reasoningContent := resp.ReasoningContent
	if !toolCallTrajectoriesEqual(resp.ToolCalls, validCalls) {
		thinkingBlocks = nil
		responsesOutput = nil
		geminiParts = nil
		reasoningContent = ""
		for i := range sanitizedCalls {
			sanitizedCalls[i].ThoughtSignature = ""
		}
	}
	if strings.TrimSpace(resp.Content) != "" || len(sanitizedCalls) > 0 || len(resp.ThinkingBlocks) > 0 || strings.TrimSpace(resp.ReasoningContent) != "" {
		log.Debugf("subagent finalize assistant payload agent=%v turn_id=%v final_content_len=%v tool_calls=%v thinking_blocks=%v stop_reason=%v", s.instanceID, s.turn.ID, len(resp.Content), len(sanitizedCalls), len(resp.ThinkingBlocks), resp.StopReason)
	}
	if strings.TrimSpace(resp.Content) == "" && len(sanitizedCalls) > 0 {
		log.Warnf("subagent finalized without assistant text agent=%v turn_id=%v tool_calls=%v thinking_blocks=%v stop_reason=%v", s.instanceID, s.turn.ID, len(sanitizedCalls), len(resp.ThinkingBlocks), resp.StopReason)
	}
	assistantMsg := message.Message{
		NativeTools:      resp.NativeTools,
		Role:             "assistant",
		FileLinkBaseDir:  s.effectiveToolBaseDir(),
		Content:          resp.Content,
		ThinkingBlocks:   thinkingBlocks,
		ResponsesOutput:  responsesOutput,
		GeminiParts:      geminiParts,
		ReasoningContent: reasoningContent,
		ToolCalls:        sanitizedCalls,
		StopReason:       resp.StopReason,
		Provenance:       subAssistantProvenance(s),
		Usage:            resp.Usage,
	}
	assistantMsg = s.recoveryManager().ExternalizeReplayPayloads(assistantMsg)
	s.ctxMgr.Append(assistantMsg)

	// Emit finalized assistant message event for control-plane consumers.
	ownerAgentID := s.OwnerAgentID()
	s.parent.emitToTUI(AssistantMessageEvent{FileLinkBaseDir: s.effectiveToolBaseDir(),
		AgentID:       s.instanceID,
		TaskID:        s.taskID,
		AgentType:     s.agentDefName,
		ParentAgentID: controlPlaneAgentID(ownerAgentID),
		Text:          resp.Content,
		ToolCalls:     len(sanitizedCalls),
	})

	persistBarrier, persistPending := s.persistMessageBarrier(assistantMsg, "assistant message")

	// Update token usage (does not auto-compact, but tracks stats).
	// Missing usage freezes one estimate when samples exist, else unknown.
	var usage message.TokenUsage
	if resp.Usage != nil {
		usage = *resp.Usage
	}
	s.updateContextUsageForModel(result.modelRef, usage)

	// Control tool results are as durable as regular tool intents: complete
	// and escalate may settle the task before any batch dispatcher is reached.
	if paused || len(sanitizedCalls) > 0 {
		if err := s.waitPersistBarrier(persistBarrier, persistPending); err != nil {
			s.failIntentBarrier(sanitizedCalls, err)
			return
		}
		s.turn.BarrierFailureRounds = 0
	}
	if responseErr != nil {
		s.parent.discardSpeculativeStreamToolsAndClearToolTrace(s.turn, "response_error")
		s.sendEvent(Event{Type: EventAgentError, Payload: responseErr})
		return
	}
	// ---------------------------------------------------------------
	// Complete/Escalate interception (on valid calls only)
	// ---------------------------------------------------------------
	// Complete is intercepted HERE, not in executeToolCall. It is an
	// internal control tool — SubAgent must always be able to call it.
	//
	// IMPORTANT: when Complete is co-returned with other tools, we
	// execute the other tools FIRST and defer EventAgentDone until they
	// all complete. This prevents the last batch of file edits from being
	// silently dropped.
	var taskCompleteCallID string
	var taskComplete *AgentResult
	// completeRejection carries a validation failure from the first Complete
	// call in this response. The failed call is reported to the model with a
	// "Completion rejected" tool result and a bounded, durable correction budget
	// (see rejectInvalidCompleteArguments) instead of failing the task outright.
	var completeRejection error
	var taskCompleteArgsJSON string
	var taskCompleteArgsOriginal bool
	var wakeMainCallID string
	var wakeMainReason string
	var wakeMainRequest *tools.AgentRequestPayload
	var wakeMainArgsJSON string
	// escalateFailure and escalateBlockedReason are the two terminal escalate
	// shapes; escalateRefusal is the repairable one (budget exhausted). All three
	// are resolved below, after the Complete/Escalate mix check.
	var escalateCallID string
	var escalateArgsJSON string
	var escalateFailure error
	var escalateBlockedReason string
	var escalateRefusal *escalationRefusal
	for _, tc := range validCalls {
		if tools.NormalizeName(tc.Name) == tools.NameComplete {
			var args struct {
				Summary              string              `json:"summary"`
				BlockedReason        string              `json:"blocked_reason,omitempty"`
				FilesChanged         []string            `json:"files_changed,omitempty"`
				RemainingLimitations []string            `json:"remaining_limitations,omitempty"`
				KnownRisks           []string            `json:"known_risks,omitempty"`
				FollowUpRecommended  []string            `json:"follow_up_recommended,omitempty"`
				Artifacts            []tools.ArtifactRef `json:"artifacts,omitempty"`
				ResultType           string              `json:"result_type,omitempty"`
				Result               json.RawMessage     `json:"result,omitzero"`
				ResultRef            *tools.ResultRef    `json:"result_ref,omitzero"`
			}
			taskCompleteArgsJSON = string(tc.Args)
			taskCompleteArgsOriginal = false
			if tc.RawArgs != "" {
				taskCompleteArgsJSON = tc.RawArgs
				taskCompleteArgsOriginal = true
			}
			if malformed, ok := malformedComplete[tc.ID]; ok {
				taskCompleteArgsJSON = malformed.RawArgs
				taskCompleteArgsOriginal = malformed.RawArgs != ""
				completeRejection = fmt.Errorf("invalid %s args: provider delivered malformed or incomplete JSON arguments", toolPromptName(tools.NameComplete))
				taskCompleteCallID = tc.ID
				break
			}
			if err := json.Unmarshal(tc.Args, &args); err != nil {
				completeRejection = fmt.Errorf("invalid %s args: %w", toolPromptName(tools.NameComplete), err)
				taskCompleteCallID = tc.ID
				break
			}
			if strings.TrimSpace(args.Summary) == "" {
				completeRejection = fmt.Errorf("invalid %s args: summary is required", toolPromptName(tools.NameComplete))
				taskCompleteCallID = tc.ID
				break
			}
			artifacts, err := tools.RegisterArtifactRefs(s.turn.Ctx, s.sessionDir, s.turn.requestArtifactIDs(), args.Artifacts)
			if err != nil {
				completeRejection = fmt.Errorf("invalid %s args: %w", toolPromptName(tools.NameComplete), err)
				taskCompleteCallID = tc.ID
				break
			}
			resultType, result, resultRef, err := validateCompleteTypedResult(s.turn.Ctx, s.sessionDir, s.turn.requestArtifactIDs(), args.ResultType, args.Result, args.ResultRef)
			if err != nil {
				completeRejection = fmt.Errorf("invalid %s args: %w", toolPromptName(tools.NameComplete), err)
				taskCompleteCallID = tc.ID
				// A declared result contract makes the typed-result group the
				// deliverable itself, so the same missing-group shape is a
				// contract violation rather than optional metadata.
				if _, ok := errors.AsType[typedResultPairingError](err); ok {
					if contractErr := s.missingResultContractError(); contractErr != nil && strings.TrimSpace(args.BlockedReason) == "" {
						completeRejection = contractErr
						break
					}
				}
				break
			}
			taskCompleteCallID = tc.ID
			if strings.TrimSpace(args.BlockedReason) == "" {
				if contractErr := s.validateDeliveredResultAgainstContract(result, resultRef); contractErr != nil {
					completeRejection = contractErr
					break
				}
			}
			taskComplete = &AgentResult{
				Summary: strings.TrimSpace(args.Summary),
				Envelope: normalizeCompletionEnvelope(&CompletionEnvelope{
					Summary:              args.Summary,
					BlockedReason:        args.BlockedReason,
					ReportedFilesChanged: args.FilesChanged,
					RemainingLimitations: args.RemainingLimitations,
					KnownRisks:           args.KnownRisks,
					FollowUpRecommended:  args.FollowUpRecommended,
					Artifacts:            artifacts,
					ResultType:           resultType,
					Result:               result,
					ResultRef:            resultRef,
				}),
			}
			break
		}
	}
	for _, tc := range validCalls {
		if tools.NormalizeName(tc.Name) != tools.NameEscalate {
			continue
		}
		escalateCallID = tc.ID
		escalateArgsJSON = string(tc.Args)
		var args tools.AgentRequestPayload
		if err := json.Unmarshal(tc.Args, &args); err != nil {
			escalateFailure = fmt.Errorf("invalid %s args: %w", toolPromptName(tools.NameEscalate), err)
			break
		}
		if err := args.Validate(); err != nil {
			escalateFailure = fmt.Errorf("invalid %s args: %w", toolPromptName(tools.NameEscalate), err)
			break
		}
		if strings.TrimSpace(args.Kind) == tools.EscalateKindBlocked {
			escalateBlockedReason = args.Reason
			break
		}
		// A needs_repair escalation parks the worker until its owner answers, so a
		// worker looping on the same unanswered blocker re-enters waiting_owner and
		// resets the very timers that would expire it. The durable budget is the
		// only thing that stops the spin.
		if !s.parent.subAgentEscalationAllowed(s.taskID) {
			escalateRefusal = newEscalationRefusal(tc.ID, escalateArgsJSON)
			break
		}
		wakeMainCallID = tc.ID
		wakeMainReason = args.Reason
		wakeMainRequest = &args
		wakeMainArgsJSON = escalateArgsJSON
		break
	}
	if taskCompleteCallID != "" && escalateCallID != "" {
		s.sendEvent(Event{
			Type:    EventAgentError,
			Payload: fmt.Errorf("invalid control mix: %s and %s cannot appear in the same response", toolPromptName(tools.NameComplete), toolPromptName(tools.NameEscalate)),
		})
		return
	}
	if escalateFailure != nil {
		s.rejectInvalidEscalateArguments(escalateCallID, escalateArgsJSON, escalateFailure)
		return
	}
	if escalateBlockedReason != "" {
		s.closeAsBlocked(escalateCallID, escalateArgsJSON, escalateBlockedReason)
		return
	}

	if wakeMainCallID != "" {
		s.appendControlToolResult(wakeMainCallID, tools.NameEscalate, wakeMainArgsJSON, "Escalation sent: "+wakeMainReason, message.ToolStatusSuccess)
	}

	// Collect non-Complete valid tool calls for finalize-time batching.
	var regularToolCalls []message.ToolCall
	for _, tc := range validCalls {
		name := tools.NormalizeName(tc.Name)
		if name != tools.NameComplete && name != tools.NameEscalate {
			tc.Name = name
			regularToolCalls = append(regularToolCalls, tc)
		}
	}

	// Pure text alone does not finish a delegated task. Give the model one
	// bounded recovery request to emit an explicit coordination tool.
	if len(validCalls) == 0 {
		s.parent.discardSpeculativeStreamToolsAndClearToolTrace(s.turn, "no_valid_calls")
		if s.sessionExecutionPaused() {
			return
		}
		if s.continueLLMIfPendingUserMessages() {
			return
		}
		if completeRejection == nil && escalateRefusal == nil && s.enterWaitingJobIfActive() {
			return
		}
		if completeRejection == nil && escalateRefusal == nil {
			if outstanding := s.parent.outstandingJoinChildTaskIDs(s.taskID); len(outstanding) > 0 {
				s.enterWaitingDescendant(deferredCompleteResult(len(outstanding)))
				return
			}
		}
		if completeRejection == nil && escalateRefusal == nil && s.enterIdleNudge() {
			return
		}
		s.sendEvent(Event{
			Type:    EventAgentError,
			Payload: fmt.Errorf("SubAgent stopped without a coordination tool after terminal recovery"),
		})
		return
	}

	// Complete only, no other tools → trigger done immediately. The discard
	// covers every path below: none of them leaves a speculative tool behind,
	// so a refusal must not discard a second time.
	if len(regularToolCalls) == 0 {
		s.parent.discardSpeculativeStreamToolsAndClearToolTrace(s.turn, "complete_only")
		if completeRejection != nil {
			s.rejectInvalidCompleteArguments(taskCompleteCallID, taskCompleteArgsJSON, taskCompleteArgsOriginal, completeRejection)
			return
		}
		if escalateRefusal != nil {
			s.refuseOverBudgetEscalation(escalateRefusal)
			s.drainContextAppendsBeforeTurn()
			s.continueLLMWithPendingUserMessages()
			return
		}
		if wakeMainCallID != "" {
			// An escalate-only first response to an owner reply ran no tool
			// since that reply: it can only restate the blocker just answered.
			s.reparkAfterOwnerReply.Store(firstResponseAfterOwnerReply)
			s.sendEvent(Event{
				Type:     EventEscalate,
				SourceID: s.instanceID,
				Payload:  *wakeMainRequest,
			})
			return
		}
		s.finishCompletion(taskCompleteCallID, taskComplete)
		return
	}

	// Has regular tool calls to execute in parallel.
	// If Complete was also in this batch, store it as pending.
	if taskCompleteCallID != "" {
		log.Infof("Complete co-returned with other tools; executing others first agent=%v other_tools=%v", s.instanceID, len(regularToolCalls))
		if completeRejection != nil {
			s.pendingRejectedCompleteCallID = taskCompleteCallID
			s.pendingRejectedCompleteErr = completeRejection
			s.pendingRejectedCompleteArgs = taskCompleteArgsJSON
			s.pendingRejectedCompleteRawArgs = taskCompleteArgsOriginal
		} else {
			s.pendingComplete = taskComplete
			s.pendingCompleteCallID = taskCompleteCallID
		}
	}
	if wakeMainCallID != "" {
		log.Infof("Escalate co-returned with other tools; executing others first agent=%v other_tools=%v", s.instanceID, len(regularToolCalls))
		request := *wakeMainRequest
		s.pendingEscalateRequest = &request
	}
	if escalateRefusal != nil {
		s.pendingEscalateRefusal = escalateRefusal
	}

	// Dispatching tools for parallel execution is real activity too: a long
	// tool batch is not a stall even though its result only arrives later.
	s.resetIdleNudgeBudget()
	s.markActivity()

	// Dispatch concurrency-safe finalize-time batches.
	batches := s.toolExecutionPipeline().buildToolExecutionBatches(regularToolCalls)

	turn.Efficiency.Dispatch(regularToolCalls, false)
	turn.Efficiency.NoteJobListRound(completeCalls, true, false)
	jobListRoundSettled = true
	turn.toolExecutionBatches = batches
	turn.nextToolBatch = 0
	turn.activeToolBatchCancel = nil
	turn.TotalToolCalls.Store(int32(len(regularToolCalls)))
	s.parent.emitActivity(s.instanceID, ActivityExecuting, fmt.Sprintf("%d tools", len(regularToolCalls)))

	// Track pending tools so cancellation can close their cards explicitly.
	for _, tc := range regularToolCalls {
		turn.recordPendingToolCall(PendingToolCall{CallID: tc.ID, Name: tc.Name, ArgsJSON: string(tc.Args), AgentID: s.instanceID})
	}
	if len(batches) > 1 {
		queued := make([]PendingToolCall, 0, len(regularToolCalls))
		for _, batch := range batches[1:] {
			for _, tc := range batch.Calls {
				queued = append(queued, PendingToolCall{CallID: tc.ID, Name: tc.Name, ArgsJSON: string(tc.Args), AgentID: s.instanceID})
			}
		}
		emitToolExecutionState(s.parent.emitToTUI, queued, ToolCallExecutionStateQueued)
	}
	streamingSnapshot := turn.snapshotStreamingToolCalls()
	validCallIDs := make(map[string]struct{}, len(regularToolCalls))
	for _, tc := range regularToolCalls {
		validCallIDs[tc.ID] = struct{}{}
	}
	var discardInfo map[string]StreamingToolDiscardInfo
	if len(streamingSnapshot) > 0 && turn.streamingToolExec != nil {
		discarded := turn.streamingToolExec.DiscardExceptInfo(validCallIDs, "filtered")
		logStreamingToolDiscardInfo("filtered", discarded)
		if len(discarded) > 0 {
			discardInfo = make(map[string]StreamingToolDiscardInfo, len(discarded))
			for _, it := range discarded {
				discardInfo[it.CallID] = it
			}
		}
	}
	finalizeStreamingToolCards(s.parent.emitToTUI, validCallIDs, discardInfo, s.turn)
	if len(streamingSnapshot) > 0 {
		orphans := make([]PendingToolCall, 0, len(streamingSnapshot))
		for _, c := range streamingSnapshot {
			if _, ok := validCallIDs[c.CallID]; ok {
				continue
			}
			orphans = append(orphans, c)
		}
		s.parent.clearToolTraceForCalls(orphans)
	}
	if len(batches) > 0 {
		s.startNextToolBatch(turn)
	}
}

// interruptedRequestRecoveryInstruction picks the recovery instruction for a
// transient transport failure. When the interrupted request had already
// streamed body text, that text is saved as an interrupted assistant message
// directly above this instruction, so the sub-agent should pick the work back
// up rather than wrap up — telling it to finish coordination there would throw
// away the reply it just produced. With nothing streamed there is no work in
// flight to resume, so the bounded wrap-up instruction stays correct.
func (s *SubAgent) interruptedRequestRecoveryInstruction() string {
	if s != nil && s.turn != nil && strings.TrimSpace(s.turn.peekPartialText()) != "" {
		return subAgentRecoveryNotePrefix + "the previous model request was interrupted by a transient transport error, and the reply it had already produced is preserved above as an interrupted assistant message. Continue that reply directly from where it stopped without apology or recap, then finish the delegated task. Do not restart the analysis and do not repeat text that is already preserved."
	}
	return subAgentRecoveryNotePrefix + "the previous model request was interrupted by a transient transport error. Re-check the task state and finish coordination now: if the task is complete, call `complete` with a concise summary; if you are blocked or need owner-agent input, take the blocker route in your SubAgent Coordination section instead of stopping after plain text."
}

func subAgentTakeoverRecoveryInstruction(last message.Message) string {
	if strings.TrimSpace(last.Content) == "" {
		return subAgentRecoveryNotePrefix + "continue the delegated task. When it is done, call `complete`; if blocked or needing owner-agent input, use the blocker route in your SubAgent Coordination section."
	}
	switch last.StopReason {
	case "interrupted", "max_tokens", "length", "MAX_TOKENS":
		return subAgentRecoveryNotePrefix + "continue directly from the partial reply above without apology or recap. When the task is done, call `complete`; if blocked or needing owner-agent input, use the blocker route in your SubAgent Coordination section."
	}
	return subAgentTerminalCoordinationRecoveryInstruction()
}

func subAgentTerminalCoordinationRecoveryInstruction() string {
	return subAgentRecoveryNotePrefix + "do not stop after plain text. Finish coordination now: call `complete` if the delegated task is done; otherwise take the blocker route in your SubAgent Coordination section with the blocker, question, or progress the owner agent must receive."
}

// maxSubAgentStreamResumes bounds how many times one sub-agent turn restarts
// after a preserved stream interruption. Unlike the main agent — where the user
// watches the reply and can cancel — a sub-agent runs unattended and often in
// parallel with siblings, so an unbounded loop would multiply across the fleet.
// The client's transport cooldown paces each restart, so a handful is enough to
// ride out a flaky gateway without turning one delegated task into a cost sink.
const maxSubAgentStreamResumes = 3

// preserveInterruptedPartial saves whatever body text the interrupted request
// had already streamed as a durable interrupted assistant message. It is the
// single place that honours the "produced text is never discarded" contract for
// sub-agents, so it must run on the give-up path too, not only when a resume is
// still available. Finalized reasoning items are preserved alongside the text
// so the message keeps its required preceding reasoning item on replay.
func (s *SubAgent) preserveInterruptedPartial() {
	if s == nil || s.turn == nil {
		return
	}
	// The sidebar identity realigns to the sticky cursor when a request ends, so
	// it cannot name the producer of a partial reply; the turn's confirmed
	// producer can, and it must be read before draining drops it.
	producingRef := s.turn.producingModelRef()
	partial := strings.TrimSpace(s.turn.drainPartialText())
	reasoning := s.turn.drainPartialResponsesOutput()
	if partial == "" {
		return
	}
	msg := message.Message{
		Role:            "assistant",
		FileLinkBaseDir: s.effectiveToolBaseDir(),
		Content:         partial,
		StopReason:      "interrupted",
		ResponsesOutput: interruptedAssistantResponsesOutput(reasoning, partial),
		Provenance:      subAssistantProvenanceForRunningRef(s, producingRef),
	}
	msg = s.recoveryManager().ExternalizeReplayPayloads(msg)
	s.ctxMgr.Append(msg)
	s.persistMessageAsync(msg, "interrupted assistant message", nil)
}

func (s *SubAgent) recoverTransportResponse(instruction string, cause error) bool {
	if s == nil || s.turn == nil || cause == nil {
		return false
	}
	if !isTransientSubAgentTransportError(cause) {
		return false
	}
	// The previous request may already have run. Only a continuation from
	// saved text, not a recovery request starting from scratch, is safe here.
	if llm.IsTerminalResponsesWebSocketError(cause) &&
		(!llm.IsPreservableStreamInterruption(cause) || strings.TrimSpace(s.turn.peekPartialText()) == "") {
		return false
	}
	if s.turn.SubAgentStreamResumeCount >= maxSubAgentStreamResumes {
		return false
	}
	s.turn.SubAgentStreamResumeCount++
	s.preserveInterruptedPartial()
	s.parent.discardSpeculativeStreamToolsAndClearToolTrace(s.turn, "terminal_recovery")
	s.appendPendingUserMessage(pendingUserMessage{Content: instruction})
	s.asyncCallLLMWithFlightMarked(s.turn)
	return true
}

func isTransientSubAgentTransportError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	// The client escalates preservable stream interruptions instead of retrying
	// them internally, so the caller now owns their recovery. They must be
	// matched before the status-code branch: an in-band stream error event
	// carries no HTTP status, and neither InterruptedResponseError nor
	// ChunkTimeoutError is an *APIError. Without this an interrupted SubAgent
	// reply fails the turn outright and the text it already streamed is lost,
	// because only this path drains and saves the partial reply.
	if llm.IsPreservableStreamInterruption(err) {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if _, ok := errors.AsType[*net.OpError](err); ok {
		return true
	}
	if apiErr, ok := errors.AsType[*llm.APIError](err); ok && apiErr != nil {
		if apiErr.StatusCode == 408 || apiErr.StatusCode == 429 || apiErr.StatusCode >= 500 {
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection reset") || strings.Contains(msg, "broken pipe") ||
		(strings.Contains(msg, "stream") && strings.Contains(msg, "interrupt"))
}

// failIntentBarrier handles a SubAgent intent-barrier failure: no new regular
// tool body runs. It synthesizes terminal results for the calls that would have
// run — not_started unless a speculative execution already passed admission,
// which settles as outcome_unknown — closes speculative streaming cards, then
// lets the normal tool-result accounting drive the next LLM round. Persistence
// health was already degraded by persistMessageBarrier.
func (s *SubAgent) failIntentBarrier(calls []message.ToolCall, cause error) {
	turn := s.turn
	if turn == nil || len(calls) == 0 {
		return
	}
	turn.BarrierFailureRounds++
	validCallIDs := make(map[string]struct{}, len(calls))
	for _, tc := range calls {
		validCallIDs[tc.ID] = struct{}{}
	}
	emit := func(AgentEvent) {}
	clearTrace := func([]PendingToolCall) {}
	if s.parent != nil {
		emit = s.parent.emitToTUI
		clearTrace = s.parent.clearToolTraceForCalls
	}
	// Abandon admission before discarding so a speculative entry that already
	// passed its discard check cannot execute behind this decision. The sampled
	// admission state decides the terminal classification below: a call that
	// already reached a tool body may have produced side effects even though its
	// speculative result is rolled back or dropped.
	admitted := make(map[string]bool, len(calls))
	for _, tc := range calls {
		admitted[tc.ID] = turn.abandonToolCall(tc.ID)
	}
	// No tool body may run: discard every speculative execution whose result is
	// not used (committed speculative writes must roll back), then close the
	// streaming cards. Snapshot before finalize: finalize drains the streaming
	// list.
	streamingSnapshot := turn.snapshotStreamingToolCalls()
	var discardInfo map[string]StreamingToolDiscardInfo
	if turn.streamingToolExec != nil {
		discarded := turn.streamingToolExec.DiscardExceptInfo(nil, "barrier_failed")
		logStreamingToolDiscardInfo("barrier_failed", discarded)
		if len(discarded) > 0 {
			discardInfo = make(map[string]StreamingToolDiscardInfo, len(discarded))
			for _, it := range discarded {
				discardInfo[it.CallID] = it
			}
		}
	}
	finalizeStreamingToolCards(emit, validCallIDs, discardInfo, turn)
	if len(streamingSnapshot) > 0 {
		orphans := make([]PendingToolCall, 0, len(streamingSnapshot))
		for _, c := range streamingSnapshot {
			if _, ok := validCallIDs[c.CallID]; ok {
				continue
			}
			orphans = append(orphans, c)
		}
		clearTrace(orphans)
	}

	barrierErr := fmt.Errorf("tool not executed: session persistence failed before the tool started: %w", cause)
	outcomeUnknownErr := fmt.Errorf("tool result unknown: session persistence failed after the tool started: %w", cause)
	turn.PendingToolCalls.Store(int32(len(calls)))
	turn.TotalToolCalls.Store(int32(len(calls)))
	turn.toolExecutionBatches = nil
	turn.nextToolBatch = 0
	turn.activeToolBatchCancel = nil
	for _, tc := range calls {
		payload := &toolResult{
			CallID:        tc.ID,
			Name:          tc.Name,
			ArgsJSON:      string(tc.Args),
			Error:         barrierErr,
			TurnID:        turn.ID,
			RecoveryState: message.ToolRecoveryStateNotStarted,
		}
		if admitted[tc.ID] {
			payload.Result = interruptedToolOutcomeUnknownText
			payload.Error = outcomeUnknownErr
			payload.RecoveryState = message.ToolRecoveryStateOutcomeUnknown
		}
		if !turn.registerReadyToolResult(tc.ID, payload) {
			continue
		}
		s.enqueuePromotedToolResult(payload)
	}
}
