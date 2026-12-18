package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
)

func TestLocalRequestFailureStopsBeforeKeyRotation(t *testing.T) {
	for _, tc := range []struct {
		protocol string
		tuning   RequestTuning
		want     string
	}{
		{config.ProviderTypeMessages, RequestTuning{Anthropic: AnthropicTuning{PromptCacheMode: "invalid"}}, "unsupported anthropic prompt_cache.mode"},
		{config.ProviderTypeMessages, RequestTuning{}, "marshal request body"},
		{config.ProviderTypeChatCompletions, RequestTuning{}, "marshal request body"},
		{config.ProviderTypeResponses, RequestTuning{}, "marshal request body"},
		{config.ProviderTypeGenerateContent, RequestTuning{}, "marshal request body"},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			cfg := NewProviderConfig("sample", config.ProviderConfig{
				Type: tc.protocol, APIURL: "https://example.invalid/v1", RetryBackoff: config.RetryBackoffNone,
				Models: map[string]config.ModelConfig{"test-model": {}},
			}, []string{"key-a", "key-b"})
			impl, err := NewProviderImpl(cfg, "direct")
			if err != nil {
				t.Fatal(err)
			}
			client := NewClient(cfg, impl, "test-model", 512, "")
			defer client.Close()
			client.SetNextRequestTuningOverride(tc.tuning)
			var tools []message.ToolDefinition
			if tc.tuning.Anthropic.PromptCacheMode == "" {
				tools = []message.ToolDefinition{{Name: "sample_tool", InputSchema: map[string]any{"type": "object", "description": func() {}}}}
			}
			attempts, sends := 0, 0
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			ctx = WithRequestStarted(ctx, func() { sends++; cancel() })
			_, err = client.CompleteStreamWithOptions(ctx, []message.Message{{Role: message.RoleUser, Content: "hello"}}, tools, nil, CompleteStreamOptions{
				PrepareAttempt: func(ctx context.Context, _ RequestAttempt) (context.Context, error) {
					attempts++
					if attempts > 1 {
						return nil, errors.New("unexpected retry")
					}
					return ctx, nil
				},
			})
			if attempts != 1 || sends != 0 || err == nil || !strings.Contains(err.Error(), tc.want) || HostedFailureAllowsRetryRound(err) {
				t.Fatalf("attempts=%d sends=%d error=%v, want one local failure containing %q and no hosted retry", attempts, sends, err, tc.want)
			}
		})
	}
}

func TestParameterRejectionStopsTarget(t *testing.T) {
	for _, rejection := range []*APIError{
		{StatusCode: 500, Code: "invalid_parameter"},
		{StatusCode: 502, Code: "invalid_argument"},
		{Origin: APIErrorOriginSSEEvent, Code: "unsupported_parameter"},
		{Origin: APIErrorOriginWebSocketEvent, Param: "temperature"},
	} {
		for _, visible := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/%s/%s/visible=%t", rejection.StatusCode, rejection.Code, rejection.Param, visible), func(t *testing.T) {
				cfg := testProviderConfigWithKeys("sample", "test-model", []string{"key-a", "key-b"})
				disableRetryDelayForTest(cfg)
				call := scriptedCall{err: rejection}
				if visible {
					call.streams = []message.StreamDelta{{Type: message.StreamDeltaText, Text: "partial"}}
				}
				impl := &scriptedProvider{calls: []scriptedCall{call, {resp: &message.Response{Content: "unexpected"}}}}
				client := NewClient(cfg, impl, "test-model", 512, "")
				defer client.Close()
				rollbacks := 0
				_, err := client.CompleteStream(t.Context(), []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, func(d message.StreamDelta) {
					if d.Type == message.StreamDeltaRollback {
						rollbacks++
					}
				})
				if !errors.Is(err, rejection) || impl.CallCount() != 1 || (rollbacks == 1) != visible || HostedFailureAllowsRetryRound(err) {
					t.Fatalf("calls=%d rollbacks=%d error=%v, want terminal parameter rejection", impl.CallCount(), rollbacks, err)
				}
			})
		}
	}
}

func TestClient_400ErrorTriesFallbackModel(t *testing.T) {
	primaryCfg := testProviderConfigWithKeys("strict", "strict-model", []string{"key-a", "key-b"})
	fallbackCfg := testProviderConfig("compatible", "compatible-model")

	primaryImpl := &recordingProvider{}
	primaryImpl.calls = []scriptedCall{
		{err: &APIError{StatusCode: 400, Code: "invalid_parameter", Type: "invalid_request_error"}},
	}
	fallbackImpl := &recordingProvider{}
	fallbackImpl.calls = []scriptedCall{{resp: &message.Response{Content: "ok from fallback"}}}

	client := NewClient(primaryCfg, primaryImpl, "strict-model", 512, "")
	client.SetModelPool([]FallbackModel{{
		ProviderConfig: primaryCfg,
		ProviderImpl:   primaryImpl,
		ModelID:        "strict-model",
		MaxTokens:      512,
		ContextLimit:   128000,
	}, {
		ProviderConfig: fallbackCfg,
		ProviderImpl:   fallbackImpl,
		ModelID:        "compatible-model",
		MaxTokens:      512,
		ContextLimit:   128000,
	}}, 0)

	var retryErrors []message.StreamDelta
	resp, err := client.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hello"}}, nil, func(delta message.StreamDelta) {
		if delta.Type == message.StreamDeltaRetryError {
			retryErrors = append(retryErrors, delta)
		}
	})
	if err != nil {
		t.Fatalf("CompleteStream returned error: %v", err)
	}
	if resp == nil || resp.Content != "ok from fallback" {
		t.Fatalf("unexpected response: %#v", resp)
	}

	if got := len(primaryImpl.apiKeys); got != 1 {
		t.Fatalf("primary call count = %d, want 1", got)
	}
	if got := len(fallbackImpl.apiKeys); got != 1 {
		t.Fatalf("fallback call count = %d, want 1", got)
	}
	st := client.LastCallStatus()
	if !st.FallbackTriggered {
		t.Fatal("expected FallbackTriggered=true")
	}
	if st.RunningModelRef != "compatible/compatible-model" {
		t.Fatalf("RunningModelRef = %q, want compatible/compatible-model", st.RunningModelRef)
	}
	if len(retryErrors) != 1 {
		t.Fatalf("retry error delta count = %d, want 1", len(retryErrors))
	}
	if retryErrors[0].Err == nil || retryErrors[0].Provider != "strict" || retryErrors[0].Model != "strict-model" {
		t.Fatalf("retry error delta = %#v, want primary 400 metadata", retryErrors[0])
	}
}

type requestStartedFailureProvider struct {
	err error
}

func (p requestStartedFailureProvider) CompleteStream(
	ctx context.Context,
	_, _, _ string,
	_ []message.Message,
	_ []message.ToolDefinition,
	_ int,
	_ RequestTuning,
	_ StreamCallback,
) (*message.Response, error) {
	markRequestStarted(ctx)
	return nil, p.err
}

