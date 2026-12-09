package llm

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/texttruncate"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/httpheader"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/modelcompat"
	"github.com/keakon/chord/internal/sse"
)

// OpenAIProvider implements streaming completion against the OpenAI Chat Completions API.
type OpenAIProvider struct {
	provider          *ProviderConfig
	client            *http.Client
	dumpWriter        atomic.Pointer[DumpWriter] // optional: when non-nil, each request/response is dumped to disk
	traceWriter       atomic.Pointer[TraceWriter]
	proxyScheme       string // "http"/"https"/"socks5" when using proxy, "" otherwise (for request logging)
	responsesProvider *ResponsesProvider

	// bodyReuse caches the marshaled request body across a target's key
	// attempts; see requestBodyReuse.
	bodyReuse requestBodyReuse
}

// NewOpenAIProviderWithClient creates an OpenAI provider using a caller-supplied HTTP client.
func NewOpenAIProviderWithClient(provider *ProviderConfig, client *http.Client, proxyURL string) (*OpenAIProvider, error) {
	rp, err := NewResponsesProviderWithClient(provider, client, proxyURL)
	if err != nil {
		return nil, err
	}
	return &OpenAIProvider{
		provider:          provider,
		client:            client,
		proxyScheme:       ProxyScheme(proxyURL),
		responsesProvider: rp,
	}, nil
}

// NewOpenAIProvider creates a new OpenAIProvider wrapping the given ProviderConfig.
// proxyURL configures an HTTP/HTTPS/SOCKS5 proxy; empty string means no proxy (direct connect).
func NewOpenAIProvider(provider *ProviderConfig, proxyURL string) (*OpenAIProvider, error) {
	client, err := newModelHTTPClientWithProxy(proxyURL)
	if err != nil {
		return nil, fmt.Errorf("create HTTP client for openai provider: %w", err)
	}
	rp := &ResponsesProvider{
		provider:    provider,
		client:      client,
		proxyScheme: ProxyScheme(proxyURL),
	}
	return &OpenAIProvider{
		provider:          provider,
		client:            client,
		proxyScheme:       ProxyScheme(proxyURL),
		responsesProvider: rp,
	}, nil
}

// ReleaseBodyCache drops the cached request body built from this messages
// slice. A Responses-shaped request is forwarded to the embedded
// ResponsesProvider, which caches the body in its own entry, so both entries
// must be released — the forwarded one is the large one.
func (o *OpenAIProvider) ReleaseBodyCache(msgs *message.Message, msgsLen int) {
	o.bodyReuse.release(msgs, msgsLen)
	if o.responsesProvider != nil {
		o.responsesProvider.bodyReuse.release(msgs, msgsLen)
	}
}

// SetDumpWriter enables LLM request/response dumping for debugging.
func (o *OpenAIProvider) SetDumpWriter(w *DumpWriter) {
	o.dumpWriter.Store(w)
	if o.responsesProvider != nil {
		o.responsesProvider.SetDumpWriter(w)
	}
}

func (o *OpenAIProvider) SetTraceWriter(w *TraceWriter) {
	o.traceWriter.Store(w)
	if o.responsesProvider != nil {
		o.responsesProvider.SetTraceWriter(w)
	}
}

// InvalidateRouting drops any provider-side incremental routing state.
func (o *OpenAIProvider) InvalidateRouting(reason string) {
	if o.responsesProvider != nil {
		o.responsesProvider.InvalidateRouting(reason)
	}
}

// openAIStreamOptions controls extra streaming behaviour.
type openAIStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// openAIRequest is the request body for the Chat Completions API.
type openAIRequest struct {
	Model               string               `json:"model"`
	Messages            []openAIMessage      `json:"messages"`
	Tools               []openAITool         `json:"tools,omitempty"`
	ToolChoice          string               `json:"tool_choice,omitempty"`
	ParallelToolCalls   *bool                `json:"parallel_tool_calls,omitzero"`
	MaxTokens           int                  `json:"max_tokens,omitzero"`
	MaxCompletionTokens int                  `json:"max_completion_tokens,omitzero"`
	Stream              bool                 `json:"stream"`
	StreamOptions       *openAIStreamOptions `json:"stream_options,omitzero"`
	Temperature         float64              `json:"temperature,omitzero"`
	ReasoningEffort     string               `json:"reasoning_effort,omitempty"`
	Verbosity           string               `json:"verbosity,omitempty"`
	ServiceTier         string               `json:"service_tier,omitempty"`
	// ExtraBody, Thinking, and EnableThinking are the dialect-specific carriers
	// for a model served by a gateway that translates chat/completions into the
	// model's native API; at most one is set (see openai_native_thinking.go).
	ExtraBody      *openAIExtraBody   `json:"extra_body,omitzero"`
	Thinking       *anthropicThinking `json:"thinking,omitzero"`
	EnableThinking *bool              `json:"enable_thinking,omitzero"`
}

// openAIMessage is a single message in the OpenAI API format.
type openAIMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content,omitzero"`
	// Transient marks a request-scoped overlay (KindTurnOverlay source) that is
	// not a real user turn. It is omitted from the wire; fillMissingReasoning
	// skips it when computing the current-turn boundary so an overlay at the tail
	// cannot move the reasoning-presence window past the current tool chain.
	Transient bool `json:"-"`
	// ReasoningContent is a pointer so an empty-but-present field can be
	// serialized: thinking-mode backends (DeepSeek family) require every
	// current-turn assistant tool-call message to carry reasoning_content,
	// including turns whose upstream produced no reasoning at all.
	ReasoningContent *string          `json:"reasoning_content,omitzero"`
	Name             string           `json:"name,omitempty"`
	ToolCalls        []openAIToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string           `json:"tool_call_id,omitempty"`
	Tools            []openAITool     `json:"tools,omitempty"`
	// ThinkingBlocks carries Anthropic-shaped thinking blocks for gateways
	// that front a Claude model (see openai_thinking_state.go).
	ThinkingBlocks []anthropicContent `json:"thinking_blocks,omitempty"`
}

