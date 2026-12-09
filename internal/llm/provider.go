package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/ratelimit"

	"golang.org/x/time/rate"
)

// AnthropicTuning holds Anthropic-specific request tuning parameters.
type AnthropicTuning struct {
	ThinkingType    string // ""|"enabled"|"adaptive"|"disabled"
	ThinkingBudget  int    // token budget for manual mode
	ThinkingEffort  string // ""|"low"|"medium"|"high"|"max"
	ThinkingDisplay string // ""|"summarized"|"omitted"
	PromptCacheMode string // ""|"off"|"auto"|"explicit"
	PromptCacheTTL  string // ""|"5m"|"1h"
	CacheTools      bool
	CacheBoundary   AnthropicCacheBoundary
	// CacheLatestBoundary marks the newest durably cacheable message, i.e. the
	// last message that will still be present (byte-identical) in the next
	// request. It exists because transient request-scoped overlays are appended
	// after the real conversation tail: placing the newest breakpoint on an
	// overlay would write a cache entry that the next request can never read.
	CacheLatestBoundary AnthropicCacheBoundary
	ServiceTier         string // ""|"fast"|"ultrafast"|"slow" (Anthropic first-party service tier)
	ToolChoice          string // ""|"auto"|"required" (required maps to Anthropic any)
	Temperature         *float64
}

// AnthropicCacheBoundary carries request-local prompt-cache placement hints.
// MessageIndex is zero-based in the original message list supplied to the
// provider and marks a source message a cache breakpoint should land on.
// Providers that normalize or merge messages resolve it against their final
// wire shape. It is intentionally transient tuning, not persisted conversation
// state.
type AnthropicCacheBoundary struct {
	MessageIndex int
	BlockIndex   int
	Valid        bool
}

// OpenAITuning holds OpenAI-specific request tuning parameters.
type OpenAITuning struct {
	ServiceTier       string // ""|"fast"|"flex"|"priority"|"ultrafast" ("" = omit; any resolved value is sent on both Responses and Chat Completions)
	ReasoningEffort   string // "low"|"medium"|"high"|"xhigh" ("" = disabled)
	ReasoningSummary  string // "auto"|"concise"|"detailed"|"none" (Responses: "" defaults to auto when effort is set)
	TextVerbosity     string // "low"|"medium"|"high" ("" = disabled)
	ParallelToolCalls *bool  // nil = provider request default true; non-nil = explicit override
	ToolChoice        string // ""|"auto"|"required"
	// ReasoningEffortMap maps the canonical reasoning effort to the wire value
	// for the target model. It is carried through variant merging so the final
	// resolved effort can be translated at request build time.
	ReasoningEffortMap map[string]string
}

// EffectiveReasoningEffort resolves the wire reasoning effort for this tuning,
// applying the configured canonical-to-wire mapping when present.
func (t OpenAITuning) EffectiveReasoningEffort() string {
	effort := t.ReasoningEffort
	if effort == "" {
		return ""
	}
	if mapped, ok := t.ReasoningEffortMap[effort]; ok {
		return mapped
	}
	return effort
}

// GeminiTuning holds Gemini-specific request tuning parameters.
type GeminiTuning struct {
	// ServiceTier is the final non-standard value for the native serviceTier
	// field after endpoint mapping; "" (standard) omits it.
	ServiceTier    string
	ThinkingBudget *int // nil = omit; -1 dynamic; 0 disable (model-dependent); >0 fixed budget
	// ThinkingLevel is ""|"minimal"|"low"|"medium"|"high" (Gemini 3+). Gemini
	// rejects a request carrying both a budget and a level, so
	// normalizeGeminiThinking drops the budget whenever a level is set; some
	// models (e.g. Gemini 3.1 Pro, 3.8 Flash) reject "minimal" outright.
	ThinkingLevel   string
	IncludeThoughts *bool  // nil = omit; true/false explicit includeThoughts
	ToolChoice      string // ""|"auto"|"required"|"none" (required maps to Gemini ANY)
}

// HostedToolRequest is a one-request directive to declare a provider-side
// (hosted) tool on the request. It is set only on the independent
// sub-requests issued by the local hosted tools; main-conversation requests
// never carry it. The family adapters place the raw declaration and
// tool_choice without interpreting them, so a new tool or a new declaration
// version needs no Go change.
type HostedToolRequest struct {
	// Name is the local hosted tool name, used in diagnostics and errors.
	Name string
	// Declaration is the raw JSON declaration placed into the target family's
	// tools array.
	Declaration json.RawMessage
	// Force is the raw tool_choice value that forces the declaration. nil
	// omits tool_choice: the declaration stays declared but nothing forces
	// the call (the degraded hint-only retry).
	Force json.RawMessage
	// Include lists provider-side include selectors (the Responses include
	// array); families without an include surface ignore it.
	Include []string
	// Headers are extra HTTP headers for the sub-request, applied after the
	// standard provider headers so a declaration can override them.
	Headers map[string]string
	// RetrySafe allows replay after an uncertain transport outcome.
	RetrySafe bool
	// Messages and Container carry request-local Anthropic continuation state.
	Messages  []json.RawMessage
	Container string
}

