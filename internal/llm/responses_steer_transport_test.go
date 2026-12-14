package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
)

func TestResponsesSteerTransportCreatesDedicatedConnection(t *testing.T) {
	type requestCapture struct {
		Headers http.Header
		Body    map[string]any
	}
	captured := make(chan requestCapture, 1)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, payload, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var body map[string]any
		if err := json.Unmarshal(payload, &body); err != nil {
			return
		}
		captured <- requestCapture{Headers: r.Header.Clone(), Body: body}
		_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp-1", "status": "in_progress"}})
		_ = conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": "resp-1", "status": "completed",
				"output": []any{map[string]any{
					"id": "msg-1", "type": "message", "role": "assistant",
					"content": []any{map[string]any{"type": "output_text", "text": "Ready"}},
				}},
				"usage": map[string]any{"input_tokens": 5, "output_tokens": 2},
			},
		})
	}))
	defer server.Close()

	provider := newResponsesSteerTestProvider(t, server.URL+"/v1/responses")
	r := &ResponsesProvider{provider: provider, client: server.Client(), dialProxyURL: "direct"}
	session := NewResponsesSteerSession(t.Context())
	defer session.Close()

	resp, err := r.CompleteStream(t.Context(), "relay-key", "sample/test-model", "system",
		[]message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, 128,
		RequestTuning{ResponsesSteer: session}, nil)
	if err != nil {
		t.Fatalf("CompleteStream: %v", err)
	}
	if resp.ProviderResponseID != "resp-1" || resp.Content != "Ready" || r.LastTransportUsed() != "websocket" {
		t.Fatalf("response/transport = %+v/%q", resp, r.LastTransportUsed())
	}
	got := <-captured
	if got.Headers.Get("Authorization") != "Bearer relay-key" || got.Headers.Get(headerOpenAIBeta) != responsesWebsocketsBeta {
		t.Fatalf("WebSocket auth/beta headers = %q/%q", got.Headers.Get("Authorization"), got.Headers.Get(headerOpenAIBeta))
	}
	if got.Body["type"] != "response.create" {
		t.Fatalf("create type = %v", got.Body["type"])
	}
	for _, field := range []string{"stream", "background", "previous_response_id"} {
		if _, ok := got.Body[field]; ok {
			t.Fatalf("create payload includes %q: %#v", field, got.Body)
		}
	}
}

func TestResponsesSteerTransportWritesSteerWhileResponseActive(t *testing.T) {
	type wireFrame struct {
		Type string `json:"type"`
		Body map[string]any
	}
	frames := make(chan wireFrame, 2)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, createPayload, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var createBody map[string]any
		_ = json.Unmarshal(createPayload, &createBody)
		frames <- wireFrame{Type: "create", Body: createBody}
		_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp-active", "status": "in_progress"}})
		_, steerPayload, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var steerBody map[string]any
		_ = json.Unmarshal(steerPayload, &steerBody)
		frames <- wireFrame{Type: "steer", Body: steerBody}
		_ = conn.WriteJSON(map[string]any{
			"type": "response.incomplete",
			"response": map[string]any{
				"id": "resp-active", "status": "incomplete",
				"incomplete_details": map[string]any{"reason": "steered"},
				"output":             []any{},
			},
		})
	}))
	defer server.Close()

	provider := newResponsesSteerTestProvider(t, server.URL+"/v1/responses")
	r := &ResponsesProvider{provider: provider, client: server.Client(), dialProxyURL: "direct"}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	session := NewResponsesSteerSession(ctx)
	defer session.Close()

	responseCh := make(chan *message.Response, 1)
	errorCh := make(chan error, 1)
	go func() {
		resp, err := r.CompleteStream(ctx, "relay-key", "sample/test-model", "system",
			[]message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, 128,
			RequestTuning{ResponsesSteer: session}, nil)
		if err != nil {
			errorCh <- err
			return
		}
		responseCh <- resp
	}()
	parentID, err := session.WaitForActiveResponse(ctx)
	if err != nil {
		t.Fatalf("WaitForActiveResponse: %v", err)
	}
	if submitErr := session.SubmitSteer(ResponsesSteerSubmission{OperationID: "operation-1", ParentResponseID: parentID, Input: "be concise"}); submitErr != nil {
		t.Fatalf("SubmitSteer: %v", submitErr)
	}
	waitForContinuation := make(chan error, 1)
	go func() {
		_, waitErr := session.WaitForSteerContinuation(ctx, parentID)
		waitForContinuation <- waitErr
	}()
	select {
	case err := <-errorCh:
		t.Fatalf("CompleteStream: %v", err)
	case resp := <-responseCh:
		if resp.ProviderResponseID != "resp-active" || resp.StopReason != responsesStopReasonSteered {
			t.Fatalf("response id/stop reason = %q/%q", resp.ProviderResponseID, resp.StopReason)
		}
	case <-ctx.Done():
		t.Fatalf("CompleteStream timed out: %v", ctx.Err())
	}
	create := <-frames
	steer := <-frames
	if create.Type != "create" || steer.Type != "steer" {
		t.Fatalf("wire frames = %q, %q", create.Type, steer.Type)
	}
	if steer.Body["type"] != "response.steer" || steer.Body["previous_response_id"] != "resp-active" || steer.Body["input"] != "be concise" {
		t.Fatalf("steer frame = %#v", steer.Body)
	}
	if _, ok := steer.Body["stream_id"]; ok {
		t.Fatalf("steer frame unexpectedly has stream_id: %#v", steer.Body)
	}
}

