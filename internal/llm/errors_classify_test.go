package llm

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/url"
	"syscall"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/modelcompat"
)

func TestIsRetriable5xxRotatesKeysBeforeFallback(t *testing.T) {
	t.Parallel()
	// Regression: 522 was missing from the explicit list → isRetriable false →
	// completeStreamWithRetry jumped to the next model without trying other keys.
	for _, code := range []int{500, 501, 502, 503, 504, 522, 523, 529} {
		if !isRetriable(&APIError{StatusCode: code, Message: "upstream"}) {
			t.Fatalf("status %d: expected retriable (try next key)", code)
		}
		if !shouldFallback(&APIError{StatusCode: code, Message: "upstream"}) {
			t.Fatalf("status %d: expected fallback-eligible after keys exhausted", code)
		}
	}
}

func TestIsRetriable5xxWinsOverRequestErrorBody(t *testing.T) {
	t.Parallel()
	for _, code := range []int{500, 502, 503, 504, 529} {
		err := &APIError{
			StatusCode: code,
			Code:       "model_not_found",
			Type:       "invalid_request_error",
			Message:    "Request body buffering capacity is exhausted; retry later",
			RetryAfter: time.Second,
		}
		if !isRetriable(err) {
			t.Fatalf("status %d with transient server error body should be retriable", code)
		}
		if got := serverDirectedRetryCooldown(testProviderConfig("sample", "model"), err); got != time.Second {
			t.Fatalf("status %d Retry-After cooldown = %v, want 1s", code, got)
		}
	}
}

func TestStructuredHTTP2xxRequestClassificationPreservesCapacitySignals(t *testing.T) {
	t.Parallel()
	requestError := &APIError{
		Origin:  APIErrorOriginHTTPResponse,
		Type:    "invalid_request_error",
		Code:    "invalid_request_error",
		Message: "unknown field",
	}
	if !isStructuredHTTPRequestError(requestError) {
		t.Fatal("structured HTTP response request error should be terminal")
	}

	for _, apiErr := range []*APIError{
		{
			Origin:  APIErrorOriginHTTPResponse,
			Type:    "invalid_request_error",
			Message: "Request body buffering capacity is exhausted; retry later",
		},
		{
			StatusCode: 429,
			Origin:     APIErrorOriginHTTPResponse,
			Type:       "invalid_request_error",
			Message:    "unknown field",
		},
		{
			Origin: APIErrorOriginSSEEvent,
			Type:   "invalid_request_error",
			Code:   "invalid_request_error",
		},
	} {
		if isStructuredHTTPRequestError(apiErr) {
			t.Fatalf("API error %#v should not be reclassified as an HTTP 2xx request defect", apiErr)
		}
	}
}

func TestIsRetriable5xxRequestShapeErrorIsTerminal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  *APIError
	}{
		{
			name: "structured missing parameter code",
			err: &APIError{
				StatusCode: 503,
				Code:       "missing_required_parameter",
				Message:    "missing required parameter: capacity",
			},
		},
		{
			name: "missing parameter text beats generic capacity",
			err: &APIError{
				StatusCode: 503,
				Type:       "invalid_request_error",
				Message:    "missing required parameter: capacity",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if isRetriable(tc.err) {
				t.Fatalf("request-shape 5xx should not rotate keys: %v", tc.err)
			}
		})
	}
}

func TestIsRetriable4xxNotRetriableExceptAuth(t *testing.T) {
	t.Parallel()
	if isRetriable(&APIError{StatusCode: 400, Message: "bad"}) {
		t.Fatal("400 should not be retriable at the status-only classification layer")
	}
	if isRetriable(&APIError{StatusCode: 413, Message: "too large"}) {
		t.Fatal("413 should not be retriable")
	}
	if !isRetriable(&APIError{StatusCode: 401, Message: "auth"}) {
		t.Fatal("401 should be retriable (next key)")
	}
	if !isRetriable(&APIError{StatusCode: 402, Message: "quota exhausted"}) {
		t.Fatal("402 quota exhaustion should be retriable (next key)")
	}
	if !shouldFallback(&APIError{StatusCode: 402, Message: "quota exhausted"}) {
		t.Fatal("402 quota exhaustion should be fallback-eligible")
	}
}

