package llm

import (
	"context"
	"errors"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
)

func TestCompleteStreamContextLengthRetriesDifferentModelAfterSharedProviderDialFailure(t *testing.T) {
	const (
		modelA = "test-model-a"
		modelB = "test-model-b"
	)
	sharedCfg := NewProviderConfig("sample-shared", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			modelA: {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
			modelB: {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
		},
	}, []string{"shared-key"})
	disableRetryDelayForTest(sharedCfg)
	contextErr := &APIError{StatusCode: 400, Code: "context_length_exceeded", Message: "prompt is too long"}
	startImpl := &recordingProvider{calls: []scriptedCall{
		{err: contextErr},
		{err: contextErr},
		{err: contextErr},
		{err: contextErr},
		{err: contextErr},
		{err: contextErr},
	}}
	fallbackImpl := &recordingProvider{calls: []scriptedCall{
		{err: &net.OpError{Op: "dial", Err: errors.New("temporary connection failure")}},
		{resp: &message.Response{Content: "recovered from sibling model"}},
	}}
	c := NewClient(sharedCfg, startImpl, modelA, 4096, "sys")
	defer c.Close()
	c.SetFallbackModels([]FallbackModel{{
		ProviderConfig: sharedCfg, ProviderImpl: fallbackImpl, ModelID: modelB, MaxTokens: 4096, ContextLimit: 128000,
	}})

	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	resp, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
	if err != nil || resp == nil || resp.Content != "recovered from sibling model" {
		t.Fatalf("response=%+v error=%v, want success from the sibling model after its dial retry", resp, err)
	}
	if fallbackImpl.CallCount() != 2 {
		t.Fatalf("sibling model calls = %d, want 2 (dial failure followed by success)", fallbackImpl.CallCount())
	}
	if startImpl.CallCount() == 0 {
		t.Fatal("initial model was not attempted")
	}
}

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

func TestCompleteStreamThreeModelContextLengthFallbackSnapshotsStayIsolated(t *testing.T) {
	const (
		modelA = "test-model-a"
		modelB = "test-model-b"
		modelC = "test-model-c"
	)
	contextErr := &APIError{StatusCode: 400, Code: "context_length_exceeded", Message: "prompt is too long"}
	transientErr := &APIError{StatusCode: 503, Message: "temporary overload"}
	original := []message.Message{{Role: message.RoleUser, Content: "hello"}}
	reminder := message.Message{Role: message.RoleUser, Content: "Fixed reminder"}

	for _, tc := range []struct {
		name          string
		siblingErr    error
		wantCalls     int
		wantAllFailed bool
	}{
		{name: "all targets exceed context length", siblingErr: contextErr, wantCalls: 1, wantAllFailed: true},
		{name: "A exceeds while B and C remain transient", siblingErr: transientErr, wantCalls: contextLengthRecoveryStreakRounds},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newCalls := func(err error) []scriptedCall {
				calls := make([]scriptedCall, 6)
				for i := range calls {
					calls[i].err = err
				}
				return calls
			}
			aCfg := testProviderConfigWithKeys("sample-a", modelA, []string{"a"})
			bCfg := testProviderConfigWithKeys("sample-b", modelB, []string{"b"})
			cCfg := testProviderConfigWithKeys("sample-c", modelC, []string{"c"})
			disableRetryDelayForTest(aCfg)
			disableRetryDelayForTest(bCfg)
			disableRetryDelayForTest(cCfg)
			aImpl := &recordingProvider{calls: newCalls(contextErr)}
			bImpl := &recordingProvider{calls: newCalls(tc.siblingErr)}
			cImpl := &recordingProvider{calls: newCalls(tc.siblingErr)}
			client := NewClient(aCfg, aImpl, modelA, 4096, "sys")
			defer client.Close()
			client.SetFallbackModels([]FallbackModel{
				{ProviderConfig: bCfg, ProviderImpl: bImpl, ModelID: modelB, MaxTokens: 4096, ContextLimit: 128000},
				{ProviderConfig: cCfg, ProviderImpl: cImpl, ModelID: modelC, MaxTokens: 4096, ContextLimit: 128000},
			})
			options := CompleteStreamOptions{
				BeforeFallback: func(_ context.Context, msgs []message.Message, target FallbackModel) (*RequestSnapshot, error) {
					switch target.ModelID {
					case modelB:
						snapshotMessages := append(cloneMessagesForTest(msgs), reminder)
						return &RequestSnapshot{Messages: snapshotMessages}, nil
					case modelC:
						return &RequestSnapshot{Messages: cloneMessagesForTest(original)}, nil
					default:
						t.Fatalf("unexpected fallback model %q", target.ModelID)
						return nil, nil
					}
				},
			}

			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			_, err := client.CompleteStreamWithOptions(ctx, original, nil, nil, options)
			if tc.wantAllFailed {
				if _, ok := errors.AsType[*AllAttemptedCandidatesContextLengthExceededError](err); !ok ||
					!IsAllAttemptedCandidatesContextLengthExceeded(err) {
					t.Fatalf("error = %v, want strict AllAttempted context-length error", err)
				}
				if _, ok := errors.AsType[*MixedCandidatesContextLengthExceededError](err); ok {
					t.Fatalf("error = %v, want AllAttempted rather than Mixed", err)
				}
			} else {
				if _, ok := errors.AsType[*MixedCandidatesContextLengthExceededError](err); !ok ||
					IsAllAttemptedCandidatesContextLengthExceeded(err) {
					t.Fatalf("error = %v, want Mixed context-length error", err)
				}
			}

			assertMessages := func(name string, provider *recordingProvider, want []message.Message) {
				t.Helper()
				provider.mu.Lock()
				got := make([][]message.Message, len(provider.messages))
				for i := range provider.messages {
					got[i] = cloneMessagesForTest(provider.messages[i])
				}
				provider.mu.Unlock()
				if len(got) != tc.wantCalls {
					t.Fatalf("%s calls = %d, want %d", name, len(got), tc.wantCalls)
				}
				for i, messages := range got {
					if len(messages) != len(want) {
						t.Fatalf("%s attempt %d messages = %#v, want %#v", name, i+1, messages, want)
					}
					for j := range want {
						if messages[j].Role != want[j].Role || messages[j].Content != want[j].Content {
							t.Fatalf("%s attempt %d messages = %#v, want %#v", name, i+1, messages, want)
						}
					}
				}
			}
			assertMessages("model A", aImpl, original)
			assertMessages("model B", bImpl, []message.Message{original[0], reminder})
			assertMessages("model C", cImpl, original)
		})
	}
}