func TestResponsesSteerTransportConsumesAutomaticSuccessorWithoutCreate(t *testing.T) {
	frames := make(chan []byte, 3)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, frame, readErr := conn.ReadMessage()
		if readErr != nil {
			return
		}
		frames <- frame
		_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp-1", "status": "in_progress"}})
		_, frame, readErr = conn.ReadMessage()
		if readErr != nil {
			return
		}
		frames <- frame
		_ = conn.WriteJSON(map[string]any{
			"type":  "response.steer.accepted",
			"steer": map[string]any{"id": "steer-1", "previous_response_id": "resp-1"},
		})
		_ = conn.WriteJSON(map[string]any{
			"type":     "response.incomplete",
			"response": map[string]any{"id": "resp-1", "status": "incomplete", "incomplete_details": map[string]any{"reason": "steered"}, "output": []any{}},
		})
		_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp-2", "status": "in_progress"}})
		_ = conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": "resp-2", "status": "completed",
				"output": []any{map[string]any{
					"id": "msg-2", "type": "message", "role": "assistant",
					"content": []any{map[string]any{"type": "output_text", "text": "Steer applied"}},
				}},
			},
		})
		_, frame, err = conn.ReadMessage()
		if err != nil {
			return
		}
		frames <- frame
	}))
	defer server.Close()

	provider := newResponsesSteerTestProvider(t, server.URL+"/v1/responses")
	r := &ResponsesProvider{provider: provider, client: server.Client(), dialProxyURL: "direct"}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	session := NewResponsesSteerSession(ctx)
	defer session.Close()
	stateEvents := make(chan ResponsesSteerEvent, 3)
	session.SetEventHandler(func(event ResponsesSteerEvent) error {
		stateEvents <- event
		return nil
	})

	messages := []message.Message{{Role: message.RoleUser, Content: "hello"}}
	firstCh := make(chan *message.Response, 1)
	errCh := make(chan error, 1)
	go func() {
		first, callErr := r.CompleteStream(ctx, "relay-key", "sample/test-model", "system", messages, nil, 128, RequestTuning{ResponsesSteer: session}, nil)
		if callErr != nil {
			errCh <- callErr
			return
		}
		firstCh <- first
	}()
	parentID, err := session.WaitForActiveResponse(ctx)
	if err != nil {
		t.Fatalf("WaitForActiveResponse: %v", err)
	}
	if submitErr := session.SubmitSteer(ResponsesSteerSubmission{OperationID: "operation-1", ParentResponseID: parentID, Input: "be concise"}); submitErr != nil {
		t.Fatalf("SubmitSteer: %v", submitErr)
	}
	var first *message.Response
	select {
	case first = <-firstCh:
	case callErr := <-errCh:
		t.Fatalf("first CompleteStream: %v", callErr)
	case <-ctx.Done():
		t.Fatalf("first CompleteStream timed out: %v", ctx.Err())
	}
	if first.ProviderResponseID != "resp-1" || first.StopReason != responsesStopReasonSteered {
		t.Fatalf("first response id/stop reason = %q/%q", first.ProviderResponseID, first.StopReason)
	}
	second, err := r.CompleteStream(ctx, "relay-key", "sample/test-model", "system", messages, nil, 128, RequestTuning{ResponsesSteer: session}, nil)
	if err != nil {
		t.Fatalf("successor CompleteStream: %v", err)
	}
	if second.ProviderResponseID != "resp-2" || second.Content != "Steer applied" {
		t.Fatalf("successor response = %+v", second)
	}
	wantStates := []string{responsesSteerStateWritten, responsesSteerStateAccepted, responsesSteerStateApplied}
	for _, want := range wantStates {
		select {
		case event := <-stateEvents:
			if event.State != want {
				t.Fatalf("steer state = %q, want %q", event.State, want)
			}
			if event.State == responsesSteerStateApplied &&
				(event.SuccessorResponseID != "resp-2" || event.Input != "be concise" || event.OperationID != "operation-1") {
				t.Fatalf("applied steer event = %+v", event)
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for steer state %q: %v", want, ctx.Err())
		}
	}
	if session.HasPendingSteer() {
		t.Fatal("steer remained pending after successor completed")
	}
	create := <-frames
	steer := <-frames
	var createEvent, steerEvent map[string]any
	if err := json.Unmarshal(create, &createEvent); err != nil {
		t.Fatalf("decode create frame: %v", err)
	}
	if err := json.Unmarshal(steer, &steerEvent); err != nil {
		t.Fatalf("decode steer frame: %v", err)
	}
	if createEvent["type"] != "response.create" || steerEvent["type"] != "response.steer" {
		t.Fatalf("wire frames = %v, %v", createEvent["type"], steerEvent["type"])
	}
	select {
	case frame := <-frames:
		t.Fatalf("automatic successor was preceded by an unexpected WebSocket write: %s", frame)
	case <-time.After(50 * time.Millisecond):
	}
}

