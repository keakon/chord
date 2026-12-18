package llm

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
)

func TestCompleteStreamBeforeRetryRoundRunsBeforeNextRound(t *testing.T) {
	cfg := testProviderConfigWithKeys("sample", "model-1", []string{"k1"})
	impl := &recordingProvider{calls: []scriptedCall{
		{resp: &message.Response{Content: "ok after cooldown"}},
	}}
	c := NewClient(cfg, impl, "model-1", 4096, "sys")
	cfg.MarkCooldown("k1", 20*time.Millisecond)

	initial := []message.Message{{Role: "user", Content: "first"}}
	queued := message.Message{Role: "user", Content: "queued during cooldown"}
	cancellation := message.Message{
		Role: message.RoleUser, Kind: message.KindSubAgentCancellation,
		SubAgentCancellation: &message.SubAgentCancellationMetadata{
			TaskID: "task-1", Attempt: 1, Actor: "main agent", Reason: "stop requested",
		},
	}
	calls := 0
	resp, err := c.CompleteStreamWithOptions(context.Background(), initial, nil, nil, CompleteStreamOptions{
		BeforeRetryRound: func(_ context.Context, messages []message.Message) (*RequestSnapshot, error) {
			calls++
			if len(messages) != 1 || messages[0].Content != "first" {
				t.Errorf("retry boundary messages = %#v, want the original request", messages)
			}
			return &RequestSnapshot{Messages: append(messages, queued, cancellation)}, nil
		},
	})
	if err != nil {
		t.Fatalf("CompleteStreamWithOptions returned error: %v", err)
	}
	if resp == nil || resp.Content != "ok after cooldown" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if calls != 1 {
		t.Fatalf("retry boundary calls = %d, want 1", calls)
	}
	if len(impl.messages) != 1 {
		t.Fatalf("provider messages recorded = %d, want 1", len(impl.messages))
	}
	got := impl.messages[0]
	if len(got) != 2 || got[0].Content != "first" || got[1].Content != queued.Content ||
		got[0].Kind == message.KindSubAgentCancellation || got[1].Kind == message.KindSubAgentCancellation {
		t.Fatalf("request did not carry the retry-round input: %#v", got)
	}
}

func TestCompleteStreamBeforeRetryRoundSkipsKeyRotation(t *testing.T) {
	cfg := testProviderConfigWithKeys("sample", "model-1", []string{"k1", "k2"})
	impl := &recordingProvider{calls: []scriptedCall{
		{err: &APIError{StatusCode: 503, Message: "retry another key"}},
		{resp: &message.Response{Content: "ok on the next key"}},
	}}
	c := NewClient(cfg, impl, "model-1", 4096, "sys")

	calls := 0
	resp, err := c.CompleteStreamWithOptions(context.Background(), []message.Message{{Role: "user", Content: "first"}}, nil, nil, CompleteStreamOptions{
		BeforeRetryRound: func(_ context.Context, messages []message.Message) (*RequestSnapshot, error) {
			calls++
			return &RequestSnapshot{Messages: messages}, nil
		},
	})
	if err != nil {
		t.Fatalf("CompleteStreamWithOptions returned error: %v", err)
	}
	if resp == nil || resp.Content != "ok on the next key" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if calls != 0 {
		t.Fatalf("retry boundary calls = %d, want 0 for key rotation inside one round", calls)
	}
}

func TestClientCompleteStreamCompatible400RetriesAfterAllKeysCooling(t *testing.T) {
	cfg := testCompatibleResponsesProviderConfigWithKeys("gateway", "gpt-test", []string{"k1", "k2"})
	disableRetryDelayForTest(cfg)
	impl := &recordingProvider{}
	impl.calls = []scriptedCall{
		{err: &APIError{StatusCode: 400, Message: "Concurrency limit exceeded for user, please retry later", RetryAfter: time.Millisecond}},
		{err: &APIError{StatusCode: 400, Message: "upstream temporarily busy", RetryAfter: time.Millisecond}},
		{resp: &message.Response{Content: "ok after cooldown"}},
	}
	c := NewClient(cfg, impl, "gpt-test", 4096, "sys")

	resp, err := c.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream returned error: %v", err)
	}
	if resp == nil || resp.Content != "ok after cooldown" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if got := impl.apiKeys; len(got) != 3 || got[0] != "k1" || got[1] != "k2" || got[2] != "k1" {
		t.Fatalf("api keys = %#v, want [k1 k2 k1]", got)
	}
}

func TestClientCompleteStreamRetriesConcurrent429AcrossRounds(t *testing.T) {
	cfg := testProviderConfigWithKeys("primary-prov", "primary-model", []string{"k1"})
	disableRetryDelayForTest(cfg)
	impl := &recordingProvider{calls: []scriptedCall{
		{err: &APIError{StatusCode: 429, Message: `{"error":"Too many concurrent requests for this model"}`}},
		{resp: &message.Response{Content: "recovered"}},
	}}
	c := NewClient(cfg, impl, "primary-model", 4096, "sys")

	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	resp, err := c.CompleteStream(ctx, []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream returned error: %v", err)
	}
	if resp == nil || resp.Content != "recovered" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if got := impl.CallCount(); got != 2 {
		t.Fatalf("provider calls = %d, want 2 when retrying transient concurrent-request 429", got)
	}
}

func TestClientCompleteStreamRetriesAfterAllKeysCool(t *testing.T) {
	cfg := testProviderConfigWithKeys("primary-prov", "primary-model", []string{"k1"})
	cfg.MarkCooldown("k1", 50*time.Millisecond)
	impl := &recordingProvider{calls: []scriptedCall{
		{resp: &message.Response{Content: "recovered after cooldown"}},
	}}
	c := NewClient(cfg, impl, "primary-model", 4096, "sys")

	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	resp, err := c.CompleteStream(ctx, []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream returned error: %v", err)
	}
	if resp == nil || resp.Content != "recovered after cooldown" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if got := impl.CallCount(); got != 1 {
		t.Fatalf("provider calls = %d, want 1 after the key cools down", got)
	}
}

