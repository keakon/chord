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

func newOpenAINonStreamTestProvider(t *testing.T, server *httptest.Server, model config.ModelConfig) *OpenAIProvider {
	t.Helper()
	provider := NewProviderConfig("sample", config.ProviderConfig{
		Type:   config.ProviderTypeChatCompletions,
		APIURL: server.URL + "/v1/chat/completions",
		Models: map[string]config.ModelConfig{"test-model": model},
	}, []string{"sample-key"})
	return &OpenAIProvider{provider: provider, client: server.Client()}
}

func TestOpenAIProvider_NonStreamingJSONTextResponse(t *testing.T) {
	var requestBody map[string]json.RawMessage
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		if err := json.Unmarshal(data, &requestBody); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"chatcmpl-sample",
			"model":"reported-model",
			"choices":[{"message":{"role":"assistant","content":"hello","reasoning_content":"thinking"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":30,"cache_write_tokens":4},"completion_tokens_details":{"reasoning_tokens":7}}
		}`)
	}))
	t.Cleanup(server.Close)

	o := newOpenAINonStreamTestProvider(t, server, config.ModelConfig{Stream: new(false)})
	var deltas []message.StreamDelta
	resp, err := o.CompleteStream(
		context.Background(), "sample-key", "test-model", "",
		[]message.Message{{Role: message.RoleUser, Content: "hello"}},
		nil, 128, RequestTuning{},
		func(delta message.StreamDelta) { deltas = append(deltas, delta) },
	)
	if err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if resp.Content != "hello" || resp.ReasoningContent != "thinking" || resp.StopReason != "stop" {
		t.Fatalf("response = %+v, want text, reasoning, and stop reason", resp)
	}
	if resp.ReportedModel != "reported-model" {
		t.Fatalf("ReportedModel = %q, want reported-model", resp.ReportedModel)
	}
	if resp.Usage == nil || resp.Usage.InputTokens != 100 || resp.Usage.OutputTokens != 20 ||
		resp.Usage.CacheReadTokens != 30 || resp.Usage.CacheWriteTokens != 4 || resp.Usage.ReasoningTokens != 7 {
		t.Fatalf("Usage = %+v, want mapped Chat Completions usage", resp.Usage)
	}
	if got, ok := requestBody["stream"]; !ok || string(got) != "false" {
		t.Fatalf("request stream = %s, want false", got)
	}
	if _, ok := requestBody["stream_options"]; ok {
		t.Fatal("non-stream request must omit stream_options")
	}
	for _, delta := range deltas {
		switch delta.Type {
		case message.StreamDeltaText, message.StreamDeltaThinking,
			message.StreamDeltaToolUseStart, message.StreamDeltaToolUseDelta,
			message.StreamDeltaToolUseEnd:
			t.Fatalf("non-stream request emitted content delta: %+v", delta)
		}
	}
}

func TestOpenAIProvider_NonStreamingJSONToolOnlyResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"model":"reported-model",
			"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{
				"id":"call-1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"README.md\"}"},
				"extra_content":{"google":{"thought_signature":"signature-1"}}
			}]},"finish_reason":"tool_calls"}]
		}`)
	}))
	t.Cleanup(server.Close)

	o := newOpenAINonStreamTestProvider(t, server, config.ModelConfig{Stream: new(false)})
	resp, err := o.CompleteStream(
		context.Background(), "sample-key", "test-model", "",
		[]message.Message{{Role: message.RoleUser, Content: "read a file"}},
		[]message.ToolDefinition{{
			Name: "read_file", Description: "Read a file",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}},
		}},
		128, RequestTuning{}, func(message.StreamDelta) {},
	)
	if err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if resp.Content != "" || resp.StopReason != "tool_calls" || len(resp.ToolCalls) != 1 {
		t.Fatalf("response = %+v, want tool-only response", resp)
	}
	call := resp.ToolCalls[0]
	if call.ID != "call-1" || call.Name != "read_file" || string(call.Args) != `{"path":"README.md"}` || call.ThoughtSignature != "signature-1" {
		t.Fatalf("tool call = %+v, want normalized arguments and provider signature", call)
	}
}

func TestOpenAIProvider_NonStreamingJSONOverrideCannotEnableStreaming(t *testing.T) {
	var requestBody map[string]json.RawMessage
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		if err := json.Unmarshal(data, &requestBody); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"done"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(server.Close)

	o := newOpenAINonStreamTestProvider(t, server, config.ModelConfig{
		Stream: new(false),
		Compat: &config.ModelCompatConfig{RequestOverrides: &config.RequestOverridesConfig{
			Body: map[string]any{
				"stream":         true,
				"stream_options": map[string]any{"include_usage": true},
			},
		}},
	})
	if _, err := o.CompleteStream(
		context.Background(), "sample-key", "test-model", "",
		[]message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, 128, RequestTuning{}, func(message.StreamDelta) {},
	); err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if got, ok := requestBody["stream"]; !ok || string(got) != "false" {
		t.Fatalf("request stream = %s, want false", got)
	}
	if _, ok := requestBody["stream_options"]; ok {
		t.Fatal("stream=false must remove stream_options, including overridden values")
	}
}

