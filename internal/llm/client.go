package llm

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/executiongate"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/modelcompat"
)

// DefaultOutputTokenMax is the global cap on requested output tokens.
// The effective request still uses the smaller model output limit and is
// dynamically reduced when the remaining context window cannot fit 64K.
// Users can override this cap via max_output_tokens in config.
const DefaultOutputTokenMax = 64000

// DefaultStreamRetryRounds is retained for explicit bounded retry calls in
// tests/internal helpers. The public streaming path now defaults to infinite
// round retries, with generated round backoff still capped at 1 minute.
const DefaultStreamRetryRounds = 3

// FallbackModel describes an entry in the ordered model pool used by the
// client. Requests start from the current sticky cursor and only advance to the
// next entry when the current entry fails.
type FallbackModel struct {
	ProviderConfig   *ProviderConfig
	ProviderImpl     Provider
	ModelID          string
	MaxTokens        int
	ContextLimit     int    // from ModelConfig.Limit.Context
	InputLimit       int    // fixed input-side override; when zero the client derives the current budget from model limits/output cap
	DeriveInputLimit bool   // when true, re-derive InputLimit from the current output cap and use InputLimit only as a fallback cache
	Variant          string // named variant to apply; empty or undefined = use model defaults
}

// Client is the high-level LLM client that handles retries and key selection.
type Client struct {
	executionGate          *executiongate.Gate
	executionOwner         string
	mu                     sync.RWMutex
	provider               *ProviderConfig
	providerImpl           Provider
	modelID                string
	maxTokens              int
	outputTokenMax         int // global output token cap (Layer 1); 0 means use DefaultOutputTokenMax
	streamRetryRounds      int // hard cap on public CompleteStream retry rounds; 0 means retry until success/cancel
	terminalAPIStatusCodes map[int]struct{}
	tuning                 RequestTuning
	nextTuning             *RequestTuning
	activeVariant          string // name of the currently applied variant (empty = none)

	systemPrompt string
	// sessionIdentity is the per-Client session identity for provider-side
	// prompt-cache routing; see SetSessionIdentity.
	sessionIdentity    SessionIdentity
	lastInputTokens    int             // tracks last known input token count for context size checks
	fallbackModels     []FallbackModel // ordered list of remaining model-pool entries after the current cursor head
	poolCursor         int             // sticky cursor over the effective model pool; success pins, failure advances
	toolSurfacePrimary FallbackModel   // first entry of the effective model pool; defines stable modality-dependent tool visibility
	lastCallStatus     CallStatus
	// attemptModelRef names the current request target, including the next
	// round's start target while waiting between rounds. It is display-only;
	// budgets follow lastCallStatus.RunningModelRef.
	attemptModelRef string
	// candidateScorer, when set, ranks interchangeable fallback providers
	// (same model served by different providers) by preference; higher is
	// better. Used for cache-aware routing: a provider whose prompt cache is
	// warm and historically reliable is effectively cheaper than its nominal
	// price. It never reorders across different models, so the configured
	// model fallback chain is respected.
	candidateScorer func(modelRef string) float64
	serviceTier     config.ServiceTier

	routingGeneration atomic.Uint64
	closed            atomic.Bool
	routingChangedCh  chan struct{}

	codexWarmupStarted bool
	codexWarmupCancel  context.CancelFunc
	codexWarmupDone    <-chan struct{}

	// replayCompatMu guards replayCompatByTarget: the per-target replay
	// compatibility level achieved so far (see the modelcompat ladder). A
	// target that rejected optimistic native replay stays at its escalated
	// level while the conversation turn that provoked the rejection is still
	// in progress, so later requests do not pay a guaranteed-failing round
	// trip before degrading again. The rejected payload lives in the current
	// turn (validation windows end at the last user message), so a new user
	// turn retires it and the target starts over at optimistic native replay
	// instead of degrading every later turn for the rest of the session.
	replayCompatMu       sync.Mutex
	replayCompatByTarget map[string]replayCompatEntry
}

// replayCompatEntry pins an escalated replay level to the conversation turn
// that provoked it, identified by the index of the last user message when the
// escalation happened.
//
// Identity by index is a heuristic: it assumes the message sequence keeps a
// stable structure within a turn (append-only after the last user message).
// Rewrites that shift indexes must reset this state (compaction calls
// ResetReplayCompatibility); a stale mark that misses costs one optimistic
// attempt, and an index collision over-degrades a single turn at worst.
type replayCompatEntry struct {
	level    int
	turnMark int
}

func (c *Client) replayCompatLevelFor(providerName, modelID, variant string, turnMark int) int {
	key := oversizeTargetKey(providerName, modelID, variant)
	if key == "" {
		return modelcompat.ReplayCompatNative
	}
	c.replayCompatMu.Lock()
	defer c.replayCompatMu.Unlock()
	entry, ok := c.replayCompatByTarget[key]
	if !ok || entry.turnMark != turnMark {
		return modelcompat.ReplayCompatNative
	}
	return entry.level
}

func (c *Client) setReplayCompatLevelFor(providerName, modelID, variant string, turnMark, level int) {
	key := oversizeTargetKey(providerName, modelID, variant)
	if key == "" {
		return
	}
	c.replayCompatMu.Lock()
	defer c.replayCompatMu.Unlock()
	if c.replayCompatByTarget == nil {
		c.replayCompatByTarget = make(map[string]replayCompatEntry)
	}
	entry, ok := c.replayCompatByTarget[key]
	if !ok || entry.turnMark != turnMark || level > entry.level {
		c.replayCompatByTarget[key] = replayCompatEntry{level: level, turnMark: turnMark}
	}
}

// ResetReplayCompatibility forgets adaptive replay degradation learned from
// the previous transcript. History rewrites such as context compaction can
// remove the native payload that caused a target to require stricter replay.
func (c *Client) ResetReplayCompatibility() {
	if c == nil {
		return
	}
	c.replayCompatMu.Lock()
	c.replayCompatByTarget = nil
	c.replayCompatMu.Unlock()

	c.mu.Lock()
	if c.nextTuning != nil {
		c.nextTuning.ReplayCompat = nil
	}
	c.mu.Unlock()
}

// CallStatus describes the effective model-routing outcome of the most recent
// CompleteStream call.
type CallStatus struct {
	SelectedModelRef        string
	RunningModelRef         string
	RunningAttemptAt        time.Time
	RunningContextLimit     int
	RunningInputLimit       int
	FallbackTriggered       bool
	FallbackReason          string
	FallbackExhausted       bool
	RequestTimedOut         bool
	RequestTimedOutModelRef string
	ServiceTier             config.ServiceTier
}

// RequestSnapshot keeps the projected messages and currently callable dynamic
// tools together when a request boundary absorbs new input or tool changes.
type RequestSnapshot struct {
	Messages        []message.Message
	MCPDeclarations []message.ToolDefinition
}

// CompleteStreamOptions controls request-boundary behavior for a streaming
// completion. BeforeFallback, when set, is called after the current target has
// failed and immediately before a fallback target is attempted. It receives
// the target's model and context budgets and may return an updated message
// snapshot for that fallback attempt.
//
// BeforeRetryRound, when set, is called once before the first target attempt of
// each retry round (after the cooling/backoff wait and target skipping). It may
// return an updated message snapshot for that round. It never runs for key
// rotation within a round or for provider-internal continuation requests.
type CompleteStreamOptions struct {
	OnContinuationUsage func(ContinuationUsage)
	// OnDiscardedFirstOutput receives the measured latency of an attempt
	// whose timing will not be carried by a completed response or usage receipt.
	OnDiscardedFirstOutput func(modelRef string, latencyNs int64)
	Diagnostics            *RequestDiagnostics
	PrepareAttempt         func(context.Context, RequestAttempt) (context.Context, error)
	NativeTools            *NativeToolPolicy
	BeforeFallback         func(context.Context, []message.Message, FallbackModel) (*RequestSnapshot, error)
	BeforeRetryRound       func(context.Context, []message.Message) (*RequestSnapshot, error)
	// MCPDeclarations is the request's currently effective incremental MCP
	// tool set. A target that cannot accept the dynamic declaration shape
	// inlines exactly this set into its top-level tools instead of replaying
	// every declaration in the message history, so tools disabled mid-session
	// are never re-advertised.
	MCPDeclarations []message.ToolDefinition
}