func TestCompleteStreamWithRetryKeepsRetryingWhileAllKeysCooling(t *testing.T) {
	primaryCfg := NewProviderConfig("primary-prov", config.ProviderConfig{
		Type:         config.ProviderTypeChatCompletions,
		RetryBackoff: config.RetryBackoffNone,
		Models: map[string]config.ModelConfig{
			"test-model": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
		},
	}, []string{"k1"})
	impl := &recordingProvider{}
	impl.calls = []scriptedCall{
		{resp: &message.Response{Content: "ok after cooldown"}},
	}
	c := NewClient(primaryCfg, impl, "test-model", 4096, "sys")
	primaryCfg.MarkCooldown("k1", 30*time.Millisecond)

	resp, err := callCompleteStreamWithRetryForTest(
		c,
		context.Background(),
		primaryCfg,
		impl,
		"test-model",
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
	if err != nil {
		t.Fatalf("completeStreamWithRetry returned error: %v", err)
	}
	if resp == nil || resp.Content != "ok after cooldown" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if got := impl.CallCount(); got != 1 {
		t.Fatalf("provider calls = %d, want 1 after cooldown wait", got)
	}
}

func TestCompleteStreamRetryRoundUsesEarliestTargetPacing(t *testing.T) {
	shrinkFailureRetryLadder(t, 10*time.Millisecond, 40*time.Millisecond, false)
	primaryCfg := NewProviderConfig("primary-prov", config.ProviderConfig{
		Type:         config.ProviderTypeChatCompletions,
		RetryBackoff: config.RetryBackoffFixed,
		RetryDelayMS: new(config.MaxProviderRetryDelayMS),
		Models: map[string]config.ModelConfig{
			"primary-model": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
		},
	}, []string{"k1"})
	fallbackCfg := NewProviderConfig("fallback-prov", config.ProviderConfig{
		Type:         config.ProviderTypeChatCompletions,
		RetryBackoff: config.RetryBackoffNone,
		Models: map[string]config.ModelConfig{
			"fallback-model": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
		},
	}, []string{"k2"})
	primaryImpl := &recordingProvider{calls: []scriptedCall{
		{err: &APIError{StatusCode: 503, Message: "temporary primary failure"}},
		{resp: &message.Response{Content: "should wait before this call"}},
	}}
	fallbackImpl := &recordingProvider{calls: []scriptedCall{
		{err: &APIError{StatusCode: 503, Message: "temporary fallback failure"}},
		{resp: &message.Response{Content: "fallback ready"}},
	}}
	c := NewClient(primaryCfg, primaryImpl, "primary-model", 4096, "sys")
	c.SetModelPool([]FallbackModel{
		{ProviderConfig: primaryCfg, ProviderImpl: primaryImpl, ModelID: "primary-model", MaxTokens: 4096, ContextLimit: 128000},
		{ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: "fallback-model", MaxTokens: 4096, ContextLimit: 128000},
	}, 0)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	resp, err := c.CompleteStream(ctx, []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err != nil || resp == nil || resp.Content != "fallback ready" {
		t.Fatalf("CompleteStream() = %v, %v; want retry on the ready fallback", resp, err)
	}
	if got := primaryImpl.CallCount(); got != 1 {
		t.Fatalf("primary calls = %d, want 1 before round backoff completes", got)
	}
	if got := fallbackImpl.CallCount(); got != 2 {
		t.Fatalf("fallback calls = %d, want 2", got)
	}
}

func TestCompleteStreamNoneBackoffSingleModelRetriesImmediately(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := NewProviderConfig("primary-prov", config.ProviderConfig{
			Type:         config.ProviderTypeChatCompletions,
			RetryBackoff: config.RetryBackoffNone,
			Models: map[string]config.ModelConfig{
				"test-model": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
			},
		}, []string{"k1"})
		impl := &recordingProvider{calls: []scriptedCall{
			{err: &APIError{StatusCode: 503, Message: "temporarily unavailable"}},
			{resp: &message.Response{Content: "recovered"}},
		}}
		c := NewClient(cfg, impl, "test-model", 4096, "sys")
		defer c.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		var retryDeadline time.Time
		retries := 0
		resp, err := callCompleteStreamWithRetryForTest(
			c,
			ctx,
			cfg,
			impl,
			"test-model",
			4096,
			RequestTuning{},
			"",
			[]message.Message{{Role: "user", Content: "hello"}},
			nil,
			func(delta message.StreamDelta) {
				if delta.Status != nil && delta.Status.Type == message.StatusDeltaRetrying {
					retries++
					retryDeadline = delta.Status.Deadline
				}
			},
			false,
			nil,
			-2,
			&CallStatus{},
		)
		if err != nil || resp == nil || resp.Content != "recovered" {
			t.Fatalf("response=%#v err=%v, want immediate recovery on the single model", resp, err)
		}
		if impl.CallCount() != 2 {
			t.Fatalf("provider calls = %d, want 2", impl.CallCount())
		}
		if retries != 1 || !retryDeadline.IsZero() {
			t.Fatalf("single-model retry statuses=%d deadline=%v, want one immediate retry without a countdown", retries, retryDeadline)
		}
	})
}

func TestCompleteStreamNoneBackoffMultiModelUsesFailureLadder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shrinkFailureRetryLadder(t, 10*time.Millisecond, 40*time.Millisecond, false)
		primaryCfg := NewProviderConfig("primary-prov", config.ProviderConfig{
			Type:         config.ProviderTypeChatCompletions,
			RetryBackoff: config.RetryBackoffNone,
			Models: map[string]config.ModelConfig{
				"primary-model": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
			},
		}, []string{"k1"})
		siblingCfg := NewProviderConfig("sibling-prov", config.ProviderConfig{
			Type:         config.ProviderTypeChatCompletions,
			RetryBackoff: config.RetryBackoffFixed,
			RetryDelayMS: new(60000),
			Models: map[string]config.ModelConfig{
				"sibling-model": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
			},
		}, []string{"k2"})
		primaryImpl := &recordingProvider{calls: []scriptedCall{
			{err: &APIError{StatusCode: 503, Message: "temporarily unavailable"}},
			{err: &APIError{StatusCode: 503, Message: "temporarily unavailable"}},
			{err: &APIError{StatusCode: 503, Message: "temporarily unavailable"}},
			{resp: &message.Response{Content: "recovered"}},
		}}
		siblingImpl := &recordingProvider{calls: []scriptedCall{
			{err: &APIError{StatusCode: 503, Message: "temporarily unavailable"}},
		}}
		c := NewClient(primaryCfg, primaryImpl, "primary-model", 4096, "sys")
		defer c.Close()
		c.SetModelPool([]FallbackModel{
			{ProviderConfig: primaryCfg, ProviderImpl: primaryImpl, ModelID: "primary-model", MaxTokens: 4096, ContextLimit: 128000},
			{ProviderConfig: siblingCfg, ProviderImpl: siblingImpl, ModelID: "sibling-model", MaxTokens: 4096, ContextLimit: 128000},
		}, 0)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		var waits []time.Duration
		resp, err := callCompleteStreamWithRetryForTest(
			c,
			ctx,
			primaryCfg,
			primaryImpl,
			"primary-model",
			4096,
			RequestTuning{},
			"",
			[]message.Message{{Role: "user", Content: "hello"}},
			nil,
			func(delta message.StreamDelta) {
				if delta.Status != nil && delta.Status.Type == message.StatusDeltaRetrying && !delta.Status.Deadline.IsZero() {
					waits = append(waits, time.Until(delta.Status.Deadline))
				}
			},
			true,
			[]FallbackModel{{ProviderConfig: siblingCfg, ProviderImpl: siblingImpl, ModelID: "sibling-model", MaxTokens: 4096, ContextLimit: 128000}},
			-4,
			&CallStatus{},
		)
		if err != nil || resp == nil || resp.Content != "recovered" {
			t.Fatalf("response=%#v err=%v, want recovery after three failures", resp, err)
		}
		if primaryImpl.CallCount() != 4 {
			t.Fatalf("primary calls = %d, want 4", primaryImpl.CallCount())
		}
		if siblingImpl.CallCount() != 1 {
			t.Fatalf("sibling calls = %d, want 1 while its backoff remains active", siblingImpl.CallCount())
		}
		want := []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond}
		if len(waits) != len(want) {
			t.Fatalf("retry waits = %v, want %v", waits, want)
		}
		for i := range want {
			if waits[i] != want[i] {
				t.Fatalf("retry waits = %v, want %v", waits, want)
			}
		}
	})
}

