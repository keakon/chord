package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
)

func TestResponsesProvider_WebsocketFollowsCodexDefaultOrAPIKeyOptIn(t *testing.T) {
	for _, tc := range []struct {
		name         string
		preset       string
		optIn        *bool
		compat       *config.ResponsesCompatConfig
		official     bool
		wantWS       bool
		wantFullCall bool
		wantPrewarm  bool
	}{
		{name: "api key unset"},
		{name: "api key disabled", optIn: new(false)},
		{name: "api key opted in", optIn: new(true), wantWS: true, wantFullCall: true},
		{name: "official api key opted in", optIn: new(true), official: true, wantWS: true},
		{name: "official api key disables incremental", optIn: new(true), official: true, compat: &config.ResponsesCompatConfig{WebsocketIncremental: new(false)}, wantWS: true, wantFullCall: true},
		{name: "gateway explicitly supports incremental and prewarm", optIn: new(true), compat: &config.ResponsesCompatConfig{WebsocketIncremental: new(true), WebsocketPrewarm: new(true)}, wantWS: true, wantPrewarm: true},
		{name: "codex preset api key unset", preset: config.ProviderPresetCodex},
		{name: "codex preset api key opted in", preset: config.ProviderPresetCodex, optIn: new(true), wantWS: true, wantFullCall: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var httpCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				httpCalls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-http","status":"completed","output":[],"usage":{"input_tokens":5,"output_tokens":2}}}`+"\n\n")
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
			}))
			defer server.Close()

			apiURL := server.URL + "/v1/responses"
			if tc.official {
				apiURL = "https://api.openai.com/v1/responses" // The WebSocket test seam does not dial this URL.
			}
			provider := NewProviderConfig("relay", config.ProviderConfig{
				Type:               config.ProviderTypeResponses,
				Preset:             tc.preset,
				APIURL:             apiURL,
				Compat:             &config.ProviderCompatConfig{Responses: tc.compat},
				ResponsesWebsocket: tc.optIn,
				Models:             map[string]config.ModelConfig{"sample/test-model": {Limit: config.ModelLimit{Context: 8192, Output: 1024}}},
			}, []string{"relay-key"})
			r := &ResponsesProvider{provider: provider, client: server.Client()}
			var wsCalls int
			var gotOpts codexWSCompleteOptions
			r.codexWSCompleteFn = func(_ context.Context, _ string, _ string, _ string, _ *responsesRequest, _ []responsesInputItem, _ StreamCallback, _ time.Time, opts codexWSCompleteOptions) (*message.Response, bool, error) {
				wsCalls++
				gotOpts = opts
				return &message.Response{ProviderResponseID: "resp-ws"}, false, nil
			}

			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			resp, err := r.CompleteStream(ctx, "relay-key", "sample/test-model", "system",
				[]message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, 128, RequestTuning{}, nil)
			if err != nil {
				t.Fatalf("CompleteStream: %v", err)
			}
			wantWSCalls, wantTransport, wantHTTPCalls, wantID := 0, "http", int32(1), "resp-http"
			if tc.wantWS {
				wantWSCalls, wantTransport, wantHTTPCalls, wantID = 1, "websocket", 0, "resp-ws"
			}
			if wsCalls != wantWSCalls || httpCalls.Load() != wantHTTPCalls ||
				r.LastTransportUsed() != wantTransport || resp.ProviderResponseID != wantID {
				t.Fatalf("WS/HTTP calls = %d/%d, transport = %q, response ID = %q; want %d/%d, %q, %q",
					wsCalls, httpCalls.Load(), r.LastTransportUsed(), resp.ProviderResponseID, wantWSCalls, wantHTTPCalls, wantTransport, wantID)
			}
			if gotOpts.FullInput != tc.wantFullCall {
				t.Fatalf("FullInput = %v, want %v", gotOpts.FullInput, tc.wantFullCall)
			}
			if tc.wantWS && gotOpts.SkipPrewarm == tc.wantPrewarm {
				t.Fatalf("SkipPrewarm = %v, want %v", gotOpts.SkipPrewarm, !tc.wantPrewarm)
			}
		})
	}
}

