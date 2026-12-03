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
	"sync/atomic"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
)

func TestCompletionFallbackSwitchesWireMode(t *testing.T) {
	for _, primaryStreams := range []bool{true, false} {
		name := "json-to-stream"
		if primaryStreams {
			name = "thinking-to-json"
		}
		t.Run(name, func(t *testing.T) {
			var attempts []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Model  string
					Stream *bool
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					return
				}
				attempts = append(attempts, request.Model)
				primary := request.Model == "primary"
				if request.Stream == nil || *request.Stream != (primary == primaryStreams) {
					t.Errorf("wrong wire mode for %q: %v", request.Model, request.Stream)
					return
				}
				switch {
				case primary && !primaryStreams:
					http.Error(w, "model unavailable", http.StatusServiceUnavailable)
				case primary:
					w.Header().Set("Content-Type", "text/event-stream")
					w.Header().Set("Content-Length", "4096")
					io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"pending\"}}]}\n\n")
				case *request.Stream:
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"answer\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
				default:
					w.Header().Set("Content-Type", "application/json")
					io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"answer"},"finish_reason":"stop"}]}`)
				}
			}))
			defer server.Close()
			target := func(model string, stream bool) (*ProviderConfig, Provider) {
				cfg := NewProviderConfig(model, config.ProviderConfig{
					Type: config.ProviderTypeChatCompletions, APIURL: server.URL,
					Models: map[string]config.ModelConfig{model: {Stream: new(stream)}},
				}, []string{"key"})
				impl, err := NewProviderImpl(cfg, "direct")
				if err != nil {
					t.Fatal(err)
				}
				return cfg, impl
			}
			primary, first := target("primary", primaryStreams)
			fallback, second := target("fallback", !primaryStreams)
			client := NewClient(primary, first, "primary", 128, "")
			defer client.Close()
			var visible []string
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			resp, err := callCompleteStreamWithRetryForTest(client, ctx, primary, first, "primary", 128, RequestTuning{}, "", []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, func(delta message.StreamDelta) {
				switch delta.Type {
				case message.StreamDeltaText, message.StreamDeltaThinking, message.StreamDeltaRollback:
					visible = append(visible, delta.Type)
				}
			}, true, []FallbackModel{{ProviderConfig: fallback, ProviderImpl: second, ModelID: "fallback", MaxTokens: 128}}, 1, &CallStatus{})
			if err != nil || resp == nil || resp.Content != "answer" {
				t.Fatalf("fallback response=%+v error=%v", resp, err)
			}
			if !slices.Equal(attempts, []string{"primary", "fallback"}) {
				t.Fatalf("attempts = %v", attempts)
			}
			want := []string{message.StreamDeltaText}
			if primaryStreams {
				want = []string{message.StreamDeltaThinking, message.StreamDeltaRollback}
			}
			if !slices.Equal(visible, want) || (resp.FirstOutputNs == 0) != primaryStreams {
				t.Fatalf("visible=%v (want %v), first_output_ns=%d", visible, want, resp.FirstOutputNs)
			}
		})
	}
}

func TestTransportFieldRenameErrorStillFallsBack(t *testing.T) {
	var attempts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Model string
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		attempts = append(attempts, request.Model)
		w.Header().Set(headerContentType, headerValueApplicationJSON)
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"fallback reply"},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()

	cfg := NewProviderConfig("sample", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions, APIURL: server.URL, RetryBackoff: config.RetryBackoffNone,
		Models: map[string]config.ModelConfig{
			"primary": {
				Stream: new(false),
				Compat: &config.ModelCompatConfig{RequestOverrides: &config.RequestOverridesConfig{
					RenameBodyFields: map[string]*string{"stream": new("legacy_stream")},
				}},
			},
			"fallback": {Stream: new(false)},
		},
	}, []string{"sample-key"})
	impl, err := NewProviderImpl(cfg, "direct")
	if err != nil {
		t.Fatalf("create provider: %v", err)
	}
	_, err = impl.CompleteStream(t.Context(), "sample-key", "primary", "", []message.Message{
		{Role: message.RoleUser, Content: "hello"},
	}, nil, 128, RequestTuning{}, nil)
	_, nonRetriable := errors.AsType[*nonRetriableError](err)
	if !nonRetriable || !strings.Contains(err.Error(), `cannot rename the transport field "stream"`) {
		t.Fatalf("primary error = %v, want preserved non-retriable configuration error", err)
	}

	client := NewClient(cfg, impl, "primary", 128, "")
	defer client.Close()
	fallback := FallbackModel{ProviderConfig: cfg, ProviderImpl: impl, ModelID: "fallback", MaxTokens: 128}
	resp, err := callCompleteStreamWithRetryForTest(client, t.Context(), cfg, impl, "primary", 128, RequestTuning{}, "", []message.Message{
		{Role: message.RoleUser, Content: "hello"},
	}, nil, nil, true, []FallbackModel{fallback}, 1, &CallStatus{})
	if err != nil || resp == nil || resp.Content != "fallback reply" {
		t.Fatalf("fallback response=%+v error=%v", resp, err)
	}
	if !slices.Equal(attempts, []string{"fallback"}) {
		t.Fatalf("HTTP requests = %v, want only the valid fallback", attempts)
	}
}

func TestStructuredNonStreamRequestErrorStopsRetry(t *testing.T) {
	var attempts atomic.Int32
	var cancel context.CancelFunc
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) > 1 {
			cancel()
			http.Error(w, "unexpected retry", http.StatusInternalServerError)
			return
		}
		w.Header().Set(headerContentType, headerValueApplicationJSON)
		io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"unknown field","param":"messages"}}`)
	}))
	defer server.Close()

	cfg := NewProviderConfig("sample", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions, APIURL: server.URL,
		RetryBackoff: config.RetryBackoffNone, Stream: new(false),
		Models: map[string]config.ModelConfig{"test-model": {Stream: new(false)}},
	}, []string{"sample-key"})
	impl, err := NewProviderImpl(cfg, "direct")
	if err != nil {
		t.Fatalf("create provider: %v", err)
	}
	client := NewClient(cfg, impl, "test-model", 128, "")
	defer client.Close()
	ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	cancel = stop

	_, err = client.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, nil)
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr == nil || apiErr.Type != "invalid_request_error" || apiErr.StatusCode != 0 {
		t.Fatalf("CompleteStream error = %T %v, want status-less invalid_request_error", err, err)
	}
	if attempts.Load() != 1 {
		t.Fatalf("HTTP attempts = %d, want one terminal request", attempts.Load())
	}
}