func TestCompleteStreamNoneBackoffMultiModelDoesNotStarveSibling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shrinkFailureRetryLadder(t, time.Second, 20*time.Second, false)
		primaryCfg := NewProviderConfig("primary-prov", config.ProviderConfig{
			Type:         config.ProviderTypeChatCompletions,
			RetryBackoff: config.RetryBackoffNone,
			Models: map[string]config.ModelConfig{
				"primary-model": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
			},
		}, []string{"k1"})
		siblingCfg := NewProviderConfig("sibling-prov", config.ProviderConfig{
			Type:         config.ProviderTypeChatCompletions,
			RetryBackoff: config.RetryBackoffFixed,
			RetryDelayMS: new(20),
			Models: map[string]config.ModelConfig{
				"sibling-model": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
			},
		}, []string{"k2"})
		primaryImpl := &recordingProvider{calls: []scriptedCall{
			{err: &APIError{StatusCode: 503, Message: "temporarily unavailable"}},
			{err: &APIError{StatusCode: 503, Message: "temporarily unavailable"}},
			{err: &APIError{StatusCode: 503, Message: "temporarily unavailable"}},
			{err: &APIError{StatusCode: 503, Message: "temporarily unavailable"}},
		}}
		siblingImpl := &recordingProvider{calls: []scriptedCall{
			{err: &APIError{StatusCode: 503, Message: "temporarily unavailable"}},
			{resp: &message.Response{Content: "sibling recovered"}},
		}}
		c := NewClient(primaryCfg, primaryImpl, "primary-model", 4096, "sys")
		defer c.Close()
		fallbacks := []FallbackModel{{ProviderConfig: siblingCfg, ProviderImpl: siblingImpl, ModelID: "sibling-model", MaxTokens: 4096, ContextLimit: 128000}}
		c.SetModelPool([]FallbackModel{
			{ProviderConfig: primaryCfg, ProviderImpl: primaryImpl, ModelID: "primary-model", MaxTokens: 4096, ContextLimit: 128000},
			fallbacks[0],
		}, 0)
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		resp, err := callCompleteStreamWithRetryForTest(
			c,
			ctx,
			primaryCfg,
			primaryImpl,
			"primary-model",
			4096,
			RequestTuning{},
			"",
			[]message.Message{{Role: "user", Content: "hello"}},
			nil,
			nil,
			true,
			fallbacks,
			-4,
			&CallStatus{},
		)
		if err != nil || resp == nil || resp.Content != "sibling recovered" {
			t.Fatalf("response=%#v err=%v, want sibling recovery without the zero-delay model monopolizing retries", resp, err)
		}
		if primaryImpl.CallCount() != 1 {
			t.Fatalf("primary calls = %d, want 1 before the sibling's retry deadline", primaryImpl.CallCount())
		}
		if siblingImpl.CallCount() != 2 {
			t.Fatalf("sibling calls = %d, want 2", siblingImpl.CallCount())
		}
	})
}

func TestCompleteStreamRetryBudgetAndBackoffArePerTarget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		primaryCfg := NewProviderConfig("primary-prov", config.ProviderConfig{
			Type:         config.ProviderTypeChatCompletions,
			RetryBackoff: config.RetryBackoffExponential,
			RetryDelayMS: new(5),
			Models: map[string]config.ModelConfig{
				"primary-model": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
			},
		}, []string{"k1"})
		siblingCfg := NewProviderConfig("sibling-prov", config.ProviderConfig{
			Type:         config.ProviderTypeChatCompletions,
			RetryBackoff: config.RetryBackoffExponential,
			RetryDelayMS: new(100),
			Models: map[string]config.ModelConfig{
				"sibling-model": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
			},
		}, []string{"k2"})
		primaryImpl := &recordingProvider{calls: []scriptedCall{
			{err: &APIError{StatusCode: 503, Message: "temporarily unavailable"}},
			{err: &APIError{StatusCode: 503, Message: "temporarily unavailable"}},
			{err: &APIError{StatusCode: 503, Message: "temporarily unavailable"}},
			{err: &APIError{StatusCode: 503, Message: "temporarily unavailable"}},
		}}
		siblingImpl := &recordingProvider{calls: []scriptedCall{
			{err: &APIError{StatusCode: 503, Message: "temporarily unavailable"}},
			{err: &APIError{StatusCode: 503, Message: "temporarily unavailable"}},
			{resp: &message.Response{Content: "sibling recovered"}},
		}}
		c := NewClient(primaryCfg, primaryImpl, "primary-model", 4096, "sys")
		defer c.Close()
		fallbacks := []FallbackModel{{ProviderConfig: siblingCfg, ProviderImpl: siblingImpl, ModelID: "sibling-model", MaxTokens: 4096, ContextLimit: 128000}}
		c.SetModelPool([]FallbackModel{
			{ProviderConfig: primaryCfg, ProviderImpl: primaryImpl, ModelID: "primary-model", MaxTokens: 4096, ContextLimit: 128000},
			fallbacks[0],
		}, 0)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		start := time.Now()
		var waits []time.Duration
		resp, err := callCompleteStreamWithRetryForTest(
			c,
			ctx,
			primaryCfg,
			primaryImpl,
			"primary-model",
			4096,
			RequestTuning{},
			"",
			[]message.Message{{Role: "user", Content: "hello"}},
			nil,
			func(delta message.StreamDelta) {
				if delta.Status != nil && delta.Status.Type == message.StatusDeltaRetrying && strings.HasPrefix(delta.Status.Detail, "round ") {
					waits = append(waits, time.Until(delta.Status.Deadline))
				}
			},
			true,
			fallbacks,
			-4,
			&CallStatus{},
		)
		if err != nil || resp == nil || resp.Content != "sibling recovered" {
			t.Fatalf("response=%#v err=%v, want sibling recovery after the primary attempt budget is spent", resp, err)
		}
		if primaryImpl.CallCount() != 4 {
			t.Fatalf("primary calls = %d, want its per-target budget of 4", primaryImpl.CallCount())
		}
		if siblingImpl.CallCount() != 3 {
			t.Fatalf("sibling calls = %d, want 3 after its own two failures and recovery", siblingImpl.CallCount())
		}
		want := []time.Duration{5 * time.Millisecond, 10 * time.Millisecond, 20 * time.Millisecond, 65 * time.Millisecond, 200 * time.Millisecond}
		if len(waits) != len(want) {
			t.Fatalf("retry waits = %v, want %v", waits, want)
		}
		for i := range want {
			if waits[i] != want[i] {
				t.Fatalf("retry waits = %v, want %v", waits, want)
			}
		}
		if elapsed := time.Since(start); elapsed != 300*time.Millisecond {
			t.Fatalf("elapsed = %v, want 300ms across per-target retry rounds", elapsed)
		}
	})
}

func TestCompleteStreamNoneBackoffExhaustedSiblingRetriesImmediately(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shrinkFailureRetryLadder(t, 10*time.Millisecond, 40*time.Millisecond, false)
		primaryCfg := NewProviderConfig("primary-prov", config.ProviderConfig{
			Type:         config.ProviderTypeChatCompletions,
			RetryBackoff: config.RetryBackoffNone,
			Models: map[string]config.ModelConfig{
				"primary-model": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
			},
		}, []string{"k1"})
		siblingCfg := NewProviderConfig("sibling-prov", config.ProviderConfig{
			Type:         config.ProviderTypeChatCompletions,
			RetryBackoff: config.RetryBackoffNone,
			Models: map[string]config.ModelConfig{
				"sibling-model": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
			},
		}, []string{"k2"})
		primaryImpl := &recordingProvider{calls: []scriptedCall{
			{err: &APIError{StatusCode: 503, Message: "temporarily unavailable"}},
			{resp: &message.Response{Content: "primary recovered"}},
		}}
		siblingImpl := &recordingProvider{calls: []scriptedCall{
			{err: &APIError{StatusCode: 404, Message: "model not found"}},
		}}
		c := NewClient(primaryCfg, primaryImpl, "primary-model", 4096, "sys")
		defer c.Close()
		fallbacks := []FallbackModel{{ProviderConfig: siblingCfg, ProviderImpl: siblingImpl, ModelID: "sibling-model", MaxTokens: 4096, ContextLimit: 128000}}
		c.SetModelPool([]FallbackModel{
			{ProviderConfig: primaryCfg, ProviderImpl: primaryImpl, ModelID: "primary-model", MaxTokens: 4096, ContextLimit: 128000},
			fallbacks[0],
		}, 0)
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		start := time.Now()
		var retryCount int
		var retryDeadline time.Time
		resp, err := callCompleteStreamWithRetryForTest(
			c,
			ctx,
			primaryCfg,
			primaryImpl,
			"primary-model",
			4096,
			RequestTuning{},
			"",
			[]message.Message{{Role: "user", Content: "hello"}},
			nil,
			func(delta message.StreamDelta) {
				if delta.Status != nil && delta.Status.Type == message.StatusDeltaRetrying && strings.HasPrefix(delta.Status.Detail, "round ") {
					retryCount++
					retryDeadline = delta.Status.Deadline
				}
			},
			true,
			fallbacks,
			0,
			&CallStatus{},
		)
		if err != nil || resp == nil || resp.Content != "primary recovered" {
			t.Fatalf("response=%#v err=%v, want immediate primary recovery after the sibling is exhausted", resp, err)
		}
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("elapsed = %v, want no retry wait when the exhausted sibling is no longer active", elapsed)
		}
		if primaryImpl.CallCount() != 2 || siblingImpl.CallCount() != 1 {
			t.Fatalf("calls=(%d,%d), want primary retried once and terminal sibling called once", primaryImpl.CallCount(), siblingImpl.CallCount())
		}
		if retryCount != 1 || !retryDeadline.IsZero() {
			t.Fatalf("retry statuses=%d deadline=%v, want one immediate retry without a countdown", retryCount, retryDeadline)
		}
	})
}