func TestCompleteStreamTwoModelContextLengthFallbackSnapshotsStayIsolated(t *testing.T) {
	const (
		modelA = "test-model-a"
		modelB = "test-model-b"
	)
	contextErr := &APIError{StatusCode: 400, Code: "context_length_exceeded", Message: "prompt is too long"}
	transientErr := &APIError{StatusCode: 503, Message: "temporary overload"}
	original := []message.Message{{Role: message.RoleUser, Content: "Summarize the report."}}
	reminder := message.Message{Role: message.RoleUser, Content: "Context pressure reminder: keep the summary concise."}

	for _, tc := range []struct {
		name       string
		siblingErr error
		wantMixed  bool
		maxRounds  int
	}{
		{
			name:       "A exceeds context while B remains transient",
			siblingErr: transientErr,
			wantMixed:  true,
			maxRounds:  contextLengthRecoveryStreakRounds,
		},
		{
			name:       "both targets exceed context length",
			siblingErr: contextErr,
			maxRounds:  2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newCalls := func(err error) []scriptedCall {
				calls := make([]scriptedCall, contextLengthRecoveryStreakRounds+1)
				for i := range calls {
					calls[i].err = err
				}
				return calls
			}
			aCfg := testProviderConfigWithKeys("sample-a", modelA, []string{"a"})
			bCfg := testProviderConfigWithKeys("sample-b", modelB, []string{"b"})
			disableRetryDelayForTest(aCfg)
			disableRetryDelayForTest(bCfg)
			aImpl := &recordingProvider{calls: newCalls(contextErr)}
			bImpl := &recordingProvider{calls: newCalls(tc.siblingErr)}
			client := NewClient(aCfg, aImpl, modelA, 4096, "sys")
			defer client.Close()
			client.SetFallbackModels([]FallbackModel{{
				ProviderConfig: bCfg, ProviderImpl: bImpl, ModelID: modelB, MaxTokens: 4096, ContextLimit: 128000,
			}})
			options := CompleteStreamOptions{
				BeforeRetryRound: func(_ context.Context, _ []message.Message) (*RequestSnapshot, error) {
					return &RequestSnapshot{Messages: cloneMessagesForTest(original)}, nil
				},
				BeforeFallback: func(_ context.Context, msgs []message.Message, target FallbackModel) (*RequestSnapshot, error) {
					if target.ModelID != modelB {
						t.Fatalf("unexpected fallback model %q", target.ModelID)
					}
					snapshotMessages := append(cloneMessagesForTest(msgs), reminder)
					return &RequestSnapshot{Messages: snapshotMessages}, nil
				},
			}

			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			_, err := client.CompleteStreamWithOptions(ctx, original, nil, nil, options)
			if tc.wantMixed {
				if _, ok := errors.AsType[*MixedCandidatesContextLengthExceededError](err); !ok ||
					IsAllAttemptedCandidatesContextLengthExceeded(err) {
					t.Fatalf("error = %v, want Mixed rather than AllAttempted context-length error", err)
				}
			} else {
				if _, ok := errors.AsType[*AllAttemptedCandidatesContextLengthExceededError](err); !ok ||
					!IsAllAttemptedCandidatesContextLengthExceeded(err) {
					t.Fatalf("error = %v, want strict AllAttempted context-length error", err)
				}
				if _, ok := errors.AsType[*MixedCandidatesContextLengthExceededError](err); ok {
					t.Fatalf("error = %v, want AllAttempted rather than Mixed", err)
				}
			}

			assertMessages := func(name string, provider *recordingProvider, want []message.Message, wantCalls int) {
				t.Helper()
				provider.mu.Lock()
				got := make([][]message.Message, len(provider.messages))
				for i := range provider.messages {
					got[i] = cloneMessagesForTest(provider.messages[i])
				}
				provider.mu.Unlock()
				if len(got) != wantCalls {
					t.Fatalf("%s calls = %d, want %d", name, len(got), wantCalls)
				}
				for i, messages := range got {
					if len(messages) != len(want) {
						t.Fatalf("%s attempt %d messages = %#v, want %#v", name, i+1, messages, want)
					}
					for j := range want {
						if messages[j].Role != want[j].Role || messages[j].Content != want[j].Content {
							t.Fatalf("%s attempt %d messages = %#v, want %#v", name, i+1, messages, want)
						}
					}
				}
			}

			aCalls, bCalls := aImpl.CallCount(), bImpl.CallCount()
			if tc.wantMixed {
				if aCalls != contextLengthRecoveryStreakRounds || bCalls != contextLengthRecoveryStreakRounds {
					t.Fatalf("calls = (%d, %d), want %d real attempts per target", aCalls, bCalls, contextLengthRecoveryStreakRounds)
				}
			} else if aCalls == 0 || aCalls != bCalls || aCalls > tc.maxRounds {
				t.Fatalf("calls = (%d, %d), want matching attempts in 1..%d rounds", aCalls, bCalls, tc.maxRounds)
			}
			assertMessages("model A", aImpl, original, aCalls)
			assertMessages("model B", bImpl, []message.Message{original[0], reminder}, bCalls)
		})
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

func TestCompleteStreamContextLengthWaitsForLongRetryAfterSibling(t *testing.T) {
	for _, tc := range []struct {
		name string
		keys []string
	}{
		{name: "provider with API key", keys: []string{"b"}},
		{name: "keyless provider"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				startCfg := testProviderConfigWithKeys("sample-a", "test-model", []string{"a"})
				fallbackCfg := testProviderConfigWithKeys("sample-b", "test-model", tc.keys)
				disableRetryDelayForTest(startCfg)
				disableRetryDelayForTest(fallbackCfg)
				if fallbackCfg.KeyCount() != len(tc.keys) {
					t.Fatalf("fallback key count = %d, want %d", fallbackCfg.KeyCount(), len(tc.keys))
				}
				startImpl := &constantErrProvider{err: &APIError{StatusCode: 400, Code: "context_length_exceeded", Message: "prompt is too long"}}
				fallbackImpl := &recordingProvider{calls: []scriptedCall{
					{err: &APIError{StatusCode: 429, Message: "rate limited", RetryAfter: 150 * time.Second}},
					{resp: &message.Response{Content: "recovered after long retry-after"}},
				}}
				client := NewClient(startCfg, startImpl, "test-model", 4096, "sys")
				defer client.Close()
				client.SetFallbackModels([]FallbackModel{{ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: "test-model", MaxTokens: 4096, ContextLimit: 128000}})

				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
				defer cancel()
				started := time.Now()
				resp, err := client.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
				if err != nil || resp == nil || resp.Content != "recovered after long retry-after" {
					t.Fatalf("response=%+v error=%v, want recovery after the sibling Retry-After window", resp, err)
				}
				if elapsed := time.Since(started); elapsed < 150*time.Second {
					t.Fatalf("elapsed = %v, want the 150s ordinary Retry-After to elapse before the next real attempt", elapsed)
				}
				if startImpl.calls != 3 || fallbackImpl.CallCount() != 2 {
					t.Fatalf("calls=(%d,%d), want (3,2)", startImpl.calls, fallbackImpl.CallCount())
				}
			})
		})
	}
}

