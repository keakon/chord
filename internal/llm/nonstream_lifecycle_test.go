package llm

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/executiongate"
	"github.com/keakon/chord/internal/message"
)

func TestNonStreamSwitchCompressedModels(t *testing.T) {
	for _, protocol := range []string{config.ProviderTypeChatCompletions, config.ProviderTypeMessages, config.ProviderTypeResponses, config.ProviderTypeGenerateContent} {
		t.Run(protocol, func(t *testing.T) {
			var attempted int
			models := []string{"stream-model", "json-model", "stream-model"}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				model := models[attempted]
				attempted++
				stream := model == "stream-model"
				data, err := readRequestBody(r)
				var body struct {
					Model         string
					Stream        *bool
					Target        string
					StreamOptions json.RawMessage `json:"stream_options"`
				}
				if err != nil || json.Unmarshal(data, &body) != nil || r.Header.Get(headerContentEncoding) != config.RequestCompressionGzip || body.Target != model {
					t.Errorf("wrong compressed request for %s: target=%q err=%v", model, body.Target, err)
				}
				if protocol == config.ProviderTypeGenerateContent {
					if !strings.Contains(r.URL.Path, model+":") || r.URL.Query().Has("alt") != stream || body.Stream != nil {
						t.Errorf("request for %s: URL=%s stream=%v", model, r.URL, body.Stream)
					}
				} else if body.Model != model || body.Stream == nil || *body.Stream != stream {
					t.Errorf("request for %s: model=%s stream=%v", model, body.Model, body.Stream)
				}
				if protocol == config.ProviderTypeChatCompletions && !stream && body.StreamOptions != nil {
					t.Errorf("non-stream request included stream_options: %s", body.StreamOptions)
				}
				// The request bytes are the assertion; no response parser is needed here.
				http.Error(w, "sample error", http.StatusBadRequest)
			}))
			defer server.Close()
			cfg := config.ProviderConfig{Type: protocol, APIURL: server.URL, Compress: config.RequestCompressionGzip, Models: map[string]config.ModelConfig{}}
			if protocol == config.ProviderTypeGenerateContent {
				cfg.APIURL += "/v1beta"
			}
			for _, model := range models[:2] {
				cfg.Models[model] = config.ModelConfig{Stream: new(model == "stream-model"), Compat: &config.ModelCompatConfig{
					RequestOverrides: &config.RequestOverridesConfig{Body: map[string]any{"target": model, "stream": true}},
				}}
			}
			provider, err := NewProviderImpl(NewProviderConfig("sample", cfg, []string{"key"}), "direct")
			if err != nil {
				t.Fatal(err)
			}
			messages := []message.Message{{Role: message.RoleUser, Content: strings.Repeat("sample ", 2048)}}
			for _, model := range models {
				if _, err := provider.CompleteStream(t.Context(), "key", model, "", messages, nil, 128, RequestTuning{}, nil); err == nil {
					t.Fatal("expected HTTP error")
				}
			}
			if attempted != len(models) {
				t.Fatalf("got %d HTTP attempts, want %d", attempted, len(models))
			}
		})
	}
}

type nonStreamTestBody struct {
	io.Reader
	closed bool
}

func TestNonStreamRejectsNonTerminalPayloads(t *testing.T) {
	for _, tc := range []struct{ protocol, payload, want string }{
		{config.ProviderTypeMessages, `{}`, "content blocks"},
		{config.ProviderTypeMessages, `{"type":"error","error":{"type":"overloaded_error","message":"try later"}}`, "try later"},
		{config.ProviderTypeResponses, `{"status":"in_progress","output":[{"type":"function_call","name":"lookup","arguments":"{}"}]}`, "in_progress"},
		{config.ProviderTypeResponses, `{"status":"failed","error":{"code":"server_error","message":"try later"}}`, "try later"},
		{config.ProviderTypeGenerateContent, `{"promptFeedback":{"blockReason":"SAFETY"}}`, "SAFETY"},
		{config.ProviderTypeGenerateContent, `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{}}}]}}]}`, "finishReason"},
	} {
		t.Run(tc.protocol+"/"+tc.want, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get(headerAccept) != headerValueApplicationJSON {
					t.Errorf("Accept=%q", r.Header.Get(headerAccept))
				}
				w.Header().Set(headerContentType, headerValueApplicationJSON)
				io.WriteString(w, tc.payload)
			}))
			defer server.Close()
			cfg := config.ProviderConfig{Type: tc.protocol, APIURL: server.URL + "/v1beta", Stream: new(false)}
			impl, err := NewProviderImpl(NewProviderConfig("sample", cfg, nil), "direct")
			if err != nil {
				t.Fatal(err)
			}
			resp, err := impl.CompleteStream(t.Context(), "key", "model", "", []message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, 128, RequestTuning{}, nil)
			if resp != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("response=%+v err=%v, want %q", resp, err, tc.want)
			}
		})
	}
}