// openAIContentBlock is a content block (text, image_url, or tool result).
type openAIContentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ImageURL  *openAIImageURL `json:"image_url,omitzero"`
	File      *openAIFile     `json:"file,omitzero"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
}

// openAIImageURL holds the image URL for an image_url content block.
type openAIImageURL struct {
	URL string `json:"url"`
}

// openAIFile holds the payload for a "file" content block (e.g. PDF input).
// Chat Completions PDF support is relatively recent; providers that do not
// support it will reject the block, so it is only emitted for "pdf" parts when
// the model declares pdf input support upstream.
type openAIFile struct {
	Filename string `json:"filename,omitempty"`
	FileData string `json:"file_data,omitempty"` // data URL: data:application/pdf;base64,...
}

// openAIToolCall is a tool call in assistant message.
type openAIToolCall struct {
	// Index is only present in streaming response deltas (identifies which
	// tool call a chunk belongs to). It must be omitted from request bodies
	// where it is always zero and confuses strict OpenAI-compatible APIs.
	Index    int            `json:"index,omitzero"`
	ID       string         `json:"id"`
	Type     string         `json:"type"`
	Function openAIFunction `json:"function"`
	// ExtraContent is the documented carrier for the Gemini thought signature
	// (extra_content.google.thought_signature). The top-level
	// thought_signature and provider_specific_fields mirrors are read-only;
	// they are never populated on a request.
	ExtraContent           *openAIToolCallExtraContent   `json:"extra_content,omitzero"`
	ThoughtSignature       string                        `json:"thought_signature,omitempty"`
	ProviderSpecificFields *openAIProviderSpecificFields `json:"provider_specific_fields,omitzero"`
}

// openAIFunction is the function definition in a tool call.
type openAIFunction struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// openAITool is a tool definition in the OpenAI API format.
type openAITool struct {
	Type     string            `json:"type"`
	Function openAIFunctionDef `json:"function"`
}

// openAIFunctionDef is the function definition.
type openAIFunctionDef struct {
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Parameters  toolSchema `json:"parameters"`
	// Strict explicitly opts the function out of server-side strict schema
	// normalization: some Chat Completions hosts rewrite a function whose
	// schema omits strict into strict mode (every property required), which
	// silently makes schemas that rely on omitted optional fields
	// inexpressible. Function conversion entry points set strict:false.
	Strict *bool `json:"strict,omitzero"`
}

type openAIStreamChoice struct {
	Index        int               `json:"index"`
	Delta        openAIStreamDelta `json:"delta"`
	FinishReason *string           `json:"finish_reason"`
}

type openAIStreamDelta struct {
	Role             string           `json:"role,omitempty"`
	Content          *string          `json:"content,omitzero"`
	ReasoningContent *string          `json:"reasoning_content,omitzero"`
	Reasoning        reasoningAlias   `json:"reasoning,omitempty"`
	ReasoningText    reasoningAlias   `json:"reasoning_text,omitempty"`
	ToolCalls        []openAIToolCall `json:"tool_calls,omitempty"`
	// ThinkingBlocks is the message-level Claude replay carrier; gateways that
	// return it send the whole block array in one chunk.
	ThinkingBlocks         []anthropicContent            `json:"thinking_blocks,omitempty"`
	ProviderSpecificFields *openAIProviderSpecificFields `json:"provider_specific_fields,omitzero"`
}

type reasoningAlias string

func (a *reasoningAlias) UnmarshalJSON(data []byte) error {
	*a = ""
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '"' {
		return nil
	}
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*a = reasoningAlias(value)
	return nil
}

func openAIReasoningDelta(delta openAIStreamDelta) string {
	if delta.ReasoningContent != nil && *delta.ReasoningContent != "" {
		return *delta.ReasoningContent
	}
	for _, alias := range []reasoningAlias{delta.Reasoning, delta.ReasoningText} {
		if alias != "" {
			return string(alias)
		}
	}
	return ""
}

// openAIStreamChunk is a single SSE chunk in streaming mode.
type openAIStreamChunk struct {
	ID      string               `json:"id"`
	Model   string               `json:"model"`
	Choices []openAIStreamChoice `json:"choices"`
	Error   *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code"`
		Param   string `json:"param"`
	} `json:"error,omitempty"`
	Usage *openAIResponseUsage `json:"usage,omitempty"`
}

type openAIResponseUsage struct {
	PromptTokens          int `json:"prompt_tokens"`
	CompletionTokens      int `json:"completion_tokens"`
	TotalTokens           int `json:"total_tokens"`
	PromptCacheHitTokens  int `json:"prompt_cache_hit_tokens"`
	PromptCacheMissTokens int `json:"prompt_cache_miss_tokens"`
	CacheReadTokens       int `json:"cache_read_tokens"`
	PromptTokensDetails   *struct {
		CachedTokens     int `json:"cached_tokens"`
		CacheWriteTokens int `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details,omitempty"`
	CompletionTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details,omitempty"`
}

type openAICompletionResponse struct {
	ID      string                   `json:"id"`
	Model   string                   `json:"model"`
	Choices []openAICompletionChoice `json:"choices"`
	Usage   *openAIResponseUsage     `json:"usage,omitempty"`
	Error   *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code"`
		Param   string `json:"param"`
	} `json:"error,omitempty"`
}

type openAICompletionChoice struct {
	Message      *openAICompletionMessage `json:"message"`
	FinishReason *string                  `json:"finish_reason"`
}

type openAICompletionMessage struct {
	Content                *string                       `json:"content"`
	Refusal                string                        `json:"refusal,omitempty"`
	ReasoningContent       *string                       `json:"reasoning_content,omitzero"`
	Reasoning              reasoningAlias                `json:"reasoning,omitempty"`
	ReasoningText          reasoningAlias                `json:"reasoning_text,omitempty"`
	ToolCalls              []openAIToolCall              `json:"tool_calls,omitempty"`
	ThinkingBlocks         []anthropicContent            `json:"thinking_blocks,omitempty"`
	ProviderSpecificFields *openAIProviderSpecificFields `json:"provider_specific_fields,omitzero"`
}

// openAIErrorResponse is returned for non-2xx responses.
type openAIErrorResponse struct {
	Error struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code"`
		Param   string `json:"param"`
	} `json:"error"`
}

func parseOpenAICompletionJSON(reader io.Reader, inferFinishReason bool) (*message.Response, error) {
	var payload openAICompletionResponse
	if _, err := readNonStreamJSONResponse(reader, &payload); err != nil {
		return nil, err
	}
	if payload.Error != nil {
		return nil, &APIError{
			Origin:  APIErrorOriginHTTPResponse,
			Code:    payload.Error.Code,
			Type:    payload.Error.Type,
			Param:   payload.Error.Param,
			Message: payload.Error.Message,
		}
	}

	if len(payload.Choices) == 0 || payload.Choices[0].Message == nil {
		return nil, markNonRetriable(fmt.Errorf("chat completion response missing choices[0].message"))
	}
	resp := &message.Response{ReportedModel: payload.Model, ProviderResponseID: payload.ID}
	applyOpenAIUsage(resp, payload.Usage)

	choice := payload.Choices[0]
	if choice.Message.Content != nil {
		resp.Content = *choice.Message.Content
	}
	if strings.TrimSpace(resp.Content) == "" && choice.Message.Refusal != "" {
		resp.Content = choice.Message.Refusal
	}
	resp.ReasoningContent = openAIReasoningDelta(openAIStreamDelta{
		ReasoningContent: choice.Message.ReasoningContent,
		Reasoning:        choice.Message.Reasoning,
		ReasoningText:    choice.Message.ReasoningText,
	})
	resp.ThinkingToolcallMarkerHit = hasThinkingToolcallMarkers(resp.ReasoningContent)
	resp.ThinkingBlocks = thinkingBlocksFromCarrier(openAIThinkingBlocksFromCarriers(
		choice.Message.ThinkingBlocks,
		choice.Message.ProviderSpecificFields,
	))

	toolCalls := make(map[int]*openAIToolAccumulator, len(choice.Message.ToolCalls))
	for index, toolCall := range choice.Message.ToolCalls {
		acc := &openAIToolAccumulator{
			id:               toolCall.ID,
			name:             toolCall.Function.Name,
			thoughtSignature: openAIToolCallThoughtSignature(toolCall),
		}
		if len(toolCall.Function.Arguments) > 0 {
			// Keep Complete's provider bytes before decoding the JSON string layer
			// so a non-streaming rejection snapshot still shows what the provider
			// delivered; execution keeps using the decoded arguments below.
			acc.rawArgs = completeRawArgs(acc.name, string(toolCall.Function.Arguments))
			var arguments string
			if err := json.Unmarshal(toolCall.Function.Arguments, &arguments); err == nil {
				acc.args.WriteString(arguments)
			} else {
				acc.args.Write(toolCall.Function.Arguments)
			}
		}
		toolCalls[index] = acc
	}
	truncated := choice.FinishReason != nil && *choice.FinishReason == "length"
	finalizeToolCalls(toolCalls, resp, nil, truncated)
	if choice.FinishReason != nil {
		resp.StopReason = *choice.FinishReason
	}
	if resp.StopReason == "" && inferFinishReason {
		applyInferredFinishReason(resp, len(resp.ToolCalls) > 0)
	}
	return resp, nil
}

