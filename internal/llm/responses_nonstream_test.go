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
	"sync"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
)

func TestResponsesProvider_NonStreamJSONMapsOutputAndTools(t *testing.T) {
	tests := []struct {
		name           string
		response       string
		gzip           bool
		overrideStream bool
	}{
		{
			name:           "tool only with stream override",
			response:       `{"id":"resp-tool","model":"sample/reported-model","status":"completed","output":[{"type":"function_call","id":"fc_tool","name":"lookup","arguments":"\"{\\\"query\\\":\\\"sample\\\"}\"","status":"completed"}],"usage":{"input_tokens":10,"output_tokens":4,"input_tokens_details":{"cached_tokens":3,"cache_write_tokens":2},"output_tokens_details":{"reasoning_tokens":1}}}`,
			overrideStream: true,
		},
		{
			name:     "mixed output",
			response: `{"id":"resp-mixed","model":"sample/reported-model","status":"completed","output":[{"type":"reasoning","id":"rs_1","encrypted_content":"opaque","summary":[{"type":"summary_text","text":"**Reviewing the config****Checking the response**"}],"content":[{"type":"reasoning_text","text":"private reasoning"}]},{"type":"function_call","id":"fc_function","call_id":"call_function","name":"lookup","arguments":"{\"query\":\"sample\"}","status":"completed"},{"type":"custom_tool_call","id":"item_patch","name":"apply_patch","input":"{\"patch\":\"sample patch\"}","status":"completed"},{"type":"function_call","id":"fc_unfinished","call_id":"call_unfinished","name":"unfinished","arguments":"{}","status":"in_progress"},{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"sample answer"},{"type":"refusal","refusal":"sample refusal"}]}],"usage":{"input_tokens":10,"output_tokens":4,"input_tokens_details":{"cached_tokens":3,"cache_write_tokens":2},"output_tokens_details":{"reasoning_tokens":1}}}`,
			gzip:     true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotRequestBody map[string]json.RawMessage
			var gotAccept string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer r.Body.Close()
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read request body: %v", err)
					return
				}
				if err := json.Unmarshal(body, &gotRequestBody); err != nil {
					t.Errorf("decode request body: %v", err)
					return
				}
				gotAccept = r.Header.Get("Accept")
				w.Header().Set("Content-Type", "application/json")
				if tc.gzip {
					w.Header().Set("Content-Encoding", "gzip")
					writer := gzip.NewWriter(w)
					if _, err := io.WriteString(writer, tc.response); err != nil {
						t.Errorf("write gzip response: %v", err)
					}
					if err := writer.Close(); err != nil {
						t.Errorf("close gzip writer: %v", err)
					}
					return
				}
				_, _ = io.WriteString(w, tc.response)
			}))
			defer server.Close()

			overrides := (*config.RequestOverridesConfig)(nil)
			if tc.overrideStream {
				overrides = &config.RequestOverridesConfig{Body: map[string]any{
					"stream":         true,
					"stream_options": map[string]any{"include_usage": true},
				}}
			}
			provider := NewProviderConfig("sample", config.ProviderConfig{
				Type:   config.ProviderTypeResponses,
				APIURL: server.URL + "/v1/responses",
				Models: map[string]config.ModelConfig{"sample/test-model": {Stream: new(false)}},
				Compat: &config.ProviderCompatConfig{RequestOverrides: overrides},
			}, []string{"sample-key"})
			responses, err := NewResponsesProviderWithClient(provider, server.Client(), "")
			if err != nil {
				t.Fatalf("NewResponsesProviderWithClient: %v", err)
			}
			var deltas []message.StreamDelta
			resp, err := responses.CompleteStream(
				context.Background(), "sample-key", "sample/test-model", "",
				[]message.Message{{Role: message.RoleUser, Content: "sample request"}},
				nil, 128, RequestTuning{},
				func(delta message.StreamDelta) { deltas = append(deltas, delta) },
			)
			if err != nil {
				t.Fatalf("CompleteStream: %v", err)
			}
			if got := responses.LastTransportUsed(); got != "http" {
				t.Fatalf("transport = %q, want http", got)
			}
			if gotAccept != "application/json" {
				t.Fatalf("Accept = %q, want application/json", gotAccept)
			}
			var stream bool
			if err := json.Unmarshal(gotRequestBody["stream"], &stream); err != nil || stream {
				t.Fatalf("request stream = %s, want false (decode error: %v)", gotRequestBody["stream"], err)
			}
			if _, exists := gotRequestBody["stream_options"]; exists {
				t.Fatalf("request contains stream_options: %s", gotRequestBody["stream_options"])
			}

			for _, delta := range deltas {
				switch delta.Type {
				case message.StreamDeltaToolUseStart, message.StreamDeltaToolUseDelta, message.StreamDeltaToolUseEnd:
					t.Fatalf("non-stream response emitted tool delta: %+v", delta)
				}
			}
			if resp.ProviderResponseID == "" || resp.ReportedModel != "sample/reported-model" {
				t.Fatalf("response identity = %q / %q", resp.ProviderResponseID, resp.ReportedModel)
			}
			if resp.Usage == nil || resp.Usage.InputTokens != 10 || resp.Usage.OutputTokens != 4 ||
				resp.Usage.CacheReadTokens != 3 || resp.Usage.CacheWriteTokens != 2 || resp.Usage.ReasoningTokens != 1 {
				t.Fatalf("usage = %+v", resp.Usage)
			}

			switch tc.name {
			case "tool only with stream override":
				if resp.Content != "" || resp.StopReason != "tool_calls" {
					t.Fatalf("content/stop reason = %q/%q, want empty/tool_calls", resp.Content, resp.StopReason)
				}
				if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].ID != "fc_tool" ||
					resp.ToolCalls[0].Name != "lookup" || string(resp.ToolCalls[0].Args) != `{"query":"sample"}` {
					t.Fatalf("tool calls = %+v", resp.ToolCalls)
				}
				if len(resp.ResponsesOutput) != 1 || resp.ResponsesOutput[0].CallID != "fc_tool" {
					t.Fatalf("ResponsesOutput = %+v, want call_id fallback to item id", resp.ResponsesOutput)
				}
			case "mixed output":
				if resp.Content != "sample answer" || resp.StopReason != "length" {
					t.Fatalf("content/stop reason = %q/%q, want answer/length", resp.Content, resp.StopReason)
				}
				if resp.ReasoningContent != "private reasoning" {
					t.Fatalf("reasoning = %q", resp.ReasoningContent)
				}
				if len(resp.ThinkingBlocks) != 1 ||
					resp.ThinkingBlocks[0].Thinking != "**Reviewing the config**\n\n**Checking the response**" {
					t.Fatalf("thinking blocks = %+v", resp.ThinkingBlocks)
				}
				if len(resp.ToolCalls) != 2 ||
					resp.ToolCalls[0].ID != "call_function" || string(resp.ToolCalls[0].Args) != `{"query":"sample"}` ||
					resp.ToolCalls[1].ID != "item_patch" || string(resp.ToolCalls[1].Args) != `{"patch":"sample patch"}` {
					t.Fatalf("tool calls = %+v", resp.ToolCalls)
				}
				if len(resp.ResponsesOutput) != 4 ||
					resp.ResponsesOutput[0].Type != "reasoning" ||
					resp.ResponsesOutput[1].CallID != "call_function" ||
					resp.ResponsesOutput[2].CallID != "item_patch" ||
					resp.ResponsesOutput[3].Content[1].Refusal != "sample refusal" {
					t.Fatalf("ResponsesOutput = %+v", resp.ResponsesOutput)
				}
			}
		})
	}
}