func (b *nonStreamTestBody) Close() error { b.closed = true; return nil }

type nonStreamTestReadFunc func([]byte) (int, error)

func (f nonStreamTestReadFunc) Read(p []byte) (int, error) { return f(p) }

func TestNonStreamAttemptLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		headers, cancelParent bool
		headerSeconds         int
		parentDeadline        bool
	}{
		{name: "total before headers", headers: true},
		{name: "header cap first", headers: true, headerSeconds: 1},
		{name: "total during body", headerSeconds: 1},
		{name: "parent cancellation", cancelParent: true},
		{name: "parent deadline", parentDeadline: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var gate executiongate.Gate
				ctx, cancel := context.WithCancel(executiongate.WithContext(t.Context(), &gate, "test"))
				defer cancel()
				timeout := 3 * time.Second
				if tc.parentDeadline {
					timeout = time.Second
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(ctx, timeout)
					defer stop()
				}
				var active context.Context
				ended := false
				ctx = WithNonStreamAttempt(ctx, func(attempt context.Context) func() {
					active = attempt
					return func() { ended = true }
				})
				var body nonStreamTestBody
				cfg := NewProviderConfig("sample", config.ProviderConfig{Type: config.ProviderTypeChatCompletions, APIURL: "https://example.invalid", Stream: new(false), NonStreamTimeout: new(3), ResponseHeaderTimeout: tc.headerSeconds}, nil)
				client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if active == nil || ended {
						t.Fatal("no active non-stream attempt at HTTP submission")
					}
					deadline, _ := active.Deadline()
					if got := time.Until(deadline); got != timeout {
						t.Fatalf("reported timeout = %v, want %v", got, timeout)
					}
					if tc.headers {
						<-req.Context().Done()
						return nil, context.Cause(req.Context())
					}
					body.Reader = nonStreamTestReadFunc(func([]byte) (int, error) {
						if ended {
							t.Fatal("attempt ended before the body was consumed")
						}
						if tc.cancelParent {
							cancel()
						}
						<-req.Context().Done()
						return 0, context.Cause(req.Context())
					})
					return &http.Response{StatusCode: http.StatusOK, Body: &body, Header: make(http.Header)}, nil
				})}
				impl, err := NewOpenAIProviderWithClient(cfg, client, "")
				if err != nil {
					t.Fatal(err)
				}
				start := time.Now()
				_, err = impl.CompleteStream(ctx, "key", "model", "", nil, nil, 128, RequestTuning{}, nil)
				if !ended {
					t.Fatal("non-stream attempt outlived the provider call")
				}
				wantErr, elapsed := context.DeadlineExceeded, timeout
				if tc.cancelParent {
					wantErr, elapsed = context.Canceled, 0
				}
				if tc.headers && tc.headerSeconds == 1 {
					elapsed = time.Second
				}
				if !errors.Is(err, wantErr) || time.Since(start) != elapsed || body.closed == tc.headers || len(gate.Snapshot().Activities) != 0 {
					t.Fatalf("err=%v elapsed=%v closed=%t gate=%v", err, time.Since(start), body.closed, gate.Snapshot())
				}
			})
		})
	}
}

func TestNonStreamBodyErrorReleasesLease(t *testing.T) {
	var compressed bytes.Buffer
	w := gzip.NewWriter(&compressed)
	block := bytes.Repeat([]byte{'x'}, 64<<10)
	for range maxNonStreamResponseBodyBytes/len(block) + 1 {
		if _, err := w.Write(block); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, gzip, want string
		raw              []byte
	}{
		{"invalid JSON", "", "decode", []byte(`{"choices":`)},
		{"wrong envelope", "", "missing choices", []byte(`{"choices":[{"delta":{"content":"partial"}}]}`)},
		{"invalid gzip", "gzip", "gzip reader", []byte("invalid")},
		{"decompressed limit", "gzip", "exceeds", compressed.Bytes()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gate executiongate.Gate
			body := &nonStreamTestBody{Reader: bytes.NewReader(tc.raw)}
			client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: body, Header: http.Header{headerContentEncoding: {tc.gzip}}}, nil
			})}
			cfg := NewProviderConfig("sample", config.ProviderConfig{APIURL: "https://example.invalid", Stream: new(false)}, nil)
			impl, err := NewOpenAIProviderWithClient(cfg, client, "")
			if err != nil {
				t.Fatal(err)
			}
			resp, err := impl.CompleteStream(executiongate.WithContext(t.Context(), &gate, "test"), "key", "model", "", nil, nil, 128, RequestTuning{}, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) || resp != nil || !body.closed || len(gate.Snapshot().Activities) != 0 {
				t.Fatalf("response=%v err=%v closed=%t gate=%v", resp, err, body.closed, gate.Snapshot())
			}
		})
	}
}