func TestGlobalQuota403IsFallbackEligible(t *testing.T) {
	t.Parallel()
	err := &APIError{
		StatusCode: 403,
		Code:       "global_fixed_window_quota_exhausted",
		Message:    "provider quota exhausted",
	}
	if !isGlobalQuotaExhausted(err) {
		t.Fatal("global quota 403 should be recognized")
	}
	if !shouldFallback(err) || !isRetriable(err) {
		t.Fatal("global quota 403 should rotate keys and try fallback")
	}
	if got := classifyFallbackReason(err); got != "global_quota_exhausted" {
		t.Fatalf("fallback reason = %q, want global_quota_exhausted", got)
	}
}

func TestIsConcurrentRequestLimit429(t *testing.T) {
	t.Parallel()
	if !isConcurrentRequestLimit429(&APIError{StatusCode: 429, Message: `{"error":"Too many concurrent requests for this model"}`}) {
		t.Fatal("concurrent-request 429 should be recognized")
	}
	if isConcurrentRequestLimit429(&APIError{StatusCode: 429, Message: "daily quota exceeded"}) {
		t.Fatal("quota-style 429 should not be treated as concurrent-request throttling")
	}
	if isConcurrentRequestLimit429(&APIError{StatusCode: 500, Message: "Too many concurrent requests for this model"}) {
		t.Fatal("non-429 errors should not be treated as concurrent-request throttling")
	}
}

func TestProviderSkipReason(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "no usable keys wins",
			err:  fmt.Errorf("wrapped: %w", &NoUsableKeysError{Provider: "demo"}),
			want: providerSkipReasonNoUsableKeys,
		},
		{
			name: "dial timeout is connection establishment",
			err:  &net.OpError{Op: "dial", Err: &net.DNSError{IsTimeout: true}},
			want: providerSkipReasonConnectionEstablishment,
		},
		{
			name: "tls handshake timeout is connection establishment",
			err:  fmt.Errorf("wrapped: %w", errors.New("TLS handshake timeout")),
			want: providerSkipReasonConnectionEstablishment,
		},
		{
			name: "connect failure is provider unreachable",
			err:  &net.OpError{Op: "connect", Err: errors.New("connection refused")},
			want: providerSkipReasonProviderUnreachable,
		},
		{
			name: "generic non-timeout error",
			err:  errors.New("boom"),
			want: providerSkipReasonGeneric,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := providerSkipReason(tt.err); got != tt.want {
				t.Fatalf("providerSkipReason(%T: %v) = %q, want %q", tt.err, tt.err, got, tt.want)
			}
		})
	}
}

func TestChunkTimeoutDoesNotSkipSiblingModelsOnProvider(t *testing.T) {
	t.Parallel()
	if skipRemainingModelsOnProvider(&ChunkTimeoutError{d: time.Second}) {
		t.Fatal("chunk timeout should advance to sibling model targets")
	}
}

func TestShouldContinueRetryKeepsRetryingConcurrent429AfterDefaultCap(t *testing.T) {
	t.Parallel()
	concurrentErr := &APIError{StatusCode: 429, Message: `{"error":"Too many concurrent requests for this model"}`}
	if !shouldContinueRetryMode(DefaultStreamRetryRounds, DefaultStreamRetryRounds, concurrentErr, false) {
		t.Fatal("concurrent-request 429 should continue retrying past the default cap")
	}
	quotaErr := &APIError{StatusCode: 429, Message: "daily quota exceeded"}
	if shouldContinueRetryMode(DefaultStreamRetryRounds, DefaultStreamRetryRounds, quotaErr, false) {
		t.Fatal("ordinary 429 should still stop at the default retry cap")
	}
}