// NewClient creates a new Client for making LLM completions.
func NewClient(
	providerCfg *ProviderConfig,
	providerImpl Provider,
	modelID string,
	maxTokens int,
	systemPrompt string,
) *Client {
	var tuning RequestTuning
	if m, ok := providerCfg.GetModel(modelID); ok {
		tuning = tuningFromModel(m, providerCfg.Preset(), providerCfg.SupportedServiceTiers(), providerCfg.ParallelToolCallsConfig())
	}

	c := &Client{
		provider:         providerCfg,
		providerImpl:     providerImpl,
		modelID:          modelID,
		maxTokens:        maxTokens,
		tuning:           tuning,
		systemPrompt:     systemPrompt,
		routingChangedCh: make(chan struct{}),
		lastCallStatus: CallStatus{
			SelectedModelRef: providerModelRef(providerCfg, modelID),
			RunningModelRef:  providerModelRef(providerCfg, modelID),
		},
	}
	c.toolSurfacePrimary = c.PrimaryModelEntry()
	return c
}

// RoutingInvalidatedError indicates the current retry/fallback plan became stale
// because model routing changed while a request was in progress.
type RoutingInvalidatedError struct {
	StartedGeneration uint64
	CurrentGeneration uint64
}

func (e *RoutingInvalidatedError) Error() string {
	return fmt.Sprintf("llm routing invalidated: started_generation=%d current_generation=%d", e.StartedGeneration, e.CurrentGeneration)
}

// IsRoutingInvalidated reports whether err means the request should abandon the
// current retry/fallback plan and start a fresh request using the latest routing.
func IsRoutingInvalidated(err error) bool {
	_, ok := errors.AsType[*RoutingInvalidatedError](err)
	return ok
}

// InvalidateRouting marks the current retry/fallback plan stale for all future
// retry boundaries and resets provider-specific incremental transport chains.
// It also drops the provider-confirmed input baseline: that size belonged to
// the previous model window, and reusing it after a switch would let a stale
// large baseline refuse a small request on a smaller window.
func (c *Client) InvalidateRouting(reason string) {
	if c == nil {
		return
	}
	var warmupCancel context.CancelFunc
	c.mu.Lock()
	providers := c.providersLocked()
	prevCh := c.routingChangedCh
	if c.codexWarmupCancel != nil {
		warmupCancel = c.codexWarmupCancel
		c.codexWarmupCancel = nil
	}
	c.routingGeneration.Add(1)
	c.routingChangedCh = make(chan struct{})
	c.lastInputTokens = 0
	c.mu.Unlock()
	if prevCh != nil {
		close(prevCh)
	}
	if warmupCancel != nil {
		warmupCancel()
	}
	for _, p := range providers {
		if invalidator, ok := p.(routingInvalidator); ok {
			invalidator.InvalidateRouting(reason)
		}
	}
}

// IsClosed reports whether the client has been permanently invalidated.
func (c *Client) IsClosed() bool {
	return c == nil || c.closed.Load()
}

// Close releases client-owned background work and permanently invalidates any
// in-flight routing plan. Provider implementations and ProviderConfig objects
// may be shared by other clients, so their lifecycle remains externally owned.
// Close is safe to call more than once.
func (c *Client) Close() {
	if c == nil || !c.closed.CompareAndSwap(false, true) {
		return
	}
	c.InvalidateRouting("client_closed")
	c.mu.RLock()
	done := c.codexWarmupDone
	c.mu.RUnlock()
	if done != nil {
		<-done
	}
}

func (c *Client) startCodexWarmup() {
	if c == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.mu.Lock()
	if c.closed.Load() || c.codexWarmupStarted || c.provider == nil {
		c.mu.Unlock()
		cancel()
		return
	}
	ctx = executiongate.WithContext(ctx, c.executionGate, c.executionOwner)
	if executiongate.Check(ctx) != nil {
		c.mu.Unlock()
		cancel()
		return
	}
	provider := c.provider
	c.codexWarmupStarted = true
	c.codexWarmupCancel = cancel
	done, started := provider.startCodexWarmup(ctx)
	if !started {
		cancel()
		c.codexWarmupCancel = nil
		c.codexWarmupStarted = false
		c.mu.Unlock()
		return
	}
	c.codexWarmupDone = done
	c.mu.Unlock()
}

func (c *Client) routingInvalidated(startGeneration uint64) (uint64, bool) {
	if c == nil {
		return 0, false
	}
	current := c.routingGeneration.Load()
	return current, current != startGeneration
}

func (c *Client) providersLocked() []Provider {
	providers := make([]Provider, 0, 1+len(c.fallbackModels))
	if c.providerImpl != nil {
		providers = append(providers, c.providerImpl)
	}
	for _, fb := range c.fallbackModels {
		if fb.ProviderImpl != nil {
			providers = append(providers, fb.ProviderImpl)
		}
	}
	return providers
}

// SetSystemPrompt updates the system prompt used for subsequent completions.
func (c *Client) SetSystemPrompt(prompt string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.systemPrompt = prompt
}

// SetFallbackModels sets the ordered tail of the model pool after the current
// head entry. Requests stay pinned to the current successful entry and only
// advance into this tail when the current entry fails.
func (c *Client) SetFallbackModels(models []FallbackModel) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fallbackModels = sanitizeFallbackModelVariants(models)
	c.poolCursor = 0
	c.toolSurfacePrimary = c.primaryModelEntryLocked()
}

func validVariantForModel(provider *ProviderConfig, modelID, variant string) string {
	variant = strings.TrimSpace(variant)
	if provider == nil || strings.TrimSpace(modelID) == "" || variant == "" {
		return ""
	}
	m, ok := provider.GetModel(modelID)
	if !ok {
		return ""
	}
	if _, ok := m.Variants[variant]; !ok {
		return ""
	}
	return variant
}

func sanitizeFallbackModelVariant(model FallbackModel) FallbackModel {
	model.Variant = validVariantForModel(model.ProviderConfig, model.ModelID, model.Variant)
	return model
}

func sanitizeFallbackModelVariants(models []FallbackModel) []FallbackModel {
	out := make([]FallbackModel, 0, len(models))
	for _, model := range models {
		out = append(out, sanitizeFallbackModelVariant(model))
	}
	return out
}

// SetModelPool configures the client with an ordered model pool.
// selectedIdx identifies the initial sticky cursor position; requests start
// there, wrap through the remaining entries on failure, and remain pinned to
// the entry that most recently succeeded.
func (c *Client) SetModelPool(models []FallbackModel, selectedIdx int) {
	if len(models) == 0 {
		return
	}
	if selectedIdx < 0 || selectedIdx >= len(models) {
		selectedIdx = 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	models = sanitizeFallbackModelVariants(models)
	sel := models[selectedIdx]
	c.toolSurfacePrimary = models[0]
	c.provider = sel.ProviderConfig
	c.providerImpl = sel.ProviderImpl
	c.modelID = sel.ModelID
	c.maxTokens = sel.MaxTokens
	c.tuning = RequestTuning{}
	c.activeVariant = ""
	if m, ok := sel.ProviderConfig.GetModel(sel.ModelID); ok {
		c.tuning = tuningFromModel(m, sel.ProviderConfig.Preset(), sel.ProviderConfig.SupportedServiceTiers(), sel.ProviderConfig.ParallelToolCallsConfig())
		if sel.Variant != "" {
			if v, ok := m.Variants[sel.Variant]; ok {
				c.tuning = mergeVariantTuning(c.tuning, v)
			}
			c.activeVariant = sel.Variant
		}
	}
	fallbacks := make([]FallbackModel, 0, len(models)-1)
	for i := 1; i < len(models); i++ {
		fallbacks = append(fallbacks, models[(selectedIdx+i)%len(models)])
	}
	c.fallbackModels = fallbacks
	c.poolCursor = 0
}

// ProviderConfig returns the bound provider config.
func (c *Client) ProviderConfig() *ProviderConfig {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.provider
}

// ProviderForModelRef returns the provider configuration for a model-pool
// reference, including fallback entries. It is used when durable message
// provenance must describe the target that actually produced a response.
func (c *Client) ProviderForModelRef(ref string) *ProviderConfig {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.providerForModelRefLocked(ref)
}

// ModelID returns the model id of the current cursor head bound to this client.
func (c *Client) ModelID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.modelID
}

