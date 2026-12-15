package llm

import (
	"context"
	"testing"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
)

func newSameProviderModelPoolTestConfig() *ProviderConfig {
	models := map[string]config.ModelConfig{
		"gpt-6.3-astra": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
		"gpt-6.2-astra": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
	}
	return NewProviderConfig("sample", config.ProviderConfig{
		Type:   config.ProviderTypeChatCompletions,
		Models: models,
	}, []string{"sample-key"})
}

func TestCompleteStreamTimeoutTriesSiblingModelOnSameProvider(t *testing.T) {
	provider := newSameProviderModelPoolTestConfig()
	primary := &scriptedProvider{calls: []scriptedCall{{
		err: testNetTimeoutErr{timeout: true},
	}}}
	fallback := &scriptedProvider{calls: []scriptedCall{{
		resp: &message.Response{Content: "fallback reply"},
	}}}

	client := NewClient(provider, primary, "gpt-6.3-astra", 4096, "")
	client.SetModelPool([]FallbackModel{
		{ProviderConfig: provider, ProviderImpl: primary, ModelID: "gpt-6.3-astra", MaxTokens: 4096},
		{ProviderConfig: provider, ProviderImpl: fallback, ModelID: "gpt-6.2-astra", MaxTokens: 4096},
	}, 0)

	resp, err := client.CompleteStream(context.Background(), []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream returned error: %v", err)
	}
	if resp == nil || resp.Content != "fallback reply" {
		t.Fatalf("response = %#v, want fallback reply", resp)
	}
	if primary.CallCount() != 1 || fallback.CallCount() != 1 {
		t.Fatalf("calls = (%d, %d), want (1, 1)", primary.CallCount(), fallback.CallCount())
	}
}

func TestCompleteStreamCyclesPoolStartAfterLastAttemptedTarget(t *testing.T) {
	provider := newSameProviderModelPoolTestConfig()
	disableRetryDelayForTest(provider)
	primary := &scriptedProvider{calls: []scriptedCall{{
		err: &APIError{StatusCode: 503, Message: "temporary overload"},
	}, {
		resp: &message.Response{Content: "primary reply"},
	}}}
	fallback := &scriptedProvider{calls: []scriptedCall{
		{err: &APIError{StatusCode: 503, Message: "temporary overload"}},
	}}

	client := NewClient(provider, primary, "gpt-6.3-astra", 4096, "")
	client.SetModelPool([]FallbackModel{
		{ProviderConfig: provider, ProviderImpl: primary, ModelID: "gpt-6.3-astra", MaxTokens: 4096},
		{ProviderConfig: provider, ProviderImpl: fallback, ModelID: "gpt-6.2-astra", MaxTokens: 4096},
	}, 0)
	client.SetStreamRetryRounds(2)

	resp, err := client.CompleteStream(context.Background(), []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
	if err != nil {
		t.Fatalf("CompleteStream returned error: %v", err)
	}
	if resp == nil || resp.Content != "primary reply" {
		t.Fatalf("response = %#v, want primary reply", resp)
	}
	if primary.CallCount() != 2 || fallback.CallCount() != 1 {
		t.Fatalf("calls = (%d, %d), want (2, 1): the second round cycles back to gpt-6.3-astra after the last attempted target", primary.CallCount(), fallback.CallCount())
	}
}

func TestCompleteStreamFailureAdvancesNextRequestToSiblingModel(t *testing.T) {
	provider := newSameProviderModelPoolTestConfig()
	disableRetryDelayForTest(provider)
	primary := &scriptedProvider{calls: []scriptedCall{{
		err: &APIError{StatusCode: 503, Message: "temporary overload"},
	}, {
		err: &APIError{StatusCode: 404, Message: "model not found"},
	}}}
	fallback := &scriptedProvider{calls: []scriptedCall{{
		err: &APIError{StatusCode: 503, Message: "temporary overload"},
	}, {
		err: &APIError{StatusCode: 404, Message: "model not found"},
	}}}

	client := NewClient(provider, primary, "gpt-6.3-astra", 4096, "")
	client.SetModelPool([]FallbackModel{
		{ProviderConfig: provider, ProviderImpl: primary, ModelID: "gpt-6.3-astra", MaxTokens: 4096},
		{ProviderConfig: provider, ProviderImpl: fallback, ModelID: "gpt-6.2-astra", MaxTokens: 4096},
	}, 0)
	client.SetStreamRetryRounds(1)

	_, err := client.CompleteStream(context.Background(), []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
	if err == nil {
		t.Fatal("CompleteStream succeeded, want failed model pool")
	}
	if ref := client.NextRequestModelRef(); ref != "sample/gpt-6.2-astra" {
		t.Fatalf("next request model = %q, want sample/gpt-6.2-astra after pool failure", ref)
	}
}
