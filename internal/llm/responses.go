package llm

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/executiongate"
	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/modelcompat"
	"github.com/keakon/chord/internal/ratelimit"
	"github.com/keakon/chord/internal/reasoningtext"
)

// ResponsesProvider implements streaming completion against the OpenAI Responses API.
// The Responses API uses a different wire format than Chat Completions:
// - Request: `input` array of items instead of `messages`
// - Response: item-based events (response.output_item.added, etc.)
// - Tool calls: `function_call` items instead of `tool_calls` in assistant messages
type ResponsesProvider struct {
	provider     *ProviderConfig
	client       *http.Client
	dumpWriter   atomic.Pointer[DumpWriter]
	traceWriter  atomic.Pointer[TraceWriter]
	proxyScheme  string
	dialProxyURL string
	// bodyReuse caches the marshaled HTTP request body across a target's key
	// attempts; see requestBodyReuse. The WebSocket transport bypasses it.
	bodyReuse requestBodyReuse
	// codexWSCompleteFn is a test seam for the Codex WebSocket path. Production
	// uses completeStreamCodexWebSocket directly.
	codexWSCompleteFn       func(context.Context, string, string, string, *responsesRequest, []responsesInputItem, StreamCallback, time.Time, codexWSCompleteOptions) (*message.Response, bool, error)
	responsesSteerConnectFn func(context.Context, string, string, string, *ResponsesSteerSession) error

	codexWSMu             sync.Mutex
	codexWSConn           *codexWSConnection
	codexWSNoIncremental  map[codexWSModelRoute]struct{}
	codexWSLastKey        string
	codexWSLastAPIURL     string
	codexWSLastModel      string
	codexWSLastSessionKey string
	codexWSLastRespID     string
	codexWSLastInpLen     int
	codexWSLastInpSig     string
	codexWSLastReqSig     string
	lastTransportUsed     atomic.Value // string: "websocket" | "http"
}

// NewResponsesProviderWithClient creates a new ResponsesProvider using a caller-supplied HTTP client.
func NewResponsesProviderWithClient(provider *ProviderConfig, client *http.Client, proxyURL string) (*ResponsesProvider, error) {
	return &ResponsesProvider{
		provider:     provider,
		client:       client,
		proxyScheme:  ProxyScheme(proxyURL),
		dialProxyURL: strings.TrimSpace(proxyURL),
	}, nil
}

// NewResponsesProvider creates a new ResponsesProvider.
func NewResponsesProvider(provider *ProviderConfig, proxyURL string) (*ResponsesProvider, error) {
	client, err := newModelHTTPClientWithProxy(proxyURL)
	if err != nil {
		return nil, fmt.Errorf("create HTTP client for responses provider: %w", err)
	}
	return &ResponsesProvider{
		provider:     provider,
		client:       client,
		proxyScheme:  ProxyScheme(proxyURL),
		dialProxyURL: strings.TrimSpace(proxyURL),
	}, nil
}

// ReleaseBodyCache drops the cached request body built from this messages
// slice; see requestBodyReuse.release for why the match is slice-scoped.
func (r *ResponsesProvider) ReleaseBodyCache(msgs *message.Message, msgsLen int) {
	r.bodyReuse.release(msgs, msgsLen)
}

func (r *ResponsesProvider) SetDumpWriter(w *DumpWriter) {
	r.dumpWriter.Store(w)
}

func (r *ResponsesProvider) SetTraceWriter(w *TraceWriter) {
	r.traceWriter.Store(w)
}