// RequestTuning bundles all provider-specific tuning parameters for a single
// LLM request. Each provider reads only its own sub-struct.
type RequestTuning struct {
	nativeTool            *nativeToolRequest
	Anthropic             AnthropicTuning
	OpenAI                OpenAITuning
	Gemini                GeminiTuning
	SupportedServiceTiers map[config.ServiceTier]bool
	// HostedTool asks the target to declare a provider-side (hosted) tool and
	// run it server-side. Transient: it is set per sub-request through the
	// next-request tuning override and is not part of any persisted state.
	HostedTool *HostedToolRequest
	// DisableReasoning suppresses reasoning/thinking request controls for this
	// request. It is used when replayed history cannot satisfy the target
	// provider's reasoning continuity contract.
	DisableReasoning bool
	// ReplayCompat is a one-request minimum replay compatibility level.
	// Compaction continuations use this to avoid replaying provider-native
	// reasoning items across a rewritten checkpoint boundary.
	ReplayCompat *int
	// SessionKey carries the per-Client local session key for provider-side
	// prompt-cache routing (e.g. OpenAI prompt_cache_key and the Codex
	// WebSocket session headers). It is owned by the Client, not the shared
	// provider impl, so MainAgent and SubAgent clients that share one
	// ResponsesProvider keep distinct cache namespaces. Empty means no
	// session routing identity is attached. Providers that require a client
	// identity of a particular shape derive it from this key instead of sending
	// the local session directory name.
	SessionKey string
	// WindowNumber is the count of durable context compactions already applied
	// in this session. The Responses client identity reports it as the context
	// window, so it advances only when the history is rewritten.
	WindowNumber uint64
	// SubAgentSession marks a delegated session, which the Responses client
	// identity reports under a thread source distinct from the user's thread.
	SubAgentSession bool
}

// Provider is the interface that all LLM provider implementations must satisfy.
type Provider interface {
	CompleteStream(
		ctx context.Context,
		apiKey string,
		model string,
		systemPrompt string,
		messages []message.Message,
		tools []message.ToolDefinition,
		maxTokens int,
		tuning RequestTuning,
		cb StreamCallback,
	) (*message.Response, error)
}

// keyCooldownCause records the API failure that put a key into cooldown. It
// lets a cooling wait explain itself in the error panel even when the failure
// came from a caller without a TUI stream callback (background extraction or
// thinking translation): the cause lives on the shared key state and is claimed
// exactly once by whichever request has a callback to report it. The provider
// also queues it (pendingCauses), so the next request with a callback reports
// it even when no request ever waits the cooldown out.
type keyCooldownCause struct {
	Err   error
	Model string
	Key   string // raw credential; mask before display
	// result is the key-state mutation this failure caused; a permanently
	// invalidated credential is replayed as a key overlay, not a retry error.
	result markKeyCooldownResult
	// reported, deltasEmitted and provider are guarded by provider.mu.
	// claimKeyCooldownCause flips reported to hand the cause to exactly one
	// reporting request; deltasEmitted records that the key overlay of a
	// permanent invalidation already reached the user.
	reported      bool
	deltasEmitted bool
	provider      *ProviderConfig
}

// KeyState tracks the state of a single API key for cooldown and load balancing.
type KeyState struct {
	Key           string
	LastUsed      time.Time
	CooldownEnd   time.Time
	CooldownCount int // consecutive cooldowns for exponential backoff
	// TransportFailureCount counts consecutive replies this credential
	// truncated mid-stream. It is deliberately separate from CooldownCount:
	// the stream tracker marks a key successful as soon as it emits its first
	// visible token, which is the right signal for auth and rate-limit health
	// but would clear the backoff of a gateway that reliably produces a few
	// tokens and then drops the connection. Only a reply that actually
	// completes clears this counter.
	TransportFailureCount int
	OAuthInfo             *OAuthKeyInfo                   // nil if not OAuth
	RateLimit             *ratelimit.KeyRateLimitSnapshot // latest rate-limit snapshot (nil = no data yet)
	Recovering            bool                            // true until the key proves healthy again via visible output after a failure/cooldown
	ExhaustedUntil        time.Time                       // confirmed quota exhaustion (e.g. Codex OAuth) until real reset
	Invalid               bool                            // permanently unusable (OAuth account deactivated or refresh token expired)
	EverSelected          bool                            // true once this slot has been selected in the current process
	SoftCooldownUntil     time.Time                       // persisted Codex soft hint: latest known future reset across windows
	cooldownCause         *keyCooldownCause               // API failure behind the current cooldown; nil when the wait did not come from a recorded failure
}

// OAuthKeySetup mirrors auth.yaml OAuth credential state needed to initialize a key slot.
type OAuthKeySetup struct {
	HasKeySlot            bool
	KeySlot               int
	CredentialIndex       int
	AccountUserID         string
	AccountID             string
	Email                 string
	Access                string
	RefreshSHA256         string
	Expires               int64
	Status                config.OAuthCredentialStatus
	CodexPrimaryResetAt   int64
	CodexSecondaryResetAt int64
	StateUpdatedAt        int64
	LastWarmupAt          int64
	RateLimit             *ratelimit.KeyRateLimitSnapshot
}

// OAuthKeyInfo holds OAuth-specific metadata for a key.
type OAuthKeyInfo struct {
	Expires               int64 // millisecond-precision Unix timestamp
	CredentialIndex       int   // index in auth[providerName]
	AccountUserID         string
	AccountID             string
	Email                 string
	Access                string
	RefreshSHA256         string
	Status                config.OAuthCredentialStatus
	CodexPrimaryResetAt   int64
	CodexSecondaryResetAt int64
	StateUpdatedAt        int64
	LastWarmupAt          int64
}

// OAuthKeySetupSlotKey returns a stable in-memory map key for OAuth setup data
// that must be matched by credential slot instead of bearer token. Multiple
// configured credentials may intentionally share the same access token; the
// slot key keeps their metadata and auth-state indices distinct.
func OAuthKeySetupSlotKey(slot int, key string) string {
	return fmt.Sprintf("\x00oauth-slot:%d:%s", slot, key)
}