func TestCountActiveRetryTargets(t *testing.T) {
	target := func(name string) streamRetryTarget {
		return streamRetryTarget{provider: testProviderConfig(name, "model"), modelID: "model"}
	}
	active := target("active")
	spare := target("spare")
	budgetSpent := target("budget-spent")
	exhausted := target("exhausted")
	rejected := target("rejected")
	targets := []streamRetryTarget{active, spare, budgetSpent, exhausted, rejected, active}
	states := map[streamTargetKey]*targetRetryState{
		spare.key():       {attempts: 1},
		budgetSpent.key(): {attempts: 2},
	}
	exhaustedTargets := map[streamTargetKey]struct{}{exhausted.key(): {}}
	rejectedTargets := map[streamTargetKey]struct{}{rejected.key(): {}}
	if got := countActiveRetryTargets(targets, states, exhaustedTargets, rejectedTargets, true, 2); got != 2 {
		t.Fatalf("active targets = %d, want 2 with per-target budgets, terminal siblings, and duplicate keys excluded", got)
	}
	if got := countActiveRetryTargets(targets, states, exhaustedTargets, rejectedTargets, false, 2); got != 3 {
		t.Fatalf("active targets without hard cap = %d, want 3 including the spent-budget target", got)
	}
}

func TestCompleteStreamRetryAfterSetsSingleTargetCountdown(t *testing.T) {
	const retryAfter = 5 * time.Second
	cfg := testProviderConfigWithKeys("provider", "model-1", []string{"k1"})
	impl := &constantErrProvider{err: &APIError{StatusCode: 429, Message: "rate limited", RetryAfter: retryAfter}}
	c := NewClient(cfg, impl, "model-1", 4096, "sys")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	var cooling []message.StatusDelta
	_, err := c.CompleteStream(ctx, []message.Message{{Role: "user", Content: "hi"}}, nil, func(delta message.StreamDelta) {
		if delta.Type == message.StreamDeltaStatus && delta.Status != nil && delta.Status.Type == message.StatusDeltaCooling {
			cooling = append(cooling, *delta.Status)
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("CompleteStream error = %v, want cancellation after the cooling status", err)
	}
	if got := impl.calls; got != 1 {
		t.Fatalf("provider calls = %d, want one before the Retry-After wait", got)
	}
	if len(cooling) != 1 {
		t.Fatalf("cooling statuses = %d, want exactly one", len(cooling))
	}
	if d := cooling[0].Deadline.Sub(start); d < retryAfter-time.Second || d > retryAfter+time.Second {
		t.Fatalf("cooling deadline is %v after start, want about the server's %v Retry-After", d, retryAfter)
	}
}

func TestCompleteStream503RequestErrorBodyFallsBack(t *testing.T) {
	primaryCfg := testProviderConfigWithKeys("primary", "model-primary", []string{"k1"})
	fallbackCfg := testProviderConfigWithKeys("fallback", "model-fallback", []string{"k2"})
	primaryImpl := &recordingProvider{calls: []scriptedCall{
		{err: &APIError{
			StatusCode: 503,
			Code:       "model_not_found",
			Type:       "invalid_request_error",
			Message:    "Request body buffering capacity is exhausted; retry later",
			RetryAfter: time.Second,
		}},
	}}
	fallbackImpl := &recordingProvider{calls: []scriptedCall{
		{resp: &message.Response{Content: "fallback response"}},
	}}
	c := NewClient(primaryCfg, primaryImpl, "model-primary", 4096, "sys")
	c.SetFallbackModels([]FallbackModel{{
		ProviderConfig: fallbackCfg,
		ProviderImpl:   fallbackImpl,
		ModelID:        "model-fallback",
		MaxTokens:      4096,
		ContextLimit:   128000,
	}})

	resp, err := c.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream returned error: %v", err)
	}
	if resp == nil || resp.Content != "fallback response" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if got := primaryImpl.CallCount(); got != 1 {
		t.Fatalf("primary calls = %d, want 1", got)
	}
	if got := fallbackImpl.CallCount(); got != 1 {
		t.Fatalf("fallback calls = %d, want 1 after transient 503", got)
	}
}

func TestCompleteStream503MissingRequiredParameterDoesNotRotateKeys(t *testing.T) {
	defect := &APIError{StatusCode: 503, Code: "missing_required_parameter", Message: "missing required parameter: capacity"}
	for _, tc := range []struct {
		name              string
		fallback          scriptedCall
		wantErr           error
		wantFallbackCalls int
	}{
		{"fallback succeeds in the first round", scriptedCall{resp: &message.Response{Content: "fallback response"}}, nil, 1},
		{"fallback also fails", scriptedCall{err: &APIError{StatusCode: 503, Message: "temporary overload"}}, defect, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primaryCfg := testProviderConfigWithKeys("primary", "model-primary", []string{"k1", "k2"})
			fallbackCfg := testProviderConfig("fallback", "model-fallback")
			disableRetryDelayForTest(primaryCfg)
			disableRetryDelayForTest(fallbackCfg)
			primaryImpl := &constantErrProvider{err: defect}
			fallbackImpl := &recordingProvider{calls: []scriptedCall{tc.fallback, tc.fallback}}
			c := NewClient(primaryCfg, primaryImpl, "model-primary", 4096, "sys")
			defer c.Close()
			c.SetFallbackModels([]FallbackModel{{
				ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: "model-fallback", MaxTokens: 4096, ContextLimit: 128000,
			}})
			c.SetStreamRetryRounds(2)

			resp, err := c.CompleteStream(t.Context(), []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
			if !errors.Is(err, tc.wantErr) || (resp != nil) != (tc.fallback.resp != nil) || resp != nil && resp.Content != tc.fallback.resp.Content {
				t.Errorf("response = %+v, error = %v; want %+v, %v", resp, err, tc.fallback.resp, tc.wantErr)
			}
			if primaryImpl.calls != 1 || fallbackImpl.CallCount() != tc.wantFallbackCalls {
				t.Errorf("calls = (%d, %d), want (1, %d)", primaryImpl.calls, fallbackImpl.CallCount(), tc.wantFallbackCalls)
			}
		})
	}
}

func TestCompleteStream503ResponsesContractOnlyRetriesTransientSibling(t *testing.T) {
	cfg := testCompatibleResponsesProviderConfigWithKeys("gateway", "gpt-test", []string{"k1"})
	disableRetryDelayForTest(cfg)
	fallbackCfg := testCompatibleResponsesProviderConfigWithKeys("fallback", "gpt-test", []string{"k2"})
	disableRetryDelayForTest(fallbackCfg)
	impl := &recordingProvider{calls: []scriptedCall{{
		err: &APIError{
			StatusCode: 503,
			Code:       invalidResponsesRequestCode,
			Message:    "request shape rejected",
		},
	}}}
	fallbackImpl := &constantErrProvider{err: &APIError{StatusCode: 503, Message: "temporary overload"}}
	client := NewClient(cfg, impl, "gpt-test", 4096, "sys")
	defer client.Close()
	client.SetStreamRetryRounds(2)
	client.SetFallbackModels([]FallbackModel{{
		ProviderConfig: fallbackCfg,
		ProviderImpl:   fallbackImpl,
		ModelID:        "gpt-test",
		MaxTokens:      4096,
		ContextLimit:   128000,
	}})
	retryRoundCalls := 0

	_, err := client.CompleteStreamWithOptions(
		context.Background(),
		[]message.Message{{Role: "user", Content: "hi"}},
		nil,
		nil,
		CompleteStreamOptions{
			BeforeRetryRound: func(context.Context, []message.Message) (*RequestSnapshot, error) {
				retryRoundCalls++
				if retryRoundCalls > 1 {
					return nil, errors.New("unexpected retry round")
				}
				return nil, nil
			},
		},
	)
	if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.StatusCode != 503 || apiErr.Code != invalidResponsesRequestCode {
		t.Fatalf("CompleteStream error = %v, want the original 503 API error", err)
	}
	if retryRoundCalls != 1 {
		t.Fatalf("retry-round callback calls = %d, want 1 for the transient sibling", retryRoundCalls)
	}
	if got := impl.CallCount(); got != 1 {
		t.Fatalf("provider calls = %d, want 1 for a Responses contract refusal", got)
	}
	if got := fallbackImpl.calls; got != 2 {
		t.Fatalf("fallback calls = %d, want 2 before returning the pool's contract refusal", got)
	}
}

func TestCompleteStreamExplicitRetryPacingOverridesRetryAfterWait(t *testing.T) {
	const configuredDelay = 200 * time.Millisecond
	cfg := NewProviderConfig("provider", config.ProviderConfig{
		Type:         config.ProviderTypeChatCompletions,
		RetryBackoff: config.RetryBackoffFixed,
		RetryDelayMS: new(200),
		Models: map[string]config.ModelConfig{
			"model-1": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
		},
	}, []string{"k1"})
	impl := &constantErrProvider{err: &APIError{StatusCode: 429, Message: "rate limited", RetryAfter: 10 * time.Second}}
	c := NewClient(cfg, impl, "model-1", 4096, "sys")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	var cooling []message.StatusDelta
	_, err := c.CompleteStream(ctx, []message.Message{{Role: "user", Content: "hi"}}, nil, func(delta message.StreamDelta) {
		if delta.Type == message.StreamDeltaStatus && delta.Status != nil && delta.Status.Type == message.StatusDeltaCooling {
			cooling = append(cooling, *delta.Status)
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("CompleteStream error = %v, want cancellation after the cooling status", err)
	}
	if len(cooling) != 1 {
		t.Fatalf("cooling statuses = %d, want exactly one", len(cooling))
	}
	if d := cooling[0].Deadline.Sub(start); d < configuredDelay/2 || d > time.Second {
		t.Fatalf("cooling deadline is %v after start, want configured %v instead of Retry-After", d, configuredDelay)
	}
}

func TestCompleteStreamRetriesEarlierSiblingBeforeRetryAfterExpires(t *testing.T) {
	primaryCfg := testProviderConfigWithKeys("primary", "model-primary", []string{"k1"})
	fallbackCfg := NewProviderConfig("fallback", config.ProviderConfig{
		Type:         config.ProviderTypeChatCompletions,
		RetryBackoff: config.RetryBackoffFixed,
		RetryDelayMS: new(100),
		Models: map[string]config.ModelConfig{
			"model-fallback": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
		},
	}, []string{"k2"})
	primaryImpl := &constantErrProvider{err: &APIError{StatusCode: 429, Message: "rate limited", RetryAfter: time.Minute}}
	fallbackImpl := &recordingProvider{calls: []scriptedCall{
		{err: &APIError{StatusCode: 503, Message: "temporarily unavailable"}},
		{resp: &message.Response{Content: "recovered on fallback"}},
	}}
	c := NewClient(primaryCfg, primaryImpl, "model-primary", 4096, "sys")
	c.SetFallbackModels([]FallbackModel{{
		ProviderConfig: fallbackCfg,
		ProviderImpl:   fallbackImpl,
		ModelID:        "model-fallback",
		MaxTokens:      4096,
		ContextLimit:   128000,
	}})

	start := time.Now()
	resp, err := c.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hi"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream returned error: %v", err)
	}
	if resp == nil || resp.Content != "recovered on fallback" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("elapsed = %v, want fallback retry before primary Retry-After expires", elapsed)
	}
	if got := primaryImpl.calls; got != 1 {
		t.Fatalf("primary calls = %d, want 1 while its key remains in cooldown", got)
	}
	if got := fallbackImpl.CallCount(); got != 2 {
		t.Fatalf("fallback calls = %d, want retry after its configured 100ms delay", got)
	}
}