func TestClientRequestTimeoutStatusAndFallbackModel(t *testing.T) {
	t.Parallel()
	for _, statusCode := range []int{408, 504} {
		t.Run(fmt.Sprint(statusCode), func(t *testing.T) {
			primaryCfg := testProviderConfigWithKeys("strict", "strict-model", []string{"key-a"})
			fallbackCfg := testProviderConfig("compatible", "compatible-model")
			primaryImpl := &recordingProvider{}
			primaryImpl.calls = []scriptedCall{{
				err: &APIError{StatusCode: 400, Message: "The `reasoning_content` in the thinking mode must be passed back to the API."},
			}}
			fallbackImpl := requestStartedFailureProvider{err: &APIError{StatusCode: statusCode}}
			client := NewClient(primaryCfg, primaryImpl, "strict-model", 512, "")
			defer client.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			status := &CallStatus{}
			_, err := callCompleteStreamWithRetryForTest(
				client,
				ctx,
				primaryCfg,
				primaryImpl,
				"strict-model",
				512,
				RequestTuning{},
				"",
				[]message.Message{{Role: message.RoleUser, Content: "hello"}},
				nil,
				nil,
				true,
				[]FallbackModel{{
					ProviderConfig: fallbackCfg,
					ProviderImpl:   fallbackImpl,
					ModelID:        "compatible-model",
					MaxTokens:      512,
				}},
				-1,
				status,
			)
			if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.StatusCode != statusCode {
				t.Fatalf("error = %v, want fallback HTTP %d", err, statusCode)
			}
			if !status.RequestTimedOut {
				t.Fatal("RequestTimedOut = false, want true for HTTP timeout status")
			}
			if status.RequestTimedOutModelRef != "compatible/compatible-model" {
				t.Fatalf("RequestTimedOutModelRef = %q, want compatible/compatible-model", status.RequestTimedOutModelRef)
			}
		})
	}
}

func TestClientCompleteStreamCompatible400CoolsKeyAndRotates(t *testing.T) {
	cfg := testCompatibleResponsesProviderConfigWithKeys("gateway", "gpt-test", []string{"k1", "k2"})
	disableRetryDelayForTest(cfg)
	impl := &recordingProvider{}
	impl.calls = []scriptedCall{
		{err: &APIError{StatusCode: 400, Message: `all 10 attempts failed: HTTP 403: {"error":{"code":"insufficient_user_quota"}}`}},
		{resp: &message.Response{Content: "ok from k2"}},
	}
	c := NewClient(cfg, impl, "gpt-test", 4096, "sys")

	resp, err := c.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream returned error: %v", err)
	}
	if resp == nil || resp.Content != "ok from k2" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if got := impl.apiKeys; len(got) != 2 || got[0] != "k1" || got[1] != "k2" {
		t.Fatalf("api keys = %#v, want [k1 k2]", got)
	}
}

func TestClientCompleteStreamOfficialPrimaryCompatibleFallback400UsesFallbackProviderSemantics(t *testing.T) {
	primaryCfg := testOfficialOpenAIProviderConfigWithKeys("openai", "primary-model", []string{"openai-key"})
	fallbackCfg := testCompatibleResponsesProviderConfigWithKeys("gateway", "fallback-model", []string{"gateway-key"})
	disableRetryDelayForTest(primaryCfg)
	primaryImpl := &recordingProvider{}
	primaryImpl.calls = []scriptedCall{
		{err: &APIError{StatusCode: 429, Message: "rate limited"}},
	}
	fallbackImpl := &recordingProvider{}
	fallbackImpl.calls = []scriptedCall{
		{err: &APIError{StatusCode: 400, Message: "upstream temporarily busy", RetryAfter: time.Millisecond}},
		{resp: &message.Response{Content: "ok after fallback cooldown"}},
	}
	c := NewClient(primaryCfg, primaryImpl, "primary-model", 4096, "sys")

	resp, err := callCompleteStreamWithRetryForTest(
		c,
		context.Background(),
		primaryCfg,
		primaryImpl,
		"primary-model",
		4096,
		RequestTuning{},
		"",
		[]message.Message{{Role: "user", Content: "hi"}},
		nil,
		nil,
		true,
		[]FallbackModel{{
			ProviderConfig: fallbackCfg,
			ProviderImpl:   fallbackImpl,
			ModelID:        "fallback-model",
			MaxTokens:      4096,
		}},
		2,
		&CallStatus{},
	)
	if err != nil {
		t.Fatalf("completeStreamWithRetry returned error: %v", err)
	}
	if resp == nil || resp.Content != "ok after fallback cooldown" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if got := primaryImpl.CallCount(); got != 1 {
		t.Fatalf("primary calls = %d, want 1", got)
	}
	if got := fallbackImpl.CallCount(); got != 2 {
		t.Fatalf("fallback calls = %d, want 2 after compatible 400 retries into next round", got)
	}
}

func TestClientCompleteStreamCompatiblePrimaryOfficialFallback400UsesFallbackProviderSemantics(t *testing.T) {
	primaryCfg := testCompatibleResponsesProviderConfigWithKeys("gateway", "primary-model", []string{"gateway-key"})
	fallbackCfg := testOfficialOpenAIProviderConfigWithKeys("openai", "fallback-model", []string{"openai-key"})
	disableRetryDelayForTest(primaryCfg)
	primaryImpl := &recordingProvider{}
	primaryImpl.calls = []scriptedCall{
		{err: &APIError{StatusCode: 429, Message: "rate limited"}},
		{resp: &message.Response{Content: "should not retry after official 400"}},
	}
	fallbackImpl := &recordingProvider{}
	fallbackImpl.calls = []scriptedCall{
		{err: &APIError{StatusCode: 400, Message: "invalid_request_error: missing required parameter: input"}},
	}
	c := NewClient(primaryCfg, primaryImpl, "primary-model", 4096, "sys")

	resp, err := callCompleteStreamWithRetryForTest(
		c,
		context.Background(),
		primaryCfg,
		primaryImpl,
		"primary-model",
		4096,
		RequestTuning{},
		"",
		[]message.Message{{Role: "user", Content: "hi"}},
		nil,
		nil,
		true,
		[]FallbackModel{{
			ProviderConfig: fallbackCfg,
			ProviderImpl:   fallbackImpl,
			ModelID:        "fallback-model",
			MaxTokens:      4096,
		}},
		2,
		&CallStatus{},
	)
	if err == nil {
		t.Fatal("expected official fallback 400 error")
	}
	if resp != nil {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if got := primaryImpl.CallCount(); got != 1 {
		t.Fatalf("primary calls = %d, want 1", got)
	}
	if got := fallbackImpl.CallCount(); got != 1 {
		t.Fatalf("fallback calls = %d, want 1", got)
	}
}

func TestClientCompleteStreamOfficial400DoesNotRetry(t *testing.T) {
	cfg := testOfficialOpenAIProviderConfigWithKeys("openai", "gpt-test", []string{"k1", "k2"})
	impl := &recordingProvider{}
	impl.calls = []scriptedCall{
		{err: &APIError{StatusCode: 400, Message: "invalid_request_error: missing required parameter: input"}},
		{resp: &message.Response{Content: "should not retry"}},
	}
	c := NewClient(cfg, impl, "gpt-test", 4096, "sys")

	var retryErrors []message.StreamDelta
	resp, err := c.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hi"}}, nil, func(delta message.StreamDelta) {
		if delta.Type == message.StreamDeltaRetryError {
			retryErrors = append(retryErrors, delta)
		}
	})
	if err == nil {
		t.Fatal("expected official 400 error")
	}
	if resp != nil {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if got := impl.apiKeys; len(got) != 1 || got[0] != "k1" {
		t.Fatalf("api keys = %#v, want only [k1]", got)
	}
	if len(retryErrors) != 0 {
		t.Fatalf("retry error delta count = %d, want 0 for terminal official 400: %#v", len(retryErrors), retryErrors)
	}
}

