package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
)

func newGeminiServiceTierTestProvider(apiURL string, streaming bool, tiers []config.ServiceTier) *ProviderConfig {
	return NewProviderConfig("sample", config.ProviderConfig{
		Type:   config.ProviderTypeGenerateContent,
		APIURL: apiURL,
		Models: map[string]config.ModelConfig{
			"sample-model": {
				Limit:                 config.ModelLimit{Context: 128000, Output: 4096},
				Stream:                new(streaming),
				SupportedServiceTiers: tiers,
			},
		},
	}, []string{"test-key"})
}

func writeGeminiServiceTierTestResponse(w http.ResponseWriter, streaming bool) {
	if streaming {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`+"\n\n")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`)
}

func TestGeminiWireServiceTierPassesConfiguredValue(t *testing.T) {
	allTiers := []config.ServiceTier{config.ServiceTierFast, config.ServiceTierUltrafast, config.ServiceTierSlow}
	cases := []struct {
		name      string
		tier      config.ServiceTier
		supported []config.ServiceTier
		want      any
	}{
		{name: "standard", tier: config.ServiceTierStandard, supported: allTiers},
		{name: "fast", tier: config.ServiceTierFast, supported: allTiers, want: "fast"},
		{name: "ultrafast", tier: config.ServiceTierUltrafast, supported: allTiers, want: "ultrafast"},
		{name: "slow", tier: config.ServiceTierSlow, supported: allTiers, want: "slow"},
		{name: "arbitrary tier is sent", tier: config.ServiceTier("priority"), supported: allTiers, want: "priority"},
		{name: "undeclared tier is still sent", tier: config.ServiceTierFast, want: "fast"},
	}
	for _, tc := range cases {
		for _, streaming := range []bool{true, false} {
			mode := "streaming"
			if !streaming {
				mode = "non-streaming"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				var mu sync.Mutex
				var body map[string]any
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if streaming {
						if r.URL.Path != "/v1beta/models/sample-model:streamGenerateContent" || r.URL.Query().Get("alt") != "sse" {
							t.Errorf("streaming request URL = %s, want streamGenerateContent with alt=sse", r.URL)
						}
					} else if r.URL.Path != "/v1beta/models/sample-model:generateContent" || r.URL.Query().Has("alt") {
						t.Errorf("non-streaming request URL = %s, want generateContent without alt", r.URL)
					}
					data, err := io.ReadAll(r.Body)
					if err != nil {
						t.Errorf("read request body: %v", err)
					}
					var decoded map[string]any
					if err := json.Unmarshal(data, &decoded); err != nil {
						t.Errorf("decode request body: %v", err)
					}
					mu.Lock()
					body = decoded
					mu.Unlock()
					writeGeminiServiceTierTestResponse(w, streaming)
				}))
				defer server.Close()

				provider := newGeminiServiceTierTestProvider(server.URL+"/v1beta/", streaming, tc.supported)
				impl, err := NewGeminiProviderWithClient(provider, server.Client(), "")
				if err != nil {
					t.Fatalf("NewGeminiProviderWithClient: %v", err)
				}
				client := NewClient(provider, impl, "sample-model", 128, "")
				client.SetStreamRetryRounds(1)
				client.SetServiceTier(tc.tier)

				if _, err := client.CompleteStream(context.Background(), []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil); err != nil {
					t.Fatalf("CompleteStream: %v", err)
				}

				mu.Lock()
				got, has := body["serviceTier"]
				mu.Unlock()
				if tc.want == nil {
					if has {
						t.Fatalf("serviceTier = %#v, want omitted", got)
					}
					return
				}
				if !has || got != tc.want {
					t.Fatalf("serviceTier = %#v (present %v), want %q", got, has, tc.want)
				}
			})
		}
	}
}

func TestGeminiWireServiceTierReadsOnlyGeminiTuning(t *testing.T) {
	var mu sync.Mutex
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		mu.Lock()
		body = decoded
		mu.Unlock()
		writeGeminiServiceTierTestResponse(w, true)
	}))
	defer server.Close()

	provider := newGeminiServiceTierTestProvider(server.URL+"/v1beta/", true, nil)
	impl, err := NewGeminiProviderWithClient(provider, server.Client(), "")
	if err != nil {
		t.Fatalf("NewGeminiProviderWithClient: %v", err)
	}
	tuning := RequestTuning{
		Anthropic: AnthropicTuning{ServiceTier: "fast"},
		OpenAI:    OpenAITuning{ServiceTier: "fast"},
	}
	if _, err := impl.CompleteStream(context.Background(), "test-key", "sample-model", "", []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, 128, tuning, nil); err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got, has := body["serviceTier"]; has {
		t.Fatalf("serviceTier = %#v, want omitted; Gemini must read only GeminiTuning", got)
	}
}