func TestCompleteStreamRetryBackoffFollowsPinnedCursor(t *testing.T) {
	shrinkFailureRetryLadder(t, 10*time.Millisecond, 40*time.Millisecond, false)
	primaryCfg := NewProviderConfig("primary-prov", config.ProviderConfig{
		Type:         config.ProviderTypeChatCompletions,
		RetryBackoff: config.RetryBackoffFixed,
		RetryDelayMS: new(config.MaxProviderRetryDelayMS),
		Models: map[string]config.ModelConfig{
			"primary-model": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
		},
	}, []string{"k1"})
	fallbackCfg := NewProviderConfig("fallback-prov", config.ProviderConfig{
		Type:         config.ProviderTypeChatCompletions,
		RetryBackoff: config.RetryBackoffNone,
		Models: map[string]config.ModelConfig{
			"fallback-model": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
		},
	}, []string{"k2"})
	primaryImpl := &recordingProvider{calls: []scriptedCall{
		{err: &APIError{StatusCode: 503, Message: "use fallback"}},
		{err: &APIError{StatusCode: 503, Message: "primary still unavailable"}},
	}}
	fallbackImpl := &recordingProvider{calls: []scriptedCall{
		{resp: &message.Response{Content: "pin fallback"}},
		{err: &APIError{StatusCode: 503, Message: "retry fallback"}},
		{resp: &message.Response{Content: "fallback recovered"}},
	}}
	c := NewClient(primaryCfg, primaryImpl, "primary-model", 4096, "sys")
	c.SetModelPool([]FallbackModel{
		{ProviderConfig: primaryCfg, ProviderImpl: primaryImpl, ModelID: "primary-model", MaxTokens: 4096, ContextLimit: 128000},
		{ProviderConfig: fallbackCfg, ProviderImpl: fallbackImpl, ModelID: "fallback-model", MaxTokens: 4096, ContextLimit: 128000},
	}, 0)

	resp, err := c.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "first"}}, nil, nil)
	if err != nil || resp == nil || resp.Content != "pin fallback" {
		t.Fatalf("first CompleteStream() = %#v, %v", resp, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	resp, err = c.CompleteStream(ctx, []message.Message{{Role: "user", Content: "second"}}, nil, nil)
	if err != nil {
		t.Fatalf("second CompleteStream() error = %v", err)
	}
	if resp == nil || resp.Content != "fallback recovered" {
		t.Fatalf("second response = %#v, want fallback recovery", resp)
	}
}

func TestCompleteStreamWithRetryDoesNotCountPureCoolingRoundAsSoftRetry(t *testing.T) {
	primaryCfg := testProviderConfigWithKeys("primary-prov", "gpt-test", []string{"k1"})
	primaryCfg.MarkCooldown("k1", 20*time.Millisecond)
	impl := &recordingProvider{}
	impl.calls = []scriptedCall{
		{resp: &message.Response{Content: "ok after cooldown"}},
	}
	c := NewClient(primaryCfg, impl, "gpt-test", 4096, "sys")

	var retryingStatuses []string
	resp, err := callCompleteStreamWithRetryForTest(
		c,
		context.Background(),
		primaryCfg,
		impl,
		"gpt-test",
		4096,
		RequestTuning{},
		"",
		[]message.Message{{Role: "user", Content: "hi"}},
		nil,
		func(delta message.StreamDelta) {
			if delta.Type == message.StreamDeltaStatus && delta.Status != nil && delta.Status.Type == "retrying" {
				retryingStatuses = append(retryingStatuses, delta.Status.Detail)
			}
		},
		false,
		nil,
		1,
		&CallStatus{},
	)
	if err != nil {
		t.Fatalf("completeStreamWithRetry returned error: %v", err)
	}
	if resp == nil || resp.Content != "ok after cooldown" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if got := impl.CallCount(); got != 1 {
		t.Fatalf("provider calls = %d, want 1 after cooldown wait", got)
	}
	if len(retryingStatuses) != 0 {
		t.Fatalf("pure cooling round emitted retrying statuses: %#v", retryingStatuses)
	}
}

func TestCompleteStreamWithRetryPrefersShortestRoundWaitAcrossModels(t *testing.T) {
	primaryCfg := testProviderConfigWithKeys("primary-prov", "gpt-primary", []string{"k1"})
	fallbackCfg := testProviderConfigWithKeys("fallback-prov", "gpt-fallback", []string{"k2"})
	primaryCfg.MarkCooldown("k1", time.Minute)
	fallbackCfg.MarkCooldown("k2", 50*time.Millisecond)
	implPrimary := &recordingProvider{}
	implFallback := &recordingProvider{}
	implFallback.calls = []scriptedCall{{resp: &message.Response{Content: "ok after short wait"}}}
	c := NewClient(primaryCfg, implPrimary, "gpt-primary", 4096, "sys")
	c.SetFallbackModels([]FallbackModel{{
		ProviderConfig: fallbackCfg,
		ProviderImpl:   implFallback,
		ModelID:        "gpt-fallback",
		MaxTokens:      4096,
		ContextLimit:   128000,
	}})

	start := time.Now()
	resp, err := callCompleteStreamWithRetryForTest(
		c,
		context.Background(),
		primaryCfg,
		implPrimary,
		"gpt-primary",
		4096,
		RequestTuning{},
		"",
		[]message.Message{{Role: "user", Content: "hi"}},
		nil,
		nil,
		true,
		c.fallbackModels,
		2,
		&CallStatus{},
	)
	if err != nil {
		t.Fatalf("completeStreamWithRetry returned error: %v", err)
	}
	if resp == nil || resp.Content != "ok after short wait" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	elapsed := time.Since(start)
	if elapsed > 5*time.Second {
		t.Fatalf("elapsed = %v, want to avoid waiting for the 1m primary cooldown", elapsed)
	}
}

func TestMergeRoundWaitPrefersShortestCoolingWindow(t *testing.T) {
	got := mergeCoolingWindow(roundCoolingWait{}, time.Minute, maxCoolingWait)
	got = mergeCoolingWindow(got, time.Second, maxCoolingWait)
	if got.sleep != time.Second || got.recovery != time.Second {
		t.Fatalf("mergeCoolingWindow(1m, 1s) = %+v, want 1s for both", got)
	}
	got = mergeCoolingWindow(roundCoolingWait{}, 0, maxCoolingWait)
	if got.sleep != time.Second || got.recovery != time.Second {
		t.Fatalf("mergeCoolingWindow(0) = %+v, want the 1s floor for both", got)
	}
	// A capped pool sleeps for the re-probe interval but still reports the real
	// recovery instant, so the countdown never promises an earlier request.
	got = mergeCoolingWindow(roundCoolingWait{}, 2*time.Minute, maxCoolingWait)
	if got.sleep != maxCoolingWait {
		t.Fatalf("mergeCoolingWindow(2m).sleep = %v, want the %v re-probe cap", got.sleep, maxCoolingWait)
	}
	if got.recovery != 2*time.Minute {
		t.Fatalf("mergeCoolingWindow(2m).recovery = %v, want the real 2m window", got.recovery)
	}
	// An uncapped pool (single target) sleeps until the real recovery instant.
	got = mergeCoolingWindow(roundCoolingWait{}, 3*time.Hour, 0)
	if got.sleep != 3*time.Hour || got.recovery != 3*time.Hour {
		t.Fatalf("mergeCoolingWindow(3h, uncapped) = %+v, want 3h for both", got)
	}
	// The shortest sleep and the shortest recovery can come from different
	// targets, and each must keep its own minimum.
	got = mergeCoolingWindow(roundCoolingWait{}, 30*time.Minute, maxCoolingWait)
	got = mergeCoolingWindow(got, 5*time.Minute, maxCoolingWait)
	if got.sleep != maxCoolingWait {
		t.Fatalf("merged sleep = %v, want the %v re-probe cap", got.sleep, maxCoolingWait)
	}
	if got.recovery != 5*time.Minute {
		t.Fatalf("merged recovery = %v, want the shortest real window", got.recovery)
	}

}

func TestCoolingWaitCapDependsOnPoolShape(t *testing.T) {
	if got := coolingWaitCap(false, nil); got != 0 {
		t.Fatalf("coolingWaitCap(false, nil) = %v, want 0 (uncapped single target)", got)
	}
	if got := coolingWaitCap(true, nil); got != 0 {
		t.Fatalf("coolingWaitCap(true, nil) = %v, want 0 (uncapped single target)", got)
	}
	if got := coolingWaitCap(true, []FallbackModel{{ModelID: "model-1"}}); got != maxCoolingWait {
		t.Fatalf("coolingWaitCap(true, 1 fallback) = %v, want %v", got, maxCoolingWait)
	}
}

func TestCompleteStreamCoolingStatusUsesMergedRoundWait(t *testing.T) {
	primaryCfg := testProviderConfigWithKeys("primary-prov", "gpt-primary", []string{"k1"})
	fallbackCfg := testProviderConfigWithKeys("fallback-prov", "gpt-fallback", []string{"k2"})
	primaryCfg.MarkCooldown("k1", 700*time.Millisecond)
	fallbackCfg.MarkCooldown("k2", time.Minute)
	implPrimary := &recordingProvider{}
	implPrimary.calls = []scriptedCall{{resp: &message.Response{Content: "ok after short cooling"}}}
	implFallback := &recordingProvider{}
	c := NewClient(primaryCfg, implPrimary, "gpt-primary", 4096, "sys")
	c.SetFallbackModels([]FallbackModel{{
		ProviderConfig: fallbackCfg,
		ProviderImpl:   implFallback,
		ModelID:        "gpt-fallback",
		MaxTokens:      4096,
		ContextLimit:   128000,
	}})

	start := time.Now()
	var coolingDetails []string
	var coolingDeadlines []time.Time
	resp, err := c.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hi"}}, nil, func(delta message.StreamDelta) {
		if delta.Type == "status" && delta.Status != nil && delta.Status.Type == "cooling" {
			coolingDetails = append(coolingDetails, delta.Status.Detail)
			coolingDeadlines = append(coolingDeadlines, delta.Status.Deadline)
		}
	})
	if err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if resp == nil || resp.Content != "ok after short cooling" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if len(coolingDetails) == 0 {
		t.Fatal("expected at least one cooling status")
	}
	if got := coolingDetails[len(coolingDetails)-1]; got != "1s" {
		t.Fatalf("last cooling detail = %q, want 1s", got)
	}
	// The status bar counts down from this deadline, so it must be a real
	// future instant derived from the merged wait, not a zero value.
	lastDeadline := coolingDeadlines[len(coolingDeadlines)-1]
	if !lastDeadline.After(start) || lastDeadline.Sub(start) > time.Minute {
		t.Fatalf("last cooling deadline = %v (%v after start), want within the merged wait", lastDeadline, lastDeadline.Sub(start))
	}
}

