package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
)

func TestClientUltrafastServiceTierDoesNotRequireDeclaration(t *testing.T) {
	t.Run("declared", func(t *testing.T) {
		cfg := NewProviderConfig("sample", config.ProviderConfig{
			Type: config.ProviderTypeResponses,
			Models: map[string]config.ModelConfig{
				"sample-model": {
					Limit:                 config.ModelLimit{Context: 128000, Output: 4096},
					SupportedServiceTiers: []config.ServiceTier{config.ServiceTierUltrafast},
				},
			},
		}, []string{"test-key"})
		expect := RequestTuning{
			Anthropic:             AnthropicTuning{PromptCacheMode: "explicit", ServiceTier: "ultrafast"},
			Gemini:                GeminiTuning{ServiceTier: "ultrafast"},
			OpenAI:                OpenAITuning{ServiceTier: "ultrafast"},
			SupportedServiceTiers: map[config.ServiceTier]bool{config.ServiceTierUltrafast: true},
		}
		impl := &scriptedProvider{calls: []scriptedCall{{resp: &message.Response{Content: "ok"}, expectTuning: &expect}}}
		client := NewClient(cfg, impl, "sample-model", 4096, "sys")
		client.SetStreamRetryRounds(1)
		client.SetServiceTier(config.ServiceTierUltrafast)

		if _, err := client.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hi"}}, nil, nil); err != nil {
			t.Fatalf("CompleteStream: %v", err)
		}
		if got := client.LastCallStatus().ServiceTier; got != config.ServiceTierUltrafast {
			t.Fatalf("LastCallStatus().ServiceTier = %q, want ultrafast", got)
		}
		if got := client.SupportedServiceTiersForModelRef(""); !slices.Contains(got, config.ServiceTierUltrafast) {
			t.Fatalf("SupportedServiceTiersForModelRef() = %#v, want ultrafast", got)
		}
	})

	t.Run("undeclared", func(t *testing.T) {
		cfg := testProviderConfig("sample", "sample-model")
		expect := RequestTuning{
			Anthropic: AnthropicTuning{PromptCacheMode: "explicit", ServiceTier: "ultrafast"},
			Gemini:    GeminiTuning{ServiceTier: "ultrafast"},
			OpenAI:    OpenAITuning{ServiceTier: "ultrafast"},
		}
		impl := &scriptedProvider{calls: []scriptedCall{{resp: &message.Response{Content: "ok"}, expectTuning: &expect}}}
		client := NewClient(cfg, impl, "sample-model", 4096, "sys")
		client.SetStreamRetryRounds(1)
		client.SetServiceTier(config.ServiceTierUltrafast)

		if _, err := client.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hi"}}, nil, nil); err != nil {
			t.Fatalf("CompleteStream: %v", err)
		}
		if got := client.LastCallStatus().ServiceTier; got != config.ServiceTierUltrafast {
			t.Fatalf("LastCallStatus().ServiceTier = %q, want ultrafast", got)
		}
		if got := client.SupportedServiceTiersForModelRef(""); slices.Contains(got, config.ServiceTierUltrafast) {
			t.Fatalf("SupportedServiceTiersForModelRef() = %#v, want no ultrafast", got)
		}
	})
}