func newResponsesSteerTestProvider(t *testing.T, apiURL string) *ProviderConfig {
	t.Helper()
	p := NewProviderConfig("responses-steer-test", config.ProviderConfig{
		Type:               config.ProviderTypeResponses,
		APIURL:             apiURL,
		ResponsesWebsocket: new(true),
		ResponsesSteer:     &config.ResponsesSteerBinding{Project: "sample", CredentialRef: "fixture"},
		Models: map[string]config.ModelConfig{
			"sample/test-model": {Limit: config.ModelLimit{Context: 8192, Output: 1024}},
		},
	}, []string{"relay-key"})
	now := time.Now()
	p.steerEvidence = []responsesSteerEvidence{{
		endpoint: apiURL, model: "sample/test-model", project: "sample", credentialRef: "fixture",
		credentialID: responsesSteerCredentialID("relay-key"), singleAgent: true,
		source: "mock", verified: now, expires: now.Add(time.Hour),
	}}
	return p
}

func TestResponsesSteerTransportRequiresExplicitWebsocketOptIn(t *testing.T) {
	provider := newResponsesSteerTestProvider(t, "https://example.invalid/v1/responses")
	provider.responsesWebsocket = new(false)
	r := &ResponsesProvider{provider: provider, client: http.DefaultClient}
	r.responsesSteerConnectFn = func(context.Context, string, string, string, *ResponsesSteerSession) error {
		t.Fatal("Responses WebSocket was opened without explicit opt-in")
		return nil
	}
	session := NewResponsesSteerSession(t.Context())
	defer session.Close()

	_, err := r.CompleteStream(t.Context(), "relay-key", "sample/test-model", "system",
		[]message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, 128,
		RequestTuning{ResponsesSteer: session}, nil)
	if err == nil {
		t.Fatal("CompleteStream succeeded without explicit WebSocket opt-in")
	}
}

func TestResponsesSteerTransportSeparatesOutOfOrderSuccessor(t *testing.T) {
	frames := make(chan []byte, 2)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp-1", "status": "in_progress"}})
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{
			"type":  "response.steer.accepted",
			"steer": map[string]any{"id": "steer-1", "previous_response_id": "resp-1"},
		})
		_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp-2", "status": "in_progress"}})
		_ = conn.WriteJSON(map[string]any{
			"type": "response.output_text.delta", "response_id": "resp-2",
			"item_id": "msg-2", "output_index": 0, "content_index": 0, "delta": "R1",
		})
		_ = conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": "resp-2", "status": "completed", "output": []any{map[string]any{
					"id": "msg-2", "type": "message", "role": "assistant",
					"content": []any{map[string]any{"type": "output_text", "text": "R1"}},
				}},
				"usage": map[string]any{"input_tokens": 9, "output_tokens": 3},
			},
		})
		_ = conn.WriteJSON(map[string]any{
			"type": "response.incomplete",
			"response": map[string]any{
				"id": "resp-1", "status": "incomplete",
				"incomplete_details": map[string]any{"reason": "steered"},
				"output":             []any{},
				"usage":              map[string]any{"input_tokens": 4, "output_tokens": 1},
			},
		})
		frames <- []byte("closed")
	}))
	defer server.Close()

	provider := newResponsesSteerTestProvider(t, server.URL+"/v1/responses")
	r := &ResponsesProvider{provider: provider, client: server.Client(), dialProxyURL: "direct"}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	session := NewResponsesSteerSession(ctx)
	defer session.Close()

	firstCh := make(chan *message.Response, 1)
	errCh := make(chan error, 1)
	go func() {
		first, callErr := r.CompleteStream(ctx, "relay-key", "sample/test-model", "system",
			[]message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, 128,
			RequestTuning{ResponsesSteer: session}, nil)
		if callErr != nil {
			errCh <- callErr
			return
		}
		firstCh <- first
	}()
	parentID, err := session.WaitForActiveResponse(ctx)
	if err != nil {
		t.Fatalf("WaitForActiveResponse: %v", err)
	}
	if submitErr := session.SubmitSteer(ResponsesSteerSubmission{OperationID: "operation-1", ParentResponseID: parentID, Input: "be concise"}); submitErr != nil {
		t.Fatalf("SubmitSteer: %v", submitErr)
	}
	var first *message.Response
	select {
	case first = <-firstCh:
	case callErr := <-errCh:
		t.Fatalf("R0 CompleteStream: %v", callErr)
	case <-ctx.Done():
		t.Fatalf("R0 CompleteStream timed out: %v", ctx.Err())
	}
	if first.ProviderResponseID != "resp-1" || first.Content != "" || first.Usage.InputTokens != 4 || first.Usage.OutputTokens != 1 {
		t.Fatalf("R0 response mixed with successor: %+v", first)
	}
	if !session.HasPendingSteer() {
		t.Fatal("parent settlement would go idle before consuming the buffered successor")
	}
	second, err := r.CompleteStream(ctx, "relay-key", "sample/test-model", "system",
		[]message.Message{{Role: message.RoleUser, Content: "hello"}}, nil, 128,
		RequestTuning{ResponsesSteer: session}, nil)
	if err != nil {
		t.Fatalf("R1 CompleteStream: %v", err)
	}
	if second.ProviderResponseID != "resp-2" || second.Content != "R1" ||
		second.Usage.InputTokens != 9 || second.Usage.OutputTokens != 3 {
		t.Fatalf("R1 response mixed with parent: %+v", second)
	}
	select {
	case frame := <-frames:
		if string(frame) != "closed" {
			t.Fatalf("unexpected WebSocket write: %s", frame)
		}
	case <-ctx.Done():
		t.Fatalf("server did not close: %v", ctx.Err())
	}
}