func TestCompleteStreamContextLengthDoesNotEscalateBeforeTransientSiblingCanRecover(t *testing.T) {
	startCfg := testProviderConfigWithKeys("sample-a", "test-model", []string{"a"})
	fallbackCfg := testProviderConfigWithKeys("sample-b", "test-model", []string{"b"})
	disableRetryDelayForTest(startCfg)
	disableRetryDelayForTest(fallbackCfg)
	startImpl := &recordingProvider{calls: []scriptedCall{
		{err: &APIError{StatusCode: 503, Message: "temporary overload"}},
		{err: &APIError{StatusCode: 503, Message: "temporary overload"}},
		{err: &APIError{StatusCode: 400, Code: "context_length_exceeded", Message: "prompt is too long"}},
		{resp: &message.Response{Content: "recovered after context rejection"}},
	}}
	fallbackImpl := &recordingProvider{calls: []scriptedCall{
		{err: &APIError{StatusCode: 503, Message: "temporary overload"}},
		{err: &APIError{StatusCode: 503, Message: "temporary overload"}},
		{err: &APIError{StatusCode: 503, Message: "temporary overload"}},
	}}
	client := NewClient(startCfg, startImpl, "test-model", 4096, "sys")
	defer client.Close()
	client.SetFallbackModels([]FallbackModel{{
		ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: "test-model", MaxTokens: 4096, ContextLimit: 128000,
	}})

	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	resp, err := client.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
	if err != nil || resp == nil || resp.Content != "recovered after context rejection" {
		t.Fatalf("response=%+v error=%v, want success on the fourth round instead of premature Mixed escalation", resp, err)
	}
	if startImpl.CallCount() != 4 || fallbackImpl.CallCount() != 3 {
		t.Fatalf("calls=(%d,%d), want the fourth start-model attempt after three sibling failures", startImpl.CallCount(), fallbackImpl.CallCount())
	}
}

func TestCompleteStreamThreeTargetsWaitsForDelayedSiblingRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		aCfg := testProviderConfigWithKeys("sample-a", "test-model", []string{"a"})
		bCfg := testProviderConfigWithKeys("sample-b", "test-model", []string{"b"})
		cCfg := testProviderConfigWithKeys("sample-c", "test-model", []string{"c"})
		disableRetryDelayForTest(aCfg)
		disableRetryDelayForTest(bCfg)
		disableRetryDelayForTest(cCfg)
		cCfg.retryDelayBase = 0
		cCfg.retryBackoff = config.RetryBackoffFixed
		cCfg.retryDelay = 100 * time.Millisecond
		cCfg.retryPacingExplicit = true
		aImpl := &constantErrProvider{err: &APIError{StatusCode: 400, Code: "context_length_exceeded", Message: "prompt is too long"}}
		bImpl := &recordingProvider{calls: []scriptedCall{
			{err: &APIError{StatusCode: 429, Message: "rate limited", RetryAfter: time.Second}},
			{resp: &message.Response{Content: "recovered after delayed sibling"}},
		}}
		cImpl := &constantErrProvider{err: &APIError{StatusCode: 503, Message: "temporary overload"}}
		c := NewClient(aCfg, aImpl, "test-model", 4096, "sys")
		defer c.Close()
		c.SetFallbackModels([]FallbackModel{
			{ProviderConfig: bCfg, ProviderImpl: bImpl, ModelID: "test-model", MaxTokens: 4096, ContextLimit: 128000},
			{ProviderConfig: cCfg, ProviderImpl: cImpl, ModelID: "test-model", MaxTokens: 4096, ContextLimit: 128000},
		})

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		started := time.Now()
		resp, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
		if err != nil || resp == nil || resp.Content != "recovered after delayed sibling" {
			t.Fatalf("response=%+v error=%v, want recovery after the delayed sibling retry", resp, err)
		}
		if elapsed := time.Since(started); elapsed < time.Second {
			t.Fatalf("elapsed = %v, want the 1s sibling Retry-After window before its real retry", elapsed)
		}
		if bImpl.CallCount() != 2 {
			t.Fatalf("sibling calls = %d, want 2", bImpl.CallCount())
		}
	})
}

