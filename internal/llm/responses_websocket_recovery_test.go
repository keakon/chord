package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
)

const testResponsesWSModel = "test-model"
const testResponsesWSReply = "Sample reply."

func responsesWSCompletionWithText(id string) string {
	return fmt.Sprintf(`{"type":"response.completed","response":{"id":%q,"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":%q}]}],"usage":{"input_tokens":5,"output_tokens":2}}}`, id, testResponsesWSReply)
}

func newResponsesWSTestClient(t *testing.T, endpoint string, compat *config.ResponsesCompatConfig, keys ...string) (*Client, *ResponsesProvider) {
	t.Helper()
	cfg := NewProviderConfig("sample", config.ProviderConfig{
		Type:               config.ProviderTypeResponses,
		APIURL:             endpoint,
		ResponsesWebsocket: new(true),
		Compat:             &config.ProviderCompatConfig{Responses: compat},
		Models:             map[string]config.ModelConfig{testResponsesWSModel: {Limit: config.ModelLimit{Context: 8192, Output: 1024}}},
	}, keys)
	impl, err := NewResponsesProvider(cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	c := NewClient(cfg, impl, testResponsesWSModel, 128, "")
	c.SetStreamRetryRounds(1)
	t.Cleanup(c.Close)
	return c, impl
}

func TestResponsesWebSocketDoesNotResubmitUnknownOutcome(t *testing.T) {
	for _, tc := range []struct {
		name   string
		frames []string
	}{
		{name: "disconnect after create before first frame"},
		{name: "unexplained server error", frames: []string{`{"type":"error","status_code":503,"error":{"code":"server_error","message":"upstream unavailable"}}`}},
		{name: "ambiguous retry advice", frames: []string{`{"type":"error","status_code":503,"error":{"code":"server_error","message":"The upstream response was lost. Try again later."}}`}},
		{name: "connection limit after acceptance", frames: []string{
			`{"type":"response.created","response":{"id":"resp-second"}}`,
			`{"type":"error","status":400,"error":{"code":"websocket_connection_limit_reached","message":"connection expired"}}`,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sockets, creates, httpCalls atomic.Int32
			upgrader := websocket.Upgrader{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if !websocket.IsWebSocketUpgrade(req) {
					httpCalls.Add(1)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				conn, err := upgrader.Upgrade(w, req, nil)
				if err != nil {
					return
				}
				sockets.Add(1)
				defer conn.Close()
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				for {
					var body map[string]any
					if conn.ReadJSON(&body) != nil {
						return
					}
					if creates.Add(1) == 1 {
						_ = conn.WriteMessage(websocket.TextMessage, []byte(responsesWSCompletionWithText("resp-first")))
						continue
					}
					if body["previous_response_id"] != "resp-first" {
						t.Errorf("second create previous_response_id = %v, want resp-first", body["previous_response_id"])
					}
					for _, frame := range tc.frames {
						_ = conn.WriteMessage(websocket.TextMessage, []byte(frame))
					}
					return
				}
			}))
			defer server.Close()
			c, impl := newResponsesWSTestClient(t, server.URL+"/v1/responses", &config.ResponsesCompatConfig{WebsocketIncremental: new(true)}, "sample-key-1", "sample-key-2")
			c.SetStreamRetryRounds(2)
			c.SetFallbackModels([]FallbackModel{{ProviderConfig: impl.provider, ProviderImpl: impl, ModelID: "fallback-model", MaxTokens: 128}})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			first := []message.Message{{Role: message.RoleUser, Content: "First turn."}}
			if _, err := c.CompleteStream(ctx, first, nil, nil); err != nil {
				t.Fatalf("first completion: %v", err)
			}
			second := append(first, message.Message{Role: message.RoleAssistant, Content: testResponsesWSReply}, message.Message{Role: message.RoleUser, Content: "Second turn."})
			_, err := c.CompleteStream(ctx, second, nil, nil)
			if _, ok := errors.AsType[*codexWSOutcomeUnknownError](err); !ok {
				t.Fatalf("second completion = %v, want a WebSocket outcome-unknown error", err)
			}
			if sockets.Load() != 1 || creates.Load() != 2 || httpCalls.Load() != 0 {
				t.Fatalf("WS connections/creates/HTTP requests = %d/%d/%d, want 1/2/0", sockets.Load(), creates.Load(), httpCalls.Load())
			}
		})
	}
}