func TestResponsesProvider_DefaultRemainsStreaming(t *testing.T) {
	var gotStream bool
	var gotAccept string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		var body struct {
			Stream bool `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		gotStream = body.Stream
		gotAccept = r.Header.Get("Accept")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-stream","status":"completed","output":[]}}`+"\n\n")
	}))
	defer server.Close()

	provider := NewProviderConfig("sample", config.ProviderConfig{
		Type:   config.ProviderTypeResponses,
		APIURL: server.URL + "/v1/responses",
	}, []string{"sample-key"})
	responses, err := NewResponsesProviderWithClient(provider, server.Client(), "")
	if err != nil {
		t.Fatalf("NewResponsesProviderWithClient: %v", err)
	}
	if _, err := responses.CompleteStream(context.Background(), "sample-key", "sample/test-model", "",
		[]message.Message{{Role: message.RoleUser, Content: "sample request"}}, nil, 128, RequestTuning{}, nil); err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if !gotStream || gotAccept != "text/event-stream" {
		t.Fatalf("stream/Accept = %v/%q, want true/text/event-stream", gotStream, gotAccept)
	}
}

func TestResponsesProvider_CodexNonStreamBypassesDefaultWebSocket(t *testing.T) {
	var httpCalls, wsCalls int
	var gotStream bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpCalls++
		defer r.Body.Close()
		bodyBytes, err := readRequestBody(r)
		if err != nil {
			t.Errorf("read request body: %v", err)
			return
		}
		var body struct {
			Stream bool `json:"stream"`
		}
		if err := json.Unmarshal(bodyBytes, &body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		gotStream = body.Stream
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp-codex-json","status":"completed","output":[]}`)
	}))
	defer server.Close()

	provider := NewProviderConfig("codex", config.ProviderConfig{
		Type:   config.ProviderTypeResponses,
		Preset: config.ProviderPresetCodex,
		APIURL: server.URL + "/v1/responses",
		Models: map[string]config.ModelConfig{"sample/test-model": {Stream: new(false)}},
	}, []string{"oauth-key"})
	provider.SetOAuthRefresher(
		config.OpenAIOAuthTokenURL, config.OpenAIOAuthClientID, "", "",
		&config.AuthConfig{}, new(sync.Mutex),
		map[string]OAuthKeySetup{"oauth-key": {CredentialIndex: 0, AccountID: "account-test", Expires: 32503680000000}},
		"",
	)
	if !provider.EffectiveResponsesWebsocket(true) {
		t.Fatal("Codex preset should enable WebSocket by default")
	}
	responses, err := NewResponsesProviderWithClient(provider, server.Client(), "")
	if err != nil {
		t.Fatalf("NewResponsesProviderWithClient: %v", err)
	}
	responses.codexWSCompleteFn = func(context.Context, string, string, string, *responsesRequest, []responsesInputItem, StreamCallback, time.Time, codexWSCompleteOptions) (*message.Response, bool, error) {
		wsCalls++
		return &message.Response{ProviderResponseID: "resp-from-websocket"}, false, nil
	}
	resp, err := responses.CompleteStream(context.Background(), "oauth-key", "sample/test-model", "",
		[]message.Message{{Role: message.RoleUser, Content: "sample request"}}, nil, 128, RequestTuning{}, nil)
	if err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if httpCalls != 1 || wsCalls != 0 || gotStream || responses.LastTransportUsed() != "http" {
		t.Fatalf("HTTP/WS/stream/transport = %d/%d/%v/%q", httpCalls, wsCalls, gotStream, responses.LastTransportUsed())
	}
	if resp.ProviderResponseID != "resp-codex-json" {
		t.Fatalf("response ID = %q, want JSON response ID", resp.ProviderResponseID)
	}
}