func TestCompleteStreamShortRetryAfterSiblingStillEscalatesAtStreak(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		startCfg := testProviderConfigWithKeys("sample-a", "test-model", []string{"a"})
		fallbackCfg := testProviderConfigWithKeys("sample-b", "test-model", []string{"b"})
		disableRetryDelayForTest(startCfg)
		disableRetryDelayForTest(fallbackCfg)
		startImpl := &constantErrProvider{err: &APIError{StatusCode: 400, Code: "context_length_exceeded", Message: "prompt is too long"}}
		fallbackImpl := &recordingProvider{calls: []scriptedCall{
			{err: &APIError{StatusCode: 429, Message: "rate limited", RetryAfter: time.Second}},
			{err: &APIError{StatusCode: 429, Message: "rate limited", RetryAfter: time.Second}},
			{err: &APIError{StatusCode: 429, Message: "rate limited", RetryAfter: time.Second}},
		}}
		c := NewClient(startCfg, startImpl, "test-model", 4096, "sys")
		defer c.Close()
		c.SetFallbackModels([]FallbackModel{{ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: "test-model", MaxTokens: 4096, ContextLimit: 128000}})

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		started := time.Now()
		_, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
		if _, ok := errors.AsType[*MixedCandidatesContextLengthExceededError](err); !ok {
			t.Fatalf("error = %v, want MixedCandidatesContextLengthExceededError after real sibling retries", err)
		}
		if IsAllAttemptedCandidatesContextLengthExceeded(err) || !IsContextLengthRecoveryRequired(err) || !IsContextLengthExceeded(err) {
			t.Fatalf("error = %v, want mixed recovery signal only", err)
		}
		if elapsed := time.Since(started); elapsed != 2*time.Second {
			t.Fatalf("elapsed = %v, want two 1s retry windows before the streak cap", elapsed)
		}
		if startImpl.calls != contextLengthRecoveryStreakRounds || fallbackImpl.CallCount() != contextLengthRecoveryStreakRounds {
			t.Fatalf("calls=(%d,%d), want %d real attempts per target", startImpl.calls, fallbackImpl.CallCount(), contextLengthRecoveryStreakRounds)
		}
	})
}

func TestCompleteStreamRequestRetryPendingResetsContextLengthStreak(t *testing.T) {
	startCfg := testProviderConfigWithKeys("sample-a", "test-model", []string{"a"})
	fallbackCfg := NewProviderConfig("responses-b", config.ProviderConfig{
		Type:   config.ProviderTypeResponses,
		Models: map[string]config.ModelConfig{"gpt-5.6-sol": replayAllModel()},
	}, []string{"b"})
	disableRetryDelayForTest(startCfg)
	disableRetryDelayForTest(fallbackCfg)
	startImpl := &constantErrProvider{err: &APIError{StatusCode: 400, Code: "context_length_exceeded", Message: "prompt is too long"}}
	explicitReplayRejection := &APIError{StatusCode: 400, Message: "Item 'fc_1' of type 'function_call' was provided without its required 'reasoning' item: 'rs_1'"}
	fallbackImpl := &replayRejectingProvider{scriptedErrs: []error{
		&APIError{StatusCode: 503, Message: "temporary overload"},
		&APIError{StatusCode: 503, Message: "temporary overload"},
		explicitReplayRejection,
	}}
	c := NewClient(startCfg, startImpl, "test-model", 4096, "sys")
	defer c.Close()
	c.SetFallbackModels([]FallbackModel{{
		ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: "gpt-5.6-sol", MaxTokens: 1024, ContextLimit: 128000,
	}})
	messages := crossProviderReplayMessages()
	messages[1].Provenance.ProviderID = fallbackCfg.Name()
	messages[1].Provenance.ModelID = "gpt-5.6-sol"

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	resp, err := c.CompleteStream(ctx, messages, nil, nil)
	if err != nil || resp == nil || resp.Content != "ok" {
		t.Fatalf("response=%+v error=%v, want success after the pending replay correction is tried", resp, err)
	}
	if startImpl.calls != 4 {
		t.Fatalf("start calls = %d, want 4 (three oversized rounds plus the corrected sibling round)", startImpl.calls)
	}
	fallbackImpl.mu.Lock()
	fallbackAttempts := len(fallbackImpl.attempts)
	fallbackImpl.mu.Unlock()
	if fallbackAttempts != 4 {
		t.Fatalf("fallback attempts = %d, want 4 including the corrected attempt", fallbackAttempts)
	}
}

