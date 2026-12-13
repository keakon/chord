package llm

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
)

func TestCompleteStreamEndpointFailureDoesNotDiscardDeferredTarget(t *testing.T) {
	transient := &APIError{StatusCode: 503, Message: "temporary overload"}
	notFound := &APIError{StatusCode: 404, Message: "model not found"}
	gone := &APIError{StatusCode: 410, Message: "model is gone"}
	recovered := &message.Response{Content: "fallback recovered"}
	for _, tc := range []struct {
		name          string
		fallbackRetry scriptedCall
		want          *message.Response
		wantErr       error
		wantCalls     int
		wantWait      time.Duration
	}{
		{"fallback recovers", scriptedCall{resp: recovered}, recovered, nil, 2, 300 * time.Millisecond},
		{"both endpoints fail", scriptedCall{err: gone}, nil, gone, 2, 300 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				makeConfig := func(name string, delayMS int) *ProviderConfig {
					return NewProviderConfig(name, config.ProviderConfig{
						Type:         config.ProviderTypeChatCompletions,
						RetryBackoff: config.RetryBackoffFixed,
						RetryDelayMS: new(delayMS),
					}, []string{"k1"})
				}
				primary := &recordingProvider{calls: []scriptedCall{{err: transient}, {err: notFound}}}
				fallback := &recordingProvider{calls: []scriptedCall{{err: transient}, tc.fallbackRetry}}
				c := NewClient(makeConfig("sample-a", 100), primary, "test-model", 4096, "sys")
				defer c.Close()
				c.SetFallbackModels([]FallbackModel{{
					ProviderConfig: makeConfig("sample-b", 300), ProviderImpl: fallback, ModelID: "test-model", MaxTokens: 4096,
				}})
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()

				start := time.Now()
				resp, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
				if !errors.Is(err, tc.wantErr) || (resp != nil) != (tc.want != nil) || resp != nil && resp.Content != tc.want.Content {
					t.Fatalf("response = %+v, error = %v; want %+v, %v", resp, err, tc.want, tc.wantErr)
				}
				if elapsed := time.Since(start); elapsed != tc.wantWait {
					t.Fatalf("elapsed = %v, want %v", elapsed, tc.wantWait)
				}
				if primary.CallCount() != 2 || fallback.CallCount() != tc.wantCalls {
					t.Fatalf("calls = (%d, %d), want (2, %d)", primary.CallCount(), fallback.CallCount(), tc.wantCalls)
				}
			})
		})
	}
}

