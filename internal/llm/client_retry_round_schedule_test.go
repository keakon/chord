package llm

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/modelcompat"
)

// keyRecordingProvider records the credential each attempt actually used, so
// pool tests can assert which key a retry selected without relying on
// provider-internal sticky state.
type keyRecordingProvider struct {
	inner Provider
	mu    sync.Mutex
	keys  []string
}

func (p *keyRecordingProvider) CompleteStream(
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
	p.mu.Lock()
	p.keys = append(p.keys, apiKey)
	p.mu.Unlock()
	return p.inner.CompleteStream(ctx, apiKey, model, systemPrompt, messages, tools, maxTokens, tuning, cb)
}

func (p *keyRecordingProvider) attemptedKeys() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.keys...)
}

type poolAttemptRecorder struct {
	mu    sync.Mutex
	steps []string
}

func (r *poolAttemptRecorder) add(label, key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.steps = append(r.steps, label+":"+key)
}

func (r *poolAttemptRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.steps...)
}

// poolTestProvider records the provider and credential of every attempt while
// delegating the scripted outcome.
type poolTestProvider struct {
	*scriptedProvider
	label string
	order *poolAttemptRecorder
}

func (p *poolTestProvider) CompleteStream(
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
	p.order.add(p.label, apiKey)
	return p.scriptedProvider.CompleteStream(ctx, apiKey, model, systemPrompt, messages, tools, maxTokens, tuning, cb)
}

func newPoolTestProvider(t *testing.T, label, model string, keys []string, order *poolAttemptRecorder, calls []scriptedCall) (*ProviderConfig, *poolTestProvider) {
	t.Helper()
	cfg := testProviderConfigWithKeys(label, model, keys)
	disableRetryDelayForTest(cfg)
	return cfg, &poolTestProvider{
		scriptedProvider: &scriptedProvider{calls: calls},
		label:            label,
		order:            order,
	}
}

// TestCompleteStreamBuiltinConstructionFailureDoesNotCountAsDispatch pins
// transport evidence: a built-in provider that fails while building the HTTP
// request never reaches WithRequestStarted, so the failed target must not move
// the next round's cursor.
func TestCompleteStreamBuiltinConstructionFailureDoesNotCountAsDispatch(t *testing.T) {
	cfg := NewProviderConfig("builtin", config.ProviderConfig{
		Type:   config.ProviderTypeChatCompletions,
		APIURL: "://",
		Models: map[string]config.ModelConfig{"sample-model": {
			Limit: config.ModelLimit{Context: 128000, Output: 4096},
		}},
	}, []string{"test-key"})
	impl, err := NewProviderImpl(cfg, "")
	if err != nil {
		t.Fatalf("NewProviderImpl: %v", err)
	}
	client := NewClient(cfg, impl, "sample-model", 1024, "sys")

	result, _, _ := client.completeStreamTarget(streamTargetAttempt{
		ctx:    context.Background(),
		target: streamRetryTarget{provider: cfg, impl: impl, modelID: "sample-model", maxTokens: 1024, contextLimit: 128000, inputLimit: 128000},
		messages: []message.Message{
			{Role: message.RoleUser, Content: "hi"},
		},
		status:           &CallStatus{},
		systemPrompt:     "sys",
		abortIfCancelled: func() error { return nil },
	})
	if result.lastErr == nil {
		t.Fatal("completeStreamTarget has no construction failure")
	}
	if result.requestDispatched {
		t.Fatalf("requestDispatched = true after a pre-transport construction failure; err=%v", result.lastErr)
	}
}