func TestAnthropicWireServiceTierPassesConfiguredValue(t *testing.T) {
	cases := []struct {
		name         string
		tier         config.ServiceTier
		wantSpeed    string
		wantFastBeta bool
	}{
		{name: "fast", tier: config.ServiceTierFast, wantSpeed: "fast", wantFastBeta: true},
		{name: "ultrafast", tier: config.ServiceTierUltrafast, wantSpeed: "ultrafast"},
		{name: "slow", tier: config.ServiceTierSlow, wantSpeed: "slow"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu       sync.Mutex
				reached  bool
				beta     string
				gotSpeed any
				hasSpeed bool
			)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(r.Body)
				var body map[string]any
				_ = json.Unmarshal(data, &body)
				mu.Lock()
				reached = true
				beta = r.Header.Get("anthropic-beta")
				gotSpeed, hasSpeed = body["speed"]
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"sample tier rejected"}}`)
			}))
			defer server.Close()

			provider := NewProviderConfig("gateway", config.ProviderConfig{
				Type:   config.ProviderTypeMessages,
				APIURL: server.URL + "/v1/messages",
				Models: map[string]config.ModelConfig{
					"sample-model": {
						Limit:                 config.ModelLimit{Context: 128000, Output: 4096},
						SupportedServiceTiers: []config.ServiceTier{config.ServiceTierFast, config.ServiceTierUltrafast, config.ServiceTierSlow},
					},
				},
			}, []string{"test-key"})
			disableRetryDelayForTest(provider)
			impl, err := NewAnthropicProviderWithClient(provider, server.Client(), "")
			if err != nil {
				t.Fatalf("NewAnthropicProviderWithClient: %v", err)
			}
			client := NewClient(provider, impl, "sample-model", 4096, "")
			client.SetStreamRetryRounds(1)
			client.SetTerminalAPIStatusCodes(http.StatusBadRequest)
			client.SetServiceTier(tc.tier)

			_, err = client.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hello"}}, nil, func(message.StreamDelta) {})
			if err == nil {
				t.Fatal("CompleteStream error = nil, want provider rejection")
			}

			mu.Lock()
			defer mu.Unlock()
			if !reached {
				t.Fatal("request did not reach the provider")
			}
			if !hasSpeed || gotSpeed != tc.wantSpeed {
				t.Fatalf("wire speed = %#v (present %v), want %q", gotSpeed, hasSpeed, tc.wantSpeed)
			}
			if present := strings.Contains(beta, "fast-mode-2026-02-01"); present != tc.wantFastBeta {
				t.Fatalf("anthropic-beta = %q, fast-mode present = %v, want %v", beta, present, tc.wantFastBeta)
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
				t.Fatalf("error = %v, want APIError with status 400", err)
			}
			if !strings.Contains(err.Error(), "sample tier rejected") {
				t.Fatalf("error = %v, want provider message", err)
			}
		})
	}
}

func TestChatCompletionsWireServiceTier(t *testing.T) {
	cases := []struct {
		name      string
		tier      config.ServiceTier
		wantValue string
	}{
		{"ultrafast is sent", config.ServiceTierUltrafast, "ultrafast"},
		{"fast is sent", config.ServiceTierFast, "fast"},
		{"slow is sent as flex", config.ServiceTierSlow, "flex"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(data, &gotBody)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, `data: {"id":"chat-1","model":"sample-model","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":null}]}`+"\n\n")
				_, _ = io.WriteString(w, `data: {"id":"chat-1","model":"sample-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n")
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
			}))
			defer server.Close()

			provider := NewProviderConfig("gateway", config.ProviderConfig{
				Type:   config.ProviderTypeChatCompletions,
				APIURL: server.URL + "/v1/chat/completions",
				Models: map[string]config.ModelConfig{
					"sample-model": {
						Limit:                 config.ModelLimit{Context: 128000, Output: 4096},
						SupportedServiceTiers: []config.ServiceTier{tc.tier},
					},
				},
			}, []string{"test-key"})
			impl := &OpenAIProvider{provider: provider, client: server.Client(), responsesProvider: &ResponsesProvider{}}
			client := NewClient(provider, impl, "sample-model", 128, "")
			client.SetStreamRetryRounds(1)
			client.SetServiceTier(tc.tier)

			if _, err := client.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hello"}}, nil, func(message.StreamDelta) {}); err != nil {
				t.Fatalf("CompleteStream: %v", err)
			}
			got, has := gotBody["service_tier"]
			if !has {
				t.Fatalf("service_tier absent, want %q (body keys %v)", tc.wantValue, sortedKeys(gotBody))
			}
			if got != tc.wantValue {
				t.Fatalf("service_tier = %#v, want %q", got, tc.wantValue)
			}
		})
	}
}