func applyOpenAIUsage(resp *message.Response, usage *openAIResponseUsage) {
	if usage == nil {
		return
	}
	if resp.Usage == nil {
		resp.Usage = &message.TokenUsage{}
	}
	promptTokens := usage.PromptTokens
	if promptTokens <= 0 {
		promptTokens = usage.PromptCacheHitTokens + usage.PromptCacheMissTokens
	}
	cacheReadTokens := usage.PromptCacheHitTokens
	if cacheReadTokens <= 0 {
		cacheReadTokens = usage.CacheReadTokens
	}
	if cacheReadTokens <= 0 && usage.PromptTokensDetails != nil {
		cacheReadTokens = usage.PromptTokensDetails.CachedTokens
	}
	cacheWriteTokens := 0
	if usage.PromptTokensDetails != nil {
		cacheWriteTokens = usage.PromptTokensDetails.CacheWriteTokens
	}
	resp.Usage.InputTokens = promptTokens
	resp.Usage.CacheReadTokens = cacheReadTokens
	resp.Usage.CacheWriteTokens = cacheWriteTokens
	resp.Usage.InputSemanticsKnown = true
	resp.Usage.InputIncludesCacheRead = true
	resp.Usage.InputIncludesCacheWrite = true
	resp.Usage.OutputTokens = usage.CompletionTokens
	if usage.CompletionTokensDetails != nil {
		resp.Usage.ReasoningTokens = usage.CompletionTokensDetails.ReasoningTokens
	}
}