// MaxTokens returns the configured max output tokens before dynamic capping.
func (c *Client) MaxTokens() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.maxTokens
}

// OutputTokenMax returns the configured global output cap.
func (c *Client) OutputTokenMax() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.outputTokenMax
}

// Variant returns the active variant name.
func (c *Client) Variant() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.activeVariant
}

// SupportsAnthropicPromptCache reports whether modelRef (or the next cursor-head
// target when modelRef is empty) uses the Anthropic Messages transport with
// explicit prompt-cache mode. The agent layer uses it to gate one-shot
// cache-boundary hints that only the Anthropic renderer consumes.
func (c *Client) SupportsAnthropicPromptCache(modelRef string) bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	target, ok := c.modelPoolTargetForRefLocked(modelRef)
	if !ok || target.ProviderImpl == nil || providerWireFamily(target.ProviderConfig) != modelcompat.WireFamilyAnthropic {
		return false
	}
	if _, ok := target.ProviderConfig.GetModel(target.ModelID); !ok {
		return false
	}
	tuning := tuningForPoolTarget(target)
	return tuning.Anthropic.PromptCacheMode == "explicit"
}

// SupportsKimiDynamicTools reports whether the selected Chat Completions
// target explicitly accepts message-level dynamic tool declarations.
func (c *Client) SupportsKimiDynamicTools(modelRef string) bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	target, ok := c.modelPoolTargetForRefLocked(modelRef)
	return ok && kimiDynamicTargetSupported(target)
}

func kimiDynamicTargetSupported(target FallbackModel) bool {
	if target.ProviderConfig == nil || providerWireFamily(target.ProviderConfig) != modelcompat.WireFamilyOpenAIChat {
		return false
	}
	cc := target.ProviderConfig.ChatCompletionsCompat(target.ModelID)
	return cc != nil && compatBool(cc.MCPSystemToolsMessage, false)
}

// SupportsAnthropicInlineTools reports whether the selected Anthropic Messages
// target explicitly accepts message-level dynamic tool declarations through
// mid-conversation system messages (inline-tools beta).
func (c *Client) SupportsAnthropicInlineTools(modelRef string) bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	target, ok := c.modelPoolTargetForRefLocked(modelRef)
	return ok && anthropicInlineTargetSupported(target)
}

func anthropicInlineTargetSupported(target FallbackModel) bool {
	if target.ProviderConfig == nil || providerWireFamily(target.ProviderConfig) != modelcompat.WireFamilyAnthropic {
		return false
	}
	ac := target.ProviderConfig.AnthropicCompat(target.ModelID)
	return ac != nil && compatBool(ac.MCPInlineTools, false)
}

// AllPoolTargetsSupportAssistantPrefillContinuation reports whether every
// target in the model pool can resume a reply from a request whose last
// message is the interrupted assistant turn, letting the caller skip the
// extra user turn a continuation prompt would otherwise need.
//
// This is deliberately an all-target check: a preserved interruption restarts
// the request through the full key/fallback rotation, so the request shape must
// be legal for every target that may end up serving it, not just the one that
// was interrupted. A pool
// containing a single target that needs a user turn therefore makes the whole
// pool take the user-turn path.
func (c *Client) AllPoolTargetsSupportAssistantPrefillContinuation() bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	pool := c.modelPoolLocked()
	c.mu.RUnlock()
	if len(pool) == 0 {
		return false
	}
	for _, target := range pool {
		if !assistantPrefillContinuationSupported(target) {
			return false
		}
	}
	return true
}

// assistantPrefillContinuationSupported reports whether one target accepts a
// trailing assistant turn as a continuation point. Only the wire families that
// are known to allow it return true; an unrecognized family is treated as
// unsupported so the caller keeps the portable user-turn path.
func assistantPrefillContinuationSupported(target FallbackModel) bool {
	if target.ProviderConfig == nil {
		return false
	}
	switch providerWireFamily(target.ProviderConfig) {
	case modelcompat.WireFamilyAnthropic:
		// The Anthropic Messages API does accept a trailing assistant turn as
		// a prefill, but not for requests that run with extended thinking, and
		// the wire family alone cannot tell whether this target does. Since a
		// rejected continuation is far worse than a redundant user turn,
		// Anthropic targets always take the user-turn path.
		return false
	case modelcompat.WireFamilyOpenAIChat:
		// Chat Completions accepts a trailing assistant turn, with one known
		// exception: backends that stream visible reasoning_content (the
		// DeepSeek family and its compatibles) reject a request whose last
		// message is an assistant turn unless prefix mode is explicitly
		// enabled on it. Fall back to the portable user-turn path there for
		// the same reason Anthropic does — a rejected continuation costs the
		// whole turn, a redundant user turn costs a few tokens.
		return reasoningContinuityCompatMode(target.ProviderConfig, target.ModelID) != modelcompat.ReasoningContinuityOpenAIVisible
	case modelcompat.WireFamilyOpenAIResponses, modelcompat.WireFamilyGemini:
		return true
	default:
		return false
	}
}

// SupportsThinkingReplay reports whether modelRef (or the next cursor-head
// target when modelRef is empty) runs a thinking-mode chat backend that
// accepts visible reasoning_content replay (DeepSeek family and other
// OpenAI-compatible thinking models). The agent layer uses it to gate the
// wire-only truncated-thinking prefix injected on length-recovery retries:
// the prefix may only be replayed to the model that produced it, and only when
// that model's wire path understands visible reasoning. The check resolves the
// current cursor-head target on every call, so a model-pool switch is observed
// immediately rather than through a cached capability.
func (c *Client) SupportsThinkingReplay(modelRef string) bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	target, ok := c.modelPoolTargetForRefLocked(modelRef)
	if !ok || target.ProviderConfig == nil {
		return false
	}
	return reasoningContinuityCompatMode(target.ProviderConfig, target.ModelID) == modelcompat.ReasoningContinuityOpenAIVisible
}

// SupportsResponsesAdditionalTools reports whether the selected Responses
// target explicitly accepts input[type="additional_tools"].
func (c *Client) SupportsResponsesAdditionalTools(modelRef string) bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	target, ok := c.modelPoolTargetForRefLocked(modelRef)
	return ok && responsesAdditionalToolsTargetSupported(target)
}

func responsesAdditionalToolsTargetSupported(target FallbackModel) bool {
	if target.ProviderConfig == nil || providerWireFamily(target.ProviderConfig) != modelcompat.WireFamilyOpenAIResponses {
		return false
	}
	rc := target.ProviderConfig.ResponsesCompat(target.ModelID)
	return rc != nil && compatBool(rc.MCPAdditionalTools, false)
}

// PrimaryModelEntry returns the current cursor-head entry as a reusable fallback-model
// descriptor. Callers can use it to assemble a separate model pool while
// preserving provider implementations and model limits.
func (c *Client) PrimaryModelEntry() FallbackModel {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.primaryModelEntryLocked()
}

func (c *Client) primaryModelEntryLocked() FallbackModel {
	entry := FallbackModel{
		ProviderConfig: c.provider,
		ProviderImpl:   c.providerImpl,
		ModelID:        c.modelID,
		MaxTokens:      c.maxTokens,
		Variant:        validVariantForModel(c.provider, c.modelID, c.activeVariant),
	}
	if c.provider != nil {
		if m, ok := c.provider.GetModel(c.modelID); ok {
			entry.ContextLimit = m.Limit.Context
			entry.InputLimit = m.Limit.EffectiveInputBudget(c.outputTokenMax, DefaultOutputTokenMax)
		}
	}
	return entry
}