func TestCompleteStreamFallbackSnapshotChangeResetsContextLengthStreak(t *testing.T) {
	for _, tc := range []struct {
		name       string
		changeKind string
	}{
		{name: "messages changed", changeKind: "messages"},
		{name: "mcp declarations changed", changeKind: "mcp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			startCfg := testProviderConfigWithKeys("sample-a", "test-model", []string{"a"})
			fallbackCfg := testProviderConfigWithKeys("sample-b", "test-model", []string{"b"})
			disableRetryDelayForTest(startCfg)
			disableRetryDelayForTest(fallbackCfg)
			contextErr := &APIError{StatusCode: 400, Code: "context_length_exceeded", Message: "prompt is too long"}
			startImpl := &recordingProvider{calls: []scriptedCall{
				{err: contextErr},
				{err: contextErr},
				{err: contextErr},
				{resp: &message.Response{Content: "recovered after shortened snapshot"}},
			}}
			fallbackImpl := &constantErrProvider{err: &APIError{StatusCode: 503, Message: "temporary overload"}}
			c := NewClient(startCfg, startImpl, "test-model", 4096, "sys")
			defer c.Close()
			c.SetFallbackModels([]FallbackModel{{
				ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: "test-model", MaxTokens: 4096, ContextLimit: 128000,
			}})
			initial := []message.Message{{Role: message.RoleUser, Content: "hello original"}}
			shortened := []message.Message{{Role: message.RoleUser, Content: "short"}}
			initialDecls := []message.ToolDefinition{{Name: "old_tool", Description: "old", InputSchema: map[string]any{"type": "object"}}}
			changedDecls := []message.ToolDefinition{{Name: "new_tool", Description: "new", InputSchema: map[string]any{"type": "object"}}}
			fallbackCalls := 0
			options := CompleteStreamOptions{
				MCPDeclarations: initialDecls,
				BeforeFallback: func(_ context.Context, msgs []message.Message, _ FallbackModel) (*RequestSnapshot, error) {
					fallbackCalls++
					snapshot := &RequestSnapshot{
						Messages:        append([]message.Message(nil), msgs...),
						MCPDeclarations: append([]message.ToolDefinition(nil), initialDecls...),
					}
					if fallbackCalls == contextLengthRecoveryStreakRounds {
						if tc.changeKind == "messages" {
							snapshot.Messages = shortened
						} else {
							snapshot.MCPDeclarations = changedDecls
						}
					}
					return snapshot, nil
				},
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			resp, err := c.CompleteStreamWithOptions(ctx, initial, nil, nil, options)
			if err != nil || resp == nil || resp.Content != "recovered after shortened snapshot" {
				t.Fatalf("response=%+v error=%v, want recovery after the snapshot content change reset the streak", resp, err)
			}
			if startImpl.CallCount() != 4 || fallbackImpl.calls != 3 {
				t.Fatalf("calls=(%d,%d), want (4,3)", startImpl.CallCount(), fallbackImpl.calls)
			}
			if tc.changeKind == "messages" {
				startImpl.mu.Lock()
				lastMessages := cloneMessagesForTest(startImpl.messages[3])
				startImpl.mu.Unlock()
				if len(lastMessages) != 1 || lastMessages[0].Content != "short" {
					t.Fatalf("retry target messages = %#v, want the shortened snapshot", lastMessages)
				}
			}
		})
	}
}