// ProviderConfig holds provider-level configuration.
//
// Codex OAuth rate-limit snapshots:
//   - KeyState.RateLimit stores key-scoped inline snapshots (x-codex-* headers / WS frames).
//   - polledRateLimitByCredIdx stores account-scoped /wham/usage snapshots keyed by OAuth credential index.
//     We only fetch usage for the currently selected OAuth credential (codex-rs style on-demand), and
//     we debounce refreshes to avoid noisy background polling.
type ProviderConfig struct {
	generateContentCompat        map[string]*config.GenerateContentCompatConfig
	defaultGenerateContentCompat *config.GenerateContentCompatConfig
	mu                           sync.Mutex
	name                         string
	typeName                     string
	apiURL                       string
	oauthProfile                 string
	authScheme                   string // resolved request auth scheme; set once at construction, then read-only
	stream                       bool
	nonStreamTimeout             time.Duration
	keyStates                    []*KeyState
	// Keyless providers have no KeyState to carry cooldowns. Keep transport
	// restart pacing separate from server-directed rate-limit pacing so a
	// successful request cannot clear a 429 wait created by another request.
	keylessTransportCooldownEnd   time.Time
	keylessTransportCooldownCount int
	keylessRateLimitCooldownEnd   time.Time
	keylessRateLimitCooldownCount int
	// pendingCauses queues recorded cooldown causes until a request with a
	// stream callback drains them (see drainPendingKeyReports).
	pendingCauses []*keyCooldownCause
	// forcedChoiceRefusedModels memoizes the models whose endpoint refused a
	// request carrying a forced tool choice (the adaptive downgrade; see
	// forcedToolChoiceDowngraded). Process-scoped: a restart gives the target
	// one failed request to re-prove the refusal.
	forcedChoiceRefusedModels  map[string]bool
	limiter                    *rate.Limiter // optional rate limiter (nil = no rate limiting)
	models                     map[string]config.ModelConfig
	responsesCompat            map[string]*config.ResponsesCompatConfig
	defaultResponsesCompat     *config.ResponsesCompatConfig
	compat                     *config.ProviderCompatConfig // provider-level compat defaults
	store                      *bool                        // provider-level Responses storage preference; nil defaults to false
	parallelToolCalls          *bool                        // provider-level parallel_tool_calls default; nil = true
	trustHTTP400               *bool                        // nil = infer from official preset (codex)
	retryAfterMax              time.Duration                // longest honored Retry-After wait; resolved from retry_after_max_s / preset
	supportedServiceTiers      []config.ServiceTier         // provider-level default non-standard service tiers
	preset                     string                       // trimmed config preset (e.g. "codex")
	responsesWebsocket         *bool                        // provider-level Responses WebSocket preference; nil = preset default
	responseHeaderTimeout      time.Duration                // provider HTTP response-header timeout; 0 means built-in default
	streamIdleTimeout          time.Duration                // provider-level stream idle timeout; 0 means parser defaults
	streamTotalTimeout         time.Duration                // provider-level wall-clock cap for one stream; 0 means no cap
	websocketHandshakeTimeout  time.Duration                // provider-level Responses WebSocket handshake timeout; 0 means default
	keyRotation                string                       // "on_failure" (default) | "per_request"
	keyOrder                   string                       // "sequential" (default, non-Codex) | "random" | "smart" (Codex)
	retryBackoff               string                       // "exponential" (default) | "fixed" | "none"
	retryPacingExplicit        bool                         // retry_backoff or retry_delay_ms was explicitly configured
	retryDelay                 time.Duration                // normalized base/fixed round delay, capped at maxProviderRetryDelay
	retryDelayBase             time.Duration                // test hook; <0 disables retry backoff
	stickyIdx                  int                          // index of the currently pinned key (on_failure rotation)
	oauthRefresher             *OAuthRefresher              // nil if no OAuth support
	lastSelectedKey            string                       // last key returned by SelectKeyWithContext (for inline snapshot selection)
	lastSelectedSlot           int                          // last credential slot returned by SelectKeyWithContext (for switch detection)
	polledRateLimitByCredIdx   map[int]*ratelimit.KeyRateLimitSnapshot
	polledRateLimitAttemptedAt map[int]time.Time
	polledRateLimitSucceededAt map[int]time.Time
	polledRateLimitInFlight    map[int]bool
	inlineDisplaySnap          *ratelimit.KeyRateLimitSnapshot
	codexPollFetchFn           func(context.Context, string, string) ([]*ratelimit.KeyRateLimitSnapshot, error)
	codexPollWG                sync.WaitGroup
	codexPollClosed            bool
	backgroundTaskWG           sync.WaitGroup
	codexLifecycleCtx          context.Context
	codexLifecycleCancel       context.CancelFunc
	onPolledUpdate             func() // called after polled snapshot writes a new snapshot
	effectiveProxyURL          string
	userAgent                  string
	requestCompression         string                  // configured request body compression: "" (preset default) | "off" | "gzip" | "zstd"
	emulation                  *config.EmulationConfig // top-level payload definitions attached at load; nil means nothing to imitate
	emulate                    string                  // provider-level client selector ("codex", "claude"), lowercase; empty keeps Chord's own identity
	authStatePath              string
	authState                  config.AuthStateFile
	authStateMTime             time.Time
	authStateSize              int64
	authStateDigest            string
	authStateMonitor           *authStateMonitor
}

const maxProviderRetryDelay = time.Duration(config.MaxProviderRetryDelayMS) * time.Millisecond