// ModelPoolSnapshot returns the effective model pool and the sticky cursor index.
// The returned pool is ordered the same way CompleteStream traverses it; callers
// can pass the pair to SetModelPool on a separate client to preserve routing state
// without sharing request-local mutations.
func (c *Client) ModelPoolSnapshot() ([]FallbackModel, int) {
	if c == nil {
		return nil, 0
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	pool := c.modelPoolLocked()
	cursor := c.poolCursor
	if cursor < 0 || cursor >= len(pool) {
		cursor = 0
	}
	return pool, cursor
}

// NextRequestModelRef returns the provider/model ref that the next request will
// start from, including an inline variant suffix when the cursor entry has one.
func (c *Client) NextRequestModelRef() string {
	if c == nil {
		return ""
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.nextRequestModelRefLocked()
}

// modelPoolTargetForRefLocked returns the requested model-pool target, or the
// current cursor-head target when ref is empty. Caller must hold c.mu.
func (c *Client) modelPoolTargetForRefLocked(ref string) (FallbackModel, bool) {
	pool := c.modelPoolLocked()
	if len(pool) == 0 {
		return FallbackModel{}, false
	}
	normalized := strings.TrimSpace(ref)
	if normalized == "" {
		cursor := c.poolCursor
		if cursor < 0 || cursor >= len(pool) {
			cursor = 0
		}
		return pool[cursor], true
	}
	base, _ := config.ParseModelRef(normalized)
	// An exact variant target can follow another variant of the same model in
	// the pool. Prefer that match before considering an unqualified model ref.
	for _, target := range pool {
		targetRef := modelRefWithVariant(target)
		if targetRef == normalized {
			return target, true
		}
	}
	for _, target := range pool {
		targetRef := modelRefWithVariant(target)
		targetBase, _ := config.ParseModelRef(targetRef)
		if base != "" && targetBase == base {
			return target, true
		}
	}
	return FallbackModel{}, false
}

// SetOutputTokenMax sets the global output token cap (Layer 1). If n is 0,
// DefaultOutputTokenMax is used. This cap is applied before the dynamic
// context-aware capping (Layer 2) in completeStreamWithRetry.
func (c *Client) SetOutputTokenMax(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.outputTokenMax = n
}

// SetStreamRetryRounds sets a hard cap on public CompleteStream retry rounds.
// Values <= 0 keep the default behavior of retrying full rounds until success,
// cancellation, or a non-retriable terminal failure.
func (c *Client) SetStreamRetryRounds(n int) {
	if n < 0 {
		n = 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.streamRetryRounds = n
}

// SetTerminalAPIStatusCodes marks API status codes as terminal for this client.
// Terminal errors still run per-key bookkeeping (for example OAuth refresh-token
// expiry/deactivation marking) before returning; a successful OAuth refresh is
// treated as remediation and may still be retried. Normal runtime clients leave
// this unset; diagnostic callers can use it to avoid retrying deterministic
// client/auth failures.
func (c *Client) SetTerminalAPIStatusCodes(statusCodes ...int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(statusCodes) == 0 {
		c.terminalAPIStatusCodes = nil
		return
	}
	codes := make(map[int]struct{}, len(statusCodes))
	for _, code := range statusCodes {
		if code > 0 {
			codes[code] = struct{}{}
		}
	}
	if len(codes) == 0 {
		c.terminalAPIStatusCodes = nil
		return
	}
	c.terminalAPIStatusCodes = codes
}

func (c *Client) isTerminalAPIStatusError(err error) bool {
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	_, ok = c.terminalAPIStatusCodes[apiErr.StatusCode]
	return ok
}

// SetVariant applies the named variant from the current cursor head model's Variants map.
// If the variant name is empty or not found, it is a no-op.
// Variant fields (Thinking, Reasoning) override the model-level defaults.
func (c *Client) SetVariant(variantName string) {
	if variantName == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok := c.provider.GetModel(c.modelID)
	if !ok {
		return
	}
	v, ok := m.Variants[variantName]
	if !ok {
		return
	}
	base := tuningFromModel(m, c.provider.Preset(), c.provider.SupportedServiceTiers(), c.provider.ParallelToolCallsConfig())
	c.tuning = mergeVariantTuning(base, v)
	c.activeVariant = variantName
}

// SetNextRequestTuningOverride applies one-shot tuning fields to the next
// Complete or CompleteStream call only. The fields are merged over the
// model/variant defaults so request-local constraints do not erase defaults such
// as reasoning effort or text verbosity.
func (c *Client) SetNextRequestTuningOverride(tuning RequestTuning) {
	c.mu.Lock()
	defer c.mu.Unlock()
	copy := cloneRequestTuning(tuning)
	c.nextTuning = &copy
}

// MergeNextRequestTuningOverride merges tuning fields into the next request's
// one-shot override instead of replacing it. Non-zero/non-empty fields in tuning
// win over the existing pending override.
func (c *Client) MergeNextRequestTuningOverride(tuning RequestTuning) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.nextTuning == nil {
		copy := cloneRequestTuning(tuning)
		c.nextTuning = &copy
		return
	}
	merged := mergeRequestTuning(*c.nextTuning, tuning)
	c.nextTuning = &merged
}

// consumeRequestTuningOverrideLocked must be called with c.mu held.
func (c *Client) consumeRequestTuningOverrideLocked() (RequestTuning, bool) {
	if c.nextTuning == nil {
		return RequestTuning{}, false
	}
	override := cloneRequestTuning(*c.nextTuning)
	c.nextTuning = nil
	return override, true
}

// ActiveVariant returns the name of the currently applied variant, or empty string if none.
func (c *Client) ActiveVariant() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.activeVariant
}

// LastCallStatus returns a copy of the most recent call status.
func (c *Client) LastCallStatus() CallStatus {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.lastCallStatus
}

// PrimaryModelRef returns the current cursor-head provider/model reference.
func (c *Client) PrimaryModelRef() string {
	return providerModelRef(c.provider, c.modelID)
}

// RunningModelRef returns the most recent effective running provider/model.
func (c *Client) RunningModelRef() string {
	st := c.LastCallStatus()
	if st.RunningModelRef != "" {
		return st.RunningModelRef
	}
	return st.SelectedModelRef
}

// noteAttemptModelRef records the request target; empty clears it.
func (c *Client) noteAttemptModelRef(ref string) {
	ref = strings.TrimSpace(ref)
	if c == nil {
		return
	}
	c.mu.Lock()
	c.attemptModelRef = ref
	c.mu.Unlock()
}

// NoteRunningModelRef commits the model identity and limits after visible
// output, or realigns them to the cursor when an interrupted request ends.
func (c *Client) NoteRunningModelRef(ref string) {
	ref = strings.TrimSpace(ref)
	if c == nil || ref == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	prevRef := strings.TrimSpace(c.lastCallStatus.RunningModelRef)
	c.lastCallStatus.RunningModelRef = ref
	if c.lastCallStatus.SelectedModelRef == "" {
		c.lastCallStatus.SelectedModelRef = providerModelRef(c.provider, c.modelID)
	}
	if ref != prevRef || c.lastCallStatus.RunningContextLimit <= 0 {
		c.lastCallStatus.RunningContextLimit = c.contextLimitForModelRefLocked(ref)
	}
	if ref != prevRef || c.lastCallStatus.RunningInputLimit <= 0 {
		c.lastCallStatus.RunningInputLimit = c.inputLimitForModelRefLocked(ref)
	}
}

// ServiceTier returns the configured runtime request tier for this client.
func (c *Client) ServiceTier() config.ServiceTier {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return config.NormalizeServiceTier(string(c.serviceTier))
}

func supportedServiceTiersForTuning(tuning RequestTuning) []config.ServiceTier {
	tiers := []config.ServiceTier{config.ServiceTierStandard}
	for _, tier := range []config.ServiceTier{config.ServiceTierFast, config.ServiceTierSlow} {
		if tuning.SupportedServiceTiers[tier] {
			tiers = append(tiers, tier)
		}
	}
	return tiers
}

func effectiveServiceTierForTuning(tuning RequestTuning, tier config.ServiceTier) config.ServiceTier {
	tier = config.NormalizeServiceTier(string(tier))
	if tier == config.ServiceTierStandard || !tuning.SupportedServiceTiers[tier] {
		return config.ServiceTierStandard
	}
	return tier
}

// SupportedServiceTiersForModelRef returns the user-selectable tiers accepted by
// the configured model ref in the effective model pool. Standard is always
// included because it means omitting any non-standard provider tier hint.
func (c *Client) SupportedServiceTiersForModelRef(ref string) []config.ServiceTier {
	if c == nil {
		return []config.ServiceTier{config.ServiceTierStandard}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.supportedServiceTiersForModelRefLocked(ref)
}

func (c *Client) supportedServiceTiersForModelRefLocked(ref string) []config.ServiceTier {
	normalizedRef := strings.TrimSpace(ref)
	if normalizedRef != "" {
		normalizedRef, _ = config.ParseModelRef(normalizedRef)
	}
	if c.provider != nil {
		primaryRef := providerModelRef(c.provider, c.modelID)
		if normalizedRef == "" || normalizedRef == primaryRef {
			return supportedServiceTiersForTuning(tuningForPoolTarget(FallbackModel{ProviderConfig: c.provider, ModelID: c.modelID, Variant: c.activeVariant}))
		}
	}
	for _, fb := range c.fallbackModels {
		if fb.ProviderConfig == nil {
			continue
		}
		if normalizedRef == providerModelRef(fb.ProviderConfig, fb.ModelID) {
			return supportedServiceTiersForTuning(tuningForPoolTarget(fb))
		}
	}
	return []config.ServiceTier{config.ServiceTierStandard}
}

// EffectiveServiceTierForModelRef returns the tier that can actually be applied
// to the configured model ref in the effective model pool.
func (c *Client) EffectiveServiceTierForModelRef(ref string) config.ServiceTier {
	if c == nil {
		return config.ServiceTierStandard
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.effectiveServiceTierForModelRefLocked(ref)
}

func (c *Client) effectiveServiceTierForModelRefLocked(ref string) config.ServiceTier {
	tier := config.NormalizeServiceTier(string(c.serviceTier))
	if tier == config.ServiceTierStandard {
		return config.ServiceTierStandard
	}
	normalizedRef := strings.TrimSpace(ref)
	if normalizedRef != "" {
		normalizedRef, _ = config.ParseModelRef(normalizedRef)
	}
	if c.provider != nil {
		primaryRef := providerModelRef(c.provider, c.modelID)
		if normalizedRef == "" || normalizedRef == primaryRef {
			return effectiveServiceTierForTuning(tuningForPoolTarget(FallbackModel{ProviderConfig: c.provider, ModelID: c.modelID, Variant: c.activeVariant}), tier)
		}
	}
	for _, fb := range c.fallbackModels {
		if fb.ProviderConfig == nil {
			continue
		}
		if normalizedRef == providerModelRef(fb.ProviderConfig, fb.ModelID) {
			return effectiveServiceTierForTuning(tuningForPoolTarget(fb), tier)
		}
	}
	return config.ServiceTierStandard
}

// SetServiceTier sets the runtime request tier. It affects subsequent LLM requests,
// including later retry rounds that have not yet built their request targets.
func (c *Client) SetServiceTier(tier config.ServiceTier) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.serviceTier = config.NormalizeServiceTier(string(tier))
}

// ContextLimitForModelRef returns the configured context window for a
// provider/model ref in this client's effective model pool.
// Returns 0 when unknown.
func (c *Client) ContextLimitForModelRef(ref string) int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.contextLimitForModelRefLocked(ref)
}

// InputLimitForModelRef returns the input-side token budget for a provider/model
// ref in this client's effective model pool. When limit.input is not configured,
// it derives the budget from limit.context minus the effective max output.
func (c *Client) InputLimitForModelRef(ref string) int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.inputLimitForModelRefLocked(ref)
}

