package llm

import (
	"context"
	"errors"
	"testing"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
)

func TestClientDoesNotRetryResponsesSteerOutcomeUnknown(t *testing.T) {
	primary := &scriptedProvider{calls: []scriptedCall{{
		err: &ResponsesSteerOutcomeUnknownError{Cause: errors.New("connection lost after write")},
	}}}
	fallback := &scriptedProvider{calls: []scriptedCall{{resp: &message.Response{Content: "must not run", StopReason: "stop"}}}}
	client := NewClient(testProviderConfig("primary", "sample/test-model"), primary, "sample/test-model", 128, "")
	client.SetFallbackModels([]FallbackModel{{
		ProviderConfig: testProviderConfig("fallback", "sample/fallback-model"),
		ProviderImpl:   fallback,
		ModelID:        "sample/fallback-model",
		MaxTokens:      128,
		ContextLimit:   8192,
		InputLimit:     8192,
	}})
	client.SetNextRequestTuningOverride(RequestTuning{ResponsesSteer: NewResponsesSteerSession(context.Background())})

	_, err := client.CompleteStream(context.Background(), []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
	if err == nil {
		t.Fatal("CompleteStream returned nil error for unknown steer outcome")
	}
	if primary.CallCount() != 1 || fallback.CallCount() != 0 {
		t.Fatalf("provider call counts = %d/%d, want 1/0", primary.CallCount(), fallback.CallCount())
	}
}

func TestClientResponsesSteerRequiresEvidence(t *testing.T) {
	disabledConfig := NewProviderConfig("sample", config.ProviderConfig{
		Type: config.ProviderTypeResponses,
	}, []string{"sample-key"})
	disabled := NewClient(disabledConfig, &ResponsesProvider{provider: disabledConfig}, "sample/test-model", 128, "")
	if disabled.ResponsesSteerEnabled() {
		t.Fatal("Responses steer was enabled without an explicit WebSocket opt-in")
	}

	enabledConfig := NewProviderConfig("sample", config.ProviderConfig{
		Type:               config.ProviderTypeResponses,
		ResponsesWebsocket: new(true),
	}, []string{"sample-key"})
	enabled := NewClient(enabledConfig, &ResponsesProvider{provider: enabledConfig}, "sample/test-model", 128, "")
	if enabled.ResponsesSteerEnabled() {
		t.Fatal("WebSocket preference granted steering")
	}

	other := NewClient(enabledConfig, &scriptedProvider{}, "sample/test-model", 128, "")
	if other.ResponsesSteerEnabled() {
		t.Fatal("non-Responses provider enabled steer")
	}
}