// NewProviderConfig creates a new ProviderConfig.
func NewProviderConfig(name string, cfg config.ProviderConfig, keys []string) *ProviderConfig {
	apiURL := cfg.APIURL
	if apiURL == "" {
		// Default based on type/profile.
		switch {
		case cfg.Type == config.ProviderTypeResponses && cfg.Preset == config.ProviderPresetCodex:
			apiURL = config.OpenAICodexResponsesURL
		}
	}

	models := cfg.Models
	if models == nil {
		models = make(map[string]config.ModelConfig)
	}

	generateContentCompat := make(map[string]*config.GenerateContentCompatConfig, len(models))
	for id, model := range models {
		generateContentCompat[id] = config.ResolveGenerateContentCompat(cfg.Compat, model)
	}
	responsesCompat := make(map[string]*config.ResponsesCompatConfig, len(models))
	for name, model := range models {
		responsesCompat[name], _ = config.ResolveResponsesCompat(cfg.Preset, name, model, cfg.Compat)
	}

	defaultResponsesCompat, _ := config.ResolveResponsesCompat("", "", config.ModelConfig{}, cfg.Compat)

	// Initialize key states from the provided key list.
	keyStates := make([]*KeyState, len(keys))
	for i, k := range keys {
		keyStates[i] = &KeyState{Key: k}
	}

	keyRotation := cfg.KeyRotation
	if keyRotation != config.KeyRotationPerRequest {
		keyRotation = config.KeyRotationOnFailure
	}
	keyOrder := cfg.KeyOrder
	if keyOrder != config.KeyOrderSequential && keyOrder != config.KeyOrderRandom && keyOrder != config.KeyOrderSmart {
		if cfg.Preset == config.ProviderPresetCodex {
			keyOrder = config.KeyOrderSmart
		} else {
			keyOrder = config.KeyOrderSequential
		}
	}

	retryBackoff := strings.TrimSpace(cfg.RetryBackoff)
	switch retryBackoff {
	case config.RetryBackoffFixed, config.RetryBackoffNone:
	default:
		retryBackoff = config.RetryBackoffExponential
	}
	retryDelay := time.Duration(config.DefaultProviderRetryDelayMS) * time.Millisecond
	if cfg.RetryDelayMS != nil && *cfg.RetryDelayMS > 0 {
		retryDelay = durationFromPositiveMillisecondsClamped(int64(*cfg.RetryDelayMS), maxProviderRetryDelay)
	}
	retryPacingExplicit := strings.TrimSpace(cfg.RetryBackoff) != "" || cfg.RetryDelayMS != nil

	// Initialize stickyIdx: for random order, pick a random starting key.
	stickyIdx := 0
	if keyOrder == config.KeyOrderRandom && len(keyStates) > 0 {
		stickyIdx = rand.Intn(len(keyStates))
	}

	var oauthProfile string
	if cfg.Preset == config.ProviderPresetCodex {
		oauthProfile = config.OAuthProfileOpenAICodex
	}

	polledRateLimitByCredIdx := make(map[int]*ratelimit.KeyRateLimitSnapshot)
	polledRateLimitAttemptedAt := make(map[int]time.Time)
	polledRateLimitSucceededAt := make(map[int]time.Time)
	polledRateLimitInFlight := make(map[int]bool)
	codexLifecycleCtx, codexLifecycleCancel := context.WithCancel(context.Background())
	nonStreamTimeout := defaultNonStreamTimeout
	if cfg.NonStreamTimeout != nil {
		nonStreamTimeout = nonStreamTimeoutDuration(*cfg.NonStreamTimeout)
	}

	return &ProviderConfig{
		name:                         name,
		typeName:                     cfg.Type,
		apiURL:                       apiURL,
		authScheme:                   config.EffectiveAuthScheme(cfg.Preset, cfg.Type, apiURL, cfg.AuthScheme),
		stream:                       cfg.Stream == nil || *cfg.Stream,
		nonStreamTimeout:             nonStreamTimeout,
		oauthProfile:                 oauthProfile,
		keyStates:                    keyStates,
		models:                       models,
		responsesCompat:              responsesCompat,
		generateContentCompat:        generateContentCompat,
		defaultGenerateContentCompat: config.ResolveGenerateContentCompat(cfg.Compat, config.ModelConfig{}),
		defaultResponsesCompat:       defaultResponsesCompat,
		compat:                       cfg.Compat,
		store:                        cfg.Store,
		parallelToolCalls:            cfg.ParallelToolCalls,
		trustHTTP400:                 cfg.TrustHTTP400,
		retryAfterMax:                resolveRetryAfterMax(cfg),
		supportedServiceTiers:        append([]config.ServiceTier(nil), cfg.SupportedServiceTiers...),
		preset:                       strings.TrimSpace(cfg.Preset),
		responsesWebsocket:           cfg.ResponsesWebsocket,
		responseHeaderTimeout:        durationFromPositiveSecondsClamped(int64(cfg.ResponseHeaderTimeout), 0),
		streamIdleTimeout:            durationFromPositiveSecondsClamped(int64(cfg.StreamIdleTimeout), 0),
		streamTotalTimeout:           durationFromPositiveSecondsClamped(int64(cfg.StreamTotalTimeout), 0),
		websocketHandshakeTimeout:    durationFromPositiveSecondsClamped(int64(cfg.WebSocketHandshakeTimeout), 0),
		keyRotation:                  keyRotation,
		keyOrder:                     keyOrder,
		retryBackoff:                 retryBackoff,
		retryPacingExplicit:          retryPacingExplicit,
		retryDelay:                   retryDelay,
		stickyIdx:                    stickyIdx,
		lastSelectedSlot:             -1,
		effectiveProxyURL:            "",
		userAgent:                    strings.TrimSpace(cfg.UserAgent),
		requestCompression:           strings.TrimSpace(cfg.Compress),
		emulation:                    cfg.Emulation,
		emulate:                      normalizeEmulateSelector(cfg.Emulate),
		polledRateLimitByCredIdx:     polledRateLimitByCredIdx,
		polledRateLimitAttemptedAt:   polledRateLimitAttemptedAt,
		polledRateLimitSucceededAt:   polledRateLimitSucceededAt,
		polledRateLimitInFlight:      polledRateLimitInFlight,
		codexLifecycleCtx:            codexLifecycleCtx,
		codexLifecycleCancel:         codexLifecycleCancel,
	}
}