func TestClientCompleteStreamInvisibleTimeoutMarksKeyRecoveringBeforeNextRound(t *testing.T) {
	cfg := testProviderConfigWithKeys("primary-prov", "gpt-test", []string{"k1", "k2"})
	disableRetryDelayForTest(cfg)
	impl := &recordingProvider{}
	impl.calls = []scriptedCall{
		{err: testNetTimeoutErr{timeout: true}},
		{resp: &message.Response{Content: "ok from k2"}},
	}
	c := NewClient(cfg, impl, "gpt-test", 4096, "sys")

	resp, err := c.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream returned error: %v", err)
	}
	if resp == nil || resp.Content != "ok from k2" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if got := impl.apiKeys; len(got) != 2 || got[0] != "k1" || got[1] != "k2" {
		t.Fatalf("api keys = %#v, want [k1 k2]", got)
	}
}

func TestCompleteStreamWithRetryHonorsExplicitMaxAttempts(t *testing.T) {
	cfg := testProviderConfigWithKeys("primary-prov", "primary-model", []string{"k1"})
	impl := &recordingProvider{}
	impl.calls = []scriptedCall{
		{streams: []message.StreamDelta{{Type: "text", Text: "partial-1"}}, err: io.ErrUnexpectedEOF},
		{resp: &message.Response{Content: "should not be reached"}},
	}
	c := NewClient(cfg, impl, "primary-model", 4096, "sys")

	_, err := callCompleteStreamWithRetryForTest(
		c,
		context.Background(),
		cfg,
		impl,
		"primary-model",
		4096,
		RequestTuning{},
		"",
		[]message.Message{{Role: "user", Content: "hi"}},
		nil,
		nil,
		false,
		nil,
		1,
		&CallStatus{},
	)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("completeStreamWithRetry err = %v, want io.ErrUnexpectedEOF", err)
	}
	if got := impl.CallCount(); got != 1 {
		t.Fatalf("provider calls = %d, want 1 when explicit maxAttempts=1", got)
	}
}

func TestClientCompleteStreamDefaultRetriesOrdinaryErrorsUntilRecovery(t *testing.T) {
	cfg := testProviderConfigWithKeys("primary-prov", "primary-model", []string{"k1"})
	disableRetryDelayForTest(cfg)
	impl := &recordingProvider{}
	impl.calls = []scriptedCall{
		{err: &APIError{StatusCode: 500, Message: "upstream overloaded"}},
		{resp: &message.Response{Content: "recovered"}},
	}
	c := NewClient(cfg, impl, "primary-model", 4096, "sys")

	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	resp, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream returned error: %v", err)
	}
	if resp == nil || resp.Content != "recovered" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if got := impl.CallCount(); got != 2 {
		t.Fatalf("provider calls = %d, want 2 after retrying into the next round", got)
	}
}

func TestClientCompleteStreamRetriesTransientCapacityErrorsByDefault(t *testing.T) {
	cfg := testProviderConfigWithKeys("primary-prov", "primary-model", []string{"k1"})
	disableRetryDelayForTest(cfg)
	impl := &recordingProvider{calls: []scriptedCall{
		{err: &APIError{Origin: APIErrorOriginSSEEvent, Code: "gateway_concurrency_limit", Message: "Concurrency limit exceeded for account, please retry later"}},
		{err: &APIError{Origin: APIErrorOriginSSEEvent, Type: "upstream_error", Code: "upstream_error", Message: "Upstream service temporarily unavailable"}},
		{err: &APIError{StatusCode: 503, Message: "Service temporarily unavailable"}},
		{resp: &message.Response{Content: "recovered"}},
	}}
	c := NewClient(cfg, impl, "primary-model", 4096, "sys")

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream returned error: %v", err)
	}
	if resp == nil || resp.Content != "recovered" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if got := impl.CallCount(); got != 4 {
		t.Fatalf("provider calls = %d, want 4 after retrying temporary capacity errors", got)
	}
}

func TestClientCompleteStreamRetriesGenericServerErrorsByDefault(t *testing.T) {
	cfg := testProviderConfigWithKeys("primary-prov", "primary-model", []string{"k1"})
	disableRetryDelayForTest(cfg)
	impl := &recordingProvider{calls: []scriptedCall{
		{err: &APIError{StatusCode: 500, Message: "Internal Server Error"}},
		{err: &APIError{StatusCode: 500, Message: "Internal Server Error"}},
		{resp: &message.Response{Content: "recovered"}},
	}}
	c := NewClient(cfg, impl, "primary-model", 4096, "sys")

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream returned error: %v", err)
	}
	if resp == nil || resp.Content != "recovered" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if got := impl.CallCount(); got != 3 {
		t.Fatalf("provider calls = %d, want 3 after retrying generic server errors", got)
	}
}

func TestClientCompleteStreamRetriesTransientSiblingAfterTerminalSibling(t *testing.T) {
	startCfg := testProviderConfigWithKeys("primary-prov", "primary-model", []string{"k1"})
	fallbackCfg := testProviderConfigWithKeys("fallback-prov", "fallback-model", []string{"k2"})
	disableRetryDelayForTest(startCfg)
	disableRetryDelayForTest(fallbackCfg)
	startImpl := &recordingProvider{calls: []scriptedCall{
		{err: &APIError{StatusCode: 500, Message: "Internal Server Error"}},
		{err: &APIError{StatusCode: 500, Message: "Internal Server Error"}},
		{resp: &message.Response{Content: "recovered"}},
	}}
	fallbackImpl := &constantErrProvider{err: &APIError{StatusCode: 404, Message: "model not found"}}
	c := NewClient(startCfg, startImpl, "primary-model", 4096, "sys")
	defer c.Close()
	c.SetFallbackModels([]FallbackModel{{ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: "fallback-model", MaxTokens: 4096}})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
	if err != nil || resp == nil || resp.Content != "recovered" {
		t.Fatalf("response=%+v error=%v, want transient sibling recovery", resp, err)
	}
	if startImpl.CallCount() != 3 || fallbackImpl.calls != 1 {
		t.Fatalf("calls=(%d,%d), want the transient route retried after the terminal sibling", startImpl.CallCount(), fallbackImpl.calls)
	}
}

