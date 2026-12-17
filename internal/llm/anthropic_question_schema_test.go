package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
	toolpkg "github.com/keakon/chord/internal/tools"
)

func TestAnthropicSynchronousQuestionSchemaStrictWireContract(t *testing.T) {
	type receivedRequest struct {
		Tools []struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			InputSchema json.RawMessage `json:"input_schema"`
		} `json:"tools"`
		decodeErr error
	}
	requests := make(chan receivedRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		var body receivedRequest
		body.decodeErr = json.NewDecoder(r.Body).Decode(&body)
		requests <- body
		if body.decodeErr != nil || len(body.Tools) != 1 {
			http.Error(w, `{"type":"error","error":{"type":"invalid_request_error","message":"invalid tools"}}`, http.StatusBadRequest)
			return
		}
		var schema map[string]json.RawMessage
		if err := json.Unmarshal(body.Tools[0].InputSchema, &schema); err != nil {
			http.Error(w, `{"type":"error","error":{"type":"invalid_request_error","message":"invalid input_schema"}}`, http.StatusBadRequest)
			return
		}
		if _, ok := schema["anyOf"]; ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"tools[0].input_schema must not contain root anyOf"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_sample","model":"sample/test-model","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer server.Close()

	question := toolpkg.NewQuestionTool(nil).Synchronous()
	provider := NewProviderConfig("sample", config.ProviderConfig{
		Type:   config.ProviderTypeMessages,
		APIURL: server.URL,
		Stream: new(false),
	}, []string{"test-key"})
	client, err := NewAnthropicProviderWithClient(provider, server.Client(), "")
	if err != nil {
		t.Fatalf("NewAnthropicProviderWithClient: %v", err)
	}
	response, requestErr := client.CompleteStream(
		context.Background(),
		"test-key",
		"sample/test-model",
		"",
		[]message.Message{{Role: message.RoleUser, Content: "hello"}},
		[]message.ToolDefinition{{
			Name:        question.Name(),
			Description: question.Description(),
			InputSchema: question.Parameters(),
		}},
		128,
		RequestTuning{},
		nil,
	)
	var received receivedRequest
	select {
	case received = <-requests:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for Anthropic HTTP request")
	}
	if received.decodeErr != nil {
		t.Fatalf("decode Anthropic HTTP request: %v", received.decodeErr)
	}
	if len(received.Tools) != 1 || received.Tools[0].Name != toolpkg.NameQuestion {
		t.Fatalf("wire tools = %#v, want one question tool", received.Tools)
	}
	var schema map[string]any
	if err := json.Unmarshal(received.Tools[0].InputSchema, &schema); err != nil {
		t.Fatalf("decode wire input_schema: %v", err)
	}
	if schema["type"] != "object" || schema["additionalProperties"] != false {
		t.Fatalf("wire input_schema root = %#v, want closed object", schema)
	}
	if _, ok := schema["anyOf"]; ok {
		apiErr, isAPIError := errors.AsType[*APIError](requestErr)
		if !isAPIError || apiErr.StatusCode != http.StatusBadRequest || apiErr.Type != "invalid_request_error" {
			t.Fatalf("strict-contract receiver error = %v, want Anthropic-style 400", requestErr)
		}
		t.Fatalf("strict-contract receiver rejected root anyOf: %v", requestErr)
	}
	if requestErr != nil {
		t.Fatalf("CompleteStream: %v", requestErr)
	}
	if response == nil || response.Content != "ok" {
		t.Fatalf("response = %#v, want successful response", response)
	}
	if !strings.Contains(received.Tools[0].Description, "questions and wait_for are mutually exclusive") {
		t.Fatalf("wire description omits mutual exclusion: %q", received.Tools[0].Description)
	}

	properties, ok := schema["properties"].(map[string]any)
	if !ok || len(properties) != 2 {
		t.Fatalf("wire root properties = %#v, want questions and wait_for only", schema["properties"])
	}
	questions, ok := properties["questions"].(map[string]any)
	if !ok {
		t.Fatalf("wire questions schema = %#v", properties["questions"])
	}
	items, ok := questions["items"].(map[string]any)
	if !ok || items["additionalProperties"] != false {
		t.Fatalf("wire question item schema = %#v, want closed object", questions["items"])
	}
	itemProperties, ok := items["properties"].(map[string]any)
	if !ok {
		t.Fatalf("wire question item properties = %#v", items["properties"])
	}
	if _, ok := itemProperties["question"]; !ok {
		t.Fatal("wire question item schema lost question")
	}
	if _, ok := itemProperties["header"]; !ok {
		t.Fatal("wire question item schema lost header")
	}
	if _, ok := itemProperties["wait_for"]; !ok {
		t.Fatal("wire question item schema lost nested wait_for")
	}
	if branches, ok := items["anyOf"].([]any); !ok || len(branches) != 2 {
		t.Fatalf("wire question item alternatives = %#v, want both nested alternatives", items["anyOf"])
	}
	options, ok := itemProperties["options"].(map[string]any)
	if !ok {
		t.Fatalf("wire question options schema = %#v", itemProperties["options"])
	}
	optionItems, ok := options["items"].(map[string]any)
	if !ok || optionItems["additionalProperties"] != false {
		t.Fatalf("wire option item schema = %#v, want closed object with required id and label", options["items"])
	}
	optionRequired, ok := optionItems["required"].([]any)
	if !ok || len(optionRequired) != 2 {
		t.Fatalf("wire option item required = %#v, want id and label", optionItems["required"])
	}
	waitFor, ok := properties["wait_for"].(map[string]any)
	if !ok {
		t.Fatalf("wire wait_for schema = %#v", properties["wait_for"])
	}
	waitForItems, ok := waitFor["items"].(map[string]any)
	if !ok || waitForItems["type"] != "string" {
		t.Fatalf("wire wait_for item schema = %#v, want string", waitFor["items"])
	}
}