func TestResponsesProvider_CodexOAuthWebsocketKeepsChainedRequests(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	provider, accessToken := newOpenAITestOAuthProvider(t, server.URL+"/v1/responses")
	provider.responsesWebsocket = new(true)
	r := &ResponsesProvider{provider: provider, client: server.Client()}
	var wsCalls int
	var gotOpts codexWSCompleteOptions
	r.codexWSCompleteFn = func(_ context.Context, _ string, _ string, _ string, _ *responsesRequest, _ []responsesInputItem, _ StreamCallback, _ time.Time, opts codexWSCompleteOptions) (*message.Response, bool, error) {
		wsCalls++
		gotOpts = opts
		return &message.Response{ProviderResponseID: "resp-ws"}, false, nil
	}

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if _, err := r.CompleteStream(ctx, accessToken, "sample/test-model", "",
		[]message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, 128, RequestTuning{}, nil); err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if wsCalls != 1 || r.LastTransportUsed() != "websocket" {
		t.Fatalf("WS calls/transport = %d/%q, want 1/websocket", wsCalls, r.LastTransportUsed())
	}
	if gotOpts.FullInput {
		t.Fatal("FullInput = true, want false: Codex OAuth keeps prewarm and incremental chaining")
	}
}

func TestCompleteStreamCodexWebSocketFullInputReusesConnectionWithoutChaining(t *testing.T) {
	srv := newCodexWSCaptureServer(t, []string{"resp-1", "resp-2"})
	defer srv.Close()

	r := &ResponsesProvider{}
	defer r.resetCodexWebSocketChain("test_finished")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	opts := codexWSCompleteOptions{FullInput: true}
	input1 := []responsesInputItem{{Type: "message", Role: "user", Content: "hello"}}
	input2 := []responsesInputItem{
		{Type: "message", Role: "user", Content: "hello"},
		{Type: "message", Role: "user", Content: "follow up"},
	}
	req := testCodexWSResponsesRequest("sample/test-model", input1)
	resp, incremental, err := r.completeStreamCodexWebSocket(ctx, srv.ResponsesURL(), "relay-key", "sample/test-model", req, input1, nil, time.Now(), opts)
	if err != nil {
		t.Fatalf("first completeStreamCodexWebSocket: %v", err)
	}
	conn := r.codexWSConn
	req.Input = input2
	resp2, incremental2, err := r.completeStreamCodexWebSocket(ctx, srv.ResponsesURL(), "relay-key", "sample/test-model", req, input2, nil, time.Now(), opts)
	if err != nil {
		t.Fatalf("second completeStreamCodexWebSocket: %v", err)
	}

	requests := srv.Requests()
	if len(requests) != 2 {
		t.Fatalf("captured %d requests, want 2 with no prewarm", len(requests))
	}
	for i, body := range requests {
		if body["type"] != "response.create" || body["stream"] != true {
			t.Fatalf("request %d type/stream = %v/%v, want response.create/true", i, body["type"], body["stream"])
		}
		if _, ok := body["generate"]; ok {
			t.Fatalf("request %d generate = %v, want absent", i, body["generate"])
		}
	}
	assertCodexWSFullInputWithoutPreviousResponseID(t, requests[0], 1)
	assertCodexWSFullInputWithoutPreviousResponseID(t, requests[1], 2)
	if resp.ProviderResponseID != "resp-1" || resp2.ProviderResponseID != "resp-2" {
		t.Fatalf("response IDs = %q, %q; want resp-1, resp-2", resp.ProviderResponseID, resp2.ProviderResponseID)
	}
	if incremental || incremental2 || r.codexWSConn != conn {
		t.Fatalf("incremental = %v, %v, same connection = %v; want full requests on the reused connection", incremental, incremental2, r.codexWSConn == conn)
	}
}