func TestClientCompleteStreamRetriesUpstreamStreamFailuresByDefault(t *testing.T) {
	cfg := testProviderConfigWithKeys("primary-prov", "primary-model", []string{"k1"})
	disableRetryDelayForTest(cfg)
	upstreamFailure := &APIError{
		Origin:  APIErrorOriginSSEEvent,
		Type:    "upstream_error",
		Code:    "upstream_error",
		Message: "Upstream response stream was interrupted",
	}
	impl := &recordingProvider{calls: []scriptedCall{
		{err: upstreamFailure},
		{err: upstreamFailure},
		{err: upstreamFailure},
		{resp: &message.Response{Content: "recovered"}},
	}}
	c := NewClient(cfg, impl, "primary-model", 4096, "sys")

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream returned error: %v", err)
	}
	if resp == nil || resp.Content != "recovered" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if got := impl.CallCount(); got != 4 {
		t.Fatalf("provider calls = %d, want 4 after retrying upstream stream failures", got)
	}
}

func TestClientCompleteStreamRetriesUnknownProviderErrorsByDefault(t *testing.T) {
	cfg := testProviderConfigWithKeys("primary-prov", "primary-model", []string{"k1"})
	disableRetryDelayForTest(cfg)
	unknownErr := &APIError{
		StatusCode: 418,
		Type:       "vendor_specific_error",
		Code:       "custom_state",
		Message:    "provider-specific failure",
	}
	impl := &recordingProvider{calls: []scriptedCall{
		{err: unknownErr},
		{err: unknownErr},
		{resp: &message.Response{Content: "recovered"}},
	}}
	c := NewClient(cfg, impl, "primary-model", 4096, "sys")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	resp, err := c.CompleteStream(ctx, []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream returned error: %v", err)
	}
	if resp == nil || resp.Content != "recovered" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if got := impl.CallCount(); got != 3 {
		t.Fatalf("provider calls = %d, want 3 after retrying an unclassified provider error", got)
	}
}

func TestClientCompleteStreamRetriesUnknownProviderErrorsUntilCancelled(t *testing.T) {
	cfg := testProviderConfigWithKeys("primary-prov", "primary-model", []string{"k1"})
	disableRetryDelayForTest(cfg)
	impl := &constantErrProvider{err: &APIError{
		StatusCode: 418,
		Type:       "vendor_specific_error",
		Code:       "custom_state",
		Message:    "provider-specific failure",
	}}
	c := NewClient(cfg, impl, "primary-model", 4096, "sys")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	retryRounds := 0

	_, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hi"}}, nil, func(delta message.StreamDelta) {
		if delta.Status != nil && delta.Status.Type == message.StatusDeltaRetrying &&
			strings.HasPrefix(delta.Status.Detail, "round ") {
			retryRounds++
			if retryRounds == 4 {
				cancel()
			}
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("CompleteStream error = %v, want context cancellation", err)
	}
	if impl.calls != 4 {
		t.Fatalf("provider calls = %d, want the initial attempt plus three retries before cancellation", impl.calls)
	}
}

func TestClientCompleteStreamStopsWhenNoUsableKeysRemain(t *testing.T) {
	cfg := testProviderConfig("primary-prov", "primary-model")
	cfg.MarkInvalidated("test-key")
	impl := &constantErrProvider{err: errors.New("provider should not be called")}
	c := NewClient(cfg, impl, "primary-model", 4096, "sys")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	_, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hi"}}, nil, nil)
	if _, ok := errors.AsType[*NoUsableKeysError](err); !ok {
		t.Fatalf("CompleteStream error = %v, want no usable keys", err)
	}
	if impl.calls != 0 {
		t.Fatalf("provider calls = %d, want no attempts without usable keys", impl.calls)
	}
}

func TestClientCompleteStreamConnectionEstablishmentTimeoutRetriesProviderNextRound(t *testing.T) {
	cfg := testProviderConfigWithKeys("primary-prov", "primary-model", []string{"k1"})
	disableRetryDelayForTest(cfg)
	impl := &recordingProvider{}
	impl.calls = []scriptedCall{
		{err: tlsHandshakeTimeoutErr{}},
		{resp: &message.Response{Content: "recovered after reconnect"}},
	}
	c := NewClient(cfg, impl, "primary-model", 4096, "sys")

	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	resp, err := c.CompleteStream(ctx, []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream returned error: %v", err)
	}
	if resp == nil || resp.Content != "recovered after reconnect" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if got := impl.CallCount(); got != 2 {
		t.Fatalf("provider calls = %d, want 2 after retrying the provider in the next round", got)
	}
}

func TestClientCompleteConnectionEstablishmentTimeoutRetriesProviderNextRound(t *testing.T) {
	cfg := testProviderConfigWithKeys("primary-prov", "primary-model", []string{"k1"})
	disableRetryDelayForTest(cfg)
	impl := &recordingProvider{}
	impl.calls = []scriptedCall{
		{err: tlsHandshakeTimeoutErr{}},
		{resp: &message.Response{Content: "recovered after reconnect"}},
	}
	c := NewClient(cfg, impl, "primary-model", 4096, "sys")

	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	resp, err := c.CompleteStream(ctx, []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("Complete returned error: %v", err)
	}
	if resp == nil || resp.Content != "recovered after reconnect" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if got := impl.CallCount(); got != 2 {
		t.Fatalf("provider calls = %d, want 2 after retrying the provider in the next round", got)
	}
}

func TestClientReadTimeoutSkipsRemainingKeysAndFallsBack(t *testing.T) {
	primaryCfg := testProviderConfigWithKeys("primary-prov", "primary-model", []string{"k1", "k2"})
	fallbackCfg := testProviderConfig("fallback-prov", "fallback-model")

	primaryImpl := &recordingProvider{}
	primaryImpl.calls = []scriptedCall{
		{err: testNetTimeoutErr{timeout: true}},
	}
	fallbackImpl := &scriptedProvider{
		calls: []scriptedCall{
			{resp: &message.Response{Content: "from fallback"}},
		},
	}

	c := NewClient(primaryCfg, primaryImpl, "primary-model", 4096, "sys")
	c.SetFallbackModels([]FallbackModel{{
		ProviderConfig: fallbackCfg,
		ProviderImpl:   fallbackImpl,
		ModelID:        "fallback-model",
		MaxTokens:      4096,
		ContextLimit:   128000,
	}})

	resp, err := c.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if resp == nil || resp.Content != "from fallback" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if primaryImpl.CallCount() != 1 {
		t.Fatalf("initial-entry CallCount=%d, want 1 (invisible timeout skips second key)", primaryImpl.CallCount())
	}
	if len(primaryImpl.apiKeys) != 1 || primaryImpl.apiKeys[0] != "k1" {
		t.Fatalf("initial-entry keys = %#v, want [k1]", primaryImpl.apiKeys)
	}
	if fallbackImpl.CallCount() != 1 {
		t.Fatalf("fallback CallCount=%d, want 1", fallbackImpl.CallCount())
	}
	status := c.LastCallStatus()
	if !status.FallbackTriggered {
		t.Fatal("expected FallbackTriggered=true")
	}
	if status.FallbackReason != "timeout" {
		t.Fatalf("FallbackReason = %q, want timeout", status.FallbackReason)
	}
}