func TestResponsesSteerToolContinuationSendsOnlyRequiredDurableInputs(t *testing.T) {
	for _, timing := range []string{"before", "omitted", "late"} {
		t.Run(timing, func(t *testing.T) { testResponsesSteerToolContinuation(t, timing) })
	}
}

func TestResponsesSteerFailedParentCanSendNextQueuedSteer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	frames := make(chan map[string]any, 2)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, payload, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var event map[string]any
			if json.Unmarshal(payload, &event) != nil {
				return
			}
			select {
			case frames <- event:
			default:
				return
			}
		}
	}))
	defer server.Close()
	session := NewResponsesSteerSession(ctx)
	defer session.Close()
	provider := newResponsesSteerTestProvider(t, server.URL+"/v1/responses")
	r := &ResponsesProvider{provider: provider, client: server.Client(), dialProxyURL: "direct"}
	if err := r.connectResponsesSteer(ctx, server.URL+"/v1/responses", "relay-key", "sample/test-model", session); err != nil {
		t.Fatalf("connect Responses steer: %v", err)
	}
	session.mu.Lock()
	session.createStarted = true
	session.activeResponseID = "resp-parent"
	session.outstandingParentID = "resp-parent"
	session.steerOperationID = "operation-1"
	session.steerRequestID = "request-1"
	session.steerParentID = "resp-parent"
	session.steerID = "steer-1"
	session.steerInput = "first steer"
	session.steerAccepted = true
	session.steerState = responsesSteerStateAccepted
	session.mu.Unlock()
	events := make(chan ResponsesSteerEvent, 2)
	session.SetEventHandler(func(event ResponsesSteerEvent) error {
		events <- event
		return nil
	})
	failed := json.RawMessage(`{"type":"response.steer.failed","steer":{"id":"steer-1","previous_response_id":"resp-parent"},"error":{"code":"response_not_active"}}`)
	if err := session.noteEvent("response.steer.failed", failed); err != nil {
		t.Fatalf("note failed event: %v", err)
	}
	if event := <-events; event.State != responsesSteerStateFailed || event.ParentResponseID != "resp-parent" {
		t.Fatalf("failed event = %+v", event)
	}
	if err := session.SubmitSteer(ResponsesSteerSubmission{
		OperationID: "operation-2", RequestID: "request-2", ParentResponseID: "resp-parent", Input: "second steer",
	}); err != nil {
		t.Fatalf("submit steer after parent failure: %v", err)
	}
	select {
	case event := <-events:
		if event.State != responsesSteerStateWritten || event.OperationID != "operation-2" {
			t.Fatalf("second steer event = %+v", event)
		}
	case <-ctx.Done():
		t.Fatalf("second steer event timed out: %v", ctx.Err())
	}
	select {
	case frame := <-frames:
		if frame["type"] != "response.steer" || frame["input"] != "second steer" ||
			frame["previous_response_id"] != "resp-parent" {
			t.Fatalf("second steer wire frame = %+v", frame)
		}
	case <-ctx.Done():
		t.Fatalf("second steer frame timed out: %v", ctx.Err())
	}
}

