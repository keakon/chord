package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
)

func TestGeminiCompleteStreamUsesGenerateContentJSON(t *testing.T) {
	var requestBody []byte
	var deltas []message.StreamDelta
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if r.URL.Path != "/v1beta/models/test-model:generateContent" {
			t.Errorf("request path = %q, want generateContent", r.URL.Path)
		}
		if r.URL.Query().Get("region") != "test" {
			t.Errorf("region query = %q, want test", r.URL.Query().Get("region"))
		}
		if r.URL.Query().Has("alt") {
			t.Errorf("alt query = %q, want omitted for JSON response", r.URL.Query().Get("alt"))
		}
		var err error
		requestBody, err = io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"modelVersion":"served-model",
			"candidates":[{
				"content":{"role":"model","parts":[
					{"text":"think","thought":true,"thoughtSignature":"thought-signature"},
					{"text":"hello "},
					{"functionCall":{"name":"lookup","args":{"query":"first"}},"thoughtSignature":"lookup-signature"},
					{"text":"world"},
					{"functionCall":{"name":"save","args":{"id":2}},"thoughtSignature":"save-signature"}
				]},
				"finishReason":"STOP"
			}],
			"usageMetadata":{
				"promptTokenCount":10,
				"candidatesTokenCount":20,
				"thoughtsTokenCount":3,
				"cachedContentTokenCount":4
			}
		}`)
	}))
	defer srv.Close()

	provider := NewProviderConfig("sample", config.ProviderConfig{
		Type:   config.ProviderTypeGenerateContent,
		APIURL: srv.URL + "/v1beta/?region=test&alt=sse",
		Models: map[string]config.ModelConfig{
			"test-model": {Stream: new(false)},
		},
		Compat: &config.ProviderCompatConfig{RequestOverrides: &config.RequestOverridesConfig{
			Body: map[string]any{
				"stream": true,
				"generationConfig": map[string]any{
					"responseMimeType": "application/json",
				},
			},
		}},
	}, []string{"test-key"})
	geminiProvider, err := NewGeminiProvider(provider, "")
	if err != nil {
		t.Fatalf("NewGeminiProvider: %v", err)
	}
	resp, err := geminiProvider.CompleteStream(
		context.Background(),
		"test-key",
		"test-model",
		"",
		[]message.Message{{Role: "user", Content: "hello"}},
		nil,
		64,
		RequestTuning{},
		func(delta message.StreamDelta) {
			deltas = append(deltas, delta)
		},
	)
	if err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}

	var body map[string]json.RawMessage
	if err := json.Unmarshal(requestBody, &body); err != nil {
		t.Fatalf("decode request body: %v", err)
	}
	if _, ok := body["stream"]; ok {
		t.Fatalf("request body retained the stream override: %s", requestBody)
	}
	var generationConfig map[string]any
	if err := json.Unmarshal(body["generationConfig"], &generationConfig); err != nil {
		t.Fatalf("decode generationConfig: %v", err)
	}
	if got := generationConfig["maxOutputTokens"]; got != float64(64) {
		t.Fatalf("maxOutputTokens = %#v, want 64", got)
	}
	if got := generationConfig["responseMimeType"]; got != "application/json" {
		t.Fatalf("responseMimeType = %#v, want application/json", got)
	}

	if resp.Content != "hello world" || resp.ReasoningContent != "think" || resp.StopReason != "STOP" || resp.ReportedModel != "served-model" {
		t.Fatalf("response metadata/content = %#v", resp)
	}
	if resp.Usage == nil || resp.Usage.InputTokens != 10 || resp.Usage.OutputTokens != 23 || resp.Usage.ReasoningTokens != 3 || resp.Usage.CacheReadTokens != 4 {
		t.Fatalf("usage = %#v", resp.Usage)
	}
	if len(resp.ToolCalls) != 2 || resp.ToolCalls[0].Name != "lookup" || string(resp.ToolCalls[0].Args) != `{"query":"first"}` || resp.ToolCalls[1].Name != "save" || string(resp.ToolCalls[1].Args) != `{"id":2}` {
		t.Fatalf("tool calls = %#v", resp.ToolCalls)
	}
	if len(resp.GeminiParts) != 5 {
		t.Fatalf("Gemini parts = %#v, want ordered thought/text/call/text/call parts", resp.GeminiParts)
	}
	if got := resp.GeminiParts[0]; got.Type != "thought" || got.Text != "think" || got.ThoughtSignature != "thought-signature" {
		t.Fatalf("first Gemini part = %#v", got)
	}
	if got := resp.GeminiParts[1]; got.Type != "text" || got.Text != "hello " {
		t.Fatalf("second Gemini part = %#v", got)
	}
	if got := resp.GeminiParts[2]; got.Type != "function_call" || got.ToolCallID != resp.ToolCalls[0].ID || got.ThoughtSignature != "lookup-signature" {
		t.Fatalf("third Gemini part = %#v", got)
	}
	if got := resp.GeminiParts[3]; got.Type != "text" || got.Text != "world" {
		t.Fatalf("fourth Gemini part = %#v", got)
	}
	if got := resp.GeminiParts[4]; got.Type != "function_call" || got.ToolCallID != resp.ToolCalls[1].ID || got.ThoughtSignature != "save-signature" {
		t.Fatalf("fifth Gemini part = %#v", got)
	}
	for _, delta := range deltas {
		switch delta.Type {
		case message.StreamDeltaText, message.StreamDeltaThinking, message.StreamDeltaThinkingEnd,
			message.StreamDeltaToolUseStart, message.StreamDeltaToolUseDelta, message.StreamDeltaToolUseEnd:
			t.Fatalf("non-streaming request emitted output delta: %#v", delta)
		}
	}
}

func TestGeminiNonStreamRejectsAutomaticContinuationBeforeRequest(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"candidates":[]}`)
	}))
	defer srv.Close()

	provider := NewProviderConfig("sample", config.ProviderConfig{
		Type:   config.ProviderTypeGenerateContent,
		APIURL: srv.URL + "/v1beta/",
		Models: map[string]config.ModelConfig{
			"test-model": {Stream: new(false)},
		},
		Compat: &config.ProviderCompatConfig{GenerateContent: &config.GenerateContentCompatConfig{
			AutomaticContinuation: new(true),
		}},
	}, []string{"test-key"})
	geminiProvider, err := NewGeminiProvider(provider, "")
	if err != nil {
		t.Fatalf("NewGeminiProvider: %v", err)
	}
	_, err = geminiProvider.CompleteStream(
		context.Background(),
		"test-key",
		"test-model",
		"",
		[]message.Message{{Role: "user", Content: "hello"}},
		nil,
		64,
		RequestTuning{},
		nil,
	)
	if err == nil || !strings.Contains(err.Error(), "automatic_continuation") || !strings.Contains(err.Error(), "non-streaming") {
		t.Fatalf("CompleteStream error = %v, want a diagnostic continuation/non-streaming error", err)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("request count = %d, want zero", got)
	}
}

