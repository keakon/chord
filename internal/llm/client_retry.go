package llm

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/executiongate"
	"github.com/keakon/chord/internal/message"
)

// contextLengthRecoveryStreakRounds bounds how many consecutive rounds may
// keep rejecting the same request as oversized while sibling targets only
// churn on unrelated failures before the pool escalates to compaction
// recovery. A context-length rejection never resolves without shrinking the
// request, so an unbounded sibling retry would spin forever.
const contextLengthRecoveryStreakRounds = 3

type streamRoundAttemptSummary struct {
	attemptedTargets             int
	contextLengthExceededTargets int
	lastContextLengthErr         error
	retriableTargets             int
	// requestRetryPending reports that a target scheduled a request-shape
	// correction for a later attempt. The corrected request has not run yet, so
	// oversized evidence must reset instead of escalating.
	requestRetryPending        bool
	retryWaitTargets           []roundRetryWaitTarget
	lastRelayRejectionErr      error
	lastRelayRejectionProvider *ProviderConfig
}

type roundRetryWaitTarget struct {
	key          streamTargetKey
	provider     *ProviderConfig
	observed     time.Time
	failureCount int
	connectDelay time.Duration
	coolingWait  roundCoolingWait
	coolingCause *keyCooldownCause
}

type targetRetryState struct {
	consecutiveFailures int
	connectFailures     int
	attempts            int
}

type roundRetryWaitPlan struct {
	delay        time.Duration
	cooling      bool
	recovery     time.Duration
	coolingCause *keyCooldownCause
}

type contextLengthTargetProgress struct {
	snapshot              RequestSnapshot
	attempts              int
	contextLengthAttempts int
}

type contextLengthTargetWait struct {
	recoveryAt time.Time
	quota      bool
}

func (s *streamRoundAttemptSummary) record(result streamTargetAttemptResult) (terminalTarget bool) {
	if s == nil {
		return false
	}
	if !result.hadRequestAttempt {
		// A cooling target never reached the wire, so let it recover before
		// treating request or relay defects from its siblings as pool-wide.
		if isAllKeysCoolingError(result.lastErr) {
			s.retriableTargets++
			return false
		}
		_, noUsableKeys := errors.AsType[*NoUsableKeysError](result.lastErr)
		return noUsableKeys
	}
	s.attemptedTargets++
	if result.requestRetryPending {
		// The failure already updated the request shape for the next
		// credential or round (echo continuation, unchanged ambiguity retry,
		// replay probe). Keep the pool alive even when the last error alone
		// classifies as a terminal pool failure.
		s.retriableTargets++
		s.requestRetryPending = true
		return false
	}
	if IsContextLengthExceeded(result.lastErr) {
		s.contextLengthExceededTargets++
		s.lastContextLengthErr = result.lastErr
		// Context length is request-scoped: the round-level all-attempted check
		// turns it into compaction recovery, and it is never a retriable sibling.
		return false
	}
	if result.lastErr == nil {
		return false
	}
	if !isTerminalModelPoolFailureForProvider(result.lastErrProvider, result.lastErr) {
		s.retriableTargets++
		return false
	}
	if relayScopedRequestRejection(result.lastErrProvider, result.lastErr) {
		s.lastRelayRejectionErr = result.lastErr
		s.lastRelayRejectionProvider = result.lastErrProvider
	}
	return true
}

func countActiveRetryTargets(
	targets []streamRetryTarget,
	states map[streamTargetKey]*targetRetryState,
	exhaustedTargets map[streamTargetKey]struct{},
	replayEchoRejectedTargets map[streamTargetKey]struct{},
	hardCap bool,
	maxAttempts int,
) int {
	seen := make(map[streamTargetKey]struct{}, len(targets))
	active := 0
	for _, target := range targets {
		key := target.key()
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		if _, ok := exhaustedTargets[key]; ok {
			continue
		}
		if _, ok := replayEchoRejectedTargets[key]; ok {
			continue
		}
		if hardCap && maxAttempts > 0 {
			if state := states[key]; state != nil && state.attempts >= maxAttempts {
				continue
			}
		}
		active++
	}
	return active
}