func TestGeminiOfficialServiceTierMapping(t *testing.T) {
	cases := []struct {
		tier config.ServiceTier
		want string
	}{
		{tier: config.ServiceTierStandard},
		{tier: config.ServiceTierFast, want: "priority"},
		{tier: config.ServiceTierSlow, want: "flex"},
		{tier: config.ServiceTierUltrafast, want: "ultrafast"},
		{tier: config.ServiceTier("priority"), want: "priority"},
	}
	for _, streaming := range []bool{true, false} {
		mode := "streaming"
		if !streaming {
			mode = "non-streaming"
		}
		t.Run(mode, func(t *testing.T) {
			var mu sync.Mutex
			var bodies []map[string]any
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				data, err := io.ReadAll(req.Body)
				if err != nil {
					t.Errorf("read request body: %v", err)
				}
				var body map[string]any
				if err := json.Unmarshal(data, &body); err != nil {
					t.Errorf("decode request body: %v", err)
				}
				mu.Lock()
				bodies = append(bodies, body)
				mu.Unlock()

				header := make(http.Header)
				payload := `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`
				if streaming {
					header.Set("Content-Type", "text/event-stream")
					payload = "data: " + payload + "\n\n"
				} else {
					header.Set("Content-Type", "application/json")
				}
				return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(payload)), Request: req}, nil
			})
			provider := NewProviderConfig("google", config.ProviderConfig{
				Type:   config.ProviderTypeGenerateContent,
				APIURL: "https://generativelanguage.googleapis.com/v1beta",
				Models: map[string]config.ModelConfig{
					"sample-model": {
						Limit:  config.ModelLimit{Context: 128000, Output: 4096},
						Stream: new(streaming),
					},
				},
			}, []string{"test-key"})
			impl, err := NewGeminiProviderWithClient(provider, &http.Client{Transport: transport}, "")
			if err != nil {
				t.Fatalf("NewGeminiProviderWithClient: %v", err)
			}
			client := NewClient(provider, impl, "sample-model", 128, "")
			client.SetStreamRetryRounds(1)
			messages := []message.Message{{Role: message.RoleUser, Content: "hello"}}

			for _, tc := range cases {
				client.SetServiceTier(tc.tier)
				if _, err := client.CompleteStream(context.Background(), messages, nil, nil); err != nil {
					t.Fatalf("tier %q CompleteStream: %v", tc.tier, err)
				}
				if got := client.LastCallStatus().ServiceTier; got != tc.tier {
					t.Fatalf("tier %q LastCallStatus().ServiceTier = %q", tc.tier, got)
				}
			}

			mu.Lock()
			defer mu.Unlock()
			if len(bodies) != len(cases) {
				t.Fatalf("request bodies = %d, want %d", len(bodies), len(cases))
			}
			for i, tc := range cases {
				got, has := bodies[i]["serviceTier"]
				if tc.want == "" {
					if has {
						t.Fatalf("tier %q serviceTier = %#v, want omitted", tc.tier, got)
					}
					continue
				}
				if !has || got != tc.want {
					t.Fatalf("tier %q serviceTier = %#v (present %v), want %q", tc.tier, got, has, tc.want)
				}
			}
		})
	}
}

func TestGeminiProviderBodyCacheDifferentiatesServiceTier(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		var body map[string]any
		if err := json.Unmarshal(data, &body); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		writeGeminiServiceTierTestResponse(w, true)
	}))
	defer server.Close()

	provider := newGeminiServiceTierTestProvider(server.URL+"/v1beta/", true, nil)
	impl, err := NewGeminiProviderWithClient(provider, server.Client(), "")
	if err != nil {
		t.Fatalf("NewGeminiProviderWithClient: %v", err)
	}
	messages := []message.Message{{Role: message.RoleUser, Content: "hello"}}
	call := func(tuning RequestTuning) {
		t.Helper()
		if _, err := impl.CompleteStream(context.Background(), "test-key", "sample-model", "", messages, nil, 128, tuning, nil); err != nil {
			t.Fatalf("CompleteStream: %v", err)
		}
	}
	call(RequestTuning{})
	call(RequestTuning{Gemini: GeminiTuning{ServiceTier: "fast"}})
	call(RequestTuning{Gemini: GeminiTuning{ServiceTier: "slow"}})
	call(RequestTuning{Gemini: GeminiTuning{ServiceTier: "priority"}})

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 4 {
		t.Fatalf("request bodies = %d, want 4", len(bodies))
	}
	if got, has := bodies[0]["serviceTier"]; has {
		t.Fatalf("first body serviceTier = %#v, want omitted", got)
	}
	if got := bodies[1]["serviceTier"]; got != "fast" {
		t.Fatalf("second body serviceTier = %#v, want fast; cache served a body built without the tier", got)
	}
	if got := bodies[2]["serviceTier"]; got != "slow" {
		t.Fatalf("third body serviceTier = %#v, want slow; cache served a body built for fast", got)
	}
	if got := bodies[3]["serviceTier"]; got != "priority" {
		t.Fatalf("fourth body serviceTier = %#v, want priority; cache served a body built for slow", got)
	}
}
