package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
)

// TestOpenAIProvider_StreamOptionsDefaultAndCompatToggle confirms Chat
// Completions sends stream_options.include_usage by default and that
// compat.chat_completions.send_stream_options: false omits it for gateways
// that reject it.
func TestOpenAIProvider_StreamOptionsDefaultAndCompatToggle(t *testing.T) {
	cases := []struct {
		name        string
		compat      *config.ProviderCompatConfig
		wantPresent bool
	}{
		{"default sends stream_options", nil, true},
		{"compat disables stream_options", &config.ProviderCompatConfig{
			ChatCompletions: &config.ChatCompletionsCompatConfig{SendStreamOptions: new(false)},
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(data, &gotBody)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
			}))
			defer server.Close()

			provider := NewProviderConfig("gateway", config.ProviderConfig{
				Type:   config.ProviderTypeChatCompletions,
				APIURL: server.URL + "/v1/chat/completions",
				Compat: tc.compat,
				Models: map[string]config.ModelConfig{
					"gpt-5.5": {Limit: config.ModelLimit{Context: 400000, Output: 128000}},
				},
			}, []string{"test-key"})
			o := &OpenAIProvider{provider: provider, client: server.Client(), responsesProvider: &ResponsesProvider{}}

			_, err := o.CompleteStream(
				context.Background(), "test-key", "gpt-5.5", "",
				[]message.Message{{Role: "user", Content: "hello"}},
				nil, 128, RequestTuning{},
				func(message.StreamDelta) {},
			)
			if err != nil {
				t.Fatalf("CompleteStream: %v", err)
			}
			_, has := gotBody["stream_options"]
			if has != tc.wantPresent {
				t.Fatalf("stream_options present = %v, want %v (body keys %v)", has, tc.wantPresent, sortedKeys(gotBody))
			}
		})
	}
}

// TestOpenAIProvider_SuppressesForcedToolChoiceUnderThinking confirms the chat
// completions path downgrades loop-forced tool_choice="required" for models
// that reject forced tool choice while thinking is enabled.
func TestOpenAIProvider_SuppressesForcedToolChoiceUnderThinking(t *testing.T) {
	cases := []struct {
		name        string
		compat      *config.ModelCompatConfig
		tuning      RequestTuning
		wantPresent bool
	}{
		{
			name:        "suppressed under thinking",
			compat:      &config.ModelCompatConfig{ForcedToolChoice: &config.ForcedToolChoiceCompatConfig{SuppressInThinking: new(true)}},
			tuning:      RequestTuning{OpenAI: OpenAITuning{ToolChoice: "required", ReasoningEffort: "high"}},
			wantPresent: false,
		},
		{
			name:        "kept when reasoning inactive",
			compat:      &config.ModelCompatConfig{ForcedToolChoice: &config.ForcedToolChoiceCompatConfig{SuppressInThinking: new(true)}},
			tuning:      RequestTuning{OpenAI: OpenAITuning{ToolChoice: "required"}},
			wantPresent: true,
		},
		{
			name:        "kept when reasoning effort is none",
			compat:      &config.ModelCompatConfig{ForcedToolChoice: &config.ForcedToolChoiceCompatConfig{SuppressInThinking: new(true)}},
			tuning:      RequestTuning{OpenAI: OpenAITuning{ToolChoice: "required", ReasoningEffort: "none"}},
			wantPresent: true,
		},
		{
			name: "kept when override disables reasoning",
			compat: &config.ModelCompatConfig{
				ForcedToolChoice: &config.ForcedToolChoiceCompatConfig{SuppressInThinking: new(true)},
				RequestOverrides: &config.RequestOverridesConfig{Body: map[string]any{
					"reasoning_effort": "none",
				}},
			},
			tuning:      RequestTuning{OpenAI: OpenAITuning{ToolChoice: "required", ReasoningEffort: "high"}},
			wantPresent: true,
		},
		{
			// Regression: replay-compatible degradation sets DisableReasoning,
			// which strips the request-side thinking fields the probe below
			// relies on. That strip does not turn off server-side thinking on
			// suppress_in_thinking models, so "required" must still be dropped
			// (see the DisableReasoning branch in CompleteStream).
			name:        "suppressed when replay disables reasoning",
			compat:      &config.ModelCompatConfig{ForcedToolChoice: &config.ForcedToolChoiceCompatConfig{SuppressInThinking: new(true)}},
			tuning:      RequestTuning{DisableReasoning: true, OpenAI: OpenAITuning{ToolChoice: "required"}},
			wantPresent: false,
		},
		{
			name:        "kept when replay disables reasoning without suppression flag",
			compat:      nil,
			tuning:      RequestTuning{DisableReasoning: true, OpenAI: OpenAITuning{ToolChoice: "required"}},
			wantPresent: true,
		},
		{
			name:        "kept without suppression flag",
			compat:      nil,
			tuning:      RequestTuning{OpenAI: OpenAITuning{ToolChoice: "required", ReasoningEffort: "high"}},
			wantPresent: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(data, &gotBody)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
			}))
			defer server.Close()

			provider := NewProviderConfig("sample", config.ProviderConfig{
				Type:   config.ProviderTypeChatCompletions,
				APIURL: server.URL + "/v1/chat/completions",
				Models: map[string]config.ModelConfig{
					"test-model": {Limit: config.ModelLimit{Context: 1000000, Output: 64000}, Compat: tc.compat},
				},
			}, []string{"test-key"})
			o := &OpenAIProvider{provider: provider, client: server.Client(), responsesProvider: &ResponsesProvider{}}

			_, err := o.CompleteStream(
				context.Background(), "test-key", "test-model", "",
				[]message.Message{{Role: "user", Content: "hello"}},
				[]message.ToolDefinition{{Name: "done", Description: "Finish", InputSchema: map[string]any{"type": "object"}}},
				128, tc.tuning,
				func(message.StreamDelta) {},
			)
			if err != nil {
				t.Fatalf("CompleteStream: %v", err)
			}
			got, has := gotBody["tool_choice"]
			if has != tc.wantPresent {
				t.Fatalf("tool_choice present = %v, want %v (value %#v)", has, tc.wantPresent, got)
			}
			if has && got != "required" {
				t.Fatalf("tool_choice = %#v, want required", got)
			}
		})
	}
}