// ThinkingToolcallCompat returns compatibility config for the active model.
// Returns nil when the model has no compat block configured.
func (c *Client) ThinkingToolcallCompat() *config.ThinkingToolcallCompatConfig {
	if c == nil || c.provider == nil {
		return nil
	}
	return c.provider.ThinkingToolcallCompat(c.modelID)
}

// SupportsInput reports whether the current model accepts the given input modality.
// When the model config is unavailable, defaults to text-only so unconfigured or
// unknown models never receive binary parts they cannot process.
func (c *Client) SupportsInput(modality string) bool {
	if c == nil || c.provider == nil {
		return modality == "text"
	}
	m, ok := c.provider.GetModel(c.modelID)
	if !ok {
		return modality == "text"
	}
	return m.SupportsInput(modality)
}

func (c *Client) SupportsToolResultModalities(modalities []string) bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return fallbackModelCanReplayToolResultModalities(FallbackModel{ProviderConfig: c.provider, ModelID: c.modelID}, modalities)
}

// PrimarySupportsViewImageTool reports whether the configured primary model can
// expose view_image. The primary entry, not the sticky fallback cursor, defines
// the stable tool surface for the session.
func (c *Client) PrimarySupportsViewImageTool() bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return fallbackModelCanReplayImageToolResults(c.toolSurfacePrimary)
}

// UsesApplyPatchSurface reports the resolved apply_patch tool-surface decision
// for the stable primary model-pool entry. An explicit compat.apply_patch.
// enabled value wins; otherwise the primary model ID is inferred with
// IsApplyPatchModel. The policy is derived from the client-bound provider
// compat (not global config) so the agent never re-implements the inference,
// and it never reflects the sticky fallback cursor — the tool surface stays
// stable for the session.
func (c *Client) UsesApplyPatchSurface() bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	primary := c.toolSurfacePrimary
	if primary.ProviderConfig == nil {
		return IsApplyPatchModel(primary.ModelID)
	}
	if ap := primary.ProviderConfig.ApplyPatchCompat(primary.ModelID); ap != nil && ap.Enabled != nil {
		return *ap.Enabled
	}
	return IsApplyPatchModel(primary.ModelID)
}

func fallbackModelCanReplayImageToolResults(model FallbackModel) bool {
	return fallbackModelCanReplayToolResultModalities(model, []string{"image"})
}

func fallbackModelCanReplayToolResultModalities(model FallbackModel, modalities []string) bool {
	if model.ProviderConfig == nil {
		return false
	}
	m, ok := model.ProviderConfig.GetModel(model.ModelID)
	if !ok {
		return false
	}
	for _, modality := range modalities {
		if !m.SupportsInput(modality) {
			return false
		}
	}
	return true
}

// CompleteStream sends a streaming completion request with automatic retries.
// Routing uses completeStreamWithRetry: within each model, keys are tried
// according to isRetriable/shouldFallback plus overrides (currently
// 401/403/429). Timeouts before any visible output skip remaining keys on the
// provider and may skip other models on the same provider
// (skipRemainingModelsOnProvider); visible stream interruptions retry on the
// same key, except auth and 429 errors, which cool the key down and rotate to
// the next one.
//
// Retries happen in full rounds with provider-configured pacing between rounds;
// each round walks the model pool and each model's selectable keys.
//
// If additional model-pool entries are configured and the current cursor-head
// model fails with a fallback-eligible error after exhausting keys (and any
// model-level retries), subsequent pool entries are tried in order within the
// same round.
func (c *Client) CompleteStream(
	ctx context.Context,
	messages []message.Message,
	tools []message.ToolDefinition,
	cb StreamCallback,
) (*message.Response, error) {
	return c.CompleteStreamWithOptions(ctx, messages, tools, cb, CompleteStreamOptions{})
}