// TestCompleteStreamLocalRejectionDoesNotAdvanceRoundStart pins that a local
// hosted admission rejection never counts as a dispatched target: the round
// still starts at the successor of the last target that reached the wire.
func TestCompleteStreamLocalRejectionDoesNotAdvanceRoundStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		order := &poolAttemptRecorder{}
		aCfg, aImpl := newPoolTestProvider(t, "A", "shared-model", []string{"a-key"}, order, []scriptedCall{
			{err: &APIError{StatusCode: 503, Message: "temporary overload"}},
			{resp: &message.Response{Content: "a recovered"}},
		})
		bCfg, bImpl := newPoolTestProvider(t, "B", "shared-model", []string{"b1"}, order, []scriptedCall{
			{err: &APIError{StatusCode: 503, Message: "temporary overload"}},
		})
		cCfg, cImpl := newPoolTestProvider(t, "C", "shared-model", []string{"c-key"}, order, []scriptedCall{
			{err: &HostedAdmissionError{}},
			{err: &HostedAdmissionError{}},
		})
		client := NewClient(aCfg, aImpl, "shared-model", 4096, "sys")
		client.SetFallbackModels([]FallbackModel{
			{ProviderConfig: bCfg, ProviderImpl: bImpl, ModelID: "shared-model", MaxTokens: 4096, ContextLimit: 128000},
			{ProviderConfig: cCfg, ProviderImpl: cImpl, ModelID: "shared-model", MaxTokens: 4096, ContextLimit: 128000},
		})
		client.SetStreamRetryRounds(2)

		resp, err := client.CompleteStream(context.Background(), []message.Message{{Role: message.RoleUser, Content: "hi"}}, nil, nil)
		if err != nil {
			t.Fatalf("CompleteStream: %v", err)
		}
		if resp == nil || resp.Content != "a recovered" {
			t.Fatalf("response = %#v, want a recovered", resp)
		}
		want := []string{"A:a-key", "B:b1", "C:c-key", "C:c-key", "A:a-key"}
		if got := order.snapshot(); !reflect.DeepEqual(got, want) {
			t.Fatalf("attempt order = %v, want %v", got, want)
		}
	})
}

// TestCompleteStreamNilResponseAdvancesCredential pins the non-error empty
// attempt path: a provider returning (nil, nil) must report EmptyResponseError
// and spend the next credential instead of panicking on a nil response.
func TestCompleteStreamNilResponseAdvancesCredential(t *testing.T) {
	cfg := testProviderConfigWithKeys("sample", "model", []string{"k1", "k2"})
	disableRetryDelayForTest(cfg)
	impl := &recordingProvider{calls: []scriptedCall{
		{},
		{resp: &message.Response{Content: "recovered"}},
	}}
	client := NewClient(cfg, impl, "model", 4096, "sys")
	var emptyErr error
	resp, err := client.CompleteStream(context.Background(), []message.Message{{Role: message.RoleUser, Content: "hi"}}, nil, func(delta message.StreamDelta) {
		if delta.Type == message.StreamDeltaRetryError && delta.Err != nil {
			if _, ok := errors.AsType[*EmptyResponseError](delta.Err); ok {
				emptyErr = delta.Err
			}
		}
	})
	if err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if resp == nil || resp.Content != "recovered" {
		t.Fatalf("response = %#v, want recovery on the next credential", resp)
	}
	if emptyErr == nil {
		t.Fatal("missing EmptyResponseError retry delta for the nil response")
	}
	if got := impl.apiKeys; len(got) != 2 || got[0] != "k1" || got[1] != "k2" {
		t.Fatalf("attempted keys = %v, want [k1 k2]", got)
	}
}