func TestResponsesSteerUnidentifiedFailureKeepsNextOperationNotSent(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session := NewResponsesSteerSession(ctx)
	defer session.Close()
	events := make(chan ResponsesSteerEvent, 2)
	session.SetEventHandler(func(event ResponsesSteerEvent) error {
		events <- event
		return nil
	})
	session.mu.Lock()
	session.createStarted = true
	session.activeResponseID = "resp-parent"
	session.outstandingParentID = "resp-parent"
	session.steerOperationID = "operation-1"
	session.steerRequestID = "request-1"
	session.steerParentID = "resp-parent"
	session.steerInput = "first steer"
	session.steerAccepted = true
	session.steerState = responsesSteerStateAccepted
	session.mu.Unlock()

	failed := json.RawMessage(`{"type":"response.steer.failed","steer":{"previous_response_id":"resp-parent"},"error":{"code":"response_not_active"}}`)
	if err := session.noteEvent("response.steer.failed", failed); err != nil {
		t.Fatalf("note unidentified failed event: %v", err)
	}
	if event := <-events; event.State != responsesSteerStateFailed || event.OperationID != "operation-1" {
		t.Fatalf("failed event = %+v", event)
	}
	err := session.SubmitSteer(ResponsesSteerSubmission{
		OperationID: "operation-2", RequestID: "request-2", ParentResponseID: "resp-parent", Input: "second steer",
	})
	if err == nil {
		t.Fatal("submitted another steer after an unidentifiable failure")
	}
	if _, unknown := errors.AsType[*ResponsesSteerOutcomeUnknownError](err); unknown {
		t.Fatalf("unwritten operation was classified as outcome-unknown: %v", err)
	}
	if session.WriteAttempted() {
		t.Fatal("refused operation unexpectedly attempted a WebSocket write")
	}
	if session.HasPendingSteer() {
		t.Fatal("refused operation left a steer pending")
	}
}

func TestResponsesSteerDelayedFailedReceiptDoesNotMisattributeNextOperation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session := NewResponsesSteerSession(ctx)
	defer session.Close()
	session.SetEventHandler(func(ResponsesSteerEvent) error { return nil })
	session.mu.Lock()
	session.createStarted = true
	session.activeResponseID = "resp-parent"
	session.steerState = responsesSteerStateFailed
	session.lastResolvedSteerParent = "resp-parent"
	session.lastResolvedSteerID = "steer-1"
	session.lastResolvedSteerState = responsesSteerStateFailed
	session.lastResolvedSteerError = "response_not_active"
	session.outstandingParentID = "resp-parent"
	session.steerOperationID = "operation-2"
	session.steerRequestID = "request-2"
	session.steerParentID = "resp-parent"
	session.steerID = "steer-2"
	session.steerInput = "second steer"
	session.steerAccepted = true
	session.steerState = responsesSteerStateAccepted
	session.mu.Unlock()
	session.SetEventHandler(func(event ResponsesSteerEvent) error {
		if event.OperationID == "operation-2" && event.State != responsesSteerStateUnknown {
			t.Errorf("old receipt was attributed as a known outcome: %+v", event)
		}
		return nil
	})
	delayed := json.RawMessage(`{"type":"response.steer.failed","steer":{"id":"steer-1","previous_response_id":"resp-parent"},"error":{"code":"response_not_active"}}`)
	if err := session.noteEvent("response.steer.failed", delayed); err != nil {
		t.Fatalf("reconcile delayed failed event: %v", err)
	}
	session.mu.Lock()
	operationID := session.steerOperationID
	session.mu.Unlock()
	if operationID != "operation-2" {
		t.Fatalf("outstanding operation = %q, want operation-2", operationID)
	}
	ambiguous := json.RawMessage(`{"type":"response.steer.failed","error":{"code":"response_not_active"}}`)
	if err := session.noteEvent("response.steer.failed", ambiguous); err != nil {
		t.Fatalf("note ambiguous failed event: %v", err)
	}
	session.mu.Lock()
	state := session.steerState
	operationID = session.steerOperationID
	session.mu.Unlock()
	if state != responsesSteerStateUnknown || operationID != "operation-2" {
		t.Fatalf("ambiguous failure state = %q, operation = %q", state, operationID)
	}
}