func TestCompleteStreamSingleTargetCoolingWaitsForRealRecovery(t *testing.T) {
	const cooldown = 30 * time.Minute
	cfg := testProviderConfigWithKeys("only-prov", "only-model", []string{"k1"})
	// MarkCooldown clamps to maxProviderRetryDelay, so a window this long only
	// comes from a confirmed quota reset instant: it carries the provider's own
	// reset time and is not bounded by retry_after_max_s, which caps only a
	// Retry-After hint.
	start := time.Now()
	cfg.MarkQuotaExhaustedUntil("k1", start.Add(cooldown))
	impl := &recordingProvider{}
	c := NewClient(cfg, impl, "only-model", 4096, "sys")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var coolingDeadlines []time.Time
	var coolingDetails []string
	// The first cooling status is emitted before the round sleeps, so cancelling
	// from the callback observes the intended wait without waiting it out.
	_, err := c.CompleteStream(ctx, []message.Message{{Role: "user", Content: "hi"}}, nil, func(delta message.StreamDelta) {
		if delta.Type == message.StreamDeltaStatus && delta.Status != nil && delta.Status.Type == message.StatusDeltaCooling {
			coolingDeadlines = append(coolingDeadlines, delta.Status.Deadline)
			coolingDetails = append(coolingDetails, delta.Status.Detail)
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("CompleteStream err = %v, want context.Canceled after observing the cooling status", err)
	}
	if got := impl.CallCount(); got != 0 {
		t.Fatalf("provider calls = %d, want 0 while the only key is cooling", got)
	}
	if len(coolingDeadlines) == 0 {
		t.Fatal("expected a cooling status for the single-target pool")
	}
	deadline := coolingDeadlines[0]
	elapsed := deadline.Sub(start)
	if elapsed <= maxCoolingWait {
		t.Fatalf("cooling deadline = %v after start, want the real %v recovery instant instead of the %v re-probe cap", elapsed, cooldown, maxCoolingWait)
	}
	// The deadline is stamped a moment after the remaining window is measured,
	// so it may land just past the reset instant.
	if elapsed > cooldown+time.Second {
		t.Fatalf("cooling deadline = %v after start, want at most the %v cooldown", elapsed, cooldown)
	}
	if got := coolingDetails[0]; got != cooldown.String() {
		t.Fatalf("cooling detail = %q, want %v", got, cooldown)
	}
}

func TestCompleteStreamCoolingWaitReportsCauseFromBackgroundCaller(t *testing.T) {
	cfg := testProviderConfigWithKeys("only-prov", "only-model", []string{"k1"})
	err401 := error(&APIError{StatusCode: 401, Message: "unauthorized"})
	// A background caller (memory extraction, compaction or thinking translation)
	// has no stream callback; the failure must still be recorded on the shared
	// key state so the next request can explain the cooling wait it runs into.
	if res := markKeyCooldown(context.Background(), cfg, "k1", "only-model", err401); !res.cooldownApplied {
		t.Fatal("markKeyCooldown(401) cooldownApplied = false, want the key to enter cooldown")
	}
	impl := &recordingProvider{}
	c := NewClient(cfg, impl, "only-model", 4096, "sys")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var retryDeltas []message.StreamDelta
	var coolingStatuses int
	_, err := c.CompleteStream(ctx, []message.Message{{Role: "user", Content: "hi"}}, nil, func(delta message.StreamDelta) {
		switch {
		case delta.Type == message.StreamDeltaRetryError:
			retryDeltas = append(retryDeltas, delta)
		case delta.Type == message.StreamDeltaStatus && delta.Status != nil && delta.Status.Type == message.StatusDeltaCooling:
			// Cancel from the first cooling status: the cause is reported right
			// after it, before the round actually sleeps.
			coolingStatuses++
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("CompleteStream err = %v, want context.Canceled after observing the cooling status", err)
	}
	if got := impl.CallCount(); got != 0 {
		t.Fatalf("provider calls = %d, want 0 while the only key is cooling", got)
	}
	if coolingStatuses != 1 {
		t.Fatalf("cooling statuses = %d, want 1", coolingStatuses)
	}
	if len(retryDeltas) != 1 {
		t.Fatalf("retry errors = %d, want exactly 1 for the recorded cause", len(retryDeltas))
	}
	if retryDeltas[0].Err != err401 {
		t.Fatalf("retry error = %v, want the recorded 401", retryDeltas[0].Err)
	}
	if retryDeltas[0].Provider != "only-prov" || retryDeltas[0].Model != "only-model" {
		t.Fatalf("retry error route = (%q, %q), want (only-prov, only-model)", retryDeltas[0].Provider, retryDeltas[0].Model)
	}
}

func TestCompleteStreamCoolingWaitDoesNotRepeatCauseReportedByAttempt(t *testing.T) {
	cfg := testProviderConfigWithKeys("only-prov", "only-model", []string{"k1"})
	cfg.retryDelayBase = -1 // test hook: a round with no backoff re-probes immediately
	impl := &constantErrProvider{err: &APIError{StatusCode: 401, Message: "unauthorized"}}
	c := NewClient(cfg, impl, "only-model", 4096, "sys")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var retryErrs []error
	coolingSeen := false
	_, err := c.CompleteStream(ctx, []message.Message{{Role: "user", Content: "hi"}}, nil, func(delta message.StreamDelta) {
		switch {
		case delta.Type == message.StreamDeltaRetryError:
			retryErrs = append(retryErrs, delta.Err)
		case delta.Type == message.StreamDeltaStatus && delta.Status != nil && delta.Status.Type == message.StatusDeltaCooling:
			coolingSeen = true
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("CompleteStream err = %v, want context.Canceled after observing the cooling status", err)
	}
	if got := impl.calls; got != 1 {
		t.Fatalf("provider calls = %d, want 1: the 401 attempt must not be retried while its key cools", got)
	}
	if !coolingSeen {
		t.Fatal("expected a cooling status once the only key was put into cooldown")
	}
	// The attempt's 401 already reached the panel as a retry error; the cooling
	// wait must not record the same cause a second time.
	if len(retryErrs) != 1 {
		t.Fatalf("retry errors = %d (%v), want exactly 1", len(retryErrs), retryErrs)
	}
}

func TestCompleteStreamDrainsBackgroundKeyFailureOnce(t *testing.T) {
	cfg := testProviderConfigWithKeys("drain-prov", "drain-model", []string{"k1", "k2"})
	err401 := error(&APIError{StatusCode: 401, Message: "unauthorized"})
	// A background caller has no stream callback, so its 401 cools k1 without
	// ever reaching the UI. k2 keeps the next request from waiting, which makes
	// the drained report the only trace of that failure.
	if res := markKeyCooldown(context.Background(), cfg, "k1", "drain-model", err401); !res.cooldownApplied {
		t.Fatal("markKeyCooldown(401) cooldownApplied = false, want the key to enter cooldown")
	}
	impl := &recordingProvider{}
	impl.calls = []scriptedCall{{resp: &message.Response{Content: "ok"}}}
	c := NewClient(cfg, impl, "drain-model", 4096, "sys")

	var retryDeltas []message.StreamDelta
	resp, err := c.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hi"}}, nil, func(delta message.StreamDelta) {
		if delta.Type == message.StreamDeltaRetryError {
			retryDeltas = append(retryDeltas, delta)
		}
	})
	if err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if resp == nil || resp.Content != "ok" {
		t.Fatalf("unexpected response: %#v", resp)
	}
	if len(retryDeltas) != 1 {
		t.Fatalf("retry errors = %d (%v), want exactly 1 drained background failure", len(retryDeltas), retryDeltas)
	}
	if retryDeltas[0].Err != err401 {
		t.Fatalf("retry error = %v, want the recorded 401", retryDeltas[0].Err)
	}
	if retryDeltas[0].Provider != "drain-prov" || retryDeltas[0].Model != "drain-model" {
		t.Fatalf("retry error route = (%q, %q), want (drain-prov, drain-model)", retryDeltas[0].Provider, retryDeltas[0].Model)
	}
	if got := impl.CallCount(); got != 1 {
		t.Fatalf("provider calls = %d, want 1: k2 must serve the request while k1 cools", got)
	}

	// The next request must not replay the same failure.
	impl.calls = append(impl.calls, scriptedCall{resp: &message.Response{Content: "ok again"}})
	var repeated []message.StreamDelta
	if _, err := c.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hi again"}}, nil, func(delta message.StreamDelta) {
		if delta.Type == message.StreamDeltaRetryError {
			repeated = append(repeated, delta)
		}
	}); err != nil {
		t.Fatalf("second CompleteStream: %v", err)
	}
	if len(repeated) != 0 {
		t.Fatalf("second request retry errors = %d (%v), want none", len(repeated), repeated)
	}
}

func TestCompleteStreamTerminalFailureIsNotQueuedAsRetryError(t *testing.T) {
	structural400 := &APIError{StatusCode: 400, Code: "invalid_argument", Message: "invalid assistant message"}
	drainRetryErrors := func(cfg *ProviderConfig) int {
		n := 0
		cfg.drainPendingKeyReports(func(delta message.StreamDelta) {
			if delta.Type == message.StreamDeltaRetryError {
				n++
			}
		})
		return n
	}
	run := func(cb StreamCallback) *ProviderConfig {
		cfg := testProviderConfigWithKeys("gateway", "model-1", []string{"k1"})
		c := NewClient(cfg, &constantErrProvider{err: structural400}, "model-1", 4096, "sys")
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := c.CompleteStream(ctx, []message.Message{{Role: "user", Content: "hi"}}, nil, cb); err == nil {
			t.Fatal("CompleteStream err = nil, want the terminal 400")
		}
		return cfg
	}

	// A terminal request error is returned directly and must not be duplicated
	// as a pending key-retry report.
	if got := drainRetryErrors(run(nil)); got != 0 {
		t.Fatalf("background request: drained retry errors = %d, want 0", got)
	}
	// A request with a callback returns the failure as its own error; replaying
	// it later would record the same failure twice.
	if got := drainRetryErrors(run(func(message.StreamDelta) {})); got != 0 {
		t.Fatalf("foreground request: drained retry errors = %d, want 0", got)
	}
}

func TestCompleteStreamRetryRoundEmitsDeadlineForScheduledWait(t *testing.T) {
	cfg := testProviderConfig("provider", "model-1")
	impl := &constantErrProvider{err: &APIError{StatusCode: 503, Message: "no available accounts"}}
	c := NewClient(cfg, impl, "model-1", 4096, "sys")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	var details []string
	var deadlines []time.Time
	// The retrying status is emitted before the round sleeps, so cancelling
	// from the callback observes the deadline without waiting it out.
	_, err := c.CompleteStream(ctx, []message.Message{{Role: "user", Content: "hi"}}, nil, func(delta message.StreamDelta) {
		if delta.Type != message.StreamDeltaStatus || delta.Status == nil || delta.Status.Type != message.StatusDeltaRetrying {
			return
		}
		details = append(details, delta.Status.Detail)
		deadlines = append(deadlines, delta.Status.Deadline)
		cancel()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("CompleteStream err = %v, want context.Canceled after observing the retry round", err)
	}
	if got := impl.calls; got != 1 {
		t.Fatalf("provider calls = %d, want 1 before the round backed off", got)
	}
	if len(deadlines) != 1 {
		t.Fatalf("retrying statuses = %d, want 1", len(deadlines))
	}
	if got := details[0]; got != "round 2" {
		t.Fatalf("retrying detail = %q, want round 2", got)
	}
	if d := deadlines[0].Sub(start); d < 500*time.Millisecond || d > 1100*time.Millisecond {
		t.Fatalf("retrying deadline = %v after start, want a jittered 1s round delay", d)
	}
}

func TestRetryPlanJittersOnlyDefaultBackoff(t *testing.T) {
	cfg := testProviderConfig("provider", "model-1")
	now := time.Now()
	summary := streamRoundAttemptSummary{retryWaitTargets: []roundRetryWaitTarget{{
		key:      streamRetryTarget{provider: cfg, modelID: "model-1"}.key(),
		provider: cfg, observed: now, failureCount: 10,
	}}}
	deadlines := make(map[streamTargetKey]time.Time)
	summary.nextRetryWaitPlan(1, deadlines)
	key := streamRetryTarget{provider: cfg, modelID: "model-1"}.key()
	if d := deadlines[key].Sub(now); d < time.Minute/2 || d >= time.Minute {
		t.Fatalf("default retry delay = %v, want [30s, 60s)", d)
	}
	cfg.retryPacingExplicit = true
	summary.nextRetryWaitPlan(1, deadlines)
	if d := deadlines[key].Sub(now); d != time.Minute {
		t.Fatalf("explicit retry delay = %v, want 60s", d)
	}
}

func TestRetryPlanSharesDeadlineAcrossDuplicateTargetEntries(t *testing.T) {
	shrinkFailureRetryLadder(t, 10*time.Millisecond, 40*time.Millisecond, false)
	cfg := testProviderConfig("provider", "model-1")
	cfg.retryBackoff = config.RetryBackoffNone
	now := time.Now()
	key := streamRetryTarget{provider: cfg, modelID: "model-1"}.key()
	summary := streamRoundAttemptSummary{retryWaitTargets: []roundRetryWaitTarget{
		{key: key, provider: cfg, observed: now, failureCount: 1},
		{key: key, provider: cfg, observed: now, failureCount: 1},
	}}
	deadlines := make(map[streamTargetKey]time.Time)
	summary.nextRetryWaitPlan(2, deadlines)
	if len(deadlines) != 1 {
		t.Fatalf("retry deadlines = %d, want one shared deadline for duplicate target entries", len(deadlines))
	}
	if got := deadlines[key]; !got.Equal(now.Add(failureRetryBase)) {
		t.Fatalf("shared retry deadline = %v, want %v", got, now.Add(failureRetryBase))
	}
}

func TestCompleteStreamImmediateRetryRoundCarriesNoDeadline(t *testing.T) {
	cfg := testProviderConfig("provider", "model-1")
	cfg.retryDelayBase = -1 // test hook: a round with no backoff re-probes immediately
	impl := &constantErrProvider{err: &APIError{StatusCode: 503, Message: "no available accounts"}}
	c := NewClient(cfg, impl, "model-1", 4096, "sys")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var statuses []message.StatusDelta
	_, err := c.CompleteStream(ctx, []message.Message{{Role: "user", Content: "hi"}}, nil, func(delta message.StreamDelta) {
		if delta.Type != message.StreamDeltaStatus || delta.Status == nil || delta.Status.Type != message.StatusDeltaRetrying {
			return
		}
		statuses = append(statuses, *delta.Status)
		cancel()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("CompleteStream err = %v, want context.Canceled", err)
	}
	if len(statuses) != 1 {
		t.Fatalf("retrying statuses = %d, want 1", len(statuses))
	}
	if got := statuses[0].Detail; got != "round 2" {
		t.Fatalf("retrying detail = %q, want round 2", got)
	}
	if !statuses[0].Deadline.IsZero() {
		t.Fatalf("immediate retry round deadline = %v, want zero: it re-probes with nothing to count down", statuses[0].Deadline)
	}
}