func TestClientReadTimeoutTriesSiblingTargetsOnSameProvider(t *testing.T) {
	primaryCfg := NewProviderConfig("primary-prov", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"primary-model": {
				Limit: config.ModelLimit{Context: 128000, Output: 4096},
			},
			"sibling-model": {
				Limit: config.ModelLimit{Context: 128000, Output: 4096},
			},
		},
	}, []string{"k1", "k2"})
	fallbackCfg := testProviderConfig("fallback-prov", "fallback-model")

	primaryImpl := &recordingProvider{}
	primaryImpl.calls = []scriptedCall{{err: testNetTimeoutErr{timeout: true}}}
	siblingImpl := &recordingProvider{}
	siblingImpl.calls = []scriptedCall{{resp: &message.Response{Content: "sibling model reply"}}}
	fallbackImpl := &scriptedProvider{
		calls: []scriptedCall{{resp: &message.Response{Content: "from fallback"}}},
	}

	c := NewClient(primaryCfg, primaryImpl, "primary-model", 4096, "sys")
	c.SetFallbackModels([]FallbackModel{
		{
			ProviderConfig: primaryCfg,
			ProviderImpl:   siblingImpl,
			ModelID:        "sibling-model",
			MaxTokens:      4096,
			ContextLimit:   128000,
		},
		{
			ProviderConfig: fallbackCfg,
			ProviderImpl:   fallbackImpl,
			ModelID:        "fallback-model",
			MaxTokens:      4096,
			ContextLimit:   128000,
		},
	})

	resp, err := c.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if resp == nil || resp.Content != "sibling model reply" {
		t.Fatalf("response = %#v, want sibling model reply", resp)
	}
	if primaryImpl.CallCount() != 1 {
		t.Fatalf("primary CallCount=%d, want 1", primaryImpl.CallCount())
	}
	if len(primaryImpl.apiKeys) != 1 || primaryImpl.apiKeys[0] != "k1" {
		t.Fatalf("primary keys = %#v, want [k1]", primaryImpl.apiKeys)
	}
	if siblingImpl.CallCount() != 1 {
		t.Fatalf("sibling same-provider CallCount=%d, want 1", siblingImpl.CallCount())
	}
	if fallbackImpl.CallCount() != 0 {
		t.Fatalf("other-provider fallback CallCount=%d, want 0", fallbackImpl.CallCount())
	}
	status := c.LastCallStatus()
	if !status.FallbackTriggered {
		t.Fatal("expected FallbackTriggered=true")
	}
	if status.FallbackReason != "timeout" {
		t.Fatalf("FallbackReason = %q, want timeout", status.FallbackReason)
	}
}

func TestClientReadTimeoutWithoutFallbackRetriesInLaterRound(t *testing.T) {
	primaryCfg := testProviderConfigWithKeys("primary-prov", "primary-model", []string{"k1", "k2"})
	primaryImpl := &recordingProvider{}
	primaryImpl.calls = []scriptedCall{
		{err: testNetTimeoutErr{timeout: true}},
		{resp: &message.Response{Content: "second round ok"}},
	}
	c := NewClient(primaryCfg, primaryImpl, "primary-model", 4096, "sys")

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := c.CompleteStream(ctx, []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream returned error: %v", err)
	}
	if resp == nil || resp.Content != "second round ok" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if primaryImpl.CallCount() != 2 {
		t.Fatalf("initial-entry CallCount=%d, want retry and recovery in a later round", primaryImpl.CallCount())
	}
	if len(primaryImpl.apiKeys) != 2 || primaryImpl.apiKeys[0] != "k1" {
		t.Fatalf("initial-entry keys = %#v, want two attempts starting with [k1]", primaryImpl.apiKeys)
	}
}

func TestClientEmptyStopResponseFallsBack(t *testing.T) {
	primaryCfg := testProviderConfig("primary-prov", "primary-model")
	fallbackCfg := testProviderConfig("fallback-prov", "fallback-model")

	primaryImpl := &scriptedProvider{
		calls: []scriptedCall{
			{resp: &message.Response{StopReason: "stop"}},
		},
	}
	fallbackImpl := &scriptedProvider{
		calls: []scriptedCall{
			{resp: &message.Response{Content: "from fallback"}},
		},
	}

	c := NewClient(primaryCfg, primaryImpl, "primary-model", 4096, "sys")
	c.SetFallbackModels([]FallbackModel{{
		ProviderConfig: fallbackCfg,
		ProviderImpl:   fallbackImpl,
		ModelID:        "fallback-model",
		MaxTokens:      4096,
		ContextLimit:   128000,
	}})

	resp, err := c.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if resp == nil || resp.Content != "from fallback" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if primaryImpl.CallCount() != 1 {
		t.Fatalf("initial-entry CallCount=%d, want 1", primaryImpl.CallCount())
	}
	if fallbackImpl.CallCount() != 1 {
		t.Fatalf("fallback CallCount=%d, want 1", fallbackImpl.CallCount())
	}
}

func TestClientCompleteStopsAfterAnthropicThinkingReplay400WithoutExtraRounds(t *testing.T) {
	primaryCfg := testProviderConfig("primary-prov", "primary-model")
	impl := &constantErrProvider{err: &APIError{StatusCode: 400, Code: "invalid_argument", Message: "The `content[].thinking` in the thinking mode must be passed back to the API."}}

	c := NewClient(primaryCfg, impl, "primary-model", 4096, "sys")
	_, err := c.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.StatusCode != 400 {
		t.Fatalf("err = %v, want APIError 400", err)
	}
	if impl.calls != 1 {
		t.Fatalf("provider calls = %d, want 1", impl.calls)
	}
}

func TestClientCompleteStopsAfterPermanentRequestShape400WithoutExtraRounds(t *testing.T) {
	primaryCfg := testProviderConfig("primary-prov", "primary-model")
	impl := &constantErrProvider{err: &APIError{StatusCode: 400, Code: "invalid_argument", Message: "Invalid assistant message: content or tool_calls must be set"}}

	c := NewClient(primaryCfg, impl, "primary-model", 4096, "sys")
	_, err := c.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.StatusCode != 400 {
		t.Fatalf("err = %v, want APIError 400", err)
	}
	if impl.calls != 1 {
		t.Fatalf("provider calls = %d, want 1", impl.calls)
	}
}

func TestClientCompleteStopsAfterModelIncompatible400WithoutFallback(t *testing.T) {
	primaryCfg := testProviderConfig("primary-prov", "primary-model")
	impl := &constantErrProvider{err: &APIError{StatusCode: 400, Code: "invalid_parameter", Param: "stream", Message: `{"detail":"Stream must be set to true"}`}}

	c := NewClient(primaryCfg, impl, "primary-model", 4096, "sys")
	_, err := c.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.StatusCode != 400 {
		t.Fatalf("err = %v, want APIError 400", err)
	}
	if impl.calls != 1 {
		t.Fatalf("provider calls = %d, want 1", impl.calls)
	}
}

func TestClientCompleteRetriesCompatibleOverloaded400(t *testing.T) {
	primaryCfg := testCompatibleResponsesProviderConfigWithKeys("gateway", "gpt-test", []string{"k1", "k2"})
	disableRetryDelayForTest(primaryCfg)
	impl := &scriptedProvider{calls: []scriptedCall{
		{err: &APIError{StatusCode: 400, Message: "Our servers are currently overloaded. Please try again later."}},
		{resp: &message.Response{Content: "ok after retry"}},
	}}

	c := NewClient(primaryCfg, impl, "gpt-test", 4096, "sys")
	resp, err := c.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if resp == nil || resp.Content != "ok after retry" {
		t.Fatalf("response = %#v, want ok after retry", resp)
	}
	if impl.CallCount() != 2 {
		t.Fatalf("provider calls = %d, want 2", impl.CallCount())
	}
}