func TestResponsesProvider_APIKeyWebsocketEndpointOutcomes(t *testing.T) {
	const completed = `{"type":"response.completed","response":{"id":"resp-ws","status":"completed","output":[],"usage":{"input_tokens":5,"output_tokens":2}}}`
	const httpCompleted = `data: {"type":"response.completed","response":{"id":"resp-http","status":"completed","output":[{"type":"message","id":"msg-1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"done"}]}],"usage":{"input_tokens":5,"output_tokens":2}}}` + "\n\n"
	for _, tc := range []struct {
		name            string
		rejectHandshake int
		frames          []string
		wantID          string
		wantContent     string
		wantStatus      int
		wantCode        string
		wantHTTPCalls   int32
		wantTransport   string
	}{
		{
			name: "streams over the established session",
			frames: []string{
				`{"type":"response.output_text.delta","item_id":"msg-1","output_index":0,"content_index":0,"delta":"pong"}`,
				completed,
			},
			wantID:        "resp-ws",
			wantContent:   "pong",
			wantTransport: "websocket",
		},
		{
			name:          "error event is final",
			frames:        []string{`{"type":"error","status":402,"error":{"code":null,"message":"insufficient balance","type":"billing_error"},"sequence_number":0}`},
			wantStatus:    402,
			wantCode:      "billing_error",
			wantTransport: "",
		},
		{
			name:            "unauthorized handshake is final",
			rejectHandshake: http.StatusUnauthorized,
			wantStatus:      401,
			wantTransport:   "",
		},
		{
			name:            "unsupported handshake falls back to http",
			rejectHandshake: http.StatusNotFound,
			wantID:          "resp-http",
			wantContent:     "done",
			wantHTTPCalls:   1,
			wantTransport:   "http",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type probe struct {
				handshake http.Header
				frame     []byte
			}
			var httpCalls atomic.Int32
			probes := make(chan probe, 4)
			upgrader := websocket.Upgrader{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !websocket.IsWebSocketUpgrade(r) {
					httpCalls.Add(1)
					if tc.rejectHandshake == 0 {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = io.WriteString(w, `{"error":{"message":"websocket transport required","type":"invalid_request_error"}}`)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, httpCompleted)
					return
				}
				if tc.rejectHandshake != 0 {
					http.Error(w, "websocket not offered", tc.rejectHandshake)
					return
				}
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				_, frame, err := conn.ReadMessage()
				if err != nil {
					return
				}
				probes <- probe{handshake: r.Header.Clone(), frame: frame}
				for _, frame := range tc.frames {
					if conn.WriteMessage(websocket.TextMessage, []byte(frame)) != nil {
						return
					}
				}
			}))
			defer server.Close()

			provider := NewProviderConfig("relay", config.ProviderConfig{
				Type:               config.ProviderTypeResponses,
				APIURL:             server.URL + "/v1/responses",
				ResponsesWebsocket: new(true),
				Models:             map[string]config.ModelConfig{"sample/test-model": {Limit: config.ModelLimit{Context: 8192, Output: 1024}}},
			}, []string{"relay-key"})
			r, err := NewResponsesProviderWithClient(provider, server.Client(), "")
			if err != nil {
				t.Fatalf("NewResponsesProviderWithClient: %v", err)
			}
			defer r.resetCodexWebSocketChain("test_finished")

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			resp, err := r.CompleteStream(ctx, "relay-key", "sample/test-model", "",
				[]message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, 128, RequestTuning{}, nil)

			if tc.wantStatus != 0 {
				apiErr, ok := errors.AsType[*APIError](err)
				if !ok || apiErr == nil || apiErr.StatusCode != tc.wantStatus || apiErr.Code != tc.wantCode {
					t.Fatalf("CompleteStream error = %v; want API error %d with code %q", err, tc.wantStatus, tc.wantCode)
				}
			} else if err != nil {
				t.Fatalf("CompleteStream: %v", err)
			}
			if httpCalls.Load() != tc.wantHTTPCalls || r.LastTransportUsed() != tc.wantTransport {
				t.Fatalf("HTTP calls/transport = %d/%q, want %d/%q", httpCalls.Load(), r.LastTransportUsed(), tc.wantHTTPCalls, tc.wantTransport)
			}
			if tc.wantID != "" && (resp == nil || resp.ProviderResponseID != tc.wantID || resp.Content != tc.wantContent) {
				t.Fatalf("response = %+v, want ID %q with content %q", resp, tc.wantID, tc.wantContent)
			}
			if tc.rejectHandshake != 0 {
				return
			}
			got := <-probes
			if got.handshake.Get("Authorization") != "Bearer relay-key" || got.handshake.Get(headerOpenAIBeta) != codexResponsesWebsocketsBeta {
				t.Fatalf("handshake Authorization/OpenAI-Beta = %q/%q", got.handshake.Get("Authorization"), got.handshake.Get(headerOpenAIBeta))
			}
			var body map[string]any
			if err := json.Unmarshal(got.frame, &body); err != nil {
				t.Fatalf("decode WebSocket request: %v", err)
			}
			if body["type"] != "response.create" || body["stream"] != true {
				t.Fatalf("WebSocket request type/stream = %v/%v, want response.create/true", body["type"], body["stream"])
			}
			if _, ok := body["generate"]; ok {
				t.Fatalf("WebSocket request generate = %v, want absent", body["generate"])
			}
			assertCodexWSFullInputWithoutPreviousResponseID(t, body, 1)
			if tc.wantStatus != 0 && !isCodexWSSessionError(err) {
				t.Fatalf("CompleteStream error = %v, want a session error", err)
			}
		})
	}
}