func TestProviderBodyCacheDifferentiatesServiceTier(t *testing.T) {
	t.Run("chat completions", func(t *testing.T) {
		var mu sync.Mutex
		var bodies []map[string]any
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			data, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(data, &body)
			mu.Lock()
			bodies = append(bodies, body)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"id":"chat-1","model":"sample-model","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":null}]}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"id":"chat-1","model":"sample-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		defer server.Close()

		providerCfg := NewProviderConfig("gateway", config.ProviderConfig{
			Type:   config.ProviderTypeChatCompletions,
			APIURL: server.URL + "/v1/chat/completions",
		}, []string{"test-key"})
		impl := &OpenAIProvider{provider: providerCfg, client: server.Client(), responsesProvider: &ResponsesProvider{}}
		messages := []message.Message{{Role: "user", Content: "hello"}}
		if _, err := impl.CompleteStream(context.Background(), "test-key", "sample-model", "", messages, nil, 128, RequestTuning{}, func(message.StreamDelta) {}); err != nil {
			t.Fatalf("first CompleteStream: %v", err)
		}
		ultrafast := RequestTuning{OpenAI: OpenAITuning{ServiceTier: "ultrafast"}}
		if _, err := impl.CompleteStream(context.Background(), "test-key", "sample-model", "", messages, nil, 128, ultrafast, func(message.StreamDelta) {}); err != nil {
			t.Fatalf("second CompleteStream: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(bodies) != 2 {
			t.Fatalf("request bodies = %d, want 2", len(bodies))
		}
		if _, has := bodies[0]["service_tier"]; has {
			t.Fatalf("first body service_tier = %#v, want omitted", bodies[0]["service_tier"])
		}
		if got := bodies[1]["service_tier"]; got != "ultrafast" {
			t.Fatalf("second body service_tier = %#v, want ultrafast; cache served a body built without the tier", got)
		}
	})

	t.Run("responses", func(t *testing.T) {
		var mu sync.Mutex
		var bodies []map[string]any
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			data, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(data, &body)
			mu.Lock()
			bodies = append(bodies, body)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-1","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":5,"output_tokens":2}}}`+"\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		defer server.Close()

		providerCfg := NewProviderConfig("gateway", config.ProviderConfig{
			Type:   config.ProviderTypeResponses,
			APIURL: server.URL + "/v1/responses",
		}, []string{"test-key"})
		impl := &ResponsesProvider{provider: providerCfg, client: server.Client()}
		messages := []message.Message{{Role: "user", Content: "hello"}}
		fast := RequestTuning{OpenAI: OpenAITuning{ServiceTier: "fast"}}
		if _, err := impl.CompleteStream(context.Background(), "test-key", "sample-model", "", messages, nil, 128, fast, func(message.StreamDelta) {}); err != nil {
			t.Fatalf("first CompleteStream: %v", err)
		}
		ultrafast := RequestTuning{OpenAI: OpenAITuning{ServiceTier: "ultrafast"}}
		if _, err := impl.CompleteStream(context.Background(), "test-key", "sample-model", "", messages, nil, 128, ultrafast, func(message.StreamDelta) {}); err != nil {
			t.Fatalf("second CompleteStream: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(bodies) != 2 {
			t.Fatalf("request bodies = %d, want 2", len(bodies))
		}
		if got := bodies[0]["service_tier"]; got != "fast" {
			t.Fatalf("first body service_tier = %#v, want fast", got)
		}
		if got := bodies[1]["service_tier"]; got != "ultrafast" {
			t.Fatalf("second body service_tier = %#v, want ultrafast; cache served a body built for fast", got)
		}
	})
}