func TestClientCompleteStreamStopsAfterModelIncompatible400WhenFallbackPoolExhausted(t *testing.T) {
	primaryCfg := testProviderConfig("primary-prov", "primary-model")
	fallbackCfg := testProviderConfig("fallback-prov", "fallback-model")
	terminal400 := &APIError{StatusCode: 400, Code: "invalid_parameter", Param: "stream", Message: `{"detail":"Stream must be set to true"}`}
	primaryImpl := &constantErrProvider{err: terminal400}
	fallbackImpl := &constantErrProvider{err: terminal400}

	c := NewClient(primaryCfg, primaryImpl, "primary-model", 4096, "sys")
	c.SetFallbackModels([]FallbackModel{{
		ProviderConfig: fallbackCfg,
		ProviderImpl:   fallbackImpl,
		ModelID:        "fallback-model",
		MaxTokens:      4096,
		ContextLimit:   128000,
	}})

	_, err := c.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.StatusCode != 400 {
		t.Fatalf("err = %v, want APIError 400", err)
	}
	if primaryImpl.calls != 1 {
		t.Fatalf("initial-entry calls = %d, want 1", primaryImpl.calls)
	}
	if fallbackImpl.calls != 1 {
		t.Fatalf("fallback calls = %d, want 1", fallbackImpl.calls)
	}
	status := c.LastCallStatus()
	if !status.FallbackTriggered {
		t.Fatal("expected FallbackTriggered=true")
	}
	if !status.FallbackExhausted {
		t.Fatal("expected FallbackExhausted=true")
	}
}

func TestClientDialTimeoutSkipsRemainingKeys(t *testing.T) {
	primaryCfg := testProviderConfigWithKeys("primary-prov", "primary-model", []string{"k1", "k2"})
	fallbackCfg := testProviderConfig("fallback-prov", "fallback-model")

	dialTimeout := &net.OpError{Op: "dial", Err: testNetTimeoutErr{timeout: true}}
	primaryImpl := &scriptedProvider{
		calls: []scriptedCall{
			{err: dialTimeout},
		},
	}
	fallbackImpl := &scriptedProvider{
		calls: []scriptedCall{
			{resp: &message.Response{Content: "from fallback"}},
		},
	}

	c := NewClient(primaryCfg, primaryImpl, "primary-model", 4096, "sys")
	c.SetFallbackModels([]FallbackModel{{
		ProviderConfig: fallbackCfg,
		ProviderImpl:   fallbackImpl,
		ModelID:        "fallback-model",
		MaxTokens:      4096,
		ContextLimit:   128000,
	}})

	resp, err := c.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if resp == nil || resp.Content != "from fallback" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if primaryImpl.CallCount() != 1 {
		t.Fatalf("initial-entry CallCount=%d, want 1 (dial failure skips second key)", primaryImpl.CallCount())
	}
}

func TestClientTLSHandshakeTimeoutSkipsRemainingKeys(t *testing.T) {
	primaryCfg := testProviderConfigWithKeys("primary-prov", "primary-model", []string{"k1", "k2"})
	fallbackCfg := testProviderConfig("fallback-prov", "fallback-model")

	primaryImpl := &scriptedProvider{
		calls: []scriptedCall{
			{err: tlsHandshakeTimeoutErr{}},
		},
	}
	fallbackImpl := &scriptedProvider{
		calls: []scriptedCall{
			{resp: &message.Response{Content: "from fallback"}},
		},
	}

	c := NewClient(primaryCfg, primaryImpl, "primary-model", 4096, "sys")
	c.SetFallbackModels([]FallbackModel{{
		ProviderConfig: fallbackCfg,
		ProviderImpl:   fallbackImpl,
		ModelID:        "fallback-model",
		MaxTokens:      4096,
		ContextLimit:   128000,
	}})

	resp, err := c.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if resp == nil || resp.Content != "from fallback" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if primaryImpl.CallCount() != 1 {
		t.Fatalf("initial-entry CallCount=%d, want 1 (TLS handshake timeout skips second key)", primaryImpl.CallCount())
	}
}

func TestCompleteStreamDoesNotRetryOtherKeysWhenContextCancelled(t *testing.T) {
	cfg := testProviderConfigWithKeys("p", "m", []string{"k1", "k2"})
	impl := &scriptedProvider{
		calls: []scriptedCall{
			{resp: &message.Response{Content: "should not be reached"}},
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	c := NewClient(cfg, impl, "m", 4096, "sys")
	_, err := c.CompleteStream(ctx, []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("CompleteStream err = %v, want context.Canceled", err)
	}
	if impl.CallCount() != 0 {
		t.Fatalf("provider CallCount=%d, want 0 (cancel should short-circuit before any request)", impl.CallCount())
	}
}

// unresolvedHostErr mirrors what the HTTP transport returns when the provider
// host cannot be resolved, wrapped the way the request path wraps it.
func unresolvedHostErr() error {
	return fmt.Errorf("send request: %w", &url.Error{
		Op:  "Post",
		URL: "https://example.invalid/v1/responses",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "example.invalid"}},
	})
}

// shrinkFailureRetryLadder shrinks the failure retry ladder for a test and
// restores the production shape on cleanup.
func shrinkFailureRetryLadder(t *testing.T, base, ceiling time.Duration, jitter bool) {
	t.Helper()
	prevBase, prevCeiling, prevJitter := failureRetryBase, failureRetryCeiling, failureRetryJitter
	failureRetryBase, failureRetryCeiling, failureRetryJitter = base, ceiling, jitter
	t.Cleanup(func() {
		failureRetryBase, failureRetryCeiling, failureRetryJitter = prevBase, prevCeiling, prevJitter
	})
}

func TestFailureRetryDelayLadder(t *testing.T) {
	shrinkFailureRetryLadder(t, time.Second, 20*time.Second, false)
	// One rung per consecutive failure for the same target: 1s doubling to the 20s cap.
	for _, tc := range []struct {
		failures int
		want     time.Duration
	}{
		{1, time.Second},
		{2, 2 * time.Second},
		{3, 4 * time.Second},
		{4, 8 * time.Second},
		{5, 16 * time.Second},
		{6, 20 * time.Second},
		{7, 20 * time.Second},
		{50, 20 * time.Second},
	} {
		if got := failureRetryDelay(tc.failures); got != tc.want {
			t.Fatalf("failureRetryDelay(%d) = %v, want %v", tc.failures, got, tc.want)
		}
	}
	// With jitter the wait keeps at least half the rung and randomizes the rest.
	shrinkFailureRetryLadder(t, time.Second, 20*time.Second, true)
	for range 50 {
		got := failureRetryDelay(1)
		if got < 500*time.Millisecond || got >= time.Second {
			t.Fatalf("jittered first rung = %v, want in [500ms, 1s)", got)
		}
	}
}