func (o *OpenAIProvider) CompleteStream(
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
	if o.provider != nil && o.provider.isOpenAIOAuthKey(apiKey) {
		return o.responsesProvider.CompleteStream(ctx, apiKey, model, systemPrompt, messages, tools, maxTokens, tuning, cb)
	}
	dumpWriter := o.dumpWriter.Load()
	traceWriter := o.traceWriter.Load()
	// The trace collector only books diagnostics; without a trace writer it
	// would burn per-chunk work (event dedup, tool-input accounting) for a
	// record nobody persists, so the raw callback is wired straight through.
	var traceCollector *llmTraceCollector
	traceCB := cb
	if traceCB == nil {
		traceCB = func(message.StreamDelta) {}
	}
	if traceWriter != nil {
		traceCollector = newLLMTraceCollector("openai", model, cb)
		traceCB = traceCollector.Callback
	}

	// Resolve the DeepSeek contract once for the whole request: it is read
	// inside the cached body build, and the resolver takes the provider lock
	// and re-merges layers on every call. The DeepSeek request tuning itself
	// is applied by the retry layer (replayCompatibleRequestTuning), which
	// also sizes the output budget from it.
	deepseek := deepSeekTarget(o.provider, model)
	ot := tuning.OpenAI
	if tuning.DisableReasoning {
		ot.ReasoningEffort = ""
	}
	// Resolve request overrides up front so the forced tool_choice guard sees
	// the final reasoning fields after compatibility patches.
	overrides := o.provider.RequestOverrides(model)
	if tuning.DisableReasoning {
		overrides = withoutReasoningRequestOverrides(overrides)
	}
	ordinaryRequest := tuning.HostedTool == nil && tuning.nativeTool == nil
	nonStreaming := ordinaryRequest && !o.provider.IsStreaming(model)
	streaming := !nonStreaming

	// Build request body.
	url := o.provider.APIURL()
	// Resolve the chat-completions compat once for the whole request; the
	// resolver takes the provider lock and re-merges layers on every call.
	// It also decides InferFinishReason on the response side, so it stays
	// outside the cached body build.
	chatCompat := o.provider.ChatCompletionsCompat(model)

	// The marshaled body depends only on (system, messages, tools, maxTokens,
	// tuning) plus static provider config — not on the API key. Caching it per
	// target lets key rotation resend the identical bytes instead of
	// re-converting and re-marshaling the full history on every attempt.
	bodyIdentity := requestBodyIdentityFor(systemPrompt, messages, tools, maxTokens, strings.TrimSpace(tuning.SessionKey))
	bodyIdentity.model = model
	bodyIdentity.special = !ordinaryRequest
	// Chat Completions forwards whatever service tier the request tuning
	// resolved, including a value this endpoint does not know. That wire value
	// must participate in the cache identity so a tier change rebuilds the body
	// instead of reusing a body built for the previous tier.
	bodyIdentity.serviceTier = ot.ServiceTier
	bodyBytes, err := o.bodyReuse.body(bodyIdentity, func() ([]byte, error) {
		// Convert messages to OpenAI format.
		wireFamily := providerWireFamily(o.provider)
		continuityMode := reasoningContinuityCompatMode(o.provider, model)
		// Resolve the chat dialect once for the whole request: it selects both
		// the thinking controls and the thinking-state carrier this endpoint
		// reads, and the converter and the body writer must agree.
		dialect, dialectErr := chatCompletionsNativeThinking(chatCompat, deepseek)
		if dialectErr != nil {
			return nil, dialectErr
		}
		convertOpts := openAIConvertOptions{chatNativeThinking: dialect}
		if tuning.DisableReasoning && dialect == nativeThinkingAnthropic {
			// A replay-degraded request must not ship Claude thinking blocks:
			// the backend rejects blocks the request no longer matches. Gemini
			// signatures stay, because Gemini 3 validates function-call history
			// regardless of this request's thinking setting.
			convertOpts.chatNativeThinking = nativeThinkingOff
		}
		if chatCompat != nil {
			convertOpts.requiresToolResultName = compatBool(chatCompat.RequiresToolResultName, false)
			convertOpts.requiresAssistantAfterToolResult = compatBool(chatCompat.RequiresAssistantAfterToolResult, false)
		}
		apiMessages := convertMessagesToOpenAIWithOptions(systemPrompt, wireFamily, continuityMode, messages, convertOpts)
		// When the wire keeps visible reasoning continuity, thinking-mode backends
		// require every current-turn assistant tool-call message to carry
		// reasoning_content. Fill even when reasoning was disabled for this
		// request: DisableReasoning only strips the request-side thinking
		// controls, and endpoints that enable thinking server-side (DeepSeek
		// family behind gateways) keep validating the field regardless — a
		// session dump shows 12 "reasoning_content must be passed back" 400s on
		// requests whose thinking key was already stripped.
		if wireFamily == modelcompat.WireFamilyOpenAIChat && continuityMode == modelcompat.ReasoningContinuityOpenAIVisible {
			fillMissingReasoning(apiMessages, deepseek)
		}
		if chatGeminiRequiresSignaturePlaceholder(dialect) {
			// Gemini 3 rejects function-call history whose thought signature is
			// missing; a step without one (never captured, or stripped by the
			// replay ladder) gets the documented placeholder instead of a
			// guaranteed 400.
			ensureChatGeminiActiveLoopSignatures(apiMessages)
		}

		// Convert tools.
		apiTools := convertToolsToOpenAI(tools)

		reqBody := openAIRequest{
			Model:    model,
			Messages: apiMessages,
			Tools:    apiTools,
			Stream:   true,
		}
		// parallel_tool_calls and tool_choice are only valid when tools are
		// declared (OpenAI rejects them with 400 otherwise). Probe-style requests
		// like `chord doctor models` send no tools, so omit both. With tools
		// present, an explicit tuning override wins, otherwise default to true.
		if len(apiTools) > 0 {
			if ot.ParallelToolCalls != nil {
				reqBody.ParallelToolCalls = ot.ParallelToolCalls
			} else {
				reqBody.ParallelToolCalls = new(true)
			}
		}
		suppressForcedToolChoice := false
		if forcedToolChoiceDowngraded(o.provider, model, ot.ToolChoice) {
			suppressForcedToolChoice = true
		} else if ot.ToolChoice == "required" && forcedToolChoiceSuppressedInThinking(o.provider, model) {
			if tuning.DisableReasoning {
				// The DisableReasoning strip above only silences the request-side
				// reasoning controls for replay compatibility; it never turns off
				// server-side thinking, and suppress_in_thinking models are exactly
				// the backends that keep thinking enabled by default (DeepSeek
				// family behind gateways). The strip must therefore not count as
				// "reasoning inactive": keep suppressing forced tool_choice, or the
				// request ships thinking + tool_choice=required and gets a 400.
				suppressForcedToolChoice = true
			} else {
				reasoningProbe := make(map[string]any, 1)
				if effort := ot.EffectiveReasoningEffort(); effort != "" {
					reasoningProbe["reasoning_effort"] = effort
				}
				var err error
				suppressForcedToolChoice, err = effectiveRequestReasoningActive(reasoningProbe, overrides)
				if err != nil {
					return nil, err
				}
			}
		}
		if ot.ToolChoice != "" && !suppressForcedToolChoice && len(apiTools) > 0 {
			reqBody.ToolChoice = ot.ToolChoice
		}
		// Request usage stats in the final streaming chunk.
		// Without this, OpenAI-compatible APIs never populate chunk.Usage
		// and token counts remain 0. Gateways that reject stream_options can
		// disable it via compat.chat_completions.send_stream_options: false
		// (token usage then stays unreported).
		var sendStreamOptions *bool
		if chatCompat != nil {
			sendStreamOptions = chatCompat.SendStreamOptions
		}
		if compatBool(sendStreamOptions, true) {
			reqBody.StreamOptions = &openAIStreamOptions{IncludeUsage: true}
		}

		if effort := ot.EffectiveReasoningEffort(); effort != "" {
			reqBody.ReasoningEffort = effort
			// OpenAI reasoning models require max_completion_tokens, while
			// DeepSeek keeps reading max_tokens next to reasoning_effort.
			// Compatible providers can rename the dynamically computed field
			// through request_overrides.rename_body_fields.
			if maxTokens > 0 {
				if deepseek {
					reqBody.MaxTokens = maxTokens
				} else {
					reqBody.MaxCompletionTokens = maxTokens
					reqBody.MaxTokens = 0
				}
			}
		} else if maxTokens > 0 {
			reqBody.MaxTokens = maxTokens
		}

		if ot.TextVerbosity != "" {
			reqBody.Verbosity = ot.TextVerbosity
		}
		// Chat Completions carries the resolved service tier verbatim; the
		// generic-to-OpenAI mapping already happened in serviceTierTuning. An
		// explicitly configured tier the endpoint does not support is sent as
		// is, so the provider accepts or rejects it instead of Chord silently
		// pricing a request whose wire shape dropped the tier.
		if ot.ServiceTier != "" {
			reqBody.ServiceTier = ot.ServiceTier
		}
		// A gateway that translates chat/completions into the target model's
		// native API can only read the thinking controls in its own dialect.
		// The model's thinking config is wire-independent, so convert it into
		// the shape the resolved dialect expects. Nothing is emitted when the
		// model configures no thinking knobs, except on a DeepSeek target:
		// its request tuning turns thinking on (see deepSeekRequestTuning), so
		// a DeepSeek-named model sends the thinking object on its own. A
		// replay-compatible degradation (DisableReasoning) must not ship a
		// thinking request the rest of the body no longer matches.
		if !tuning.DisableReasoning {
			applyNativeThinking(&reqBody, dialect, tuning)
		}
		bodyBytes, err := jsonx.Marshal(reqBody)
		if err != nil {
			return nil, fmt.Errorf("marshal request body: %w", err)
		}
		return applyRequestBodyOverridesWithStreamMode(bodyBytes, overrides, streaming, true, !streaming)
	})
	if err != nil {
		return nil, err
	}
	var dumpRequestBody []byte
	recordToolChoiceRequest(ctx, bodyBytes)
	if dumpWriter != nil {
		dumpRequestBody = append([]byte(nil), bodyBytes...)
	}

	// Non-streaming requests keep one per-attempt deadline through response
	// parsing; streaming requests retain their per-chunk timeout behavior.
	requestCtx := ctx
	var requestCancel context.CancelFunc
	stopTimeoutObserver := func() {}
	if nonStreaming {
		requestCtx, requestCancel, stopTimeoutObserver = nonStreamRequestContext(ctx, o.provider, model)
	} else {
		requestCtx, requestCancel = context.WithCancel(ctx)
	}
	defer requestCancel()
	defer stopTimeoutObserver()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, url, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	req.Header.Set(headerContentType, headerValueApplicationJSON)
	applyProviderAuthHeader(req.Header, o.provider.AuthScheme(), apiKey)
	setProviderLLMUserAgent(req.Header, o.provider, "")
	applySessionIDHeaders(req.Header, tuning.SessionKey)

	// Apply request body compression if configured
	req, _ = o.bodyReuse.compressBody(bodyIdentity, req, bodyBytes, o.provider.RequestCompression())
	applyRequestHeaderOverrides(req.Header, overrides)
	if nonStreaming {
		req.Header.Set(headerAccept, headerValueApplicationJSON)
	}

	var requestHeaders http.Header
	if dumpWriter != nil {
		requestHeaders = dumpRequestHeaders(req.Header)
	}

	log.Debugf("openai request model=%v max_tokens=%v messages=%v tools=%v", model, maxTokens, len(messages), len(tools))

	// Send request.
	start := time.Now()
	if o.proxyScheme != "" {
		log.Debugf("LLM request via proxy provider=%v scheme=%v", "openai", o.proxyScheme)
	}
	traceCB(message.StreamDelta{Type: message.StreamDeltaStatus, Status: &message.StatusDelta{Type: message.StatusDeltaConnecting}})
	headerTimeout := providerResponseHeaderTimeout(o.provider)
	if nonStreaming {
		headerTimeout = nonStreamHeaderTimeout(o.provider)
	}
	httpResp, err := doRequestUntilHeaders(o.client, req, headerTimeout)
	if err != nil {
		callErr := fmt.Errorf("send request: %w", err)
		persistLLMTrace(traceWriter, traceCollector, 0, "http", start, nil, callErr)
		return nil, callErr
	}
	defer httpResp.Body.Close()

	traceCB(message.StreamDelta{Type: message.StreamDeltaStatus, Status: &message.StatusDelta{Type: message.StatusDeltaWaitingHeaders}, Progress: &message.StreamProgressDelta{Bytes: responseHeaderBytes(httpResp)}})

	// Handle non-2xx responses.
	if httpResp.StatusCode != http.StatusOK {
		errBody, readErr := readHTTPErrorResponseBody(httpResp)
		apiErr := parseOpenAIHTTPErrorFromBytes(httpResp.StatusCode, httpResp.Header, errBody)
		var callErr error = apiErr
		if readErr != nil {
			callErr = httpErrorResponseReadFailure("OpenAI", httpResp.StatusCode, apiErr, readErr)
		}
		log.Debugf("openai error response status=%v body_len=%v", httpResp.StatusCode, len(errBody))
		// Dump error response if enabled.
		if dumpWriter != nil {
			statusCode, headers := dumpHTTPResponseMetadata(httpResp)
			bodyCopy := string(append([]byte(nil), errBody...))
			go func() {
				dump := &LLMDump{
					Timestamp:      start.Format(time.RFC3339Nano),
					Provider:       "openai",
					Model:          model,
					RequestBody:    dumpRequestBody,
					RequestHeaders: requestHeaders,
					HTTPStatus:     statusCode,
					HTTPHeaders:    headers,
					HTTPBody:       bodyCopy,
					Error:          callErr.Error(),
					DurationMS:     time.Since(start).Milliseconds(),
				}
				if wErr := dumpWriter.Write(dump); wErr != nil {
					log.Warnf("failed to write LLM dump error=%v", wErr)
				}
			}()
		}
		persistLLMTrace(traceWriter, traceCollector, httpResp.StatusCode, "http", start, nil, callErr)
		return nil, callErr
	}

	if httpResp.Header.Get(headerContentEncoding) == headerValueGzip {
		gr, err := gzip.NewReader(httpResp.Body)
		if err != nil {
			return nil, fmt.Errorf("create gzip reader: %w", err)
		}
		httpResp.Body = gr
		defer gr.Close()
	}

	inferFinishReason := false
	if chatCompat != nil {
		inferFinishReason = compatBool(chatCompat.InferFinishReason, false)
	}
	if nonStreaming {
		var bodyDump bytes.Buffer
		responseBody := io.Reader(httpResp.Body)
		if dumpWriter != nil {
			responseBody = io.TeeReader(httpResp.Body, &bodyDump)
		}
		resp, parseErr := parseOpenAICompletionJSON(responseBody, inferFinishReason)
		if dumpWriter != nil {
			statusCode, headers := dumpHTTPResponseMetadata(httpResp)
			go func() {
				dump := &LLMDump{
					Timestamp:      start.Format(time.RFC3339Nano),
					Provider:       "openai",
					Model:          model,
					RequestBody:    dumpRequestBody,
					RequestHeaders: requestHeaders,
					HTTPStatus:     statusCode,
					HTTPHeaders:    headers,
					HTTPBody:       bodyDump.String(),
					Response:       DumpResponseFromResponse(resp),
					DurationMS:     time.Since(start).Milliseconds(),
				}
				if parseErr != nil {
					dump.Error = parseErr.Error()
				}
				if wErr := dumpWriter.Write(dump); wErr != nil {
					log.Warnf("failed to write LLM dump error=%v", wErr)
				}
			}()
		}
		persistLLMTrace(traceWriter, traceCollector, httpResp.StatusCode, "http", start, resp, parseErr)
		return resp, parseErr
	}

	// Parse SSE stream, collecting chunks for dump if enabled.
	var collector *SSECollector
	if dumpWriter != nil {
		collector = NewSSECollector()
	}
	cr := NewProviderChunkTimeoutReader(httpResp.Body, o.provider, DefaultChunkTimeout, requestCancel, func() { NotifyRequestTimedOut(ctx) })
	defer cr.Stop()
	resp, parseErr := parseOpenAISSEStreamOptions(cr, traceCB, collector, inferFinishReason)

	// Write dump asynchronously (whether success or failure).
	if dumpWriter != nil {
		statusCode, headers := dumpHTTPResponseMetadata(httpResp)
		go func() {
			dump := &LLMDump{
				Timestamp:      start.Format(time.RFC3339Nano),
				Provider:       "openai",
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
			}
			if wErr := dumpWriter.Write(dump); wErr != nil {
				log.Warnf("failed to write LLM dump error=%v", wErr)
			}
		}()
	}

	persistLLMTrace(traceWriter, traceCollector, httpResp.StatusCode, "http", start, resp, parseErr)
	return resp, parseErr
}