func TestResponsesSteerConnectionExpirySettlesUnknownAndCloses(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, _, _ = conn.ReadMessage()
		<-ctx.Done()
	}))
	defer server.Close()
	session := NewResponsesSteerSession(ctx)
	defer session.Close()
	session.connectionLifetime = time.Millisecond
	provider := newResponsesSteerTestProvider(t, server.URL+"/v1/responses")
	r := &ResponsesProvider{provider: provider, client: server.Client(), dialProxyURL: "direct"}
	if err := r.connectResponsesSteer(ctx, server.URL+"/v1/responses", "relay-key", "sample/test-model", session); err != nil {
		t.Fatalf("connect Responses steer: %v", err)
	}
	session.SetEventHandler(func(event ResponsesSteerEvent) error {
		if event.State != responsesSteerStateUnknown || event.ErrorCode != "connection_expired" {
			t.Errorf("expiry event = %+v", event)
		}
		return nil
	})
	session.mu.Lock()
	session.outstandingParentID = "resp-parent"
	session.steerOperationID = "operation-1"
	session.steerRequestID = "request-1"
	session.steerParentID = "resp-parent"
	session.steerInput = "input"
	session.steerAccepted = true
	session.steerState = responsesSteerStateAccepted
	conn := session.conn
	connectedAt := time.Now().Add(-time.Second)
	session.connectedAt = connectedAt
	session.mu.Unlock()

	expired := make(chan struct{})
	go func() {
		session.expireAtLifetime(conn, connectedAt)
		close(expired)
	}()
	select {
	case <-expired:
	case <-ctx.Done():
		t.Fatalf("connection expiry timed out: %v", ctx.Err())
	}
	session.mu.Lock()
	connected := session.conn != nil
	state := session.steerState
	session.mu.Unlock()
	if connected || state != responsesSteerStateUnknown {
		t.Fatalf("expired connection = %t, steer state = %q", connected, state)
	}
	select {
	case <-session.readerDone:
	case <-ctx.Done():
		t.Fatalf("reader did not stop on expiry: %v", ctx.Err())
	}
}

func TestResponsesSteerCloseWaitsForReaderHandler(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	handlerCtx, releaseHandler := context.WithCancel(ctx)
	handlerStarted := make(chan struct{})
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if err := conn.WriteJSON(map[string]any{
			"type": "response.created", "response": map[string]any{"id": "response-1"},
		}); err != nil {
			return
		}
		_, _, _ = conn.ReadMessage()
	}))
	defer server.Close()

	session := NewResponsesSteerSession(ctx)
	defer session.Close()
	defer releaseHandler()
	session.SetOperationHandler(func(ResponsesSteerEvent) error {
		close(handlerStarted)
		<-handlerCtx.Done()
		return nil
	})
	session.mu.Lock()
	session.createOperationID = "create-1"
	session.mu.Unlock()
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("connect test WebSocket: %v", err)
	}
	if err := session.attach(conn); err != nil {
		_ = conn.Close()
		t.Fatalf("attach test WebSocket: %v", err)
	}
	select {
	case <-handlerStarted:
	case <-ctx.Done():
		t.Fatalf("reader handler did not start: %v", ctx.Err())
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- session.Close() }()
	select {
	case <-session.ctx.Done():
	case <-ctx.Done():
		t.Fatal("Close did not cancel the session")
	}
	select {
	case err := <-closeDone:
		t.Fatalf("Close returned before the reader handler completed: %v", err)
	default:
	}
	releaseHandler()
	select {
	case <-closeDone:
	case <-ctx.Done():
		t.Fatalf("Close did not join the reader: %v", ctx.Err())
	}
	select {
	case <-session.readerDone:
	default:
		t.Fatal("Close returned before readerDone")
	}
}

func TestResponsesSteerCloseJoinsReaderAfterConnectionExpiry(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	handlerCtx, releaseHandler := context.WithCancel(ctx)
	handlerStarted := make(chan struct{})
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if err := conn.WriteJSON(map[string]any{
			"type": "response.created", "response": map[string]any{"id": "response-1"},
		}); err != nil {
			return
		}
		_, _, _ = conn.ReadMessage()
	}))
	defer server.Close()

	session := NewResponsesSteerSession(ctx)
	defer session.Close()
	defer releaseHandler()
	session.SetOperationHandler(func(ResponsesSteerEvent) error {
		close(handlerStarted)
		<-handlerCtx.Done()
		return nil
	})
	session.mu.Lock()
	session.createOperationID = "create-1"
	session.mu.Unlock()
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("connect test WebSocket: %v", err)
	}
	if err := session.attach(conn); err != nil {
		_ = conn.Close()
		t.Fatalf("attach test WebSocket: %v", err)
	}
	select {
	case <-handlerStarted:
	case <-ctx.Done():
		t.Fatalf("reader handler did not start: %v", ctx.Err())
	}

	session.mu.Lock()
	expiredConn := session.conn
	session.conn = nil
	session.mu.Unlock()
	if err := expiredConn.Close(); err != nil {
		t.Fatalf("expire test WebSocket: %v", err)
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- session.Close() }()
	select {
	case <-session.ctx.Done():
	case <-ctx.Done():
		t.Fatal("Close did not cancel the session")
	}
	select {
	case err := <-closeDone:
		t.Fatalf("Close returned before the expired reader handler completed: %v", err)
	case <-time.After(10 * time.Millisecond):
	}
	releaseHandler()
	select {
	case <-closeDone:
	case <-ctx.Done():
		t.Fatalf("Close did not join the expired reader: %v", ctx.Err())
	}
	select {
	case <-session.readerDone:
	default:
		t.Fatal("Close returned before readerDone")
	}
}