func (s streamRoundAttemptSummary) nextRetryWaitPlan(activeTargets int, retryAt map[streamTargetKey]time.Time) roundRetryWaitPlan {
	var plan roundRetryWaitPlan
	set := false
	now := time.Now()
	consider := func(delay, recovery time.Duration, cooling bool, cause *keyCooldownCause) {
		delay, recovery = max(0, delay), max(0, recovery)
		if !set || delay < plan.delay {
			plan.delay = delay
		}
		if !set || recovery < plan.recovery {
			plan.cooling, plan.recovery, plan.coolingCause = cooling, recovery, cause
		}
		set = true
	}
	// Previously deferred targets carry their own next-ready deadline.
	for _, deadline := range retryAt {
		wait := deadline.Sub(now)
		consider(wait, wait, false, nil)
	}
	contended := activeTargets > 1
	for _, target := range s.retryWaitTargets {
		if target.coolingWait.waiting() {
			elapsed := now.Sub(target.observed)
			connectWait := target.connectDelay - elapsed
			if connectWait > 0 {
				// A key may become usable early, but it cannot bypass this target's connect backoff.
				retryAt[target.key] = target.observed.Add(target.connectDelay)
			}
			consider(max(target.coolingWait.sleep-elapsed, connectWait), max(target.coolingWait.recovery-elapsed, connectWait), true, target.coolingCause)
			continue
		}
		delay := target.provider.GetRetryDelay(target.failureCount)
		if !target.provider.retryPacingExplicit {
			delay = equalJitter(delay)
		}
		if delay == 0 && target.provider.retryDelayBase >= 0 && target.failureCount > 0 && contended {
			delay = failureRetryDelay(target.failureCount)
		}
		deadline := target.observed.Add(max(target.connectDelay, delay))
		retryAt[target.key] = deadline
		wait := deadline.Sub(now)
		consider(wait, wait, false, nil)
	}
	if !set {
		return roundRetryWaitPlan{}
	}
	return plan
}

func (s streamRoundAttemptSummary) allAttemptedTargetsContextLengthExceeded() bool {
	return s.attemptedTargets > 0 &&
		s.contextLengthExceededTargets == s.attemptedTargets &&
		s.retriableTargets == 0 &&
		s.lastContextLengthErr != nil
}

func quotaDeferredResult(result streamTargetAttemptResult) bool {
	cause := result.coolingCause
	if cause == nil {
		if cooling, ok := errors.AsType[*AllKeysCoolingError](result.lastErr); ok && cooling != nil {
			cause = cooling.cause
		}
	}
	if cause != nil && cause.Err != nil && ClassifyHostedFailure(cause.Err) == HostedFailureQuota {
		return true
	}
	return result.pendingRoundWait.recovery > 0 &&
		ClassifyHostedFailure(result.lastErr) == HostedFailureQuota
}

func recordContextLengthTargetProgress(
	progress map[streamTargetKey]contextLengthTargetProgress,
	key streamTargetKey,
	messages []message.Message,
	mcpDeclarations []message.ToolDefinition,
	result streamTargetAttemptResult,
) {
	if !result.hadRequestAttempt {
		return
	}
	targetProgress, ok := progress[key]
	if !ok || requestSnapshotContentChanged(
		targetProgress.snapshot.Messages,
		targetProgress.snapshot.MCPDeclarations,
		&RequestSnapshot{Messages: messages, MCPDeclarations: mcpDeclarations},
	) {
		targetProgress = contextLengthTargetProgress{
			snapshot: RequestSnapshot{
				Messages:        append([]message.Message(nil), messages...),
				MCPDeclarations: append([]message.ToolDefinition(nil), mcpDeclarations...),
			},
		}
	}
	targetProgress.attempts++
	if IsContextLengthExceeded(result.lastErr) {
		targetProgress.contextLengthAttempts++
	} else {
		targetProgress.contextLengthAttempts = 0
	}
	progress[key] = targetProgress
}

func contextLengthTargetProgressComplete(
	targets []streamRetryTarget,
	progress map[streamTargetKey]contextLengthTargetProgress,
	waits map[streamTargetKey]contextLengthTargetWait,
	exhausted, replayEchoRejected map[streamTargetKey]struct{},
	skippedProviders map[*ProviderConfig]string,
	attemptedThisRound map[streamTargetKey]struct{},
	now time.Time,
) bool {
	for _, target := range targets {
		key := target.key()
		if _, ok := exhausted[key]; ok {
			continue
		}
		if _, ok := replayEchoRejected[key]; ok {
			continue
		}
		if wait, ok := waits[key]; ok && now.Before(wait.recoveryAt) {
			if wait.quota {
				continue
			}
			// Ordinary rate-limit cooldowns only defer escalation while this
			// target still needs another real attempt. Once it has reached the
			// target-local evidence bound, the cooldown is just the next
			// round's pacing and must not add an extra recovery round.
			if progress[key].attempts < contextLengthRecoveryStreakRounds {
				return false
			}
		}
		if _, skipped := skippedProviders[target.provider]; skipped {
			if _, attempted := attemptedThisRound[key]; !attempted {
				continue
			}
		}
		if progress[key].attempts < contextLengthRecoveryStreakRounds {
			return false
		}
	}
	return true
}

func contextLengthExceededTargetProgressComplete(progress map[streamTargetKey]contextLengthTargetProgress) bool {
	for _, targetProgress := range progress {
		if targetProgress.contextLengthAttempts >= contextLengthRecoveryStreakRounds {
			return true
		}
	}
	return false
}

