package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/agent/agentdiff"
	"github.com/keakon/chord/internal/analytics"
	"github.com/keakon/chord/internal/executiongate"
	"github.com/keakon/chord/internal/hook"
	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/tools"
)

func (s *SubAgent) startNextToolBatch(turn *Turn) {
	if s == nil || turn == nil || s.turn == nil || s.turn != turn {
		return
	}
	if turn.activeToolBatchCancel != nil {
		turn.activeToolBatchCancel()
		turn.activeToolBatchCancel = nil
	}
	if turn.nextToolBatch >= len(turn.toolExecutionBatches) {
		turn.PendingToolCalls.Store(0)
		return
	}
	batch := turn.toolExecutionBatches[turn.nextToolBatch]
	turn.nextToolBatch++

	batchCtx := turn.Ctx
	var batchCancel context.CancelFunc
	if batch.AbortSiblingsOnError {
		batchCtx, batchCancel = context.WithCancel(turn.Ctx)
		turn.activeToolBatchCancel = batchCancel
	}

	pendingCalls := make([]message.ToolCall, 0, len(batch.Calls))
	for _, tc := range batch.Calls {
		// Speculative reuse stands down under sync tool hooks so their finalize
		// hook never runs on this event loop (mirror of the MainAgent gate).
		if turn.streamingToolExec == nil || s.syncToolHooksConfigured() {
			pendingCalls = append(pendingCalls, tc)
			continue
		}

		// Only attempt to reuse speculative results when permission is non-interactive.
		if ruleset := s.currentRuleset(); len(ruleset) > 0 && !isSubAgentInternalTool(tc.Name) {
			decision := evaluateToolPermissionInDir(ruleset, tc.Name, tc.Args, s.effectivePathScope())
			if decision.Action != permission.ActionAllow {
				pendingCalls = append(pendingCalls, tc)
				continue
			}
			s.recordPermissionApproval(turn, tc.ID, tc.Name, string(tc.Args), s.effectiveToolBaseDir())
		}

		effective := tc
		execResult := ToolExecutionResult{EffectiveArgsJSON: string(effective.Args)}

		// Finalize hook: on_tool_call (must not fire speculatively).
		hookModified := false
		if hookResult, hookErr := s.fireHook(batchCtx, hook.OnToolCall, turn.ID, buildToolHookData(effective, s.effectiveToolBaseDir())); hookErr == nil && hookResult != nil {
			switch hookResult.Action {
			case hook.ActionBlock:
				msg := "blocked by hook"
				if hookResult.Message != "" {
					msg = hookResult.Message
				}
				_, _ = turn.streamingToolExec.DiscardCall(tc.ID, "hook_block")
				blocked := &toolResult{CallID: tc.ID, Name: tc.Name, ArgsJSON: execResult.EffectiveArgsJSON, Error: fmt.Errorf("tool %q %s", tc.Name, msg), TurnID: turn.ID}
				if !turn.registerReadyToolResult(tc.ID, blocked) {
					continue
				}
				s.enqueuePromotedToolResult(blocked)
				continue
			case hook.ActionModify:
				if modified, ok := hookResult.Data.(map[string]any); ok {
					if newArgs, ok := modified["args"]; ok {
						if raw, err := jsonx.Marshal(newArgs); err == nil {
							originalArgs := append(json.RawMessage(nil), effective.Args...)
							effective.Args = raw
							execResult.EffectiveArgsJSON = string(raw)
							execResult.Audit = syncAuditEffectiveArgs(execResult.Audit, originalArgs, effective.Args)
							hookModified = true
							turn.updatePendingToolCall(PendingToolCall{CallID: tc.ID, Name: tc.Name, AgentID: s.instanceID, ArgsJSON: execResult.EffectiveArgsJSON, Audit: execResult.Audit})
							s.parent.emitToTUI(ToolCallUpdateEvent{ID: tc.ID, Name: tc.Name, ArgsJSON: modelRequestedToolArgsJSON(execResult.EffectiveArgsJSON, execResult.Audit), ArgsStreamingDone: true, AgentID: s.instanceID})
						}
					}
				}
			}
		}

		// repetition removed

		if payload, ok, drift := turn.streamingToolExec.Promote(effective); ok {
			audit := promotedToolAudit(execResult.Audit, payload.Audit, payload.ArgsJSON)
			tr := &toolResult{
				CallID:           payload.CallID,
				Name:             payload.Name,
				ArgsJSON:         payload.ArgsJSON,
				Audit:            audit,
				Result:           payload.Result,
				Payload:          payload.Payload,
				Notes:            append([]string(nil), payload.Notes...),
				Error:            payload.Error,
				TurnID:           turn.ID,
				Duration:         payload.Duration,
				Diff:             payload.Diff,
				DiffAdded:        payload.DiffAdded,
				DiffRemoved:      payload.DiffRemoved,
				FileCreated:      payload.FileCreated,
				LSPReviews:       append([]message.LSPReview(nil), payload.LSPReviews...),
				FileState:        payload.FileState.Clone(),
				walltimeTarget:   payload.walltimeTarget,
				speculativeHooks: payload.speculativeHooks,
				RecoveryState:    payload.RecoveryState, SkillActivation: payload.SkillActivation, DirectoryDiscovery: payload.DirectoryDiscovery,
			}
			if err := s.commitPromotedToolSideEffects(effective, tr); err != nil {
				tr.Error = fmt.Errorf("commit promoted tool side effects: %w", err)
			}
			if !turn.registerReadyToolResult(effective.ID, tr) {
				continue
			}
			s.enqueuePromotedToolResult(tr)
			continue
		} else if drift || hookModified {
			if drift {
				log.Debugf("SubAgent: speculative tool args drift; executing finalized call call_id=%s tool=%s", tc.ID, tc.Name)
			}
			if hookModified {
				go func(tc message.ToolCall) {
					release := func() {}
					if turn.streamingToolExec != nil {
						if r := turn.streamingToolExec.AcquireExecutionSlot(batchCtx); r != nil {
							release = r
						} else {
							// Batch cancellation needs a synthetic result to resolve the batch, but
							// whole-turn cancellation is closed by the SubAgent interrupt path.
							if turn.Ctx.Err() != nil {
								return
							}
							cancelled := &toolResult{CallID: tc.ID, Name: tc.Name, ArgsJSON: string(tc.Args), Error: contextCancelledError(batchCtx), TurnID: turn.ID}
							if !turn.registerReadyToolResult(tc.ID, cancelled) {
								return
							}
							select {
							case s.toolCh <- cancelled:
							case <-s.parentCtx.Done():
							}
							return
						}
					}
					defer release()

					stopHeartbeat := s.runActivityHeartbeat(batchCtx, subAgentToolHeartbeatInterval)
					execResult, err := s.executeToolCallWithHook(withFinalizedToolBatch(batchCtx), tc, false)
					stopHeartbeat()
					completedAt := time.Now()
					if turn.Ctx.Err() != nil && !preserveToolResultOnCancellation(execResult, err) {
						return
					}
					var diff agentdiff.Summary
					if toolExecutionCommitted(err) {
						effectiveCall := tc
						effectiveCall.Args = json.RawMessage(execResult.EffectiveArgsJSON)
						diff = toolExecutionDiff(effectiveCall, execResult)
					}
					if err != nil && !executiongate.IsPaused(err) && batch.AbortSiblingsOnError {
						if batchCancel != nil {
							batchCancel()
						}
					}
					tr := &toolResult{CallID: tc.ID, Name: tc.Name, ArgsJSON: execResult.EffectiveArgsJSON, Audit: execResult.Audit, Result: execResult.Result, Payload: execResult.Payload, Notes: append([]string(nil), execResult.Notes...), Images: execResult.Images, DeliveredFiles: message.CloneDeliveredFiles(execResult.DeliveredFiles), Error: err, TurnID: turn.ID, Diff: diff.Text, DiffAdded: diff.Added, DiffRemoved: diff.Removed, FileCreated: tc.Name == tools.NameWrite && !execResult.PreExisted, LSPReviews: append([]message.LSPReview(nil), execResult.LSPReviews...), FileState: execResult.FileState.Clone(), Duration: toolExecDuration(tc.Name, execResult, completedAt), walltimeTarget: execResult.walltimeTarget, RecoveryState: execResult.recoveryState(err), SkillActivation: execResult.SkillActivation, DirectoryDiscovery: execResult.DirectoryDiscovery}
					composedResult := *tr
					if !turn.registerReadyToolResult(tc.ID, tr) || turn.Ctx.Err() != nil {
						return
					}
					composedResult.composed = finalizeToolResultTexts(turn.Ctx, turn, s.fireHook, composedResult.CallID, composedResult.Name, composedResult.ArgsJSON, composedResult.Result, composedResult.Error, composedResult.Audit, composedResult.FileState)
					if !turn.registerReadyToolResult(tc.ID, &composedResult) || turn.Ctx.Err() != nil {
						return
					}
					select {
					case s.toolCh <- &composedResult:
					case <-s.parentCtx.Done():
					}
				}(effective)
				continue
			}
		}

		pendingCalls = append(pendingCalls, tc)
	}

	turn.PendingToolCalls.Store(int32(len(batch.Calls)))
	if len(pendingCalls) == 0 {
		return
	}
	batch.Calls = pendingCalls

	batchPending := make([]PendingToolCall, 0, len(batch.Calls))
	for _, tc := range batch.Calls {
		batchPending = append(batchPending, PendingToolCall{CallID: tc.ID, Name: tc.Name, ArgsJSON: string(tc.Args), AgentID: s.instanceID})
	}
	now := time.Now()
	for _, call := range batchPending {
		s.parent.logToolTraceExecutionRunning(call, now)
	}
	emitToolExecutionState(s.parent.emitToTUI, batchPending, ToolCallExecutionStateRunning)
	for _, tc := range batch.Calls {
		go func(tc message.ToolCall) {
			release := func() {}
			if turn.streamingToolExec != nil {
				if r := turn.streamingToolExec.AcquireExecutionSlot(batchCtx); r != nil {
					release = r
				} else {
					// Batch cancellation needs a synthetic result to resolve the batch, but
					// whole-turn cancellation is closed by the SubAgent interrupt path.
					if turn.Ctx.Err() != nil {
						return
					}
					cancelled := &toolResult{CallID: tc.ID, Name: tc.Name, ArgsJSON: string(tc.Args), Error: contextCancelledError(batchCtx), TurnID: turn.ID}
					if !turn.registerReadyToolResult(tc.ID, cancelled) {
						return
					}
					select {
					case s.toolCh <- cancelled:
					case <-s.parentCtx.Done():
					}
					return
				}
			}
			defer release()

			stopHeartbeat := s.runActivityHeartbeat(batchCtx, subAgentToolHeartbeatInterval)
			execResult, err := s.executeToolCall(withFinalizedToolBatch(batchCtx), tc)
			stopHeartbeat()
			completedAt := time.Now()
			if turn.Ctx.Err() != nil && !preserveToolResultOnCancellation(execResult, err) {
				return
			}
			var diff agentdiff.Summary
			if toolExecutionCommitted(err) {
				effectiveCall := tc
				effectiveCall.Args = json.RawMessage(execResult.EffectiveArgsJSON)
				diff = toolExecutionDiff(effectiveCall, execResult)
			}
			if err != nil && !executiongate.IsPaused(err) && batch.AbortSiblingsOnError {
				if batchCancel != nil {
					batchCancel()
				}
			}
			tr := &toolResult{CallID: tc.ID, Name: tc.Name, ArgsJSON: execResult.EffectiveArgsJSON, Audit: execResult.Audit, Result: execResult.Result, Payload: execResult.Payload, Notes: append([]string(nil), execResult.Notes...), Images: execResult.Images, DeliveredFiles: message.CloneDeliveredFiles(execResult.DeliveredFiles), Error: err, TurnID: turn.ID, Diff: diff.Text, DiffAdded: diff.Added, DiffRemoved: diff.Removed, FileCreated: tc.Name == tools.NameWrite && !execResult.PreExisted, LSPReviews: append([]message.LSPReview(nil), execResult.LSPReviews...), FileState: execResult.FileState.Clone(), Duration: toolExecDuration(tc.Name, execResult, completedAt), walltimeTarget: execResult.walltimeTarget, RecoveryState: execResult.recoveryState(err), SkillActivation: execResult.SkillActivation, DirectoryDiscovery: execResult.DirectoryDiscovery}
			// Keep the receipt available while the hook runs; the closeout may
			// consume it, so the composed result must be a separate value.
			composedResult := *tr
			if !turn.registerReadyToolResult(tc.ID, tr) || turn.Ctx.Err() != nil {
				return
			}
			composedResult.composed = finalizeToolResultTexts(turn.Ctx, turn, s.fireHook, composedResult.CallID, composedResult.Name, composedResult.ArgsJSON, composedResult.Result, composedResult.Error, composedResult.Audit, composedResult.FileState)
			if !turn.registerReadyToolResult(tc.ID, &composedResult) || turn.Ctx.Err() != nil {
				return
			}
			select {
			case s.toolCh <- &composedResult:
			case <-s.parentCtx.Done():
			}
		}(tc)
	}
}