func TestCompleteStreamEndpointFailureLeavesRecoverableTargets(t *testing.T) {
	notFound := &APIError{StatusCode: 404, Message: "model not found"}
	transient := &APIError{StatusCode: 503, Message: "temporary overload"}
	for _, tc := range []struct {
		name          string
		terminalFirst bool
		rejection     error
		cooling       bool
		noKeys        bool
	}{
		{name: "transient first"},
		{name: "terminal first", terminalFirst: true},
		{name: "configuration error", terminalFirst: true, rejection: markNonRetriable(errors.New("invalid configuration"))},
		{name: "parameter error last", rejection: &APIError{StatusCode: 503, Code: "invalid_argument"}},
		{name: "cooling sibling", terminalFirst: true, cooling: true},
		{name: "unavailable sibling", terminalFirst: true, noKeys: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const model = "test-model"
				terminalCfg := testProviderConfigWithKeys("sample-a", model, []string{"a"})
				siblingCfg := testProviderConfigWithKeys("sample-b", model, []string{"b"})
				disableRetryDelayForTest(terminalCfg)
				disableRetryDelayForTest(siblingCfg)
				terminal := &constantErrProvider{err: notFound}
				if tc.rejection != nil {
					terminal.err = tc.rejection
				}
				success := scriptedCall{resp: &message.Response{Content: "recovered"}}
				sibling := &recordingProvider{calls: []scriptedCall{{err: transient}, success}}
				wantCalls := 2
				wantNoUsableKeys := false
				if tc.cooling {
					siblingCfg.MarkCooldown("b", time.Second)
					sibling.calls = []scriptedCall{success}
					wantCalls = 1
				}
				if tc.noKeys {
					siblingCfg.MarkInvalidated("b")
					wantCalls, wantNoUsableKeys = 0, true
				}

				var startCfg, fallbackCfg = siblingCfg, terminalCfg
				var startImpl, fallbackImpl Provider = sibling, terminal
				if tc.terminalFirst {
					startCfg, fallbackCfg = terminalCfg, siblingCfg
					startImpl, fallbackImpl = terminal, sibling
				}
				c := NewClient(startCfg, startImpl, model, 4096, "sys")
				defer c.Close()
				c.SetFallbackModels([]FallbackModel{{
					ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: model, MaxTokens: 4096,
				}})
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				resp, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
				if wantNoUsableKeys {
					if _, ok := errors.AsType[*NoUsableKeysError](err); !ok {
						t.Fatalf("response=%+v error=%v, want no usable sibling keys", resp, err)
					}
				} else if err != nil || resp == nil || resp.Content != "recovered" {
					t.Fatalf("response=%+v error=%v, want successful sibling recovery", resp, err)
				}
				if terminal.calls != 1 || sibling.CallCount() != wantCalls {
					t.Fatalf("calls=(%d,%d), want (1,%d)", terminal.calls, sibling.CallCount(), wantCalls)
				}
			})
		})
	}
}

// A provider-scoped parameter rejection (a nonstandard field one relay refuses
// but another accepts) must not end the request while a sibling target is still
// retriable, so the pool can recover instead of surfacing a terminal error.
func TestTerminalPoolFailureKeepsRetrying(t *testing.T) {
	t.Parallel()
	relay := testCompatibleResponsesProviderConfigWithKeys("relay-a", "gpt-test", []string{"k1"})
	official := testOfficialOpenAIProviderConfigWithKeys("official", "gpt-test", []string{"k1"})

	param400 := &APIError{StatusCode: 400, Type: "invalid_parameter", Message: "bad response status code 400"}
	structural400 := &APIError{StatusCode: 400, Message: "invalid tool schema"}
	structural400WithCode := &APIError{StatusCode: 400, Code: "INVALID_ARGUMENT", Type: "invalid_request_error", Message: "invalid tool schema"}
	contract400 := &APIError{StatusCode: 400, Code: invalidResponsesRequestCode, Message: "unsupported request shape"}
	contextLength400 := &APIError{StatusCode: 400, Code: "context_length_exceeded", Message: "prompt is too long"}
	notFound := &APIError{StatusCode: 404, Message: "no such model"}

	cases := []struct {
		name              string
		provider          *ProviderConfig
		err               error
		retriableSiblings int
		want              bool
	}{
		{"param400 relay with retriable sibling", relay, param400, 1, true},
		{"param400 relay with no retriable sibling", relay, param400, 0, false},
		{"param400 trusted provider", official, param400, 1, false},
		{"text-only schema signal is not a relay rejection", relay, structural400, 1, false},
		{"structured request error remains route-scoped", relay, structural400WithCode, 1, true},
		{"relay client-contract refusal is request-scoped", relay, contract400, 1, false},
		{"context length is request-scoped", relay, contextLength400, 1, false},
		{"endpoint refusal is not a relay rejection", relay, notFound, 1, false},
		{"non-API error is not withheld", relay, context.DeadlineExceeded, 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := terminalPoolFailureKeepsRetrying(tc.provider, tc.err, tc.retriableSiblings); got != tc.want {
				t.Fatalf("terminalPoolFailureKeepsRetrying = %v, want %v", got, tc.want)
			}
		})
	}
}