func TestStructuredNonStreamRequestErrorCanUseFallback(t *testing.T) {
	var attempts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Model string
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		attempts = append(attempts, request.Model)
		w.Header().Set(headerContentType, headerValueApplicationJSON)
		if request.Model == "primary" {
			io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"unknown field","param":"messages"}}`)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"fallback reply"},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()

	cfg := NewProviderConfig("sample", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions, APIURL: server.URL,
		RetryBackoff: config.RetryBackoffNone,
		Models: map[string]config.ModelConfig{
			"primary":  {Stream: new(false)},
			"fallback": {Stream: new(false)},
		},
	}, []string{"sample-key"})
	impl, err := NewProviderImpl(cfg, "direct")
	if err != nil {
		t.Fatalf("create provider: %v", err)
	}
	client := NewClient(cfg, impl, "primary", 128, "")
	defer client.Close()
	fallback := FallbackModel{ProviderConfig: cfg, ProviderImpl: impl, ModelID: "fallback", MaxTokens: 128}
	resp, err := callCompleteStreamWithRetryForTest(client, t.Context(), cfg, impl, "primary", 128, RequestTuning{}, "", []message.Message{
		{Role: message.RoleUser, Content: "hello"},
	}, nil, nil, true, []FallbackModel{fallback}, 1, &CallStatus{})
	if err != nil || resp == nil || resp.Content != "fallback reply" {
		t.Fatalf("fallback response=%+v error=%v", resp, err)
	}
	if !slices.Equal(attempts, []string{"primary", "fallback"}) {
		t.Fatalf("HTTP attempts = %v, want primary then fallback", attempts)
	}
}