// CompleteStreamWithOptions sends a streaming completion with automatic
// retries and optional request updates at fallback boundaries.
func (c *Client) CompleteStreamWithOptions(
	ctx context.Context,
	messages []message.Message,
	tools []message.ToolDefinition,
	cb StreamCallback,
	options CompleteStreamOptions,
) (*message.Response, error) {
	if c == nil || c.closed.Load() {
		return nil, errors.New("llm client is closed")
	}
	if options.OnContinuationUsage != nil {
		ctx = context.WithValue(ctx, continuationObserverKey{}, options.OnContinuationUsage)
	}
	if options.OnDiscardedFirstOutput != nil {
		ctx = context.WithValue(ctx, discardedFirstOutputKey{}, options.OnDiscardedFirstOutput)
	}
	if options.Diagnostics != nil {
		ctx = context.WithValue(ctx, diagnosticsContextKey{}, options.Diagnostics)
	}
	ctx = c.executionContext(ctx)
	if err := executiongate.Check(ctx); err != nil {
		return nil, err
	}
	c.startCodexWarmup()
	if options.NativeTools != nil {
		ctx = context.WithValue(ctx, nativePolicyContextKey{}, options.NativeTools)
	}
	c.mu.Lock()
	if c.closed.Load() {
		c.mu.Unlock()
		return nil, errors.New("llm client is closed")
	}
	pool := c.modelPoolLocked()
	startIdx := c.poolCursor
	if startIdx < 0 || startIdx >= len(pool) {
		startIdx = 0
		c.poolCursor = 0
	}
	start := pool[startIdx]
	orderedFallbacks := rotatePoolAfterStart(pool, startIdx)
	if c.candidateScorer != nil {
		orderedFallbacks = reorderFallbacksByScore(orderedFallbacks, c.candidateScorer)
	}
	requestTuning := tuningForPoolTarget(start)
	if override, ok := c.consumeRequestTuningOverrideLocked(); ok {
		requestTuning = mergeRequestTuning(requestTuning, override)
	}
	requestTuning.SessionKey = c.sessionIdentity.Key
	requestTuning.WindowNumber = c.sessionIdentity.WindowNumber
	requestTuning.SubAgentSession = c.sessionIdentity.SubAgent
	startRef := modelRefWithVariant(start)
	c.attemptModelRef = startRef
	startLimit := start.ContextLimit
	startInputLimit := resolveFallbackInputLimit(start, c.outputTokenMax)
	if startLimit <= 0 && start.ProviderConfig != nil {
		if m, ok := start.ProviderConfig.GetModel(start.ModelID); ok {
			startLimit = m.Limit.Context
		}
	}
	if startInputLimit <= 0 {
		startInputLimit = startLimit
	}
	wireMessages := filterModelInvisibleMessages(messages)
	routingGeneration := c.routingGeneration.Load()
	routingChangedCh := c.routingChangedCh
	streamRetryRounds := c.streamRetryRounds
	serviceTier := c.serviceTier
	c.mu.Unlock()

	if policy := options.NativeTools; policy != nil && policy.Preflight != nil {
		if err := policy.Preflight(ctx); err != nil {
			c.noteAttemptModelRef("")
			if failure, ok := errors.AsType[*NativeToolError](err); ok && failure.Receipt != nil && policy.Failed != nil {
				policy.Failed(failure.Receipt)
			}
			return nil, err
		}
	}

	// A request with a callback also replays key failures recorded while no
	// request could show them (background extraction or thinking translation);
	// without this, a failure that cooled a key but was never waited out stays
	// invisible in the error panel.
	drainPendingKeyReportsForPool(pool, cb)

	status := CallStatus{
		SelectedModelRef:    startRef,
		RunningModelRef:     startRef,
		RunningContextLimit: startLimit,
		RunningInputLimit:   startInputLimit,
		ServiceTier:         effectiveServiceTierForTuning(requestTuning, serviceTier),
	}

	// Single call handles the whole round-based retry chain (cursor-start entry
	// + remaining pool). AllKeysCoolingError records the shortest wait seen in
	// the round, continues through remaining targets, then waits only between rounds.
	maxAttempts := 0
	if streamRetryRounds > 0 {
		maxAttempts = -streamRetryRounds
	}
	resp, err := c.completeStreamWithRetry(
		ctx, start.ProviderConfig, start.ProviderImpl, start.ModelID,
		start.MaxTokens, requestTuning, start.Variant,
		wireMessages, tools, options.MCPDeclarations, cb, true, orderedFallbacks, maxAttempts, &status,
		routingGeneration, routingChangedCh, options.BeforeFallback, options.BeforeRetryRound, options.PrepareAttempt,
	)

	c.mu.Lock()
	// Clear the request target and update the next cursor under the same lock.
	c.attemptModelRef = ""
	switch {
	case err == nil:
		if idx := findPoolIndexByRef(pool, status.RunningModelRef); idx >= 0 {
			c.poolCursor = idx
		} else {
			c.poolCursor = startIdx
		}
	case errorsIsContextCanceled(err), executiongate.IsPaused(err):
	// User cancellation should not move the sticky model cursor.
	case IsPreservableStreamInterruption(err):
		// The reply was truncated in transport, not refused by the model, and
		// the caller is about to resume it. Advancing the cursor here would
		// hand the rest of one reply to a different model and — once that
		// continuation succeeds — pin the whole session to the fallback for a
		// single network blip.
	default:
		if len(pool) > 1 {
			c.poolCursor = (startIdx + 1) % len(pool)
		}
	}
	if status.SelectedModelRef == "" {
		status.SelectedModelRef = startRef
	}
	if status.RunningModelRef == "" {
		status.RunningModelRef = status.SelectedModelRef
	}
	c.lastCallStatus = status
	c.mu.Unlock()
	return resp, err
}

func filterModelInvisibleMessages(messages []message.Message) []message.Message {
	firstHidden := -1
	hiddenCount := 0
	for i, msg := range messages {
		if msg.Kind != message.KindSubAgentCancellation {
			continue
		}
		if firstHidden < 0 {
			firstHidden = i
		}
		hiddenCount++
	}
	if firstHidden < 0 {
		return messages
	}
	filtered := make([]message.Message, 0, len(messages)-hiddenCount)
	filtered = append(filtered, messages[:firstHidden]...)
	for _, msg := range messages[firstHidden:] {
		if msg.Kind != message.KindSubAgentCancellation {
			filtered = append(filtered, msg)
		}
	}
	return filtered
}

// drainPendingKeyReportsForPool lets every provider in the pool replay key
// failures that were recorded without a request able to show them. Draining
// through a callback that drops deltas would consume the causes without
// showing them, so callers pass their own stream callback and nothing is
// drained when it is nil.
func drainPendingKeyReportsForPool(pool []FallbackModel, cb StreamCallback) {
	if cb == nil {
		return
	}
	for _, target := range pool {
		if target.ProviderConfig != nil {
			target.ProviderConfig.drainPendingKeyReports(cb)
		}
	}
}

func (c *Client) setLastInputTokens(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastInputTokens = n
}

// providerForModelRefLocked must be called with c.mu held (read or write).
func (c *Client) providerForModelRefLocked(ref string) *ProviderConfig {
	normalizedRef := strings.TrimSpace(ref)
	if normalizedRef != "" {
		normalizedRef, _ = config.ParseModelRef(normalizedRef)
	}
	if c.provider != nil {
		if normalizedRef == "" || normalizedRef == providerModelRef(c.provider, c.modelID) {
			return c.provider
		}
	}
	for _, fb := range c.fallbackModels {
		if fb.ProviderConfig == nil {
			continue
		}
		if normalizedRef == providerModelRef(fb.ProviderConfig, fb.ModelID) {
			return fb.ProviderConfig
		}
	}
	return nil
}

// contextLimitForModelRefLocked must be called with c.mu held (read or write).
func (c *Client) contextLimitForModelRefLocked(ref string) int {
	normalizedRef := strings.TrimSpace(ref)
	if normalizedRef != "" {
		normalizedRef, _ = config.ParseModelRef(normalizedRef)
	}
	if c.provider != nil {
		primaryRef := providerModelRef(c.provider, c.modelID)
		if normalizedRef == "" || normalizedRef == primaryRef {
			if m, ok := c.provider.GetModel(c.modelID); ok {
				return m.Limit.Context
			}
		}
	}
	for _, fb := range c.fallbackModels {
		if fb.ProviderConfig == nil {
			continue
		}
		if normalizedRef == providerModelRef(fb.ProviderConfig, fb.ModelID) {
			if fb.ContextLimit > 0 {
				return fb.ContextLimit
			}
			if m, ok := fb.ProviderConfig.GetModel(fb.ModelID); ok {
				return m.Limit.Context
			}
			return 0
		}
	}
	return 0
}