func testResponsesSteerToolContinuation(t *testing.T, timing string) {
	type request struct {
		Body map[string]any
	}
	requests := make(chan request, 2)
	serverErr := make(chan error, 1)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var frame []byte
		var readErr error
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.Close()
		_, frame, readErr = conn.ReadMessage()
		if readErr != nil {
			serverErr <- readErr
			return
		}
		body := make(map[string]any)
		if decodeErr := json.Unmarshal(frame, &body); decodeErr != nil {
			serverErr <- decodeErr
			return
		}
		requests <- request{Body: body}
		if writeErr := conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp-parent", "status": "in_progress"}}); writeErr != nil {
			serverErr <- writeErr
			return
		}
		if _, _, readErr = conn.ReadMessage(); readErr != nil {
			serverErr <- readErr
			return
		}
		if writeErr := conn.WriteJSON(map[string]any{
			"type":  "response.steer.accepted",
			"steer": map[string]any{"id": "steer-1", "previous_response_id": "resp-parent"},
		}); writeErr != nil {
			serverErr <- writeErr
			return
		}
		if writeErr := conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": "resp-parent", "status": "completed",
				"output": []any{map[string]any{
					"id": "fc-1", "type": "function_call", "call_id": "call-required",
					"name": "lookup", "arguments": "{}",
				}},
			},
		}); writeErr != nil {
			serverErr <- writeErr
			return
		}
		pending := map[string]any{
			"type":   "response.steer.pending",
			"reason": "waiting_for_required_input",
			"required_input": []any{map[string]any{
				"type": "function_call_output", "call_id": "call-required", "name": "lookup",
			}},
			"steer": map[string]any{"id": "steer-1", "previous_response_id": "resp-parent"},
		}
		if timing == "before" {
			if writeErr := conn.WriteJSON(pending); writeErr != nil {
				serverErr <- writeErr
				return
			}
		}
		_, frame, readErr = conn.ReadMessage()
		if readErr != nil {
			serverErr <- readErr
			return
		}
		body = make(map[string]any)
		if decodeErr := json.Unmarshal(frame, &body); decodeErr != nil {
			serverErr <- decodeErr
			return
		}
		requests <- request{Body: body}
		_ = conn.WriteJSON(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp-next", "status": "in_progress"}})
		_ = conn.WriteJSON(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id": "resp-next", "status": "completed", "output": []any{map[string]any{
					"id": "msg-next", "type": "message", "role": "assistant",
					"content": []any{map[string]any{"type": "output_text", "text": "continued"}},
				}},
			},
		})
	}))
	defer server.Close()

	provider := newResponsesSteerTestProvider(t, server.URL+"/v1/responses")
	r := &ResponsesProvider{provider: provider, client: server.Client(), dialProxyURL: "direct"}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session := NewResponsesSteerSession(ctx)
	defer session.Close()
	stateEvents := make(chan ResponsesSteerEvent, 8)
	operationEvents := make(chan ResponsesSteerEvent, 8)
	session.SetEventHandler(func(event ResponsesSteerEvent) error {
		stateEvents <- event
		return nil
	})
	session.SetOperationHandler(func(event ResponsesSteerEvent) error {
		operationEvents <- event
		return nil
	})

	pendingEvents := 0
	firstCh := make(chan *message.Response, 1)
	errCh := make(chan error, 1)
	go func() {
		first, callErr := r.CompleteStream(ctx, "relay-key", "sample/test-model", "base instructions",
			[]message.Message{{Role: message.RoleUser, Content: "old user input"}}, nil, 128,
			RequestTuning{ResponsesSteer: session}, nil)
		if callErr != nil {
			errCh <- callErr
			return
		}
		firstCh <- first
	}()
	parentID, err := session.WaitForActiveResponse(ctx)
	if err != nil {
		t.Fatalf("WaitForActiveResponse: %v", err)
	}
	select {
	case initial := <-requests:
		input, ok := initial.Body["input"].([]any)
		if initial.Body["model"] != "sample/test-model" || !ok || len(input) != 2 ||
			!containsJSONInput(input, "base instructions") || !containsJSONInput(input, "old user input") {
			t.Fatalf("initial create request = %#v", initial.Body)
		}
	case serverErr := <-serverErr:
		t.Fatalf("WebSocket server: %v", serverErr)
	case <-ctx.Done():
		t.Fatalf("initial create request timed out: %v", ctx.Err())
	}
	if submitErr := session.SubmitSteer(ResponsesSteerSubmission{OperationID: "operation-1", ParentResponseID: parentID, Input: "be concise"}); submitErr != nil {
		t.Fatalf("SubmitSteer: %v", submitErr)
	}
	waitForContinuation := make(chan error, 1)
	go func() {
		_, waitErr := session.WaitForSteerContinuation(ctx, parentID)
		waitForContinuation <- waitErr
	}()
	select {
	case <-firstCh:
	case callErr := <-errCh:
		t.Fatalf("initial response: %v", callErr)
	case <-ctx.Done():
		t.Fatalf("initial response timed out: %v", ctx.Err())
	}
	for timing == "before" {
		select {
		case event := <-stateEvents:
			if event.State == responsesSteerStatePending {
				pendingEvents++
				if len(event.RequiredInput) != 1 || event.RequiredInput[0].CallID != "call-required" {
					t.Fatalf("pending required input = %+v", event.RequiredInput)
				}
				goto pendingReady
			}
		case serverErr := <-serverErr:
			t.Fatalf("WebSocket server: %v", serverErr)
		case <-ctx.Done():
			t.Fatalf("pending event timed out: %v", ctx.Err())
		}
	}