func TestIsRetriableRequestShapeMessageNotRetriableEvenOn5xx(t *testing.T) {
	t.Parallel()
	err := &APIError{StatusCode: 500, Type: "invalid_request_error", Message: "bad field"}
	if isRetriable(err) {
		t.Fatal("request-shaped 5xx type should not be retriable")
	}
}

func TestIsRetriableRequestShapeMessageAloneDoesNotClassify(t *testing.T) {
	t.Parallel()
	err := &APIError{StatusCode: 500, Message: "invalid_request_error: bad field"}
	if !isRetriable(err) {
		t.Fatal("request-shaped text without structured code/type should remain retriable")
	}
}

func TestShouldFallback400ModelIncompatible(t *testing.T) {
	t.Parallel()
	err := &APIError{StatusCode: 400, Message: `{"detail":"Store must be set to false"}`}
	if !shouldFallback(err) {
		t.Fatal("model-incompatible 400 should be fallback-eligible")
	}
	if isRetriable(err) {
		t.Fatal("model-incompatible 400 should not rotate keys on same model globally")
	}
}

func TestShouldFallback400CodexRequiresStreaming(t *testing.T) {
	t.Parallel()
	err := &APIError{StatusCode: 400, Message: `{"detail":"Stream must be set to true"}`}
	if !shouldFallback(err) {
		t.Fatal("codex stream-required 400 should be fallback-eligible")
	}
	if isRetriable(err) {
		t.Fatal("codex stream-required 400 should not rotate keys on same model globally")
	}
	if !isTerminalModelPoolFailureForProvider(nil, err) {
		t.Fatal("codex stream-required 400 should stop after model pool exhaustion by default")
	}
}

func TestShouldFallback400RequestShapeError(t *testing.T) {
	t.Parallel()
	err := &APIError{StatusCode: 400, Code: "invalid_request_error", Message: "missing required parameter: input"}
	if !shouldFallback(err) {
		t.Fatal("request-shape 400 should be fallback-eligible for another model")
	}
	if isRetriable(err) {
		t.Fatal("request-shape 400 should not rotate keys on same model globally")
	}
	if !isTerminalModelPoolFailureForProvider(nil, err) {
		t.Fatal("request-shape 400 should stop after model pool exhaustion by default")
	}
}

// A relay that validates the Responses client contract rejects the body before
// routing it anywhere, so the request never reaches a channel. The body is
// ours: rotating the API key on the same model can never change the verdict,
// and it used to burn every key in the pool and cool them all down.
func TestRelayResponsesContract400StopsKeyRotation(t *testing.T) {
	t.Parallel()
	cases := []*APIError{
		{StatusCode: 400, Code: invalidResponsesRequestCode, Message: "invalid codex request (request id: req-1)"},
		{StatusCode: 400, Type: "new_api_error", Message: "invalid codex request (request id: req-1)"},
	}
	for _, err := range cases {
		if !hasExplicitRequestOrParamSignal(err) {
			t.Fatalf("relay responses-contract 400 should classify as a request-shape error: %+v", err)
		}
		if !hasTerminalNonRetriable400Signal(err) {
			t.Fatalf("relay responses-contract 400 should stop instead of rotating keys: %+v", err)
		}
	}
}

func TestReasoningReplay400FallsBackToAnotherModel(t *testing.T) {
	t.Parallel()
	err := &APIError{StatusCode: 400, Message: "The `reasoning_content` in the thinking mode must be passed back to the API."}
	if !shouldFallback(err) {
		t.Fatal("reasoning replay 400 should be fallback-eligible for another model")
	}
	if isRetriable(err) {
		t.Fatal("reasoning replay 400 should not rotate keys on same model globally")
	}
	if !isTerminalModelPoolFailureForProvider(nil, err) {
		t.Fatal("reasoning replay 400 should stop after model pool exhaustion by default")
	}
}

