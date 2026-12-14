package llm

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/executiongate"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/modelcompat"
)

type streamTargetAttemptResult struct {
	continuationExhausted bool
	resp                  *message.Response
	lastErr               error
	lastErrProvider       *ProviderConfig
	pendingRoundWait      roundCoolingWait
	coolingCause          *keyCooldownCause
	hadRequestAttempt     bool
	requestDispatched     bool
	requestTimedOut       bool
	skipProvider          bool
	// Connection evidence accumulates across keys and retries independently
	// of lastErr; a later local or connection failure cannot erase a response.
	connectPhaseFailure bool
	reachedServer       bool
	// pendingRollbackReason is non-empty when partial streamed output is still
	// rendered and its rollback is deferred until the retry regenerates
	// content or the attempt chain ends; the value is the rollback reason.
	pendingRollbackReason string
	// requestRetryPending marks a target failure whose recovery is a request
	// shape change already applied for the next credential or retry round
	// (echo continuation, unchanged ambiguity retry, replay probe). The round
	// summary must keep the pool alive even when the recorded error alone is
	// classified as a terminal pool failure.
	requestRetryPending bool
}

// handleKeyCooldown marks the failed key's cooldown and reports it, then
// applies the exit checks shared by the invisible and visible failure paths.
// giveUp is true when the caller must stop: the turn was cancelled (outErr
// set) or a terminal API error leaves no retriable path after the cooldown.
// Otherwise the caller proceeds with the cooldown outcome; calling
// MarkRecovering for the rotation key stays with the caller because the
// invisible path reaches it only after the retriable classification.
func (c *Client) handleKeyCooldown(
	ctx context.Context,
	t streamRetryTarget,
	apiKey string,
	cb StreamCallback,
	err error,
	lastErr error,
	status *CallStatus,
	abortIfCancelled func() error,
	afterVisible bool,
) (cooldownResult markKeyCooldownResult, keyForRotationCooldown string, giveUp bool, outErr error) {
	cooldownResult = markKeyCooldown(ctx, t.provider, apiKey, t.modelID, lastErr)
	if err := abortIfCancelled(); err != nil {
		return cooldownResult, "", true, err
	}
	emitKeyCooldownDeltas(cb, cooldownResult)
	if cb != nil {
		// The overlay reached the user through this callback; a later
		// request must not replay it from the pending queue.
		t.provider.markKeyCooldownCauseDeltasEmitted(lastErr)
	}
	if c.isTerminalAPIStatusError(err) && !cooldownResult.oauthRefreshed {
		if afterVisible {
			log.Errorf("terminal API error after visible output, giving up provider=%v model=%v key_id=%v error=%v", t.provider.Name(), t.modelID, keyLogID(apiKey), err)
		} else {
			log.Errorf("terminal API error, giving up provider=%v model=%v key_id=%v error=%v", t.provider.Name(), t.modelID, keyLogID(apiKey), err)
		}
		markTerminalCooldownCauseReported(cb, t.provider, err)
		return cooldownResult, "", true, err
	}
	keyForRotationCooldown = apiKey
	if cooldownResult.refreshedKey != "" {
		keyForRotationCooldown = cooldownResult.refreshedKey
	}
	if status != nil && !t.isFallback && shouldFallback(err) && status.FallbackReason == "" {
		status.FallbackReason = classifyFallbackReason(err)
	}
	return cooldownResult, keyForRotationCooldown, false, nil
}

func (r *streamTargetAttemptResult) setLastErr(provider *ProviderConfig, err error) {
	r.lastErr = err
	if err == nil {
		r.lastErrProvider = nil
		return
	}
	r.lastErrProvider = provider
}

// streamTargetAttempt bundles the inputs of one completeStreamTarget call.
// The call site fills it by name, so same-typed adjacent parameters (tools
// and mcpDeclarations, the two message slices) can no longer be transposed
// silently at the seam.
type streamTargetAttempt struct {
	ctx              context.Context
	target           streamRetryTarget
	round            int
	messages         []message.Message
	tools            []message.ToolDefinition
	mcpDeclarations  []message.ToolDefinition
	cb               StreamCallback
	fallbackEnabled  bool
	fallbackModels   []FallbackModel
	status           *CallStatus
	systemPrompt     string
	outputCapSetting int
	lastInputTokens  int
	abortIfCancelled func() error
	oversizeSeen     *oversizeRegistry
	pendingRollback  string
	prepareAttempt   func(context.Context, RequestAttempt) (context.Context, error)
	roundKeys        *retryRoundKeyLedger
	replayState      *targetReplayState
}