func TestResponsesWebSocketConnectionLimitRecoveryIsBounded(t *testing.T) {
	for _, rejectAgain := range []bool{false, true} {
		t.Run(fmt.Sprintf("reject_again_%t", rejectAgain), func(t *testing.T) {
			var sockets, creates, httpCalls atomic.Int32
			upgrader := websocket.Upgrader{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if !websocket.IsWebSocketUpgrade(req) {
					httpCalls.Add(1)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				conn, err := upgrader.Upgrade(w, req, nil)
				if err != nil {
					return
				}
				sockets.Add(1)
				defer conn.Close()
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				var body map[string]any
				if conn.ReadJSON(&body) != nil {
					return
				}
				if items, ok := body["input"].([]any); !ok || len(items) != 1 || body["previous_response_id"] != nil {
					t.Errorf("create = %v, want one input item and no previous_response_id", body)
				}
				if creates.Add(1) == 1 || rejectAgain {
					_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","status_code":400,"error":{"code":"websocket_connection_limit_reached","message":"connection expired"}}`))
				} else {
					_ = conn.WriteMessage(websocket.TextMessage, []byte(responsesWSCompletionWithText("resp-recovered")))
				}
			}))
			defer server.Close()
			c, _ := newResponsesWSTestClient(t, server.URL+"/v1/responses", nil, "sample-key-1", "sample-key-2")
			c.SetStreamRetryRounds(2)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			resp, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "Hello."}}, nil, nil)
			if rejectAgain {
				if _, ok := errors.AsType[*codexWSRecoveryExhaustedError](err); !ok {
					t.Fatalf("completion = %v, want recovery exhausted", err)
				}
			} else if err != nil || resp.ProviderResponseID != "resp-recovered" {
				t.Fatalf("completion = %+v, %v; want a response on the new connection", resp, err)
			}
			if sockets.Load() != 2 || creates.Load() != 2 || httpCalls.Load() != 0 {
				t.Fatalf("WS connections/creates/HTTP requests = %d/%d/%d, want 2/2/0", sockets.Load(), creates.Load(), httpCalls.Load())
			}
		})
	}
}

func TestResponsesWebSocketContextLengthFailureRemainsFallbackEligible(t *testing.T) {
	var sockets atomic.Int32
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		conn, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		var body map[string]any
		if err := conn.ReadJSON(&body); err != nil {
			t.Error(err)
			return
		}
		switch body["model"] {
		case testResponsesWSModel:
			sockets.Add(1)
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp-rejected"}}`))
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.failed","response":{"status":"failed","error":{"code":"context_length_exceeded","message":"input exceeds context"}}}`))
		case "fallback-model":
			sockets.Add(1)
			_ = conn.WriteMessage(websocket.TextMessage, []byte(responsesWSCompletionWithText("resp-fallback")))
		default:
			t.Errorf("unexpected model: %v", body["model"])
		}
	}))
	defer server.Close()
	c, impl := newResponsesWSTestClient(t, server.URL+"/v1/responses", nil, "sample-key")
	c.SetFallbackModels([]FallbackModel{{ProviderConfig: impl.provider, ProviderImpl: impl, ModelID: "fallback-model", MaxTokens: 128}})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	resp, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "Hello."}}, nil, nil)
	if err != nil || resp.ProviderResponseID != "resp-fallback" {
		t.Fatalf("completion = %+v, %v; want fallback response after context-length rejection", resp, err)
	}
	if sockets.Load() != 2 {
		t.Fatalf("WebSocket requests = %d, want initial and fallback requests", sockets.Load())
	}
}