func TestGeminiNonStreamContinuationConflictStopsClientRetries(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
	}))
	defer server.Close()

	provider := NewProviderConfig("sample", config.ProviderConfig{
		Type:         config.ProviderTypeGenerateContent,
		APIURL:       server.URL + "/v1beta",
		Stream:       new(false),
		RetryBackoff: config.RetryBackoffNone,
		Models: map[string]config.ModelConfig{
			"test-model": {Stream: new(false)},
		},
		Compat: &config.ProviderCompatConfig{GenerateContent: &config.GenerateContentCompatConfig{
			AutomaticContinuation: new(true),
		}},
	}, []string{"sample-key"})
	impl, err := NewGeminiProviderWithClient(provider, server.Client(), "")
	if err != nil {
		t.Fatalf("NewGeminiProviderWithClient: %v", err)
	}
	client := NewClient(provider, impl, "test-model", 128, "")
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()

	_, err = client.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "automatic_continuation") {
		t.Fatalf("CompleteStream error = %v, want non-stream continuation conflict", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CompleteStream waited for the retry context to expire: %v", err)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("HTTP requests = %d, want no request before the mode error", got)
	}
}

func TestGeminiSpecialToolRequestsRemainStreaming(t *testing.T) {
	cases := []struct {
		name   string
		tuning RequestTuning
	}{
		{
			name: "hosted tool",
			tuning: RequestTuning{HostedTool: &HostedToolRequest{
				Name:        "sample_tool",
				Declaration: json.RawMessage(`{"type":"function"}`),
			}},
		},
		{
			name:   "native tool",
			tuning: RequestTuning{nativeTool: &nativeToolRequest{}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer r.Body.Close()
				if r.URL.Path != "/v1beta/models/test-model:streamGenerateContent" || r.URL.Query().Get("alt") != "sse" {
					t.Errorf("request URL = %s, want streamGenerateContent with alt=sse", r.URL)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"streamed"}]},"finishReason":"STOP"}]}`+"\n\n")
			}))
			defer srv.Close()

			provider := NewProviderConfig("sample", config.ProviderConfig{
				Type:   config.ProviderTypeGenerateContent,
				APIURL: srv.URL + "/v1beta/",
				Models: map[string]config.ModelConfig{
					"test-model": {Stream: new(false)},
				},
			}, []string{"test-key"})
			geminiProvider, err := NewGeminiProvider(provider, "")
			if err != nil {
				t.Fatalf("NewGeminiProvider: %v", err)
			}
			resp, err := geminiProvider.CompleteStream(
				context.Background(),
				"test-key",
				"test-model",
				"",
				[]message.Message{{Role: "user", Content: "hello"}},
				nil,
				64,
				tc.tuning,
				nil,
			)
			if err != nil {
				t.Fatalf("CompleteStream: %v", err)
			}
			if resp.Content != "streamed" {
				t.Fatalf("content = %q, want streamed", resp.Content)
			}
		})
	}
}

func TestGeminiNonStreamRejectsInvalidJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if r.URL.Path != "/v1beta/models/test-model:generateContent" {
			t.Errorf("request path = %q, want generateContent", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"candidates":[`)
	}))
	defer srv.Close()

	provider := NewProviderConfig("sample", config.ProviderConfig{
		Type:   config.ProviderTypeGenerateContent,
		APIURL: srv.URL + "/v1beta/",
		Models: map[string]config.ModelConfig{
			"test-model": {Stream: new(false)},
		},
	}, []string{"test-key"})
	geminiProvider, err := NewGeminiProvider(provider, "")
	if err != nil {
		t.Fatalf("NewGeminiProvider: %v", err)
	}
	_, err = geminiProvider.CompleteStream(
		context.Background(),
		"test-key",
		"test-model",
		"",
		[]message.Message{{Role: "user", Content: "hello"}},
		nil,
		64,
		RequestTuning{},
		nil,
	)
	if err == nil || !strings.Contains(err.Error(), "decode non-stream response JSON") {
		t.Fatalf("CompleteStream error = %v, want invalid non-stream JSON error", err)
	}
}
