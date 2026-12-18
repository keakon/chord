package llm

import (
	"testing"

	"github.com/keakon/chord/internal/config"
)

func TestIsOutputLimitStopReason(t *testing.T) {
	for _, tc := range []struct {
		stopReason string
		want       bool
	}{
		{"length", true},
		{"max_tokens", true},
		{"MAX_TOKENS", true},
		{"stop", false},
		{"end_turn", false},
		{"tool_calls", false},
		{"interrupted", false},
		{"", false},
	} {
		if got := IsOutputLimitStopReason(tc.stopReason); got != tc.want {
			t.Fatalf("IsOutputLimitStopReason(%q) = %v, want %v", tc.stopReason, got, tc.want)
		}
	}
}

func TestNextRequestOutputLimitFollowsPoolCursor(t *testing.T) {
	primary := NewProviderConfig("sample", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"model-a": {Limit: config.ModelLimit{Context: 264000, Output: 8192}},
		},
	}, []string{"key"})
	fallback := NewProviderConfig("alternate", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"model-b": {Limit: config.ModelLimit{Context: 1000000, Output: 64000}},
			"model-c": {Limit: config.ModelLimit{Context: 1000000}},
		},
	}, []string{"key"})
	client := NewClient(primary, &scriptedProvider{}, "model-a", 64000, "")
	t.Cleanup(client.Close)
	client.SetModelPool([]FallbackModel{
		{ProviderConfig: primary, ModelID: "model-a", MaxTokens: 64000},
		{ProviderConfig: fallback, ModelID: "model-b", MaxTokens: 32000},
		{ProviderConfig: fallback, ModelID: "model-c", MaxTokens: 48000},
	}, 0)
	client.SetOutputTokenMax(16384)

	for _, tc := range []struct {
		cursor int
		want   int
	}{
		{0, 8192},  // the model output limit is below max tokens
		{1, 32000}, // max tokens is below the model output limit
		{2, 48000}, // no model output limit: max tokens alone
	} {
		client.mu.Lock()
		client.poolCursor = tc.cursor
		client.mu.Unlock()
		if got := client.NextRequestOutputLimit(); got != tc.want {
			t.Fatalf("cursor %d: NextRequestOutputLimit() = %d, want %d", tc.cursor, got, tc.want)
		}
	}
}
