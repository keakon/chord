package llm

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
)

func TestApplyRequestBodyOverridesWithStreamMode(t *testing.T) {
	overrides := config.RequestOverridesConfig{
		Body: map[string]any{
			"stream":         true,
			"stream_options": map[string]any{"include_usage": true},
		},
	}
	body, err := applyRequestBodyOverridesWithStreamMode(
		[]byte(`{"model":"test-model","stream":true}`),
		overrides,
		false,
		true,
		true,
	)
	if err != nil {
		t.Fatalf("apply non-streaming mode: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	var stream bool
	if err := json.Unmarshal(fields["stream"], &stream); err != nil || stream {
		t.Fatalf("stream = %s, want false", fields["stream"])
	}
	if _, ok := fields["stream_options"]; ok {
		t.Fatalf("stream_options survived non-streaming mode: %s", body)
	}

	body, err = applyRequestBodyOverridesWithStreamMode(
		[]byte(`{"model":"test-model","stream":true}`),
		config.RequestOverridesConfig{Body: map[string]any{"stream": false}},
		true,
		true,
		false,
	)
	if err != nil {
		t.Fatalf("apply streaming mode: %v", err)
	}
	var final struct{ Stream bool }
	if err := json.Unmarshal(body, &final); err != nil || !final.Stream {
		t.Fatalf("stream override changed configured streaming mode: %s", body)
	}
}

func TestApplyRequestBodyOverridesWithStreamModeRejectsRename(t *testing.T) {
	_, err := applyRequestBodyOverridesWithStreamMode(
		[]byte(`{"stream":true}`),
		config.RequestOverridesConfig{RenameBodyFields: map[string]*string{"stream": new("not_stream")}},
		false,
		true,
		false,
	)
	if err == nil {
		t.Fatal("expected transport-field rename to be rejected")
	}
}

func TestReadNonStreamJSONResponseRequiresSingleCompleteDocument(t *testing.T) {
	var response map[string]any
	raw, err := readNonStreamJSONResponse(strings.NewReader(`{"content":"ok"}  `), &response)
	if err != nil {
		t.Fatalf("read valid response: %v", err)
	}
	if string(raw) != `{"content":"ok"}  ` || response["content"] != "ok" {
		t.Fatalf("response raw=%q decoded=%v", raw, response)
	}
	if _, err := readNonStreamJSONResponse(strings.NewReader(`{"content":"ok"}{"content":"extra"}`), &response); err == nil {
		t.Fatal("accepted a trailing JSON document")
	}
	if _, err := readNonStreamJSONResponse(strings.NewReader(`{"content":"ok"} trailing`), &response); err == nil {
		t.Fatal("accepted trailing non-JSON data")
	}
}

func TestNonStreamHeaderTimeoutUsesOnlyPositiveConfiguredValue(t *testing.T) {
	provider := NewProviderConfig("sample", config.ProviderConfig{}, nil)
	if got := nonStreamHeaderTimeout(provider); got != noResponseHeaderTimeout {
		t.Fatalf("unset header timeout = %v, want disabled sentinel", got)
	}
	provider = NewProviderConfig("sample", config.ProviderConfig{ResponseHeaderTimeout: 3}, nil)
	if got := nonStreamHeaderTimeout(provider); got != 3*time.Second {
		t.Fatalf("configured header timeout = %v, want 3s", got)
	}
}

func TestApplyRequestBodyOverridesWithStreamModeOmitsGeminiStreamField(t *testing.T) {
	body, err := applyRequestBodyOverridesWithStreamMode(
		[]byte(`{"contents":[]}`),
		config.RequestOverridesConfig{Body: map[string]any{"stream": true}},
		false,
		false,
		false,
	)
	if err != nil {
		t.Fatalf("apply Gemini transport mode: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if _, ok := fields["stream"]; ok {
		t.Fatalf("transport mode leaked into Gemini body: %s", body)
	}
}

func TestProviderConfigResolvesNonStreamSettings(t *testing.T) {
	cfg := config.ProviderConfig{
		Stream:           new(false),
		NonStreamTimeout: new(120),
		Models: map[string]config.ModelConfig{
			"override": {
				Stream:           new(true),
				NonStreamTimeout: new(0),
			},
			"inherited": {},
		},
	}
	provider := NewProviderConfig("sample", cfg, nil)

	if provider.IsStreaming("inherited") {
		t.Fatal("provider stream=false did not apply to model")
	}
	if !provider.IsStreaming("override") {
		t.Fatal("model stream=true did not override provider setting")
	}
	if got := provider.NonStreamTimeout("inherited"); got != 120*time.Second {
		t.Fatalf("inherited timeout = %v, want 2m", got)
	}
	if got := provider.NonStreamTimeout("override"); got != defaultNonStreamTimeout {
		t.Fatalf("explicit model timeout zero = %v, want built-in default %v", got, defaultNonStreamTimeout)
	}
	if got := NewProviderConfig("unset", config.ProviderConfig{}, nil).NonStreamTimeout("unknown"); got != defaultNonStreamTimeout {
		t.Fatalf("unset timeout = %v, want built-in default %v", got, defaultNonStreamTimeout)
	}
}