func messageSlicesContentEqual(a, b []message.Message) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	if len(a) != len(b) {
		return false
	}
	return reflect.DeepEqual(a, b)
}

func toolDefinitionSlicesContentEqual(a, b []message.ToolDefinition) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	if len(a) != len(b) {
		return false
	}
	return reflect.DeepEqual(a, b)
}

func requestSnapshotContentChanged(messages []message.Message, mcpDeclarations []message.ToolDefinition, snapshot *RequestSnapshot) bool {
	if snapshot == nil {
		return false
	}
	return !messageSlicesContentEqual(messages, snapshot.Messages) ||
		!toolDefinitionSlicesContentEqual(mcpDeclarations, snapshot.MCPDeclarations)
}

// completeStreamWithRetry walks the model pool (cursor-start entry + optional
// remaining entries) and, for each model, loops over keys until success, a permanent failure, or
// keys exhausted. Retriable API errors rotate keys; 401/403/429 force key
// rotation (OAuth refresh when possible for auth errors). Timeouts before any
// visible output mark the current key recovering so sibling models can still
// be tried; provider-wide connection-establishment failures skip sibling
// targets on that provider. Visible stream interruptions are retried by the
// caller on the same request, but never on the same credential within one
// retry round. Each round records the last target that actually reached the
// wire and starts the next round at its successor in configured order;
// cooling or skipped targets do not move that position.
func (c *Client) completeStreamWithRetry(
	ctx context.Context,
	startProvider *ProviderConfig,
	startImpl Provider,
	startModelID string,
	startMaxTokens int,
	startTuning RequestTuning,
	startVariant string,
	messages []message.Message,
	tools []message.ToolDefinition,
	mcpDeclarations []message.ToolDefinition,
	cb StreamCallback,
	fallbackEnabled bool,
	fallbackModels []FallbackModel,
	maxAttempts int,
	status *CallStatus,
	startRoutingGeneration uint64,
	routingChangedCh <-chan struct{},
	beforeFallback func(context.Context, []message.Message, FallbackModel) (*RequestSnapshot, error),
	beforeRetryRound func(context.Context, []message.Message) (*RequestSnapshot, error),
	prepareAttempt func(context.Context, RequestAttempt) (context.Context, error),
) (resp *message.Response, err error) {
	if startTuning.ResponsesSteer != nil {
		fallbackEnabled = false
		fallbackModels = nil
		maxAttempts = -1
	}
	var lastErr error
	var lastTerminalTargetErr error
	var pendingRoundPlan roundRetryWaitPlan
	var routeDiagnostics *retryDiagnosticsRecorder
	defer func() {
		if routeDiagnostics != nil {
			routeDiagnostics.finish(resp, err, ctx)
		}
	}()
	retryAt := make(map[streamTargetKey]time.Time)
	retryStates := make(map[streamTargetKey]*targetRetryState)
	// A relay-scoped rejection stays withheld while a sibling remains retriable.
	var withheldTerminalErr error
	var withheldTerminalProvider *ProviderConfig
	var requestDefectErr error
	var requestDefectProvider *ProviderConfig
	// pendingRollbackReason is non-empty while preserved partial output is
	// still on screen across targets and rounds. On any non-cancel exit the
	// preserved text must leave the screen: the turn failed, so a dangling
	// card would diverge from the session record. User cancellation
	// deliberately keeps the partial (the turn persists it as the interrupted
	// assistant message).
	var pendingRollback string
	defer func() {
		if pendingRollback == "" || cb == nil || err == nil || resp != nil {
			return
		}
		if errors.Is(err, context.Canceled) || executiongate.IsPaused(err) {
			return
		}
		cb(message.StreamDelta{
			Type: message.StreamDeltaRollback,
			Rollback: &message.RollbackDelta{
				Reason: err.Error(),
			},
		})
	}()
	abortIfCancelled := func() error {
		if err := executiongate.Check(ctx); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("LLM request aborted: %w", err)
		}
		if currentGeneration, invalidated := c.routingInvalidated(startRoutingGeneration); invalidated {
			return &RoutingInvalidatedError{StartedGeneration: startRoutingGeneration, CurrentGeneration: currentGeneration}
		}
		return nil
	}

	hardCap := false
	if maxAttempts < 0 {
		hardCap = true
		maxAttempts = -maxAttempts
	}
	if maxAttempts <= 0 {
		maxAttempts = 0
	}
	lastInputTokens := c.getLastInputTokens()
	outputCapSetting := c.getOutputTokenMax()
	systemPrompt := c.getSystemPrompt()
	variantForStart := validVariantForModel(startProvider, startModelID, startVariant)

	roundTargetStart := 0
	lastAttemptTargetIndex := -1
	replayEchoRejectedTargets := make(map[streamTargetKey]struct{})
	exhaustedTargets := make(map[streamTargetKey]struct{})
	replayStates := make(map[streamTargetKey]*targetReplayState)

	// Public CompleteStream defaults to unlimited attempts per target. Explicit
	// bounded callers pass a negative maxAttempts to request a per-target hard
	// cap; in the default mode, any retriable route keeps the pool alive even
	// if a sibling returned a terminal error later in the same round.
	retriableTargets := 0
	// Cross-round oversized evidence: a sibling quota/cooling failure keeps the
	// pool alive, so a single round rarely satisfies the all-attempted check.
	// Count repeated context-length failures and total attempts against each
	// target's own request shape. Long-term quota-deferred targets are excluded
	// so pool recovery stays bounded.
	contextLengthProgress := make(map[streamTargetKey]contextLengthTargetProgress)
	contextLengthTargetWaits := make(map[streamTargetKey]contextLengthTargetWait)
	var previousRoundEndSnapshot *RequestSnapshot
	staleSnapshotRetry := false
	for round := 0; ; round++ {
		staleSnapshotRetry = false
		// skippedProviders only applies within the current round. Provider-level
		// connection failures should skip sibling targets on the same provider for
		// this round, but the next round must probe again.
		skippedProviders := map[*ProviderConfig]string{}
		oversizeSeen := newOversizeRegistry()
		if err := abortIfCancelled(); err != nil {
			return nil, err
		}
		// Publish the upcoming target before waiting: the preceding round's last
		// failed target is no longer the model this request is preparing to use.
		startDisplayRef := providerModelRef(startProvider, startModelID)
		if variantForStart != "" {
			startDisplayRef += "@" + variantForStart
		}
		if fallbackEnabled && roundTargetStart > 0 && roundTargetStart <= len(fallbackModels) {
			fallback := fallbackModels[roundTargetStart-1]
			startDisplayRef = providerModelRef(fallback.ProviderConfig, fallback.ModelID)
			if fallback.Variant != "" {
				startDisplayRef += "@" + fallback.Variant
			}
		}
		c.noteAttemptModelRef(startDisplayRef)
		// Apply backoff delay only between full retry rounds.
		if round > 0 {
			waitingForCooling := pendingRoundPlan.cooling
			delay := pendingRoundPlan.delay
			if waitingForCooling {
				recovery := pendingRoundPlan.recovery
				log.Infof("waiting for API keys to cool before next LLM request round attempt=%v delay=%v recovery_in=%v error=%v", round+1, delay, recovery, lastErr)
				if cb != nil {
					if err := abortIfCancelled(); err != nil {
						return nil, err
					}
					// The countdown must promise when a request can really go
					// out, not when this round wakes up to re-probe the pool.
					emitStreamStatusDelta(cb, message.StatusDelta{Type: message.StatusDeltaCooling, Detail: recovery.Round(time.Second).String(), ModelRef: startDisplayRef, Deadline: time.Now().Add(recovery)})
					reportCoolingCause(cb, pendingRoundPlan.coolingCause)
				}
			} else {
				log.Infof("retrying LLM request round attempt=%v delay=%v error=%v", round+1, delay, lastErr)
				if cb != nil {
					if err := abortIfCancelled(); err != nil {
						return nil, err
					}
					status := message.StatusDelta{
						Type:     message.StatusDeltaRetrying,
						Detail:   fmt.Sprintf("round %d", round+1),
						ModelRef: startDisplayRef,
					}
					// The round sleeps a known delay before the next attempt goes
					// out (provider backoff, or the cooling window a target that
					// did not end the round reported). Attach it so the status bar
					// counts down to that attempt instead of showing only how long
					// the retry streak has run. A zero-delay round re-probes
					// immediately and has no deadline to promise.
					if wait := max(delay, pendingRoundPlan.recovery); wait > 0 {
						status.Deadline = time.Now().Add(wait)
					}
					emitStreamStatusDelta(cb, status)
				}
			}
			if err := abortIfCancelled(); err != nil {
				return nil, err
			}
			if delay > 0 {
				select {
				case <-time.After(delay):
				case <-routingChangedCh:
					if err := abortIfCancelled(); err != nil {
						return nil, err
					}
				case <-ctx.Done():
					return nil, fmt.Errorf("context cancelled during retry backoff: %w", ctx.Err())
				case <-executiongate.FromContext(ctx).Frozen():
					return nil, &executiongate.ErrSessionPaused{}
				}
			}
			if err := abortIfCancelled(); err != nil {
				return nil, err
			}
		}
		// roundHadRequestAttempt tracks whether this round reached the provider API
		// at least once. If every target fails key selection with NoUsableKeysError,
		// a full-round retry cannot make progress without external state changes.
		roundHadRequestAttempt := false
		roundAttemptSummary := streamRoundAttemptSummary{}
		roundAttemptedTargets := make(map[streamTargetKey]struct{})
		var roundFirstAttemptSnapshot *RequestSnapshot
		roundKeys := newRetryRoundKeyLedger()
		// A keyless provider has no KeyState for the round ledger, so remember
		// the target itself after its first real wire failure. Duplicate pool
		// entries for that target then wait for the next round instead of
		// sending the same unauthenticated request twice.
		keylessRoundAttempts := make(map[streamTargetKey]struct{})

		// Define the list of models to try in this round. The cursor-start entry
		// leads the first round; later rounds start at the successor of the last
		// target that actually reached the wire. Cooling and other pure skips do
		// not move that position.
		targets := c.buildStreamRetryTargets(
			startProvider,
			startImpl,
			startModelID,
			startMaxTokens,
			startTuning,
			variantForStart,
			outputCapSetting,
			fallbackEnabled,
			fallbackModels,
		)
		if routeDiagnostics == nil {
			routeDiagnostics = c.beginRetryDiagnostics(ctx, targets)
		}
		routeDiagnostics.setRound(round)
		retryRoundPrepared := false
		targetStart := roundTargetStart % len(targets)
		for offset := range targets {
			ti := (targetStart + offset) % len(targets)
			if err := abortIfCancelled(); err != nil {
				return nil, err
			}
			t := targets[ti]
			replayTarget := t.key()
			targetState := retryStates[replayTarget]
			if targetState == nil {
				targetState = &targetRetryState{}
				retryStates[replayTarget] = targetState
			}
			if _, attempted := keylessRoundAttempts[replayTarget]; attempted {
				delete(retryAt, replayTarget)
				routeDiagnostics.skip(round, ti, t, "keyless_failed_in_round", time.Time{})
				log.Infof("skipping model: keyless target already failed in this round provider=%v model=%v variant=%v", t.provider.Name(), t.modelID, t.variant)
				continue
			}
			if _, exhausted := exhaustedTargets[replayTarget]; exhausted {
				delete(retryAt, replayTarget)
				routeDiagnostics.skip(round, ti, t, "target_exhausted", time.Time{})
				continue
			}
			if _, rejected := replayEchoRejectedTargets[replayTarget]; rejected {
				delete(retryAt, replayTarget)
				routeDiagnostics.skip(round, ti, t, "replay_evidence_rejected", time.Time{})
				log.Infof("skipping model: target repeated replay evidence in this request provider=%v model=%v variant=%v", t.provider.Name(), t.modelID, t.variant)
				continue
			}
			if skipReason, ok := skippedProviders[t.provider]; ok {
				routeDiagnostics.skip(round, ti, t, "provider_skip_"+skipReason, time.Time{})
				log.Infof("skipping model: provider skipped for current round provider=%v model=%v reason=%v", t.provider.Name(), t.modelID, skipReason)
				continue
			}
			if hardCap && maxAttempts > 0 && targetState.attempts >= maxAttempts {
				delete(retryAt, replayTarget)
				routeDiagnostics.skip(round, ti, t, "target_attempt_budget_exhausted", time.Time{})
				continue
			}
			now := time.Now()
			if wait, ok := contextLengthTargetWaits[replayTarget]; ok {
				if !now.Before(wait.recoveryAt) {
					delete(contextLengthTargetWaits, replayTarget)
				} else if t.provider.KeyCount() == 0 {
					remaining := wait.recoveryAt.Sub(now)
					sleep := remaining
					if waitCap := coolingWaitCap(fallbackEnabled, fallbackModels); waitCap > 0 {
						sleep = min(sleep, waitCap)
					}
					delete(retryAt, replayTarget)
					routeDiagnostics.skip(round, ti, t, "context_length_recovery_wait", wait.recoveryAt)
					roundAttemptSummary.retriableTargets++
					roundAttemptSummary.retryWaitTargets = append(roundAttemptSummary.retryWaitTargets, roundRetryWaitTarget{
						key: replayTarget, provider: t.provider, observed: now,
						coolingWait: roundCoolingWait{sleep: sleep, recovery: remaining},
					})
					continue
				}
			}
			if oversizeSeen.seen(t.provider.Name(), t.modelID, t.variant) {
				routeDiagnostics.skip(round, ti, t, "oversize_seen", time.Time{})
				log.Infof("skipping model: oversize already confirmed for this provider/model target in this round provider=%v model=%v variant=%v", t.provider.Name(), t.modelID, t.variant)
				continue
			}
			if deadline, ok := retryAt[replayTarget]; ok {
				if time.Now().Before(deadline) {
					routeDiagnostics.skip(round, ti, t, "target_retry_wait", deadline)
					roundAttemptSummary.retriableTargets++
					continue
				}
				delete(retryAt, replayTarget)
			}
			// The target is fixed before request preparation and its status events.
			c.noteAttemptModelRef(t.displayRef())
			if !retryRoundPrepared && round > 0 && beforeRetryRound != nil {
				retryRoundPrepared = true
				snapshot, hookErr := beforeRetryRound(ctx, messages)
				if hookErr != nil {
					return nil, fmt.Errorf("update request before retry round: %w", hookErr)
				}
				if snapshot != nil {
					messages, mcpDeclarations = snapshot.Messages, snapshot.MCPDeclarations
					t.tuning.Anthropic.CacheBoundary = AnthropicCacheBoundary{}
					t.tuning.Anthropic.CacheLatestBoundary = AnthropicCacheBoundary{}
				}
			}
			if t.isFallback && beforeFallback != nil {
				snapshot, err := beforeFallback(ctx, messages, t.fallbackModel())
				if err != nil {
					return nil, fmt.Errorf("update request before fallback: %w", err)
				}
				if snapshot != nil {
					messages, mcpDeclarations = snapshot.Messages, snapshot.MCPDeclarations
					t.tuning.Anthropic.CacheBoundary = AnthropicCacheBoundary{}
					t.tuning.Anthropic.CacheLatestBoundary = AnthropicCacheBoundary{}
				}
			}
			messages = filterModelInvisibleMessages(messages)
			replayState := replayStates[replayTarget]
			if replayState == nil {
				replayState = &targetReplayState{}
				replayStates[replayTarget] = replayState
			}
			routeDiagnostics.startTarget(round, ti, t)
			targetResult, updatedLastInputTokens, targetErr := c.completeStreamTarget(streamTargetAttempt{
				ctx:              ctx,
				target:           t,
				round:            round,
				messages:         messages,
				tools:            tools,
				mcpDeclarations:  mcpDeclarations,
				cb:               cb,
				fallbackEnabled:  fallbackEnabled,
				fallbackModels:   fallbackModels,
				status:           status,
				systemPrompt:     systemPrompt,
				outputCapSetting: outputCapSetting,
				lastInputTokens:  lastInputTokens,
				abortIfCancelled: abortIfCancelled,
				oversizeSeen:     oversizeSeen,
				pendingRollback:  pendingRollback,
				prepareAttempt:   prepareAttempt,
				roundKeys:        roundKeys,
				replayState:      replayState,
			})
			routeDiagnostics.finishTarget(round, ti, t, targetResult, targetErr)
			if targetErr == nil && targetResult.requestDispatched && targetResult.lastErr != nil && t.provider.KeyCount() == 0 {
				keylessRoundAttempts[replayTarget] = struct{}{}
			}
			if targetResult.requestTimedOut {
				status.RequestTimedOut = true
				status.RequestTimedOutModelRef = t.displayRef()
			}
			if targetErr != nil {
				// An escalated preserved interruption carries the partial text
				// forward: the caller saves it as the interrupted assistant
				// message and resumes it. A pendingRollback still armed by an
				// earlier target (a thinking-only interruption that retried
				// silently) would make the deferred rollback above wipe that
				// text on the way out, so disarm it here.
				if IsPreservableStreamInterruption(targetErr) {
					pendingRollback = ""
				}
				if executiongate.IsPaused(targetErr) {
					return targetResult.resp, targetErr
				}
				if _, unknown := errors.AsType[*ResponsesSteerOutcomeUnknownError](targetErr); unknown {
					return targetResult.resp, targetErr
				}
				if unknown, ok := errors.AsType[*HostedOutcomeUnknownError](targetErr); ok {
					return unknown.Response, targetErr
				}
				return nil, targetErr
			} else {
				if targetResult.hadRequestAttempt || isHostedAdmissionError(targetResult.lastErr) {
					targetState.attempts++
				}
				if targetResult.hadRequestAttempt && targetResult.lastErr != nil {
					targetState.consecutiveFailures++
				}
				if t.tuning.ResponsesSteer != nil {
					if targetResult.lastErr != nil {
						return nil, targetResult.lastErr
					}
					if targetResult.resp != nil {
						return targetResult.resp, nil
					}
				}
				var connectDelay time.Duration
				if targetResult.reachedServer {
					targetState.connectFailures = 0
				} else if targetResult.connectPhaseFailure {
					targetState.connectFailures++
					connectDelay = failureRetryDelay(targetState.connectFailures)
				}
				lastInputTokens = updatedLastInputTokens
				if targetResult.lastErr != nil {
					lastErr = targetResult.lastErr
				}
				if targetResult.requestDispatched {
					lastAttemptTargetIndex = ti
				}
				if targetResult.resp == nil && targetResult.hadRequestAttempt {
					roundAttemptedTargets[replayTarget] = struct{}{}
					delete(contextLengthTargetWaits, replayTarget)
					recordContextLengthTargetProgress(contextLengthProgress, replayTarget, messages, mcpDeclarations, targetResult)
					if roundFirstAttemptSnapshot == nil {
						roundFirstAttemptSnapshot = &RequestSnapshot{
							Messages:        append([]message.Message(nil), messages...),
							MCPDeclarations: append([]message.ToolDefinition(nil), mcpDeclarations...),
						}
					}
				}
				if targetResult.pendingRoundWait.recovery > 0 {
					contextLengthTargetWaits[replayTarget] = contextLengthTargetWait{
						recoveryAt: time.Now().Add(targetResult.pendingRoundWait.recovery),
						quota:      quotaDeferredResult(targetResult),
					}
				}
				previous := roundAttemptSummary.retriableTargets
				terminalTarget := roundAttemptSummary.record(targetResult)
				if terminalTarget {
					lastTerminalTargetErr = lastErr
				}
				// A failure that already scheduled a request-shape recovery is
				// not a request-wide defect yet; the new shape must fail first.
				if !targetResult.requestRetryPending && !IsContextLengthExceeded(targetResult.lastErr) &&
					requestDefect(targetResult.lastErrProvider, targetResult.lastErr) {
					requestDefectErr = targetResult.lastErr
					requestDefectProvider = targetResult.lastErrProvider
				}
				if _, repeatedEcho := errors.AsType[*ReplayEvidenceEchoError](lastErr); repeatedEcho && !targetResult.requestRetryPending {
					replayEchoRejectedTargets[replayTarget] = struct{}{}
				} else if terminalTarget || targetResult.continuationExhausted {
					exhaustedTargets[replayTarget] = struct{}{}
				}
				budgetExhausted := hardCap && maxAttempts > 0 && targetState.attempts >= maxAttempts
				if roundAttemptSummary.retriableTargets > previous && !targetResult.continuationExhausted && !budgetExhausted {
					roundAttemptSummary.retryWaitTargets = append(roundAttemptSummary.retryWaitTargets, roundRetryWaitTarget{
						key: replayTarget, provider: t.provider, observed: time.Now(),
						failureCount: targetState.consecutiveFailures,
						connectDelay: connectDelay,
						coolingWait:  targetResult.pendingRoundWait, coolingCause: targetResult.coolingCause,
					})
				} else if budgetExhausted && roundAttemptSummary.retriableTargets > previous {
					roundAttemptSummary.retriableTargets--
				}
				if targetResult.hadRequestAttempt {
					roundHadRequestAttempt = true
				}
				if targetResult.skipProvider {
					skippedProviders[t.provider] = providerSkipReason(lastErr)
				}
				pendingRollback = targetResult.pendingRollbackReason
				if targetResult.resp != nil {
					return targetResult.resp, nil
				}
			}
		} // end targets loop
		routeDiagnostics.logRound(round)
		retriableTargets = roundAttemptSummary.retriableTargets
		if roundFirstAttemptSnapshot != nil {
			roundEndSnapshot := &RequestSnapshot{
				Messages:        append([]message.Message(nil), messages...),
				MCPDeclarations: append([]message.ToolDefinition(nil), mcpDeclarations...),
			}
			if roundAttemptSummary.lastContextLengthErr != nil && !roundAttemptSummary.requestRetryPending &&
				requestSnapshotContentChanged(
					roundFirstAttemptSnapshot.Messages,
					roundFirstAttemptSnapshot.MCPDeclarations,
					roundEndSnapshot,
				) &&
				(previousRoundEndSnapshot == nil || requestSnapshotContentChanged(
					previousRoundEndSnapshot.Messages,
					previousRoundEndSnapshot.MCPDeclarations,
					roundEndSnapshot,
				)) {
				staleSnapshotRetry = true
			}
			previousRoundEndSnapshot = roundEndSnapshot
		}
		if roundAttemptSummary.requestRetryPending {
			// A request-shape correction (echo continuation, ambiguity retry,
			// replay probe) is still waiting for its real attempt. Old oversized
			// evidence belongs to the previous shape and must not block it.
			contextLengthProgress = make(map[streamTargetKey]contextLengthTargetProgress)
		} else if roundAttemptSummary.contextLengthExceededTargets == 0 && roundAttemptSummary.attemptedTargets > 0 {
			// A round that reached the wire without an oversized rejection means
			// the request shape was not the blocker this time; give a fresh
			// evidence window to any later oversized rejection.
			contextLengthProgress = make(map[streamTargetKey]contextLengthTargetProgress)
		}
		allExhausted := len(targets) > 0
		for _, target := range targets {
			key := target.key()
			_, exhausted := exhaustedTargets[key]
			_, rejected := replayEchoRejectedTargets[key]
			if !exhausted && !rejected {
				allExhausted = false
				break
			}
		}
		if allExhausted {
			if fallbackEnabled && status != nil && status.FallbackTriggered {
				status.FallbackExhausted = true
			}
			if requestDefectErr != nil {
				return nil, requestDefectErr
			}
			if roundAttemptSummary.lastRelayRejectionErr != nil {
				return nil, roundAttemptSummary.lastRelayRejectionErr
			}
			if withheldTerminalErr != nil {
				return nil, withheldTerminalErr
			}
			return nil, lastErr
		}

		// Track that the full model pool was tried and all failed.
		if fallbackEnabled && status != nil && status.FallbackTriggered {
			status.FallbackExhausted = true
		}
		allAttemptedContextExceeded := roundAttemptSummary.allAttemptedTargetsContextLengthExceeded()
		mixedContextExhausted := roundAttemptSummary.lastContextLengthErr != nil &&
			roundAttemptSummary.contextLengthExceededTargets > 0 &&
			!roundAttemptSummary.requestRetryPending &&
			!allAttemptedContextExceeded &&
			contextLengthExceededTargetProgressComplete(contextLengthProgress) &&
			contextLengthTargetProgressComplete(
				targets,
				contextLengthProgress,
				contextLengthTargetWaits,
				exhaustedTargets,
				replayEchoRejectedTargets,
				skippedProviders,
				roundAttemptedTargets,
				time.Now(),
			)
		if !staleSnapshotRetry && (allAttemptedContextExceeded || mixedContextExhausted) {
			if len(targets) > 1 {
				log.Infof("context length exceeded without pool progress; returning for compaction recovery provider=%v model=%v input_tokens_est=%v mixed=%v required_attempts=%v", startProvider.Name(), startModelID, estimateRequestInputTokens(systemPrompt, messages, tools), mixedContextExhausted, contextLengthRecoveryStreakRounds)
			}
			emitStreamStatusDelta(cb, message.StatusDelta{
				Type:   message.StatusDeltaRetrying,
				Detail: "pool exhausted; compacting context",
				Reason: "context_length_exceeded",
			})
			if allAttemptedContextExceeded {
				return nil, &AllAttemptedCandidatesContextLengthExceededError{Inner: roundAttemptSummary.lastContextLengthErr}
			}
			return nil, &MixedCandidatesContextLengthExceededError{Inner: roundAttemptSummary.lastContextLengthErr}
		}
		if _, ok := errors.AsType[*NoUsableKeysError](lastErr); ok {
			if !roundHadRequestAttempt && len(targets) <= 1 {
				return nil, lastErr
			}
			log.Warnf("model pool exhausted with no usable keys; retrying full pool provider=%v model=%v had_request_attempt=%v error=%v", startProvider.Name(), startModelID, roundHadRequestAttempt, lastErr)
		}
		if requestDefectErr != nil && retriableTargets == 0 {
			log.Infof("request defect ended the retry walk after recoverable siblings were exhausted provider=%v error=%v", providerLogName(requestDefectProvider), requestDefectErr)
			return nil, requestDefectErr
		}
		if !staleSnapshotRetry && IsContextLengthExceeded(lastErr) && roundAttemptSummary.retriableTargets == 0 {
			return nil, lastErr
		}
		if roundAttemptSummary.lastRelayRejectionErr != nil {
			withheldTerminalErr = roundAttemptSummary.lastRelayRejectionErr
			withheldTerminalProvider = roundAttemptSummary.lastRelayRejectionProvider
		}
		if withheldTerminalErr != nil {
			if !terminalPoolFailureKeepsRetrying(withheldTerminalProvider, withheldTerminalErr, roundAttemptSummary.retriableTargets) {
				return nil, withheldTerminalErr
			}
			log.Infof("relay rejection withheld while sibling remains retriable provider=%v error=%v", providerLogName(withheldTerminalProvider), withheldTerminalErr)
		}
		// Key selection can overwrite the endpoint error without providing
		// another retry candidate. Preserve the error that exhausted the target.
		if requestDefectErr == nil && lastTerminalTargetErr != nil && len(retryAt) == 0 && len(roundAttemptSummary.retryWaitTargets) == 0 {
			return nil, lastTerminalTargetErr
		}
		activeTargets := countActiveRetryTargets(
			targets,
			retryStates,
			exhaustedTargets,
			replayEchoRejectedTargets,
			hardCap,
			maxAttempts,
		)
		pendingRoundPlan = roundAttemptSummary.nextRetryWaitPlan(activeTargets, retryAt)
		if roundHadRequestAttempt && lastAttemptTargetIndex >= 0 {
			roundTargetStart = (lastAttemptTargetIndex + 1) % len(targets)
		}
		if activeTargets == 0 ||
			(!staleSnapshotRetry && !shouldContinueRetryMode(lastErr) && retriableTargets == 0) {
			break
		}
	} // end attempts loop

	log.Errorf("LLM all retries exhausted max_attempts=%v provider=%v model=%v error=%v", maxAttempts, startProvider.Name(), startModelID, lastErr)
	if requestDefectErr != nil {
		return nil, requestDefectErr
	}
	return nil, lastErr
}