func TestResponsesReasoningTextReplay400FallsBackToAnotherModel(t *testing.T) {
	t.Parallel()
	err := &APIError{StatusCode: 400, Message: "The request is invalid: The `reasoning_text` in the thinking mode must be passed back to the API.. Please check the request body, required fields, and request format."}
	if !isReasoningReplayRejection(err) {
		t.Fatal("responses reasoning_text 400 should be classified as a replay rejection")
	}
	if !shouldFallback(err) {
		t.Fatal("responses reasoning_text replay 400 should be fallback-eligible for another model")
	}
	if isRetriable(err) {
		t.Fatal("responses reasoning_text replay 400 should not rotate keys on same model globally")
	}
	if !isTerminalModelPoolFailureForProvider(nil, err) {
		t.Fatal("responses reasoning_text replay 400 should stop after model pool exhaustion by default")
	}
}

func TestAnthropicThinkingReplay400FallsBackToAnotherModel(t *testing.T) {
	t.Parallel()
	err := &APIError{StatusCode: 400, Message: "The `content[].thinking` in the thinking mode must be passed back to the API."}
	if !shouldFallback(err) {
		t.Fatal("anthropic thinking replay 400 should be fallback-eligible for another model")
	}
	if isRetriable(err) {
		t.Fatal("anthropic thinking replay 400 should not rotate keys on same model globally")
	}
	if !isTerminalModelPoolFailureForProvider(nil, err) {
		t.Fatal("anthropic thinking replay 400 should stop after model pool exhaustion by default")
	}
}

func TestAssistantMessageShape400FallsBackToAnotherModel(t *testing.T) {
	t.Parallel()
	err := &APIError{StatusCode: 400, Message: "Invalid assistant message: content or tool_calls must be set"}
	if !shouldFallback(err) {
		t.Fatal("assistant-message-shape 400 should be fallback-eligible for another model")
	}
	if isRetriable(err) {
		t.Fatal("assistant-message-shape 400 should not rotate keys on same model")
	}
	if !isTerminalModelPoolFailureForProvider(nil, err) {
		t.Fatal("assistant-message-shape 400 should stop after model pool exhaustion")
	}
}

func TestTerminalModelPoolFailureForProviderKeepsCompatible400Retryable(t *testing.T) {
	t.Parallel()
	compatible := NewProviderConfig("gateway", config.ProviderConfig{TrustHTTP400: new(false)}, nil)
	err := &APIError{StatusCode: 400, Message: "Concurrency limit exceeded for user, please retry later"}
	if isTerminalModelPoolFailureForProvider(compatible, err) {
		t.Fatal("compatible gateway 400 should not stop after model pool exhaustion")
	}
}