func TestResponsesWebSocketWireMatchesHTTPWithCustomAuth(t *testing.T) {
	type observedRequest struct {
		header http.Header
		body   map[string]any
	}
	httpRequests, wsRequests := make(chan observedRequest, 1), make(chan observedRequest, 1)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body map[string]any
		if websocket.IsWebSocketUpgrade(req) {
			conn, err := upgrader.Upgrade(w, req, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			if err := conn.ReadJSON(&body); err != nil {
				t.Error(err)
				return
			}
			wsRequests <- observedRequest{req.Header.Clone(), body}
			_ = conn.WriteMessage(websocket.TextMessage, []byte(apiKeyWSCompleted("resp-ws")))
			return
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		httpRequests <- observedRequest{req.Header.Clone(), body}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+apiKeyWSCompleted("resp-http")+"\n\n")
	}))
	defer server.Close()

	for _, enabled := range []bool{false, true} {
		cfg := NewProviderConfig("sample", config.ProviderConfig{
			Type:               config.ProviderTypeResponses,
			APIURL:             server.URL + "/v1/responses",
			AuthScheme:         config.AuthSchemeAPIKey,
			ResponsesWebsocket: new(enabled),
			Compat: &config.ProviderCompatConfig{Responses: &config.ResponsesCompatConfig{
				SendStore: new(false), SendReasoningInclude: new(false), SendMaxOutputTokens: new(true),
			}},
			Models: map[string]config.ModelConfig{testResponsesWSModel: {Limit: config.ModelLimit{Context: 8192, Output: 1024}}},
		}, []string{"sample-key"})
		impl, err := NewResponsesProvider(cfg, "")
		if err != nil {
			t.Fatal(err)
		}
		defer impl.resetCodexWebSocketChain("test_finished")
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		_, err = impl.CompleteStream(ctx, "sample-key", testResponsesWSModel, "system",
			[]message.Message{{Role: message.RoleUser, Content: "Hello."}}, nil, 128, RequestTuning{OpenAI: OpenAITuning{ServiceTier: "flex"}}, nil)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(wsRequests) != 1 || len(httpRequests) != 1 {
		t.Fatalf("WS/HTTP observations = %d/%d, want 1/1", len(wsRequests), len(httpRequests))
	}
	ws, httpReq := <-wsRequests, <-httpRequests
	for _, req := range []observedRequest{ws, httpReq} {
		if req.header.Get("api-key") != "sample-key" || req.header.Get("Authorization") != "" {
			t.Fatalf("unexpected authentication headers: %v", req.header)
		}
		if req.body["max_output_tokens"] != float64(128) || req.body["service_tier"] != "flex" {
			t.Fatalf("wire options = %v/%v, want 128/flex", req.body["max_output_tokens"], req.body["service_tier"])
		}
		for _, field := range []string{"store", "include", "generate", "previous_response_id"} {
			if value, ok := req.body[field]; ok {
				t.Fatalf("unexpected %s in request: %v", field, value)
			}
		}
	}
	if ws.body["type"] != codexWSCreateEvent {
		t.Fatalf("WS event type = %v, want %s", ws.body["type"], codexWSCreateEvent)
	}
	delete(ws.body, "type")
	if !reflect.DeepEqual(ws.body, httpReq.body) {
		t.Fatalf("WS request = %#v, HTTP request = %#v", ws.body, httpReq.body)
	}
}