func responseHeaderBytes(resp *http.Response) int64 {
	if resp == nil {
		return 0
	}
	n := 0
	if resp.Proto != "" {
		n += len(resp.Proto) + 1
	}
	n += 3
	if resp.Status != "" {
		n += len(resp.Status)
	}
	n += 2
	for name, values := range resp.Header {
		for _, value := range values {
			n += len(name) + 2 + len(value) + 2
		}
	}
	n += 2
	return int64(n)
}

// fillMissingReasoning preserves empty-but-present reasoning on assistant
// messages. DeepSeek validates all historical turns; other visible-reasoning
// endpoints only receive empty fields on current-turn tool calls. Transient
// reminders do not advance the real user-turn boundary.
func fillMissingReasoning(apiMessages []openAIMessage, entireHistory bool) {
	lastUserIdx := -1
	for i := range apiMessages {
		if apiMessages[i].Role == "user" && !apiMessages[i].Transient {
			lastUserIdx = i
		}
	}
	if entireHistory {
		lastUserIdx = -1
	}
	for i := lastUserIdx + 1; i < len(apiMessages); i++ {
		m := &apiMessages[i]
		if m.Role == "assistant" && (entireHistory || len(m.ToolCalls) > 0) && m.ReasoningContent == nil {
			empty := ""
			m.ReasoningContent = &empty
		}
	}
}

const assistantAfterToolResultText = "I have processed the tool results."

type openAIConvertOptions struct {
	requiresToolResultName           bool
	requiresAssistantAfterToolResult bool
	// chatNativeThinking is the resolved dialect of a Chat Completions target.
	// It selects the thinking-state carrier written into the request
	// (openai_thinking_state.go); empty disables the carriers.
	chatNativeThinking nativeThinkingDialect
}

func convertMessagesToOpenAIWithOptions(systemPrompt, targetWireFamily, continuityMode string, msgs []message.Message, opts openAIConvertOptions) []openAIMessage {
	var result []openAIMessage

	// Add system prompt as first message.
	if systemPrompt != "" {
		result = append(result, openAIMessage{
			Role:    "system",
			Content: systemPrompt,
		})
	}

	toolNames := make(map[string]string)
	lastWasTool := false
	var toolMedia []openAIContentBlock
	flushToolMedia := func() {
		if len(toolMedia) == 0 {
			return
		}
		// Chat tool messages only accept text. Project binary results after
		// the complete tool-result group, without altering durable history.
		if opts.requiresAssistantAfterToolResult && lastWasTool {
			result = append(result, openAIMessage{Role: "assistant", Content: assistantAfterToolResultText})
		}
		result = append(result, openAIMessage{Role: "user", Content: toolMedia, Transient: true})
		toolMedia = nil
		lastWasTool = false
	}

	for _, msg := range msgs {
		if msg.Role != message.RoleTool || len(msg.MCPTools) > 0 {
			flushToolMedia()
		}
		if len(msg.MCPTools) > 0 {
			result = append(result, openAIMessage{
				Role:  "system",
				Tools: convertToolsToOpenAI(msg.MCPTools),
			})
			lastWasTool = false
			continue
		}
		switch msg.Role {
		case "user":
			if opts.requiresAssistantAfterToolResult && lastWasTool {
				result = append(result, openAIMessage{
					Role:    "assistant",
					Content: assistantAfterToolResultText,
				})
			}
			lastWasTool = false
			if len(msg.Parts) > 0 {
				// Multi-part message (may include images).
				blocks := openAIContentParts(msg.Parts)
				if len(blocks) == 0 {
					blocks = append(blocks, openAIContentBlock{Type: "text", Text: emptyWireTextPlaceholder})
				}
				result = append(result, openAIMessage{Role: "user", Content: blocks, Transient: msg.Kind == message.KindTurnOverlay})
			} else {
				// An empty plain-text user message (no parts, nothing to
				// preview) carries no text for the wire shape, and the same
				// placeholder Anthropic and Gemini already label it with keeps
				// the block sendable instead of rejected.
				result = append(result, openAIMessage{
					Role:      "user",
					Content:   wireText(msg.Content),
					Transient: msg.Kind == message.KindTurnOverlay,
				})
			}

		case "assistant":
			if opts.requiresToolResultName {
				for _, tc := range msg.ToolCalls {
					if tc.ID != "" && tc.Name != "" {
						toolNames[tc.ID] = tc.Name
					}
				}
			}
			omi := openAIMessage{
				Role: "assistant",
			}
			// Normalization already decided which portable reasoning may reach
			// this target, including cross-wire conversions from other visible
			// reasoning carriers. Serialize whatever survived for openai_visible.
			if targetWireFamily == modelcompat.WireFamilyOpenAIChat && continuityMode == modelcompat.ReasoningContinuityOpenAIVisible && strings.TrimSpace(msg.ReasoningContent) != "" {
				rc := msg.ReasoningContent
				omi.ReasoningContent = &rc
			}
			// OpenAI requires content to be null (not empty string) when
			// tool_calls are present. The field carries json.RawMessage null
			// explicitly because the struct tag is omitempty (for the MCP
			// system-tools message); a nil Content would drop the key and
			// change the wire shape strict gateways rely on.
			contentText := assistantContentForReplay(msg)
			if contentText != "" {
				omi.Content = contentText
			} else {
				omi.Content = json.RawMessage("null")
			}
			// Convert tool calls.
			for _, tc := range msg.ToolCalls {
				// Skip tool calls with empty id or name — these are malformed
				// responses from some models (e.g. GLM) that omit these fields.
				// Sending them would cause 400 errors from the API.
				if tc.ID == "" || tc.Name == "" {
					log.Warnf("skipping tool call with empty id or name in history tool=%v id=%v", tc.Name, tc.ID)
					continue
				}
				// Sanitize tool call arguments: ensure they are valid JSON
				// before sending to the API. Malformed args (e.g. from a
				// truncated model response) would cause a 400 error from
				// the API server when it tries to parse the arguments field.
				args := sanitizeHistoryToolArgs("Chat Completions", tc.Name, tc.ID, tc.Args)
				// The OpenAI Chat Completions API requires function.arguments
				// to be a JSON *string* (e.g. "{\"path\":\"README.md\"}"),
				// not a raw JSON object.  tc.Args is json.RawMessage holding
				// the parsed object bytes, so we must wrap it as a JSON string.
				argsStr, err := jsonx.Marshal(string(args))
				if err != nil {
					// Should never happen — string is always marshalable.
					argsStr = args
				}
				omi.ToolCalls = append(omi.ToolCalls, openAIToolCall{
					ID:   tc.ID,
					Type: "function",
					Function: openAIFunction{
						Name:      tc.Name,
						Arguments: json.RawMessage(argsStr),
					},
				})
			}
			// Attach the target wire's thinking-state carrier. Normalization
			// already decided which provider-bound blobs this target may see;
			// the carrier only shapes what survived. Gemini rides on the first
			// function call of the step, Claude on the message.
			switch opts.chatNativeThinking {
			case nativeThinkingGemini, nativeThinkingGemini3:
				applyChatGeminiThoughtSignature(&omi, modelcompat.ToolCallsThoughtSignature(msg.ToolCalls))
			case nativeThinkingAnthropic:
				omi.ThinkingBlocks = carrierBlocksFromThinkingBlocks(msg.ThinkingBlocks)
			}
			if contentText == "" && len(omi.ToolCalls) == 0 && omi.ReasoningContent == nil && len(omi.ThinkingBlocks) == 0 {
				log.Warn("skipping empty/reasoning-only assistant message in OpenAI history")
				continue
			}
			lastWasTool = false
			result = append(result, omi)

		case "tool":
			// Skip tool results with empty call id — they correspond to malformed
			// tool calls (e.g. from GLM) that were also skipped above.
			if msg.ToolCallID == "" {
				log.Warn("skipping tool result with empty tool_call_id in history")
				continue
			}
			omi := openAIMessage{
				Role:       "tool",
				Content:    msg.Content,
				ToolCallID: msg.ToolCallID,
			}
			if opts.requiresToolResultName {
				omi.Name = toolNames[msg.ToolCallID]
			}
			result = append(result, omi)
			toolMedia = appendOpenAIToolMedia(toolMedia, msg)
			lastWasTool = true
		}
	}

	flushToolMedia()
	return result
}