func TestAmbiguousReplayRecoveryCandidateRequiresUnclassifiedReplayExposure(t *testing.T) {
	t.Parallel()
	provider := NewProviderConfig("gateway", config.ProviderConfig{TrustHTTP400: new(false)}, nil)
	report := modelcompat.NormalizeReport{ReplaySensitiveItems: 1}
	for _, msg := range []string{
		"Our servers are currently overloaded. Please try again later.",
		"Concurrency limit exceeded for user, please retry later",
		"Service temporarily unavailable",
		"Rate limit exceeded",
	} {
		if isAmbiguousReplayRecoveryCandidate(&APIError{StatusCode: 400, Message: msg}, provider, report) {
			t.Fatalf("transient capacity error %q must not enter an ambiguous replay probe", msg)
		}
	}
	for _, apiErr := range []*APIError{
		{StatusCode: 400, Code: "resource_exhausted", Message: "bad request"},
		{StatusCode: 400, Type: "rate_limit_error", Message: "bad request"},
		{StatusCode: 400, Message: `{"error":{"code":"server_busy"},"message":"bad request"}`},
	} {
		if isAmbiguousReplayRecoveryCandidate(apiErr, provider, report) {
			t.Fatalf("structured transient capacity error %#v must not enter an ambiguous replay probe", apiErr)
		}
	}
	defect := &APIError{Origin: APIErrorOriginWebSocketEvent, StatusCode: 503, Code: "missing_required_parameter", Message: "request was rejected"}
	if isAmbiguousReplayRecoveryCandidate(defect, provider, report) {
		t.Fatal("explicit request-shape rejection must not enter an ambiguous replay probe")
	}
	if isInterruptedStreamError(defect) {
		t.Fatal("explicit request-shape rejection must not trigger stream continuation")
	}
	if !isAmbiguousReplayRecoveryCandidate(&APIError{StatusCode: 400, Message: "bad request"}, provider, report) {
		t.Fatal("diagnostic-free compatible-gateway 400 should allow request-scoped replay recovery")
	}
	if !isAmbiguousReplayRecoveryCandidate(&APIError{Origin: APIErrorOriginSSEEvent, Code: "future_unknown", Message: "failed"}, provider, report) {
		t.Fatal("unknown stream event should allow request-scoped replay recovery without a guessed HTTP status")
	}
	if isAmbiguousReplayRecoveryCandidate(&APIError{StatusCode: 400, Message: "bad request"}, provider, modelcompat.NormalizeReport{}) {
		t.Fatal("request without replay-sensitive items must not enter replay recovery")
	}
}

func TestAmbiguousReplayRecoveryCandidateProbesRelayWrappedParam400(t *testing.T) {
	t.Parallel()
	report := modelcompat.NormalizeReport{ReplaySensitiveItems: 1}
	relay := NewProviderConfig("gateway", config.ProviderConfig{TrustHTTP400: new(false)}, nil)
	official := NewProviderConfig("official", config.ProviderConfig{TrustHTTP400: new(true)}, nil)
	wrapped := &APIError{
		StatusCode: 400,
		Type:       "invalid_request_error",
		Code:       "invalid_value",
		Param:      "input",
		Message:    "bad response status code 400 (request id: req-0001)",
	}
	if !isAmbiguousReplayRecoveryCandidate(wrapped, relay, report) {
		t.Fatal("relay-wrapped param 400 with replay-sensitive input must allow a request-scoped replay probe: the code/type/param fields are relay-generated and do not explain a replay failure")
	}
	if isAmbiguousReplayRecoveryCandidate(wrapped, official, report) {
		t.Fatal("official provider's structured param 400 is explained by its own fields and must skip the probe")
	}
	if isAmbiguousReplayRecoveryCandidate(wrapped, relay, modelcompat.NormalizeReport{}) {
		t.Fatal("request without replay-sensitive items must not enter replay recovery even when relay-wrapped")
	}
}

func TestAmbiguousReplayRecoveryCandidateRelayStructural400StaysTerminal(t *testing.T) {
	t.Parallel()
	report := modelcompat.NormalizeReport{ReplaySensitiveItems: 1}
	relay := NewProviderConfig("gateway", config.ProviderConfig{TrustHTTP400: new(false)}, nil)
	official := NewProviderConfig("official", config.ProviderConfig{TrustHTTP400: new(true)}, nil)
	for _, msg := range []string{
		"Invalid assistant message: content or tool_calls must be set",
		"Invalid tool schema for function 'read'",
		"The `reasoning_content` in the thinking mode must be set to true",
	} {
		if isAmbiguousReplayRecoveryCandidate(&APIError{StatusCode: 400, Message: msg}, relay, report) {
			t.Fatalf("relay structural 400 %q describes the transcript/conversion itself and must not enter a replay probe", msg)
		}
		if isAmbiguousReplayRecoveryCandidate(&APIError{StatusCode: 400, Message: msg}, official, report) {
			t.Fatalf("official structural 400 %q must not enter a replay probe", msg)
		}
	}
}