// inputLimitForModelRefLocked must be called with c.mu held (read or write).
func (c *Client) inputLimitForModelRefLocked(ref string) int {
	normalizedRef := strings.TrimSpace(ref)
	if normalizedRef != "" {
		normalizedRef, _ = config.ParseModelRef(normalizedRef)
	}
	if c.provider != nil {
		primaryRef := providerModelRef(c.provider, c.modelID)
		if normalizedRef == "" || normalizedRef == primaryRef {
			if m, ok := c.provider.GetModel(c.modelID); ok {
				return m.Limit.EffectiveInputBudget(c.outputTokenMax, DefaultOutputTokenMax)
			}
		}
	}
	for _, fb := range c.fallbackModels {
		if fb.ProviderConfig == nil {
			continue
		}
		if normalizedRef == providerModelRef(fb.ProviderConfig, fb.ModelID) {
			return resolveFallbackInputLimit(fb, c.outputTokenMax)
		}
	}
	return 0
}

func resolveFallbackInputLimit(target FallbackModel, outputTokenMax int) int {
	if target.InputLimit > 0 && !target.DeriveInputLimit {
		return target.InputLimit
	}
	if target.ProviderConfig != nil {
		if m, ok := target.ProviderConfig.GetModel(target.ModelID); ok {
			if budget := m.Limit.EffectiveInputBudget(outputTokenMax, DefaultOutputTokenMax); budget > 0 {
				return budget
			}
		}
	}
	if target.InputLimit > 0 {
		return target.InputLimit
	}
	if target.ContextLimit > 0 {
		return target.ContextLimit
	}
	return 0
}

func (c *Client) getLastInputTokens() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.lastInputTokens
}

func (c *Client) getOutputTokenMax() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.outputTokenMax
}

func (c *Client) getSystemPrompt() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.systemPrompt
}

// modelPoolLocked returns the effective model pool with the current cursor head
// as the first entry followed by the remaining configured entries. Caller must hold c.mu.
func (c *Client) modelPoolLocked() []FallbackModel {
	pool := make([]FallbackModel, 0, 1+len(c.fallbackModels))
	primaryLimit := 0
	primaryInputLimit := 0
	if c.provider != nil {
		if m, ok := c.provider.GetModel(c.modelID); ok {
			primaryLimit = m.Limit.Context
			primaryInputLimit = m.Limit.EffectiveInputBudget(c.outputTokenMax, DefaultOutputTokenMax)
		}
	}
	pool = append(pool, FallbackModel{
		ProviderConfig: c.provider,
		ProviderImpl:   c.providerImpl,
		ModelID:        c.modelID,
		MaxTokens:      c.maxTokens,
		ContextLimit:   primaryLimit,
		InputLimit:     primaryInputLimit,
		Variant:        c.activeVariant,
	})
	pool = append(pool, c.fallbackModels...)
	return pool
}

func rotatePoolAfterStart(pool []FallbackModel, start int) []FallbackModel {
	if len(pool) <= 1 {
		return nil
	}
	if start < 0 || start >= len(pool) {
		start = 0
	}
	out := make([]FallbackModel, 0, len(pool)-1)
	for i := 1; i < len(pool); i++ {
		out = append(out, pool[(start+i)%len(pool)])
	}
	return out
}

// SetCandidateScorer installs a preference scorer over provider/model refs
// used to reorder interchangeable fallback providers. Pass nil to disable.
func (c *Client) SetCandidateScorer(score func(modelRef string) float64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.candidateScorer = score
	c.mu.Unlock()
}

// reorderFallbacksByScore stable-sorts fallback entries within each same-model
// group by descending score, keeping the configured order across groups. Two
// entries are in the same group when they serve the same ModelID: those are
// interchangeable routing choices, while different models represent a
// deliberate quality/capacity fallback order that must not be disturbed.
func reorderFallbacksByScore(fallbacks []FallbackModel, score func(modelRef string) float64) []FallbackModel {
	if len(fallbacks) <= 1 || score == nil {
		return fallbacks
	}
	out := append([]FallbackModel(nil), fallbacks...)
	type scored struct {
		entry FallbackModel
		score float64
	}
	for start := 0; start < len(out); {
		_, variant := config.ParseModelRef(modelRefWithVariant(out[start]))
		end := start + 1
		for end < len(out) {
			_, nextVariant := config.ParseModelRef(modelRefWithVariant(out[end]))
			if out[end].ModelID != out[start].ModelID || nextVariant != variant {
				break
			}
			end++
		}
		if end-start <= 1 {
			start = end
			continue
		}
		items := make([]scored, end-start)
		for i, fb := range out[start:end] {
			items[i] = scored{entry: fb, score: score(modelRefWithVariant(fb))}
		}
		sort.SliceStable(items, func(i, j int) bool {
			return items[i].score > items[j].score
		})
		for i := range items {
			out[start+i] = items[i].entry
		}
		start = end
	}
	return out
}

// normalizeMessagesForPoolTargetWithOptions normalizes messages for a pool
// target at the given replay compatibility level. Levels escalate only after
// the target rejected the current one; see the modelcompat ladder constants.
func normalizeMessagesForPoolTargetWithOptions(msgs []message.Message, target FallbackModel, tuning RequestTuning, replayCompat int) ([]message.Message, modelcompat.NormalizeReport) {
	if target.ProviderConfig == nil {
		return msgs, modelcompat.NormalizeReport{}
	}
	if deepSeekTarget(target.ProviderConfig, target.ModelID) {
		replayCompat = min(replayCompat, modelcompat.ReplayCompatSynthesized)
	}
	msgs = filterUnsupportedBinaryPartsForTarget(msgs, target)
	modelRef := providerModelRef(target.ProviderConfig, target.ModelID)
	variant := validVariantForModel(target.ProviderConfig, target.ModelID, target.Variant)
	if variant != "" {
		modelRef = modelRef + "@" + variant
	}
	tm := modelcompat.TargetModel{
		ProviderID:              target.ProviderConfig.Name(),
		ModelID:                 target.ModelID,
		Variant:                 variant,
		ModelRef:                modelRef,
		WireFamily:              providerWireFamily(target.ProviderConfig),
		NativeFamily:            target.ProviderConfig.NativeFamily(target.ModelID),
		ReasoningContinuityMode: reasoningContinuityMode(target.ProviderConfig, target.ModelID, tuning),
		ReasoningReplay:         reasoningReplayPolicy(target.ProviderConfig, target.ModelID),
		ToolResultEncoding:      toolResultEncoding(target.ProviderConfig),
		SupportsStructuredTools: supportsStructuredTools(target.ProviderConfig),
	}
	return modelcompat.NormalizeForTarget(msgs, tm, modelcompat.NormalizeOptions{StructuredTools: true, ReplayCompat: replayCompat})
}

// filterUnsupportedBinaryPartsForTarget drops image/PDF parts the resolved
// per-pool target cannot accept. The agent layer already filters against the
// primary client (and surfaces a user toast), but that pass only knows the
// primary model; fallback targets can differ in modality support, so this
// per-target pass is required. For the primary target it is a no-op: the shared
// helper returns the original slice unchanged when nothing needs dropping.
func filterUnsupportedBinaryPartsForTarget(msgs []message.Message, target FallbackModel) []message.Message {
	if target.ProviderConfig == nil {
		return msgs
	}
	supportsImage := false
	supportsPDF := false
	m, ok := target.ProviderConfig.GetModel(target.ModelID)
	if ok {
		supportsImage = m.SupportsInput("image")
		supportsPDF = m.SupportsInput("pdf")
	}
	filtered, _ := message.FilterUnsupportedBinaryParts(msgs, supportsImage, supportsPDF)
	return filtered
}

func providerWireFamily(provider *ProviderConfig) string {
	if provider == nil {
		return modelcompat.WireFamilyUnknown
	}
	switch provider.Type() {
	case config.ProviderTypeMessages:
		return modelcompat.WireFamilyAnthropic
	case config.ProviderTypeChatCompletions:
		return modelcompat.WireFamilyOpenAIChat
	case config.ProviderTypeResponses:
		return modelcompat.WireFamilyOpenAIResponses
	case config.ProviderTypeGenerateContent:
		return modelcompat.WireFamilyGemini
	default:
		return modelcompat.WireFamilyUnknown
	}
}