// convertToolsToOpenAI converts tool definitions to OpenAI format.
// Tools are expected to be in a stable order from Registry.ListDefinitions().
func convertToolsToOpenAI(tools []message.ToolDefinition) []openAITool {
	if len(tools) == 0 {
		return nil
	}

	result := make([]openAITool, len(tools))
	for i, t := range tools {
		result[i] = openAITool{
			Type: "function",
			Function: openAIFunctionDef{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.InputSchema,
				Strict:      new(false),
			},
		}
	}
	return result
}

// parseOpenAIHTTPErrorFromBytes parses an OpenAI error response from a status code,
// headers, and body bytes.
func parseOpenAIHTTPErrorFromBytes(statusCode int, header http.Header, body []byte) *APIError {
	apiErr := &APIError{
		StatusCode: statusCode,
		Origin:     APIErrorOriginHTTPResponse,
	}

	apiErr.RetryAfter, _ = httpheader.ParseRetryAfter(header.Get("Retry-After"))

	var errResp openAIErrorResponse
	if err := json.Unmarshal(body, &errResp); err == nil && errResp.Error.Message != "" {
		apiErr.Message = errResp.Error.Message
		apiErr.Code = errResp.Error.Code
		apiErr.Type = errResp.Error.Type
		apiErr.Param = errResp.Error.Param
	} else {
		var detailResp struct {
			Detail  string `json:"detail"`
			Message string `json:"message"`
			Code    string `json:"code"`
			Type    string `json:"type"`
		}
		if err := json.Unmarshal(body, &detailResp); err == nil && (detailResp.Detail != "" || detailResp.Message != "" || detailResp.Code != "") {
			apiErr.Message = strings.TrimSpace(detailResp.Message)
			if apiErr.Message == "" {
				apiErr.Message = strings.TrimSpace(detailResp.Detail)
			}
			apiErr.Code = detailResp.Code
			apiErr.Type = detailResp.Type
		} else {
			msg := texttruncate.Runes(string(body), 200, "...")
			apiErr.Message = msg
		}
	}
	return apiErr
}

// openAIToolAccumulator tracks an in-progress tool call during streaming.
// OpenAI sends tool calls incrementally: the first chunk carries id + name,
// subsequent chunks carry argument fragments, and finish_reason arrives in a
// separate final chunk with no tool_calls in the delta.
type openAIToolAccumulator struct {
	id                 string
	name               string
	args               strings.Builder
	rawArgs            string // non-streaming Complete provider bytes before JSON-string decoding
	streamStartEmitted bool
	thoughtSignature   string // Gemini thoughtSignature attached to the functionCall part
}

func maybeEmitOpenAIToolStart(acc *openAIToolAccumulator, cb StreamCallback) {
	if cb == nil || acc == nil || acc.streamStartEmitted || acc.id == "" || acc.name == "" {
		return
	}
	cb(message.StreamDelta{
		Type: message.StreamDeltaToolUseStart,
		ToolCall: &message.ToolCallDelta{
			ID:   acc.id,
			Name: acc.name,
		},
	})
	acc.streamStartEmitted = true
}

var thinkingToolcallFunctionPattern = regexp.MustCompile(`functions\.[A-Za-z_][A-Za-z0-9_]*:`)

func hasThinkingToolcallMarkers(text string) bool {
	// Strict detection: require BOTH a marker AND the function pattern.
	// This avoids false positives when "functions" appears in normal text.
	// Valid markers: <|tool_call_begin|> or <|tool_calls_section_begin|>
	// Required together with: functions.ToolName:
	hasCallBegin := strings.Contains(text, "<|tool_call_begin|>")
	hasSectionBegin := strings.Contains(text, "<|tool_calls_section_begin|>")
	hasArgBegin := strings.Contains(text, "<|tool_call_argument_begin|>")
	hasMarker := (hasCallBegin || hasSectionBegin) && hasArgBegin
	hasFuncPattern := thinkingToolcallFunctionPattern.MatchString(text)
	return hasMarker && hasFuncPattern
}

