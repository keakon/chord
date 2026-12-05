package llm

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/modelcompat"
)

// MalformedArgsSentinel is the JSON object stored in tool call args when the
// LLM produces invalid JSON (unparseable streaming output). It is used as a
// sentinel value to detect and handle malformed tool calls gracefully.
const MalformedArgsSentinel = `{"error":"malformed tool call arguments from model"}`

// sanitizeHistoryToolArgs guards a replayed tool call's arguments the way every
// wire converter must: a malformed or empty arguments value stored in history —
// an imported call whose source rollout recorded a truncated arguments string,
// or hand-built input — would otherwise reach the provider as-is and fail the
// whole request instead of just that entry. wire names the request builder so a
// corrupt entry can be traced back to where it was replayed.
func sanitizeHistoryToolArgs(wire string, name, id string, args json.RawMessage) json.RawMessage {
	if len(args) == 0 || !json.Valid(args) {
		log.Warnf("sanitizing invalid tool call args in %s conversation history tool=%v id=%v raw_args=%v", wire, name, id, string(args))
		return json.RawMessage(MalformedArgsSentinel)
	}
	return args
}

// IsMalformedArgs reports whether raw JSON args contain the malformed sentinel.
// It checks both exact match (the sentinel itself) and the "error" field value.
func IsMalformedArgs(args json.RawMessage) bool {
	if len(args) == 0 {
		return false
	}
	if string(args) == MalformedArgsSentinel {
		return true
	}
	// Also catch any JSON object with an "error" key set to the sentinel message.
	var obj struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(args, &obj) == nil && obj.Error == "malformed tool call arguments from model" {
		return true
	}
	return false
}

// IsEmptyArgs reports whether raw JSON args are effectively empty — either
// zero-length, or just "{}". When a tool with required parameters receives
// empty args, it usually means the LLM's output was truncated before the
// argument JSON could be fully generated (the model produced valid but
// vacuous JSON rather than truly malformed output).
func IsEmptyArgs(args json.RawMessage) bool {
	trimmed := bytes.TrimSpace(args)
	return len(trimmed) == 0 || string(trimmed) == "{}" || string(trimmed) == "null"
}