func TestResponsesWebSocketRebasesAfterProjectedPrefixChange(t *testing.T) {
	server := newCodexWSCaptureServer(t, []string{"resp-1", "resp-2", "resp-3", "resp-4"})
	defer server.Close()
	_, impl := newResponsesWSTestClient(t, server.ResponsesURL(), &config.ResponsesCompatConfig{WebsocketIncremental: new(true)}, "sample-key")

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	first := message.Message{Role: message.RoleUser, Content: "Original context."}
	reduced := message.Message{Role: message.RoleUser, Content: "Shortened context."}
	next := message.Message{Role: message.RoleUser, Content: "Follow-up."}
	inputs := [][]message.Message{{first}, {first, next}, {reduced, next}, {reduced, next, first}}
	for i, messages := range inputs {
		if _, err := impl.CompleteStream(ctx, "sample-key", testResponsesWSModel, "", messages, nil, 128, RequestTuning{}, nil); err != nil {
			t.Fatalf("completion %d: %v", i+1, err)
		}
	}
	requests := server.Requests()
	if len(requests) != len(inputs) || len(server.HandshakeHeaders()) != 1 {
		t.Fatalf("requests/handshakes = %d/%d, want %d/1", len(requests), len(server.HandshakeHeaders()), len(inputs))
	}
	for i, req := range requests {
		if _, ok := req["generate"]; ok {
			t.Fatalf("request %d unexpectedly prewarms an API-key connection", i+1)
		}
	}
	assertCodexWSFullInputWithoutPreviousResponseID(t, requests[0], 1)
	assertCodexWSFullInputWithoutPreviousResponseID(t, requests[2], 2)
	want := []any{
		map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": reduced.Content}}},
		map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": next.Content}}},
	}
	if got := requests[2]["input"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("rebased input = %v, want only the projected messages", got)
	}
	for i, previous := range map[int]string{1: "resp-1", 3: "resp-3"} {
		if items, ok := requests[i]["input"].([]any); !ok || len(items) != 1 || requests[i]["previous_response_id"] != previous {
			t.Fatalf("request %d = %v, want one item continuing %s", i+1, requests[i], previous)
		}
	}
}