// NewProviderImpl creates a provider implementation using the provider's
// configured transport settings and the supplied effective proxy URL.
func NewProviderImpl(providerCfg *ProviderConfig, proxyURL string) (Provider, error) {
	if providerCfg == nil {
		return nil, fmt.Errorf("provider config is nil")
	}
	client, err := newModelHTTPClientWithProxy(proxyURL)
	if err != nil {
		return nil, fmt.Errorf("create HTTP client for %s provider: %w", providerCfg.Type(), err)
	}
	switch providerCfg.Type() {
	case config.ProviderTypeChatCompletions:
		return NewOpenAIProviderWithClient(providerCfg, client, proxyURL)
	case config.ProviderTypeResponses:
		return NewResponsesProviderWithClient(providerCfg, client, proxyURL)
	case config.ProviderTypeMessages:
		return NewAnthropicProviderWithClient(providerCfg, client, proxyURL)
	case config.ProviderTypeGenerateContent:
		return NewGeminiProviderWithClient(providerCfg, client, proxyURL)
	default:
		return nil, fmt.Errorf("unsupported provider type %q", providerCfg.Type())
	}
}

// StoreConfig returns the provider-level store setting (nil means not configured).
func (p *ProviderConfig) StoreConfig() *bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.store
}

// ParallelToolCallsConfig returns the provider-level parallel_tool_calls
// default (nil means not configured; the wire default is true).
func (p *ProviderConfig) ParallelToolCallsConfig() *bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.parallelToolCalls
}

// ResponsesCompat returns the request settings resolved when the provider was built.
func (p *ProviderConfig) ResponsesCompat(modelID string) *config.ResponsesCompatConfig {
	p.mu.Lock()
	defer p.mu.Unlock()
	if compat, ok := p.responsesCompat[modelID]; ok {
		return compat
	}
	return p.defaultResponsesCompat
}

// HostedToolsCompat resolves the hosted_tools catalog entries enabled for a
// target and returns a copy. An explicit empty list disables all hosted tools.
func (p *ProviderConfig) HostedToolsCompat(modelID string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(config.ResolveHostedToolsCompat(p.compat, p.models[modelID].Compat))
}

// ApplyPatchCompat resolves provider defaults with model-level overrides for
// the apply_patch tool surface (enabled) and wire shape (freeform). Both knobs
// are three-state: nil means "not configured", leaving the caller's
// model-name inference as the fallback.
func (p *ProviderConfig) ApplyPatchCompat(modelID string) *config.ApplyPatchCompatConfig {
	p.mu.Lock()
	defer p.mu.Unlock()
	var providerCfg *config.ApplyPatchCompatConfig
	if p.compat != nil {
		providerCfg = p.compat.ApplyPatch
	}
	var modelCfg *config.ApplyPatchCompatConfig
	if model, ok := p.models[modelID]; ok && model.Compat != nil {
		modelCfg = model.Compat.ApplyPatch
	}
	if providerCfg == nil && modelCfg == nil {
		return nil
	}
	if modelCfg == nil {
		return providerCfg
	}
	if providerCfg == nil {
		return modelCfg
	}
	merged := &config.ApplyPatchCompatConfig{}
	*merged = *providerCfg
	if modelCfg.Enabled != nil {
		merged.Enabled = modelCfg.Enabled
	}
	if modelCfg.Freeform != nil {
		merged.Freeform = modelCfg.Freeform
	}
	return merged
}

// ChatCompletionsCompat resolves provider defaults with model-level overrides.
func (p *ProviderConfig) ChatCompletionsCompat(modelID string) *config.ChatCompletionsCompatConfig {
	p.mu.Lock()
	defer p.mu.Unlock()
	var providerCfg *config.ChatCompletionsCompatConfig
	if p.compat != nil {
		providerCfg = p.compat.ChatCompletions
	}
	var modelCfg *config.ChatCompletionsCompatConfig
	if model, ok := p.models[modelID]; ok && model.Compat != nil {
		modelCfg = model.Compat.ChatCompletions
	}
	if providerCfg == nil && modelCfg == nil {
		return nil
	}
	if modelCfg == nil {
		return providerCfg
	}
	if providerCfg == nil {
		return modelCfg
	}
	merged := &config.ChatCompletionsCompatConfig{}
	*merged = *providerCfg
	if modelCfg.SendStreamOptions != nil {
		merged.SendStreamOptions = modelCfg.SendStreamOptions
	}
	if modelCfg.InferFinishReason != nil {
		merged.InferFinishReason = modelCfg.InferFinishReason
	}
	if modelCfg.RequiresToolResultName != nil {
		merged.RequiresToolResultName = modelCfg.RequiresToolResultName
	}
	if modelCfg.RequiresAssistantAfterToolResult != nil {
		merged.RequiresAssistantAfterToolResult = modelCfg.RequiresAssistantAfterToolResult
	}
	if modelCfg.MCPSystemToolsMessage != nil {
		merged.MCPSystemToolsMessage = modelCfg.MCPSystemToolsMessage
	}
	if modelCfg.KeepReasoningEffort != nil {
		merged.KeepReasoningEffort = modelCfg.KeepReasoningEffort
	}
	if modelCfg.NativeThinking != "" {
		merged.NativeThinking = modelCfg.NativeThinking
	}
	return merged
}