// RequiredFields extracts the "required" array from a JSON-schema-like tool
// parameter map. It handles both []string (Go-defined tools) and []any
// (MCP/JSON-decoded schemas) to ensure consistent behavior across all tool
// types.
func RequiredFields(schema map[string]any) []string {
	v, ok := schema["required"]
	if !ok {
		return nil
	}
	// Go-defined tools: Parameters() returns []string directly.
	if ss, ok := v.([]string); ok {
		return ss
	}
	// MCP/JSON-decoded tools: json.Unmarshal produces []any.
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, elem := range arr {
		if s, ok := elem.(string); ok {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

type APIErrorOrigin string

const (
	APIErrorOriginHTTPResponse   APIErrorOrigin = "http_response"
	APIErrorOriginSSEEvent       APIErrorOrigin = "sse_event"
	APIErrorOriginWebSocketEvent APIErrorOrigin = "websocket_event"
)

// APIError represents an error returned by the LLM provider's API.
type APIError struct {
	// StatusCode is populated only when the HTTP response or provider event
	// explicitly supplied a status. Stream events without a status must leave it
	// at zero rather than guessing an HTTP 4xx class.
	StatusCode int
	Origin     APIErrorOrigin
	Message    string
	Code       string        // provider error code (e.g. "model_not_allowed")
	Type       string        // provider error type (e.g. "invalid_request_error")
	Param      string        // provider parameter associated with the error, when supplied
	RetryAfter time.Duration // suggested retry wait time (parsed from Retry-After header)
}

func (e *APIError) Error() string {
	if e.StatusCode == 400 && hasResponsesClientContractSignal(e) {
		return fmt.Sprintf("API error %d: %s; check the Responses endpoint and request overrides for prompt_cache_key, client_metadata, and session headers", e.StatusCode, e.Message)
	}
	if e.StatusCode <= 0 {
		if e.Origin != "" {
			return fmt.Sprintf("API %s error: %s", e.Origin, e.Message)
		}
		return fmt.Sprintf("API error: %s", e.Message)
	}
	return fmt.Sprintf("API error %d: %s", e.StatusCode, e.Message)
}

func (e *APIError) isStreamEvent() bool {
	return e != nil && (e.Origin == APIErrorOriginSSEEvent || e.Origin == APIErrorOriginWebSocketEvent)
}

func apiErrorOrigin(err error) APIErrorOrigin {
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr == nil {
		return ""
	}
	return apiErr.Origin
}

func apiErrorStructuredSignals(apiErr *APIError) []string {
	if apiErr == nil {
		return nil
	}
	signals := make([]string, 0, 6)
	add := func(value string) {
		value = strings.ToLower(strings.TrimSpace(value))
		if value != "" {
			signals = append(signals, value)
		}
	}
	add(apiErr.Code)
	add(apiErr.Type)
	msg := strings.TrimSpace(apiErr.Message)
	if msg == "" || !strings.HasPrefix(msg, "{") {
		return signals
	}
	var body struct {
		Code  string `json:"code"`
		Type  string `json:"type"`
		Error struct {
			Code string `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
		Detail struct {
			Code string `json:"code"`
			Type string `json:"type"`
		} `json:"detail"`
	}
	if err := json.Unmarshal([]byte(msg), &body); err != nil {
		return signals
	}
	add(body.Code)
	add(body.Type)
	add(body.Error.Code)
	add(body.Error.Type)
	add(body.Detail.Code)
	add(body.Detail.Type)
	return signals
}

func apiErrorSignalContains(apiErr *APIError, needles ...string) bool {
	for _, signal := range apiErrorStructuredSignals(apiErr) {
		for _, needle := range needles {
			if strings.Contains(signal, needle) {
				return true
			}
		}
	}
	return false
}

// apiErrMessageContainsAny reports whether the normalized (lowercased) Message
// contains any of the given substrings.
func apiErrMessageContainsAny(apiErr *APIError, substrs ...string) bool {
	if apiErr == nil {
		return false
	}
	msg := strings.ToLower(apiErr.Message)
	for _, s := range substrs {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// apiErrMessageContains reports whether the normalized (lowercased) Message
// contains all of the given substrings (AND semantics).
func apiErrMessageContains(apiErr *APIError, substrs ...string) bool {
	if apiErr == nil {
		return false
	}
	msg := strings.ToLower(apiErr.Message)
	for _, s := range substrs {
		if !strings.Contains(msg, s) {
			return false
		}
	}
	return true
}

func apiErrorSignalEquals(apiErr *APIError, values ...string) bool {
	for _, signal := range apiErrorStructuredSignals(apiErr) {
		if slices.Contains(values, signal) {
			return true
		}
	}
	return false
}

// NoUsableKeysError indicates a provider has configured keys/credentials, but
// none of them are selectable because they were permanently disabled.
type NoUsableKeysError struct {
	Provider string
}

func (e *NoUsableKeysError) Error() string {
	if e == nil || e.Provider == "" {
		return "no usable API keys configured"
	}
	return fmt.Sprintf("no usable API keys configured for provider %q", e.Provider)
}

// AllKeysCoolingError indicates all API keys for a provider are in cooldown.
type AllKeysCoolingError struct {
	RetryAfter time.Duration
	// cause is the API failure behind the earliest key recovery in the pool,
	// so a cooling wait can surface its real cause in the error panel. It is
	// nil when that key's wait has no recorded failure behind it.
	cause *keyCooldownCause
}

func (e *AllKeysCoolingError) Error() string {
	return fmt.Sprintf("all API keys cooling down, retry after %s", e.RetryAfter)
}

// EmptyTruncationError indicates the model returned a truncated response with
// no content, no tool calls, and no thinking blocks (stop_reason == "length").
// This typically means the model is unable to produce output given the current
// context and should be treated as a model-level failure eligible for fallback.
type EmptyTruncationError struct{}

func (e *EmptyTruncationError) Error() string {
	return "model returned empty truncated response (stop_reason=length with no content or tool calls)"
}

// EmptyResponseError indicates the model completed successfully (HTTP 200 and a
// terminal stop reason) but produced no content, no tool calls, and no
// thinking blocks. This is treated as a key/model-level failure so routing can
// rotate keys and then advance through the remaining model-pool entries.
type EmptyResponseError struct{}

func (e *EmptyResponseError) Error() string {
	return "model returned empty response (stop_reason=stop with no content or tool calls)"
}

// InterruptedResponseError indicates the model streamed a partial response
// that ended interrupted (a mid-stream provider error event or a truncated
// transport stream with body text already delivered). The response is a failed
// attempt, but its text is never thrown away: the partial stays on screen, the
// error is escalated to the caller, and the caller saves the partial reply and
// resumes it with a continuation prompt through the normal key/fallback
// rotation. Continuation is not capped by a round count: the credential that
// truncated is put on a transport cooldown before the error is escalated, so
// repeated interruptions rotate keys and fallback models and wait out cooldowns
// instead of restarting back-to-back, and the loop ends when the reply
// completes, an interruption fails to stream more visible text than the
// previous partial saved this turn, the turn is cancelled
// or goes stale, or a non-resumable error ends the turn. An attempt that
// streamed no body text — reasoning only, or a tool preview — keeps the old
// silent retry instead of escalating.
type InterruptedResponseError struct {
	StopReason string
}

func (e *InterruptedResponseError) Error() string {
	return "model response interrupted (partial output retained, resuming)"
}

// ReplayEvidenceEchoError means the model repeated a request-only historical
// tool envelope instead of continuing the active task.
type ReplayEvidenceEchoError struct{}

func (e *ReplayEvidenceEchoError) Error() string {
	return "model repeated internal replay evidence instead of continuing the task"
}

// ContextLengthExceededError indicates the LLM provider rejected the request
// because the input context exceeds the model's maximum context window. This
// is distinct from other 400 errors: it signals that compaction or truncation
// is needed rather than a request formatting issue.
type ContextLengthExceededError struct {
	ProviderMessage string
}

func (e *ContextLengthExceededError) Error() string {
	return fmt.Sprintf("context length exceeded: %s", e.ProviderMessage)
}

// AllAttemptedCandidatesContextLengthExceededError indicates every provider/model target
// that was actually attempted in the current model-pool pass rejected the
// request as oversized. This is the signal callers may use for context
// compaction recovery; a lone context-length last error after mixed failures is
// not sufficient.
type AllAttemptedCandidatesContextLengthExceededError struct {
	Inner error
}

func (e *AllAttemptedCandidatesContextLengthExceededError) Error() string {
	if e == nil || e.Inner == nil {
		return "all attempted candidate models exceeded the current context"
	}
	return fmt.Sprintf("all attempted candidate models exceeded the current context: %v", e.Inner)
}

func (e *AllAttemptedCandidatesContextLengthExceededError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Inner
}

// IsAllAttemptedCandidatesContextLengthExceeded reports whether err is the precise
// model-pool exhaustion signal used for oversize-driven compaction recovery.
func IsAllAttemptedCandidatesContextLengthExceeded(err error) bool {
	_, ok := errors.AsType[*AllAttemptedCandidatesContextLengthExceededError](err)
	return ok
}

// IsUpstreamStreamFailure reports whether err is a provider SSE error event
// that explicitly identifies an upstream/gateway-side stream interruption (such as
// "Upstream response stream was interrupted"). Surface it as an upstream-side
// outage; retrying the same key or probing replay compatibility cannot fix it,
// retry later or switch models instead.

func IsUpstreamStreamFailure(err error) bool {
	apiErr, ok := errors.AsType[*APIError](err)
	return ok && hasUpstreamFailureSignal(apiErr)
}

// IsPreservableStreamInterruption is the exported form of isInterruptedStreamError:
// it reports whether err ended a stream that may carry already-streamed
// assistant text worth preserving (an interrupted partial response, a
// truncated/closed transport, a chunk/read timeout, or a timeout-like
// failure). The agent uses it to decide whether the turn's accumulated partial
// text should be saved to history and resumed with a visible continuation
// prompt instead of being discarded. Request-shape rejections (bad request,
// context length, replay rejections) are excluded because they carry no usable
// partial output.
func IsPreservableStreamInterruption(err error) bool {
	return isInterruptedStreamError(err)
}

// isReasoningReplayRejection reports whether err is a request rejection caused
// by replaying reasoning/tool trajectory items the backend refuses to accept
// (for example a function_call item missing its paired reasoning item, or an
// encrypted reasoning payload it cannot decrypt). These rejections indicate
// the request payload shape, not key or provider health, so the caller can
// retry the same target with a stricter normalization instead of rotating
// keys or falling back. The match is deliberately narrow: generic 400s must
// not trigger a degradation retry.
func isReasoningReplayRejection(err error) bool {
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr == nil {
		return false
	}
	// Replay rejections surface as HTTP 400/422 responses or as stream events
	// that carry no HTTP status at all. A stream event that does carry a
	// status (WebSocket transports preserve theirs) is classified by that
	// status like any HTTP response: a 5xx/429 whose text happens to mention
	// reasoning must not be treated as an explicit replay rejection.
	if apiErr.StatusCode != 400 && apiErr.StatusCode != 422 &&
		!(apiErr.isStreamEvent() && apiErr.StatusCode == 0) {
		return false
	}
	// OpenAI-compatible chat gateways and Anthropic Messages reject a
	// provider-native reasoning block when it is omitted from the follow-up
	// request. Require both the field and rejection semantics rather than
	// treating every "reasoning" 400 as replay-related: unrelated
	// parameter/schema errors must not cause an extra billable retry.
	if apiErrMessageContainsAny(apiErr, "reasoning_content", "reasoning_text", "content[].thinking") &&
		apiErrMessageContainsAny(apiErr, "must be passed back", "missing", "required", "invalid") {
		return true
	}
	// Anthropic binds a replayed thinking block to the conversation prefix that
	// produced it, so a history rewrite (context compaction, restore
	// normalization) rejects an intact block as an invalid signature "bound to
	// a different conversation". The message names the thinking block, not
	// reasoning_content, and the strict replay level answers it by dropping the
	// thinking blocks and textifying the completed tool round.
	if apiErrMessageContains(apiErr, "thinking", "signature") &&
		apiErrMessageContainsAny(apiErr, "invalid", "must be passed back", "bound to a different conversation", "cannot be modified", "prefix_mismatch") {
		return true
	}
	if apiErrMessageContainsAny(apiErr, "thinking block cannot be modified", "thinking blocks cannot be modified", "block_binding") {
		return true
	}
	// Gemini commonly reports the signature problem as a structured
	// INVALID_ARGUMENT/failed-precondition signal with provider-specific text.
	// Require both a thought-signature marker and rejection semantics so generic
	// INVALID_ARGUMENT errors do not enter the replay ladder.
	if apiErrMessageContainsAny(apiErr, "thought_signature", "thoughtsignature", "thought signature") &&
		apiErrMessageContainsAny(apiErr, "missing", "required", "invalid", "validation", "must be passed back") {
		return true
	}
	return apiErrMessageContainsAny(apiErr,
		"required 'reasoning' item",
		"without its required reasoning",
		"reasoning input items",
		"item of type 'reasoning'",
		"encrypted_content",
		"encrypted content",
	)
}

// isAmbiguousReplayRecoveryCandidate reports whether a request-scoped replay
// probe may help recover an otherwise unclassified provider failure. It does
// not diagnose replay incompatibility and callers must not persist a degraded
// replay level based on this result alone.
func isAmbiguousReplayRecoveryCandidate(err error, provider *ProviderConfig, report modelcompat.NormalizeReport) bool {
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr == nil || report.ReplaySensitiveItems == 0 {
		return false
	}
	if apiErr.StatusCode == 400 && hasResponsesClientContractSignal(apiErr) {
		return false
	}
	if hasServerRequestShapeRejection(apiErr) || hasTransientProviderCapacitySignal(apiErr) {
		return false
	}
	if hasUpstreamFailureSignal(apiErr) {
		return false
	}
	if isReasoningReplayRejection(apiErr) || classifyContextLengthExceeded(apiErr) {
		return false
	}
	// A terminal structural 400 (invalid assistant message, invalid tool
	// schema, thinking-mode flags) describes a defect of the request itself,
	// which a degraded replay cannot repair. That holds on every transport, so
	// it is decided before the stream-event branch: an error delivered inside
	// the stream carries no status code but the same verdict.
	if hasTerminalStructural400Signal(apiErr) {
		return false
	}
	if apiErr.isStreamEvent() {
		return true
	}
	trusted := provider != nil && providerTrustsHTTP400(provider)
	if trusted {
		// Official gateways are the source of truth for a structured 400:
		// the failure is explained by the provider's own code/type/param or
		// terminal message fields, so a replay probe would only add a wasted
		// attempt.
		return false
	}
	// Compatible relays generate their own 400 wrappers, so an explicit
	// request/param wrapper (code/type/param, missing or unsupported
	// parameter) does not prove the request shape is wrong: it often masks an
	// upstream trajectory-replay rejection — for example an encrypted
	// reasoning item that cannot be replayed outside the degraded context
	// that produced it. Allow the request-local probe then so a
	// poisoned reasoning/trajectory item still recovers instead of failing
	// the whole turn. Terminal structural 400s were already ruled out above.
	return apiErr.StatusCode == 400 && provider != nil
}

// hasUpstreamFailureSignal reports whether a provider SSE error event
// explicitly identifies an upstream/gateway-side failure (as opposed to a
// request-shape or per-key problem). These are deterministic: the upstream
// already exhausted its own retries before emitting the event, so same-key
// retries or replay-compat probes keep failing identically. Only SSE
// stream events (Origin APIErrorOriginSSEEvent) are matched — WebSocket
// events keep their own classification (Codex status-less WS errors stay
// retryable), and HTTP statuses (which may also mention "upstream") keep
// their ordinary status-driven classification, so a parameter-scoped
// message such as "HTTP 400 - upstream failed" is never an upstream
// outage.

func hasUpstreamFailureSignal(apiErr *APIError) bool {
	if apiErr == nil || apiErr.Origin != APIErrorOriginSSEEvent {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(apiErr.Code)) {
	case "upstream_connection_error", "upstream_failed", "upstream_error":
		return true
	}
	switch strings.ToLower(strings.TrimSpace(apiErr.Message)) {
	case "upstream", "upstream failed", "upstream error", "upstream connection error",
		"upstream stream was interrupted", "upstream response stream was interrupted":
		return true
	}
	return false
}

func hasTransientProviderCapacitySignal(apiErr *APIError) bool {
	if apiErr == nil {
		return false
	}
	if apiErrorSignalContains(apiErr,
		"overloaded",
		"temporarily_unavailable",
		"server_busy",
		"service_unavailable",
		"concurrency_limit",
		"too_many_requests",
		"rate_limit",
		"resource_exhausted",
	) {
		return true
	}
	return apiErrMessageContainsAny(apiErr,
		"overloaded",
		"try again later",
		"temporarily unavailable",
		"server busy",
		"service unavailable",
		"concurrency limit",
		"too many concurrent requests",
		"too many requests",
		"rate limit",
		"resource exhausted",
	)
}

// IsContextLengthExceeded reports whether err indicates the input context
// exceeds the model's maximum context window. This is a strict classification
// that matches provider-specific error codes/messages; ordinary 400 errors
// must NOT be classified as oversize to avoid infinite retry loops.
func IsContextLengthExceeded(err error) bool {
	if _, ok := errors.AsType[*RequestInputBudgetError](err); ok {
		return true
	}
	if IsAllAttemptedCandidatesContextLengthExceeded(err) {
		return true
	}
	if _, ok := errors.AsType[*ContextLengthExceededError](err); ok {
		return true
	}
	// Also check APIError for provider-specific signals
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr == nil {
		return false
	}
	return classifyContextLengthExceeded(apiErr)
}

// classifyContextLengthExceeded checks APIError status code and message for
// oversize signals from various providers.
func classifyContextLengthExceeded(apiErr *APIError) bool {
	if apiErrorSignalEquals(apiErr, "context_length_exceeded", "context_window_exceeded", "input_too_long") {
		return true
	}

	switch apiErr.StatusCode {
	case 400:
		return apiErrMessageContainsAny(apiErr,
			"context_length_exceeded",
			"maximum context length",
			"exceeds the context window",
			"input is too long",
			"prompt is too long",
		) || apiErrMessageContains(apiErr, "too many tokens", "context")
	case 413:
		// HTTP 413 Payload Too Large — some proxies/gateways use this for context
		return true
	}

	return false
}

// shouldFallback determines whether the error warrants falling back to an
// alternative model once the current model's keys are exhausted.
// Ordering vs key rotation is implemented in client.completeStreamWithRetry
// (for example: invisible timeouts skip the current provider, while visible
// stream timeouts retry on the same key).
func shouldFallback(err error) bool {
	if IsContextLengthExceeded(err) {
		return true
	}

	// NoUsableKeysError: configured credentials exist but every key is permanently disabled.
	if _, ok := errors.AsType[*NoUsableKeysError](err); ok {
		return true
	}

	// AllKeysCoolingError: all keys for the current provider are cooling → fallback.
	if _, ok := errors.AsType[*AllKeysCoolingError](err); ok {
		return true
	}

	// EmptyTruncationError: model produced nothing despite a length stop → fallback.
	if _, ok := errors.AsType[*EmptyTruncationError](err); ok {
		return true
	}
	// EmptyResponseError: completed stream but semantically empty output → fallback.
	if _, ok := errors.AsType[*EmptyResponseError](err); ok {
		return true
	}

	// Network timeouts: always eligible to try another model. Exact routing
	// order (skip-provider vs same-key visible retry) is decided in client.go.
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return true
	}
	if isProviderUnreachable(err) {
		return true
	}

	// Classify by HTTP status code.
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok {
		return false
	}
	if isStructuredHTTPRequestError(apiErr) {
		return true
	}
	// A provider-stream upstream failure (upstream_connection_error /
	// "upstream stream was interrupted") is deterministic and provider-wide:
	// eligible to try another configured model without same-target retries.
	if apiErr.isStreamEvent() && hasUpstreamFailureSignal(apiErr) {
		return true
	}

	switch apiErr.StatusCode {
	case 402:
		return true // Payment/quota exhausted → fallback
	case 429:
		return true // Rate limited → fallback
	case 529:
		return true // Overloaded → fallback
	case 413:
		return true // Context too long → fallback (different model may have different limits)
	case 401:
		return true // Invalid key → all keys may be invalid, try fallback model
	case 403:
		return true // Key permission denied → try fallback model
	case 400:
		// Provider-aware official-vs-compatible handling happens in the retry
		// loop. At the pure status-code layer, keep 400 fallback-eligible so
		// explicit request-shape/provider-protocol errors can still advance to
		// another configured model when appropriate.
		return true
	default:
		return apiErr.StatusCode >= 500 // Other 5xx → fallback
	}
}

// isProviderUnreachable reports whether err is a connection-level failure
// (dial timeout, connection refused, DNS resolution failure, etc.) indicating
// the entire provider host is unreachable. All models on that provider should
// be skipped.
func isProviderUnreachable(err error) bool {
	if opErr, ok := errors.AsType[*net.OpError](err); ok {
		return opErr.Op == "dial" || opErr.Op == "connect"
	}
	return false
}

// isConnectPhaseFailure reports whether err failed before the request reached
// the server: DNS resolution, TCP dial, or TLS certificate verification. Such
// an attempt carries no server feedback, so it is paced by the connect-failure
// ladder instead of the provider's backoff setting; a DNS failure in
// particular can be transient (an outage, a captive portal), which is why the
// ladder retries instead of classifying the failure as permanent.
func isConnectPhaseFailure(err error) bool {
	if isProviderUnreachable(err) {
		return true
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return true
	}
	_, ok := errors.AsType[*tls.CertificateVerificationError](err)
	return ok
}

func errorChainContainsAll(err error, parts ...string) bool {
	for e := err; e != nil; e = errors.Unwrap(e) {
		msg := strings.ToLower(e.Error())
		matched := true
		for _, part := range parts {
			if !strings.Contains(msg, strings.ToLower(part)) {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

// isInterruptedStreamError reports whether err ended a stream that was already
// producing valid output: a provider error event mid-stream, a truncated or
// closed transport, a chunk/read timeout, or an interrupted partial response.
// Text already streamed for these failures is genuine model output, so the
// retry keeps it on screen instead of asking the UI to discard it. Request-shape
// rejections (context length, bad request, replay rejections) are excluded:
// they carry no usable partial output.
func isInterruptedStreamError(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := errors.AsType[*InterruptedResponseError](err); ok {
		return true
	}
	if _, unknown := errors.AsType[*codexWSOutcomeUnknownError](err); unknown {
		return true
	}
	if IsContextLengthExceeded(err) || isReasoningReplayRejection(err) {
		return false
	}
	if apiErr, ok := errors.AsType[*APIError](err); ok {
		// Only in-band stream error events describe an interruption; HTTP
		// status failures and explicit request defects are not resumable.
		return apiErr.isStreamEvent() && !hasServerRequestShapeRejection(apiErr)
	}
	if _, ok := errors.AsType[*ChunkTimeoutError](err); ok {
		return true
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return true
	}
	return isTimeoutLikeError(err)
}

func isTimeoutLikeError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return true
	}
	return errorChainContainsAll(err, "timeout")
}

func isRequestTimeoutError(err error) bool {
	if isTimeoutLikeError(err) {
		return true
	}
	apiErr, ok := errors.AsType[*APIError](err)
	return ok && apiErr != nil &&
		(apiErr.StatusCode == http.StatusRequestTimeout || apiErr.StatusCode == http.StatusGatewayTimeout)
}

// isConnectionEstablishmentTimeout reports a net.Error timeout while the client
// is still establishing connectivity (TCP dial/connect, or TLS handshake).
// All keys for this provider hit the same endpoint, so remaining keys should
// be skipped and the model pool should advance to another provider if possible.
func isConnectionEstablishmentTimeout(err error) bool {
	if !isTimeoutLikeError(err) {
		return false
	}
	if isProviderUnreachable(err) {
		return true
	}
	return errorChainContainsAll(err, "tls", "handshake")
}

// skipRemainingModelsOnProvider reports whether the error means this provider's
// endpoint or credential pool is unusable for every key (not a per-credential issue).
func skipRemainingModelsOnProvider(err error) bool {
	if isProviderUnreachable(err) {
		return true
	}
	if isConnectionEstablishmentTimeout(err) {
		return true
	}
	_, ok := errors.AsType[*NoUsableKeysError](err)
	return ok
}

const (
	providerSkipReasonNoUsableKeys               = "no_usable_keys"
	providerSkipReasonConnectionEstablishment    = "connection_establishment_timeout"
	providerSkipReasonProviderUnreachable        = "provider_unreachable"
	providerSkipReasonTimeoutBeforeVisibleOutput = "timeout_before_visible_output"
	providerSkipReasonGeneric                    = "provider_skipped"
)

func providerSkipReason(err error) string {
	if _, ok := errors.AsType[*NoUsableKeysError](err); ok {
		return providerSkipReasonNoUsableKeys
	}
	if isConnectionEstablishmentTimeout(err) {
		return providerSkipReasonConnectionEstablishment
	}
	if isProviderUnreachable(err) {
		return providerSkipReasonProviderUnreachable
	}
	if isTimeoutLikeError(err) {
		return providerSkipReasonTimeoutBeforeVisibleOutput
	}
	return providerSkipReasonGeneric
}

// isRetriable determines whether the error can be retried on the same model
// by selecting another key. Timeouts are excluded from this path: invisible
// timeouts advance to the next provider/model, while visible stream timeouts
// are handled by the caller's same-key retry path. client.completeStreamWithRetry
// may still treat some errors as key-retriable even when isRetriable is false
// (currently 401/403).

func isRetriable(err error) bool {
	if _, ok := errors.AsType[*nonRetriableError](err); ok {
		return false
	}
	// Context length exceeded is a model/context-size signal, not a key-health or
	// transient stream failure. The current round may still try other models.
	if IsContextLengthExceeded(err) {
		return false
	}
	// User/system cancellation (e.g. Ctrl+C → turn cancel): never rotate keys or rounds.
	if errors.Is(err, context.Canceled) {
		return false
	}
	// Timeouts do not rotate keys through this generic retriable path. Higher-level
	// retry routing skips the provider for pre-visible timeouts and retries the
	// same key after visible stream interruptions.
	if isTimeoutLikeError(err) {
		return false
	}
	// Connection-level errors (dial, DNS, etc.): not retriable, skip the provider.
	if isProviderUnreachable(err) {
		return false
	}
	// Other network errors (connection reset, EOF, etc.) are retriable with a different key.
	if _, ok := errors.AsType[*net.OpError](err); ok {
		return true
	}

	apiErr, ok := errors.AsType[*APIError](err)
	if !ok {
		return true // Unknown errors default to retriable.
	}
	// A status-less provider-stream error event with an explicit upstream failure
	// signal (upstream_connection_error / "upstream stream was interrupted") is
	// a deterministic upstream-side failure: the upstream already exhausted its
	// own retries before emitting the event, so retrying the same key or probing
	// replay compatibility keeps failing identically.
	if apiErr.isStreamEvent() && hasUpstreamFailureSignal(apiErr) {
		return false
	}

	// HTTP server failures normally describe a transient upstream condition
	// even when a compatible gateway reuses an invalid_request_error type or
	// code in the response body. A specific structured request-shape signal
	// takes precedence over generic capacity wording: rotating credentials
	// cannot repair the request.
	if apiErr.StatusCode >= 500 && apiErr.StatusCode < 600 {
		if hasServerRequestShapeRejection(apiErr) || hasStrongRequestShapeTextSignal(apiErr) {
			return false
		}
		if apiErrorSignalContains(apiErr, "invalid_request") &&
			!hasTransientProviderCapacitySignal(apiErr) &&
			!apiErrMessageContainsAny(apiErr, "try again later", "temporarily", "capacity", "overload", "busy") {
			return false
		}
		return true
	}

	// 401/403 are always per-key; try next key regardless of message (e.g. "plan not supported").
	switch apiErr.StatusCode {
	case 401:
		return true // Invalid key → cooldown this key and retry with next key
	case 403:
		return true // Key permission denied or plan not supported → cooldown and try next key
	}

	// Request/parameter errors: never retry (wrong body, missing param, etc.).
	// HTTP 400 provider-specific official-vs-compatible handling is enforced by
	// the caller, because APIError alone does not know which transport semantics
	// the provider promises.
	if isRequestOrParamError(apiErr) {
		return false
	}
	// A stream event is not an HTTP client error. Without an explicit request,
	// auth, context, or replay signal, keep it retryable instead of interpreting
	// a missing/guessed status as a terminal 4xx.
	if apiErr.isStreamEvent() {
		return true
	}

	switch apiErr.StatusCode {
	case 402, 429, 529:
		return true // Payment/quota exhausted / Rate limited / Overloaded → retry (respect Retry-After)
	default:
		return false // 4xx etc. are not retriable
	}
}

// isConcurrentRequestLimit429 reports whether err is a 429 caused by provider-
// side request concurrency limits rather than an explicit quota/reset window.
// These errors are transient capacity gates and should continue round retries
// beyond the ordinary default-attempt cap.
func isConcurrentRequestLimit429(err error) bool {
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr == nil || apiErr.StatusCode != 429 {
		return false
	}
	return apiErrMessageContainsAny(apiErr, "too many concurrent requests", "concurrent requests for this model") ||
		apiErrMessageContains(apiErr, "concurrent", "requests", "model")
}

// isRequestOrParamError reports request/parameter failures that are not useful
// to retry with another key. For non-official/compatible APIs, HTTP 400 is not
// trusted as a request-shape signal by itself because many gateways collapse
// upstream overload/rate-limit/provider failures into 400. Therefore a 400 only
// classifies here when there is an explicit request/parameter signal in the
// structured code/type fields or in a small set of strong free-text markers.
// Official APIs keep their stricter "400 is terminal" behavior in the caller's
// provider-aware checks. For non-400 statuses, only explicit structured
// request/parameter code/type signals classify; request-shaped free text alone
// stays retriable.
func isRequestOrParamError(apiErr *APIError) bool {
	if apiErr == nil {
		return false
	}
	if apiErr.StatusCode == 400 {
		return hasExplicitRequestOrParamSignal(apiErr)
	}
	return apiErrorSignalContains(apiErr, "invalid_request") || hasStructuredRequestShapeSignal(apiErr)
}

func isStructuredHTTPRequestError(apiErr *APIError) bool {
	if apiErr == nil || apiErr.Origin != APIErrorOriginHTTPResponse || IsContextLengthExceeded(apiErr) {
		return false
	}
	if apiErr.StatusCode != 0 && (apiErr.StatusCode < 200 || apiErr.StatusCode >= 300) {
		return false
	}
	if hasTransientProviderCapacitySignal(apiErr) ||
		apiErrMessageContainsAny(apiErr, "try again later", "temporarily", "capacity", "overload", "busy") {
		return false
	}
	return isRequestOrParamError(apiErr)
}

func hasStructuredRequestShapeSignal(apiErr *APIError) bool {
	return apiErrorSignalContains(apiErr,
		"invalid_parameter",
		"invalid_argument",
		"missing_required_parameter",
		invalidResponsesRequestCode,
	)
}

func hasServerRequestShapeRejection(apiErr *APIError) bool {
	return apiErr.StatusCode >= 500 && apiErr.StatusCode < 600 && hasStructuredRequestShapeSignal(apiErr)
}

func hasStrongRequestShapeTextSignal(apiErr *APIError) bool {
	return apiErrMessageContainsAny(apiErr,
		"missing required parameter",
		"unsupported parameter",
		"unknown field",
		"invalid parameter",
		"invalid argument",
		// Strict Gemini backends reject malformed tool declarations before generation.
		"property is not defined",
		"only allowed for object type",
		"schema didn't specify the schema type field",
	)
}

func hasExplicitRequestOrParamSignal(apiErr *APIError) bool {
	if apiErr == nil {
		return false
	}
	if confirmedCodexUsageLimitError(apiErr) ||
		classifyContextLengthExceeded(apiErr) ||
		isCodexWSChainStateMismatch(apiErr) {
		return false
	}
	if apiErrorSignalContains(apiErr, "invalid_request") ||
		hasStructuredRequestShapeSignal(apiErr) ||
		apiErrMessageContainsAny(apiErr, invalidCodexRequestMessage) ||
		hasStrongRequestShapeTextSignal(apiErr) {
		return true
	}
	return false
}

func hasTerminalNonRetriable400Signal(apiErr *APIError) bool {
	if hasExplicitRequestOrParamSignal(apiErr) {
		return true
	}
	return hasTerminalStructural400Signal(apiErr)
}

// hasTerminalStructural400Signal reports a 400 that describes a defect of the
// request itself that a degraded replay cannot repair: an invalid assistant
// message or tool schema, or a thinking-mode flag requirement. Unlike the
// explicit request/param wrapper (which a relay generates itself), these
// describe the transcript or conversion, so they stay terminal even on
// compatible relays — replaying without reasoning items cannot fix a
// genuinely malformed request.
func hasTerminalStructural400Signal(apiErr *APIError) bool {
	if apiErr == nil {
		return false
	}
	return apiErrMessageContainsAny(apiErr,
		"invalid assistant message",
		"invalid tool schema",
		"reasoning_content",
		"reasoning_text",
		"content[].thinking",
		"must be set to true",
		"must be set to false",
	)
}

// isTerminalModelPoolFailureForProvider reports errors that should stop after
// the current model pool (current cursor-head entry + all remaining configured
// entries) is exhausted, rather than continuing full retry rounds forever.
//
// HTTP 400 is treated as terminal for official APIs (where the request shape
// is the source of truth) and for explicit request/parameter/model-
// incompatible gateway responses (where retrying will keep failing the same
// way). Other non-official 400s remain retryable across pool passes because
// compatible gateways often mis-map upstream overload/rate-limit/provider
// failures to 400. A 5xx needs an explicit request-shape code or type to
// stop the pool; generic gateway wrappers can still describe transient failures.
//
// 404/405/410/414/415 exhaust the affected target regardless of provider:
// they are endpoint failures, not a reason to stop retrying other targets. 422
// follows the 400 discipline (official/trusted or explicit terminal signal):
// request-shape validation is deterministic, but aggregating gateways have
// been known to collapse upstream failures into generic 4xx bodies.
func isTerminalModelPoolFailureForProvider(provider *ProviderConfig, err error) bool {
	if _, ok := errors.AsType[*nonRetriableError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*ReplayEvidenceEchoError](err); ok {
		return true
	}
	if IsContextLengthExceeded(err) {
		return true
	}
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr == nil {
		return false
	}
	if isStructuredHTTPRequestError(apiErr) {
		return true
	}
	switch apiErr.StatusCode {
	case 404, 405, 410, 414, 415:
		return true
	case 400, 422:
		return providerTrustsHTTP400(provider) || hasTerminalNonRetriable400Signal(apiErr)
	default:
		return hasServerRequestShapeRejection(apiErr)
	}
}