func TestOpenAIProvider_AutoOnlyToolChoice(t *testing.T) {
	cases := []struct {
		name        string
		tuning      RequestTuning
		wantPresent bool
		wantValue   string
	}{
		{
			name:        "required downgraded even without reasoning",
			tuning:      RequestTuning{OpenAI: OpenAITuning{ToolChoice: "required"}},
			wantPresent: false,
		},
		{
			name:        "required downgraded with reasoning",
			tuning:      RequestTuning{OpenAI: OpenAITuning{ToolChoice: "required", ReasoningEffort: "high"}},
			wantPresent: false,
		},
		{
			name:        "explicit auto still sent",
			tuning:      RequestTuning{OpenAI: OpenAITuning{ToolChoice: "auto"}},
			wantPresent: true,
			wantValue:   "auto",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(data, &gotBody)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
			}))
			defer server.Close()

			provider := NewProviderConfig("sample", config.ProviderConfig{
				Type:   config.ProviderTypeChatCompletions,
				APIURL: server.URL + "/v1/chat/completions",
				Models: map[string]config.ModelConfig{
					"test-model": {
						Limit: config.ModelLimit{Context: 1000000, Output: 64000},
						Compat: &config.ModelCompatConfig{
							ForcedToolChoice: &config.ForcedToolChoiceCompatConfig{AutoOnly: new(true)},
						},
					},
				},
			}, []string{"test-key"})
			o := &OpenAIProvider{provider: provider, client: server.Client(), responsesProvider: &ResponsesProvider{}}

			_, err := o.CompleteStream(
				context.Background(), "test-key", "test-model", "",
				[]message.Message{{Role: "user", Content: "hello"}},
				[]message.ToolDefinition{{Name: "done", Description: "Finish", InputSchema: map[string]any{"type": "object"}}},
				128, tc.tuning,
				func(message.StreamDelta) {},
			)
			if err != nil {
				t.Fatalf("CompleteStream: %v", err)
			}
			got, has := gotBody["tool_choice"]
			if has != tc.wantPresent {
				t.Fatalf("tool_choice present = %v, want %v (value %#v)", has, tc.wantPresent, got)
			}
			if tc.wantPresent && got != tc.wantValue {
				t.Fatalf("tool_choice = %#v, want %#v", got, tc.wantValue)
			}
		})
	}
}

// TestOpenAIProvider_ServiceTierChatCompletions confirms Chat Completions
// forwards every resolved service tier verbatim, including a provider-specific
// value the endpoint may not support, and omits the field for the default
// standard tier.
func TestOpenAIProvider_ServiceTierChatCompletions(t *testing.T) {
	cases := []struct {
		name        string
		tier        config.ServiceTier
		wantPresent bool
		wantValue   string
	}{
		{name: "default standard omits service_tier", tier: config.ServiceTierStandard},
		{name: "fast forwarded", tier: config.ServiceTierFast, wantPresent: true, wantValue: "fast"},
		{name: "slow maps to flex", tier: config.ServiceTierSlow, wantPresent: true, wantValue: "flex"},
		{name: "ultrafast forwarded", tier: config.ServiceTierUltrafast, wantPresent: true, wantValue: "ultrafast"},
		{name: "unknown mixed-case tier forwarded", tier: config.ServiceTier("Priority"), wantPresent: true, wantValue: "Priority"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(data, &gotBody)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
			}))
			defer server.Close()

			provider := NewProviderConfig("sample", config.ProviderConfig{
				Type:   config.ProviderTypeChatCompletions,
				APIURL: server.URL + "/v1/chat/completions",
				Models: map[string]config.ModelConfig{
					"test-model": {Limit: config.ModelLimit{Context: 1000000, Output: 64000}},
				},
			}, []string{"test-key"})
			o := &OpenAIProvider{provider: provider, client: server.Client(), responsesProvider: &ResponsesProvider{}}

			tuning := serviceTierTuning(RequestTuning{}, tc.tier, provider)
			if _, err := o.CompleteStream(
				context.Background(), "test-key", "test-model", "",
				[]message.Message{{Role: "user", Content: "hello"}},
				nil, 128, tuning,
				func(message.StreamDelta) {},
			); err != nil {
				t.Fatalf("CompleteStream: %v", err)
			}
			got, has := gotBody["service_tier"]
			if has != tc.wantPresent {
				t.Fatalf("service_tier present = %v, want %v (body keys %v)", has, tc.wantPresent, sortedKeys(gotBody))
			}
			if has && got != tc.wantValue {
				t.Fatalf("service_tier = %#v, want %q", got, tc.wantValue)
			}
		})
	}
}