func (r *ResponsesProvider) LastTransportUsed() string {
	if r == nil {
		return ""
	}
	if v := r.lastTransportUsed.Load(); v != nil {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// responsesRequest is the request body for the Responses API.
//
// Field order follows the Codex client's declared order (model, stream,
// service_tier, input, tools, tool_choice, parallel_tool_calls, reasoning,
// store, include, prompt_cache_key, text, client_metadata) so the small routing
// fields precede a potentially multi-megabyte input array for gateways that
// inspect bodies incrementally. Fields Chord sends that Codex does not sit next
// to the closest Codex field.
type responsesRequest struct {
	Type               string                 `json:"type,omitempty"`
	Model              string                 `json:"model"`
	Stream             bool                   `json:"stream"`
	ServiceTier        string                 `json:"service_tier,omitempty"`
	PreviousResponseID string                 `json:"previous_response_id,omitempty"`
	Input              []responsesInputItem   `json:"input"`
	Tools              []responsesTool        `json:"tools"`
	ToolChoice         string                 `json:"tool_choice,omitempty"`
	ParallelToolCalls  *bool                  `json:"parallel_tool_calls,omitzero"`
	Reasoning          *reasoningConfig       `json:"reasoning,omitzero"`
	Store              bool                   `json:"store"`
	Include            []string               `json:"include"`
	MaxOutputTokens    int                    `json:"max_output_tokens,omitzero"`
	PromptCacheKey     string                 `json:"prompt_cache_key,omitempty"`
	PromptCacheOptions *responsesCacheControl `json:"prompt_cache_options,omitzero"`
	Text               *textConfig            `json:"text,omitzero"`
	ClientMetadata     map[string]string      `json:"client_metadata,omitempty"`
	Generate           *bool                  `json:"generate,omitzero"`
	omitStore          bool
	omitInclude        bool
}

func (r responsesRequest) MarshalJSON() ([]byte, error) {
	type alias responsesRequest
	r.Input = normalizeResponsesInput(r.Input)
	r.Tools = normalizeResponsesTools(r.Tools)
	r.Include = normalizeResponsesInclude(r.Include)
	if r.omitStore || r.omitInclude {
		// The shallower fields shadow the embedded ones, so rejected optional
		// fields are omitted entirely rather than serialized as empty values.
		type withoutOptionalFields struct {
			alias
			Store   *bool     `json:"store,omitzero"`
			Include *[]string `json:"include,omitzero"`
		}
		out := withoutOptionalFields{alias: alias(r)}
		if !r.omitStore {
			out.Store = &r.Store
		}
		if r.omitInclude {
			out.Include = nil
		} else {
			out.Include = &r.Include
		}
		return jsonx.Marshal(out)
	}
	return jsonx.Marshal(alias(r))
}

// responsesInputItem represents an item in the Responses API input array.
// The API expects "arguments" to be a string (JSON-serialized object), not an object.
type responsesInputItem struct {
	Raw               json.RawMessage `json:"-"`
	Type              string          `json:"type"` // "message", "function_call", "function_call_output", "custom_tool_call", "custom_tool_call_output", "reasoning", "additional_tools"
	ID                string          `json:"id,omitempty"`
	Role              string          `json:"role,omitempty"`
	Content           any             `json:"content,omitzero"`
	Name              string          `json:"name,omitempty"`
	CallID            string          `json:"call_id,omitempty"`
	ApprovalRequestID string          `json:"approval_request_id,omitempty"`
	Execution         string          `json:"execution,omitempty"`
	Output            any             `json:"output,omitzero"`
	Arguments         string          `json:"arguments,omitempty"` // JSON object as string per API spec
	// Input carries the freeform text of a custom_tool_call input item.
	Input  string          `json:"input,omitempty"`
	Status string          `json:"status,omitempty"` // tool call replay status
	Phase  string          `json:"phase,omitempty"`
	Tools  []responsesTool `json:"tools,omitempty"`
	// Summary is a pointer so a reasoning item can serialize an explicit empty
	// [] (API rejects a missing summary field) while other item types omit it.
	Summary          *[]responsesReasoningSummaryPayload `json:"summary,omitzero"`
	EncryptedContent string                              `json:"encrypted_content,omitempty"`
}

// responsesDeveloperItemRole is the message role Codex gives the request-prefix
// items it rebuilds every time: the base-instructions message and dynamically
// mounted additional_tools.
const responsesDeveloperItemRole = "developer"

// responsesContentBlock is a content block within a message item.
type responsesContentBlock struct {
	PromptCacheBreakpoint *responsesCacheControl `json:"prompt_cache_breakpoint,omitzero"`
	Type                  string                 `json:"type"` // "input_text", "output_text", "input_image", "input_file"
	Text                  string                 `json:"text,omitempty"`
	Refusal               string                 `json:"refusal,omitempty"`
	ImageURL              string                 `json:"image_url,omitempty"`
	Detail                string                 `json:"detail,omitempty"`
	Filename              string                 `json:"filename,omitempty"`  // input_file: display filename
	FileData              string                 `json:"file_data,omitempty"` // input_file: data URL (data:application/pdf;base64,...)
}

// responsesTool is a tool definition for the Responses API.
// The Responses API expects "parameters" (not "params") for tool schemas.
type responsesTool struct {
	Type        string     `json:"type"`
	Name        string     `json:"name"`
	Description string     `json:"description,omitempty"`
	Parameters  toolSchema `json:"parameters,omitempty"`
	// Format carries the constraint-decoding block for custom (freeform)
	// tools. Custom tools must not send "parameters".
	Format *responsesToolFormat `json:"format,omitzero"`
	// Strict explicitly opts a JSON function tool out of server-side strict
	// schema normalization: some Responses hosts rewrite a tool whose schema
	// omits strict into strict mode (every property required), silently making
	// schemas that rely on omitted optional fields inexpressible. It is a
	// pointer so only the function conversion entry points emit strict:false;
	// custom tools keep it nil and never serialize the field.
	Strict *bool `json:"strict,omitzero"`
}

// reasoningConfig configures reasoning models.
type reasoningConfig struct {
	Effort  string `json:"effort,omitempty"`  // e.g. "low"|"medium"|"high"|"xhigh"
	Summary string `json:"summary,omitempty"` // "auto"|"concise"|"detailed"
}

type textConfig struct {
	Verbosity string `json:"verbosity,omitempty"` // "low"|"medium"|"high"
}

// responsesReasoningProbeFields mirrors the omitempty encoding of
// reasoningConfig so the reasoning-active probe sees exactly the fields the
// backend will see. Encoding an absent effort as a present "" would make the
// probe read it as an explicit opt-out and mask a summary that still turns
// thinking on — the effort-omitted/summary-carried shape Codex emits.
func responsesReasoningProbeFields(effort, summary string) map[string]any {
	fields := make(map[string]any, 2)
	if effort != "" {
		fields["effort"] = effort
	}
	if summary != "" {
		fields["summary"] = summary
	}
	return fields
}

const responsesEncryptedReasoningInclude = "reasoning.encrypted_content"

const (
	responsesClientMetadataInstallationID = "x-codex-installation-id"
	responsesClientMetadataSessionID      = "session_id"
	responsesClientMetadataThreadID       = "thread_id"
	responsesClientMetadataTurnID         = "turn_id"
	responsesClientMetadataTurnMetadata   = "x-codex-turn-metadata"
	responsesClientMetadataWindowID       = "x-codex-window-id"
)

func responsesDeveloperInstructionsItem(sessionKey, systemPrompt string) responsesInputItem {
	var itemID string
	if sessionKey != "" {
		itemID = baseInstructionsItemID(sessionKey, systemPrompt)
	}
	return responsesInputItem{
		Type: "message",
		ID:   itemID,
		Role: responsesDeveloperItemRole,
		Content: []responsesContentBlock{
			{Type: "input_text", Text: systemPrompt},
		},
	}
}

func responsesReasoningIncludes() []string {
	return []string{responsesEncryptedReasoningInclude}
}

func normalizeResponsesInput(input []responsesInputItem) []responsesInputItem {
	if input == nil {
		return []responsesInputItem{}
	}
	return input
}

func normalizeResponsesTools(tools []responsesTool) []responsesTool {
	if tools == nil {
		return []responsesTool{}
	}
	return tools
}

func normalizeResponsesInclude(include []string) []string {
	if include == nil {
		return []string{}
	}
	return include
}

func responsesConfiguredStore(provider *ProviderConfig, model string) bool {
	var modelStore *bool
	if provider != nil {
		if m, ok := provider.GetModel(model); ok {
			modelStore = m.Store
		}
	}
	var providerStore *bool
	if provider != nil {
		providerStore = provider.StoreConfig()
	}
	return config.EffectiveStore(providerStore, modelStore)
}

type responsesTurnMetadataPayload struct {
	InstallationID         string `json:"installation_id,omitempty"`
	SessionID              string `json:"session_id,omitempty"`
	ThreadID               string `json:"thread_id,omitempty"`
	ThreadSource           string `json:"thread_source,omitempty"`
	TurnID                 string `json:"turn_id,omitempty"`
	WindowID               string `json:"window_id,omitempty"`
	WindowNumber           uint64 `json:"window_number"`
	ContextWindowID        string `json:"context_window_id,omitempty"`
	Sandbox                string `json:"sandbox,omitempty"`
	RequestKind            string `json:"request_kind,omitempty"`
	TurnStartedAtUnixMilli int64  `json:"turn_started_at_unix_ms,omitzero"`
}

func responsesClientMetadata(wire responsesWireIdentity, state *ResponsesTurnState) map[string]string {
	if wire.sessionID == "" {
		return nil
	}
	if state == nil {
		state = NewResponsesTurnState()
	}
	turnID, startedAt := state.metadataIdentity()
	installation := installationID()
	metadata := map[string]string{
		responsesClientMetadataSessionID: wire.sessionID,
		responsesClientMetadataThreadID:  wire.sessionID,
		responsesClientMetadataTurnID:    turnID,
		responsesClientMetadataWindowID:  wire.windowID,
	}
	if installation != "" {
		metadata[responsesClientMetadataInstallationID] = installation
	}
	turnMetadata := responsesTurnMetadataPayload{
		InstallationID:         installation,
		SessionID:              wire.sessionID,
		ThreadID:               wire.sessionID,
		ThreadSource:           wire.threadSource,
		TurnID:                 turnID,
		WindowID:               wire.windowID,
		WindowNumber:           wire.windowNumber,
		ContextWindowID:        wire.contextWindowID,
		Sandbox:                "none",
		RequestKind:            "turn",
		TurnStartedAtUnixMilli: startedAt.UnixMilli(),
	}
	if data, err := jsonx.Marshal(turnMetadata); err == nil {
		metadata[responsesClientMetadataTurnMetadata] = string(data)
	}
	return metadata
}

// resolveResponsesReasoningFields normalizes the effort value and applies the
// summary default so every Responses request carries a consistent shape.
func resolveResponsesReasoningFields(effort, summary string) (string, string) {
	effort = resolveResponsesReasoningEffort(effort)
	if summary == "" && openAIReasoningEffortActive(effort) {
		summary = "auto"
	} else if summary == "none" {
		summary = ""
	}
	return effort, summary
}

func (r *ResponsesProvider) CompleteStream(
	ctx context.Context,
	apiKey string,
	model string,
	systemPrompt string,
	messages []message.Message,
	tools []message.ToolDefinition,
	maxTokens int,
	tuning RequestTuning,
	cb StreamCallback,
) (*message.Response, error) {
	if ResponsesTurnStateFromContext(ctx) == nil {
		ctx = WithResponsesTurnState(ctx, NewResponsesTurnState())
	}
	markRequestPrepared(ctx)
	ot := tuning.OpenAI
	dumpWriter := r.dumpWriter.Load()
	traceWriter := r.traceWriter.Load()
	// The trace collector only books diagnostics; without a trace writer it
	// would burn per-chunk work (event dedup, tool-input accounting) for a
	// record nobody persists, so the raw callback is wired straight through.
	var traceCollector *llmTraceCollector
	traceCB := cb
	if traceWriter != nil {
		traceCollector = newLLMTraceCollector("responses", model, cb)
		traceCB = traceCollector.Callback
	}
	useOpenAIOAuth := r.provider != nil && r.provider.isOpenAIOAuthKey(apiKey)
	url := r.provider.APIURL()
	if useOpenAIOAuth {
		url = resolveOpenAIOAuthAPIURL(url)
	}

	// Validate API URL.
	if !config.APIURLPathHasSuffix(url, "/responses") {
		log.Warnf("ResponsesProvider called with non-Responses API URL model=%v api_url=%v expected=%v", model, url, "*/responses")
	}

	store := responsesConfiguredStore(r.provider, model)
	freeform := shouldEmitFreeformApplyPatch(r.provider, model)
	var overrides config.RequestOverridesConfig
	if r.provider != nil {
		overrides = r.provider.RequestOverrides(model)
	}
	localSessionKey := strings.TrimSpace(tuning.SessionKey)
	// The client identity the Responses wire carries is a UUID derived from
	// Chord's local session key, not the session directory name itself. The
	// derivation is deterministic, so resuming a session — or restarting the
	// process — reproduces the same value and keeps the provider-side cache
	// affinity the session-id header and prompt_cache_key are used for.
	wire := deriveResponsesWireIdentity(localSessionKey, tuning.WindowNumber, tuning.SubAgentSession)
	sessionKey := wire.sessionID
	streaming := r.provider.IsStreaming(model) || tuning.HostedTool != nil || tuning.nativeTool != nil
	wsEligible := streaming && (r.provider.EffectiveResponsesWebsocket(useOpenAIOAuth) || tuning.ResponsesSteer != nil) &&
		requestOverridesEmpty(overrides) && tuning.HostedTool == nil && tuning.nativeTool == nil
	rc := r.provider.ResponsesCompat(model)

	// buildResponsesRequest converts the history and marshals the body. It is
	// cached per target across key-rotation attempts (requestBodyReuse): the
	// marshaled body depends on the request surface plus static per-target
	// config, not on the API key. Turn metadata embeds the build-time start
	// stamp and turn ID, so retries of one logical request share one turn
	// identity instead of minting a fresh one per attempt.
	buildResponsesRequest := func() ([]byte, any, error) {
		if ht := tuning.HostedTool; ht != nil {
			reqBody, err := newResponsesHostedRequest(model, systemPrompt, hostedSubRequestText(messages), sessionKey, ht, maxTokens, store, rc)
			if err != nil {
				return nil, nil, err
			}
			if r.provider.codexShapeEmulated(model) {
				applyResponsesHostedCodexShape(&reqBody, ot.ParallelToolCalls, rc)
			}
			if reqBody.PromptCacheKey != "" {
				reqBody.ClientMetadata = responsesClientMetadata(wire, ResponsesTurnStateFromContext(ctx))
			}
			reqBody.ServiceTier = ot.ServiceTier
			bodyBytes, err := jsonx.Marshal(reqBody)
			if err != nil {
				return nil, nil, fmt.Errorf("marshal request body: %w", err)
			}
			bodyBytes, err = applyRequestBodyOverridesWithStreamMode(bodyBytes, overrides, streaming, true, true)
			if err != nil {
				return nil, nil, err
			}
			return bodyBytes, responsesRequest{ClientMetadata: reqBody.ClientMetadata}, nil
		}

		// Convert messages to Responses API format. The system prompt is not part of the
		// history: it opens the input as the developer base-instructions item (below),
		// which keeps typed system messages out of input for backends that reject
		// them. apply_patch history replays in the shape matching
		// this request's tool declarations (freeform custom_tool_call or JSON
		// function_call), so the model sees the same wire form it is asked to emit.
		wireMessages := messages
		var err error
		if tuning.ResponsesSteer != nil && tuning.ResponsesSteerContinuation {
			wireMessages, err = responsesSteerMessagesAfterParent(messages, tuning.ResponsesSteer.ContinuationParentID())
			if err != nil {
				return nil, nil, &ResponsesSteerOutcomeUnknownError{Cause: err}
			}
		}
		replayMessages, err := projectNativeImageReplay(ctx, wireMessages)
		if err != nil {
			return nil, nil, &NativeToolError{Cause: err}
		}
		replayMessages = materializeResponsesReplayBlobs(replayMessages)
		// Keep the Responses HTTP request shape aligned with codex-rs for every
		// Responses provider, not only preset:codex. Some relay endpoints validate
		// these fields as the Responses client contract and reject narrower OpenAI
		// samples that omit them. Provider compat.responses toggles can drop
		// individual fields for gateways that reject them instead.
		// Mimicking the Codex client's own body layout is an explicit opt-in
		// (emulate: codex) on top of the transport the codex preset selects: the
		// tool fields stay in the body even when a request declares no tools.
		codexShape := r.provider.codexShapeEmulated(model)
		var sendStore, sendToolChoice, sendParallelToolCalls, sendPromptCacheKey, sendReasoningInclude, sendMaxOutputTokens, sendPromptCacheOptions *bool
		if rc != nil {
			sendStore = rc.SendStore
			sendToolChoice = rc.SendToolChoice
			sendParallelToolCalls = rc.SendParallelToolCalls
			sendPromptCacheKey = rc.SendPromptCacheKey
			sendReasoningInclude = rc.SendReasoningInclude
			sendMaxOutputTokens = rc.SendMaxOutputTokens
			sendPromptCacheOptions = rc.SendPromptCacheOptions
		}
		cacheBreakpoints := responsesCacheBreakpointsEnabled(r.provider, model)
		apiInput := convertMessagesToResponsesWithItemIDs("", replayMessages, store, freeform, cacheBreakpoints)

		// Validate that we have at least one input item.
		if len(apiInput) == 0 {
			return nil, nil, fmt.Errorf("responses API requires at least one input item (system prompt or user message), system_prompt=%q messages_len=%d", systemPrompt, len(messages))
		}

		// Debug: log input length
		log.Debugf("responses input system_prompt_len=%v messages_len=%v api_input_len=%v", len(systemPrompt), len(messages), len(apiInput))

		// Convert tools. apply_patch may be emitted as a freeform custom tool for
		// targets that support it (see convertToolsToResponsesForTarget).
		apiTools := convertToolsToResponsesForTarget(r.provider, model, tools)

		// HTTP path is full-input only. We do not send previous_response_id here;
		// connection-scoped reuse belongs to the Codex WebSocket transport.
		fullInput := apiInput
		// Hoist reasoning computation so the reasoning replay synthesis below shares
		// the same reasoning-active signal as the request body.
		effectiveReasoningEffort, effectiveReasoningSummary := resolveResponsesReasoningFields(ot.EffectiveReasoningEffort(), ot.ReasoningSummary)
		// Body overrides can enable thinking server-side (e.g. a gateway-injected
		// thinking key) even when tuning carries no explicit effort or summary.
		continuityMode := reasoningContinuityCompatMode(r.provider, model)
		forcedToolChoiceSuppressed := ot.ToolChoice == "required" && forcedToolChoiceSuppressedInThinking(r.provider, model)
		autoOnlyChoice := forcedToolChoiceDowngraded(r.provider, model, ot.ToolChoice)
		needsReasoningState := continuityMode == modelcompat.ReasoningContinuityOpenAIVisible ||
			forcedToolChoiceSuppressed
		reasoningActive := false
		if needsReasoningState {
			reasoningProbe := make(map[string]any, 1)
			if reasoning := responsesReasoningProbeFields(effectiveReasoningEffort, effectiveReasoningSummary); len(reasoning) > 0 {
				reasoningProbe["reasoning"] = reasoning
			}
			var reasoningErr error
			reasoningActive, reasoningErr = effectiveRequestReasoningActive(reasoningProbe, overrides)
			if reasoningErr != nil {
				return nil, nil, reasoningErr
			}
		}

		// DeepSeek-family Responses backends reject a thinking-mode continuation
		// whose replayed function-call turns carry no reasoning_text. Synthesize an
		// empty reasoning_text item for turns whose native reasoning was dropped
		// across a model switch or compaction; if the backend still requires the
		// actual text, the replay ladder textifies those tool trajectories on
		// retry. The openai_visible continuity mode also covers the Responses wire
		// here: on chat it replays reasoning_content, on Responses it replays
		// reasoning_text.
		if reasoningActive && continuityMode == modelcompat.ReasoningContinuityOpenAIVisible {
			fullInput = fillResponsesReasoningForReplay(fullInput)
		}

		// The top-level instructions field is not prompt-cached on GPT-6.2+ models,
		// so the base instructions open the input as a developer message on every
		// Responses target. Its id is derived from the thread and the text, so
		// retries and a resumed thread rebuild the same prefix item and the cached
		// prefix stays byte-identical.
		if systemPrompt != "" {
			fullInput = append([]responsesInputItem{responsesDeveloperInstructionsItem(sessionKey, systemPrompt)}, fullInput...)
		}
		if tuning.ResponsesSteer != nil && tuning.ResponsesSteerContinuation {
			parentID := tuning.ResponsesSteer.ContinuationParentID()
			required, requiredErr := responsesSteerRequiredInputFromParent(messages, parentID, fullInput)
			if requiredErr != nil {
				return nil, nil, &ResponsesSteerOutcomeUnknownError{Cause: fmt.Errorf("responses steer continuation for parent %q: %w", parentID, requiredErr)}
			}
			pendingRequired := tuning.ResponsesSteer.RequiredInput()
			if len(pendingRequired) > 0 && !equalResponsesSteerRequiredInputSet(pendingRequired, required) {
				return nil, nil, &ResponsesSteerOutcomeUnknownError{Cause: fmt.Errorf("responses steer pending input does not match finalized calls for parent %q", parentID)}
			}
			fullInput, err = filterResponsesSteerContinuationInput(fullInput, required)
			if err != nil {
				return nil, nil, &ResponsesSteerOutcomeUnknownError{Cause: fmt.Errorf("responses steer continuation for parent %q: %w", parentID, err)}
			}
		}

		reqBody := responsesRequest{
			Model:   model,
			Tools:   apiTools,
			Store:   store,
			Stream:  streaming,
			Include: []string{},
		}
		// Tool-only fields are rejected by some Responses-compatible relays when
		// no tools are declared. Mirror the chat-completions gating: with tools
		// present, an explicit tuning override wins, otherwise default to true.
		// parallel_tool_calls governs how many tool calls one response may carry,
		// which is exactly what the Tool Selection prompt asks the model to batch;
		// whether those calls then run concurrently is decided by the local tool
		// pipeline (it serializes dependent and side-effecting calls), so a custom
		// (freeform) apply_patch is no reason to forbid the emission. Gateways that
		// reject the combination are handled by configuring parallel_tool_calls:
		// false explicitly.
		// The Codex client sends both fields unconditionally, so Codex emulation
		// keeps them in the body even for a tool-less request (summarization,
		// compaction).
		if len(apiTools) > 0 || codexShape {
			if compatBool(sendParallelToolCalls, true) {
				if ot.ParallelToolCalls != nil {
					reqBody.ParallelToolCalls = ot.ParallelToolCalls
				} else {
					reqBody.ParallelToolCalls = new(true)
				}
			}
			if compatBool(sendToolChoice, true) {
				reqBody.ToolChoice = "auto"
			}
			if ot.ToolChoice != "" && !autoOnlyChoice && (ot.ToolChoice != "required" || !reasoningActive || !forcedToolChoiceSuppressed) {
				reqBody.ToolChoice = ot.ToolChoice
			}
		}
		reqBody.omitStore = !compatBool(sendStore, true)
		reqBody.omitInclude = !compatBool(sendReasoningInclude, true)
		reqBody.Input = fullInput
		if cacheBreakpoints && compatBool(sendPromptCacheOptions, false) {
			if options := responsesPromptCacheOptions(messages, fullInput); options != nil {
				reqBody.PromptCacheOptions = options
			}
		}
		if sessionKey != "" && compatBool(sendPromptCacheKey, true) {
			reqBody.PromptCacheKey = sessionKey
			reqBody.ClientMetadata = responsesClientMetadata(wire, ResponsesTurnStateFromContext(ctx))
		}
		if ot.ServiceTier != "" {
			reqBody.ServiceTier = ot.ServiceTier
		}
		log.Debugf("responses: full model=%v store=%v input_len=%v", model, reqBody.Store, len(fullInput))

		if maxTokens > 0 {
			if compatBool(sendMaxOutputTokens, false) {
				reqBody.MaxOutputTokens = maxTokens
			} else {
				log.Debugf("omitting max_output_tokens for Responses request requested=%v", maxTokens)
			}
		}

		// Responses reasoning is emitted whenever effort or summary is configured. Codex's
		// request builder emits the block for any reasoning-capable model even when effort
		// is empty (effort omitted, summary carried), so gating on effort alone dropped it.
		// Summaries default to "auto" when reasoning is active: the encrypted reasoning
		// payload is bound to the producing platform, so the summary is the only reasoning
		// text that survives a later switch to another provider or wire family. "none"
		// opts out explicitly.
		if effectiveReasoningEffort != "" || effectiveReasoningSummary != "" {
			reqBody.Reasoning = &reasoningConfig{Effort: effectiveReasoningEffort, Summary: effectiveReasoningSummary}
		}
		if ot.TextVerbosity != "" {
			reqBody.Text = &textConfig{Verbosity: ot.TextVerbosity}
		}
		if !reqBody.omitInclude {
			reqBody.Include = responsesReasoningIncludes()
		}
		if wsEligible {
			return nil, reqBody, nil
		}
		bodyBytes, err := jsonx.Marshal(reqBody)
		if err != nil {
			return nil, nil, fmt.Errorf("marshal request body: %w", err)
		}
		bodyBytes, err = applyRequestBodyOverridesWithStreamMode(bodyBytes, overrides, streaming, true, true)
		if err != nil {
			return nil, nil, err
		}

		log.Debugf("responses request model=%v max_output_tokens=%v messages=%v tools=%v reasoning_effort=%v reasoning_summary=%v request_bytes=%v", model, reqBody.MaxOutputTokens, len(messages), len(tools), effectiveReasoningEffort, ot.ReasoningSummary, len(bodyBytes))
		bodyBytes, err = addNativeToolDeclaration(bodyBytes, tuning.nativeTool)
		if err != nil {
			return nil, nil, err
		}
		return bodyBytes, responsesRequest{ClientMetadata: reqBody.ClientMetadata}, nil
	}

	steerSession := tuning.ResponsesSteer
	sendSteerContinuation := tuning.ResponsesSteerContinuation
	if steerSession != nil && tuning.ResponsesSteerContinuation {
		parentID := steerSession.ContinuationParentID()
		if parentID == "" {
			return nil, fmt.Errorf("responses steer continuation has no completed parent response")
		}
		// The finalized parent and its durable local inputs determine whether a
		// continuation is needed. A provider pending event may arrive late or
		// be omitted when the response itself already exposes all required calls.
		if steerSession.HasSuccessorFor(parentID) {
			sendSteerContinuation = false
		} else {
			sendSteerContinuation = true
		}
	}

	var bodyBytes []byte
	var builtAny any
	var err error
	bodyIdentity := requestBodyIdentityFor(systemPrompt, messages, tools, maxTokens, wire.cacheKey())
	bodyIdentity.model = model
	bodyIdentity.serviceTier = ot.ServiceTier
	bodyCached := !wsEligible && tuning.HostedTool == nil && tuning.nativeTool == nil && tuning.ResponsesSteer == nil
	if wsEligible || tuning.HostedTool != nil || tuning.nativeTool != nil || tuning.ResponsesSteer != nil {
		// Hosted sub-requests bypass the body-reuse cache: the cache identity
		// deliberately ignores request tuning, and a hosted body differs from a
		// plain body built from the same (system, messages, tools, maxTokens).
		bodyBytes, builtAny, err = buildResponsesRequest()
	} else {
		bodyBytes, builtAny, err = r.bodyReuse.bodyWithExtra(bodyIdentity, buildResponsesRequest)
	}
	if err != nil {
		return nil, markNonRetriable(err)
	}
	reqBody := builtAny.(responsesRequest)
	if tuning.ResponsesSteer != nil {
		reqBody.PreviousResponseID = ""
	}

	turnState := ResponsesTurnStateFromContext(ctx)
	turnStateIdentity := responsesTurnStateIdentity(r.provider, apiKey)
	start := time.Now()
	if steerSession != nil {
		if !streaming || useOpenAIOAuth || apiKey == "" || tuning.SubAgentSession || tuning.HostedTool != nil || tuning.nativeTool != nil || !requestOverridesEmpty(overrides) {
			return nil, fmt.Errorf("responses steer requires a local streaming API-key Responses request without hosted or native tools or request overrides")
		}
		credentialID := responsesSteerCredentialID(apiKey)
		if !r.provider.steerAllowed(url, reqBody.Model, credentialID) {
			return nil, fmt.Errorf("responses steering is not verified for this target")
		}
		if bindErr := steerSession.bindTarget(url, model, credentialID); bindErr != nil {
			return nil, bindErr
		}
		if !steerSession.hasConnection() {
			connectErr := r.connectResponsesSteer(ctx, url, apiKey, model, steerSession)
			if connectErr != nil {
				return nil, connectErr
			}
		}
	}
	if steerSession != nil {
		if tuning.ResponsesSteerContinuation {
			if sendSteerContinuation {
				parentID := steerSession.ContinuationParentID()
				if parentID == "" {
					return nil, fmt.Errorf("responses steer continuation has no completed parent response")
				}
				reqBody.PreviousResponseID = parentID
				if !steerSession.HasSuccessorFor(parentID) {
					createPayload, marshalErr := marshalResponsesSteerCreate(&reqBody)
					if marshalErr != nil {
						return nil, marshalErr
					}
					if sendErr := steerSession.sendContinuation(parentID, createPayload); sendErr != nil {
						return nil, sendErr
					}
				}
			}
		} else if !steerSession.createStartedAlready() {
			createPayload, marshalErr := marshalResponsesSteerCreate(&reqBody)
			if marshalErr != nil {
				return nil, marshalErr
			}
			if sendErr := steerSession.sendCreate(createPayload); sendErr != nil {
				return nil, sendErr
			}
		}
		r.lastTransportUsed.Store("websocket")
		resp, _, parseErr := parseResponsesSSEWithOutputItemsAndTurnState(
			steerSession.streamReader(ctx),
			traceCB,
			nil,
			turnState,
			turnStateIdentity,
			freeform,
			false,
			responsesVisibleReasoningText(r.provider, model),
		)
		if parseErr != nil && steerSession.WriteAttempted() {
			parseErr = &ResponsesSteerOutcomeUnknownError{Cause: parseErr}
		}
		if parseErr == nil && resp != nil {
			steerSession.responseDelivered(resp.ProviderResponseID)
		}
		persistLLMTrace(traceWriter, traceCollector, 0, "websocket", start, resp, parseErr)
		return resp, parseErr
	}
	var wsSizeErr error
	if wsEligible {
		wsComplete := r.codexWSCompleteFn
		if wsComplete == nil {
			wsComplete = r.completeStreamCodexWebSocket
		}
		incremental := useOpenAIOAuth || isOfficialOpenAIResponsesURL(url)
		prewarm := useOpenAIOAuth
		if rc != nil {
			incremental = compatBool(rc.WebsocketIncremental, incremental)
			prewarm = compatBool(rc.WebsocketPrewarm, prewarm)
		}
		wsOpts := codexWSCompleteOptions{FullInput: !incremental, SkipPrewarm: !prewarm, SessionKey: sessionKey, TurnState: turnState, TurnStateIdentity: turnStateIdentity}
		wsResp, _, wsErr := wsComplete(ctx, url, apiKey, model, &reqBody, reqBody.Input, traceCB, start, wsOpts)
		if wsErr == nil {
			r.lastTransportUsed.Store("websocket")
			persistLLMTrace(traceWriter, traceCollector, 0, "websocket", start, wsResp, nil)
			return wsResp, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			callErr := fmt.Errorf("responses websocket aborted: %w", ctxErr)
			persistLLMTrace(traceWriter, traceCollector, 0, "websocket", start, nil, callErr)
			return nil, callErr
		}
		if executiongate.IsPaused(wsErr) {
			return nil, wsErr
		}
		// Do not use HTTP to repeat a submitted request or mask an in-band
		// refusal from a WebSocket-only endpoint.
		if isCodexWSSessionError(wsErr) || shouldStopCodexWSHTTPFallback(wsErr) {
			persistLLMTrace(traceWriter, traceCollector, apiErrorStatusCode(wsErr), "websocket", start, nil, wsErr)
			return nil, wsErr
		}
		log.Warnf("responses WebSocket unavailable for this request, falling back to HTTP error=%v", wsErr)
		if errors.Is(wsErr, errCodexWSMessageTooLarge) {
			wsSizeErr = wsErr
		}
		restartResponseTiming(ctx)
		bodyBytes, err = jsonx.Marshal(reqBody)
		if err != nil {
			return nil, markNonRetriable(fmt.Errorf("marshal request body: %w", err))
		}
	}

	var dumpRequestBody []byte
	if dumpWriter != nil {
		dumpRequestBody = append([]byte(nil), bodyBytes...)
	}
	r.lastTransportUsed.Store("http")
	resp, httpStatus, parseErr := r.sendAndParse(ctx, url, bodyBytes, bodyIdentity, bodyCached, dumpRequestBody, dumpWriter, model, apiKey, useOpenAIOAuth, sessionKey, reqBody.ClientMetadata, overrides, tuning.HostedTool, tuning.nativeTool != nil, streaming, traceCB)
	if wsSizeErr != nil && parseErr != nil {
		parseErr = fmt.Errorf("%w; HTTP fallback: %w", wsSizeErr, parseErr)
	}

	persistLLMTrace(traceWriter, traceCollector, httpStatus, "http", start, resp, parseErr)
	return resp, parseErr
}

func parseResponsesJSONCompletionPayload(payload responsesCompletedPayload, visibleReasoningText bool) (*message.Response, error) {
	resp := &message.Response{}
	var truncated bool
	applyResponsesCompletionPayload(resp, payload, &truncated)
	if text, ok := responsesTerminalOutputText(payload.Output); ok {
		resp.Content = text
	}

	state := responsesEventState{
		resp:              resp,
		toolCalls:         make(map[int]*responsesToolAccumulator),
		customItemToIndex: make(map[string]int),
		finalizedCalls:    make(map[string]bool),
		incompleteCalls:   make(map[string]bool),
	}
	if truncated || payload.Status == "incomplete" {
		resp.StopReason = "length"
		completedOutput := make([]responsesOutputEntry, 0, len(payload.Output))
		for _, out := range payload.Output {
			if (out.Type == "function_call" || out.Type == "custom_tool_call") && out.Status == responsesToolStatusCompleted {
				completedOutput = append(completedOutput, out)
			}
		}
		if err := completeResponsesToolCallsFromOutput(state, completedOutput); err != nil {
			return nil, err
		}
		collectTruncatedResponsesOutput(resp, payload.Output)
	} else if err := completeResponsesToolCallsFromOutput(state, payload.Output); err != nil {
		return nil, err
	}

	for _, out := range payload.Output {
		if out.Type != "reasoning" {
			continue
		}
		for _, summary := range out.Summary {
			if summary.Text != "" {
				resp.ThinkingBlocks = append(resp.ThinkingBlocks, message.ThinkingBlock{
					Thinking: reasoningtext.NormalizeHeadings(summary.Text),
				})
			}
		}
		var reasoning strings.Builder
		for _, content := range out.Content {
			if content.Type == "reasoning_text" {
				reasoning.WriteString(content.Text)
			}
		}
		if text := reasoning.String(); text != "" {
			resp.ReasoningContent += text
			if visibleReasoningText {
				projectVisibleReasoningText(resp, &reasoning, text)
			}
		}
	}
	return resp, nil
}

func apiErrorStatusCode(err error) int {
	if apiErr, ok := errors.AsType[*APIError](err); ok && apiErr != nil {
		return apiErr.StatusCode
	}
	return 0
}

func shouldStopCodexWSHTTPFallback(err error) bool {
	if executiongate.IsPaused(err) {
		return true
	}
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr == nil {
		return false
	}
	if isRequestOrParamError(apiErr) {
		return true
	}

	code := strings.ToLower(strings.TrimSpace(apiErr.Code))
	typ := strings.ToLower(strings.TrimSpace(apiErr.Type))
	if apiErrorSignalEquals(apiErr, codexWSConnectionLimitCode) {
		return false
	}
	if code == "rate_limit_exceeded" || typ == "rate_limit_exceeded" {
		return false
	}

	switch apiErr.StatusCode {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
		return true
	}

	if code == "account_invalidated" || typ == "account_invalidated" ||
		code == "account_deactivated" || typ == "account_deactivated" || confirmedCodexUsageLimitError(apiErr) {
		return true
	}
	return false
}

// isCodexWSChainStateMismatch identifies a missing previous response or a
// tool output the server cannot match against the referenced history.
func isCodexWSChainStateMismatch(err error) bool {
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr == nil {
		return false
	}
	return apiErrorSignalEquals(apiErr, codexWSMissingResponseCode) ||
		(apiErr.StatusCode == http.StatusBadRequest &&
			apiErrMessageContainsAny(apiErr, "no tool call found for function call output", "no tool call found for custom tool call output"))
}

// isCodexWSSessionError reports whether the WebSocket error comes from a session
// the endpoint had already accepted, as opposed to a handshake that never
// completed.
func isCodexWSSessionError(err error) bool {
	_, ok := errors.AsType[*codexWSSessionError](err)
	return ok
}

// sendAndParse sends a Responses API request and parses the SSE stream.
func (r *ResponsesProvider) sendAndParse(
	ctx context.Context,
	url string,
	bodyBytes []byte,
	bodyIdentity requestBodyIdentity,
	bodyCached bool,
	dumpRequestBody []byte,
	dumpWriter *DumpWriter,
	model string,
	apiKey string,
	useOpenAIOAuth bool,
	sessionKey string,
	clientMetadata map[string]string,
	overrides config.RequestOverridesConfig,
	hosted *HostedToolRequest,
	captureNative bool,
	streaming bool,
	cb StreamCallback,
) (*message.Response, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, fmt.Errorf("responses request aborted: %w", err)
	}
	// Match the freeform replay shape used to build the request body so the
	// incremental output items parsed from the stream agree with history.
	freeform := shouldEmitFreeformApplyPatch(r.provider, model)
	var requestCtx context.Context
	var requestCancel context.CancelFunc
	var stopTimeoutObserver func()
	if streaming {
		requestCtx, requestCancel = context.WithCancel(ctx)
		stopTimeoutObserver = func() {}
	} else {
		requestCtx, requestCancel, stopTimeoutObserver = nonStreamRequestContext(ctx, r.provider, model)
	}
	defer requestCancel()
	defer stopTimeoutObserver()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, url, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, 0, markNonRetriable(fmt.Errorf("create request: %w", err))
	}

	req.Header.Set(headerContentType, headerValueApplicationJSON)
	if useOpenAIOAuth {
		applyOpenAIOAuthHeaders(req, r.provider, model, apiKey, sessionKey)
	} else {
		var scheme string
		if r.provider != nil {
			scheme = r.provider.AuthScheme()
		} else {
			scheme = config.EffectiveAuthScheme("", config.ProviderTypeResponses, url, "")
		}
		applyProviderAuthHeader(req.Header, scheme, apiKey)
		applyResponsesStreamingHeaders(req.Header, r.provider, model)
	}
	applySessionIDHeaders(req.Header, sessionKey)
	applyResponsesMetadataHeaders(req.Header, clientMetadata)
	turnState := ResponsesTurnStateFromContext(ctx)
	turnStateIdentity := responsesTurnStateIdentity(r.provider, apiKey)
	applyResponsesTurnStateHeader(req.Header, turnState, turnStateIdentity)

	// Apply request body compression if configured. The ordinary HTTP body is
	// cached across key attempts, so reuse its deterministic compressed form as
	// well; request shapes that bypass bodyReuse must not consult that cache.
	if bodyCached {
		req, _ = r.bodyReuse.compressBody(bodyIdentity, req, bodyBytes, r.provider.RequestCompression())
	} else {
		req, _ = compressRequestBody(req, bodyBytes, r.provider.RequestCompression())
	}
	applyRequestHeaderOverrides(req.Header, overrides)
	if !streaming {
		req.Header.Set(headerAccept, headerValueApplicationJSON)
	}
	if hostedHeaderErr := applyHostedToolHeaders(req.Header, hosted); hostedHeaderErr != nil {
		return nil, 0, hostedHeaderErr
	}

	var requestHeaders http.Header
	if dumpWriter != nil {
		requestHeaders = dumpRequestHeaders(req.Header)
	}

	// Send request.
	start := time.Now()
	if r.proxyScheme != "" {
		log.Debugf("LLM request via proxy provider=%v scheme=%v", "responses", r.proxyScheme)
	}
	if cb != nil {
		cb(message.StreamDelta{Type: message.StreamDeltaStatus, Status: &message.StatusDelta{Type: message.StatusDeltaConnecting}})
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, 0, fmt.Errorf("responses request aborted: %w", ctxErr)
	}
	headerTimeout := providerResponseHeaderTimeout(r.provider)
	if !streaming {
		headerTimeout = nonStreamHeaderTimeout(r.provider)
	}
	httpResp, err := doRequestUntilHeaders(nativeToolHTTPClient(r.client, captureNative), req, headerTimeout)
	if err != nil {
		return nil, 0, fmt.Errorf("send request: %w", err)
	}
	defer httpResp.Body.Close()

	if cb != nil {
		cb(message.StreamDelta{Type: message.StreamDeltaStatus, Status: &message.StatusDelta{Type: message.StatusDeltaWaitingHeaders}, Progress: &message.StreamProgressDelta{Bytes: responseHeaderBytes(httpResp)}})
	}

	// Handle non-2xx responses.
	if httpResp.StatusCode != http.StatusOK {
		// For preset: codex OAuth 429: parse x-codex-* headers on the error response so
		// markKeyCooldown can use the window reset time when Retry-After is absent.
		if useOpenAIOAuth && httpResp.StatusCode == http.StatusTooManyRequests {
			if snap := ratelimit.ParseCodexHeaders(httpResp.Header); snap != nil {
				snap.Provider = r.provider.Name()
				r.provider.UpdateKeySnapshot(apiKey, snap)
				if cb != nil {
					cb(message.StreamDelta{Type: message.StreamDeltaRateLimits, RateLimit: snap})
				}
			}
		}
		errBody, readErr := readHTTPErrorResponseBody(httpResp)
		apiErr := parseOpenAIHTTPErrorFromBytes(httpResp.StatusCode, httpResp.Header, errBody)
		var callErr error = apiErr
		if readErr != nil {
			callErr = httpErrorResponseReadFailure("Responses", httpResp.StatusCode, apiErr, readErr)
		}
		log.Debugf("responses error response status=%v body_len=%v", httpResp.StatusCode, len(errBody))
		if dumpWriter != nil {
			statusCode, headers := dumpHTTPResponseMetadata(httpResp)
			bodyCopy := string(append([]byte(nil), errBody...))
			go func() {
				dump := &LLMDump{
					Timestamp:      start.Format(time.RFC3339Nano),
					Provider:       "responses",
					Model:          model,
					RequestBody:    dumpRequestBody,
					RequestHeaders: requestHeaders,
					HTTPStatus:     statusCode,
					HTTPHeaders:    headers,
					HTTPBody:       bodyCopy,
					Error:          callErr.Error(),
					DurationMS:     time.Since(start).Milliseconds(),
				}
				if IsContextLengthExceeded(callErr) {
					dump.Recovery = &DumpRecovery{
						Reason: "context_length_exceeded",
						Stage:  "http_error",
						Action: "return_error",
						Code:   strings.TrimSpace(apiErr.Code),
					}
				}
				if wErr := dumpWriter.Write(dump); wErr != nil {
					log.Warnf("failed to write LLM dump error=%v", wErr)
				}
			}()
		}
		return nil, httpResp.StatusCode, callErr
	}

	responseBody := io.Reader(httpResp.Body)
	if httpResp.Header.Get(headerContentEncoding) == headerValueGzip {
		gr, err := gzip.NewReader(httpResp.Body)
		if err != nil {
			return nil, 0, fmt.Errorf("create gzip reader: %w", err)
		}
		defer gr.Close()
		responseBody = gr
	}

	// Parse OpenAI Codex OAuth rate-limit headers from the 200 response and notify via callback.
	if useOpenAIOAuth {
		if snap := ratelimit.ParseCodexHeaders(httpResp.Header); snap != nil {
			snap.Provider = r.provider.Name()
			r.provider.UpdateKeySnapshot(apiKey, snap)
			if cb != nil {
				cb(message.StreamDelta{Type: message.StreamDeltaRateLimits, RateLimit: snap})
			}
		}
	}
	captureResponsesTurnState(turnState, httpResp.Header, turnStateIdentity)

	if !streaming {
		var payload struct {
			responsesCompletedPayload
			Error *responsesProviderError `json:"error"`
		}
		rawBody, parseErr := readNonStreamJSONResponse(responseBody, &payload)
		var resp *message.Response
		if parseErr == nil {
			switch {
			case payload.Error != nil:
				parseErr = &APIError{Origin: APIErrorOriginHTTPResponse, Code: payload.Error.Code, Type: payload.Error.Type, Message: payload.Error.Message, Param: payload.Error.Param}
			case payload.Status != "completed" && payload.Status != "incomplete":
				parseErr = markNonRetriable(fmt.Errorf("expected a terminal Responses object, got status %q", payload.Status))
			default:
				resp, parseErr = parseResponsesJSONCompletionPayload(payload.responsesCompletedPayload, responsesVisibleReasoningText(r.provider, model))
				parseErr = markNonRetriable(parseErr)
			}
		}
		if dumpWriter != nil {
			statusCode, headers := dumpHTTPResponseMetadata(httpResp)
			bodyCopy := string(rawBody)
			dumpResponse := DumpResponseFromResponse(resp)
			var parseError string
			if parseErr != nil {
				parseError = parseErr.Error()
			}
			go func() {
				dump := &LLMDump{
					Timestamp:      start.Format(time.RFC3339Nano),
					Provider:       "responses",
					Model:          model,
					RequestBody:    dumpRequestBody,
					RequestHeaders: requestHeaders,
					HTTPStatus:     statusCode,
					HTTPHeaders:    headers,
					HTTPBody:       bodyCopy,
					Response:       dumpResponse,
					Error:          parseError,
					DurationMS:     time.Since(start).Milliseconds(),
				}
				if wErr := dumpWriter.Write(dump); wErr != nil {
					log.Warnf("failed to write LLM dump error=%v", wErr)
				}
			}()
		}
		return resp, httpResp.StatusCode, parseErr
	}

	// Parse SSE stream.
	var collector *SSECollector
	if dumpWriter != nil {
		collector = NewSSECollector()
	}
	cr := NewProviderChunkTimeoutReader(responseBody, r.provider, DefaultChunkTimeout, requestCancel, func() { NotifyRequestTimedOut(ctx) })
	defer cr.Stop()
	visibleReasoningText := responsesVisibleReasoningText(r.provider, model)
	resp, _, parseErr := parseResponsesSSEWithOutputItemsAndTurnState(cr, cb, collector, turnState, turnStateIdentity, freeform, hosted != nil || captureNative, visibleReasoningText)
	if parseErr != nil {
		if _, ok := errors.AsType[*ChunkTimeoutError](parseErr); ok {
			snap := cr.chunkTimeoutSnapshot()
			attrs := []any{
				"model", model,
				"error", parseErr,
				"chunk_timeout", snap.Timeout,
				"timed_out", snap.TimedOut,
				"timeout_read_returned", snap.TimeoutReadReturned,
				"timeout_read_bytes", snap.TimeoutReadBytes,
				"last_read_bytes", snap.LastReadBytes,
				"last_read_err", snap.LastReadErr,
				"total_bytes", snap.TotalBytes,
			}
			if !snap.LastByteAt.IsZero() {
				attrs = append(attrs, "since_last_byte_ms", time.Since(snap.LastByteAt).Milliseconds())
			}
			if !snap.TimeoutFiredAt.IsZero() {
				attrs = append(attrs, "since_timeout_ms", time.Since(snap.TimeoutFiredAt).Milliseconds())
			}
			log.Warnf("responses: SSE stream timed out %v", attrs)
		}
	}

	// Write dump asynchronously.
	if dumpWriter != nil {
		statusCode, headers := dumpHTTPResponseMetadata(httpResp)
		go func() {
			dump := &LLMDump{
				Timestamp:      start.Format(time.RFC3339Nano),
				Provider:       "responses",
				Model:          model,
				RequestBody:    dumpRequestBody,
				RequestHeaders: requestHeaders,
				HTTPStatus:     statusCode,
				HTTPHeaders:    headers,
				SSEChunks:      collector.Chunks(),
				Response:       DumpResponseFromResponse(resp),
				DurationMS:     time.Since(start).Milliseconds(),
			}
			if parseErr != nil {
				dump.Error = parseErr.Error()
				if apiErr, ok := errors.AsType[*APIError](parseErr); ok && IsContextLengthExceeded(apiErr) {
					dump.Recovery = &DumpRecovery{
						Reason: "context_length_exceeded",
						Stage:  "sse_parse",
						Action: "return_error",
						Code:   strings.TrimSpace(apiErr.Code),
					}
				}
			}
			if wErr := dumpWriter.Write(dump); wErr != nil {
				log.Warnf("failed to write LLM dump error=%v", wErr)
			}
		}()
	}

	return resp, httpResp.StatusCode, parseErr
}