func TestResponsesWebSocketRecoversFromExplicitChainRejection(t *testing.T) {
	for _, tc := range []struct {
		name             string
		rejection        string
		wantNextPrevious any
	}{
		{
			name:             "missing response permits future deltas",
			rejection:        `{"type":"error","status_code":503,"error":{"code":"previous_response_not_found","message":"response unavailable"}}`,
			wantNextPrevious: "resp-3",
		},
		{
			name:      "unsupported parameter keeps sending full input",
			rejection: `{"type":"error","status_code":400,"error":{"code":"unsupported_parameter","param":"previous_response_id","message":"not implemented"}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := make(chan map[string]any, 5)
			var creates, sockets, httpCalls atomic.Int32
			upgrader := websocket.Upgrader{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if !websocket.IsWebSocketUpgrade(req) {
					httpCalls.Add(1)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				conn, err := upgrader.Upgrade(w, req, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				sockets.Add(1)
				for {
					var body map[string]any
					if conn.ReadJSON(&body) != nil {
						return
					}
					select {
					case requests <- body:
					default:
						t.Error("unexpected extra create")
						return
					}
					n := creates.Add(1)
					if n == 2 {
						_ = conn.WriteMessage(websocket.TextMessage, []byte(tc.rejection))
						return
					}
					if conn.WriteMessage(websocket.TextMessage, []byte(apiKeyWSCompleted(fmt.Sprintf("resp-%d", n)))) != nil {
						return
					}
				}
			}))
			defer server.Close()
			_, impl := newResponsesWSTestClient(t, server.URL+"/v1/responses", &config.ResponsesCompatConfig{WebsocketIncremental: new(true)}, "sample-key")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var history []message.Message
			for i := range 3 {
				history = append(history, message.Message{Role: message.RoleUser, Content: fmt.Sprintf("Turn %d", i+1)})
				if _, err := impl.CompleteStream(ctx, "sample-key", testResponsesWSModel, "", history, nil, 128, RequestTuning{}, nil); err != nil {
					t.Fatalf("completion %d: %v", i+1, err)
				}
			}
			if len(requests) != 4 || sockets.Load() != 2 || httpCalls.Load() != 0 {
				t.Fatalf("creates/connections/HTTP requests = %d/%d/%d, want 4/2/0", len(requests), sockets.Load(), httpCalls.Load())
			}
			assertCodexWSFullInputWithoutPreviousResponseID(t, <-requests, 1)
			if delta := <-requests; delta["previous_response_id"] != "resp-1" {
				t.Fatalf("incremental request = %v, want continuation from resp-1", delta)
			}
			assertCodexWSFullInputWithoutPreviousResponseID(t, <-requests, 2)
			last := <-requests
			if tc.wantNextPrevious == nil {
				assertCodexWSFullInputWithoutPreviousResponseID(t, last, 3)
			} else if items, ok := last["input"].([]any); !ok || len(items) != 1 || last["previous_response_id"] != tc.wantNextPrevious {
				t.Fatalf("last request = %v, want one item continuing %s", last, tc.wantNextPrevious)
			}
		})
	}
}

func TestResponsesWebSocketMessageLimitFallsBackBeforeSending(t *testing.T) {
	var frames, httpCalls atomic.Int32
	readerDone := make(chan struct{}, 1)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !websocket.IsWebSocketUpgrade(req) {
			httpCalls.Add(1)
			var body map[string]any
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body["type"] != nil || body["previous_response_id"] != nil {
				t.Errorf("HTTP fallback = %v, %v; want an HTTP request with full input", body, err)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: "+responsesWSCompletionWithText("resp-http")+"\n\n")
			return
		}
		conn, err := upgrader.Upgrade(w, req, http.Header{codexWSMaxMessageBytesHeader: {"1"}})
		if err != nil {
			return
		}
		defer func() {
			select {
			case readerDone <- struct{}{}:
			default:
				t.Error("unexpected extra WebSocket handshake")
			}
		}()
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, _, err := conn.ReadMessage(); err == nil {
			frames.Add(1)
		}
	}))
	defer server.Close()
	c, _ := newResponsesWSTestClient(t, server.URL+"/v1/responses", nil, "sample-key")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	resp, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "Hello."}}, nil, nil)
	if err != nil || resp.ProviderResponseID != "resp-http" {
		t.Fatalf("completion = %+v, %v; want HTTP response", resp, err)
	}
	select {
	case <-readerDone:
	case <-ctx.Done():
		t.Fatal("the unused socket was not closed")
	}
	if frames.Load() != 0 || httpCalls.Load() != 1 {
		t.Fatalf("WS frames/HTTP requests = %d/%d, want 0/1", frames.Load(), httpCalls.Load())
	}
}

func TestResponsesWebSocketRecoversFromWarmupFailure(t *testing.T) {
	for _, tc := range []struct {
		name           string
		frame          string
		idleTimeout    bool
		disconnectReal bool
		rejectReal     bool
	}{
		{name: "generate unsupported", frame: `{"type":"error","status_code":400,"error":{"code":"unsupported_parameter","param":"generate","message":"not implemented"}}`},
		{name: "disconnect before first frame"},
		{name: "unexplained server error", frame: `{"type":"error","status_code":503,"error":{"code":"server_error","message":"upstream unavailable"}}`},
		{name: "idle timeout", idleTimeout: true},
		{name: "disconnect after acceptance", frame: `{"type":"response.created","response":{"id":"resp-warmup"}}`},
		{name: "real request outcome remains unknown", disconnectReal: true},
		{name: "real request cannot recover again", rejectReal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sockets, warmups, creates, httpCalls atomic.Int32
			upgrader := websocket.Upgrader{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if !websocket.IsWebSocketUpgrade(req) {
					httpCalls.Add(1)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				conn, err := upgrader.Upgrade(w, req, nil)
				if err != nil {
					return
				}
				n := sockets.Add(1)
				defer conn.Close()
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				var body map[string]any
				if conn.ReadJSON(&body) != nil {
					return
				}
				if n == 1 {
					if body["generate"] != false {
						t.Errorf("warmup = %v, want generate=false", body)
					}
					warmups.Add(1)
					if tc.frame != "" {
						_ = conn.WriteMessage(websocket.TextMessage, []byte(tc.frame))
					}
					if tc.idleTimeout {
						_, _, _ = conn.ReadMessage()
					}
					return
				}
				if body["model"] != testResponsesWSModel || body["generate"] != nil || body["previous_response_id"] != nil {
					t.Errorf("real request = %v, want original model without generate or previous_response_id", body)
				}
				if input, ok := body["input"].([]any); !ok || len(input) != 1 {
					t.Errorf("real input = %v, want one input item", body["input"])
				}
				creates.Add(1)
				if tc.disconnectReal {
					return
				}
				if tc.rejectReal {
					_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","status_code":400,"error":{"code":"websocket_connection_limit_reached","message":"connection expired"}}`))
					return
				}
				_ = conn.WriteMessage(websocket.TextMessage, []byte(responsesWSCompletionWithText("resp-full")))
			}))
			defer server.Close()
			c, impl := newResponsesWSTestClient(t, server.URL+"/v1/responses", &config.ResponsesCompatConfig{WebsocketIncremental: new(true), WebsocketPrewarm: new(true)}, "sample-key-1", "sample-key-2")
			c.SetStreamRetryRounds(2)
			c.SetFallbackModels([]FallbackModel{{ProviderConfig: impl.provider, ProviderImpl: impl, ModelID: "fallback-model", MaxTokens: 128}})
			if tc.idleTimeout {
				impl.provider.streamIdleTimeout = time.Second
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			resp, err := c.CompleteStream(ctx, []message.Message{{Role: message.RoleUser, Content: "Hello."}}, nil, nil)
			switch {
			case tc.disconnectReal:
				if _, ok := errors.AsType[*codexWSOutcomeUnknownError](err); !ok || !IsTerminalResponsesWebSocketError(err) {
					t.Fatalf("completion = %v, want terminal unknown outcome", err)
				}
			case tc.rejectReal:
				if _, ok := errors.AsType[*codexWSRecoveryExhaustedError](err); !ok {
					t.Fatalf("completion = %v, want recovery exhausted", err)
				}
			default:
				if err != nil || resp.ProviderResponseID != "resp-full" {
					t.Fatalf("completion = %+v, %v; want full-input response", resp, err)
				}
			}
			if sockets.Load() != 2 || warmups.Load() != 1 || creates.Load() != 1 || httpCalls.Load() != 0 {
				t.Fatalf("WS connections/warmups/creates/HTTP requests = %d/%d/%d/%d, want 2/1/1/0", sockets.Load(), warmups.Load(), creates.Load(), httpCalls.Load())
			}
		})
	}
}