func TestNonStreamHTTPErrorBodyDeadlinePropagates(t *testing.T) {
	for _, protocol := range []string{
		config.ProviderTypeChatCompletions,
		config.ProviderTypeMessages,
		config.ProviderTypeResponses,
		config.ProviderTypeGenerateContent,
	} {
		t.Run(protocol, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				apiURL := "https://example.invalid/v1/chat/completions"
				switch protocol {
				case config.ProviderTypeMessages:
					apiURL = "https://example.invalid/v1/messages"
				case config.ProviderTypeResponses:
					apiURL = "https://example.invalid/v1/responses"
				case config.ProviderTypeGenerateContent:
					apiURL = "https://example.invalid/v1beta"
				}
				cfg := NewProviderConfig("sample", config.ProviderConfig{
					Type: protocol, APIURL: apiURL, Stream: new(false),
					NonStreamTimeout: new(1),
					Models:           map[string]config.ModelConfig{"test-model": {Stream: new(false)}},
				}, []string{"sample-key"})
				var body *nonStreamTestBody
				httpClient := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					body = &nonStreamTestBody{Reader: nonStreamTestReadFunc(func([]byte) (int, error) {
						<-req.Context().Done()
						return 0, context.Cause(req.Context())
					})}
					return &http.Response{
						StatusCode: http.StatusBadRequest,
						Header:     make(http.Header),
						Body:       body,
						Request:    req,
					}, nil
				})}
				var impl Provider
				var err error
				switch protocol {
				case config.ProviderTypeChatCompletions:
					impl, err = NewOpenAIProviderWithClient(cfg, httpClient, "")
				case config.ProviderTypeMessages:
					impl, err = NewAnthropicProviderWithClient(cfg, httpClient, "")
				case config.ProviderTypeResponses:
					impl, err = NewResponsesProviderWithClient(cfg, httpClient, "")
				case config.ProviderTypeGenerateContent:
					impl, err = NewGeminiProviderWithClient(cfg, httpClient, "")
				}
				if err != nil {
					t.Fatalf("create provider: %v", err)
				}
				_, err = impl.CompleteStream(t.Context(), "sample-key", "test-model", "", []message.Message{
					{Role: message.RoleUser, Content: "hello"},
				}, nil, 128, RequestTuning{}, nil)
				if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "HTTP 400") {
					t.Fatalf("CompleteStream error = %v, want HTTP status context and deadline cause", err)
				}
				if body == nil || !body.closed {
					t.Fatalf("error response body closed = %v, want true", body != nil && body.closed)
				}
			})
		})
	}
}

func TestNonStreamStructuredRequestErrorsAreTerminal(t *testing.T) {
	for _, tc := range []struct {
		protocol, path, payload string
		status                  int
	}{
		{config.ProviderTypeChatCompletions, "", `{"error":{"type":"invalid_request_error","message":"unknown field","param":"messages"}}`, 0},
		{config.ProviderTypeMessages, "/v1/messages", `{"type":"error","error":{"type":"invalid_request_error","message":"unknown field"}}`, http.StatusOK},
		{config.ProviderTypeResponses, "/v1/responses", `{"error":{"type":"invalid_request_error","message":"unknown field"}}`, 0},
		{config.ProviderTypeGenerateContent, "/v1beta", `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"unknown field"}}`, 0},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(headerContentType, headerValueApplicationJSON)
				io.WriteString(w, tc.payload)
			}))
			defer server.Close()

			cfg := NewProviderConfig("sample", config.ProviderConfig{
				Type: tc.protocol, APIURL: server.URL + tc.path, Stream: new(false),
				Models: map[string]config.ModelConfig{"test-model": {Stream: new(false)}},
			}, []string{"sample-key"})
			impl, err := NewProviderImpl(cfg, "direct")
			if err != nil {
				t.Fatalf("create provider: %v", err)
			}
			_, err = impl.CompleteStream(t.Context(), "sample-key", "test-model", "", []message.Message{
				{Role: message.RoleUser, Content: "hello"},
			}, nil, 128, RequestTuning{}, nil)
			apiErr, ok := errors.AsType[*APIError](err)
			if !ok || apiErr == nil {
				t.Fatalf("error = %T %v, want structured APIError", err, err)
			}
			if apiErr.Origin != APIErrorOriginHTTPResponse || apiErr.StatusCode != tc.status {
				t.Fatalf("API error origin/status = %q/%d, want HTTP response/%d", apiErr.Origin, apiErr.StatusCode, tc.status)
			}
			if !isStructuredHTTPRequestError(apiErr) || isRetriable(err) {
				t.Fatalf("API error = %+v, want terminal structured request error", apiErr)
			}
			if !requestDefect(cfg, err) || !isTerminalModelPoolFailureForProvider(cfg, err) {
				t.Fatalf("API error = %+v, requestDefect=%t terminal=%t, want model-pool terminal request defect", apiErr, requestDefect(cfg, err), isTerminalModelPoolFailureForProvider(cfg, err))
			}
		})
	}
}