// AnthropicCompat resolves provider defaults with model-level overrides for
// the Messages-API request shapes.
func (p *ProviderConfig) AnthropicCompat(modelID string) *config.AnthropicCompatConfig {
	p.mu.Lock()
	defer p.mu.Unlock()
	var providerCfg *config.AnthropicCompatConfig
	if p.compat != nil {
		providerCfg = p.compat.Anthropic
	}
	var modelCfg *config.AnthropicCompatConfig
	if model, ok := p.models[modelID]; ok && model.Compat != nil {
		modelCfg = model.Compat.Anthropic
	}
	if providerCfg == nil && modelCfg == nil {
		return nil
	}
	if modelCfg == nil {
		return providerCfg
	}
	if providerCfg == nil {
		return modelCfg
	}
	merged := &config.AnthropicCompatConfig{}
	*merged = *providerCfg
	if modelCfg.MCPInlineTools != nil {
		merged.MCPInlineTools = modelCfg.MCPInlineTools
	}
	return merged
}

// UsageCompat returns provider-specific usage-field semantic overrides.
func (p *ProviderConfig) UsageCompat() *config.UsageCompatConfig {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.compat == nil {
		return nil
	}
	return p.compat.Usage
}

// compatBool resolves an optional compat toggle against its default.
func compatBool(v *bool, fallback bool) bool {
	if v == nil {
		return fallback
	}
	return *v
}

// EffectiveResponsesWebsocket returns whether the Responses WebSocket transport should be attempted
// for a request on this provider. Codex OAuth keys follow the effective setting (preset default +
// provider override); any other key must opt in explicitly with responses_websocket: true, because
// third-party Responses endpoints are not assumed to support WebSocket mode.
func (p *ProviderConfig) EffectiveResponsesWebsocket(codexOAuthKey bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !codexOAuthKey {
		return p.responsesWebsocket != nil && *p.responsesWebsocket
	}
	return config.EffectiveResponsesWebsocket(p.preset, p.responsesWebsocket)
}

// IsCodexOAuthTransport reports whether this provider uses the official ChatGPT/Codex OAuth wire profile.
func (p *ProviderConfig) IsCodexOAuthTransport() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.oauthProfile == config.OAuthProfileOpenAICodex
}

// AuthScheme returns the resolved request auth scheme. The field is set once in
// NewProviderConfig and never mutated, so no lock is taken (see Name/Type/APIURL).
func (p *ProviderConfig) AuthScheme() string {
	return p.authScheme
}

func (p *ProviderConfig) Preset() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.preset
}

func (p *ProviderConfig) SupportedServiceTiers() []config.ServiceTier {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]config.ServiceTier(nil), p.supportedServiceTiers...)
}

// GetModel returns the ModelConfig for the given model ID.
func (p *ProviderConfig) GetModel(modelID string) (config.ModelConfig, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	m, ok := p.models[modelID]
	return m, ok
}

// emulateFor resolves the client this provider presents as for one request: a
// model-level emulate overrides the provider-level value, and an empty result
// keeps Chord's own identity.
func (p *ProviderConfig) emulateFor(model string) string {
	if model != "" {
		if m, ok := p.GetModel(model); ok {
			if selector := normalizeEmulateSelector(m.Emulate); selector != "" {
				return selector
			}
		}
	}
	return p.emulate
}

// normalizeEmulateSelector canonicalizes a configured emulate value: lowercased
// and trimmed, so the selector comparison at request time is a plain string
// match.
func normalizeEmulateSelector(selector string) string {
	return strings.ToLower(strings.TrimSpace(selector))
}

// ThinkingToolcallCompat resolves thinking-toolcall compatibility config for
// the given model. Provider-level compat acts as defaults, model-level compat
// overrides provider-level fields when present.
func (p *ProviderConfig) ThinkingToolcallCompat(modelID string) *config.ThinkingToolcallCompatConfig {
	p.mu.Lock()
	defer p.mu.Unlock()

	var providerCfg *config.ThinkingToolcallCompatConfig
	if p.compat != nil {
		providerCfg = p.compat.ThinkingToolcall
	}

	var modelCfg *config.ThinkingToolcallCompatConfig
	if m, ok := p.models[modelID]; ok && m.Compat != nil {
		modelCfg = m.Compat.ThinkingToolcall
	}

	if providerCfg == nil && modelCfg == nil {
		return nil
	}

	merged := &config.ThinkingToolcallCompatConfig{}

	if providerCfg != nil {
		merged.Enabled = providerCfg.Enabled
	}

	if modelCfg != nil {
		if modelCfg.Enabled != nil {
			merged.Enabled = modelCfg.Enabled
		}
	}

	return merged
}

// ForcedToolChoiceCompat resolves forced-tool-choice compatibility config for
// the given model. Provider-level compat acts as defaults, model-level compat
// overrides provider-level fields when present.
func (p *ProviderConfig) ForcedToolChoiceCompat(modelID string) *config.ForcedToolChoiceCompatConfig {
	p.mu.Lock()
	defer p.mu.Unlock()

	var providerCfg *config.ForcedToolChoiceCompatConfig
	if p.compat != nil {
		providerCfg = p.compat.ForcedToolChoice
	}

	var modelCfg *config.ForcedToolChoiceCompatConfig
	if m, ok := p.models[modelID]; ok && m.Compat != nil {
		modelCfg = m.Compat.ForcedToolChoice
	}

	if providerCfg == nil && modelCfg == nil {
		return nil
	}

	merged := &config.ForcedToolChoiceCompatConfig{}
	if providerCfg != nil {
		merged.SuppressInThinking = providerCfg.SuppressInThinking
		merged.AutoOnly = providerCfg.AutoOnly
	}
	if modelCfg != nil && modelCfg.SuppressInThinking != nil {
		merged.SuppressInThinking = modelCfg.SuppressInThinking
	}
	if modelCfg != nil && modelCfg.AutoOnly != nil {
		merged.AutoOnly = modelCfg.AutoOnly
	}
	return merged
}