func TestUpstreamFailureSignalStreamEventIsDeterministic(t *testing.T) {
	t.Parallel()
	provider := NewProviderConfig("gateway", config.ProviderConfig{TrustHTTP400: new(false)}, nil)
	report := modelcompat.NormalizeReport{ReplaySensitiveItems: 1}
	for _, apiErr := range []*APIError{
		{Origin: APIErrorOriginSSEEvent, Code: "upstream_connection_error", Message: "Upstream response stream was interrupted"},
		{Origin: APIErrorOriginSSEEvent, Code: "upstream_failed", Message: "stream failed"},
		{Origin: APIErrorOriginSSEEvent, Code: "upstream_error"},
		{Origin: APIErrorOriginSSEEvent, Message: "upstream response stream was interrupted"},
	} {
		if isRetriable(apiErr) {
			t.Fatalf("upstream stream event %#v must not be key-retriable", apiErr)
		}
		if !shouldFallback(apiErr) {
			t.Fatalf("upstream stream event %#v must be fallback-eligible", apiErr)
		}
		if isTerminalModelPoolFailureForProvider(nil, apiErr) {
			t.Fatalf("upstream stream event %#v must not be terminal at the pool level (the round loop bounds upstream retries)", apiErr)
		}
		if isAmbiguousReplayRecoveryCandidate(apiErr, provider, report) {
			t.Fatalf("upstream stream event %#v must not enter an ambiguous replay probe", apiErr)
		}
	}
	// Status-less non-upstream stream events keep the ordinary retryable path.

	plain := &APIError{Origin: APIErrorOriginSSEEvent, Code: "future_unknown", Message: "failed"}
	if !isRetriable(plain) {
		t.Fatal("non-upstream status-less stream event should stay key-retriable")
	}
	if isTerminalModelPoolFailureForProvider(nil, plain) {
		t.Fatal("non-upstream status-less stream event should not stop retry rounds")
	}
	// A parameter-scoped message mentioning "upstream" is not an upstream
	// outage and must not be classified as one when an explicit HTTP status is
	// also present.
	paramScoped := &APIError{Origin: APIErrorOriginSSEEvent, Code: "future_unknown_v7", Message: "HTTP 400 - upstream failed"}
	if !isRetriable(paramScoped) {
		t.Fatalf("parameter-scoped upstream mention should stay retriable: %#v", paramScoped)
	}
}

func TestReplayEvidenceEchoIsTerminalAfterModelPoolExhaustion(t *testing.T) {
	t.Parallel()
	if !isTerminalModelPoolFailureForProvider(nil, &ReplayEvidenceEchoError{}) {
		t.Fatal("repeated replay evidence echo should stop retry rounds after the model pool is exhausted")
	}
}

func TestNonRetriableErrorStopsAfterModelPoolExhaustion(t *testing.T) {
	t.Parallel()
	err := markNonRetriable(errors.New("invalid non-stream response"))
	if isRetriable(err) {
		t.Fatal("non-retriable response error should not rotate keys")
	}
	if !isTerminalModelPoolFailureForProvider(nil, err) {
		t.Fatal("non-retriable response error should exhaust its model target")
	}
	if !requestDefect(nil, err) {
		t.Fatal("non-retriable response error should stop full-pool retries")
	}
}

func TestTerminalModelPoolFailureForProviderOfficial400StillStops(t *testing.T) {
	t.Parallel()
	official := NewProviderConfig("official", config.ProviderConfig{TrustHTTP400: new(true)}, nil)
	err := &APIError{StatusCode: 400, Message: "Our servers are currently overloaded. Please try again later."}
	if !isTerminalModelPoolFailureForProvider(official, err) {
		t.Fatal("official API 400 should remain terminal even if the message looks transient")
	}
}