// A cooling target never reaches the wire, but its window can end during a
// later round; it must still count as a retriable sibling for the withholding
// decision, otherwise the terminal error ends the request before the pool can
// probe that target again.
func TestStreamRoundAttemptSummaryCountsCoolingSiblingWithoutRequestAttempt(t *testing.T) {
	t.Parallel()
	cfg := testCompatibleResponsesProviderConfigWithKeys("relay-a", "gpt-test", []string{"k1"})
	var summary streamRoundAttemptSummary
	summary.record(streamTargetAttemptResult{
		lastErr:         &AllKeysCoolingError{},
		lastErrProvider: cfg,
	})
	if summary.retriableTargets != 1 {
		t.Fatalf("retriableTargets = %d, want 1 for a cooling sibling", summary.retriableTargets)
	}
	if summary.attemptedTargets != 0 {
		t.Fatalf("attemptedTargets = %d, want 0 for a target that never reached the wire", summary.attemptedTargets)
	}
}

// The pool must keep retrying rounds when a relay rejects a request the start
// target is still retriable on, and recover on the next round.
func TestCompleteStreamTerminalRelay400KeepsRetryingWhileSiblingRetriable(t *testing.T) {
	startCfg := testCompatibleResponsesProviderConfigWithKeys("relay-a", "gpt-test", []string{"k1"})
	disableRetryDelayForTest(startCfg)
	fallbackCfg := testCompatibleResponsesProviderConfigWithKeys("relay-b", "gpt-test", []string{"k2"})
	disableRetryDelayForTest(fallbackCfg)
	startImpl := &recordingProvider{calls: []scriptedCall{
		{err: &APIError{StatusCode: 503, Message: "temporary overload"}},
		{resp: &message.Response{Content: "ok after sibling probe"}},
	}}
	fallbackImpl := &recordingProvider{calls: []scriptedCall{
		{err: &APIError{StatusCode: 400, Type: "invalid_parameter", Message: "bad response status code 400"}},
	}}
	c := NewClient(startCfg, startImpl, "gpt-test", 4096, "sys")
	c.SetFallbackModels([]FallbackModel{{
		ProviderConfig: fallbackCfg,
		ProviderImpl:   fallbackImpl,
		ModelID:        "gpt-test",
		MaxTokens:      4096,
		ContextLimit:   128000,
	}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := c.CompleteStream(ctx, []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream returned error: %v", err)
	}
	if resp == nil || resp.Content != "ok after sibling probe" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if got := startImpl.CallCount(); got != 2 {
		t.Fatalf("start provider calls = %d, want 2 (retriable round 1 + success round 2)", got)
	}
	if got := fallbackImpl.CallCount(); got != 1 {
		t.Fatalf("fallback provider calls = %d, want 1 (probed once in round 1)", got)
	}
}

// When every attempted target fails with a terminal request-shape error the
// request still stops, so a genuinely malformed request cannot loop.
func TestCompleteStreamTerminalRelay400StopsWhenAllTargetsTerminal(t *testing.T) {
	startCfg := testCompatibleResponsesProviderConfigWithKeys("relay-a", "gpt-test", []string{"k1"})
	disableRetryDelayForTest(startCfg)
	fallbackCfg := testCompatibleResponsesProviderConfigWithKeys("relay-b", "gpt-test", []string{"k2"})
	disableRetryDelayForTest(fallbackCfg)
	terminal400 := &APIError{StatusCode: 400, Type: "invalid_parameter", Message: "bad response status code 400"}
	startImpl := &constantErrProvider{err: terminal400}
	fallbackImpl := &constantErrProvider{err: terminal400}
	c := NewClient(startCfg, startImpl, "gpt-test", 4096, "sys")
	c.SetFallbackModels([]FallbackModel{{
		ProviderConfig: fallbackCfg,
		ProviderImpl:   fallbackImpl,
		ModelID:        "gpt-test",
		MaxTokens:      4096,
		ContextLimit:   128000,
	}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := c.CompleteStream(ctx, []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err == nil {
		t.Fatalf("CompleteStream err = nil, want the terminal 400; resp=%#v", resp)
	}
	if _, ok := errors.AsType[*APIError](err); !ok {
		t.Fatalf("CompleteStream err = %v, want *APIError", err)
	}
	if startImpl.calls != 1 || fallbackImpl.calls != 1 {
		t.Fatalf("provider calls = (%d, %d), want (1, 1): all-terminal targets must stop after one round", startImpl.calls, fallbackImpl.calls)
	}
}

// Target-scoped refusals must not be returned as full-round request defects.
func TestRequestDefectClassification(t *testing.T) {
	t.Parallel()
	relay := testCompatibleResponsesProviderConfigWithKeys("relay-a", "gpt-test", []string{"k1"})
	official := testOfficialOpenAIProviderConfigWithKeys("official", "gpt-test", []string{"k1"})

	cases := []struct {
		name     string
		provider *ProviderConfig
		err      error
		want     bool
	}{
		{"text-only 400 on a relay is not a request defect", relay, &APIError{StatusCode: 400, Message: "invalid tool schema"}, false},
		{"structured relay refusal stays route-scoped", relay, &APIError{StatusCode: 400, Code: "INVALID_ARGUMENT", Type: "invalid_request_error", Message: "invalid tool schema"}, false},
		{"relay client-contract refusal", relay, &APIError{StatusCode: 400, Code: invalidResponsesRequestCode, Message: "unsupported request shape"}, true},
		{"400 on a trusted provider", official, &APIError{StatusCode: 400, Message: "invalid tool schema"}, true},
		{"relay-scoped param 400 stays withheld", relay, &APIError{StatusCode: 400, Type: "invalid_parameter", Message: "bad response status code 400"}, false},
		{"param 400 from a trusted provider", official, &APIError{StatusCode: 400, Type: "invalid_parameter", Message: "bad response status code 400"}, true},
		{"endpoint-scoped 404", relay, &APIError{StatusCode: 404, Message: "no such model"}, false},
		{"replay evidence echo is target-scoped", relay, &ReplayEvidenceEchoError{}, false},
		{"context length is handled by the round pathway", relay, &APIError{StatusCode: 400, Code: "context_length_exceeded", Message: "prompt is too long"}, false},
		{"transient 503", relay, &APIError{StatusCode: 503, Message: "temporary overload"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := requestDefect(tc.provider, tc.err); got != tc.want {
				t.Fatalf("requestDefect = %v, want %v", got, tc.want)
			}
		})
	}
}

// After a request defect, wait for recoverable siblings but do not retry that target.
func TestCompleteStreamRequestDefectWaitsForSiblingBeforeReturning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const model = "test-model"
		startCfg := testProviderConfigWithKeys("sample-a", model, []string{"a"})
		fallbackCfg := testProviderConfigWithKeys("sample-b", model, []string{"b"})
		disableRetryDelayForTest(startCfg)
		disableRetryDelayForTest(fallbackCfg)
		fallbackCfg.MarkCooldown("b", time.Second)
		requestDefect := &APIError{StatusCode: 503, Code: "missing_required_parameter", Message: "missing required parameter"}
		startImpl := &constantErrProvider{err: requestDefect}
		fallbackImpl := &recordingProvider{calls: []scriptedCall{{
			err: &APIError{StatusCode: 404, Message: "model not found"},
		}}}
		c := NewClient(startCfg, startImpl, model, 4096, "sys")
		defer c.Close()
		c.SetFallbackModels([]FallbackModel{{
			ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: model, MaxTokens: 4096,
		}})

		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		resp, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hi"}}, nil, nil)
		if !errors.Is(err, requestDefect) || resp != nil {
			t.Fatalf("CompleteStream response=%+v error=%v, want the original request defect", resp, err)
		}
		if startImpl.calls != 1 || fallbackImpl.CallCount() != 1 {
			t.Fatalf("provider calls=(%d,%d), want (1,1): skip the defective target and try the deferred sibling once", startImpl.calls, fallbackImpl.CallCount())
		}
	})
}

func TestCompleteStreamRequestDefectWaitsForCoolingSibling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const model = "test-model"
		startCfg := testProviderConfigWithKeys("sample-a", model, []string{"a"})
		fallbackCfg := testProviderConfigWithKeys("sample-b", model, []string{"b"})
		disableRetryDelayForTest(startCfg)
		disableRetryDelayForTest(fallbackCfg)
		fallbackCfg.MarkCooldown("b", time.Second)
		startImpl := &constantErrProvider{err: &APIError{
			StatusCode: 503, Code: "missing_required_parameter", Message: "missing required parameter",
		}}
		fallbackImpl := &recordingProvider{calls: []scriptedCall{{
			resp: &message.Response{Content: "recovered"},
		}}}
		c := NewClient(startCfg, startImpl, model, 4096, "sys")
		defer c.Close()
		c.SetFallbackModels([]FallbackModel{{
			ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: model, MaxTokens: 4096,
		}})

		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		resp, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
		if err != nil || resp == nil || resp.Content != "recovered" {
			t.Fatalf("response=%+v error=%v, want recovery from the cooling sibling", resp, err)
		}
		if startImpl.calls != 1 || fallbackImpl.CallCount() != 1 {
			t.Fatalf("provider calls=(%d,%d), want (1,1)", startImpl.calls, fallbackImpl.CallCount())
		}
	})
}