func TestResponsesProvider_NonStreamConfigurationKeepsHostedAndNativeStreaming(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tuning RequestTuning
	}{
		{
			name: "hosted",
			tuning: RequestTuning{HostedTool: &HostedToolRequest{
				Name:        "sample_tool",
				Declaration: json.RawMessage(`{"type":"sample_tool"}`),
			}},
		},
		{
			name: "native",
			tuning: RequestTuning{nativeTool: &nativeToolRequest{
				applyDeclaration: func(body []byte) ([]byte, error) { return body, nil },
			}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotStream bool
			var gotAccept string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer r.Body.Close()
				var body struct {
					Stream bool `json:"stream"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode request: %v", err)
				}
				gotStream = body.Stream
				gotAccept = r.Header.Get("Accept")
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-tool-exclusion","status":"completed","output":[]}}`+"\n\n")
			}))
			defer server.Close()

			provider := NewProviderConfig("sample", config.ProviderConfig{
				Type:   config.ProviderTypeResponses,
				APIURL: server.URL + "/v1/responses",
				Models: map[string]config.ModelConfig{"sample/test-model": {Stream: new(false)}},
				Compat: &config.ProviderCompatConfig{RequestOverrides: &config.RequestOverridesConfig{
					Body: map[string]any{"stream": false},
				}},
			}, []string{"sample-key"})
			responses, err := NewResponsesProviderWithClient(provider, server.Client(), "")
			if err != nil {
				t.Fatalf("NewResponsesProviderWithClient: %v", err)
			}
			_, err = responses.CompleteStream(context.Background(), "sample-key", "sample/test-model", "",
				[]message.Message{{Role: message.RoleUser, Content: "sample request"}}, nil, 128, tc.tuning, nil)
			if err != nil {
				t.Fatalf("CompleteStream: %v", err)
			}
			if !gotStream || gotAccept != "text/event-stream" {
				t.Fatalf("stream/Accept = %v/%q, want true/text/event-stream", gotStream, gotAccept)
			}
		})
	}
}