func TestIsAccountDeactivatedMessageFallback(t *testing.T) {
	t.Parallel()
	// Structured code/type signals.
	for _, apiErr := range []*APIError{
		{StatusCode: 401, Code: "account_deactivated"},
		{StatusCode: 402, Message: `{"detail":{"code":"deactivated_workspace"}}`},
	} {
		if !isAccountDeactivated(apiErr) {
			t.Fatalf("expected deactivated for %#v", apiErr)
		}
	}
	// Free-text fallback: gateways that omit a structured code/type must still
	// be recognized so a permanently disabled account is not retried in a loop.
	for _, msg := range []string{
		"Your account has been deactivated.",
		"This account has been disabled.",
	} {
		if !isAccountDeactivated(&APIError{StatusCode: 403, Message: msg}) {
			t.Fatalf("expected deactivated for plaintext %q", msg)
		}
	}
	if isAccountDeactivated(&APIError{StatusCode: 500, Message: "internal error"}) {
		t.Fatal("unrelated error should not classify as deactivated")
	}
	// A bare "disabled" substring (e.g. a disabled feature/tool) must not
	// permanently remove an otherwise-healthy key.
	for _, msg := range []string{
		"This feature is disabled for your current plan.",
		"Tool calling is disabled for this model.",
	} {
		if isAccountDeactivated(&APIError{StatusCode: 403, Message: msg}) {
			t.Fatalf("unrelated %q should not classify as deactivated", msg)
		}
	}
}

func TestIsAccountInvalidatedMessageFallback(t *testing.T) {
	t.Parallel()
	for _, apiErr := range []*APIError{
		{StatusCode: 401, Code: "account_invalidated"},
		{StatusCode: 401, Code: "token_revoked"},
	} {
		if !isAccountInvalidated(apiErr) {
			t.Fatalf("expected invalidated for %#v", apiErr)
		}
	}
	for _, msg := range []string{
		"Your authentication token has been invalidated.",
		"This token has been revoked.",
		"could not parse your authentication token",
	} {
		if !isAccountInvalidated(&APIError{StatusCode: 401, Message: msg}) {
			t.Fatalf("expected invalidated for plaintext %q", msg)
		}
	}
}

func TestIsRequestOrParamError400RequiresExplicitSignal(t *testing.T) {
	t.Parallel()
	// Non-official bare 400s are not trusted as request-shape failures by
	// default because compatible gateways often wrap transient upstream errors.
	if isRequestOrParamError(&APIError{StatusCode: 400, Message: "bad"}) {
		t.Fatal("bare 400 should not classify as a request/parameter error")
	}
	// Transient overloaded 400s from compatible gateways must stay retryable.
	if isRequestOrParamError(&APIError{StatusCode: 400, Message: "Our servers are currently overloaded. Please try again later."}) {
		t.Fatal("overloaded 400 should stay non-param and retryable on compatible gateways")
	}
	// Explicit structured and strong text signals still classify.
	if !isRequestOrParamError(&APIError{StatusCode: 400, Code: "invalid_request_error", Message: "bad field"}) {
		t.Fatal("structured invalid_request 400 should classify as a param error")
	}
	if !isRequestOrParamError(&APIError{StatusCode: 400, Message: "missing required parameter: input"}) {
		t.Fatal("explicit missing-parameter text should classify as a param error")
	}
	// Non-400 request-shaped free text alone must not classify (stays retriable).
	if isRequestOrParamError(&APIError{StatusCode: 500, Message: "invalid_request_error: bad field"}) {
		t.Fatal("non-400 request-shaped free text should not classify")
	}
	// Non-400 with a structured request signal classifies.
	if !isRequestOrParamError(&APIError{StatusCode: 500, Code: "invalid_request_error"}) {
		t.Fatal("structured invalid_request signal should classify at any status")
	}
}