func TestOpenAIProvider_NonStreamingJSONRefusalFallback(t *testing.T) {
	resp, err := parseOpenAICompletionJSON(strings.NewReader(`{
		"choices":[{"message":{"content":null,"refusal":"declined"},"finish_reason":"stop"}]
	}`), false)
	if err != nil {
		t.Fatalf("parseOpenAICompletionJSON: %v", err)
	}
	if resp.Content != "declined" || resp.StopReason != "stop" {
		t.Fatalf("response = %+v, want refusal exposed as content", resp)
	}
}

func TestParseOpenAICompletionJSONPreservesCompleteRawArgs(t *testing.T) {
	const wrapped = `{"summary":"done"}`
	resp, err := parseOpenAICompletionJSON(strings.NewReader(`{
		"choices":[{"message":{"tool_calls":[
			{"id":"call-complete","type":"function","function":{"name":"complete","arguments":"{\"summary\":\"done\"}"}},
			{"id":"call-read","type":"function","function":{"name":"read","arguments":"{\"path\":\"a.md\"}"}}
		]},"finish_reason":"tool_calls"}]
	}`), false)
	if err != nil {
		t.Fatalf("parseOpenAICompletionJSON: %v", err)
	}
	if len(resp.ToolCalls) != 2 {
		t.Fatalf("tool calls = %#v, want 2", resp.ToolCalls)
	}
	quoted, err := json.Marshal(wrapped)
	if err != nil {
		t.Fatalf("marshal quoted args: %v", err)
	}
	for _, call := range resp.ToolCalls {
		switch call.ID {
		case "call-complete":
			if string(call.Args) != wrapped {
				t.Fatalf("Complete Args = %s, want the decoded object", call.Args)
			}
			if call.RawArgs != string(quoted) {
				t.Fatalf("Complete RawArgs = %q, want the provider's JSON string bytes %q", call.RawArgs, quoted)
			}
		case "call-read":
			if call.RawArgs != "" {
				t.Fatalf("read RawArgs = %q, want no provider capture for non-Complete calls", call.RawArgs)
			}
		default:
			t.Fatalf("unexpected tool call %#v", call)
		}
	}
}

func TestOpenAIProvider_NonStreamingJSONRejectsInvalidJSON(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[`)
	}))
	t.Cleanup(server.Close)

	o := newOpenAINonStreamTestProvider(t, server, config.ModelConfig{Stream: new(false)})
	if _, err := o.CompleteStream(
		context.Background(), "sample-key", "test-model", "",
		[]message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, 128, RequestTuning{}, func(message.StreamDelta) {},
	); err == nil || !strings.Contains(err.Error(), "decode non-stream response JSON") {
		t.Fatalf("CompleteStream error = %v, want invalid JSON error", err)
	}
}

func TestOpenAIProvider_NonStreamingInvalidJSONStopsClientRetries(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[`)
	}))
	defer server.Close()

	provider := NewProviderConfig("sample", config.ProviderConfig{
		Type:         config.ProviderTypeChatCompletions,
		APIURL:       server.URL + "/v1/chat/completions",
		Stream:       new(false),
		RetryBackoff: config.RetryBackoffNone,
		Models: map[string]config.ModelConfig{
			"test-model": {Stream: new(false)},
		},
	}, []string{"sample-key"})
	impl := &OpenAIProvider{provider: provider, client: server.Client()}
	client := NewClient(provider, impl, "test-model", 128, "")
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()

	_, err := client.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "decode non-stream response JSON") {
		t.Fatalf("CompleteStream error = %v, want invalid JSON error", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CompleteStream waited for the retry context to expire: %v", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("HTTP requests = %d, want one attempt for a terminal response error", got)
	}
}

func TestOpenAIProvider_StreamingRemainsDefault(t *testing.T) {
	var requestBody map[string]json.RawMessage
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		if err := json.Unmarshal(data, &requestBody); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(server.Close)

	o := newOpenAINonStreamTestProvider(t, server, config.ModelConfig{})
	if _, err := o.CompleteStream(
		context.Background(), "sample-key", "test-model", "",
		[]message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, 128, RequestTuning{}, func(message.StreamDelta) {},
	); err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if got, ok := requestBody["stream"]; !ok || string(got) != "true" {
		t.Fatalf("request stream = %s, want true by default", got)
	}
}