// TestCompleteStreamPoolRetrySchedule pins the configured-order ring across
// three providers: A and C each have one credential, B shares two. The model ID
// is the same for all three, so B is one target with two credentials rather
// than two targets.
func TestCompleteStreamPoolRetrySchedule(t *testing.T) {
	overloaded := func() scriptedCall {
		return scriptedCall{err: &APIError{StatusCode: 503, Message: "temporary overload"}}
	}
	recovered := func(content string) scriptedCall {
		return scriptedCall{resp: &message.Response{Content: content}}
	}
	tests := []struct {
		name        string
		aCalls      []scriptedCall
		bCalls      []scriptedCall
		cCalls      []scriptedCall
		aCooldown   time.Duration
		cCooldown   time.Duration
		b2Cooldown  time.Duration
		bRetryDelay time.Duration
		// retryRounds overrides the default two-round budget when a case needs
		// additional rounds to reach cooldown recovery.
		retryRounds int
		wantSteps   []string
		wantElapsed time.Duration
		wantContent string
	}{
		{
			name:        "ring starts at successor of last actual target",
			aCalls:      []scriptedCall{overloaded(), recovered("a recovered")},
			bCalls:      []scriptedCall{overloaded(), overloaded()},
			cCalls:      []scriptedCall{overloaded()},
			wantSteps:   []string{"A:a-key", "B:b1", "B:b2", "C:c-key", "A:a-key"},
			wantContent: "a recovered",
		},
		{
			name:        "cooling C is skipped without moving the round cursor",
			aCalls:      []scriptedCall{overloaded(), recovered("a recovered")},
			bCalls:      []scriptedCall{overloaded(), overloaded()},
			cCooldown:   time.Minute,
			wantSteps:   []string{"A:a-key", "B:b1", "B:b2", "A:a-key"},
			wantContent: "a recovered",
		},
		{
			name:        "cooling B2 does not hold back B1",
			aCooldown:   time.Minute,
			cCooldown:   time.Minute,
			bCalls:      []scriptedCall{overloaded(), recovered("b recovered")},
			b2Cooldown:  time.Minute,
			wantSteps:   []string{"B:b1", "B:b1"},
			wantContent: "b recovered",
		},
		{
			name:        "round interval follows B1 backoff instead of B2 cooldown",
			aCooldown:   time.Minute,
			cCooldown:   time.Minute,
			bCalls:      []scriptedCall{overloaded(), recovered("b recovered")},
			b2Cooldown:  time.Minute,
			bRetryDelay: 7 * time.Second,
			wantSteps:   []string{"B:b1", "B:b1"},
			wantElapsed: 7 * time.Second,
			wantContent: "b recovered",
		},
		{
			name:        "A and C recover exactly when their cooldown ends",
			aCooldown:   5 * time.Second,
			cCooldown:   5 * time.Second,
			aCalls:      []scriptedCall{recovered("a recovered")},
			bCalls:      []scriptedCall{overloaded(), overloaded(), overloaded()},
			cCalls:      []scriptedCall{recovered("c recovered")},
			b2Cooldown:  time.Minute,
			bRetryDelay: 2 * time.Second,
			retryRounds: 4,
			wantSteps:   []string{"B:b1", "B:b1", "B:b1", "C:c-key"},
			wantElapsed: 5 * time.Second,
			wantContent: "c recovered",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				order := &poolAttemptRecorder{}
				aCfg, aImpl := newPoolTestProvider(t, "A", "shared-model", []string{"a-key"}, order, tc.aCalls)
				bCfg, bImpl := newPoolTestProvider(t, "B", "shared-model", []string{"b1", "b2"}, order, tc.bCalls)
				cCfg, cImpl := newPoolTestProvider(t, "C", "shared-model", []string{"c-key"}, order, tc.cCalls)
				if tc.aCooldown > 0 {
					aCfg.MarkCooldown("a-key", tc.aCooldown)
				}
				if tc.cCooldown > 0 {
					cCfg.MarkCooldown("c-key", tc.cCooldown)
				}
				if tc.b2Cooldown > 0 {
					bCfg.MarkCooldown("b2", tc.b2Cooldown)
				}
				if tc.bRetryDelay > 0 {
					bCfg.retryDelayBase = 0
					bCfg.retryBackoff = config.RetryBackoffFixed
					bCfg.retryDelay = tc.bRetryDelay
					bCfg.retryPacingExplicit = true
				}

				client := NewClient(aCfg, aImpl, "shared-model", 4096, "sys")
				client.SetFallbackModels([]FallbackModel{
					{ProviderConfig: bCfg, ProviderImpl: bImpl, ModelID: "shared-model", MaxTokens: 4096, ContextLimit: 128000},
					{ProviderConfig: cCfg, ProviderImpl: cImpl, ModelID: "shared-model", MaxTokens: 4096, ContextLimit: 128000},
				})
				retryRounds := tc.retryRounds
				if retryRounds == 0 {
					retryRounds = 2
				}
				client.SetStreamRetryRounds(retryRounds)

				start := time.Now()
				resp, err := client.CompleteStream(context.Background(), []message.Message{{Role: message.RoleUser, Content: "hi"}}, nil, nil)
				elapsed := time.Since(start)
				if err != nil {
					t.Fatalf("CompleteStream: %v; attempts=%v elapsed=%v", err, order.snapshot(), elapsed)
				}
				if resp == nil || resp.Content != tc.wantContent {
					t.Fatalf("response = %#v, want %q", resp, tc.wantContent)
				}
				if got := order.snapshot(); !reflect.DeepEqual(got, tc.wantSteps) {
					t.Fatalf("attempt order = %v, want %v", got, tc.wantSteps)
				}
				if elapsed != tc.wantElapsed {
					t.Fatalf("elapsed = %v, want %v", elapsed, tc.wantElapsed)
				}
				wantCalls := map[string]int{}
				for _, step := range tc.wantSteps {
					label, _, _ := strings.Cut(step, ":")
					wantCalls[label]++
				}
				if got := aImpl.CallCount(); got != wantCalls["A"] {
					t.Fatalf("A calls = %d, want %d", got, wantCalls["A"])
				}
				if got := bImpl.CallCount(); got != wantCalls["B"] {
					t.Fatalf("B calls = %d, want %d", got, wantCalls["B"])
				}
				if got := cImpl.CallCount(); got != wantCalls["C"] {
					t.Fatalf("C calls = %d, want %d", got, wantCalls["C"])
				}
			})
		})
	}
}