pendingReady:
	messages := []message.Message{
		{Role: message.RoleUser, Content: "old user input"},
		{Role: message.RoleAssistant, ResponsesProviderResponseID: "resp-parent",
			ResponsesOutput: []message.ResponsesOutputItem{{Type: "function_call", ID: "fc-1", CallID: "call-required", Name: "lookup"}},
			ToolCalls:       []message.ToolCall{{ID: "call-required", Name: "lookup"}}},
		{Role: message.RoleTool, ToolCallID: "call-required", Content: "required result"},
		{Role: message.RoleTool, ToolCallID: "call-extra", Content: "unrequested result"},
		{Role: message.RoleUser, Content: "new user input"},
	}
	second, err := r.CompleteStream(ctx, "relay-key", "sample/test-model", "base instructions",
		messages, nil, 128,
		RequestTuning{ResponsesSteer: session, ResponsesSteerContinuation: true}, nil)
	if err != nil {
		t.Fatalf("tool continuation: %v", err)
	}
	if waitErr := <-waitForContinuation; waitErr != nil {
		t.Fatalf("WaitForSteerContinuation: %v", waitErr)
	}
	if second.ProviderResponseID != "resp-next" || second.Content != "continued" {
		t.Fatalf("continued response = %+v", second)
	}
	if timing == "late" {
		latePending := mustJSON(t, map[string]any{
			"reason": "waiting_for_required_input",
			"required_input": []any{map[string]any{
				"type": "function_call_output", "call_id": "call-required",
			}},
			"steer": map[string]any{"id": "steer-1", "previous_response_id": "resp-parent"},
		})
		for range 2 {
			if err := session.noteEvent("response.steer.pending", latePending); err != nil {
				t.Fatalf("late pending event: %v", err)
			}
		}
	}
	for {
		select {
		case event := <-stateEvents:
			switch event.State {
			case responsesSteerStatePending:
				pendingEvents++
			case responsesSteerStateApplied:
				if event.ParentResponseID != "resp-parent" || event.SuccessorResponseID != "resp-next" {
					t.Fatalf("applied event = %+v", event)
				}
			}
		default:
			goto stateEventsDrained
		}
	}

stateEventsDrained:
	wantPendingEvents := 0
	if timing == "before" {
		wantPendingEvents = 1
	}
	if pendingEvents != wantPendingEvents {
		t.Fatalf("pending lifecycle events = %d, want %d for %s pending", pendingEvents, wantPendingEvents, timing)
	}
	select {
	case captured := <-requests:
		input, ok := captured.Body["input"].([]any)
		if captured.Body["previous_response_id"] != "resp-parent" || !ok {
			t.Fatalf("continuation request = %#v", captured.Body)
		}
		var serialized bytes.Buffer
		if err := json.NewEncoder(&serialized).Encode(input); err != nil {
			t.Fatalf("marshal continuation input: %v", err)
		}
		text := serialized.String()
		if !containsJSONInput(input, "call-required") || containsJSONInput(input, "call-extra") ||
			containsJSONInput(input, "old user input") || !containsJSONInput(input, "new user input") ||
			!containsJSONInput(input, "base instructions") || len(serialized.Bytes()) == 0 || text == "" {
			t.Fatalf("continuation input contains unexpected content: %s", text)
		}
	case err := <-serverErr:
		t.Fatalf("WebSocket server: %v", err)
	case <-ctx.Done():
		t.Fatalf("continuation request timed out: %v", ctx.Err())
	}
}

func mustJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal test JSON: %v", err)
	}
	return data
}

func containsJSONInput(input []any, value string) bool {
	encoded, _ := json.Marshal(input)
	return bytes.Contains(encoded, []byte(value))
}