// enqueuePromotedToolResult keeps synchronously available results in event-loop
// order without sending them into the channel consumed by that same loop.
func (s *SubAgent) enqueuePromotedToolResult(result *toolResult) {
	if s == nil || result == nil {
		return
	}
	s.promotedToolQueue = append(s.promotedToolQueue, result)
}

// runActivityHeartbeat refreshes the worker activity heartbeat every interval
// until stop is called or ctx ends. It brackets long-running tool executions:
// a single tool (a slow build, a full test run) can run past the stall
// threshold on its own, and without mid-execution refreshes the worker would
// look stalled while the tool is genuinely progressing. The interval is a
// parameter so the periodic refresh is testable at a short interval;
// production callers pass subAgentToolHeartbeatInterval. stop blocks until the
// heartbeat goroutine has fully exited, so a caller can assert on the
// activity clock afterwards without racing a final in-flight refresh.
func (s *SubAgent) runActivityHeartbeat(ctx context.Context, interval time.Duration) (stop func()) {
	if s == nil {
		return func() {}
	}
	s.markActivity()
	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				s.markActivity()
			case <-done:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	return func() {
		close(done)
		<-exited
	}
}

// composeToolResultTextsOffLoop mirrors the MainAgent path for a result that
// reached the SubAgent loop without composed texts: the sync
// on_before_tool_result_append hook runs on a goroutine and the finished result
// is re-delivered, so the loop never waits on a hook.
func (s *SubAgent) composeToolResultTextsOffLoop(result *toolResult) {
	turn := s.turn
	go func() {
		result.composed = finalizeToolResultTexts(turn.Ctx, turn, s.fireHook, result.CallID, result.Name, result.ArgsJSON, result.Result, result.Error, result.Audit, result.FileState)
		select {
		case s.toolCh <- result:
		case <-s.parentCtx.Done():
		}
	}()
}