// forcedToolChoiceSuppressedInThinking reports whether the target model
// disallows forced tool_choice while reasoning/thinking is active. Callers use
// it to downgrade loop exit-control "required" to the server default.
func forcedToolChoiceSuppressedInThinking(provider *ProviderConfig, modelID string) bool {
	if provider == nil {
		return false
	}
	cfg := provider.ForcedToolChoiceCompat(modelID)
	return cfg != nil && cfg.SuppressInThinking != nil && *cfg.SuppressInThinking
}

// forcedToolChoiceAutoOnly reports whether the target model only supports
// "auto" tool_choice. Callers use it to downgrade any non-auto choice to the
// server default regardless of reasoning state.
func forcedToolChoiceAutoOnly(provider *ProviderConfig, modelID string) bool {
	if provider == nil {
		return false
	}
	cfg := provider.ForcedToolChoiceCompat(modelID)
	return cfg != nil && cfg.AutoOnly != nil && *cfg.AutoOnly
}

// markForcedChoiceRefused records that the endpoint refused a request carrying
// a forced tool choice for the model, so later requests stop sending one (see
// forcedToolChoiceDowngraded). The adaptive retry in the client sets this when
// the same request succeeds without the choice.
func (p *ProviderConfig) markForcedChoiceRefused(modelID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.forcedChoiceRefusedModels == nil {
		p.forcedChoiceRefusedModels = make(map[string]bool)
	}
	p.forcedChoiceRefusedModels[modelID] = true
}

// forcedChoiceRefused reports whether the adaptive downgrade memo holds the
// model as having refused a forced tool choice.
func (p *ProviderConfig) forcedChoiceRefused(modelID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.forcedChoiceRefusedModels[modelID]
}

// forcedToolChoiceDowngraded reports whether the requested tool_choice has to
// be dropped to the backend default. Two sources trigger the downgrade: the
// target is configured as supporting only "auto", or the target's endpoint
// refused a forced choice earlier and the adaptive retry proved the request
// succeeds without it. An empty or explicit "auto" choice is left alone so
// callers stay free to send it as-is.
func forcedToolChoiceDowngraded(provider *ProviderConfig, modelID, toolChoice string) bool {
	if toolChoice == "" || toolChoice == "auto" {
		return false
	}
	return forcedToolChoiceAutoOnly(provider, modelID) || provider.forcedChoiceRefused(modelID)
}

// ReasoningContinuityCompat resolves reasoning-continuity compatibility config
// for the given model. Provider-level compat acts as defaults, model-level
// compat overrides provider-level fields when present.
func (p *ProviderConfig) ReasoningContinuityCompat(modelID string) *config.ReasoningContinuityCompatConfig {
	p.mu.Lock()
	defer p.mu.Unlock()

	var providerCfg *config.ReasoningContinuityCompatConfig
	if p.compat != nil {
		providerCfg = p.compat.ReasoningContinuity
	}

	var modelCfg *config.ReasoningContinuityCompatConfig
	if m, ok := p.models[modelID]; ok && m.Compat != nil {
		modelCfg = m.Compat.ReasoningContinuity
	}

	if providerCfg == nil && modelCfg == nil {
		return nil
	}

	merged := &config.ReasoningContinuityCompatConfig{}

	if providerCfg != nil {
		merged.Mode = providerCfg.Mode
		merged.Contract = providerCfg.Contract
		merged.ReasoningReplay = providerCfg.ReasoningReplay
	}

	if modelCfg != nil && strings.TrimSpace(modelCfg.Mode) != "" {
		merged.Mode = modelCfg.Mode
	}
	if modelCfg != nil && strings.TrimSpace(modelCfg.Contract) != "" {
		merged.Contract = modelCfg.Contract
	}
	if modelCfg != nil && strings.TrimSpace(modelCfg.ReasoningReplay) != "" {
		merged.ReasoningReplay = modelCfg.ReasoningReplay
	}

	return merged
}

// RequestOverrides resolves protocol-agnostic request patches for the given
// model. Provider-level maps act as defaults and model-level keys override them.
func (p *ProviderConfig) RequestOverrides(modelID string) config.RequestOverridesConfig {
	p.mu.Lock()
	defer p.mu.Unlock()

	var providerCfg, modelCfg *config.RequestOverridesConfig
	if p.compat != nil {
		providerCfg = p.compat.RequestOverrides
	}
	if m, ok := p.models[modelID]; ok && m.Compat != nil {
		modelCfg = m.Compat.RequestOverrides
	}

	merged := config.RequestOverridesConfig{}
	for _, cfg := range []*config.RequestOverridesConfig{providerCfg, modelCfg} {
		if cfg == nil {
			continue
		}
		merged.Body = mergeAnyMaps(merged.Body, cfg.Body)
		merged.RenameBodyFields = mergeStringPointerMaps(merged.RenameBodyFields, cfg.RenameBodyFields)
		merged.Headers = mergeHeaderPointerMaps(merged.Headers, cfg.Headers)
	}
	return merged
}