func TestResponsesWebSocketReconnectsAfterObservedIdleClose(t *testing.T) {
	for _, fullInput := range []bool{true, false} {
		t.Run(fmt.Sprintf("full_input_%t", fullInput), func(t *testing.T) {
			var conns atomic.Int32
			requests := make(chan map[string]any, 4)
			pong := make(chan string, 1)
			upgrader := websocket.Upgrader{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				n := conns.Add(1)
				_, raw, err := conn.ReadMessage()
				if err != nil {
					return
				}
				requests <- decodeAPIKeyWSRequest(t, raw)
				if conn.WriteMessage(websocket.TextMessage, []byte(apiKeyWSCompleted(fmt.Sprintf("resp-%d", n)))) != nil || n != 1 {
					return
				}
				conn.SetPongHandler(func(data string) error {
					pong <- data
					return conn.UnderlyingConn().Close()
				})
				_ = conn.WriteControl(websocket.PingMessage, []byte("idle"), time.Now().Add(time.Second))
				_, _, _ = conn.ReadMessage()
			}))
			defer srv.Close()

			r := &ResponsesProvider{}
			defer r.resetCodexWebSocketChain("test_finished")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			input := []responsesInputItem{{Type: "message", Role: "user", Content: "hello"}}
			var connecting int
			cb := func(d message.StreamDelta) {
				if d.Status != nil && d.Status.Type == message.StatusDeltaConnecting {
					connecting++
				}
			}
			opts := codexWSCompleteOptions{SkipPrewarm: true, FullInput: fullInput}
			if _, _, err := r.completeStreamCodexWebSocket(ctx, srv.URL+"/v1/responses", "relay-key", "sample/test-model",
				testCodexWSResponsesRequest("sample/test-model", input), input, cb, time.Now(), opts); err != nil {
				t.Fatalf("first completeStreamCodexWebSocket: %v", err)
			}
			select {
			case data := <-pong:
				if data != "idle" {
					t.Fatalf("pong = %q, want idle", data)
				}
			case <-ctx.Done():
				t.Fatal("no pong on the idle connection")
			}
			select {
			case <-r.codexWSConn.done:
			case <-ctx.Done():
				t.Fatal("read loop did not observe the idle close")
			}
			resp, incremental, err := r.completeStreamCodexWebSocket(ctx, srv.URL+"/v1/responses", "relay-key", "sample/test-model",
				testCodexWSResponsesRequest("sample/test-model", input), input, cb, time.Now(), opts)
			if err != nil {
				t.Fatalf("second completeStreamCodexWebSocket: %v", err)
			}
			if resp.ProviderResponseID != "resp-2" || incremental || conns.Load() != 2 {
				t.Fatalf("response = %q, incremental = %v, connections = %d; want a full request on a new connection", resp.ProviderResponseID, incremental, conns.Load())
			}
			if connecting != 2 {
				t.Fatalf("connecting statuses = %d, want 2: one per dial", connecting)
			}
			if len(requests) != 2 {
				t.Fatalf("captured %d requests, want one per completion", len(requests))
			}
			for range 2 {
				assertCodexWSFullInputWithoutPreviousResponseID(t, <-requests, 1)
			}
		})
	}
}

func apiKeyWSCompleted(id string) string {
	return fmt.Sprintf(`{"type":"response.completed","response":{"id":%q,"status":"completed","output":[],"usage":{"input_tokens":5,"output_tokens":2}}}`, id)
}

func decodeAPIKeyWSRequest(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Errorf("decode WebSocket request: %v", err)
	}
	return body
}