// Deterministic 4xx statuses stop after the pool is exhausted regardless of
// provider: no upstream overload maps to them, so another round over the same
// pool can only repeat the same failures forever (previously a gateway that
// started answering 404 for a deprecated model looped the pool with only
// silent telemetry and the turn never failed).
func TestTerminalModelPoolFailureForProviderDeterministic4xx(t *testing.T) {
	t.Parallel()
	compatible := NewProviderConfig("gateway", config.ProviderConfig{TrustHTTP400: new(false)}, nil)
	for _, status := range []int{404, 405, 410, 414, 415} {
		err := &APIError{StatusCode: status, Message: "no such model"}
		if !isTerminalModelPoolFailureForProvider(compatible, err) {
			t.Fatalf("status %d should stop after model pool exhaustion on any provider", status)
		}
	}
}

// 422 follows the 400 discipline: request-shape validation is deterministic
// for trusted providers and explicit terminal signals, but an untrusted
// gateway's bare 422 stays retryable across pool passes.
func TestTerminalModelPoolFailureForProvider422Follows400Discipline(t *testing.T) {
	t.Parallel()
	compatible := NewProviderConfig("gateway", config.ProviderConfig{TrustHTTP400: new(false)}, nil)
	official := NewProviderConfig("codex", config.ProviderConfig{Preset: "codex"}, nil)
	bare := &APIError{StatusCode: 422, Message: "unprocessable"}
	if isTerminalModelPoolFailureForProvider(compatible, bare) {
		t.Fatal("compatible gateway bare 422 should stay retryable across pool passes")
	}
	if !isTerminalModelPoolFailureForProvider(official, bare) {
		t.Fatal("official provider bare 422 should stop after model pool exhaustion")
	}
	if !isTerminalModelPoolFailureForProvider(compatible, &APIError{StatusCode: 422, Message: "missing required parameter: input"}) {
		t.Fatal("422 with an explicit request/param signal should stop after model pool exhaustion")
	}
}

// Schema-validation 400s describe the tool declarations we built, not a key or
// an upstream blip. Without these markers the compatible-gateway path rotated
// through every key and cooled them all down before giving up.
func TestGeminiSchemaValidation400IsTerminalRequestShapeError(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		message string
	}{
		{"required-only branch", "API error 400: * ***.tools[0].function_declarations[9].properties[questions].items.any_of[0].required: only allowed for OBJECT type"},
		{"undefined property", "API error 400: * ***.tools[0].function_declarations[9].parameters.required[0]: property is not defined"},
		{"missing type", "Unable to submit request because functionDeclaration parameters schema didn't specify the schema type field."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := &APIError{StatusCode: 400, Code: "400", Type: "upstream_error", Message: tc.message}
			if !isRequestOrParamError(err) {
				t.Fatalf("schema 400 should be a terminal request-shape error: %q", tc.message)
			}
		})
	}
	// Keep the markers narrow: gateways also wrap transient provider failures
	// as HTTP 400, and those must stay retryable.
	if isRequestOrParamError(&APIError{StatusCode: 400, Type: "upstream_error", Message: "upstream temporarily unavailable"}) {
		t.Fatal("generic upstream 400 should not become terminal")
	}
}

func TestIsConnectPhaseFailure(t *testing.T) {
	t.Parallel()
	// The chain an HTTP transport produces for an unresolvable provider host,
	// wrapped the way the request path wraps it.
	dnsChain := fmt.Errorf("send request: %w", &url.Error{
		Op:  "Post",
		URL: "https://example.invalid/v1/responses",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "example.invalid"}},
	})
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"dns via dial chain", dnsChain, true},
		{"bare dns error", &net.DNSError{Err: "server misbehaving", Name: "example.invalid"}, true},
		{"connection refused", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, true},
		{"tls verification", fmt.Errorf("send request: %w", &tls.CertificateVerificationError{}), true},
		{"mid-stream read reset", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}, false},
		{"api error", &APIError{StatusCode: 500, Message: "upstream overloaded"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isConnectPhaseFailure(tc.err); got != tc.want {
				t.Fatalf("isConnectPhaseFailure = %v, want %v", got, tc.want)
			}
		})
	}
}
