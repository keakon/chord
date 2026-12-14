package llm

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/keakon/chord/internal/message"
)

func TestMarshalResponsesSteerCreateOmitsStreamAndBackground(t *testing.T) {
	payload, err := marshalResponsesSteerCreate(&responsesRequest{
		Model:  "sample/test-model",
		Stream: true,
		Input:  []responsesInputItem{{Type: "message", Role: "user", Content: "hello"}},
		Tools:  []responsesTool{},
	})
	if err != nil {
		t.Fatalf("marshalResponsesSteerCreate: %v", err)
	}
	const want = `{"type":"response.create","model":"sample/test-model","input":[{"type":"message","role":"user","content":"hello"}],"tools":[],"store":false,"include":null}`
	if string(payload) != want {
		t.Fatalf("create payload = %s, want %s", payload, want)
	}
}

func TestMarshalResponsesSteerUsesParentAndTextOnly(t *testing.T) {
	payload, err := marshalResponsesSteer("resp-parent", "adjust the remaining answer")
	if err != nil {
		t.Fatalf("marshalResponsesSteer: %v", err)
	}
	const want = `{"type":"response.steer","previous_response_id":"resp-parent","input":"adjust the remaining answer"}`
	if string(payload) != want {
		t.Fatalf("steer payload = %s, want %s", payload, want)
	}
}

func TestResponsesSteerCreateWireShapeDoesNotUseStreamField(t *testing.T) {
	req := responsesRequest{Model: "sample/test-model", Stream: true, Input: []responsesInputItem{}, Tools: []responsesTool{}}
	payload, err := marshalResponsesSteerCreate(&req)
	if err != nil {
		t.Fatalf("marshalResponsesSteerCreate: %v", err)
	}
	if bytes.Contains(payload, []byte(`"stream"`)) || bytes.Contains(payload, []byte(`"background"`)) {
		t.Fatalf("create payload includes forbidden fields: %s", payload)
	}
}

func TestResponsesSteerMessagesAfterParent(t *testing.T) {
	messages := []message.Message{
		{Role: message.RoleUser, Content: "old input"},
		{Role: message.RoleAssistant, ResponsesProviderResponseID: "resp-parent"},
		{Role: message.RoleTool, ToolCallID: "call-1", Content: "result"},
	}
	got, err := responsesSteerMessagesAfterParent(messages, "resp-parent")
	if err != nil {
		t.Fatalf("responsesSteerMessagesAfterParent: %v", err)
	}
	if len(got) != 1 || got[0].ToolCallID != "call-1" {
		t.Fatalf("continuation messages = %+v", got)
	}
	if _, err := responsesSteerMessagesAfterParent(messages, "missing"); err == nil {
		t.Fatal("missing parent response ID was accepted")
	}
	messages = append(messages, message.Message{Role: message.RoleAssistant, ResponsesProviderResponseID: "resp-parent"})
	if _, err := responsesSteerMessagesAfterParent(messages, "resp-parent"); err == nil {
		t.Fatal("duplicate parent response ID was accepted")
	}
}

func TestFilterResponsesSteerContinuationInputUsesRequiredResults(t *testing.T) {
	input := []responsesInputItem{
		{Type: "message", Role: "developer", Content: "instructions"},
		{Type: "function_call_output", CallID: "call-required", Output: "saved"},
		{Type: "function_call_output", CallID: "call-unrequested", Output: "extra"},
		{Type: "message", Role: "user", Content: "new input"},
	}
	got, err := filterResponsesSteerContinuationInput(input, []ResponsesSteerRequiredInput{
		{Type: "function_call_output", CallID: "call-required"},
	})
	if err != nil {
		t.Fatalf("filterResponsesSteerContinuationInput: %v", err)
	}
	if len(got) != 3 || got[0].Role != "developer" || got[1].CallID != "call-required" || got[2].Role != "user" {
		t.Fatalf("filtered continuation input = %+v", got)
	}
	if _, err := filterResponsesSteerContinuationInput(input, []ResponsesSteerRequiredInput{
		{Type: "function_call_output", CallID: "missing"},
	}); err == nil {
		t.Fatal("missing required result was accepted")
	}
	derived, deriveErr := responsesSteerRequiredInputFromParent([]message.Message{{
		Role: message.RoleAssistant, ResponsesProviderResponseID: "resp-parent",
		ResponsesOutput: []message.ResponsesOutputItem{{Type: "function_call", ID: "fc-1", CallID: "call-required", Name: "lookup"}},
	}}, "resp-parent", input)
	if deriveErr != nil {
		t.Fatalf("responsesSteerRequiredInputFromParent: %v", deriveErr)
	}
	filtered, filterErr := filterResponsesSteerContinuationInput(input, derived)
	if filterErr != nil {
		t.Fatalf("filter derived continuation inputs: %v", filterErr)
	}
	if len(filtered) != 3 || filtered[0].Role != "developer" ||
		filtered[1].CallID != "call-required" || filtered[2].Role != "user" {
		t.Fatalf("derived continuation inputs = %+v", filtered)
	}
}

func TestResponsesSteerPendingCapturesRequiredInputAndUnknownOutcome(t *testing.T) {
	session := NewResponsesSteerSession(t.Context())
	defer session.Close()
	events := make(chan ResponsesSteerEvent, 2)
	session.SetEventHandler(func(event ResponsesSteerEvent) error {
		events <- event
		return nil
	})
	session.mu.Lock()
	session.activeResponseID = "resp-parent"
	session.outstandingParentID = "resp-parent"
	session.steerOperationID = "op-1"
	session.steerRequestID = "request-1"
	session.steerParentID = "resp-parent"
	session.steerID = "steer-1"
	session.steerAccepted = true
	session.steerState = responsesSteerStateAccepted
	session.mu.Unlock()

	pending := json.RawMessage(`{"reason":"waiting_for_required_input","required_input":[{"type":"function_call_output","call_id":"call-1"}],"steer":{"id":"steer-1","previous_response_id":"resp-parent"}}`)
	if err := session.noteEvent("response.steer.pending", pending); err != nil {
		t.Fatalf("note pending event: %v", err)
	}
	gotPending := <-events
	if gotPending.State != responsesSteerStatePending || len(gotPending.RequiredInput) != 1 ||
		gotPending.RequiredInput[0].Type != "function_call_output" || gotPending.RequiredInput[0].CallID != "call-1" {
		t.Fatalf("pending event = %+v", gotPending)
	}
	if err := session.noteSteerOutcomeUnknown("connection_read_failed"); err != nil {
		t.Fatalf("note unknown outcome: %v", err)
	}
	if gotUnknown := <-events; gotUnknown.State != responsesSteerStateUnknown ||
		len(gotUnknown.RequiredInput) != 1 || !session.HasPendingSteer() {
		t.Fatalf("unknown event/state = %+v/%v", gotUnknown, session.HasPendingSteer())
	}
}