// handleToolResult processes a single tool execution result. When all pending
// tool calls for the current turn have completed, it either sends
// EventAgentDone (if pendingComplete is set) or continues the LLM loop.
func (s *SubAgent) handleToolResult(result *toolResult) {
	if result.Name == tools.NameGenerateImage && result.RecoveryState == "" {
		result.RecoveryState = imageToolRecoveryState(result.Error)
	}
	// Turn isolation: discard stale results.
	if s.turn == nil || result.TurnID != s.turn.ID || (result.deliveryCommit != nil && result.deliveryCommit.turn != s.turn) {
		log.Debugf("SubAgent: discarding stale tool result agent=%v result_turn=%v current_turn=%v", s.instanceID, result.TurnID, s.currentTurnID())
		return
	}
	// A closeout already settled this call (cancel, failure, replacement), so a
	// late or duplicate result must not append a second terminal.
	if s.turn.toolCallSettled(result.CallID) {
		log.Debugf("SubAgent: discarding late tool result for settled call agent=%v turn_id=%v call_id=%v", s.instanceID, s.turn.ID, result.CallID)
		return
	}
	// A completed tool call is real worker progress: refresh the heartbeat so
	// a worker that only does tool round trips is never marked as stalled.
	s.markActivity()

	if result.composed == nil && s.syncToolHooksConfigured() {
		// Synthetic results (batch cancellations) arrive without composed texts.
		// Composing one here would run the sync append hook on the SubAgent loop,
		// so compose it on a goroutine and re-deliver the finished result.
		s.composeToolResultTextsOffLoop(result)
		return
	}

	if s.beginDeliveryCommit(result) {
		return
	}
	rawResult := result.Result
	var displayResult, contextResult, errorText string
	var isError bool
	var composed *composedToolResultTexts
	if composed = result.composed; composed != nil {
		// The execution goroutine already composed the texts and ran the sync
		// append hook off the SubAgent event loop.
		displayResult, contextResult, errorText, isError = composed.Display, composed.Context, composed.ErrorText, composed.IsError
	} else {
		// Promoted speculative results and synthetic results finalize here;
		// without user hooks this is a fast path.
		displayResult, contextResult, errorText, isError = composeToolResultTexts(rawResult, result.Error)
		contextResult = applyToolArgsAuditToContextResult(contextResult, result.Audit)
		contextResult = appendModelContextNote(contextResult, s.turn.efficiencyNoteForToolResult(result.CallID, result.Name, result.ArgsJSON, rawResult, isError))
		contextResult = appendExternalOutcomeNote(contextResult, result.Error)

		hookResult, hookErr := s.fireHook(s.turn.Ctx, hook.OnBeforeToolResultAppend, s.turn.ID, buildBeforeToolResultAppendData(
			result.Name,
			result.ArgsJSON,
			rawResult,
			displayResult,
			contextResult,
			result.Error,
			result.Audit,
			result.FileState,
		))
		if hookErr != nil {
			log.Warnf("SubAgent on_before_tool_result_append hook error agent=%v error=%v", s.instanceID, hookErr)
		} else if hookResult != nil {
			switch hookResult.Action {
			case hook.ActionBlock:
				log.Warnf("SubAgent on_before_tool_result_append returned block; ignoring agent=%v", s.instanceID)
			case hook.ActionModify:
				displayResult, contextResult = applyBeforeToolResultAppendHook(displayResult, contextResult, hookResult)
			}
		}
	}
	toolChangedPaths, fileAttributionIncomplete := s.recordTaskToolChanges(result, isError)

	// Model-facing advisory for repeated approximate-match failures. It is
	// appended after the result hooks (matching MainAgent) so a user-configured
	// on_before_tool_result_append transformation can never overwrite it. Only
	// contextResult changes; the display result (and the TUI) stays untouched.
	// Runs behind the efficiency note so it lands last among the agent-appended
	// notes.
	toolBaseDir := s.effectiveToolBaseDir()
	s.applyPatchRetry.observeResult(result.Name, result.ArgsJSON, toolBaseDir, result.Error)
	contextResult = appendEditRetryAdvice(&s.editMatchFailStreak, contextResult, result.Name, result.ArgsJSON, toolBaseDir, result.Error, isError)

	s.fireHookBackground(s.turn.Ctx, hook.OnToolResult, s.turn.ID, buildToolResultHookData(
		result.Name,
		result.ArgsJSON,
		contextResult,
		result.Error,
		result.Diff,
		result.Audit,
		result.FileState,
	))

	// Model-driven checkpoint: validate and arm the pending request BEFORE the
	// tool-result event and message are built. Acceptance is the tool call's
	// terminal success; apply/skip is reported separately. Ordering mirrors
	// the MainAgent: the background result hook saw the raw text, the event and
	// the message carry the settled one.
	modelDrivenAccepted := false
	var modelDrivenArgs tools.CompactContextArgs
	if result.Name == tools.NameCompactContext && result.Error == nil {
		if args, err := s.validateModelDrivenCheckpointRequest(result.CallID, result.ArgsJSON); err != nil {
			log.Warnf("SubAgent compact_context rejected agent=%v call_id=%v error=%v", s.instanceID, result.CallID, err)
			rawResult = fmt.Sprintf("Context checkpoint rejected: %v", err)
			displayResult, contextResult, errorText, isError = composeToolResultTexts(rawResult, fmt.Errorf("%v", err))
			contextResult = applyToolArgsAuditToContextResult(contextResult, result.Audit)
		} else {
			modelDrivenArgs = args
			rawResult = requestAcceptedToolResult
			displayResult, contextResult, errorText, isError = composeToolResultTexts(rawResult, nil)
			contextResult = applyToolArgsAuditToContextResult(contextResult, result.Audit)
			modelDrivenAccepted = true
			s.noteSubCompactContextCalled()
		}
	}

	parts := s.toolResultParts(contextResult, result.Images)
	if modelDrivenAccepted {
		s.turn.PendingModelDrivenCompaction = &subModelDrivenRequest{
			CallID: result.CallID,
			Args:   modelDrivenArgs,
		}
	}

	// Record the adopted tool walltime once per call. The speculative preview
	// event bypasses this path, so each call settles exactly one segment.
	if s.parent != nil && s.parent.walltime != nil {
		s.parent.walltime.recordTarget(result.walltimeTarget, analytics.WalltimePurposeTool, result.Duration)
	}

	s.turn.markToolCallCompleted(result.CallID)
	event := ToolResultEvent{
		CallID:         result.CallID,
		Name:           result.Name,
		ArgsJSON:       result.ArgsJSON,
		Audit:          result.Audit.Clone(),
		Result:         displayResult,
		Payload:        result.Payload,
		Notes:          append([]string(nil), result.Notes...),
		Status:         toolResultStatus(isError),
		AgentID:        s.instanceID,
		Parts:          parts,
		Diff:           result.Diff,
		DiffAdded:      result.DiffAdded,
		DiffRemoved:    result.DiffRemoved,
		FileCreated:    result.FileCreated,
		FileState:      result.FileState.Clone(),
		Duration:       result.Duration,
		RecoveryState:  result.RecoveryState,
		DeliveredFiles: successfulDeliveredFiles(result.DeliveredFiles, isError),
	}
	if result.Name == tools.NameGenerateImage {
		event.Diagnostic = imageToolErrorDiagnostic(result.Error)
	} else {
		s.parent.emitToTUI(event)
	}

	toolMsg := s.buildToolResultMessage(result, contextResult, parts, isError, toolChangedPaths, fileAttributionIncomplete)
	if result.deliveryCommit != nil && result.deliveryCommit.Err == nil {
		toolMsg = result.deliveryCommit.Message.Clone()
	}
	s.ctxMgr.Append(toolMsg)

	// Persist tool result.
	if result.Name == tools.NameGenerateImage {
		s.parent.persistImageResult(s.recoveryManager(), s.instanceID, toolMsg, event, s.notePersistenceFailure)
	} else if result.deliveryCommit == nil {
		s.persistMessageAsync(toolMsg, "tool result", nil)
	}
	s.directoryInstructions.Load().collectDiscovery(result.DirectoryDiscovery)

	hookPayload := &ToolResultPayload{
		CallID:      result.CallID,
		Name:        result.Name,
		ArgsJSON:    result.ArgsJSON,
		Audit:       result.Audit,
		Result:      contextResult,
		Diff:        result.Diff,
		DiffAdded:   result.DiffAdded,
		DiffRemoved: result.DiffRemoved,
		FileState:   result.FileState,
	}
	s.turn.CompletedToolCalls = append(s.turn.CompletedToolCalls, toolResultSummary(hookPayload, contextResult, errorText))
	if changed := changedFileSummary(hookPayload); changed != nil {
		s.turn.ChangedFiles = append(s.turn.ChangedFiles, changed)
	}

	s.turn.PendingToolCalls.Add(-1)
	// Track malformed and empty-args calls (improvement 3 + 4).
	if isAbnormalToolArgs(s.tools, result.Name, json.RawMessage(result.ArgsJSON)) {
		s.turn.malformedInBatch++
	}

	if result.deliveryCommit != nil {
		s.turn.deliveryPending.Store(false)
		if s.turn.deliverySubCancel.Load() {
			s.turn.deliverySubCancel.Store(false)
			s.cancelCurrentTurnFromLoop()
			return
		}
		if result.deliveryCommit.Err != nil {
			s.turn.Cancel()
			s.parent.emitToTUI(ErrorEvent{Err: result.deliveryCommit.Err, AgentID: s.instanceID})
			return
		}
	}
	if s.turn.PendingToolCalls.Load() > 0 {
		return // still waiting for tool calls in this batch
	}
	if s.turn.activeToolBatchCancel != nil {
		s.turn.activeToolBatchCancel()
		s.turn.activeToolBatchCancel = nil
	}
	if s.turn.nextToolBatch < len(s.turn.toolExecutionBatches) {
		s.startNextToolBatch(s.turn)
		return
	}

	// All tool calls in this batch complete.
	// Update the consecutive-malformed-round counter and abort if threshold hit.
	abnormalInBatch := s.turn.malformedInBatch
	s.turn.toolExecutionBatches = nil
	s.turn.nextToolBatch = 0
	if abnormalInBatch > 0 {
		s.turn.MalformedCount++
		log.Warnf("SubAgent: batch contained abnormal tool call arguments agent=%v abnormal_count=%v consecutive_rounds=%v", s.instanceID, abnormalInBatch, s.turn.MalformedCount)
	} else {
		s.turn.MalformedCount = 0
		s.turn.malformedTruncatedCallCount = 0
		s.turn.malformedNoValidCallCount = 0
	}
	s.turn.malformedInBatch = 0

	// Batch fully complete: consume an accepted model-driven checkpoint here,
	// before the early exits below. Continue paths (including entering the
	// join wait) apply the compaction; an aborting turn drops it.
	// Applying before drainContextAppendsBeforeTurn keeps deferred
	// owner/mailbox messages behind the checkpoint instead of compacting them
	// away.
	s.consumePendingModelDrivenCompaction()

	if s.turn.MalformedCount >= maxMalformedToolCalls {
		log.Warnf("SubAgent: aborting turn due to repeated malformed tool call args agent=%v count=%v threshold=%v", s.instanceID, s.turn.MalformedCount, maxMalformedToolCalls)
		s.sendEvent(Event{
			Type: EventAgentError,
			Payload: fmt.Errorf(
				"SubAgent %s aborted: the model produced malformed tool call arguments "+
					"%d times in a row",
				s.instanceID, s.turn.MalformedCount,
			),
		})
		return
	}

	if s.turn.BarrierFailureRounds >= maxIntentBarrierFailureRounds {
		log.Warnf("SubAgent: aborting turn due to repeated intent-barrier persistence failures agent=%v rounds=%v threshold=%v", s.instanceID, s.turn.BarrierFailureRounds, maxIntentBarrierFailureRounds)
		s.sendEvent(Event{
			Type: EventAgentError,
			Payload: fmt.Errorf(
				"SubAgent %s aborted: session persistence failed %d rounds in a row; "+
					"tool execution stays paused to avoid unrecoverable repeated side effects",
				s.instanceID, s.turn.BarrierFailureRounds,
			),
		})
		return
	}

	if results, err := s.runToolBatchHooks(s.turn.Ctx, s.turn); err != nil {
		log.Warnf("SubAgent on_tool_batch_complete hook error agent=%v error=%v", s.instanceID, err)
	} else {
		for _, job := range results {
			if shouldAppendAutomationResult(job.Hook, job.Result) {
				s.appendHookFeedback(formatAutomationFeedback(job.Hook, job.Result))
			}
			if job.Result.Notify || job.Hook.Result == hook.ResultNotifyOnly {
				msg := job.Result.Summary
				if msg == "" {
					msg = fmt.Sprintf("Hook %s finished with status %s", job.Hook.Name, job.Result.Status)
				}
				s.parent.emitToTUI(ToastEvent{
					Message: msg,
					Level:   hookToastLevel(job.Result),
					AgentID: s.instanceID,
				})
			}
		}
	}
	s.turn.CompletedToolCalls = nil
	s.turn.ChangedFiles = nil

	// A Complete whose arguments failed validation and that was co-returned
	// with other tools is rejected once those tools settle, keeping the
	// transcript's tool-call pairing intact and letting the sibling calls'
	// side effects land before the model fixes the call.
	if s.pendingRejectedCompleteErr != nil {
		callID := s.pendingRejectedCompleteCallID
		rejectErr := s.pendingRejectedCompleteErr
		argsJSON := s.pendingRejectedCompleteArgs
		originalAvailable := s.pendingRejectedCompleteRawArgs
		s.pendingRejectedCompleteCallID = ""
		s.pendingRejectedCompleteErr = nil
		s.pendingRejectedCompleteArgs = ""
		s.pendingRejectedCompleteRawArgs = false
		s.rejectInvalidCompleteArguments(callID, argsJSON, originalAvailable, rejectErr)
		return
	}

	if s.pendingComplete != nil {
		complete := s.pendingComplete
		callID := s.pendingCompleteCallID
		s.pendingComplete = nil
		s.pendingCompleteCallID = ""
		s.finishCompletion(callID, complete)
		return
	}

	if refusal := s.takePendingEscalateRefusal(); refusal != nil {
		s.refuseOverBudgetEscalation(refusal)
		s.drainContextAppendsBeforeTurn()
		s.continueLLMWithPendingUserMessages()
		return
	}

	outstandingJoinChildren := s.parent.outstandingJoinChildTaskIDs(s.taskID)
	if len(outstandingJoinChildren) > 0 {
		if payload := s.takePendingEscalate(); payload != nil {
			s.sendEvent(Event{
				Type:     EventEscalate,
				SourceID: s.instanceID,
				Payload:  *payload,
			})
			return
		}
		s.enterWaitingDescendant(deferredCompleteResult(len(outstandingJoinChildren)))
		return
	}
	s.clearPendingCompleteIntent()

	if payload := s.takePendingEscalate(); payload != nil {
		s.sendEvent(Event{
			Type:     EventEscalate,
			SourceID: s.instanceID,
			Payload:  *payload,
		})
		return
	}
	if s.State() == SubAgentStateWaitingOwner {
		return
	}

	// Normal: continue LLM conversation. The tool batch has now closed, so
	// context appends that were deferred while its results were outstanding are
	// drained here: they follow every tool result in the transcript and are
	// included in the continuation's prompt snapshot.
	s.drainContextAppendsBeforeTurn()
	s.continueLLMWithPendingUserMessages()
}