func TestHTTPErrorResponseReadFailureRetainsAPIError(t *testing.T) {
	drainErr := errors.New("local response drain failure")
	for _, protocol := range []string{
		config.ProviderTypeChatCompletions,
		config.ProviderTypeMessages,
		config.ProviderTypeResponses,
		config.ProviderTypeGenerateContent,
	} {
		for _, streaming := range []bool{true, false} {
			for _, failure := range []string{"short read", "drain", "truncated gzip header"} {
				t.Run(protocol+"/"+map[bool]string{true: "stream", false: "non-stream"}[streaming]+"/"+failure, func(t *testing.T) {
					apiURL := "https://example.invalid/v1/chat/completions"
					switch protocol {
					case config.ProviderTypeMessages:
						apiURL = "https://example.invalid/v1/messages"
					case config.ProviderTypeResponses:
						apiURL = "https://example.invalid/v1/responses"
					case config.ProviderTypeGenerateContent:
						apiURL = "https://example.invalid/v1beta"
					}

					headers := http.Header{"Retry-After": {"60"}}
					var bodyReader io.Reader
					wantReadErr := error(io.ErrUnexpectedEOF)
					switch failure {
					case "short read":
						bodyReader = nonStreamTestReadFunc(func(p []byte) (int, error) {
							return copy(p, []byte(`{"error":`)), io.ErrUnexpectedEOF
						})
					case "truncated gzip header":
						headers.Set(headerContentEncoding, headerValueGzip)
						bodyReader = strings.NewReader("\x1f")
					case "drain":
						wantReadErr = drainErr
						remaining := maxHTTPErrorBodyBytes
						bodyReader = nonStreamTestReadFunc(func(p []byte) (int, error) {
							if remaining == 0 {
								return 0, drainErr
							}
							n := min(len(p), remaining)
							clear(p[:n])
							remaining -= n
							return n, nil
						})
					}

					var body *nonStreamTestBody
					httpClient := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
						body = &nonStreamTestBody{Reader: bodyReader}
						return &http.Response{
							StatusCode: http.StatusTooManyRequests,
							Header:     headers,
							Body:       body,
							Request:    req,
						}, nil
					})}
					cfg := NewProviderConfig("sample", config.ProviderConfig{
						Type: protocol, APIURL: apiURL, Stream: new(streaming),
						Models: map[string]config.ModelConfig{"test-model": {Stream: new(streaming)}},
					}, []string{"sample-key"})
					var impl Provider
					var err error
					switch protocol {
					case config.ProviderTypeChatCompletions:
						impl, err = NewOpenAIProviderWithClient(cfg, httpClient, "")
					case config.ProviderTypeMessages:
						impl, err = NewAnthropicProviderWithClient(cfg, httpClient, "")
					case config.ProviderTypeResponses:
						impl, err = NewResponsesProviderWithClient(cfg, httpClient, "")
					case config.ProviderTypeGenerateContent:
						impl, err = NewGeminiProviderWithClient(cfg, httpClient, "")
					}
					if err != nil {
						t.Fatalf("create provider: %v", err)
					}

					_, err = impl.CompleteStream(t.Context(), "sample-key", "test-model", "", []message.Message{
						{Role: message.RoleUser, Content: "hello"},
					}, nil, 128, RequestTuning{}, nil)
					apiErr, ok := errors.AsType[*APIError](err)
					if !ok || apiErr == nil {
						t.Fatalf("error = %T %v, want preserved APIError", err, err)
					}
					if apiErr.StatusCode != http.StatusTooManyRequests || apiErr.RetryAfter != 60*time.Second {
						t.Fatalf("API error status/retry-after = %d/%v, want 429/60s", apiErr.StatusCode, apiErr.RetryAfter)
					}
					if !errors.Is(err, wantReadErr) || !isRetriable(err) || isTerminalModelPoolFailureForProvider(cfg, err) {
						t.Fatalf("error = %v, want retryable 429 preserving body read failure", err)
					}
					if body == nil || !body.closed {
						t.Fatalf("error response body closed = %v, want true", body != nil && body.closed)
					}
				})
			}
		}
	}
}