// TestCompleteStreamSingleRoundKeepsWireFailureWhenSiblingCredentialCooling
// pins that exhausting the round budget returns the error that actually came
// from the wire. The failed credential is excluded for the rest of the round;
// a cooling sibling must still provide the next round's wait without replacing
// that error with AllKeysCoolingError.
func TestCompleteStreamSingleRoundKeepsWireFailureWhenSiblingCredentialCooling(t *testing.T) {
	order := &poolAttemptRecorder{}
	cfg, impl := newPoolTestProvider(t, "B", "shared-model", []string{"b1", "b2"}, order, []scriptedCall{{
		err: &APIError{StatusCode: 503, Message: "temporary overload"},
	}})
	cfg.MarkCooldown("b2", time.Minute)
	client := NewClient(cfg, impl, "shared-model", 4096, "sys")
	client.SetStreamRetryRounds(1)

	resp, err := client.CompleteStream(context.Background(), []message.Message{{Role: message.RoleUser, Content: "hi"}}, nil, nil)
	if resp != nil {
		t.Fatalf("response = %#v, want nil after the single round fails", resp)
	}
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr.StatusCode != 503 {
		t.Fatalf("error = %v, want the actual HTTP 503 from b1", err)
	}
	if _, cooling := errors.AsType[*AllKeysCoolingError](err); cooling {
		t.Fatalf("error = %v, want the wire failure instead of a sibling credential's cooling state", err)
	}
	if got := impl.CallCount(); got != 1 {
		t.Fatalf("B calls = %d, want one request before the single-round cap", got)
	}
}