func (c *Client) completeStreamTarget(a streamTargetAttempt) (result streamTargetAttemptResult, finalLastInputTokens int, outErr error) {
	// Bind the packed inputs to the names the rotation body reads; the struct
	// exists only at the caller seam, so the body keeps working on plain
	// locals instead of field accesses.
	ctx := a.ctx
	t := a.target
	round := a.round
	messages := a.messages
	tools := a.tools
	mcpDeclarations := a.mcpDeclarations
	cb := a.cb
	fallbackEnabled := a.fallbackEnabled
	fallbackModels := a.fallbackModels
	status := a.status
	systemPrompt := a.systemPrompt
	outputCapSetting := a.outputCapSetting
	lastInputTokens := a.lastInputTokens
	abortIfCancelled := a.abortIfCancelled
	oversizeSeen := a.oversizeSeen
	pendingRollbackIn := a.pendingRollback
	prepareAttempt := a.prepareAttempt
	roundKeys := a.roundKeys
	if roundKeys == nil {
		roundKeys = newRetryRoundKeyLedger()
	}
	targetKey := t.key()
	replayState := a.replayState
	if replayState == nil {
		replayState = &targetReplayState{}
	}
	result = streamTargetAttemptResult{}
	// pendingRollback carries the rollback reason while preserved partial
	// output from an earlier attempt is still on screen. It stays armed until
	// a tracker actually emits the deferred rollback (or an immediate
	// rollback clears the card); every exit reports it back so the caller can
	// arm the next attempt or discard the preserved text on terminal failure.
	pendingRollback := pendingRollbackIn
	// bodyCachePins are the entries this target's attempt loop created. They
	// are released when the target settles: the key-attempt loop reuses the
	// body, but a later target attempt normalizes fresh messages and cannot
	// reuse it, so retaining the entry would pin those messages behind the
	// retry walk.
	var bodyCachePins []bodyCachePin
	defer func() {
		result.pendingRollbackReason = pendingRollback
		for _, pin := range bodyCachePins {
			if releaser, ok := pin.impl.(BodyCacheReleaser); ok {
				releaser.ReleaseBodyCache(pin.msgs, pin.msgsLen)
			}
		}
	}()
	if t.isFallback {
		log.Infof("trying fallback model in retry rotation provider=%v model=%v attempt=%v", t.provider.Name(), t.modelID, round+1)
		if cb != nil {
			reason := ""
			if status != nil {
				reason = status.FallbackReason
			}
			if err := abortIfCancelled(); err != nil {
				return result, lastInputTokens, err
			}
			detail := fmt.Sprintf("fallback: %s", t.modelID)
			if reason != "" {
				detail = fmt.Sprintf("fallback: %s (%s)", t.modelID, reason)
			}
			emitStreamStatusDelta(cb, message.StatusDelta{
				Type:     message.StatusDeltaRetrying,
				Detail:   detail,
				ModelRef: t.displayRef(),
				Reason:   reason,
			})
		}
		if status != nil {
			status.FallbackTriggered = true
		}
	}

	keyCount := t.provider.KeyCount()
	if keyCount == 0 {
		keyCount = 1
	}
	providerProjectionMessages := projectGrepResultsForProvider(message.ProjectToolDiscoveryHistory(messages))
	targetMessages := providerProjectionMessages
	poolTarget := FallbackModel{
		ProviderConfig: t.provider,
		ProviderImpl:   t.impl,
		ModelID:        t.modelID,
		MaxTokens:      t.maxTokens,
		ContextLimit:   t.contextLimit,
		Variant:        t.variant,
	}
	replayTurnMark := lastUserMessageIndex(messages)
	replayLevel := c.replayCompatLevelFor(t.provider.Name(), t.modelID, t.variant, replayTurnMark)
	replayLevel = max(replayLevel, minimumReplayLevelForTarget(providerProjectionMessages, poolTarget))
	if t.tuning.ReplayCompat != nil && *t.tuning.ReplayCompat > replayLevel {
		replayLevel = min(*t.tuning.ReplayCompat, modelcompat.ReplayCompatStrict)
	}
	if replayState.levelSet && replayState.level > replayLevel {
		replayLevel = min(replayState.level, modelcompat.ReplayCompatStrict)
	}
	var normalizeReport modelcompat.NormalizeReport
	targetMessages, normalizeReport = normalizeMessagesForPoolTargetWithOptions(targetMessages, poolTarget, t.tuning, replayLevel)
	logNormalizeReport(t.provider.Name(), t.modelID, reasoningReplayPolicy(t.provider, t.modelID), replayLevel, len(messages), len(targetMessages), normalizeReport)
	// A target that does not accept the dynamic MCP declaration shape still
	// has to receive a legal standard request: fold the declarations into the
	// top-level tools array for this target only. The selected target decides
	// the mount shape; every other pool member sees the same tool set in the
	// shape it accepts, so mixed pools do not force a top-level rebuild. An
	// Anthropic inline target whose declaration messages carry payload beyond
	// the text-plus-tool-change mixture the wire accepts folds the same way:
	// per-message payload decides the shape, not the target's family.
	inlineMCPDeclarations := !targetAcceptsMCPDeclarations(poolTarget)
	if anthropicInlineTargetSupported(poolTarget) && !anthropicInlineDeclarationsRenderable(targetMessages) {
		inlineMCPDeclarations = true
	}
	if inlineMCPDeclarations {
		targetMessages, tools = inlineMCPToolDeclarations(targetMessages, tools, mcpDeclarations)
	}
	if replayState.reinforce {
		// The corrective continuation belongs to the request, not to one key:
		// reapply it when a later round rebuilds the target messages from the
		// conversation after beforeRetryRound rewrote them.
		targetMessages = reinforceReplayContinuation(targetMessages)
	}
	requestTuning := replayCompatibleRequestTuning(t.tuning, targetMessages, poolTarget)
	if requestTuning.DisableReasoning && !t.tuning.DisableReasoning {
		log.Infof("disabling reasoning for replay-incompatible request provider=%v model=%v replay_level=%v", t.provider.Name(), t.modelID, replayLevel)
	}
	effectiveMaxTokens := t.maxTokens
	inputFits := true
	inputEstimate := lastInputTokens
	modelCfg, hasModelCfg := t.provider.GetModel(t.modelID)
	if hasModelCfg {
		effectiveMaxTokens, inputEstimate, inputFits = clampEffectiveMaxTokens(
			modelCfg,
			effectiveMaxTokens,
			outputCapSetting,
			requestTuning,
			systemPrompt,
			targetMessages,
			tools,
			lastInputTokens,
		)
	}
	if t.provider.Type() == config.ProviderTypeGenerateContent {
		effectiveMaxTokens = constrainGenerateContentOutputBudget(effectiveMaxTokens, t.provider.GenerateContentCompat(t.modelID))
	}
	if !inputFits {
		// The estimated request input already fills the context window, so no
		// positive output budget is left: the provider would reject the request
		// or answer with a one-token reply. Refuse it locally and report the
		// target as oversize so the pool-exhaustion path starts oversize-driven
		// compaction (or surfaces the compaction-unavailable error) instead of
		// spending a doomed round trip on the wire.
		oversizeErr := &ContextLengthExceededError{
			ProviderMessage: fmt.Sprintf("estimated request input %d tokens exceeds the %d-token context window", inputEstimate, modelCfg.Limit.Context),
		}
		if status != nil && !t.isFallback && status.FallbackReason == "" {
			status.FallbackReason = classifyFallbackReason(oversizeErr)
		}
		result.setLastErr(t.provider, oversizeErr)
		// Counted as an attempted target: this candidate could have served the
		// request and refused it for size. No wire request was sent for it.
		result.hadRequestAttempt = true
		oversizeSeen.mark(t.provider.Name(), t.modelID, t.variant)
		log.Infof("skipping request: estimated input exceeds the model context window provider=%v model=%v variant=%v input_tokens_est=%v context_limit=%v", t.provider.Name(), t.modelID, t.variant, inputEstimate, modelCfg.Limit.Context)
		return result, lastInputTokens, nil
	}
	var apiKey string
	var resp *message.Response
	var err error
	var tracker *visibleStreamTracker
	var selectedKeyState *KeyState
	reportDiscarded, _ := ctx.Value(discardedFirstOutputKey{}).(func(string, int64))
	for keyAttempt := 0; keyAttempt < keyCount; keyAttempt++ {
		if err := abortIfCancelled(); err != nil {
			return result, lastInputTokens, err
		}
		selectedKeyState = nil
		excluded := roundKeys.exclusions(targetKey)
		var keySwitched bool
		if round == 0 && keyAttempt == 0 && len(excluded) == 0 {
			apiKey, selectedKeyState, keySwitched, err = t.provider.selectKeyWithContext(ctx, nil, true)
		} else {
			apiKey, selectedKeyState, keySwitched, err = t.provider.selectRetryKeyWithContext(ctx, excluded)
		}
		if err := abortIfCancelled(); err != nil {
			return result, lastInputTokens, err
		}
		if keySwitched {
			if cb != nil {
				// Carry the attempt target: the rotation invalidates that
				// provider's key-scoped snapshots, not the provider the sidebar
				// still shows while this attempt has not produced output yet.
				cb(message.StreamDelta{Type: message.StreamDeltaKeySwitched, ModelRef: t.displayRef()})
			}
			t.provider.WakeCodexRateLimitPolling()
		}
		if err != nil {
			if _, exhausted := errors.AsType[*retryRoundCredentialsExhaustedError](err); exhausted {
				break
			}
			// A later selection error must not replace the wire failure that
			// exhausted the previous credential. A cooling window, when one is
			// present, is still merged below for the next round's wait.
			if _, ok := errors.AsType[*NoUsableKeysError](err); ok {
				if result.lastErr == nil {
					result.setLastErr(t.provider, err)
				}
				break
			}
			if cooling, ok := errors.AsType[*AllKeysCoolingError](err); ok {
				waitCap := coolingWaitCap(fallbackEnabled, fallbackModels)
				if result.lastErr == nil {
					result.setLastErr(t.provider, err)
				}
				result.pendingRoundWait = mergeCoolingWindow(result.pendingRoundWait, cooling.RetryAfter, waitCap)
				result.coolingCause = cooling.cause
			} else if result.lastErr == nil {
				result.setLastErr(t.provider, err)
			}
			break
		}

		log.Debugf("LLM request provider=%v model=%v key_id=%v max_tokens=%v", t.provider.Name(), t.modelID, keyLogID(apiKey), effectiveMaxTokens)
		modelRef := t.displayRef()
		attemptReason := ""
		if t.isFallback && status != nil {
			attemptReason = status.FallbackReason
		}
		tracker = newStreamAttemptTracker(cb, t, apiKey, modelRef, attemptReason, keyAttempt, keyCount)
		tracker.pendingRollback = pendingRollback

		hadEarlierAttempt := result.hadRequestAttempt
		result.hadRequestAttempt = true
		timing := &responseTiming{startedAt: time.Now(), tracker: tracker, modelRef: modelRef, report: reportDiscarded}
		attemptCtx := ctx
		attemptTimedOut := &atomic.Bool{}
		attemptSent := &atomic.Bool{}
		if prepareAttempt != nil {
			inputBudget := t.inputLimit
			if hasModelCfg {
				inputBudget = modelCfg.Limit.EffectiveInputBudget(effectiveMaxTokens, DefaultOutputTokenMax)
			}
			attemptCtx, err = prepareAttempt(ctx, RequestAttempt{Model: poolTarget, Messages: targetMessages, Tools: tools, SystemPrompt: systemPrompt, InputBudget: inputBudget})
			if err != nil {
				if _, budgetError := errors.AsType[*RequestInputBudgetError](err); budgetError {
					result.setLastErr(t.provider, err)
					oversizeSeen.mark(t.provider.Name(), t.modelID, t.variant)
					return result, lastInputTokens, nil
				}
				return result, lastInputTokens, err
			}
			if attemptCtx == nil {
				return result, lastInputTokens, fmt.Errorf("prepare request attempt returned nil context")
			}
		}
		if observer, _ := attemptCtx.Value(diagnosticsContextKey{}).(*RequestDiagnostics); observer != nil {
			attemptCtx = context.WithValue(attemptCtx, diagnosticTargetContextKey{}, diagnosticTarget{
				modelRef:    modelRef,
				windowLimit: max(int64(c.CompactionBudgetForModelRef(modelRef))-observer.reservedInput, 0),
			})
		}
		attemptCtx = WithRequestTimeoutObserver(attemptCtx, func() {
			attemptTimedOut.Store(true)
		})
		attemptCtx = WithRequestStarted(attemptCtx, func() {
			attemptSent.Store(true)
		})
		attemptCtx = context.WithValue(attemptCtx, continuationTargetKey{}, continuationTarget{ref: modelRef, tier: t.serviceTier})
		// Record the slice the provider will convert. It is the slice the body
		// cache pins, and completeWithNativeTools may rewrite tools and tuning
		// on the way down but never the messages.
		bodyCachePins = append(bodyCachePins, bodyCachePin{
			impl:    t.impl,
			msgs:    sliceID(targetMessages),
			msgsLen: len(targetMessages),
		})
		attemptCtx = context.WithValue(attemptCtx, responseTimingKey{}, timing)
		hadEarlierDispatched := result.requestDispatched
		resp, err = completeWithNativeTools(
			attemptCtx,
			t.impl,
			t.provider,
			apiKey,
			t.modelID,
			systemPrompt,
			targetMessages,
			tools,
			mcpDeclarations,
			effectiveMaxTokens,
			requestTuning,
			t.serviceTier,
			func(delta message.StreamDelta) {
				// A provider may reconnect internally after receiving headers.
				// Keep that response evidence even if its final attempt fails.
				if delta.Status != nil {
					switch delta.Status.Type {
					case message.StatusDeltaWaitingHeaders, message.StatusDeltaWaitingToken, message.StatusDeltaStreaming:
						result.reachedServer = true
					}
				}
				tracker.Callback(delta)
			},
		)
		result.requestTimedOut = result.requestTimedOut ||
			(attemptSent.Load() && (attemptTimedOut.Load() || isRequestTimeoutError(err)))
		// Each physical call owns its recovery intent. A pending flag from the
		// previous credential (for example a replay probe) must not survive
		// into this call's repeated echo or empty reply.
		result.requestRetryPending = false
		// completeWithNativeTools can fail while a built-in provider is still
		// constructing the request, before any transport submission. Only
		// actual submission evidence may move the next round's cursor, while
		// an earlier key's successful submission still counts for this target.
		result.requestDispatched = hadEarlierDispatched || attemptSent.Load()
		if err != nil || (resp != nil && resp.StopReason == "interrupted") {
			timing.discard()
		}
		if err != nil || (resp != nil && resp.StopReason == "interrupted") {
			roundKeys.record(targetKey, t.provider.retryCredentialFailure(selectedKeyState))
		}
		result.connectPhaseFailure = result.connectPhaseFailure || isConnectPhaseFailure(err)
		if _, apiResponse := errors.AsType[*APIError](err); resp != nil || apiResponse {
			result.reachedServer = true
		}
		if executiongate.IsPaused(err) {
			result.resp = resp
			return result, lastInputTokens, err
		}
		if requestTuning.ResponsesSteer != nil {
			if err != nil {
				result.resp = resp
				return result, lastInputTokens, err
			}
			if resp != nil && resp.StopReason == "interrupted" {
				return result, lastInputTokens, &ResponsesSteerOutcomeUnknownError{
					Cause: fmt.Errorf("responses WebSocket response ended before a terminal event"),
				}
			}
		}
		if _, redirected := errors.AsType[*RequestRedirectError](err); redirected {
			return result, lastInputTokens, err
		}
		if continuationErr, exhausted := errors.AsType[*GeminiContinuationError](err); exhausted {
			if ctx.Err() != nil {
				return result, lastInputTokens, ctx.Err()
			}
			if apiErr, ok := errors.AsType[*APIError](continuationErr.Cause); ok && (apiErr.StatusCode == 401 || apiErr.StatusCode == 403 || apiErr.StatusCode == 429) {
				emitKeyCooldownDeltas(cb, markKeyCooldown(ctx, t.provider, apiKey, t.modelID, continuationErr.Cause))
			}
			result.continuationExhausted = true
			result.setLastErr(t.provider, err)
			if status != nil && status.FallbackReason == "" {
				status.FallbackReason = "native_continuation_failed"
			}
			emitRetryErrorForKey(cb, err, t.provider, t.modelID, apiKey)
			return result, lastInputTokens, nil
		}
		if tracker.rollbackFired {
			// The preserved partial left the screen when this attempt's first
			// visible delta arrived; the card now shows this attempt's output.
			pendingRollback = ""
		}
		if _, terminal := errors.AsType[*NativeToolError](err); terminal {
			return result, lastInputTokens, err
		}
		if resp == nil || resp.NativeTools == nil {
			normalizeResponseUsage(t.provider, resp)
		}
		if requestTuning.HostedTool != nil && resp != nil && resp.Hosted != nil && resp.Hosted.RequiresApproval {
			// Approval is an execution boundary even if its stream ends early.
			// Let the hosted backend surface it; never retry or switch credentials.
			updateSuccessfulCallStatus(status, t)
			result.resp = resp
			return result, lastInputTokens, nil
		}
		if _, local := errors.AsType[*HostedAdmissionError](err); local {
			result.hadRequestAttempt = hadEarlierAttempt
			result.requestDispatched = hadEarlierDispatched
			result.setLastErr(t.provider, err)
			return result, lastInputTokens, nil
		}
		if ht := requestTuning.HostedTool; ht != nil && !ht.RetrySafe && ctx.Err() == nil && ((err != nil && !hostedRequestRejected(err)) || (resp != nil && resp.StopReason == "interrupted")) {
			if err == nil {
				err = fmt.Errorf("hosted stream interrupted")
			}
			updateSuccessfulCallStatus(status, t)
			return result, lastInputTokens, &HostedOutcomeUnknownError{Cause: err, Response: resp}
		}
		if err == nil {
			if resp != nil && resp.NativeTools == nil && modelcompat.IsReplayEvidenceEcho(resp.Content, targetMessages) {
				timing.discard()
				echoErr := &ReplayEvidenceEchoError{}
				if requestTuning.ResponsesSteer != nil {
					return result, lastInputTokens, echoErr
				}
				if tracker.EmitRollback(echoErr.Error()) {
					pendingRollback = ""
				}
				log.Warnf("model echoed request-only replay evidence provider=%v model=%v key_id=%v retry=%v", t.provider.Name(), t.modelID, keyLogID(apiKey), !replayState.echoRetried)
				roundKeys.record(targetKey, t.provider.retryCredentialFailure(selectedKeyState))
				result.setLastErr(t.provider, echoErr)
				if !replayState.echoRetried {
					replayState.echoRetried = true
					replayState.reinforce = true
					result.requestRetryPending = true
					targetMessages = reinforceReplayContinuation(targetMessages)
					requestTuning = replayCompatibleRequestTuning(t.tuning, targetMessages, poolTarget)
					// The echoed response is not a reply. Clear it before the next
					// credential so an exhausted key loop cannot report it as one.
					resp = nil
					err = echoErr
					continue
				}
				result.setLastErr(t.provider, echoErr)
				if status != nil && !t.isFallback && status.FallbackReason == "" {
					status.FallbackReason = "replay_evidence_echo"
				}
				emitRetryErrorForKey(cb, echoErr, t.provider, t.modelID, apiKey)
				resp = nil
				err = echoErr
				break
			}
			if resp == nil || !responseHasUsableOutput(resp) || resp.StopReason == "interrupted" {
				timing.discard()
				interrupted := resp != nil && resp.StopReason == "interrupted"
				stopReason := ""
				if resp != nil {
					stopReason = resp.StopReason
				}
				var failedErr error
				switch {
				case interrupted:
					failedErr = &InterruptedResponseError{StopReason: "interrupted"}
				case stopReason == "length" || stopReason == "max_tokens":
					failedErr = &EmptyTruncationError{}
				default:
					failedErr = &EmptyResponseError{}
				}
				if interrupted && hasVisibleContent(resp.Content) && tracker.MarkInterruptedVisibleOutput() {
					// Preserved body text stays on screen and is escalated for
					// continuation; another credential must not regenerate it.
					t.provider.MarkTransportCooldown(apiKey, preservedInterruptionCooldownBase, preservedInterruptionCooldownMax)
					log.Warnf("interrupted response with preserved partial text; cooling credential and escalating for continuation provider=%v model=%v key_id=%v content_len=%v", t.provider.Name(), t.modelID, keyLogID(apiKey), len(resp.Content))
					emitRetryErrorForKey(cb, failedErr, t.provider, t.modelID, apiKey)
					pendingRollback = ""
					return result, lastInputTokens, failedErr
				}
				// Tool previews and text-free interruptions cannot be preserved,
				// and empty responses produced no reply at all. Roll them back and
				// spend the next credential of this target before leaving it.
				if tracker.EmitRollback(failedErr.Error()) {
					pendingRollback = ""
				}
				roundKeys.record(targetKey, t.provider.retryCredentialFailure(selectedKeyState))
				result.setLastErr(t.provider, failedErr)
				if interrupted {
					log.Warnf("model returned interrupted response without resumable text, trying next key provider=%v model=%v key_id=%v", t.provider.Name(), t.modelID, keyLogID(apiKey))
					emitRetryErrorForKey(cb, failedErr, t.provider, t.modelID, apiKey)
				} else {
					log.Warnf("model returned empty response, trying next key provider=%v model=%v key_id=%v stop_reason=%v", t.provider.Name(), t.modelID, keyLogID(apiKey), stopReason)
					t.provider.MarkRecovering(apiKey)
					emitRetryErrorForKey(cb, failedErr, t.provider, t.modelID, apiKey)
				}
				resp = nil
				err = failedErr
				if keyAttempt+1 < keyCount {
					emitStreamStatus(cb, message.StatusDeltaRetryingKey, "next")
					continue
				}
				break
			}
			if resp.NativeTools == nil && !resp.UsageReported {
				recordResponseTiming(resp, timing.startedAt, tracker)
			}
			t.provider.MarkKeySuccess(apiKey)
			t.provider.ClearTransportCooldown(apiKey)
			t.provider.WakeCodexRateLimitPolling()
			inputTok, outputTok := 0, 0
			if resp.Usage != nil {
				inputTok = resp.Usage.InputTokens
				outputTok = resp.Usage.OutputTokens
				lastInputTokens, _ = message.ContextPromptTokens(*resp.Usage)
				c.setLastInputTokens(lastInputTokens)
			}
			log.Debugf("LLM request completed provider=%v model=%v input_tokens=%v output_tokens=%v stop_reason=%v", t.provider.Name(), t.modelID, inputTok, outputTok, resp.StopReason)
			updateSuccessfulCallStatus(status, t)
			if status != nil {
				status.RunningAttemptAt = timing.startedAt
			}
			if pendingRollback != "" && tracker.emitPendingRollback() {
				pendingRollback = ""
			}
			result.resp = resp
			break
		}

		stopWebSocketReplay := IsTerminalResponsesWebSocketError(err)
		// Cancelling still wins, but routing invalidation must not turn an
		// uncertain submission into a request on another model.
		if err := abortIfCancelled(); err != nil && (!stopWebSocketReplay || !IsRoutingInvalidated(err)) {
			return result, lastInputTokens, err
		}

		result.setLastErr(t.provider, err)
		visibleStarted := tracker.visible
		// preservablePartial records that this attempt streamed resumable
		// assistant body text without a tool card, so a later resumable failure
		// can escalate to the caller instead of silently retrying the whole
		// request.
		preservablePartial := false
		// A stream interrupted after visible output keeps that output on
		// screen: the preserved partial leaves the screen only when the retry
		// regenerates output, so the reply never mixes two attempts. Attempts
		// that already streamed a tool call, and failures that carry no usable
		// output (bad request shape, context length, replay rejections), still
		// roll back immediately.
		if !isInterruptedStreamError(err) || (stopWebSocketReplay && !tracker.HadTextDelta()) || !tracker.MarkInterruptedVisibleOutput() {
			if tracker.EmitRollback(err.Error()) {
				pendingRollback = ""
			}
		} else {
			// Only body text is resumable. A thinking-only attempt is visible
			// but leaves the caller with no partial reply to continue, so it
			// keeps the old silent retry — escalating it would let the turn
			// fail instead of recovering, which is the opposite of the intent.
			preservablePartial = tracker.HadTextDelta()
			pendingRollback = err.Error()
		}
		if err := abortIfCancelled(); err != nil && (!stopWebSocketReplay || !IsRoutingInvalidated(err)) {
			return result, lastInputTokens, err
		}
		if stopWebSocketReplay {
			if preservablePartial {
				t.provider.MarkTransportCooldown(apiKey, preservedInterruptionCooldownBase, preservedInterruptionCooldownMax)
				pendingRollback = ""
			}
			emitRetryErrorForKey(cb, err, t.provider, t.modelID, apiKey)
			return result, lastInputTokens, err
		}
		// Context length is independent of replay compatibility. Handle it before
		// the replay ladder so an oversized request cannot spend extra attempts or
		// permanently downgrade a target merely because it also contains foreign
		// native replay items.
		if IsContextLengthExceeded(err) {
			if status != nil && !t.isFallback && shouldFallback(err) && status.FallbackReason == "" {
				status.FallbackReason = classifyFallbackReason(err)
			}
			result.setLastErr(t.provider, err)
			oversizeSeen.mark(t.provider.Name(), t.modelID, t.variant)
			emitRetryErrorForKey(cb, err, t.provider, t.modelID, apiKey)
			if visibleStarted {
				log.Warnf("context length exceeded; trying next model provider=%v model=%v key_id=%v input_tokens_est=%v context_limit=%v input_limit=%v error=%v", t.provider.Name(), t.modelID, keyLogID(apiKey), estimateRequestInputTokens(systemPrompt, targetMessages, tools), t.contextLimit, t.inputLimit, err)
			}
			break
		}

		// Only an explicit replay rejection may persist a degraded compatibility
		// level. A bare HTTP 400 or status-less stream event is ambiguous: retry
		// the unchanged request once, then allow a request-local probe with a
		// distinct portable shape. A successful probe recovers this request but
		// does not claim that replay incompatibility caused the original failure.
		// Server retry advice must enter key rotation before any such probe.
		explicitReplayRejection := isReasoningReplayRejection(err)
		ambiguousReplayRecovery := !visibleStarted && serverDirectedRetryCooldown(t.provider, err) == 0 && isAmbiguousReplayRecoveryCandidate(err, t.provider, normalizeReport)
		if ambiguousReplayRecovery && !replayState.ambiguousRetried {
			replayState.ambiguousRetried = true
			result.requestRetryPending = true
			log.Warnf("ambiguous provider failure with replay-sensitive input; retrying unchanged request before compatibility probe provider=%v model=%v key_id=%v replay_level=%v origin=%v error=%v", t.provider.Name(), t.modelID, keyLogID(apiKey), replayLevel, apiErrorOrigin(err), err)
			continue
		}
		if replayLevel < modelcompat.ReplayCompatStrict && (explicitReplayRejection || ambiguousReplayRecovery) {
			nextLevel, nextMessages, nextReport, ok := nextDistinctReplayRequest(providerProjectionMessages, targetMessages, poolTarget, t.tuning, replayLevel, inlineMCPDeclarations, mcpDeclarations)
			if ok {
				replayLevel = nextLevel
				replayState.level = replayLevel
				replayState.levelSet = true
				result.requestRetryPending = true
				if explicitReplayRejection {
					c.setReplayCompatLevelFor(t.provider.Name(), t.modelID, t.variant, replayTurnMark, replayLevel)
					log.Warnf("target explicitly rejected replayed trajectory; degrading replay compatibility provider=%v model=%v key_id=%v level=%v error=%v", t.provider.Name(), t.modelID, keyLogID(apiKey), replayLevel, err)
				} else {
					log.Warnf("probing request-local replay compatibility after repeated ambiguous failure provider=%v model=%v key_id=%v level=%v origin=%v error=%v", t.provider.Name(), t.modelID, keyLogID(apiKey), replayLevel, apiErrorOrigin(err), err)
				}
				targetMessages = nextMessages
				if inlineMCPDeclarations {
					// The rebuilt messages carry the declaration messages again,
					// so the probe must re-fold them or it would ship both the
					// declaration messages and the already-merged top-level tools.
					targetMessages, tools = inlineMCPToolDeclarations(targetMessages, tools, mcpDeclarations)
				}
				normalizeReport = nextReport
				requestTuning = replayCompatibleRequestTuning(t.tuning, targetMessages, poolTarget)
				logNormalizeReport(t.provider.Name(), t.modelID, reasoningReplayPolicy(t.provider, t.modelID), replayLevel, len(messages), len(targetMessages), nextReport)
				continue
			}
		}
		if visibleStarted && isTerminalModelPoolFailureForProvider(t.provider, err) {
			emitRetryErrorForKey(cb, err, t.provider, t.modelID, apiKey)
			break
		}
		if !visibleStarted {
			fallbackEligible := shouldFallback(err)
			cooldownResult, keyForRotationCooldown, giveUp, cooldownErr := c.handleKeyCooldown(ctx, t, apiKey, cb, err, result.lastErr, status, abortIfCancelled, false)
			if giveUp {
				return result, lastInputTokens, cooldownErr
			}
			cooldownApplied := cooldownResult.cooldownApplied
			retriable := isRetriable(err)
			apiErrPtr, ok := errors.AsType[*APIError](err)
			if ok && apiErrPtr != nil {
				if apiErrPtr.StatusCode == 401 || apiErrPtr.StatusCode == 403 {
					retriable = true
				}
				if apiErrPtr.StatusCode == 422 && providerTrustsHTTP400(t.provider) {
					retriable = false
				}
				if apiErrPtr.StatusCode == 400 {
					// Check for protocol/model incompatibility errors first.
					// These should trigger immediate fallback, not key rotation.
					if hasTerminalNonRetriable400Signal(apiErrPtr) {
						retriable = false
						if fallbackEligible && fallbackEnabled && len(fallbackModels) > 0 {
							log.Warnf("model incompatible 400, trying fallback provider=%v model=%v key_id=%v error=%v", t.provider.Name(), t.modelID, keyLogID(apiKey), err)
							emitRetryErrorForKey(cb, err, t.provider, t.modelID, apiKey)
							break
						}
						markTerminalCooldownCauseReported(cb, t.provider, err)
						return result, lastInputTokens, err
					}
					// For compatible gateways, other 400s are retriable (may be overload).
					retriable = !providerTrustsHTTP400(t.provider)
				}
			}
			if !retriable && isTimeoutLikeError(err) {
				t.provider.MarkRecovering(apiKey)
				log.Warnf("invisible timeout before visible output; marking current key recovering before trying sibling model targets provider=%v model=%v key_id=%v error=%v", t.provider.Name(), t.modelID, keyLogID(apiKey), err)
			}

			if !retriable {
				log.Warnf("non-key-retriable LLM error provider=%v model=%v key_id=%v error=%v", t.provider.Name(), t.modelID, keyLogID(apiKey), err)
				// Use the narrower request/parameter check here: the broader terminal
				// 400 handling above already routes model/protocol incompatibility to
				// fallback when available, while official API 400s still stop directly.
				if apiErrPtr != nil && apiErrPtr.StatusCode == 400 && (providerTrustsHTTP400(t.provider) || isRequestOrParamError(apiErrPtr)) {
					return result, lastInputTokens, err
				}
				if fallbackEligible && fallbackEnabled && len(fallbackModels) > 0 {
					emitRetryErrorForKey(cb, err, t.provider, t.modelID, apiKey)
					break
				}
				emitRetryErrorForKey(cb, err, t.provider, t.modelID, apiKey)
				break
			}

			if !cooldownApplied && keyForRotationCooldown != "" {
				t.provider.MarkRecovering(keyForRotationCooldown)
			}

			log.Warnf("retriable LLM error, trying next key provider=%v model=%v key_id=%v error=%v", t.provider.Name(), t.modelID, keyLogID(apiKey), err)
			emitRetryErrorForKey(cb, err, t.provider, t.modelID, apiKey)
			if cb != nil && keyAttempt+1 < keyCount {
				if err := abortIfCancelled(); err != nil {
					return result, lastInputTokens, err
				}
				emitStreamStatus(cb, message.StatusDeltaRetryingKey, fmt.Sprintf("%d/%d", keyAttempt+2, keyCount))
			}
			continue
		}

		if isAuthAPIStatusError(err) || isRateLimitAPIStatusError(err) || serverDirectedRetryCooldown(t.provider, err) > 0 {
			cooldownResult, keyForRotationCooldown, giveUp, cooldownErr := c.handleKeyCooldown(ctx, t, apiKey, cb, err, result.lastErr, status, abortIfCancelled, true)
			if giveUp {
				return result, lastInputTokens, cooldownErr
			}
			if !cooldownResult.cooldownApplied && keyForRotationCooldown != "" {
				t.provider.MarkRecovering(keyForRotationCooldown)
			}
			log.Warnf("key-scoped API error after visible output, trying next key provider=%v model=%v key_id=%v error=%v", t.provider.Name(), t.modelID, keyLogID(apiKey), err)
			emitRetryErrorForKey(cb, err, t.provider, t.modelID, apiKey)
			if cb != nil && keyAttempt+1 < keyCount {
				if err := abortIfCancelled(); err != nil {
					return result, lastInputTokens, err
				}
				emitStreamStatus(cb, message.StatusDeltaRetryingKey, fmt.Sprintf("%d/%d", keyAttempt+2, keyCount))
			}
			continue
		}

		if status != nil && !t.isFallback && shouldFallback(err) && status.FallbackReason == "" {
			status.FallbackReason = classifyFallbackReason(err)
		}
		// This attempt streamed resumable body text without a tool card and
		// the failure is a stream interruption. preservablePartial already
		// implies both, so it is the only gate needed here. The partial text
		// stays on screen: cool the key so the caller's restart (a fresh
		// request through the normal key/fallback rotation) skips it or waits
		// out the cooldown instead of immediately reusing the same key that
		// just truncated — MarkCooldown grows the wait for the key's
		// consecutive failures, throttling the restart cadence without a round
		// cap — and escalate the error so the caller can save the partial
		// reply and resume it with a continuation prompt. Silently retrying
		// the same key here would regenerate the whole reply and discard
		// every attempt's partial output. Keep pendingRollback empty so the
		// retry-layer deferred rollback does not wipe the preserved text when
		// this error unwinds.
		if preservablePartial {
			t.provider.MarkTransportCooldown(apiKey, preservedInterruptionCooldownBase, preservedInterruptionCooldownMax)
			log.Warnf("interrupted visible stream with preserved partial text; cooling credential and escalating for continuation provider=%v model=%v key_id=%v error=%v", t.provider.Name(), t.modelID, keyLogID(apiKey), err)
			// Record the cause like an ordinary silent retry so the failure is
			// visible in the sidebar: the continuation itself only shows a
			// resumed reply, which on a prefill-capable pool renders nothing
			// at all.
			emitRetryErrorForKey(cb, err, t.provider, t.modelID, apiKey)
			pendingRollback = ""
			return result, lastInputTokens, err
		}
		log.Warnf("stream interrupted after visible output; retrying next credential provider=%v model=%v key_id=%v error=%v", t.provider.Name(), t.modelID, keyLogID(apiKey), err)
		emitRetryErrorForKey(cb, err, t.provider, t.modelID, apiKey)
		if cb != nil {
			if err := abortIfCancelled(); err != nil {
				return result, lastInputTokens, err
			}
			emitStreamStatus(cb, message.StatusDeltaRetrying, "next key")
		}
	}
	result.skipProvider = result.skipProvider || skipRemainingModelsOnProvider(result.lastErr)
	// A target's cooling wait must describe credentials the next round can
	// actually reuse. An AllKeysCoolingError raised while excluding this
	// round's failed credentials is not enough: when another credential is
	// merely recovering (or a duplicate slot is available), the fresh round
	// ledger makes it selectable and this target must not wait for the
	// excluded credential's cooldown.
	if result.resp == nil && result.lastErr != nil {
		result.pendingRoundWait = roundCoolingWait{}
		result.coolingCause = nil
		if wait, cause := t.provider.allKeysCoolingWait(); wait > 0 {
			result.pendingRoundWait = mergeCoolingWindow(result.pendingRoundWait, wait, coolingWaitCap(fallbackEnabled, fallbackModels))
			result.coolingCause = cause
		}
	}
	return result, lastInputTokens, nil
}

// recordResponseTiming stamps the per-attempt wall-clock duration and the
// first-visible-output latency onto a successfully completed response. The
// start point is the attempt loop's pre-submission moment (connection setup
// included, so HTTP and WebSocket transports share one definition). Both
// figures are int64 nanoseconds; zero means "not measured".
func recordResponseTiming(resp *message.Response, startedAt time.Time, tracker *visibleStreamTracker) {
	if resp == nil || startedAt.IsZero() {
		return
	}
	resp.RequestNs = time.Since(startedAt).Nanoseconds()
	resp.FirstOutputNs = firstOutputLatencyNs(startedAt, tracker.FirstContentAt())
}