func TestCompleteStreamRetryRoundSnapshotChangeResetsContextLengthStreak(t *testing.T) {
	startCfg := testProviderConfigWithKeys("sample-a", "test-model", []string{"a"})
	fallbackCfg := testProviderConfigWithKeys("sample-b", "test-model", []string{"b"})
	disableRetryDelayForTest(startCfg)
	disableRetryDelayForTest(fallbackCfg)
	contextErr := &APIError{StatusCode: 400, Code: "context_length_exceeded", Message: "prompt is too long"}
	startImpl := &recordingProvider{calls: []scriptedCall{
		{err: contextErr},
		{err: contextErr},
		{err: contextErr},
		{resp: &message.Response{Content: "recovered on next round"}},
	}}
	fallbackImpl := &constantErrProvider{err: &APIError{StatusCode: 503, Message: "temporary overload"}}
	c := NewClient(startCfg, startImpl, "test-model", 4096, "sys")
	defer c.Close()
	c.SetFallbackModels([]FallbackModel{{
		ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: "test-model", MaxTokens: 4096, ContextLimit: 128000,
	}})
	initial := []message.Message{{Role: message.RoleUser, Content: "hello original"}}
	shortened := []message.Message{{Role: message.RoleUser, Content: "short"}}
	retryRoundCalls := 0
	options := CompleteStreamOptions{
		BeforeRetryRound: func(_ context.Context, msgs []message.Message) (*RequestSnapshot, error) {
			retryRoundCalls++
			if retryRoundCalls < 2 {
				return &RequestSnapshot{Messages: append([]message.Message(nil), msgs...)}, nil
			}
			return &RequestSnapshot{Messages: shortened}, nil
		},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	resp, err := c.CompleteStreamWithOptions(ctx, initial, nil, nil, options)
	if err != nil || resp == nil || resp.Content != "recovered on next round" {
		t.Fatalf("response=%+v error=%v, want the changed retry-round snapshot to defer escalation", resp, err)
	}
	if startImpl.CallCount() != 4 || fallbackImpl.calls != 3 || retryRoundCalls != 3 {
		t.Fatalf("calls=(%d,%d) retry_round_hook=%d, want (4,3,3)", startImpl.CallCount(), fallbackImpl.calls, retryRoundCalls)
	}
	startImpl.mu.Lock()
	thirdMessages := cloneMessagesForTest(startImpl.messages[2])
	startImpl.mu.Unlock()
	if len(thirdMessages) != 1 || thirdMessages[0].Content != "short" {
		t.Fatalf("round-three messages = %#v, want the shortened snapshot", thirdMessages)
	}
}

func TestCompleteStreamSameContentSnapshotPreservesContextLengthStreak(t *testing.T) {
	startCfg := testProviderConfigWithKeys("sample-a", "test-model", []string{"a"})
	fallbackCfg := testProviderConfigWithKeys("sample-b", "test-model", []string{"b"})
	disableRetryDelayForTest(startCfg)
	disableRetryDelayForTest(fallbackCfg)
	startImpl := &constantErrProvider{err: &APIError{StatusCode: 400, Code: "context_length_exceeded", Message: "prompt is too long"}}
	fallbackImpl := &recordingProvider{calls: []scriptedCall{
		{err: &APIError{StatusCode: 503, Message: "temporary overload"}},
		{err: &APIError{StatusCode: 503, Message: "temporary overload"}},
		{err: &APIError{StatusCode: 503, Message: "temporary overload"}},
	}}
	c := NewClient(startCfg, startImpl, "test-model", 4096, "sys")
	defer c.Close()
	c.SetFallbackModels([]FallbackModel{{
		ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: "test-model", MaxTokens: 4096, ContextLimit: 128000,
	}})
	decls := []message.ToolDefinition{{Name: "sample_tool", Description: "sample", InputSchema: map[string]any{"type": "object"}}}
	options := CompleteStreamOptions{
		MCPDeclarations: decls,
		BeforeFallback: func(_ context.Context, msgs []message.Message, _ FallbackModel) (*RequestSnapshot, error) {
			return &RequestSnapshot{
				Messages:        append([]message.Message(nil), msgs...),
				MCPDeclarations: append([]message.ToolDefinition(nil), decls...),
			}, nil
		},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	_, err := c.CompleteStreamWithOptions(ctx, []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil, options)
	if _, ok := errors.AsType[*MixedCandidatesContextLengthExceededError](err); !ok {
		t.Fatalf("error = %v, want mixed context-length escalation despite fresh same-content snapshots", err)
	}
	if IsAllAttemptedCandidatesContextLengthExceeded(err) || !IsContextLengthRecoveryRequired(err) {
		t.Fatalf("error = %v, want mixed recovery signal without claiming all attempted candidates exceeded", err)
	}
	if startImpl.calls != contextLengthRecoveryStreakRounds || fallbackImpl.CallCount() != contextLengthRecoveryStreakRounds {
		t.Fatalf("calls=(%d,%d), want %d", startImpl.calls, fallbackImpl.CallCount(), contextLengthRecoveryStreakRounds)
	}
}

func TestCompleteStreamMixedContextLengthEscalationUsesMixedError(t *testing.T) {
	startCfg := testProviderConfigWithKeys("sample-a", "test-model", []string{"a"})
	fallbackCfg := testProviderConfigWithKeys("sample-b", "test-model", []string{"b"})
	disableRetryDelayForTest(startCfg)
	disableRetryDelayForTest(fallbackCfg)
	startImpl := &constantErrProvider{err: &APIError{StatusCode: 400, Code: "context_length_exceeded", Message: "prompt is too long"}}
	fallbackImpl := &constantErrProvider{err: &APIError{StatusCode: 503, Message: "temporary overload"}}
	c := NewClient(startCfg, startImpl, "test-model", 4096, "sys")
	defer c.Close()
	c.SetFallbackModels([]FallbackModel{{
		ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: "test-model", MaxTokens: 4096, ContextLimit: 128000,
	}})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	_, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
	if _, ok := errors.AsType[*MixedCandidatesContextLengthExceededError](err); !ok {
		t.Fatalf("error = %v, want MixedCandidatesContextLengthExceededError", err)
	}
	if IsAllAttemptedCandidatesContextLengthExceeded(err) || !IsContextLengthRecoveryRequired(err) || !IsContextLengthExceeded(err) {
		t.Fatalf("error = %v, want mixed recovery signal only", err)
	}
	if startImpl.calls != contextLengthRecoveryStreakRounds || fallbackImpl.calls != contextLengthRecoveryStreakRounds {
		t.Fatalf("calls=(%d,%d), want %d real attempts per target", startImpl.calls, fallbackImpl.calls, contextLengthRecoveryStreakRounds)
	}
}

func TestCompleteStreamQuotaDeferredSiblingStillBoundedForMixedContextLength(t *testing.T) {
	for _, tc := range []struct {
		name string
		keys []string
	}{
		{name: "provider with API key", keys: []string{"b"}},
		{name: "keyless provider"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				startCfg := testProviderConfigWithKeys("sample-a", "test-model", []string{"a"})
				fallbackCfg := testProviderConfigWithKeys("sample-b", "test-model", tc.keys)
				disableRetryDelayForTest(startCfg)
				disableRetryDelayForTest(fallbackCfg)
				if fallbackCfg.KeyCount() != len(tc.keys) {
					t.Fatalf("fallback key count = %d, want %d", fallbackCfg.KeyCount(), len(tc.keys))
				}
				startImpl := &constantErrProvider{err: &APIError{StatusCode: 400, Code: "context_length_exceeded", Message: "prompt is too long"}}
				fallbackImpl := &recordingProvider{calls: []scriptedCall{
					{err: &APIError{StatusCode: 429, Code: "usage_limit_reached", Message: "quota exhausted", RetryAfter: time.Hour}},
					{resp: &message.Response{Content: "quota recovered"}},
				}}
				client := NewClient(startCfg, startImpl, "test-model", 4096, "sys")
				defer client.Close()
				client.SetFallbackModels([]FallbackModel{{
					ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: "test-model", MaxTokens: 4096, ContextLimit: 128000,
				}})

				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
				defer cancel()
				started := time.Now()
				_, err := client.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
				if _, ok := errors.AsType[*MixedCandidatesContextLengthExceededError](err); !ok {
					t.Fatalf("error = %v, want bounded mixed escalation while the sibling is quota-blocked", err)
				}
				if elapsed := time.Since(started); elapsed != 2*maxCoolingWait {
					t.Fatalf("elapsed = %v, want %v re-probe windows before bounded escalation", elapsed, 2*maxCoolingWait)
				}
				if startImpl.calls != contextLengthRecoveryStreakRounds || fallbackImpl.CallCount() != 1 {
					t.Fatalf("calls=(%d,%d), want bounded escalation after one explicit quota response", startImpl.calls, fallbackImpl.CallCount())
				}
			})
		})
	}
}

func TestMixedCandidatesContextLengthExceededErrorContract(t *testing.T) {
	t.Parallel()
	inner := &APIError{StatusCode: 400, Code: "context_length_exceeded", Message: "prompt is too long"}
	mixed := &MixedCandidatesContextLengthExceededError{Inner: inner}
	if mixed.Error() == "" || !errors.Is(mixed, inner) {
		t.Fatalf("mixed error = %q unwrap=%v, want non-empty message wrapping the inner context error", mixed.Error(), errors.Unwrap(mixed))
	}
	if !IsContextLengthRecoveryRequired(mixed) {
		t.Fatal("IsContextLengthRecoveryRequired(mixed) = false, want true")
	}
	if IsAllAttemptedCandidatesContextLengthExceeded(mixed) {
		t.Fatal("IsAllAttemptedCandidatesContextLengthExceeded(mixed) = true, want false")
	}
	if !IsContextLengthExceeded(mixed) {
		t.Fatal("IsContextLengthExceeded(mixed) = false, want true through the wrapped context error")
	}
	allAttempted := &AllAttemptedCandidatesContextLengthExceededError{Inner: inner}
	if !IsContextLengthRecoveryRequired(allAttempted) || !IsAllAttemptedCandidatesContextLengthExceeded(allAttempted) {
		t.Fatal("AllAttempted error must keep its recovery signal and strict predicate")
	}
	ordinary400 := &APIError{StatusCode: 400, Message: "invalid tool schema"}
	if IsContextLengthRecoveryRequired(ordinary400) || IsContextLengthExceeded(ordinary400) {
		t.Fatal("ordinary unclassified 400 must not trigger context-length recovery")
	}
}

