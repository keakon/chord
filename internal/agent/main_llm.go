package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/keakon/golog"
	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/analytics"
	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/executiongate"
	"github.com/keakon/chord/internal/hook"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

type requestBatchState struct {
	mu           sync.Mutex
	sessionEpoch uint64
	sequence     uint64
}

func (s *requestBatchState) reserve(sessionEpoch, historyMax uint64) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessionEpoch != sessionEpoch {
		s.sessionEpoch = sessionEpoch
		s.sequence = historyMax
	} else if s.sequence < historyMax {
		s.sequence = historyMax
	}
	s.sequence++
	return s.sequence
}

func (s *requestBatchState) rollback(sessionEpoch, batch uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessionEpoch == sessionEpoch && s.sequence == batch {
		s.sequence--
	}
}

func (s *requestBatchState) current(sessionEpoch uint64) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessionEpoch != sessionEpoch {
		return 0
	}
	return s.sequence
}

func maxRequestBatch(messages []message.Message) uint64 {
	var maximum uint64
	for _, msg := range messages {
		maximum = max(maximum, msg.RequestBatch)
	}
	return maximum
}

// contextLengthExceededPendingCompactionError indicates that an LLM request
// requires context-length recovery and must wait for event-loop-owned context
// compaction before retrying.
type contextLengthExceededPendingCompactionError struct {
	inner            error
	selectedModelRef string
	runningModelRef  string
}

const requestProgressEmitMinInterval = 100 * time.Millisecond

func (e *contextLengthExceededPendingCompactionError) Error() string {
	return fmt.Sprintf("context length recovery required (compaction pending): %v", e.inner)
}

func (e *contextLengthExceededPendingCompactionError) Unwrap() error {
	return e.inner
}

func shouldEmitRequestProgress(now, lastEmitAt time.Time, bytes, events, lastBytes, lastEvents int64) bool {
	if lastEmitAt.IsZero() {
		return true
	}
	if bytes == lastBytes && events == lastEvents {
		return false
	}
	return now.Sub(lastEmitAt) >= requestProgressEmitMinInterval
}

// IsContextLengthExceededPendingCompaction reports whether err requires
// context-length recovery that should be suspended pending compaction.
func IsContextLengthExceededPendingCompaction(err error) bool {
	_, ok := errors.AsType[*contextLengthExceededPendingCompactionError](err)
	return ok
}

// modelNameFromRef extracts the model name from a provider/model reference.
// Examples: "sample/glm-5.1" → "glm-5.1", "provider/gpt-5.5" → "gpt-5.5",
// "glm-5.1" → "glm-5.1" (bare name returned as-is).
func modelNameFromRef(providerModelRef string) string {
	if idx := strings.LastIndex(providerModelRef, "/"); idx >= 0 && idx < len(providerModelRef)-1 {
		return providerModelRef[idx+1:]
	}
	return providerModelRef
}

// waitGitStatus blocks until the async git status fetch is done. The result
// is rendered into the session-context reminder's <env> block, which
// ensureSessionBuilt refreshes after this wait; it is not part of the stable
// system prompt, so no system-prompt refresh is needed.
func (a *MainAgent) waitGitStatus(ctx context.Context) {
	if a.gitStatusReady == nil {
		return
	}
	select {
	case <-a.gitStatusReady:
		a.gitStatusReady = nil
	case <-ctx.Done():
	}
}

func (a *MainAgent) ensureSessionBuilt(ctx context.Context) error {
	if err := a.prepareBusyResources(ctx); err != nil {
		return err
	}
	return a.ensureSessionBuiltWithoutPreparation(ctx)
}

func (a *MainAgent) prepareBusyResources(ctx context.Context) error {
	a.busyPreparationMu.RLock()
	busyPreparationHook := a.busyPreparationHook
	a.busyPreparationMu.RUnlock()
	if busyPreparationHook == nil {
		return nil
	}
	return busyPreparationHook(ctx)
}