func TestResponsesProvider_NonStreamJSONRefusalOnly(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp-refusal","status":"completed","output":[{"type":"message","content":[{"type":"refusal","refusal":"sample refusal"}]}]}`)
	}))
	defer server.Close()

	provider := NewProviderConfig("sample", config.ProviderConfig{
		Type:   config.ProviderTypeResponses,
		APIURL: server.URL + "/v1/responses",
		Models: map[string]config.ModelConfig{"sample/test-model": {Stream: new(false)}},
	}, []string{"sample-key"})
	responses, err := NewResponsesProviderWithClient(provider, server.Client(), "")
	if err != nil {
		t.Fatalf("NewResponsesProviderWithClient: %v", err)
	}
	resp, err := responses.CompleteStream(context.Background(), "sample-key", "sample/test-model", "",
		[]message.Message{{Role: message.RoleUser, Content: "sample request"}}, nil, 128, RequestTuning{}, nil)
	if err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if resp.Content != "sample refusal" || len(resp.ResponsesOutput) != 1 ||
		resp.ResponsesOutput[0].Content[0].Refusal != "sample refusal" {
		t.Fatalf("refusal response = %+v", resp)
	}
}

func TestResponsesProvider_NonStreamJSONRejectsTrailingDocument(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp-one","status":"completed","output":[]} {"id":"resp-two"}`)
	}))
	defer server.Close()

	provider := NewProviderConfig("sample", config.ProviderConfig{
		Type:   config.ProviderTypeResponses,
		APIURL: server.URL + "/v1/responses",
		Models: map[string]config.ModelConfig{"sample/test-model": {Stream: new(false)}},
	}, []string{"sample-key"})
	responses, err := NewResponsesProviderWithClient(provider, server.Client(), "")
	if err != nil {
		t.Fatalf("NewResponsesProviderWithClient: %v", err)
	}
	_, err = responses.CompleteStream(context.Background(), "sample-key", "sample/test-model", "",
		[]message.Message{{Role: message.RoleUser, Content: "sample request"}}, nil, 128, RequestTuning{}, nil)
	if _, ok := errors.AsType[*json.SyntaxError](err); !ok {
		t.Fatalf("CompleteStream error = %v, want trailing document error", err)
	}
}

func TestResponsesProvider_NonStreamJSONBodyReadIsBounded(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.Copy(w, bytes.NewReader([]byte(`{"id":"resp-large","status":"completed","output":[],"padding":"`+strings.Repeat("x", maxNonStreamResponseBodyBytes)+`"}`)))
	}))
	defer server.Close()

	provider := NewProviderConfig("sample", config.ProviderConfig{
		Type:   config.ProviderTypeResponses,
		APIURL: server.URL + "/v1/responses",
		Models: map[string]config.ModelConfig{"sample/test-model": {Stream: new(false)}},
	}, []string{"sample-key"})
	responses, err := NewResponsesProviderWithClient(provider, server.Client(), "")
	if err != nil {
		t.Fatalf("NewResponsesProviderWithClient: %v", err)
	}
	_, err = responses.CompleteStream(context.Background(), "sample-key", "sample/test-model", "",
		[]message.Message{{Role: message.RoleUser, Content: "sample request"}}, nil, 128, RequestTuning{}, nil)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("CompleteStream error = %v, want response size limit error", err)
	}
}