func parseOpenAISSEStreamOptions(reader io.Reader, cb StreamCallback, collector *SSECollector, inferFinishReason bool) (*message.Response, error) {
	decoder := newLLMSSEReader(reader, cb, sseMaxTokenSize, func(event sse.Event) bool {
		return bytes.Equal(bytes.TrimSpace(event.Data), []byte("[DONE]"))
	})

	var (
		resp      message.Response
		content   strings.Builder
		toolCalls = make(map[int]*openAIToolAccumulator) // index → accumulator
		// pendingThinkingBlocks keeps the last non-empty message-level thinking
		// block array seen in a delta (the Claude replay carrier).
		pendingThinkingBlocks []anthropicContent
		// inThinking tracks whether we are currently inside a reasoning_content
		inThinking     bool
		truncated      bool
		progressBytes  int64
		progressEvents int64
		// reasoningBuf accumulates full reasoning_content text so that when

		// pseudo tool-call markers are detected, the agent layer can parse
		// tool calls from it.
		reasoningBuf strings.Builder
		// thinkingToolcallMarkerHit marks that reasoning_content contained pseudo
		// tool-call templates. This is diagnostics/compat metadata only.
		thinkingToolcallMarkerHit bool
		// reasoningTail keeps a short suffix to detect markers spanning SSE chunks.
		reasoningTail string
		// sawDataLine tracks whether we saw at least one SSE data line.
		sawDataLine bool
		readErr     error
	)
	flushContent := func() {
		if content.Len() == 0 {
			resp.Content = ""
			return
		}
		resp.Content = content.String()
	}

	for {
		event, err := decoder.Next()
		if event.Data == nil {
			if err != io.EOF {
				readErr = err
			}
			break
		}

		sawDataLine = true

		data := bytes.TrimSpace(event.Data)
		if cb != nil {
			progressBytes += event.DataBytes
			progressEvents += event.DataLines
			cb(message.StreamDelta{Progress: &message.StreamProgressDelta{Bytes: progressBytes, Events: progressEvents}})
		}

		// Record raw SSE data for dump if collector is present.
		if collector != nil {
			collector.Add(string(data))
		}

		// [DONE] signals end of stream.
		if bytes.Equal(data, []byte("[DONE]")) {
			if cb != nil {
				cb(message.StreamDelta{Event: &message.StreamEventDelta{Type: "openai.done"}})
			}
			if inThinking && cb != nil {
				cb(message.StreamDelta{Type: message.StreamDeltaThinkingEnd})
				inThinking = false
			}
			// Finalize any remaining tool calls (defensive — normally
			// finalized on finish_reason).
			finalizeToolCalls(toolCalls, &resp, cb, truncated)
			resp.ThinkingToolcallMarkerHit = thinkingToolcallMarkerHit
			if reasoningBuf.Len() > 0 {
				resp.ReasoningContent = reasoningBuf.String()
			}
			resp.ThinkingBlocks = thinkingBlocksFromCarrier(pendingThinkingBlocks)
			flushContent()
			if inferFinishReason {
				applyInferredFinishReason(&resp, len(resp.ToolCalls) > 0)
			}
			if resp.StopReason == "" {
				// A gateway that terminates with [DONE] but never classifies the
				// stream leaves an empty stop reason. Tool calls finalized above
				// were delivered before [DONE] closed the stream, so they keep
				// the reason the Responses path infers and still run; a call-free
				// reply has nothing to replay but its text, which downstream
				// delivery would read as a failed work even though it already
				// reached the screen, so it is preserved as an interrupted reply
				// and continued; infer_finish_reason is the opt-in for gateways
				// whose [DONE] can be trusted as a normal stop.
				if len(resp.ToolCalls) > 0 {
					resp.StopReason = "tool_calls"
				} else if partial := markInterruptedTextResponse(&resp); partial != nil {
					log.Warnf("openai stream ended with [DONE] without finish_reason; preserving %d bytes of text as interrupted", len(partial.Content))
					return partial, nil
				}
			}
			return &resp, nil
		}

		if len(data) == 0 {
			// Defensive: ignore empty data lines.
			continue
		}

		var chunk openAIStreamChunk
		// The chunk carries Claude-replay thinking blocks and tool calls whose
		// function arguments are captured as raw JSON; keep the v1 tolerance
		// for duplicate members and invalid UTF-8 inside those captures (see
		// lenientDecode) so relay variants cannot kill the stream.
		if err := lenientDecode(data, &chunk); err != nil {
			return nil, fmt.Errorf("parse stream chunk: %w", err)
		}
		if chunk.Error != nil {
			return nil, &APIError{
				Origin:  APIErrorOriginSSEEvent,
				Code:    chunk.Error.Code,
				Type:    chunk.Error.Type,
				Param:   chunk.Error.Param,
				Message: chunk.Error.Message,
			}
		}
		if cb != nil {
			cb(message.StreamDelta{Event: &message.StreamEventDelta{Type: "openai.chunk"}})
		}
		if chunk.Model != "" {
			resp.ReportedModel = chunk.Model
		}

		// Process choices.
		for _, choice := range chunk.Choices {
			if blocks := openAIThinkingBlocksFromCarriers(choice.Delta.ThinkingBlocks, choice.Delta.ProviderSpecificFields); len(blocks) > 0 {
				// Gateways send the block array whole; keep the last non-empty
				// array so a repeated or extended one wins.
				pendingThinkingBlocks = blocks
			}
			// OpenAI-compatible providers use several fields for visible reasoning.
			// Prefer reasoning_content when a gateway duplicates the same delta
			// under multiple aliases.
			thinking := openAIReasoningDelta(choice.Delta)
			if thinking != "" {
				reasoningBuf.WriteString(thinking)
				if !thinkingToolcallMarkerHit {
					candidate := reasoningTail + thinking
					if hasThinkingToolcallMarkers(candidate) {
						thinkingToolcallMarkerHit = true
					}
					if len(candidate) > 128 {
						reasoningTail = candidate[len(candidate)-128:]
					} else {
						reasoningTail = candidate
					}
				}
				if !inThinking {
					inThinking = true
					if p, ok := reader.(chunkPhaser); ok {
						p.SetChunkTimeout(SlowPhaseChunkTimeout)
					}
				}
				if cb != nil {
					cb(message.StreamDelta{Type: message.StreamDeltaThinking, Text: thinking})
				}
			}

			// Handle content delta.
			if choice.Delta.Content != nil {
				text := *choice.Delta.Content
				// Only end thinking when real (non-empty) content arrives.
				// Some models (e.g. Qwen on ModelScope) send content:""
				// alongside reasoning_content during the thinking phase;
				// treating empty content as the end of thinking would
				// fragment the thinking block into many tiny parts.
				if inThinking && text != "" {
					inThinking = false
					if cb != nil {
						cb(message.StreamDelta{Type: message.StreamDeltaThinkingEnd})
					}
					if p, ok := reader.(chunkPhaser); ok {
						p.SetChunkTimeout(DefaultChunkTimeout)
					}
				}
				if text != "" && cb != nil {
					cb(message.StreamDelta{
						Type: message.StreamDeltaText,
						Text: text,
					})
				}
				content.WriteString(text)
			}

			// Handle tool call deltas — accumulate across chunks.
			for _, tc := range choice.Delta.ToolCalls {
				// Close any open thinking block before the first tool call
				// chunk. Some OpenAI-compatible providers (e.g. GLM, DeepSeek)
				// interleave reasoning_content with tool_calls without emitting
				// a content field between them, so thinking_end would otherwise
				// never be sent. Without this, the agent-side thinkingActive
				// flag stays true and the TUI creates a second thinking card on
				// the next reasoning delta.
				acc, exists := toolCalls[tc.Index]
				if inThinking && !exists {
					inThinking = false
					if cb != nil {
						cb(message.StreamDelta{Type: message.StreamDeltaThinkingEnd})
					}
					if p, ok := reader.(chunkPhaser); ok {
						p.SetChunkTimeout(DefaultChunkTimeout)
					}
				}
				if !exists {
					// First chunk for this tool call: carries id + name.
					acc = &openAIToolAccumulator{
						id:   tc.ID,
						name: tc.Function.Name,
					}
					toolCalls[tc.Index] = acc
					maybeEmitOpenAIToolStart(acc, cb)
				}
				// A thought signature may ride on any chunk of the call (the
				// compatibility endpoint returns it with the first function
				// call of the step); keep the last non-empty copy.
				if sig := openAIToolCallThoughtSignature(tc); sig != "" {
					acc.thoughtSignature = sig
				}
				// Subsequent chunks carry argument fragments.
				//
				// In the OpenAI streaming format, function.arguments is a JSON string
				// whose decoded value is a fragment of the final arguments JSON object.
				// For example, the wire bytes for one chunk might be:
				//   `"{\""` — the raw JSON representation of the string fragment `{"`
				// We must decode the string value first so we accumulate raw JSON
				// bytes, not nested-quoted escaped text.
				if len(tc.Function.Arguments) > 0 {
					var frag string
					if err := json.Unmarshal(tc.Function.Arguments, &frag); err == nil {
						acc.args.WriteString(frag)
					} else {
						// Fallback: some proxies send raw JSON instead of a string.
						frag = string(tc.Function.Arguments)
						acc.args.Write(tc.Function.Arguments)
					}
					maybeEmitOpenAIToolStart(acc, cb)
					// Input carries this delta's fragment only: consumers
					// accumulate, so re-sending the accumulated args on every
					// delta would be quadratic in the arguments' size.
					if cb != nil && acc.streamStartEmitted && frag != "" {
						cb(message.StreamDelta{
							Type: message.StreamDeltaToolUseDelta,
							ToolCall: &message.ToolCallDelta{
								ID:    acc.id,
								Name:  acc.name,
								Input: frag,
							},
						})
					}
				}
			}

			// Handle finish reason — finalize all accumulated tool calls.
			if choice.FinishReason != nil {
				resp.StopReason = *choice.FinishReason
				switch *choice.FinishReason {
				case "tool_calls":
					finalizeToolCalls(toolCalls, &resp, cb, false)
				case "length":
					// Output was truncated by max_tokens. Any in-progress tool
					// calls have incomplete arguments and must be discarded.
					truncated = true
					log.Warnf("LLM output truncated (finish_reason=length), discarding incomplete tool calls pending_tool_calls=%v", len(toolCalls))
					finalizeToolCalls(toolCalls, &resp, cb, true)
				}
			}
		}

		// Handle usage (only present when stream_options.include_usage=true).
		applyOpenAIUsage(&resp, chunk.Usage)
	}

	if err := readErr; err != nil {
		flushContent()
		if canRecoverPartialResponsesAfterError(err) {
			if partial := markInterruptedTextResponse(&resp); partial != nil {
				return partial, nil
			}
		}
		return nil, fmt.Errorf("reading SSE stream: %w", err)
	}
	if !sawDataLine {
		return nil, fmt.Errorf("empty SSE stream: no data lines")
	}

	// Stream ended without [DONE] — close any open thinking block.
	if inThinking && cb != nil {
		cb(message.StreamDelta{Type: message.StreamDeltaThinkingEnd})
	}

	// If the stream ended before any finish_reason/[DONE] but we already have
	// plain assistant text, keep that text as an interrupted response instead
	// of silently treating the transport EOF as a normal success. Pending tool
	// calls/reasoning are not replay-safe and are dropped by the helper.
	resp.ThinkingToolcallMarkerHit = thinkingToolcallMarkerHit
	if reasoningBuf.Len() > 0 {
		resp.ReasoningContent = reasoningBuf.String()
	}
	resp.ThinkingBlocks = thinkingBlocksFromCarrier(pendingThinkingBlocks)
	flushContent()
	if inferFinishReason && accumulatedToolCallArgsComplete(toolCalls) {
		applyInferredFinishReason(&resp, len(toolCalls) > 0)
	}
	if resp.StopReason == "" {
		if partial := markInterruptedTextResponse(&resp); partial != nil {
			return partial, nil
		}
	}

	// Finalize any remaining tool calls if stream ended after a semantic finish
	// chunk but before the transport-level [DONE] marker.
	finalizeToolCalls(toolCalls, &resp, cb, truncated)
	return &resp, nil
}