// NativeFamily resolves the upstream model family a request reaches. The
// wire only implies a family for native endpoints. A Chat Completions endpoint
// is usually a gateway, so only an explicit native_thinking selector identifies
// a non-DeepSeek backend whose provider-bound thinking state it can validate.
//
// The DeepSeek family follows deepSeekTarget, never the model name by itself:
// an explicit contract, including "none", decides it the same way it decides
// the DeepSeek request contract. On the Chat Completions wire an explicit
// selector takes precedence when its dialect identifies a native family;
// generic thinking dialects leave the family unknown. The DeepSeek request
// contract keeps applying to such a target all the same.
func (p *ProviderConfig) NativeFamily(modelID string) string {
	wire := providerWireFamily(p)
	// Messages aliases need the endpoint contract to preserve same-target
	// opaque thinking signatures. Chat selectors still control their dialect.
	if wire == modelcompat.WireFamilyAnthropic && deepSeekTarget(p, modelID) {
		return modelcompat.NativeFamilyDeepSeek
	}
	if wire == modelcompat.WireFamilyOpenAIChat && p != nil {
		if compat := p.ChatCompletionsCompat(modelID); pinnedNativeThinkingDialect(compat) {
			// An explicit selector declares what the backend reads, including
			// `off` for endpoints that reject the native fields; the DeepSeek
			// fallback only applies to an unset selector.
			dialect, err := chatCompletionsNativeThinking(compat, false)
			if err != nil {
				return modelcompat.NativeFamilyUnknown
			}
			return nativeFamilyForDialect(dialect)
		}
		if deepSeekTarget(p, modelID) {
			return modelcompat.NativeFamilyDeepSeek
		}
		return modelcompat.NativeFamilyUnknown
	}
	if family := modelcompat.ModelNativeFamily(modelID); family != modelcompat.NativeFamilyUnknown &&
		family != modelcompat.NativeFamilyDeepSeek {
		return family
	}
	return modelcompat.WireNativeFamily(wire)
}

func nativeFamilyForDialect(dialect nativeThinkingDialect) string {
	switch dialect {
	case nativeThinkingGemini, nativeThinkingGemini3:
		return modelcompat.NativeFamilyGemini
	case nativeThinkingAnthropic:
		return modelcompat.NativeFamilyAnthropic
	default:
		return modelcompat.NativeFamilyUnknown
	}
}

func toolResultEncoding(provider *ProviderConfig) string {
	switch providerWireFamily(provider) {
	case modelcompat.WireFamilyAnthropic:
		return modelcompat.ToolResultEncodingAnthropicUserBlock
	case modelcompat.WireFamilyOpenAIChat, modelcompat.WireFamilyOpenAIResponses:
		return modelcompat.ToolResultEncodingOpenAIToolRole
	case modelcompat.WireFamilyGemini:
		return modelcompat.ToolResultEncodingGeminiUserParts
	default:
		return modelcompat.ToolResultEncodingNone
	}
}

func supportsStructuredTools(provider *ProviderConfig) bool {
	switch providerWireFamily(provider) {
	case modelcompat.WireFamilyAnthropic, modelcompat.WireFamilyOpenAIChat, modelcompat.WireFamilyOpenAIResponses, modelcompat.WireFamilyGemini:
		return true
	default:
		return false
	}
}

func reasoningContinuityMode(provider *ProviderConfig, modelID string, tuning RequestTuning) string {
	if provider == nil {
		return modelcompat.ReasoningContinuityNone
	}
	wireFamily := providerWireFamily(provider)
	if wireFamily == modelcompat.WireFamilyAnthropic {
		if mode := reasoningContinuityCompatMode(provider, modelID); mode == modelcompat.ReasoningContinuityAnthropicUnsigned {
			return mode
		}
		if tuning.Anthropic.ThinkingType == "enabled" || tuning.Anthropic.ThinkingType == "adaptive" {
			return modelcompat.ReasoningContinuityAnthropicBlocks
		}
		m, ok := provider.GetModel(modelID)
		if !ok {
			return modelcompat.ReasoningContinuityNone
		}
		typeName := m.EffectiveThinkingType()
		if typeName == "enabled" || typeName == "adaptive" {
			return modelcompat.ReasoningContinuityAnthropicBlocks
		}
		return modelcompat.ReasoningContinuityNone
	}
	mode := reasoningContinuityCompatMode(provider, modelID)
	if mode == modelcompat.ReasoningContinuityOpenAIVisible && wireFamily == modelcompat.WireFamilyOpenAIChat {
		return mode
	}
	return modelcompat.ReasoningContinuityNone
}

// reasoningReplayPolicy resolves the target's reasoning replay window from
// compat.reasoning_continuity.reasoning_replay. Empty or unknown values fall
// back to current_turn (see modelcompat.NormalizeReasoningReplay). Deliberately
// independent of request tuning: even when a degraded request disables
// reasoning generation, a preserved-thinking backend still expects the
// existing history unchanged.
func reasoningReplayPolicy(provider *ProviderConfig, modelID string) string {
	if deepSeekTarget(provider, modelID) {
		return modelcompat.ReasoningReplayAll
	}
	if provider == nil {
		return modelcompat.ReasoningReplayAll
	}
	return modelcompat.NormalizeReasoningReplay(provider.ReasoningContinuityCompat(modelID).ReasoningReplayValue())
}

func reasoningContinuityCompatMode(provider *ProviderConfig, modelID string) string {
	if provider == nil {
		return modelcompat.ReasoningContinuityNone
	}
	if deepSeekTarget(provider, modelID) {
		// DeepSeek's tool-history contract requires its wire-specific carrier;
		// an explicit compat.mode is therefore advisory-only and must not turn
		// off the carrier. deepSeekContractAdvisories reports that ineffective
		// setting during config inspection.
		if providerWireFamily(provider) == modelcompat.WireFamilyAnthropic {
			return modelcompat.ReasoningContinuityAnthropicUnsigned
		}
		return modelcompat.ReasoningContinuityOpenAIVisible
	}
	compat := provider.ReasoningContinuityCompat(modelID)
	if compat == nil {
		return modelcompat.ReasoningContinuityNone
	}
	mode := compat.EffectiveMode()
	if mode == "" {
		return modelcompat.ReasoningContinuityNone
	}
	return mode
}

func tuningForPoolTarget(t FallbackModel) RequestTuning {
	if t.ProviderConfig == nil {
		return RequestTuning{}
	}
	m, ok := t.ProviderConfig.GetModel(t.ModelID)
	if !ok {
		return RequestTuning{}
	}
	base := tuningFromModel(m, t.ProviderConfig.Preset(), t.ProviderConfig.SupportedServiceTiers(), t.ProviderConfig.ParallelToolCallsConfig())
	variant := validVariantForModel(t.ProviderConfig, t.ModelID, t.Variant)
	if variant == "" {
		return base
	}
	if v, ok := m.Variants[variant]; ok {
		return mergeVariantTuning(base, v)
	}
	return base
}

func modelRefWithVariant(t FallbackModel) string {
	if t.ProviderConfig == nil {
		return ""
	}
	ref := providerModelRef(t.ProviderConfig, t.ModelID)
	if variant := validVariantForModel(t.ProviderConfig, t.ModelID, t.Variant); variant != "" {
		ref += "@" + variant
	}
	return ref
}

func findPoolIndexByRef(pool []FallbackModel, runningRef string) int {
	normalizedRunning := strings.TrimSpace(runningRef)
	if normalizedRunning == "" {
		return -1
	}
	for i, target := range pool {
		if modelRefWithVariant(target) == normalizedRunning {
			return i
		}
		base, _ := config.ParseModelRef(modelRefWithVariant(target))
		runningBase, _ := config.ParseModelRef(normalizedRunning)
		if base != "" && base == runningBase {
			return i
		}
	}
	return -1
}

func errorsIsContextCanceled(err error) bool {
	return errors.Is(err, context.Canceled)
}

func (c *Client) ProviderForModelRefForTest(ref string) *ProviderConfig {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.providerForModelRefLocked(ref)
}

func providerModelRef(provider *ProviderConfig, modelID string) string {
	if provider == nil {
		return modelID
	}
	name := strings.TrimSpace(provider.Name())
	if name == "" {
		return modelID
	}
	return name + "/" + modelID
}