// TestOpenAIProvider_ServiceTierCacheIdentity confirms a tier change rebuilds
// the cached Chat Completions body, so a later request does not resend the
// service_tier of the request whose body is still cached.
func TestOpenAIProvider_ServiceTierCacheIdentity(t *testing.T) {
	var (
		mu     sync.Mutex
		bodies []map[string]any
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(data, &body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	provider := NewProviderConfig("sample", config.ProviderConfig{
		Type:   config.ProviderTypeChatCompletions,
		APIURL: server.URL + "/v1/chat/completions",
		Models: map[string]config.ModelConfig{
			"test-model": {Limit: config.ModelLimit{Context: 1000000, Output: 64000}},
		},
	}, []string{"test-key"})
	o := &OpenAIProvider{provider: provider, client: server.Client(), responsesProvider: &ResponsesProvider{}}

	// Both requests share the messages slice — and therefore the body cache
	// guard — so only the service tier distinguishes them.
	msgs := []message.Message{{Role: "user", Content: "hello"}}
	tiers := []config.ServiceTier{config.ServiceTier("Priority"), config.ServiceTierSlow}
	want := []string{"Priority", "flex"}
	for i, tier := range tiers {
		tuning := serviceTierTuning(RequestTuning{}, tier, provider)
		if _, err := o.CompleteStream(
			context.Background(), "test-key", "test-model", "",
			msgs, nil, 128, tuning,
			func(message.StreamDelta) {},
		); err != nil {
			t.Fatalf("CompleteStream %d: %v", i, err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != len(want) {
		t.Fatalf("captured %d request bodies, want %d", len(bodies), len(want))
	}
	for i, wantTier := range want {
		if got := bodies[i]["service_tier"]; got != wantTier {
			t.Fatalf("request %d service_tier = %#v, want %q", i, got, wantTier)
		}
	}
}

// TestOpenAIProvider_ServiceTierProviderRejectionSurfaced confirms an
// explicitly configured tier is sent even when the endpoint does not support
// it, and that the provider's 4xx error reaches the caller unchanged instead of
// being hidden behind a local allowlist.
func TestOpenAIProvider_ServiceTierProviderRejectionSurfaced(t *testing.T) {
	const providerMessage = "Unsupported value: 'Priority' is not supported with this model"
	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"`+providerMessage+`","type":"invalid_request_error","param":"service_tier","code":"unsupported_value"}}`)
	}))
	defer server.Close()

	provider := NewProviderConfig("sample", config.ProviderConfig{
		Type:   config.ProviderTypeChatCompletions,
		APIURL: server.URL + "/v1/chat/completions",
		Models: map[string]config.ModelConfig{
			"test-model": {Limit: config.ModelLimit{Context: 1000000, Output: 64000}},
		},
	}, []string{"test-key"})
	o := &OpenAIProvider{provider: provider, client: server.Client(), responsesProvider: &ResponsesProvider{}}

	tuning := serviceTierTuning(RequestTuning{}, config.ServiceTier("Priority"), provider)
	_, err := o.CompleteStream(
		context.Background(), "test-key", "test-model", "",
		[]message.Message{{Role: "user", Content: "hello"}},
		nil, 128, tuning,
		func(message.StreamDelta) {},
	)
	if err == nil {
		t.Fatal("CompleteStream = nil error, want the provider's 400")
	}
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok {
		t.Fatalf("error = %v, want *APIError", err)
	}
	if apiErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", apiErr.StatusCode, http.StatusBadRequest)
	}
	if apiErr.Code != "unsupported_value" {
		t.Fatalf("code = %q, want unsupported_value", apiErr.Code)
	}
	if !strings.Contains(apiErr.Message, "'Priority'") {
		t.Fatalf("message = %q, want the provider's rejection text", apiErr.Message)
	}
	if got := gotBody["service_tier"]; got != "Priority" {
		t.Fatalf("service_tier = %#v, want %q", got, "Priority")
	}
}