func TestResponsesWebSocketWarmupRefusalPreservesAPIError(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var sockets atomic.Int32
			upgrader := websocket.Upgrader{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if !websocket.IsWebSocketUpgrade(req) {
					t.Error("unexpected HTTP fallback")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				conn, err := upgrader.Upgrade(w, req, nil)
				if err != nil {
					return
				}
				sockets.Add(1)
				defer conn.Close()
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				var body map[string]any
				if conn.ReadJSON(&body) != nil {
					return
				}
				if body["generate"] != false {
					t.Errorf("warmup = %v, want generate=false", body)
				}
				frame := fmt.Sprintf(`{"type":"error","status_code":%d,"error":{"message":"request rejected"}}`, status)
				_ = conn.WriteMessage(websocket.TextMessage, []byte(frame))
			}))
			defer server.Close()
			_, impl := newResponsesWSTestClient(t, server.URL+"/v1/responses", &config.ResponsesCompatConfig{WebsocketIncremental: new(true), WebsocketPrewarm: new(true)}, "sample-key")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, err := impl.CompleteStream(ctx, "sample-key", testResponsesWSModel, "", []message.Message{{Role: message.RoleUser, Content: "Hello."}}, nil, 128, RequestTuning{}, nil)
			apiErr, ok := errors.AsType[*APIError](err)
			if !ok || apiErr.StatusCode != status || !isCodexWSSessionError(err) || IsTerminalResponsesWebSocketError(err) {
				t.Fatalf("completion = %v, want non-terminal session error with status %d", err, status)
			}
			if sockets.Load() != 1 {
				t.Fatalf("WS connections = %d, want 1", sockets.Load())
			}
		})
	}
}