// accumulatedToolCallArgsComplete reports whether every accumulated tool
// call's arguments are complete JSON (empty means "no arguments yet" and is
// finalized as {}). At transport EOF without [DONE] this is the only signal
// separating a gateway that simply closes its stream from a connection
// truncated mid-tool-call; a truncated call must fall through to interrupted
// handling instead of being inferred as a normal tool_calls stop.
func accumulatedToolCallArgsComplete(toolCalls map[int]*openAIToolAccumulator) bool {
	for _, acc := range toolCalls {
		if args := acc.args.String(); args != "" && !json.Valid([]byte(args)) {
			return false
		}
	}
	return true
}

// applyInferredFinishReason backfills a missing stop reason for gateways that
// omit finish_reason: tool calls win, then visible text or reasoning.
func applyInferredFinishReason(resp *message.Response, hasToolCalls bool) {
	if resp.StopReason != "" {
		return
	}
	if hasToolCalls {
		resp.StopReason = "tool_calls"
	} else if responseHasText(resp) || strings.TrimSpace(resp.ReasoningContent) != "" {
		resp.StopReason = "stop"
	}
}

// finalizeToolCalls converts all accumulated tool calls into the response and
// emits tool_use_end events. The map is cleared after finalization.
//
// If truncated is true (e.g. finish_reason == "length"), all accumulated tool
// calls are discarded because their arguments are almost certainly incomplete.
func finalizeToolCalls(
	toolCalls map[int]*openAIToolAccumulator,
	resp *message.Response,
	cb StreamCallback,
	truncated bool,
) {
	if len(toolCalls) == 0 {
		return
	}

	// When the output was truncated (e.g. max_tokens hit), the tool call
	// arguments are guaranteed to be incomplete. Discard them and log a
	// warning so the caller can surface an appropriate error message.
	if truncated {
		for idx, acc := range toolCalls {
			log.Warnf("discarding truncated tool call tool=%v id=%v partial_args=%v", acc.name, acc.id, acc.args.String())
			delete(toolCalls, idx)
		}
		return
	}

	// Process in index order for deterministic output.
	indices := make([]int, 0, len(toolCalls))
	for idx := range toolCalls {
		indices = append(indices, idx)
	}
	sort.Ints(indices)

	for _, idx := range indices {
		acc := toolCalls[idx]
		// The accumulated fragments are the provider's argument text before any
		// fallback or JSON-string unwrapping. Complete keeps those bytes verbatim
		// for its rejection snapshot; other tools only retain them when invalid.
		providerArgs := acc.args.String()
		rawArgs := acc.rawArgs
		if rawArgs == "" {
			rawArgs = completeRawArgs(acc.name, providerArgs)
		}
		args := json.RawMessage(providerArgs)
		if len(args) == 0 {
			args = json.RawMessage("{}")
		}
		// Safety net: if the accumulated bytes are still a JSON string literal
		// (starts with '"'), decode the string once to recover the inner JSON.
		// This handles responses where the full arguments arrive as a single
		// chunk and the fragment-decoding loop above was not reached (e.g. when
		// the proxy sends a non-streaming response disguised as streaming).
		if len(args) > 0 && args[0] == '"' {
			log.Debugf("tool call args were JSON string, unwrapping tool=%v raw_args=%v", acc.name, acc.args.String())
			var decoded string
			if err := json.Unmarshal(args, &decoded); err == nil {
				args = json.RawMessage(decoded)
			}
		}
		// Validate that the accumulated arguments are valid JSON. If not
		// (e.g. the model produced truncated output despite a normal
		// finish_reason), replace with a descriptive error object so that
		// downstream tool execution gets a clear error instead of corrupting
		// the conversation history with malformed JSON.
		if !json.Valid(args) {
			log.Warnf("tool call has invalid JSON args, replacing with error object tool=%v id=%v raw_args=%v", acc.name, acc.id, string(args))
			if rawArgs == "" {
				rawArgs = string(args)
			}
			args = json.RawMessage(MalformedArgsSentinel)
		}
		// Discard tool calls with empty id or name — some models (e.g. GLM) omit
		// these fields, producing history entries that cause 400 errors on
		// subsequent requests (Responses API requires a non-empty call_id).
		if acc.id == "" || acc.name == "" {
			log.Warnf("discarding tool call with empty id or name tool=%v id=%v", acc.name, acc.id)
			delete(toolCalls, idx)
			continue
		}
		log.Debugf("finalized tool call tool=%v id=%v args=%v", acc.name, acc.id, string(args))
		resp.ToolCalls = append(resp.ToolCalls, message.ToolCall{
			ID:               acc.id,
			Name:             acc.name,
			Args:             args,
			RawArgs:          rawArgs,
			ThoughtSignature: acc.thoughtSignature,
		})
		if cb != nil {
			cb(message.StreamDelta{
				Type: "tool_use_end",
				ToolCall: &message.ToolCallDelta{
					ID:   acc.id,
					Name: acc.name,
				},
			})
		}
		delete(toolCalls, idx)
	}
}