// TestCompleteStreamKeylessDuplicateTargetDoesNotRequestTwicePerRound pins
// the no-credential case: without KeyState there is nothing in the round key
// ledger to exclude a duplicate target entry, so the round must remember the
// target itself after its first real wire failure.
func TestCompleteStreamKeylessDuplicateTargetDoesNotRequestTwicePerRound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		order := &poolAttemptRecorder{}
		pCfg, pImpl := newPoolTestProvider(t, "P", "shared-model", nil, order, []scriptedCall{
			{err: &APIError{StatusCode: 503, Message: "temporary overload"}},
			{err: &APIError{StatusCode: 503, Message: "temporary overload"}},
			{resp: &message.Response{Content: "p recovered"}},
		})
		qCfg, qImpl := newPoolTestProvider(t, "Q", "shared-model", []string{"q-key"}, order, []scriptedCall{
			{err: &APIError{StatusCode: 503, Message: "temporary overload"}},
			{resp: &message.Response{Content: "q recovered"}},
		})
		for _, cfg := range []*ProviderConfig{pCfg, qCfg} {
			cfg.retryDelayBase = 0
			cfg.retryBackoff = config.RetryBackoffFixed
			cfg.retryDelay = 3 * time.Second
			cfg.retryPacingExplicit = true
		}
		client := NewClient(pCfg, pImpl, "shared-model", 4096, "sys")
		client.SetFallbackModels([]FallbackModel{
			{ProviderConfig: pCfg, ProviderImpl: pImpl, ModelID: "shared-model", MaxTokens: 4096},
			{ProviderConfig: qCfg, ProviderImpl: qImpl, ModelID: "shared-model", MaxTokens: 4096},
		})
		client.SetStreamRetryRounds(2)

		start := time.Now()
		resp, err := client.CompleteStream(context.Background(), []message.Message{{Role: message.RoleUser, Content: "hi"}}, nil, nil)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("CompleteStream: %v; attempts=%v", err, order.snapshot())
		}
		if resp == nil || resp.Content != "q recovered" {
			t.Fatalf("response = %#v, want the distinct target to recover", resp)
		}
		if got := pImpl.CallCount(); got != 2 {
			t.Fatalf("P calls = %d, want one per round with the duplicate entry skipped; attempts=%v", got, order.snapshot())
		}
		if got := qImpl.CallCount(); got != 2 {
			t.Fatalf("Q calls = %d, want one per round; attempts=%v", got, order.snapshot())
		}
		if elapsed != 3*time.Second {
			t.Fatalf("elapsed = %v, want the normal fixed round backoff", elapsed)
		}
	})
}

func TestCompleteStreamKeyedDuplicateTargetDoesNotRequestTwicePerRound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shrinkFailureRetryLadder(t, 10*time.Millisecond, 40*time.Millisecond, false)
		order := &poolAttemptRecorder{}
		pCfg, pImpl := newPoolTestProvider(t, "P", "shared-model", []string{"p-key"}, order, []scriptedCall{
			{err: &APIError{StatusCode: 503, Message: "temporary overload"}},
			{resp: &message.Response{Content: "p recovered"}},
		})
		qCfg, qImpl := newPoolTestProvider(t, "Q", "shared-model", []string{"q-key"}, order, []scriptedCall{
			{err: &APIError{StatusCode: 503, Message: "temporary overload"}},
		})
		for _, cfg := range []*ProviderConfig{pCfg, qCfg} {
			cfg.retryBackoff = config.RetryBackoffNone
			cfg.retryDelayBase = 0
		}
		client := NewClient(pCfg, pImpl, "shared-model", 4096, "sys")
		client.SetFallbackModels([]FallbackModel{
			{ProviderConfig: pCfg, ProviderImpl: pImpl, ModelID: "shared-model", MaxTokens: 4096},
			{ProviderConfig: qCfg, ProviderImpl: qImpl, ModelID: "shared-model", MaxTokens: 4096},
		})
		client.SetStreamRetryRounds(2)

		start := time.Now()
		resp, err := client.CompleteStream(context.Background(), []message.Message{{Role: message.RoleUser, Content: "hi"}}, nil, nil)
		if err != nil || resp == nil || resp.Content != "p recovered" {
			t.Fatalf("CompleteStream = (%#v, %v), want P to recover in the next round; attempts=%v", resp, err, order.snapshot())
		}
		if got := pImpl.CallCount(); got != 2 {
			t.Fatalf("P calls = %d, want one attempt in each round; attempts=%v", got, order.snapshot())
		}
		if got := qImpl.CallCount(); got != 1 {
			t.Fatalf("Q calls = %d, want one competing attempt before P's retry; attempts=%v", got, order.snapshot())
		}
		if elapsed := time.Since(start); elapsed != 10*time.Millisecond {
			t.Fatalf("elapsed = %v, want one 10ms contention backoff", elapsed)
		}
	})
}