func TestResponsesWebSocketWarmupCancellationDoesNotRecover(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	requestCtx, cancelRequest := context.WithCancel(ctx)
	defer cancelRequest()
	var sockets atomic.Int32
	readerClosed := make(chan struct{}, 1)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !websocket.IsWebSocketUpgrade(req) {
			t.Error("unexpected HTTP fallback")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		conn, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			return
		}
		n := sockets.Add(1)
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		var body map[string]any
		if conn.ReadJSON(&body) != nil {
			return
		}
		if n != 1 || body["generate"] != false {
			t.Errorf("request %d = %v, want only one warmup", n, body)
			return
		}
		cancelRequest()
		if _, _, err := conn.ReadMessage(); err == nil {
			t.Error("received another request after warmup cancellation")
		}
		readerClosed <- struct{}{}
	}))
	defer server.Close()
	c, impl := newResponsesWSTestClient(t, server.URL+"/v1/responses", &config.ResponsesCompatConfig{WebsocketIncremental: new(true), WebsocketPrewarm: new(true)}, "sample-key-1", "sample-key-2")
	c.SetStreamRetryRounds(2)
	c.SetFallbackModels([]FallbackModel{{ProviderConfig: impl.provider, ProviderImpl: impl, ModelID: "fallback-model", MaxTokens: 128}})
	if _, err := c.CompleteStream(requestCtx, []message.Message{{Role: message.RoleUser, Content: "Hello."}}, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("completion = %v, want cancellation", err)
	}
	select {
	case <-readerClosed:
	case <-ctx.Done():
		t.Fatal("cancelled warmup did not close its connection")
	}
	if sockets.Load() != 1 {
		t.Fatalf("WS connections = %d, want 1", sockets.Load())
	}
}

func TestResponsesWebSocketCancelDiscardsConnection(t *testing.T) {
	var sockets, creates atomic.Int32
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !websocket.IsWebSocketUpgrade(req) {
			t.Error("unexpected HTTP fallback")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		conn, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			return
		}
		n := sockets.Add(1)
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		var body map[string]any
		if conn.ReadJSON(&body) != nil {
			return
		}
		creates.Add(1)
		if n == 1 {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp-cancelled"}}`))
			if _, _, err := conn.ReadMessage(); err == nil {
				t.Error("received another request on the cancelled connection")
			}
			return
		}
		if body["previous_response_id"] != nil {
			t.Errorf("previous_response_id = %v on the new connection", body["previous_response_id"])
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(responsesWSCompletionWithText("resp-next")))
	}))
	defer server.Close()
	c, impl := newResponsesWSTestClient(t, server.URL+"/v1/responses", &config.ResponsesCompatConfig{WebsocketIncremental: new(true)}, "sample-key")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	firstCtx, cancelFirst := context.WithCancel(ctx)
	defer cancelFirst()
	var oldConn *codexWSConnection
	history := []message.Message{{Role: message.RoleUser, Content: "Hello."}}
	_, err := c.CompleteStream(firstCtx, history, nil, func(delta message.StreamDelta) {
		if delta.Status != nil && delta.Status.Type == message.StatusDeltaWaitingToken {
			oldConn = impl.codexWSConn
			cancelFirst()
		}
	})
	if !errors.Is(err, context.Canceled) || oldConn == nil {
		t.Fatalf("completion = %v, want cancellation after receiving a frame", err)
	}
	select {
	case <-oldConn.done:
	case <-ctx.Done():
		t.Fatal("cancelled connection still has a reader")
	}
	resp, err := c.CompleteStream(ctx, history, nil, nil)
	if err != nil || resp.ProviderResponseID != "resp-next" {
		t.Fatalf("next completion = %+v, %v; want a response on the new connection", resp, err)
	}
	if sockets.Load() != 2 || creates.Load() != 2 {
		t.Fatalf("WS connections/creates = %d/%d, want 2/2", sockets.Load(), creates.Load())
	}
}