func TestClientCompleteStreamConnectFailureLadderUnderNoneBackoff(t *testing.T) {
	cfg := testProviderConfigWithKeys("primary-prov", "primary-model", []string{"k1"})
	// retry_backoff: none — the ladder must pace the round regardless.
	disableRetryDelayForTest(cfg)
	impl := &recordingProvider{}
	impl.calls = []scriptedCall{
		{err: unresolvedHostErr()},
		{err: unresolvedHostErr()},
		{resp: &message.Response{Content: "recovered"}},
	}
	c := NewClient(cfg, impl, "primary-model", 4096, "sys")

	shrinkFailureRetryLadder(t, 10*time.Millisecond, 40*time.Millisecond, true)

	type retryStatus struct {
		at       time.Time
		deadline time.Time
	}
	var statuses []retryStatus
	cb := func(delta message.StreamDelta) {
		if delta.Status != nil && delta.Status.Type == message.StatusDeltaRetrying {
			statuses = append(statuses, retryStatus{at: time.Now(), deadline: delta.Status.Deadline})
		}
	}
	start := time.Now()
	resp, err := callCompleteStreamWithRetryForTest(
		c, context.Background(), cfg, impl, "primary-model", 4096, RequestTuning{}, "",
		[]message.Message{{Role: "user", Content: "hi"}}, nil, cb, false, nil, 0, &CallStatus{},
	)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("completeStreamWithRetry err = %v", err)
	}
	if resp == nil || resp.Content != "recovered" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if got := impl.CallCount(); got != 3 {
		t.Fatalf("provider calls = %d, want 3", got)
	}
	// Two floored waits: the first rung is at least half the 10ms base, the
	// second at least half of 20ms.
	if elapsed < 15*time.Millisecond {
		t.Fatalf("two connect-failed rounds completed in %v, want >= the ladder waits", elapsed)
	}
	if len(statuses) != 2 {
		t.Fatalf("retry statuses = %d, want 2", len(statuses))
	}
	for i, st := range statuses {
		if st.deadline.IsZero() {
			t.Fatalf("retry status %d carried no deadline", i)
		}
	}
}

func TestClientCompleteStreamConnectFailureLadderResetsAfterServerRound(t *testing.T) {
	synctest.Test(t, checkConnectFailureLadderResetAfterServerRound)
}

func checkConnectFailureLadderResetAfterServerRound(t *testing.T) {
	cfg := testProviderConfigWithKeys("primary-prov", "primary-model", []string{"k1"})
	disableRetryDelayForTest(cfg)
	impl := &recordingProvider{}
	impl.calls = []scriptedCall{
		{err: unresolvedHostErr()},
		{err: &APIError{StatusCode: 500, Message: "upstream overloaded"}},
		{err: unresolvedHostErr()},
		{resp: &message.Response{Content: "recovered"}},
	}
	c := NewClient(cfg, impl, "primary-model", 4096, "sys")

	// Jitter off: each rung is exact, so the second connect failure must wait
	// the first rung (10ms) again, not the second (20ms).
	shrinkFailureRetryLadder(t, 10*time.Millisecond, 40*time.Millisecond, false)

	type retryStatus struct {
		at       time.Time
		deadline time.Time
	}
	var statuses []retryStatus
	cb := func(delta message.StreamDelta) {
		if delta.Status != nil && delta.Status.Type == message.StatusDeltaRetrying {
			statuses = append(statuses, retryStatus{at: time.Now(), deadline: delta.Status.Deadline})
		}
	}
	resp, err := callCompleteStreamWithRetryForTest(
		c, context.Background(), cfg, impl, "primary-model", 4096, RequestTuning{}, "",
		[]message.Message{{Role: "user", Content: "hi"}}, nil, cb, false, nil, 0, &CallStatus{},
	)
	if err != nil {
		t.Fatalf("completeStreamWithRetry err = %v", err)
	}
	if resp == nil || resp.Content != "recovered" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if got := impl.CallCount(); got != 4 {
		t.Fatalf("provider calls = %d, want 4", got)
	}
	if len(statuses) != 3 {
		t.Fatalf("retry statuses = %d, want 3", len(statuses))
	}
	// The server responded in round two, so the ladder restarts: the wait
	// promised after the third round is the first rung again.
	for _, i := range []int{0, 2} {
		wait := statuses[i].deadline.Sub(statuses[i].at)
		if wait < 9*time.Millisecond || wait > 13*time.Millisecond {
			t.Fatalf("retry status %d promised %v, want the first rung (10ms)", i, wait)
		}
	}
}

func TestClientCompleteStreamAPIErrorRetryKeepsZeroDelay(t *testing.T) {
	cfg := testProviderConfigWithKeys("primary-prov", "primary-model", []string{"k1"})
	disableRetryDelayForTest(cfg)
	impl := &recordingProvider{}
	impl.calls = []scriptedCall{
		{err: &APIError{StatusCode: 500, Message: "upstream overloaded"}},
		{resp: &message.Response{Content: "recovered"}},
	}
	c := NewClient(cfg, impl, "primary-model", 4096, "sys")

	var statuses []message.StatusDelta
	cb := func(delta message.StreamDelta) {
		if delta.Status != nil {
			statuses = append(statuses, *delta.Status)
		}
	}
	resp, err := callCompleteStreamWithRetryForTest(
		c, context.Background(), cfg, impl, "primary-model", 4096, RequestTuning{}, "",
		[]message.Message{{Role: "user", Content: "hi"}}, nil, cb, false, nil, 0, &CallStatus{},
	)
	if err != nil {
		t.Fatalf("completeStreamWithRetry err = %v", err)
	}
	if resp == nil || resp.Content != "recovered" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	// An in-band API error reached the server: with backoff disabled the retry
	// round re-probes immediately and promises no countdown.
	for _, st := range statuses {
		if st.Type == message.StatusDeltaRetrying && !st.Deadline.IsZero() {
			t.Fatalf("non-connect retry status carried a deadline: %+v", st)
		}
	}
}

func TestClientCompleteStreamConnectFailureDoesNotDelayEarlierCoolingTarget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		primaryCfg := testProviderConfigWithKeys("primary-prov", "primary-model", []string{"k1"})
		if !primaryCfg.MarkRateLimitCooldown("k1", 20*time.Millisecond) {
			t.Fatal("expected to set the primary target's short rate-limit cooldown")
		}
		primaryImpl := &recordingProvider{calls: []scriptedCall{
			{resp: &message.Response{Content: "primary recovered"}},
		}}
		fallbackCfg := testProviderConfigWithKeys("fallback-prov", "fallback-model", []string{"k2"})
		disableRetryDelayForTest(fallbackCfg)
		fallbackImpl := &recordingProvider{calls: []scriptedCall{
			{err: unresolvedHostErr()},
		}}

		client := NewClient(primaryCfg, primaryImpl, "primary-model", 4096, "sys")
		client.SetModelPool([]FallbackModel{
			{ProviderConfig: primaryCfg, ProviderImpl: primaryImpl, ModelID: "primary-model", MaxTokens: 4096, ContextLimit: 128000},
			{ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: "fallback-model", MaxTokens: 4096, ContextLimit: 128000},
		}, 0)
		shrinkFailureRetryLadder(t, 120*time.Millisecond, 120*time.Millisecond, false)

		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		start := time.Now()
		resp, err := client.CompleteStream(ctx, []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("CompleteStream err = %v", err)
		}
		if resp == nil || resp.Content != "primary recovered" {
			t.Fatalf("unexpected response: %#v", resp)
		}
		if elapsed >= 100*time.Millisecond {
			t.Fatalf("earlier cooling target retried after %v, want before the sibling's 120ms connect deadline", elapsed)
		}
		if got := primaryImpl.CallCount(); got != 1 {
			t.Fatalf("primary calls = %d, want 1 after its cooldown", got)
		}
		if got := fallbackImpl.CallCount(); got != 1 {
			t.Fatalf("fallback calls = %d, want 1 while its connect deadline remains active", got)
		}
	})
}

