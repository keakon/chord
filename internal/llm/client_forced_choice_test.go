package llm

import (
	"errors"
	"testing"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
)

// invalidArgumentErr is the structured request-shape 400 a compatible backend
// returns for a refused forced tool choice.
func invalidArgumentErr() *APIError {
	return &APIError{
		StatusCode: 400,
		Code:       "invalid_argument",
		Type:       "upstream_error",
		Message:    "Request contains an invalid argument.",
	}
}

func TestForcedToolChoiceDowngradeUsesExplicitCompatibilityOnly(t *testing.T) {
	for _, tc := range []struct {
		name     string
		compat   *config.ForcedToolChoiceCompatConfig
		wantDrop bool
	}{
		{name: "default"},
		{name: "auto_only", compat: &config.ForcedToolChoiceCompatConfig{AutoOnly: new(true)}, wantDrop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := NewProviderConfig("sample", config.ProviderConfig{
				Models: map[string]config.ModelConfig{"test-model": {Compat: &config.ModelCompatConfig{ForcedToolChoice: tc.compat}}},
			}, nil)
			if got := forcedToolChoiceDowngraded(provider, "test-model", "required"); got != tc.wantDrop {
				t.Fatalf("forcedToolChoiceDowngraded = %v, want %v", got, tc.wantDrop)
			}
		})
	}
}

func TestStructuredForcedToolChoiceRejectionStopsAfterOneRequest(t *testing.T) {
	provider := testProviderConfig("sample", "test-model")
	rejection := invalidArgumentErr()
	impl := &scriptedProvider{calls: []scriptedCall{{err: rejection}}}
	client := NewClient(provider, impl, "test-model", 4096, "")
	defer client.Close()
	client.MergeNextRequestTuningOverride(RequestTuning{OpenAI: OpenAITuning{ToolChoice: "required"}})

	_, err := client.CompleteStream(t.Context(), []message.Message{{Role: message.RoleUser, Content: "Sample"}},
		[]message.ToolDefinition{{Name: "sample_tool", InputSchema: map[string]any{"type": "object"}}}, nil)
	if !errors.Is(err, rejection) || impl.CallCount() != 1 {
		t.Fatalf("calls=%d error=%v, want one attempt and original parameter rejection", impl.CallCount(), err)
	}
}