// ensureSessionBuiltWithoutPreparation rebuilds the session surface after a
// session switch. The resource-preparation hook must only run once, before the
// switch commits, because running it again after the old session is frozen can
// turn a recoverable preparation error into a half-installed new session.
func (a *MainAgent) ensureSessionBuiltWithoutPreparation(ctx context.Context) error {
	if a.HasDeferredTools() {
		a.markRuntimeSurfaceDirty()
	}
	if a.sessionBuilt.Load() {
		// Common per-request path: the surface is already built. A pending
		// Memory commit is deliberately not applied here: it would rewrite the
		// session head and re-bill the whole conversation as uncached input.
		return nil
	}

	a.sessionInitMu.Lock()
	defer a.sessionInitMu.Unlock()

	if a.sessionBuilt.Load() {
		return nil
	}

	a.waitGitStatus(ctx)

	a.mcpReadyMu.Lock()
	mcpReady := a.mcpReady
	a.mcpReadyMu.Unlock()

	// Readiness gates can wait on network-bound work (remote MCP server
	// discovery), during which the turn is active but no request phase has
	// started. Emit a preparing activity per pending gate so the status bar
	// shows what the wait is on instead of appearing idle.
	gates := []struct {
		name  string
		ready chan struct{}
	}{
		{name: "AGENTS.md", ready: a.agentsMDReady},
		{name: "skills", ready: a.skillsReady},
		{name: "MCP servers", ready: mcpReady},
	}
	for _, gate := range gates {
		if gate.ready == nil {
			continue
		}
		select {
		case <-gate.ready:
		default:
			a.emitActivity(identity.MainAgentID, ActivityPreparing, "waiting for "+gate.name)
			select {
			case <-gate.ready:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}

	a.mcpServersPromptMu.Lock()
	pendingMCPTools := append([]tools.Tool(nil), a.pendingMCPTools...)
	pendingMCPReplace := a.pendingMCPReplace
	a.pendingMCPTools = nil
	a.pendingMCPReplace = false
	a.mcpServersPromptMu.Unlock()

	if pendingMCPReplace && a.tools != nil {
		a.tools.ReplaceMCPTools(pendingMCPTools)
	} else {
		for _, t := range pendingMCPTools {
			a.tools.Register(t)
		}
	}

	if !a.surfaceDirty.Load() {
		// First build of this surface: nothing is cached yet, so take any
		// pending Memory commit before the prompt reads its activation.
		a.applyLoadedMemory()
		a.refreshSystemPrompt()
		a.refreshSessionContextReminder()
		a.freezeToolSurface()
		a.sessionBuilt.Store(true)
		return nil
	}

	candidatePrompt := a.currentSystemPromptCandidate()
	candidateTools := llmToolDefinitionsFromVisibleTools(a.stableVisibleLLMTools())
	if a.currentLLMContextSurfaceMatches(candidatePrompt, candidateTools) {
		a.sessionBuilt.Store(true)
		a.surfaceDirty.Store(false)
		return nil
	}
	// The surface changes, so the cached prefix is lost anyway: this is the
	// moment to take a pending Memory commit. An activation flip changes the
	// Memory discipline and compact_context visibility, so rebuild the
	// candidate from the applied state.
	if _, flipped := a.applyLoadedMemory(); flipped {
		candidatePrompt = a.currentSystemPromptCandidate()
		candidateTools = llmToolDefinitionsFromVisibleTools(a.stableVisibleLLMTools())
	}
	a.installSystemPrompt(candidatePrompt)
	a.refreshSessionContextReminder()
	a.freezeToolSurfaceFromDefinitions(candidateTools)
	a.surfaceDirty.Store(false)
	a.sessionBuilt.Store(true)
	return nil
}

// resetSessionBuildState reinitializes the LLM surface at a session-head
// event. The new session run starts with cache-friendly dynamic MCP mounts
// available again — an empty session has no history to mis-anchor against.
// resetSessionBuildState drops the session-run build state so the next request
// rebuilds the surface. The mount reset re-baselines every currently enabled
// manual MCP tool into the top-level tools array on that build — the boundary
// cache is cold — and enablements after the boundary resume dynamic
// declarations.
func (a *MainAgent) resetSessionBuildState() {
	a.resetMCPMountSurface()
	// A new or restored session history has no cached prefix to protect.
	a.applyLoadedMemoryAtCacheBreak()
	// Otherwise the session reminder content is intentionally kept: it is
	// injected into every request, so there is no window where the prompt
	// loses its AGENTS.md/env block.
}

func (a *MainAgent) markRuntimeSurfaceDirty() {
	a.sessionBuilt.Store(false)
	a.surfaceDirty.Store(true)
}

func (a *MainAgent) currentSystemPromptCandidate() string {
	return a.buildSystemPrompt()
}

func (a *MainAgent) currentLLMContextSurfaceMatches(prompt string, defs []message.ToolDefinition) bool {
	a.llmMu.RLock()
	installed := a.installedSysPrompt
	a.llmMu.RUnlock()
	if prompt != installed {
		return false
	}
	frozen := a.frozenToolDefs.Load()
	if frozen == nil {
		return len(defs) == 0
	}
	return reflect.DeepEqual(*frozen, defs)
}

func (a *MainAgent) ensureMainModelPolicy() error {
	if !a.mainModelPolicyDirty.Load() {
		return nil
	}
	a.mainModelPolicyMu.Lock()
	if !a.mainModelPolicyDirty.Load() {
		a.mainModelPolicyMu.Unlock()
		return nil
	}
	if waitCh := a.mainModelPolicyBuild; waitCh != nil {
		a.mainModelPolicyMu.Unlock()
		// Never block the request path indefinitely on a background prewarm build.
		// If it takes too long, keep serving with the current client and let a later
		// turn retry policy refresh.
		select {
		case <-waitCh:
		case <-time.After(2 * time.Second):
			log.Warn("main model policy build wait timed out; proceeding with current client")
			return nil
		}
		a.mainModelPolicyMu.Lock()
		err := a.mainModelPolicyErr
		a.mainModelPolicyMu.Unlock()
		if err != nil && a.mainModelPolicyDirty.Load() {
			return err
		}
		return nil
	}
	waitCh := make(chan struct{})
	a.mainModelPolicyBuild = waitCh
	a.mainModelPolicyMu.Unlock()

	err := a.runMainModelPolicyBuild()

	a.mainModelPolicyMu.Lock()
	a.mainModelPolicyBuild = nil
	a.mainModelPolicyErr = err
	close(waitCh)
	a.mainModelPolicyMu.Unlock()
	if err != nil && a.mainModelPolicyDirty.Load() {
		return err
	}
	return nil
}

func (a *MainAgent) runMainModelPolicyBuild() error {
	for {
		retry, err := a.buildMainModelPolicy()
		if err != nil {
			return err
		}
		if !retry || !a.mainModelPolicyDirty.Load() {
			return nil
		}
	}
}

func (a *MainAgent) buildMainModelPolicy() (bool, error) {
	a.modelUpdateMu.Lock()
	if !a.mainModelPolicyDirty.Load() {
		a.modelUpdateMu.Unlock()
		return false, nil
	}
	epoch := a.mainModelPolicyEpoch
	factory := a.modelSwitchFactory
	a.llmMu.RLock()
	selectedRef := a.providerModelRef
	a.llmMu.RUnlock()
	activeCfg := a.currentActiveConfig()
	poolRefs, poolVariant := a.roleModelPoolSource(activeCfg)
	expectedPoolRefs := slices.Clone(poolRefs)
	a.modelUpdateMu.Unlock()

	if factory == nil {
		return false, nil
	}
	if strings.TrimSpace(selectedRef) == "" {
		return false, nil
	}

	client, modelName, ctxLimit, err := factory(selectedRef, poolRefs, poolVariant)
	if err != nil {
		a.modelUpdateMu.Lock()
		retry := a.mainModelPolicyEpoch != epoch && a.mainModelPolicyDirty.Load()
		a.modelUpdateMu.Unlock()
		if retry {
			return true, nil
		}
		return false, fmt.Errorf("prepare main-agent model policy for %q: %w", selectedRef, err)
	}
	if !a.installMainModelPolicyIfCurrent(epoch, selectedRef, activeCfg, expectedPoolRefs, poolVariant, client, modelName, ctxLimit) && client != nil {
		client.Close()
	}
	return true, nil
}

func (a *MainAgent) markMainModelPolicyDirty() {
	a.modelUpdateMu.Lock()
	a.mainModelPolicyEpoch++
	a.mainModelPolicyDirty.Store(true)
	a.modelUpdateMu.Unlock()
}

func (a *MainAgent) installMainModelPolicyIfCurrent(epoch uint64, selectedRef string, activeCfg *config.AgentConfig, poolRefs []string, poolVariant string, client *llm.Client, modelName string, ctxLimit int) bool {
	a.modelUpdateMu.Lock()
	defer a.modelUpdateMu.Unlock()

	if a.mainModelPolicyEpoch != epoch || !a.mainModelPolicyDirty.Load() {
		return false
	}
	cfg := a.currentActiveConfig()
	if cfg != activeCfg {
		return false
	}
	a.llmMu.RLock()
	currentRef := a.providerModelRef
	a.llmMu.RUnlock()
	if currentRef != selectedRef {
		return false
	}
	currentPoolRefs, currentPoolVariant := a.roleModelPoolSource(cfg)
	if currentPoolVariant != poolVariant || !slices.Equal(currentPoolRefs, poolRefs) {
		return false
	}
	a.applyServiceTierToClient(client)
	a.swapLLMClientWithRefLocked(client, modelName, ctxLimit, selectedRef)
	a.mainModelPolicyDirty.Store(false)
	return true
}

// PrewarmModelPolicy prepares the current main-agent model policy in the
// background so the first real LLM request doesn't pay the setup cost.
func (a *MainAgent) PrewarmModelPolicy() error {
	return a.ensureMainModelPolicy()
}

type mainLLMStreamState struct {
	pendingKeySwitch      bool
	pendingSwitchBack     bool
	announcedFallbackRef  string
	streamingPromoted     bool
	requestProgressBytes  int64
	requestProgressEvents int64
}

func (a *MainAgent) newMainLLMStreamReducer(llmClient *llm.Client, selectedRef, prevRunningRef string, turn *Turn, scrubThinkingMarkers bool, state *mainLLMStreamState, requestSeq uint64) *llmStreamReducer {
	if state == nil {
		state = &mainLLMStreamState{}
	}
	state.pendingSwitchBack = prevRunningRef != "" && prevRunningRef != selectedRef && modelNameFromRef(prevRunningRef) != modelNameFromRef(selectedRef)

	promoteStreamingActivity := func(source string) {
		if state.streamingPromoted {
			return
		}
		state.streamingPromoted = true
		a.emitActivity("main", ActivityStreaming, "")
	}

	emitConfirmedSwitchToast := func(confirmedRef string) {
		confirmedRef = strings.TrimSpace(confirmedRef)
		// A fallback attempt announces its target and reason when the retry loop
		// leaves the selected model, so a later key_confirmed only confirms that
		// target and has nothing new to report.
		switch {
		case state.pendingSwitchBack && confirmedRef != "" && modelNameFromRef(confirmedRef) == modelNameFromRef(selectedRef):
			a.emitToTUI(ToastEvent{Message: "Switched back to selected model", Level: "info"})
			state.pendingSwitchBack = false
			state.pendingKeySwitch = false
		case state.pendingKeySwitch:
			a.emitToTUI(ToastEvent{Message: "Switched key", Level: "info"})
			state.pendingKeySwitch = false
		}
	}

	streamReducer := &llmStreamReducer{}
	streamReducer.content = streamContentReducer{
		agentID:    "",
		turnID:     streamTurnID(turn),
		requestSeq: requestSeq,
		emit:       a.emitToTUI,
		appendPartialText: func(text string) {
			if turn != nil {
				turn.appendPartialText(text)
				turn.progress.text(text, time.Now())
			}
		},
		appendPartialResponsesOutput: func(item message.ResponsesOutputItem) {
			if turn != nil {
				turn.appendPartialResponsesOutput(item)
			}
		},
		scrubThinkingDelta:      scrubThinkingMarkers,
		scrubThinkingFinal:      scrubThinkingMarkers,
		emitThinkingStarted:     true,
		ignoreThinkingAfterText: true,
		closeThinkingOnText:     true,
		closeThinkingOnFinish:   true,
		thinkingCommitMode:      streamContentCommitEmpty,
		textFlushInterval:       defaultStreamTextFlushInterval,
		thinkingFlushInterval:   defaultStreamThinkingFlushInterval,
	}
	streamReducer.tool = streamToolDeltaReducer{
		agentID:  "",
		turn:     turn,
		registry: a.tools,
		// The streaming speculative policy decides with the same ruleset the
		// execution gate will use, YOLO transformation included.
		ruleset:      a.executionRuleset,
		syncHookGate: a.syncToolHooksConfigured,
		pathScope:    a.effectivePathScope(),
		emit:         a.emitToTUI,
		flushBeforeTool: func() {
			streamReducer.content.flushThinkingDelta()
			streamReducer.content.flushTextDelta()
		},
		promoteStreamingActivity: promoteStreamingActivity,
		recordToolUseEnd:         a.recordToolTraceToolUseEnd,
		discardSpeculativeOnRollback: func(turn *Turn, reason string) {
			a.discardSpeculativeStreamToolsAndClearToolTrace(turn, reason)
		},
		drainPartialOnRollback: true,
	}
	streamReducer.emitActivity = func(status *message.StatusDelta) {
		a.emitStatusActivity("main", status)
	}
	streamReducer.promoteStreamingActivity = promoteStreamingActivity
	var lastProgressEmitAt time.Time
	var lastProgressEmitBytes int64
	var lastProgressEmitEvents int64
	streamReducer.onProgress = func(progress *message.StreamProgressDelta) {
		state.requestProgressBytes = progress.Bytes
		state.requestProgressEvents = progress.Events
		now := time.Now()
		if shouldEmitRequestProgress(now, lastProgressEmitAt, state.requestProgressBytes, state.requestProgressEvents, lastProgressEmitBytes, lastProgressEmitEvents) {
			lastProgressEmitAt = now
			lastProgressEmitBytes = state.requestProgressBytes
			lastProgressEmitEvents = state.requestProgressEvents
			a.emitToTUI(RequestProgressEvent{AgentID: identity.MainAgentID, Bytes: state.requestProgressBytes, Events: state.requestProgressEvents})
		}
	}
	streamReducer.beforeStatus = func(status *message.StatusDelta) {
		// Retrying names an upcoming attempt. The display snapshot follows that
		// target immediately; budget changes still use their commit boundary.
		// Announce a different model before its first visible output arrives.
		if status.ModelRef == "" || status.Type != message.StatusDeltaRetrying {
			return
		}
		// Only treat as fallback if the model name differs from selected.
		// Same model name with different provider is effectively a key switch.
		if modelNameFromRef(status.ModelRef) == modelNameFromRef(selectedRef) {
			return
		}
		if status.ModelRef == state.announcedFallbackRef {
			return
		}
		state.announcedFallbackRef = status.ModelRef
		a.emitToTUI(ToastEvent{
			Message:  fallbackAttemptToastMessage(status.Reason, status.ModelRef),
			Level:    "warn",
			Category: toastCategoryFallback,
		})
	}
	streamReducer.onRateLimits = func(delta message.StreamDelta) {
		if delta.RateLimit != nil {
			a.updateRateLimitSnapshot(delta.RateLimit)
		}
	}
	streamReducer.onKeySwitched = func(ref string) {
		a.clearInlineRateLimitSnapshotForCurrentMainClient(ref)
		a.clearCurrentRateLimitSnapshot(ref)
		a.noteContextSurfaceIdentityChanged()
		state.pendingKeySwitch = true
		a.emitToTUI(KeyPoolChangedEvent{})
	}
	streamReducer.onKeyDeactivated = func(email, accountID string) {
		a.emitKeyStateChange(message.StreamDeltaKeyDeactivated, email, accountID)
	}
	streamReducer.onKeyInvalidated = func(email, accountID string) {
		a.emitKeyStateChange(message.StreamDeltaKeyInvalidated, email, accountID)
	}
	streamReducer.onKeyExpired = func(email, accountID string) {
		a.emitKeyStateChange(message.StreamDeltaKeyExpired, email, accountID)
	}
	streamReducer.onKeyConfirmed = func(status *message.StatusDelta) {
		// First visible token received on the current key: update key availability now.
		a.emitToTUI(KeyPoolChangedEvent{})
		confirmedRef := ""
		if status != nil {
			confirmedRef = status.ModelRef
		}
		// The confirmed ref is also the producer to credit if this round is
		// interrupted before it completes: the sidebar may realign to the sticky
		// cursor, but the partial reply came from this model.
		turn.noteProducingModelRef(confirmedRef)
		// Commit the producing model identity and its context budgets after
		// the first visible token.
		a.applyRunningModelRefIfCurrent(llmClient, confirmedRef, 0, 0)
		// Confirmed toasts must be keyed off the model that actually emitted output.
		emitConfirmedSwitchToast(confirmedRef)
	}
	streamReducer.onRetryError = func(err error, provider, model, maskedKey, accountID, email string) {
		a.recordRetryError(err, provider, model, maskedKey, accountID, email)
	}
	streamReducer.onError = func(text string) {
		log.Warnf("LLM stream error delta text=%v instance=%v", text, a.instanceID)
	}
	return streamReducer
}

// recordRetryError surfaces an intermediate API failure in the error panel.
// Compaction reuses it so a retry error its callback consumes is not silently
// dropped.
func (a *MainAgent) recordRetryError(err error, provider, model, maskedKey, accountID, email string) {
	a.emitToTUI(ErrorEvent{
		Err:       err,
		AgentID:   a.instanceID,
		Silent:    true,
		Provider:  provider,
		Model:     model,
		Key:       maskedKey,
		AccountID: accountID,
		Email:     email,
	})
}

// emitKeyStateChange announces a credential the provider permanently
// invalidated. kind is one of the message.StreamDeltaKey* invalidation deltas;
// compaction reuses it so an invalidation it noticed still reaches the user.
func (a *MainAgent) emitKeyStateChange(kind, email, accountID string) {
	switch kind {
	case message.StreamDeltaKeyDeactivated:
		a.emitToTUI(ToastEvent{Message: fmt.Sprintf("Account deactivated: %s", streamKeyIdentity(email, accountID)), Level: "error", Category: "oauth_account_deactivated"})
	case message.StreamDeltaKeyInvalidated:
		a.emitToTUI(ToastEvent{Message: fmt.Sprintf("Account invalidated: %s. Please sign in again.", streamKeyIdentity(email, accountID)), Level: "error", Category: "oauth_account_invalidated"})
	case message.StreamDeltaKeyExpired:
		a.emitToTUI(ToastEvent{Message: fmt.Sprintf("OAuth refresh token invalid: %s. Please sign in again.", streamKeyIdentity(email, accountID)), Level: "error", Category: "oauth_account_expired"})
	default:
		return
	}
	a.emitToTUI(KeyPoolChangedEvent{})
}

// callLLMForRequest runs one main-agent LLM request. requestSeq is the streaming
// segment the emitted deltas belong to, so a consumer can attribute them to the
// request that produced them; 0 marks a caller without an allocated segment
// (direct calls in tests). The production path passes the sequence allocated by
// spawnMainLLMResponseGoroutine.
func (a *MainAgent) callLLMForRequest(ctx context.Context, input llmRequestInput, requestSeq uint64) (*message.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	messages := input.Messages
	a.stateMu.RLock()
	diagnosticSession := a.sessionDir
	a.stateMu.RUnlock()
	observer := a.contextDiagnostics.begin(diagnosticSession, identity.MainAgentID, input.HistoryGeneration, int64(a.effectiveCompactionReservedInput()))

	if a.sessionExecutionPaused() {
		return nil, &executiongate.ErrSessionPaused{}
	}
	preparationCtx, finishPreparation := a.newSessionPreparationContext(ctx)
	defer finishPreparation()
	if err := a.ensureMainModelPolicy(); err != nil {
		return nil, err
	}
	if err := a.prepareMCPRequest(preparationCtx); err != nil {
		return nil, a.preparationError(err)
	}
	// Build the session's stable tool/system surface after applying any pending
	// model policy so edit/patch visibility is based on the model that will run.
	if err := a.ensureSessionBuilt(preparationCtx); err != nil {
		return nil, a.preparationError(err)
	}
	// Resolve the request's source identity once: this request can outlive its
	// preparation, and every later store must be attributed to the session and
	// durable history it was snapshotted from, not to whatever is live then.
	source := a.resolveRequestSource(input.requestSource())
	requestSessionEpoch := source.sessionEpoch
	requestBatch := a.requestBatches.reserve(requestSessionEpoch, maxRequestBatch(messages))
	var requestStarted atomic.Bool
	defer func() {
		if !requestStarted.Load() {
			a.requestBatches.rollback(requestSessionEpoch, requestBatch)
		}
	}()
	messages = projectSkillDiscoveryMessages(messages, a.skillActivationView())
	var projectionErr error
	messages, projectionErr = projectDirectoryInstructionHistory(messages, a.directoryInstructions.Load())
	if projectionErr != nil {
		return nil, projectionErr
	}
	// The prepared surface can share its backing array with input.Messages,
	// which the gate also hands to a concurrently started compaction draft, so
	// the request projections below copy on write instead of filtering in place.
	messages = filterQuestionStateMessages(a.prepareMessagesForLLMWithOptions(messages, true, source))
	observer.SetReduction(a.diagnosticReduction())
	if observation, ok := ctx.Value(questionRequestContextKey{}).(*questionRequestObservation); ok {
		messages = questionRequestContext(observation.projection, messages)
	}
	if repaired, dropped := message.RepairOrphanToolResults(messages); dropped > 0 {
		log.Warnf("dropping orphan tool result messages before LLM request dropped=%v", dropped)
		messages = repaired
	}

	// Snapshot llmClient and modelName under a brief read-lock so that a
	// concurrent SwapLLMClient cannot produce an inconsistent pair (e.g.
	// old client with new model name). All subsequent reads in this
	// function use the snapshot variables.
	llmClient, modelName, selectedRef, prevRunningRef := a.llmSnapshot()
	// Re-apply the session identity on the snapshot: a client installed before
	// the session directory was final (or by a path that predates it) would
	// otherwise send its first request without the Responses prompt-cache key
	// and client metadata some relays require.
	a.ensureLLMSessionIdentity(llmClient)
	filtered, dropped := filterUnsupportedBinaryPartsForModel(messages, llmClient)
	messages = filtered
	if dropped.any() {
		log.Warnf("dropping unsupported binary parts before LLM request kinds=%s", dropped.summary())
		if a.unsupportedPartToast.first(modelName, toastCategoryInput, dropped.summary()) {
			// Main-agent toasts carry no AgentID: the empty string is the main
			// agent, and the instance ID ("main-N") would make the TUI attribute
			// this notice to a SubAgent.
			a.emitToTUI(ToastEvent{Level: "warn", Message: "The current model does not support " + dropped.summary() + " input; attachments were ignored"})
		}
	}

	noticeRequestMessages := messages
	a.updatePreparedLLMRequestSurface(a.currentTurnID(), messages, source)

	mountMode := a.mcpToolMountMode()
	messages, fallbackMCPToolDefs, mountFellBack, mountReplayPositions := a.mountRuntimeMCPTools(messages, mountMode)
	if mountFellBack {
		a.activateMCPMountFallback()
		a.emitToTUI(ToastEvent{
			Message: "MCP declaration anchor could not be restored; using top-level tools for this session, so prompt-cache reuse may decrease",
			Level:   "warn",
		})
	}

	// Replay checkpoint file snapshots and append changed versions, only
	// after the prepared surface was remembered above: the overlay never enters
	// the durable history, so recording it in the stable-prefix shapes would
	// make the next request's raw snapshot fail prefix compatibility and
	// permanently disable incremental reduction reuse after the first
	// compaction.
	messages = a.injectCompactionFileContext(messages, llmClient.NextRequestModelRef())
	fileContextMessages := messages

	// Inject the meta user message carrying environment + workspace rules before
	// the first user message. Rules are delivered under a "# Workspace
	// Instructions" / <INSTRUCTIONS> self-identifying block. This is a
	// per-request overlay; it never enters ctxMgr or the session jsonl.
	beforeReminder := len(messages)
	messages = a.injectSessionContextReminder(messages)
	metaPrefixCount := len(messages) - beforeReminder

	beforeNotices := len(messages)
	modelRef := llmClient.NextRequestModelRef()
	messages = a.reconcilePressureNoticesForModel(messages, noticeRequestMessages, modelRef, llmClient.CompactionBudgetForModelRef(modelRef))
	if len(messages) != beforeNotices {
		// Removed notices shift source indices; the old explicit boundary no
		// longer names the prepared prefix. The latest boundary remains valid.
		a.setPreparedStablePrefixLen(0)
	}

	// Assemble per-turn model input. Durable SubAgent mailbox messages are
	// appended in the same conversation position persisted to ctxMgr; transient
	// runtime hints are appended after the conversation tail so they never
	// change the cacheable prompt prefix.
	tailOverlayCount := 0
	// A truncated-thinking prefix replays the model's own reasoning as a
	// wire-only assistant message immediately before the turn overlays, so the
	// recovery prompt below continues from where reasoning stopped. It is bound
	// to the producing model; takePendingThinkingReplayPrefix drops it when the
	// model pool moved or the target lost visible-reasoning support.
	if prefix := a.takePendingThinkingReplayPrefix(); prefix != nil {
		messages = append(messages, *prefix)
		tailOverlayCount++
	}
	overlays, overlayArtifactRefs := a.buildTurnOverlayMessagesWithArtifactRefs()
	overlays = a.appendStageBoundaryReminder(input, messages, overlays, modelRef)
	if len(overlays) > 0 {
		applied, overlayCount := applyTurnOverlayMessages(messages, overlays)
		messages = applied
		tailOverlayCount += overlayCount
	}

	// A first declaration retains its transient user tail for subsequent
	// replay, so those hints no longer count as a disposable suffix.
	messages = a.mountPendingRuntimeMCPDeclarations(messages, mountMode)
	messages = projectConsumedBackgroundResults(messages, "")
	tailOverlayCount = trailingTurnOverlayCount(messages)

	// Propagate prompt-cache placement as one-shot Anthropic hints. The stable
	// boundary index is computed against the prepared surface before the
	// key-file overlay and session-context reminder were inserted, so every
	// overlay message inserted before the boundary is added back to map it
	// onto the source message list supplied to the provider. Declaration
	// messages replayed ahead of the boundary shift it the same way.
	// Anthropic resolves both source indices after message merging.
	stableLen := a.consumePreparedStablePrefixLen()
	mountPrefixCount := 0
	for _, position := range mountReplayPositions {
		if position < stableLen {
			mountPrefixCount++
		}
	}
	metaPrefixCount += mountPrefixCount + compactionFileContextPrefixCount(fileContextMessages, stableLen+mountPrefixCount)
	a.applyAnthropicCacheHints(stableLen, metaPrefixCount, len(messages)-tailOverlayCount)

	// Emit early activity event so the TUI shows "connecting" immediately,
	// before the HTTP request starts.
	a.emitActivity("main", ActivityConnecting, "")

	compatCfg := llmClient.ThinkingToolcallCompat() // use snapshot for consistency with llmClient
	scrubThinkingMarkers := compatCfg != nil && compatCfg.EnabledValue()

	// Snapshot the turn pointer once so the stream callback never races with
	// setIdleAndDrainPending() clearing a.turn. The callback should only operate
	// on this snapshot (which may be nil).
	turn := a.currentTurn()
	turnID := uint64(0)
	if turn != nil {
		turnID = turn.ID
	}
	toolDefs := a.mainLLMToolDefinitions()
	if len(fallbackMCPToolDefs) > 0 {
		toolDefs = append(append([]message.ToolDefinition(nil), toolDefs...), sortedToolDefinitions(fallbackMCPToolDefs)...)
	}

	// The stream callback runs on the goroutine that owns the HTTP response
	// reader, so high-volume deltas stay best-effort while durable/structural
	// events are emitted through the shared reducer.
	streamState := &mainLLMStreamState{}
	streamReducer := a.newMainLLMStreamReducer(llmClient, selectedRef, prevRunningRef, turn, scrubThinkingMarkers, streamState, requestSeq)
	var confirmDispatch sync.Once
	var confirmProgressDispatch sync.Once
	confirmClaims := func() {
		if requestStarted.Load() {
			confirmDispatch.Do(func() {
				a.markOverlayClaimsDelivered()
				a.emitStagedLSPFollowup()
				a.confirmProgressNotice(turn)
				a.rememberPressureNoticeRequest(noticeRequestMessages, modelRef)
			})
		}
	}
	callback := func(delta message.StreamDelta) {
		confirmClaims()
		streamReducer.Handle(delta)
	}

	// Request-context telemetry helps diagnose oversized prompts without changing the request surface.
	if log.IsEnabledFor(golog.DebugLevel) {
		contributors := topContextContributors(a.ctxMgr, messages, 5)
		labels := make([]string, 0, len(contributors))
		for _, c := range contributors {
			labels = append(labels, contextContributorLabel(c))
		}
		stats := a.preparedContextReductionStatsForTurn(turnID)
		if turnID == 0 && isZeroContextReductionStats(stats) {
			stats = a.currentMainContextReductionStats()
		}
		a.llmMu.RLock()
		installedPrompt := a.installedSysPrompt
		a.llmMu.RUnlock()
		fallbackRebuilds, fallbackReuses := a.FallbackSurfaceCounts()
		log.Debugf("LLM request context contributors messages=%v estimated_tokens=%v reduction_messages=%v reduction_bytes=%v reduction_tokens_before=%v reduction_tokens_after=%v reduction_tokens_saved=%v reduction_saved_delta=%v reduction_protected=%v reduction_protect_reason=%v reduction_reused_stable=%v reduction_reuse_reason=%v previous_model=%v model_changed=%v model_run_length=%v reduction_by_tool_rule=%v reduction_skipped_by_reason=%v reduction_over_compression=%v reduction_by_retention_level=%v reduction_protected_read_tokens=%v reduction_unrecoverable=%v archive_reads=%v archive_read_failures=%v evidence_rebuild_us=%v evidence_files=%v evidence_observations=%v evidence_current=%v evidence_stale=%v evidence_superseded=%v fallback_surface_rebuilds=%v fallback_surface_reuses=%v top=%v", len(messages), llm.EstimateRequestInputTokens(installedPrompt, messages, toolDefs), stats.Messages, stats.Bytes, stats.TokensBefore, stats.TokensAfter, stats.TokensSaved, stats.SavedDelta, stats.Protected, stats.ProtectReason, stats.ReusedStable, stats.ReuseReason, stats.PreviousModel, stats.ModelChanged, stats.ModelRunLength, stats.ByToolAndRule, stats.SkippedByReason, stats.OverCompression, stats.ByRetentionLevel, stats.ProtectedReadTokens, stats.UnrecoverableReductions, stats.ArchiveReads, stats.ArchiveReadFailures, stats.EvidenceRebuildDurationUS, stats.EvidenceFiles, stats.EvidenceObservations, stats.EvidenceCurrent, stats.EvidenceStale, stats.EvidenceSuperseded, fallbackRebuilds, fallbackReuses, labels)
	}

	// Hook: on_before_llm_call (before LLM call).
	hookResult, hookErr := a.fireHook(preparationCtx, hook.OnBeforeLLMCall, turnID, map[string]any{
		"model":         modelName,
		"message_count": len(messages),
	})
	if a.sessionExecutionPaused() {
		return nil, &executiongate.ErrSessionPaused{}
	}
	if hookErr != nil {
		log.Warnf("on_before_llm_call hook error error=%v", hookErr)
	} else if hookResult != nil {
		switch hookResult.Action {
		case hook.ActionBlock:
			msg := "blocked by on_before_llm_call hook"
			if hookResult.Message != "" {
				msg = hookResult.Message
			}
			return nil, fmt.Errorf("LLM request %s", msg)
		case hook.ActionModify:
			log.Warn("on_before_llm_call hook returned modify action; modifying LLM requests is not supported, continuing")
		}
	}

	releaseLLM, err := a.governor.acquireLLM(preparationCtx, selectedRef)
	if err != nil {
		return nil, a.preparationError(fmt.Errorf("acquire LLM request capacity: %w", err))
	}
	defer releaseLLM()
	// Transport evidence confirms dispatch. A rejected request keeps its
	// pressure claims available; governor admission alone sends no request.
	requestCtx := llm.WithRequestStarted(ctx, func() {
		requestStarted.Store(true)
		if turn != nil && turn.progress.stagedForDispatch() {
			confirmProgressDispatch.Do(func() {
				a.sendEvent(Event{
					Type:   eventProgressNoticeDispatch,
					TurnID: turnID,
					Payload: progressNoticeDispatchEvent{
						turn: turn, sessionEpoch: requestSessionEpoch,
					},
				})
			})
		}
	})
	// Model/cooldown wall-clock segmentation for the TIME section: the segment
	// spans acquireLLM success through CompleteStream return (success or
	// error), so hook-blocked / governor-rejected / zero-delta requests still
	// settle. Cooldown intervals are split off via the activity feed below.
	wallReq := a.walltime.startRequestAt(identity.MainAgentID, a.currentAgentName(), turnID)
	if wallReq != nil {
		defer wallReq.finish()
		wallReq.wireStreamReducer(streamReducer)
	}
	usageTarget := requestUsageTarget(wallReq)
	usageAttr := usageAttribution{
		AgentID:          identity.MainAgentID,
		AgentKind:        identity.MainAgentID,
		AgentName:        a.currentAgentName(),
		Purpose:          analytics.UsagePurposeChat,
		TurnID:           turnID,
		SelectedModelRef: selectedRef,
	}
	requestOptions := llm.CompleteStreamOptions{
		OnContinuationUsage:    a.continuationUsageObserver(llmClient, usageTarget, usageAttr),
		OnDiscardedFirstOutput: a.discardedFirstOutputObserver(usageTarget, usageAttr),
		Diagnostics:            observer,
		PrepareAttempt:         prepareDirectoryInstructionAttempt(a.directoryInstructions.Load(), requestSeq),
		NativeTools:            a.nativeRequestPolicy(turn, usageTarget),
		MCPDeclarations:        a.effectiveRuntimeMCPDeclarations(),
		BeforeFallback: func(fallbackCtx context.Context, requestMessages []message.Message, fallback llm.FallbackModel) (*llm.RequestSnapshot, error) {
			requestMessages = a.releasePendingMCPMounts(requestMessages)
			tailOverlayCount = trailingTurnOverlayCount(requestMessages)
			updatedMessages, updateErr := a.updateMainLLMRequestBeforeFallback(fallbackCtx, turnID, requestMessages, tailOverlayCount, fallback)
			if updateErr != nil {
				return nil, updateErr
			}
			snapshot := a.finishMCPBoundaryRequest(updatedMessages)
			messages = snapshot.Messages
			a.refreshArtifactReaderBinding(turn, snapshot.Messages)
			observer.SetReduction(a.diagnosticReduction())
			tailOverlayCount = trailingTurnOverlayCount(messages)
			return snapshot, nil
		},
		BeforeRetryRound: func(retryCtx context.Context, requestMessages []message.Message) (*llm.RequestSnapshot, error) {
			requestMessages = a.releasePendingMCPMounts(requestMessages)
			tailOverlayCount = trailingTurnOverlayCount(requestMessages)
			updatedMessages, updateErr := a.updateMainLLMRequestBeforeRetryRound(retryCtx, turnID, requestMessages, tailOverlayCount)
			if updateErr != nil {
				return nil, updateErr
			}
			snapshot := a.finishMCPBoundaryRequest(updatedMessages)
			messages = snapshot.Messages
			a.refreshArtifactReaderBinding(turn, snapshot.Messages)
			observer.SetReduction(a.diagnosticReduction())
			tailOverlayCount = trailingTurnOverlayCount(messages)
			return snapshot, nil
		},
	}
	if turn != nil {
		visibleToolNames := toolNamesFromDefinitions(toolDefs)
		for _, def := range requestOptions.MCPDeclarations {
			visibleToolNames[tools.NormalizeName(def.Name)] = struct{}{}
		}
		artifactIDs := artifactIDsForRequest(messages, visibleToolNames, overlayArtifactRefs)
		turn.setToolRequestBinding(toolRequestBinding{
			sessionDir:         a.SessionDir(),
			projectSessionsDir: a.artifactProjectSessionsDir(),
			contentRoot:        a.ContentRoot(),
			sessionEpoch:       requestSessionEpoch,
			visibleToolNames:   visibleToolNames,
			artifactIDs:        artifactIDs,
			ruleset:            a.executionRuleset(),
			pathScope:          a.effectivePathScope(),
		})
	}
	llmCtx := llm.WithResponsesTurnState(requestCtx, a.currentTurnResponsesState())
	if turn != nil && turn.ResponsesSteer != nil {
		llmCtx = llm.WithResponsesSteerSession(llmCtx, turn.ResponsesSteer, turn.responsesSteerContinuation.Load())
	}
	resp, err := llmClient.CompleteStreamWithOptions(llmCtx, messages, toolDefs, callback, requestOptions)
	if err == nil {
		if observation, ok := ctx.Value(questionRequestContextKey{}).(*questionRequestObservation); ok {
			for _, id := range questionResultsInMessages(messages) {
				if observation.projection.unconsumed[id] {
					observation.results = append(observation.results, id)
				}
			}
		}
	}
	confirmClaims()
	completeStreamReturnedAt := time.Now()
	a.recordToolTraceCallLLMReturned(turn, completeStreamReturnedAt)
	if err == nil && turn != nil {
		a.recordTurnStreamingToolUseEnd(turn, time.Now())
	}
	// Settle the walltime segment before the flush events so the TUI
	// re-render they trigger already sees the updated TIME buckets;
	// finishing at return would leave the sidebar stale until the next
	// unrelated event. finish() is idempotent, so the deferred call
	// below is a no-op here.
	if wallReq != nil {
		wallReq.finish()
	}
	// Final flush: emit any text accumulated in the last batch window.
	// This is the critical path for burst-delivery proxies that send all
	// chunks within a few milliseconds — without this flush the last
	// portion of the response would be dropped from the TUI display even
	// though it is already persisted to the JSONL log. If the stream ends
	// while still thinking, close that block before flushing any following
	// text so the viewport order stays stable.
	streamReducer.Finish()
	a.emitToTUI(RequestProgressEvent{AgentID: identity.MainAgentID, Bytes: streamState.requestProgressBytes, Events: streamState.requestProgressEvents, Done: true})
	if err != nil {
		if executiongate.IsPaused(err) {
			return resp, err
		}
		if llm.IsNativeToolError(err) {
			return nil, err
		}
		// Terminal failure realigns the budget identity to the next cursor head.
		// A context-length recovery suspension keeps its committed target because
		// the resumed request must be rebuilt against that same window and
		// compaction line. Both gate flags are read once: the classification here
		// and the recovery branch below must not disagree when a compaction starts
		// or finishes between the two reads.
		compactionRunning := a.IsCompactionRunning()
		autoCompactEnabled := a.ctxMgr.IsAutoCompactEnabled()
		recoveryRequired := (turn == nil || turn.ResponsesSteer == nil || !turn.ResponsesSteer.WriteAttempted()) &&
			llm.IsContextLengthRecoveryRequired(err)
		resumesPendingCompaction := recoveryRequired && (compactionRunning || autoCompactEnabled)
		if !resumesPendingCompaction {
			a.syncRunningModelRefToCursorHead(llmClient)
		}
		// Skip fallback exhausted toast for context cancellation (user CancelCurrentTurn).
		// All cancel-path errors use %w wrapping around ctx.Err(), so errors.Is
		// reliably detects user-initiated cancellation regardless of retry state.
		if errors.Is(err, context.Canceled) {
			return nil, fmt.Errorf("LLM stream failed: %w", err)
		}
		callStatus := llmClient.LastCallStatus()
		if requestStarted.Load() && callStatus.RequestTimedOut {
			a.modelUpdateMu.Lock()
			a.llmMu.Lock()
			if a.llmClient == llmClient {
				if a.ctxMgr.NoteMissingUsageForModel(callStatus.RequestTimedOutModelRef) {
					a.usageObservationModelRef = callStatus.RequestTimedOutModelRef
				}
			}
			a.llmMu.Unlock()
			a.modelUpdateMu.Unlock()
		}
		// If context-length recovery is required, suspend behind an in-flight
		// compaction or proactively start oversize-driven compaction when auto
		// compact is enabled.
		if recoveryRequired {
			if compactionRunning {
				log.Infof("LLM context length recovery required while compaction running; suspending LLM call error=%v", err)
				return nil, &contextLengthExceededPendingCompactionError{
					inner:            err,
					selectedModelRef: selectedRef,
					runningModelRef:  callStatus.RunningModelRef,
				}
			}
			if autoCompactEnabled {
				log.Infof("LLM context length recovery required; requesting oversize-driven compaction on the event loop error=%v", err)
				return nil, &contextLengthExceededPendingCompactionError{
					inner:            err,
					selectedModelRef: selectedRef,
					runningModelRef:  callStatus.RunningModelRef,
				}
			}
			detail := "context length recovery is still required after mixed candidate failures"
			if llm.IsAllAttemptedCandidatesContextLengthExceeded(err) {
				detail = "all attempted candidate models exceeded the current context"
			}
			return nil, fmt.Errorf("LLM stream failed: %s and automatic context compaction is not enabled; run /compact, reduce the active context, or enable automatic context compaction: %w", detail, err)
		}
		if callStatus.FallbackTriggered && callStatus.FallbackExhausted {
			a.emitToTUI(ToastEvent{
				Message: "Fallback chain exhausted",
				Level:   "error",
			})
		}
		// A provider SSE error event that explicitly signals an upstream/gateway
		// stream interruption is an upstream-side outage: same-key retries and
		// replay-compat probes are already exhausted by the LLM layer. Surface
		// an actionable error card instead of a bare API message.
		if llm.IsUpstreamStreamFailure(err) {
			return nil, fmt.Errorf("LLM stream failed: the upstream/gateway interrupted the model stream; this is an upstream-side outage, not a request issue — retry later or switch to another model: %w", err)
		}
		return nil, fmt.Errorf("LLM stream failed: %w", err)
	}
	resp.RequestBatch = requestBatch

	callStatus := llmClient.LastCallStatus()
	callStatus.RunningModelRef = strings.TrimSpace(callStatus.RunningModelRef)
	if callStatus.RunningModelRef == "" {
		callStatus.RunningModelRef = selectedRef
	}
	a.llmMu.Lock()
	a.previousLLMModelRef = prevRunningRef
	a.llmMu.Unlock()
	// The response proves the switch: apply the identity with the limits the
	// client recorded for that same target.
	a.applyRunningModelRefIfCurrent(llmClient, callStatus.RunningModelRef, callStatus.RunningContextLimit, callStatus.RunningInputLimit)
	a.recordLLMModelRun(callStatus.RunningModelRef)

	if callStatus.FallbackTriggered && callStatus.RunningModelRef != "" &&
		callStatus.RunningModelRef != selectedRef && callStatus.RunningModelRef != prevRunningRef {
		reason := callStatus.FallbackReason
		if reason == "" {
			reason = "error"
		}
		log.Warnf("switched to fallback model reason=%v from=%v to=%v", reason, selectedRef, callStatus.RunningModelRef)
	}
	if prevRunningRef != "" && prevRunningRef != selectedRef && callStatus.RunningModelRef == selectedRef {
		log.Infof("switched back to selected model model=%v", selectedRef)
	}

	// Publish the size observation with its model owner under the same locks
	// used by model switches and model-specific readers.
	a.modelUpdateMu.Lock()
	a.llmMu.Lock()
	currentClient := a.llmClient == llmClient
	if resp.Usage != nil {
		if currentClient {
			if a.ctxMgr.UpdateFromUsageForModel(callStatus.RunningModelRef, *resp.Usage) {
				a.usageObservationModelRef = callStatus.RunningModelRef
			}
		}
	} else if currentClient {
		if a.ctxMgr.NoteMissingUsageForModel(callStatus.RunningModelRef) {
			a.usageObservationModelRef = callStatus.RunningModelRef
		}
	}
	a.llmMu.Unlock()
	a.modelUpdateMu.Unlock()
	decision := a.ctxMgr.AutoCompactDecision()
	decisionFields := fmt.Sprintf("last_input_tokens=%v estimated_input_tokens=%v effective_input_tokens=%v usage_state=%v threshold_tokens=%v input_budget=%v reserved_input=%v usable_input_budget=%v compaction_budget=%v usable_compaction_budget=%v threshold=%v selected_model=%v running_model=%v turn_id=%v", decision.LastInputTokens, decision.EstimatedInputTokens, decision.EffectiveInputTokens, decision.UsageState, decision.ThresholdTokens, decision.InputBudget, decision.ReservedInput, decision.UsableInputBudget, decision.CompactionBudget, decision.UsableCompactionBudget, decision.Threshold, selectedRef, callStatus.RunningModelRef, turnID)
	// Suspicious-but-successful response: normalized input exceeds the local
	// budget yet the provider succeeded. Keep the successful result and leave
	// this as a diagnostic: never replay or discard the answer, and never arm
	// from here. Arming stays with the threshold crossing below — with a
	// positive threshold an over-budget prompt already reads as ShouldCompact
	// there, while threshold <= 0 means the user disabled automatic compaction
	// and this observation must not override it. Normalization must use
	// fullPromptTokens (cache reads are already inside input on most wires;
	// adding them again double-counts).
	if resp.Usage != nil && decision.UsableInputBudget > 0 {
		if fullPrompt, known := message.ContextPromptTokens(*resp.Usage); known && fullPrompt > decision.UsableInputBudget {
			log.Debugf("successful response exceeded local input budget full_prompt_tokens=%v usable_input_budget=%v %v", fullPrompt, decision.UsableInputBudget, decisionFields)
		}
	}
	// The requested line marks a new request instance: arming only transitions
	// once per threshold crossing, so a response that still reads as crossing
	// while the same request is armed — a compaction run in flight, or a draft
	// waiting for its continuation barrier — logs at Debug. Counting those as
	// further requests reads as a retriggering loop that is not happening.
	if decision.ShouldCompact {
		if a.armUsageDrivenAutoCompactRequest() {
			log.Infof("automatic context compaction requested %v", decisionFields)
		} else {
			log.Debugf("automatic context compaction already requested %v", decisionFields)
		}
	} else {
		log.Debugf("automatic context compaction not requested %v", decisionFields)
	}

	// Record token usage plus cache-attribution diagnostics: how many tokens
	// the previous request to this same ref should have kept cacheable, and the
	// resolved cache_outcome class separating chord-side prefix mutations from
	// suspected provider-side cache loss. Also feed the observed hit into the
	// session cache hit-rate tracker.
	requestSentAt := callStatus.RunningAttemptAt
	if requestSentAt.IsZero() {
		requestSentAt = time.Now()
	}
	var cacheDiag map[string]string
	if resp.Usage == nil || resp.Usage.Context == nil {
		cacheDiag = a.noteCacheExpectation(callStatus.RunningModelRef, messages, tailOverlayCount, a.computeToolDefinitionHash(), requestSentAt, resp.Usage)
		a.observedCacheHit(callStatus.RunningModelRef, resp.Usage)
	} else {
		cacheDiag = map[string]string{"native_continuation": "true"}
	}
	if reductionDiag := a.contextReductionDiagnosticForTurn(turnID); reductionDiag != nil {
		if cacheDiag == nil {
			cacheDiag = make(map[string]string)
		}
		maps.Copy(cacheDiag, reductionDiag)
	}
	if resp.NativeTools == nil && !resp.UsageReported {
		a.recordUsage(usageAttribution{
			AgentID:          identity.MainAgentID,
			AgentKind:        identity.MainAgentID,
			AgentName:        a.currentAgentName(),
			Purpose:          analytics.UsagePurposeChat,
			TurnID:           turnID,
			SelectedModelRef: selectedRef,
			RunningModelRef:  callStatus.RunningModelRef,
		}, resp.Usage, callStatus.ServiceTier, cacheDiag, responseUsageTiming(resp))
	}

	// Hook: on_after_llm_call (after LLM call).
	inputTok, outputTok := 0, 0
	if resp.Usage != nil {
		inputTok = resp.Usage.InputTokens
		outputTok = resp.Usage.OutputTokens
	}
	hookCtxData := map[string]any{
		"model":         modelName,
		"input_tokens":  inputTok,
		"output_tokens": outputTok,
		"tool_calls":    len(resp.ToolCalls),
	}
	if len(resp.ToolCalls) > 0 {
		callIDs := make([]string, 0, len(resp.ToolCalls))
		for _, tc := range resp.ToolCalls {
			if strings.TrimSpace(tc.ID) != "" {
				callIDs = append(callIDs, tc.ID)
			}
		}
		a.hooksWg.Add(1)
		go func(callIDs []string) {
			defer a.hooksWg.Done()
			hookResult, hookErr := a.fireHook(a.parentCtx, hook.OnAfterLLMCall, turnID, hookCtxData)
			finishedAt := time.Now()
			for _, callID := range callIDs {
				a.recordToolTraceOnAfterLLMCallDone(callID, finishedAt)
			}
			if hookErr != nil {
				log.Warnf("on_after_llm_call hook error error=%v", hookErr)
				return
			}
			if hookResult == nil {
				return
			}
			switch hookResult.Action {
			case hook.ActionBlock:
				log.Warnf("on_after_llm_call hook returned block; ignored in background execution message=%v", hookResult.Message)
			case hook.ActionModify:
				log.Warn("on_after_llm_call hook returned modify action; modifying LLM responses is not supported, continuing")
			}
		}(callIDs)
	} else {
		a.hooksWg.Go(func() {
			if hookResult, hookErr := a.fireHook(a.parentCtx, hook.OnAfterLLMCall, turnID, hookCtxData); hookErr != nil {
				log.Warnf("on_after_llm_call hook error error=%v", hookErr)
			} else if hookResult != nil {
				switch hookResult.Action {
				case hook.ActionBlock:
					log.Warnf("on_after_llm_call hook returned block; ignored in background execution message=%v", hookResult.Message)
				case hook.ActionModify:
					log.Warn("on_after_llm_call hook returned modify action; modifying LLM responses is not supported, continuing")
				}
			}
		})
	}

	// Notify TUI consumers so usage displays update after each LLM round
	// (including tool-call rounds), not only on IdleEvent.
	a.emitToTUI(UsageUpdatedEvent{})

	return resp, nil
}

func (a *MainAgent) thinkingToolcallCompat() *config.ThinkingToolcallCompatConfig {
	client, _, _, _ := a.llmSnapshot()
	if client == nil {
		return nil
	}
	return client.ThinkingToolcallCompat()
}

// llmSnapshot returns a consistent point-in-time view of the LLM fields under
// llmMu so concurrent SwapLLMClient / SwitchModel cannot tear apart a reader.
func (a *MainAgent) llmSnapshot() (client *llm.Client, modelName, providerRef, runningRef string) {
	if a == nil {
		return nil, "", "", ""
	}
	a.llmMu.RLock()
	defer a.llmMu.RUnlock()
	return a.llmClient, a.modelName, a.providerModelRef, a.runningModelRef
}