func TestServiceTierChangeBetweenRetryRoundsRebuildsWireBody(t *testing.T) {
	t.Run("chat completions", func(t *testing.T) {
		var mu sync.Mutex
		var bodies []map[string]any
		var client *Client
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			data, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(data, &body)
			mu.Lock()
			bodies = append(bodies, body)
			count := len(bodies)
			mu.Unlock()
			if count == 1 {
				client.SetServiceTier(config.ServiceTierUltrafast)
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"error":{"message":"try again","type":"server_error"}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"id":"chat-1","model":"sample-model","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":null}]}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"id":"chat-1","model":"sample-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		defer server.Close()

		provider := NewProviderConfig("gateway", config.ProviderConfig{
			Type:   config.ProviderTypeChatCompletions,
			APIURL: server.URL + "/v1/chat/completions",
			Models: map[string]config.ModelConfig{
				"sample-model": {
					Limit:                 config.ModelLimit{Context: 128000, Output: 4096},
					SupportedServiceTiers: []config.ServiceTier{config.ServiceTierFast, config.ServiceTierUltrafast},
				},
			},
		}, []string{"test-key"})
		disableRetryDelayForTest(provider)
		impl := &OpenAIProvider{provider: provider, client: server.Client(), responsesProvider: &ResponsesProvider{}}
		client = NewClient(provider, impl, "sample-model", 128, "")
		client.SetStreamRetryRounds(2)
		client.SetServiceTier(config.ServiceTierFast)

		if _, err := client.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hello"}}, nil, func(message.StreamDelta) {}); err != nil {
			t.Fatalf("CompleteStream: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(bodies) != 2 {
			t.Fatalf("request bodies = %d, want 2 (one failed round plus one successful round)", len(bodies))
		}
		if got := bodies[0]["service_tier"]; got != "fast" {
			t.Fatalf("first round service_tier = %#v, want fast", got)
		}
		if got := bodies[1]["service_tier"]; got != "ultrafast" {
			t.Fatalf("second round service_tier = %#v, want ultrafast; stale retry body reused across a tier change", got)
		}
	})

	t.Run("responses", func(t *testing.T) {
		var mu sync.Mutex
		var bodies []map[string]any
		var client *Client
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			data, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(data, &body)
			mu.Lock()
			bodies = append(bodies, body)
			count := len(bodies)
			mu.Unlock()
			if count == 1 {
				client.SetServiceTier(config.ServiceTierUltrafast)
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"error":{"message":"try again","type":"server_error"}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-1","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":5,"output_tokens":2}}}`+"\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		defer server.Close()

		provider := NewProviderConfig("gateway", config.ProviderConfig{
			Type:   config.ProviderTypeResponses,
			APIURL: server.URL + "/v1/responses",
			Models: map[string]config.ModelConfig{
				"sample-model": {
					Limit:                 config.ModelLimit{Context: 128000, Output: 4096},
					SupportedServiceTiers: []config.ServiceTier{config.ServiceTierFast, config.ServiceTierUltrafast},
				},
			},
		}, []string{"test-key"})
		disableRetryDelayForTest(provider)
		impl := &ResponsesProvider{provider: provider, client: server.Client()}
		client = NewClient(provider, impl, "sample-model", 128, "")
		client.SetStreamRetryRounds(2)
		client.SetServiceTier(config.ServiceTierFast)

		if _, err := client.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hello"}}, nil, func(message.StreamDelta) {}); err != nil {
			t.Fatalf("CompleteStream: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(bodies) != 2 {
			t.Fatalf("request bodies = %d, want 2 (one failed round plus one successful round)", len(bodies))
		}
		if got := bodies[0]["service_tier"]; got != "fast" {
			t.Fatalf("first round service_tier = %#v, want fast", got)
		}
		if got := bodies[1]["service_tier"]; got != "ultrafast" {
			t.Fatalf("second round service_tier = %#v, want ultrafast; stale retry body reused across a tier change", got)
		}
	})
}

func TestResponsesWireServiceTierCarriesUltrafast(t *testing.T) {
	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-1","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":5,"output_tokens":2}}}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	provider := NewProviderConfig("gateway", config.ProviderConfig{
		Type:   config.ProviderTypeResponses,
		APIURL: server.URL + "/v1/responses",
		Models: map[string]config.ModelConfig{
			"sample-model": {
				Limit:                 config.ModelLimit{Context: 128000, Output: 4096},
				SupportedServiceTiers: []config.ServiceTier{config.ServiceTierUltrafast},
			},
		},
	}, []string{"test-key"})
	impl := &ResponsesProvider{provider: provider, client: server.Client()}
	client := NewClient(provider, impl, "sample-model", 128, "")
	client.SetStreamRetryRounds(1)
	client.SetServiceTier(config.ServiceTierUltrafast)

	if _, err := client.CompleteStream(context.Background(), []message.Message{{Role: "user", Content: "hello"}}, nil, func(message.StreamDelta) {}); err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if got := gotBody["service_tier"]; got != "ultrafast" {
		t.Fatalf("service_tier = %#v, want ultrafast", got)
	}
}