func TestCompleteStreamContextLengthMixedFixedBackoffProgressEscalates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		aCfg := testProviderConfigWithKeys("sample-a", "test-model", []string{"a"})
		bCfg := testProviderConfigWithKeys("sample-b", "test-model", []string{"b"})
		cCfg := testProviderConfigWithKeys("sample-c", "test-model", []string{"c"})
		disableRetryDelayForTest(aCfg)
		disableRetryDelayForTest(bCfg)
		disableRetryDelayForTest(cCfg)
		bCfg.retryDelayBase = 0
		bCfg.retryBackoff = config.RetryBackoffFixed
		bCfg.retryDelay = 100 * time.Millisecond
		bCfg.retryPacingExplicit = true
		cCfg.retryDelayBase = 0
		cCfg.retryBackoff = config.RetryBackoffFixed
		cCfg.retryDelay = 103 * time.Millisecond
		cCfg.retryPacingExplicit = true
		aImpl := &constantErrProvider{err: &APIError{StatusCode: 400, Code: "context_length_exceeded", Message: "prompt is too long"}}
		bImpl := &constantErrProvider{err: &APIError{StatusCode: 503, Message: "temporary overload"}}
		cImpl := &constantErrProvider{err: &APIError{StatusCode: 503, Message: "temporary overload"}}
		c := NewClient(aCfg, aImpl, "test-model", 4096, "sys")
		defer c.Close()
		c.SetFallbackModels([]FallbackModel{
			{ProviderConfig: bCfg, ProviderImpl: bImpl, ModelID: "test-model", MaxTokens: 4096, ContextLimit: 128000},
			{ProviderConfig: cCfg, ProviderImpl: cImpl, ModelID: "test-model", MaxTokens: 4096, ContextLimit: 128000},
		})

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		started := time.Now()
		_, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
		if _, ok := errors.AsType[*MixedCandidatesContextLengthExceededError](err); !ok {
			t.Fatalf("error = %v, want MixedCandidatesContextLengthExceededError after staggered sibling retries", err)
		}
		if IsAllAttemptedCandidatesContextLengthExceeded(err) || !IsContextLengthRecoveryRequired(err) || !IsContextLengthExceeded(err) {
			t.Fatalf("error = %v, want mixed recovery signal only", err)
		}
		if elapsed := time.Since(started); elapsed >= time.Second {
			t.Fatalf("elapsed = %v, want escalation before the test deadline", elapsed)
		}
		if aImpl.calls < contextLengthRecoveryStreakRounds || bImpl.calls != contextLengthRecoveryStreakRounds || cImpl.calls != contextLengthRecoveryStreakRounds {
			t.Fatalf("calls=(%d,%d,%d), want each recoverable target to reach %d real attempts", aImpl.calls, bImpl.calls, cImpl.calls, contextLengthRecoveryStreakRounds)
		}
	})
}