// TestClientCompleteStreamConnectLadderIgnoresNeverSentSibling guards that a
// target's connect ladder still paces it when a sibling has no usable keys.
func TestClientCompleteStreamConnectLadderIgnoresNeverSentSibling(t *testing.T) {
	primaryCfg := testProviderConfigWithKeys("primary-prov", "primary-model", []string{"k1"})
	disableRetryDelayForTest(primaryCfg)
	primaryImpl := &recordingProvider{}
	primaryImpl.calls = []scriptedCall{
		{err: unresolvedHostErr()},
		{err: unresolvedHostErr()},
		{resp: &message.Response{Content: "recovered"}},
	}
	siblingCfg := testProviderConfigWithKeys("sibling-prov", "sibling-model", []string{"k-dead"})
	siblingCfg.mu.Lock()
	siblingCfg.keyStates[0].Invalid = true
	siblingCfg.mu.Unlock()
	siblingImpl := &recordingProvider{}

	client := NewClient(primaryCfg, primaryImpl, "primary-model", 4096, "sys")
	client.SetModelPool([]FallbackModel{
		{ProviderConfig: primaryCfg, ProviderImpl: primaryImpl, ModelID: "primary-model", MaxTokens: 4096, ContextLimit: 128000},
		{ProviderConfig: siblingCfg, ProviderImpl: siblingImpl, ModelID: "sibling-model", MaxTokens: 4096, ContextLimit: 128000},
	}, 0)

	shrinkFailureRetryLadder(t, 10*time.Millisecond, 40*time.Millisecond, true)

	var statuses []message.StatusDelta
	resp, err := client.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hi"}}, nil, func(delta message.StreamDelta) {
		// Round-delay statuses carry the promised wait; the fallback target's
		// own "fallback:" status is a target switch, not a pacing promise.
		if delta.Status != nil && delta.Status.Type == message.StatusDeltaRetrying && strings.HasPrefix(delta.Status.Detail, "round ") {
			statuses = append(statuses, *delta.Status)
		}
	})
	if err != nil {
		t.Fatalf("CompleteStream err = %v", err)
	}
	if resp == nil || resp.Content != "recovered" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if got := primaryImpl.CallCount(); got != 3 {
		t.Fatalf("primary calls = %d, want 3", got)
	}
	if got := siblingImpl.CallCount(); got != 0 {
		t.Fatalf("sibling calls = %d, want 0 (no usable keys)", got)
	}
	if len(statuses) != 2 {
		t.Fatalf("round retry statuses = %d, want 2", len(statuses))
	}
	for i, st := range statuses {
		if st.Deadline.IsZero() {
			t.Fatalf("round retry status %d carried no deadline: %+v", i, st)
		}
	}
}

// TestClientCompleteStreamConnectLadderResetsWhenSiblingReachesServer verifies
// that each target's ladder resets when that target reaches the server; a
// sibling's connection failure does not preserve the first target's failures.
func TestClientCompleteStreamConnectLadderResetsWhenSiblingReachesServer(t *testing.T) {
	// Both targets must become eligible at the same instant for the rotated
	// primary to win. Real time gives the sibling an earlier deadline.
	synctest.Test(t, checkConnectLadderReset)
}

func checkConnectLadderReset(t *testing.T) {
	primaryCfg := testProviderConfigWithKeys("primary-prov", "primary-model", []string{"k1"})
	disableRetryDelayForTest(primaryCfg)
	primaryImpl := &recordingProvider{}
	primaryImpl.calls = []scriptedCall{
		{err: &APIError{StatusCode: 500, Message: "upstream overloaded"}},
		{err: unresolvedHostErr()},
		{resp: &message.Response{Content: "recovered"}},
	}
	siblingCfg := testProviderConfigWithKeys("sibling-prov", "sibling-model", []string{"k2"})
	disableRetryDelayForTest(siblingCfg)
	siblingImpl := &recordingProvider{}
	siblingImpl.calls = []scriptedCall{
		{err: unresolvedHostErr()},
		{err: unresolvedHostErr()},
	}

	client := NewClient(primaryCfg, primaryImpl, "primary-model", 4096, "sys")
	client.SetModelPool([]FallbackModel{
		{ProviderConfig: primaryCfg, ProviderImpl: primaryImpl, ModelID: "primary-model", MaxTokens: 4096, ContextLimit: 128000},
		{ProviderConfig: siblingCfg, ProviderImpl: siblingImpl, ModelID: "sibling-model", MaxTokens: 4096, ContextLimit: 128000},
	}, 0)

	// Jitter off: each rung is exact, so primary's next connect wait must be
	// the first rung (10ms), not the second (20ms), after its 500 response.
	shrinkFailureRetryLadder(t, 10*time.Millisecond, 40*time.Millisecond, false)

	type retryStatus struct {
		at       time.Time
		deadline time.Time
	}
	var statuses []retryStatus
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	resp, err := client.CompleteStream(ctx, []message.Message{{Role: "user", Content: "hi"}}, nil, func(delta message.StreamDelta) {
		// Round-delay statuses carry the promised wait; the fallback target's
		// own "fallback:" status is a target switch, not a pacing promise.
		if delta.Status != nil && delta.Status.Type == message.StatusDeltaRetrying && strings.HasPrefix(delta.Status.Detail, "round ") {
			statuses = append(statuses, retryStatus{at: time.Now(), deadline: delta.Status.Deadline})
		}
	})
	if err != nil {
		t.Fatalf("CompleteStream err = %v", err)
	}
	if resp == nil || resp.Content != "recovered" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if got := primaryImpl.CallCount(); got != 3 {
		t.Fatalf("primary calls = %d, want 3", got)
	}
	if got := siblingImpl.CallCount(); got != 2 {
		t.Fatalf("sibling calls = %d, want 2: the fixed-order ring retries the sibling before the primary can recover", got)
	}
	if len(statuses) != 2 {
		t.Fatalf("round retry statuses = %d, want 2", len(statuses))
	}
	// Round one ended with a 500 from the primary: the server was reached, so
	// the immediate re-probe promises no countdown.
	if !statuses[0].deadline.IsZero() {
		t.Fatalf("server-round retry status promised %v, want no deadline", statuses[0].deadline)
	}
	// Round two failed connect-phase, but the ladder had been restarted, so
	// the promised wait is the first rung again.
	wait := statuses[1].deadline.Sub(statuses[1].at)
	if wait != 10*time.Millisecond {
		t.Fatalf("retry after the server round promised %v, want the first rung (10ms)", wait)
	}
}