func mergeAnyMaps(base, override map[string]any) map[string]any {
	if len(base) == 0 && len(override) == 0 {
		return nil
	}
	merged := make(map[string]any, len(base)+len(override))
	for key, value := range base {
		merged[key] = cloneRequestOverrideValue(value)
	}
	for key, value := range override {
		baseNested, baseOK := merged[key].(map[string]any)
		overrideNested, overrideOK := value.(map[string]any)
		if baseOK && overrideOK {
			merged[key] = mergeAnyMaps(baseNested, overrideNested)
		} else {
			merged[key] = cloneRequestOverrideValue(value)
		}
	}
	return merged
}

func cloneRequestOverrideValue(value any) any {
	switch value := value.(type) {
	case map[string]any:
		return mergeAnyMaps(nil, value)
	case []any:
		cloned := make([]any, len(value))
		for i, item := range value {
			cloned[i] = cloneRequestOverrideValue(item)
		}
		return cloned
	default:
		return value
	}
}

func mergeStringPointerMaps(base, override map[string]*string) map[string]*string {
	if len(base) == 0 && len(override) == 0 {
		return nil
	}
	merged := make(map[string]*string, len(base)+len(override))
	for key, value := range base {
		merged[key] = cloneStringPointer(value)
	}
	for key, value := range override {
		merged[key] = cloneStringPointer(value)
	}
	return merged
}

func cloneStringPointer(value *string) *string {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func mergeHeaderPointerMaps(base, override map[string]*string) map[string]*string {
	if len(base) == 0 && len(override) == 0 {
		return nil
	}
	merged := make(map[string]*string, len(base)+len(override))
	for key, value := range base {
		merged[http.CanonicalHeaderKey(key)] = cloneStringPointer(value)
	}
	for key, value := range override {
		merged[http.CanonicalHeaderKey(key)] = cloneStringPointer(value)
	}
	return merged
}

// GetRetryDelay returns the delay before the next retry round.
// The current model-pool cursor provider owns the generated delay between full
// retry rounds; fallback targets never sleep independently within a round.
// Mandatory key cooldown waits remain active even when this returns zero.
func (p *ProviderConfig) GetRetryDelay(attempt int) time.Duration {
	if attempt <= 0 {
		return 0
	}
	if p.retryDelayBase < 0 {
		return 0
	}
	switch p.retryBackoff {
	case config.RetryBackoffNone:
		return 0
	case config.RetryBackoffFixed:
		return p.retryDelay
	default:
		baseDelay := p.retryDelay
		if p.retryDelayBase > 0 {
			baseDelay = p.retryDelayBase
		}
		return saturatingDoublingDuration(baseDelay, maxProviderRetryDelay, attempt-1)
	}
}

// EffectiveProxyURL returns the effective proxy URL configured for this provider.
func (p *ProviderConfig) EffectiveProxyURL() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.effectiveProxyURL
}

// UserAgent returns the provider-level User-Agent override, or empty for the default.
func (p *ProviderConfig) UserAgent() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.userAgent
}

// RequestCompression returns the effective upstream request body compression
// encoding: "" (disabled), "gzip", or "zstd". Unset follows the preset, so a
// codex provider sends zstd bodies the way the Codex client does.
func (p *ProviderConfig) RequestCompression() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return config.EffectiveRequestCompression(p.preset, p.requestCompression)
}

func (p *ProviderConfig) Name() string {
	return p.name
}

// Type returns the provider type.
func (p *ProviderConfig) Type() string {
	return p.typeName
}

// ResponseHeaderTimeout returns the timeout from starting an HTTP request until
// its response headers arrive, including writing the request body.
func (p *ProviderConfig) ResponseHeaderTimeout() time.Duration {
	return p.responseHeaderTimeout
}

// IsStreaming resolves the transport mode for a model. Model settings override
// the provider default; unset configuration preserves streaming behavior.
func (p *ProviderConfig) IsStreaming(modelID string) bool {
	if model, ok := p.GetModel(modelID); ok && model.Stream != nil {
		return *model.Stream
	}
	return p.stream
}

const defaultNonStreamTimeout = 10 * time.Minute

// NonStreamTimeout resolves the total deadline for one non-streaming HTTP
// attempt. An explicit model or provider zero selects the built-in default.
func (p *ProviderConfig) NonStreamTimeout(modelID string) time.Duration {
	model, ok := p.GetModel(modelID)
	if ok && model.NonStreamTimeout != nil {
		return nonStreamTimeoutDuration(*model.NonStreamTimeout)
	}
	return p.nonStreamTimeout
}

func nonStreamTimeoutDuration(seconds int) time.Duration {
	if seconds <= 0 {
		return defaultNonStreamTimeout
	}
	return durationFromPositiveSecondsClamped(int64(seconds), 0)
}

// StreamIdleTimeout returns the provider-level stream idle timeout override.
func (p *ProviderConfig) StreamIdleTimeout() time.Duration {
	return p.streamIdleTimeout
}

// StreamTotalTimeout returns the provider-level wall-clock cap for a single
// stream, counted from when the HTTP body reader is wrapped or, for Codex
// Responses WebSocket, when that request's read loop starts. Zero means no
// cap: a stream that keeps producing data is never cut off by elapsed time
// alone, which is the default because a long healthy stream is not a fault.
// Set it to bound a stream that drips data indefinitely without ever
// finishing — the one shape stream_idle_timeout cannot catch, since every
// arrival resets the idle timer.
func (p *ProviderConfig) StreamTotalTimeout() time.Duration {
	return p.streamTotalTimeout
}

// WebSocketHandshakeTimeout returns the provider-level Responses WebSocket handshake timeout override.
func (p *ProviderConfig) WebSocketHandshakeTimeout() time.Duration {
	return p.websocketHandshakeTimeout
}

// APIURL returns the provider's complete API URL.
func (p *ProviderConfig) APIURL() string {
	return p.apiURL
}