func TestCompleteStreamKeylessDuplicateTargetSingleRoundKeepsWireFailure(t *testing.T) {
	order := &poolAttemptRecorder{}
	pCfg, pImpl := newPoolTestProvider(t, "P", "shared-model", nil, order, []scriptedCall{
		{err: &APIError{StatusCode: 503, Message: "temporary overload"}},
		{resp: &message.Response{Content: "duplicate should not run"}},
	})
	client := NewClient(pCfg, pImpl, "shared-model", 4096, "sys")
	client.SetFallbackModels([]FallbackModel{
		{ProviderConfig: pCfg, ProviderImpl: pImpl, ModelID: "shared-model", MaxTokens: 4096},
	})
	client.SetStreamRetryRounds(1)

	resp, err := client.CompleteStream(context.Background(), []message.Message{{Role: message.RoleUser, Content: "hi"}}, nil, nil)
	if resp != nil {
		t.Fatalf("response = %#v, want nil after the single round fails", resp)
	}
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr.StatusCode != 503 {
		t.Fatalf("error = %v, want the actual HTTP 503", err)
	}
	if got := pImpl.CallCount(); got != 1 {
		t.Fatalf("P calls = %d, want the duplicate target skipped in the single round", got)
	}
}

// TestCompleteStreamSequentialKeysRestartFromFirstKeyEachRound pins that a
// normal on_failure request does not follow the shared sticky slot of its last
// failure into the next round: k1, k2 both fail, then the next round starts at
// k1 again.
func TestCompleteStreamSequentialKeysRestartFromFirstKeyEachRound(t *testing.T) {
	cfg := testProviderConfigWithKeys("sample", "model", []string{"k1", "k2"})
	disableRetryDelayForTest(cfg)
	impl := &recordingProvider{calls: []scriptedCall{
		{err: &APIError{StatusCode: 503, Message: "temporary overload"}},
		{err: &APIError{StatusCode: 503, Message: "temporary overload"}},
		{resp: &message.Response{Content: "k1 recovered"}},
	}}
	client := NewClient(cfg, impl, "model", 4096, "sys")
	client.SetStreamRetryRounds(2)

	resp, err := client.CompleteStream(context.Background(), []message.Message{{Role: message.RoleUser, Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if resp == nil || resp.Content != "k1 recovered" {
		t.Fatalf("response = %#v", resp)
	}
	want := []string{"k1", "k2", "k1"}
	if len(impl.apiKeys) != len(want) {
		t.Fatalf("attempted keys = %v, want %v", impl.apiKeys, want)
	}
	for i := range want {
		if impl.apiKeys[i] != want[i] {
			t.Fatalf("attempted keys = %v, want %v", impl.apiKeys, want)
		}
	}
}

// TestCompleteStreamVisibleInterruptionAdvancesCredential pins that a visible
// stream interruption without preserved body text ends that credential's round
// opportunity: the retry uses the next credential, never the same key twice in
// one round.
func TestCompleteStreamVisibleInterruptionAdvancesCredential(t *testing.T) {
	cfg := testProviderConfigWithKeys("sample", "model", []string{"k1", "k2"})
	disableRetryDelayForTest(cfg)
	impl := &recordingProvider{calls: []scriptedCall{
		{
			streams: []message.StreamDelta{{
				Type:     "tool_use_start",
				ToolCall: &message.ToolCallDelta{ID: "call-1", Name: "Read"},
			}},
			err: testNetTimeoutErr{timeout: true},
		},
		{resp: &message.Response{Content: "k2 recovered"}},
	}}
	client := NewClient(cfg, impl, "model", 4096, "sys")

	resp, err := client.CompleteStream(context.Background(), []message.Message{{Role: message.RoleUser, Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if resp == nil || resp.Content != "k2 recovered" {
		t.Fatalf("response = %#v", resp)
	}
	if len(impl.apiKeys) != 2 || impl.apiKeys[0] != "k1" || impl.apiKeys[1] != "k2" {
		t.Fatalf("attempted keys = %v, want [k1 k2]: a failed credential must not repeat in one round", impl.apiKeys)
	}
}

// TestCompleteStreamReplayEchoRetryAdvancesCredential pins the same rule for
// the corrective echo retry: the reinforced continuation goes to the next
// credential instead of reusing the key whose reply was discarded.
func TestCompleteStreamReplayEchoRetryAdvancesCredential(t *testing.T) {
	cfg := testProviderConfigWithKeys("responses", "gpt-5.6-sol", []string{"k1", "k2"})
	disableRetryDelayForTest(cfg)
	echo := &replayEchoProvider{}
	recorder := &keyRecordingProvider{inner: echo}
	client := NewClient(cfg, recorder, "gpt-5.6-sol", 1024, "")
	strict := modelcompat.ReplayCompatStrict

	resp, err := callCompleteStreamWithRetryForTest(
		client, context.Background(), cfg, recorder, "gpt-5.6-sol", 1024,
		RequestTuning{ReplayCompat: &strict}, "", strictCurrentTurnReplayMessages(), nil, nil,
		false, nil, -1, &CallStatus{},
	)
	if err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if resp == nil || resp.Content != "continued task" {
		t.Fatalf("response = %#v", resp)
	}
	keys := recorder.attemptedKeys()
	if len(keys) != 2 || keys[0] != "k1" || keys[1] != "k2" {
		t.Fatalf("attempted keys = %v, want [k1 k2]: the echo retry must not reuse a failed credential", keys)
	}
}

// TestCompleteStreamAmbiguousReplayProbeAdvancesCredential pins that the
// unchanged retry and the request-scoped degraded probe both move to another
// credential in the round, then continue in the next round without losing the
// replay level.
func TestCompleteStreamAmbiguousReplayProbeAdvancesCredential(t *testing.T) {
	cfg := NewProviderConfig("responses", config.ProviderConfig{
		Type:   config.ProviderTypeResponses,
		Models: map[string]config.ModelConfig{"gpt-5.6-sol": replayAllModel()},
	}, []string{"k1", "k2"})
	disableRetryDelayForTest(cfg)
	streamErr := func() error {
		return &APIError{Origin: APIErrorOriginSSEEvent, Type: "future_error", Code: "future_stream_failure", Message: "stream failed"}
	}
	impl := &replayRejectingProvider{scriptedErrs: []error{streamErr(), streamErr()}}
	recorder := &keyRecordingProvider{inner: impl}
	client := NewClient(cfg, recorder, "gpt-5.6-sol", 4096, "sys")
	messages := crossProviderReplayMessages()
	messages[1].Provenance.ProviderID = cfg.Name()
	messages[1].Provenance.ModelID = "gpt-5.6-sol"

	resp, err := callCompleteStreamWithRetryForTest(
		client, context.Background(), cfg, recorder, "gpt-5.6-sol", 4096,
		RequestTuning{}, "", messages, nil, nil, false, nil, -2, &CallStatus{},
	)
	if err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if resp == nil || resp.Content != "ok" {
		t.Fatalf("response = %#v", resp)
	}
	keys := recorder.attemptedKeys()
	if len(keys) != 3 || keys[0] != "k1" || keys[1] != "k2" || keys[2] != "k1" {
		t.Fatalf("attempted keys = %v, want [k1 k2 k1]: unchanged retry and probe must not repeat a credential in a round", keys)
	}
	impl.mu.Lock()
	attempts := append([][]message.Message(nil), impl.attempts...)
	impl.mu.Unlock()
	if len(attempts) != 3 {
		t.Fatalf("attempts = %d, want native, unchanged native, degraded probe", len(attempts))
	}
	requireReasoningStrippedProbeShape(t, attempts[2])
}

// TestCompleteStreamTargetParameterErrorSkipsRemainingKeys pins that a
// deterministic request/parameter failure ends the target instead of spending
// the rest of its credentials.
func TestCompleteStreamTargetParameterErrorSkipsRemainingKeys(t *testing.T) {
	cfg := testProviderConfigWithKeys("sample", "model", []string{"k1", "k2"})
	impl := &recordingProvider{calls: []scriptedCall{
		{err: &APIError{StatusCode: 400, Type: "invalid_request_error", Code: "invalid_parameter", Param: "temperature", Message: "unknown parameter temperature"}},
	}}
	client := NewClient(cfg, impl, "model", 4096, "sys")

	_, err := client.CompleteStream(context.Background(), []message.Message{{Role: message.RoleUser, Content: "hi"}}, nil, nil)
	if _, ok := errors.AsType[*APIError](err); !ok {
		t.Fatalf("CompleteStream err = %v, want the parameter rejection", err)
	}
	if got := len(impl.apiKeys); got != 1 {
		t.Fatalf("provider calls = %d, want 1: a target parameter defect must skip its remaining keys", got)
	}
}

// TestCompleteStreamKeyCooldownWaitIsBoundedAndRecovers pins that an
// all-keys-cooling round waits for the persisted recovery instant and then
// retries rather than spinning or failing.
func TestCompleteStreamKeyCooldownWaitIsBoundedAndRecovers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testProviderConfigWithKeys("sample", "model", []string{"k1"})
		disableRetryDelayForTest(cfg)
		impl := &recordingProvider{calls: []scriptedCall{
			{err: &APIError{StatusCode: 429, Message: "rate limited", RetryAfter: 5 * time.Second}},
			{resp: &message.Response{Content: "recovered after cooldown"}},
		}}
		client := NewClient(cfg, impl, "model", 4096, "sys")
		client.SetStreamRetryRounds(2)

		start := time.Now()
		resp, err := client.CompleteStream(context.Background(), []message.Message{{Role: message.RoleUser, Content: "hi"}}, nil, nil)
		if err != nil {
			t.Fatalf("CompleteStream: %v", err)
		}
		if resp == nil || resp.Content != "recovered after cooldown" {
			t.Fatalf("response = %#v", resp)
		}
		if elapsed := time.Since(start); elapsed < 5*time.Second {
			t.Fatalf("elapsed = %v, want the cooling window to be waited out", elapsed)
		}
		if got := impl.CallCount(); got != 2 {
			t.Fatalf("provider calls = %d, want 2", got)
		}
		diagnostics := client.RetryDiagnosticsSnapshot()
		if len(diagnostics.Requests) != 1 {
			t.Fatalf("retry diagnostic requests = %d, want 1", len(diagnostics.Requests))
		}
		var capturedCooldown bool
		for _, event := range diagnostics.Requests[0].Events {
			if event.HTTPStatus == 429 && event.KeyState.Cooling == 1 &&
				event.KeyState.Available == 0 && event.KeyState.NextAvailableAt.After(event.At) {
				capturedCooldown = true
				break
			}
		}
		if !capturedCooldown {
			t.Fatalf("retry diagnostics did not capture the 429 cooldown transition: %+v", diagnostics.Requests[0].Events)
		}
	})
}