func TestCompleteStreamContextLengthFallbackSnapshotRetriesStaleTarget(t *testing.T) {
	contextErr := &APIError{StatusCode: 400, Code: "context_length_exceeded", Message: "prompt is too long"}
	initial := []message.Message{{Role: message.RoleUser, Content: "hello original"}}
	shortened := []message.Message{{Role: message.RoleUser, Content: "short"}}

	t.Run("stale target retries shortened snapshot", func(t *testing.T) {
		startCfg := testProviderConfigWithKeys("sample-a", "test-model", []string{"a"})
		fallbackCfg := testProviderConfigWithKeys("sample-b", "test-model", []string{"b"})
		disableRetryDelayForTest(startCfg)
		disableRetryDelayForTest(fallbackCfg)
		startImpl := &recordingProvider{calls: []scriptedCall{
			{err: contextErr},
			{resp: &message.Response{Content: "recovered on shortened snapshot"}},
		}}
		fallbackImpl := &constantErrProvider{err: contextErr}
		c := NewClient(startCfg, startImpl, "test-model", 4096, "sys")
		defer c.Close()
		c.SetFallbackModels([]FallbackModel{{
			ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: "test-model", MaxTokens: 4096, ContextLimit: 128000,
		}})
		hookCalls := 0
		options := CompleteStreamOptions{
			BeforeFallback: func(_ context.Context, _ []message.Message, _ FallbackModel) (*RequestSnapshot, error) {
				hookCalls++
				if hookCalls == 1 {
					return &RequestSnapshot{Messages: shortened}, nil
				}
				return nil, nil
			},
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		resp, err := c.CompleteStreamWithOptions(ctx, initial, nil, nil, options)
		if err != nil || resp == nil || resp.Content != "recovered on shortened snapshot" {
			t.Fatalf("response=%+v error=%v, want success when the stale target retries the shortened snapshot", resp, err)
		}
		if startImpl.CallCount() != 2 || fallbackImpl.calls != 1 || hookCalls != 1 {
			t.Fatalf("calls=(%d,%d) hook=%d, want (2,1,1)", startImpl.CallCount(), fallbackImpl.calls, hookCalls)
		}
		startImpl.mu.Lock()
		secondMessages := cloneMessagesForTest(startImpl.messages[1])
		startImpl.mu.Unlock()
		if len(secondMessages) != 1 || secondMessages[0].Content != "short" {
			t.Fatalf("second attempt messages = %#v, want the shortened snapshot", secondMessages)
		}
	})

	t.Run("all targets retry shortened snapshot", func(t *testing.T) {
		startCfg := testProviderConfigWithKeys("sample-a", "test-model", []string{"a"})
		fallbackCfg := testProviderConfigWithKeys("sample-b", "test-model", []string{"b"})
		disableRetryDelayForTest(startCfg)
		disableRetryDelayForTest(fallbackCfg)
		startImpl := &recordingProvider{calls: []scriptedCall{
			{err: contextErr},
			{err: contextErr},
		}}
		fallbackImpl := &constantErrProvider{err: contextErr}
		c := NewClient(startCfg, startImpl, "test-model", 4096, "sys")
		defer c.Close()
		c.SetFallbackModels([]FallbackModel{{
			ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: "test-model", MaxTokens: 4096, ContextLimit: 128000,
		}})
		hookCalls := 0
		options := CompleteStreamOptions{
			BeforeFallback: func(_ context.Context, msgs []message.Message, _ FallbackModel) (*RequestSnapshot, error) {
				hookCalls++
				if hookCalls == 1 {
					return &RequestSnapshot{Messages: shortened}, nil
				}
				return &RequestSnapshot{Messages: append([]message.Message(nil), msgs...)}, nil
			},
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		_, err := c.CompleteStreamWithOptions(ctx, initial, nil, nil, options)
		if _, ok := errors.AsType[*AllAttemptedCandidatesContextLengthExceededError](err); !ok {
			t.Fatalf("error = %v, want strict AllAttemptedCandidatesContextLengthExceededError after both targets retry the shortened snapshot", err)
		}
		if !IsAllAttemptedCandidatesContextLengthExceeded(err) || !IsContextLengthRecoveryRequired(err) {
			t.Fatalf("error = %v, want all-attempted recovery signal", err)
		}
		if _, ok := errors.AsType[*MixedCandidatesContextLengthExceededError](err); ok {
			t.Fatalf("error = %v, want strict all-attempted error, not mixed", err)
		}
		if startImpl.CallCount() != 2 || fallbackImpl.calls != 2 || hookCalls != 2 {
			t.Fatalf("calls=(%d,%d) hook=%d, want (2,2,2)", startImpl.CallCount(), fallbackImpl.calls, hookCalls)
		}
		startImpl.mu.Lock()
		secondMessages := cloneMessagesForTest(startImpl.messages[1])
		startImpl.mu.Unlock()
		if len(secondMessages) != 1 || secondMessages[0].Content != "short" {
			t.Fatalf("second attempt messages = %#v, want the shortened snapshot", secondMessages)
		}
	})

	t.Run("trusted HTTP 400 retries stale target with shortened snapshot", func(t *testing.T) {
		trustedConfig := func(name string) *ProviderConfig {
			return NewProviderConfig(name, config.ProviderConfig{
				Type:         config.ProviderTypeChatCompletions,
				TrustHTTP400: new(true),
				Models: map[string]config.ModelConfig{
					"test-model": {
						Limit: config.ModelLimit{Context: 128000, Output: 4096},
					},
				},
			}, []string{"key"})
		}
		startCfg := trustedConfig("sample-trusted-a")
		fallbackCfg := trustedConfig("sample-trusted-b")
		disableRetryDelayForTest(startCfg)
		disableRetryDelayForTest(fallbackCfg)
		startImpl := &recordingProvider{calls: []scriptedCall{
			{err: contextErr},
			{resp: &message.Response{Content: "recovered on shortened snapshot"}},
		}}
		fallbackImpl := &recordingProvider{calls: []scriptedCall{{err: contextErr}}}
		client := NewClient(startCfg, startImpl, "test-model", 4096, "sys")
		defer client.Close()
		client.SetFallbackModels([]FallbackModel{{
			ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: "test-model", MaxTokens: 4096, ContextLimit: 128000,
		}})
		options := CompleteStreamOptions{
			BeforeFallback: func(_ context.Context, _ []message.Message, _ FallbackModel) (*RequestSnapshot, error) {
				return &RequestSnapshot{Messages: shortened}, nil
			},
		}

		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
		defer cancel()
		resp, err := client.CompleteStreamWithOptions(ctx, initial, nil, nil, options)
		if err != nil || resp == nil || resp.Content != "recovered on shortened snapshot" {
			t.Fatalf("response=%+v error=%v, want A to recover using the shortened snapshot after B also rejects it", resp, err)
		}
		if startImpl.CallCount() != 2 || fallbackImpl.CallCount() != 1 {
			t.Fatalf("calls=(%d,%d), want A twice and B once", startImpl.CallCount(), fallbackImpl.CallCount())
		}
		startImpl.mu.Lock()
		startMessages := make([][]message.Message, len(startImpl.messages))
		for i := range startImpl.messages {
			startMessages[i] = cloneMessagesForTest(startImpl.messages[i])
		}
		startImpl.mu.Unlock()
		fallbackImpl.mu.Lock()
		fallbackMessages := make([][]message.Message, len(fallbackImpl.messages))
		for i := range fallbackImpl.messages {
			fallbackMessages[i] = cloneMessagesForTest(fallbackImpl.messages[i])
		}
		fallbackImpl.mu.Unlock()
		if len(startMessages) != 2 || len(startMessages[0]) != 1 || startMessages[0][0].Content != "hello original" ||
			len(startMessages[1]) != 1 || startMessages[1][0].Content != "short" {
			t.Fatalf("start messages = %#v, want initial then shortened snapshot", startMessages)
		}
		if len(fallbackMessages) != 1 || len(fallbackMessages[0]) != 1 || fallbackMessages[0][0].Content != "short" {
			t.Fatalf("fallback messages = %#v, want the shortened snapshot", fallbackMessages)
		}
	})
}