// A structured request rejection stops after every route returns the same
// terminal request error.
func TestCompleteStreamStructured400StopsWhenAllTargetsReject(t *testing.T) {
	startCfg := testCompatibleResponsesProviderConfigWithKeys("relay-a", "gpt-test", []string{"k1"})
	disableRetryDelayForTest(startCfg)
	fallbackCfg := testCompatibleResponsesProviderConfigWithKeys("relay-b", "gpt-test", []string{"k2"})
	disableRetryDelayForTest(fallbackCfg)
	terminal400 := &APIError{StatusCode: 400, Code: "invalid_argument", Message: "invalid tool schema"}
	startImpl := &constantErrProvider{err: terminal400}
	fallbackImpl := &constantErrProvider{err: terminal400}
	c := NewClient(startCfg, startImpl, "gpt-test", 4096, "sys")
	c.SetFallbackModels([]FallbackModel{{
		ProviderConfig: fallbackCfg,
		ProviderImpl:   fallbackImpl,
		ModelID:        "gpt-test",
		MaxTokens:      4096,
		ContextLimit:   128000,
	}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := c.CompleteStream(ctx, []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err == nil {
		t.Fatalf("CompleteStream err = nil, want the structured 400; resp=%#v", resp)
	}
	if startImpl.calls != 1 || fallbackImpl.calls != 1 {
		t.Fatalf("provider calls = (%d, %d), want (1, 1): every route returned the same request defect", startImpl.calls, fallbackImpl.calls)
	}
}

func TestCompleteStreamRequestDefectAllowsSiblingSuccess(t *testing.T) {
	startCfg := testCompatibleResponsesProviderConfigWithKeys("sample-a", "test-model", []string{"k1"})
	fallbackCfg := testCompatibleResponsesProviderConfigWithKeys("sample-b", "test-model", []string{"k2"})
	startImpl := &constantErrProvider{err: &APIError{StatusCode: 400, Code: "invalid_argument", Message: "invalid tool schema"}}
	fallbackImpl := &recordingProvider{calls: []scriptedCall{{resp: &message.Response{Content: "hello"}}}}
	c := NewClient(startCfg, startImpl, "test-model", 4096, "sys")
	defer c.Close()
	c.SetFallbackModels([]FallbackModel{{ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: "test-model", MaxTokens: 4096}})
	resp, err := c.CompleteStream(context.Background(), []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
	if err != nil || resp == nil || resp.Content != "hello" || startImpl.calls != 1 || fallbackImpl.CallCount() != 1 {
		t.Fatalf("resp=%+v err=%v; want full-round sibling success", resp, err)
	}
}

func TestCompleteStreamContextLengthErrorDoesNotBlockTransientSiblingRetry(t *testing.T) {
	startCfg := testCompatibleResponsesProviderConfigWithKeys("sample-a", "test-model", []string{"k1"})
	fallbackCfg := testCompatibleResponsesProviderConfigWithKeys("sample-b", "test-model", []string{"k2"})
	disableRetryDelayForTest(startCfg)
	disableRetryDelayForTest(fallbackCfg)
	startImpl := &recordingProvider{calls: []scriptedCall{
		{err: &APIError{StatusCode: 500, Message: "Internal Server Error"}},
		{resp: &message.Response{Content: "recovered"}},
	}}
	fallbackImpl := &constantErrProvider{err: &ContextLengthExceededError{ProviderMessage: "input exceeds context window"}}
	c := NewClient(startCfg, startImpl, "test-model", 4096, "sys")
	defer c.Close()
	c.SetFallbackModels([]FallbackModel{{ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: "test-model", MaxTokens: 4096}})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
	if err != nil || resp == nil || resp.Content != "recovered" {
		t.Fatalf("response=%+v error=%v, want recovery despite one model's context limit", resp, err)
	}
	if startImpl.CallCount() != 2 || fallbackImpl.calls < 1 {
		t.Fatalf("calls=(%d,%d), want the transient provider retried while preserving the context failure", startImpl.CallCount(), fallbackImpl.calls)
	}
}

func TestCompleteStreamWithheldRelayRejectionSurvivesTransientRounds(t *testing.T) {
	startCfg := testCompatibleResponsesProviderConfigWithKeys("sample-a", "test-model", []string{"k1"})
	fallbackCfg := testCompatibleResponsesProviderConfigWithKeys("sample-b", "test-model", []string{"k2"})
	disableRetryDelayForTest(startCfg)
	disableRetryDelayForTest(fallbackCfg)
	terminal := &APIError{StatusCode: 400, Type: "invalid_parameter", Message: "unsupported parameter"}
	transient := &APIError{StatusCode: 503, Message: "temporary overload"}
	startImpl := &recordingProvider{calls: []scriptedCall{
		{err: transient},
		{err: transient},
		{err: transient},
		{resp: &message.Response{Content: "recovered"}},
	}}
	fallbackImpl := &recordingProvider{calls: []scriptedCall{{err: terminal}}}
	c := NewClient(startCfg, startImpl, "test-model", 4096, "sys")
	defer c.Close()
	c.SetFallbackModels([]FallbackModel{{ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: "test-model", MaxTokens: 4096}})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	resp, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
	if err != nil || resp == nil || resp.Content != "recovered" {
		t.Fatalf("response=%+v error=%v calls=(%d,%d), want recovery while preserving the relay rejection", resp, err, startImpl.CallCount(), fallbackImpl.CallCount())
	}
	if startImpl.CallCount() != 4 || fallbackImpl.CallCount() != 1 {
		t.Fatalf("calls=(%d,%d), want only the transient target retried", startImpl.CallCount(), fallbackImpl.CallCount())
	}
}

func TestCompleteStreamWithheldRelayRejectionWaitsPastPreviousBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		startCfg := testCompatibleResponsesProviderConfigWithKeys("sample-a", "test-model", []string{"k1"})
		fallbackCfg := testCompatibleResponsesProviderConfigWithKeys("sample-b", "test-model", []string{"k2"})
		disableRetryDelayForTest(startCfg)
		disableRetryDelayForTest(fallbackCfg)
		terminal := &APIError{StatusCode: 400, Type: "invalid_parameter", Message: "unsupported parameter"}
		startImpl := &constantErrProvider{err: terminal}
		fallbackImpl := &recordingProvider{calls: []scriptedCall{
			{err: &APIError{StatusCode: 429, Message: "rate limit", RetryAfter: 3 * time.Minute}},
			{resp: &message.Response{Content: "recovered after cooldown"}},
		}}
		c := NewClient(startCfg, startImpl, "test-model", 4096, "sys")
		defer c.Close()
		c.SetFallbackModels([]FallbackModel{{ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: "test-model", MaxTokens: 4096}})

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		defer cancel()
		started := time.Now()
		resp, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
		if err != nil || resp == nil || resp.Content != "recovered after cooldown" {
			t.Fatalf("response=%+v error=%v, want recovery after the sibling cooldown", resp, err)
		}
		if elapsed := time.Since(started); elapsed < 3*time.Minute {
			t.Fatalf("elapsed=%v, want retry to wait beyond the former two-minute budget", elapsed)
		}
		if startImpl.calls != 1 || fallbackImpl.CallCount() != 2 {
			t.Fatalf("calls=(%d,%d), want one rejection and sibling recovery", startImpl.calls, fallbackImpl.CallCount())
		}
	})
}

func TestCompleteStreamWithheldRelayRejectionStopsWhenSiblingIsTerminal(t *testing.T) {
	startCfg := testCompatibleResponsesProviderConfigWithKeys("sample-a", "test-model", []string{"k1"})
	fallbackCfg := testCompatibleResponsesProviderConfigWithKeys("sample-b", "test-model", []string{"k2"})
	disableRetryDelayForTest(startCfg)
	disableRetryDelayForTest(fallbackCfg)
	terminalRelay := &APIError{StatusCode: 400, Type: "invalid_parameter", Message: "unsupported parameter"}
	startImpl := &recordingProvider{calls: []scriptedCall{{err: terminalRelay}, {err: terminalRelay}}}
	fallbackImpl := &recordingProvider{calls: []scriptedCall{
		{err: &APIError{StatusCode: 503, Message: "temporary overload"}},
		{err: &APIError{StatusCode: 404, Message: "model not found"}},
	}}
	c := NewClient(startCfg, startImpl, "test-model", 4096, "sys")
	defer c.Close()
	c.SetFallbackModels([]FallbackModel{{ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: "test-model", MaxTokens: 4096}})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
	if !errors.Is(err, terminalRelay) {
		t.Fatalf("CompleteStream error = %v, want the withheld relay rejection after sibling exhaustion", err)
	}
	if startImpl.CallCount() < 1 || fallbackImpl.CallCount() != 2 {
		t.Fatalf("calls=(%d,%d), want the sibling tried until its terminal response", startImpl.CallCount(), fallbackImpl.CallCount())
	}
}

func TestCompleteStreamWithheldRelayRejectionCancellationWins(t *testing.T) {
	startCfg := testCompatibleResponsesProviderConfigWithKeys("sample-a", "test-model", []string{"k1"})
	fallbackCfg := testCompatibleResponsesProviderConfigWithKeys("sample-b", "test-model", []string{"k2"})
	disableRetryDelayForTest(startCfg)
	disableRetryDelayForTest(fallbackCfg)
	startImpl := &constantErrProvider{err: &APIError{StatusCode: 400, Type: "invalid_parameter", Message: "unsupported parameter"}}
	fallbackImpl := &constantErrProvider{err: &APIError{StatusCode: 503, Message: "temporary overload"}}
	c := NewClient(startCfg, startImpl, "test-model", 4096, "sys")
	defer c.Close()
	c.SetFallbackModels([]FallbackModel{{ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: "test-model", MaxTokens: 4096}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, func(d message.StreamDelta) {
		if d.Status != nil && d.Status.Type == message.StatusDeltaRetrying && d.Status.Detail == "round 2" {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) || startImpl.calls != 1 || fallbackImpl.calls != 1 {
		t.Fatalf("err=%v calls=(%d,%d), want cancellation before another round", err, startImpl.calls, fallbackImpl.calls)
	}
}
