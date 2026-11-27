package llm

import (
	"errors"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/message"
)

func TestParseOpenAISSEStreamLargeDataLine(t *testing.T) {
	content := strings.Repeat("x", 8*1024)
	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-large","model":"test","choices":[{"index":0,"delta":{"content":"` + content + `"}}]}`,
		`data: {"id":"chatcmpl-large","model":"test","choices":[{"index":0,"finish_reason":"stop"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	resp, err := parseOpenAISSEStreamOptions(strings.NewReader(stream), nil, nil, false)
	if err != nil {
		t.Fatalf("parseOpenAISSEStreamOptions returned error: %v", err)
	}
	if resp == nil {
		t.Fatal("parseOpenAISSEStreamOptions returned nil response")
	}
	if resp.Content != content {
		t.Fatalf("large SSE content length = %d, want %d", len(resp.Content), len(content))
	}
}

func TestParseOpenAISSEStreamErrorEventAfterTextReturnsAPIError(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-test","model":"gpt-test","choices":[{"index":0,"delta":{"content":"partial "}}]}`,
		`data: {"id":"chatcmpl-test","model":"gpt-test","choices":[{"index":0,"delta":{"content":"text"}}]}`,
		`data: {"error":{"type":"upstream_error","code":"upstream_connection_error","message":"Upstream response stream was interrupted"}}`,
		"",
	}, "\n\n")
	_, err := parseOpenAISSEStreamOptions(strings.NewReader(stream), nil, nil, false)
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr.Code != "upstream_connection_error" {
		t.Fatalf("err = %T %v, want provider API error (partial stays on screen, no rollback)", err, err)
	}
}

func TestParseOpenAISSEStreamPreservesStatuslessErrorEnvelope(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"error":{"type":"future_chat_error","code":"future_unknown_v7","message":"stream failed","param":"messages"}}`,
		"",
	}, "\n")

	_, err := parseOpenAISSEStreamOptions(strings.NewReader(stream), nil, nil, false)
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr.Origin != APIErrorOriginSSEEvent || apiErr.StatusCode != 0 || apiErr.Param != "messages" {
		t.Fatalf("err = %T %v, want status-less Chat SSE APIError", err, err)
	}
}

func TestParseOpenAISSEStream_ThinkingToolcallMarkerHit(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-test","model":"kimi-k2.5","choices":[{"index":0,"delta":{"reasoning_content":"<|tool_calls_section_begin|>"}}]}`,
		`data: {"id":"chatcmpl-test","model":"kimi-k2.5","choices":[{"index":0,"delta":{"reasoning_content":"functions.Shell:11 <|tool_call_argument_begin|>"}}]}`,
		`data: {"id":"chatcmpl-test","model":"kimi-k2.5","choices":[{"index":0,"finish_reason":"stop"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	resp, err := parseOpenAISSEStreamOptions(strings.NewReader(stream), nil, nil, false)
	if err != nil {
		t.Fatalf("parseOpenAISSEStreamOptions returned error: %v", err)
	}
	if resp == nil {
		t.Fatal("expected non-nil response")
	}
	if !resp.ThinkingToolcallMarkerHit {
		t.Fatal("expected ThinkingToolcallMarkerHit=true")
	}
	if resp.ReasoningContent == "" {
		t.Fatal("expected ReasoningContent to be populated when marker hit")
	}
	if !strings.Contains(resp.ReasoningContent, "<|tool_calls_section_begin|>") {
		t.Fatalf("expected ReasoningContent to contain marker, got %q", resp.ReasoningContent)
	}
	if got := len(resp.ToolCalls); got != 0 {
		t.Fatalf("expected no tool calls, got %d", got)
	}
	if resp.StopReason != "stop" {
		t.Fatalf("expected stop_reason=stop, got %q", resp.StopReason)
	}
}

func TestParseOpenAISSEStream_ThinkingToolcallMarkerSplitAcrossChunks(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-test","model":"kimi-k2.5","choices":[{"index":0,"delta":{"reasoning_content":"<|tool_call_begin|> functions.Shell:"}}]}`,
		`data: {"id":"chatcmpl-test","model":"kimi-k2.5","choices":[{"index":0,"delta":{"reasoning_content":"11 <|tool_call_argument_begin|> {"}}]}`,
		`data: {"id":"chatcmpl-test","model":"kimi-k2.5","choices":[{"index":0,"finish_reason":"stop"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	resp, err := parseOpenAISSEStreamOptions(strings.NewReader(stream), nil, nil, false)
	if err != nil {
		t.Fatalf("parseOpenAISSEStreamOptions returned error: %v", err)
	}
	if resp == nil {
		t.Fatal("expected non-nil response")
	}
	if !resp.ThinkingToolcallMarkerHit {
		t.Fatal("expected ThinkingToolcallMarkerHit=true for split marker")
	}
}

func TestParseOpenAISSEStream_NormalToolCallsWithoutReasoning_LeavesReasoningContentEmpty(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-test","model":"gpt-5.5-mini","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Read"}}]}}]}`,
		`data: {"id":"chatcmpl-test","model":"gpt-5.5-mini","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"path\":\"README.md\"}"}}]}}]}`,
		`data: {"id":"chatcmpl-test","model":"gpt-5.5-mini","choices":[{"index":0,"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	resp, err := parseOpenAISSEStreamOptions(strings.NewReader(stream), nil, nil, false)
	if err != nil {
		t.Fatalf("parseOpenAISSEStreamOptions returned error: %v", err)
	}
	if resp == nil {
		t.Fatal("expected non-nil response")
	}
	if resp.ThinkingToolcallMarkerHit {
		t.Fatal("expected ThinkingToolcallMarkerHit=false")
	}
	if resp.ReasoningContent != "" {
		t.Fatalf("expected empty ReasoningContent when the stream contains no reasoning deltas, got %q", resp.ReasoningContent)
	}
	if got := len(resp.ToolCalls); got != 1 {
		t.Fatalf("expected one tool call, got %d", got)
	}
	if resp.ToolCalls[0].Name != "Read" {
		t.Fatalf("expected tool call name Read, got %q", resp.ToolCalls[0].Name)
	}
}

func TestParseOpenAISSEStream_RejectsMultipleArgumentObjectsForOneCall(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"choices":[{"delta":{"content":"Reading two files."}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"read","arguments":""}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"path\":\"a.md\"}"}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"path\":\"b.md\"}"}}]}}]}`,
		`data: {"choices":[{"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	resp, err := parseOpenAISSEStreamOptions(strings.NewReader(stream), nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StopReason != "tool_calls" || len(resp.ToolCalls) != 1 {
		t.Fatalf("stop=%q calls=%v, want a single malformed call", resp.StopReason, resp.ToolCalls)
	}
	if call := resp.ToolCalls[0]; call.ID != "call_1" || string(call.Args) != MalformedArgsSentinel {
		t.Fatalf("call = %#v, want the original ID with rejected arguments", call)
	}
}

func TestParseOpenAISSEStream_DoesNotEmitToolCallbacksForMalformedToolCall(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-test","model":"glm","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"","type":"function","function":{"name":""}}]}}]}`,
		`data: {"id":"chatcmpl-test","model":"glm","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"command\":\"pwd\"}"}}]}}]}`,
		`data: {"id":"chatcmpl-test","model":"glm","choices":[{"index":0,"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	var callbacks []string
	resp, err := parseOpenAISSEStreamOptions(strings.NewReader(stream), func(delta message.StreamDelta) {
		if delta.Type == message.StreamDeltaToolUseStart || delta.Type == message.StreamDeltaToolUseDelta || delta.Type == message.StreamDeltaToolUseEnd {
			callbacks = append(callbacks, delta.Type)
		}
	}, nil, false)
	if err != nil {
		t.Fatalf("parseOpenAISSEStreamOptions returned error: %v", err)
	}
	if resp == nil {
		t.Fatal("expected non-nil response")
	}
	if len(resp.ToolCalls) != 0 {
		t.Fatalf("tool calls = %#v, want malformed call discarded", resp.ToolCalls)
	}
	if len(callbacks) != 0 {
		t.Fatalf("tool callbacks = %#v, want none for malformed call", callbacks)
	}
}

func TestParseOpenAISSEStream_EmitsPairedCallbacksForValidToolCall(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-test","model":"gpt-5.5-mini","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Read"}}]}}]}`,
		`data: {"id":"chatcmpl-test","model":"gpt-5.5-mini","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"path\":\"README.md\"}"}}]}}]}`,
		`data: {"id":"chatcmpl-test","model":"gpt-5.5-mini","choices":[{"index":0,"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	var events []string
	resp, err := parseOpenAISSEStreamOptions(strings.NewReader(stream), func(delta message.StreamDelta) {
		if delta.ToolCall != nil {
			events = append(events, delta.Type+":"+delta.ToolCall.ID+":"+delta.ToolCall.Name)
		}
	}, nil, false)
	if err != nil {
		t.Fatalf("parseOpenAISSEStreamOptions returned error: %v", err)
	}
	if resp == nil || len(resp.ToolCalls) != 1 {
		t.Fatalf("tool calls = %#v, want one valid call", resp)
	}
	if string(resp.ToolCalls[0].Args) != `{"path":"README.md"}` {
		t.Fatalf("tool args = %s, want README path", resp.ToolCalls[0].Args)
	}
	wantEvents := []string{
		"tool_use_start:call_1:Read",
		"tool_use_delta:call_1:Read",
		"tool_use_end:call_1:Read",
	}
	if strings.Join(events, "|") != strings.Join(wantEvents, "|") {
		t.Fatalf("tool callbacks = %#v, want %#v", events, wantEvents)
	}
}

func TestParseOpenAISSEStream_InterruptedTextWithoutDoneIsNotNormalSuccess(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-test","model":"gpt-5.5-mini","choices":[{"index":0,"delta":{"content":"partial answer"}}]}`,
		"",
	}, "\n")

	resp, err := parseOpenAISSEStreamOptions(strings.NewReader(stream), nil, nil, false)
	if err != nil {
		t.Fatalf("parseOpenAISSEStreamOptions returned error: %v", err)
	}
	if resp == nil || resp.Content != "partial answer" || resp.StopReason != "interrupted" {
		t.Fatalf("resp = %#v, want interrupted partial text", resp)
	}
}

func TestParseOpenAISSEStream_InterruptedTextDropsPartialToolAndReasoning(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-test","model":"gpt-5.5-mini","choices":[{"index":0,"delta":{"reasoning_content":"partial thought"}}]}`,
		`data: {"id":"chatcmpl-test","model":"gpt-5.5-mini","choices":[{"index":0,"delta":{"content":"visible text"}}]}`,
		`data: {"id":"chatcmpl-test","model":"gpt-5.5-mini","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Read"}}]}}]}`,
		`data: {"id":"chatcmpl-test","model":"gpt-5.5-mini","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"path\":"}}]}}]}`,
		"",
	}, "\n\n")

	resp, err := parseOpenAISSEStreamOptions(strings.NewReader(stream), nil, nil, false)
	if err != nil {
		t.Fatalf("parseOpenAISSEStreamOptions returned error: %v", err)
	}
	if resp == nil || resp.Content != "visible text" || resp.StopReason != "interrupted" {
		t.Fatalf("resp = %#v, want interrupted partial text", resp)
	}
	if len(resp.ToolCalls) != 0 || resp.ReasoningContent != "" {
		t.Fatalf("unsafe partial context retained: tool_calls=%#v reasoning=%q", resp.ToolCalls, resp.ReasoningContent)
	}
}

func TestParseOpenAISSEStream_DoneWithoutFinishReasonIsNotNormalSuccess(t *testing.T) {
	// A gateway can send a usage-only chunk and [DONE] without ever emitting
	// finish_reason. Returning an empty stop reason made delivery mark the turn
	// failed although the text was complete; the text must survive as an
	// interrupted reply instead.
	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-test","model":"sample/test-model","choices":[{"index":0,"delta":{"content":"delivered answer"}}]}`,
		`data: {"id":"chatcmpl-test","model":"sample/test-model","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	resp, err := parseOpenAISSEStreamOptions(strings.NewReader(stream), nil, nil, false)
	if err != nil {
		t.Fatalf("parseOpenAISSEStreamOptions returned error: %v", err)
	}
	if resp == nil || resp.Content != "delivered answer" || resp.StopReason != "interrupted" {
		t.Fatalf("resp = %#v, want interrupted text", resp)
	}
}

func TestParseOpenAISSEStream_DoneWithoutFinishReasonKeepsToolCalls(t *testing.T) {
	// The same gateway can stream tool calls and then [DONE] without
	// finish_reason. [DONE] closes the stream, so the finalized calls are
	// complete; dropping them would discard an action the gateway delivered
	// while the reply is continued, so they keep the `tool_calls` reason the
	// Responses path infers for the same shape.
	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-test","model":"sample/test-model","choices":[{"index":0,"delta":{"content":"checking"}}]}`,
		`data: {"id":"chatcmpl-test","model":"sample/test-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Read","arguments":"{\"path\":\"/repo/README.md\"}"}}]}}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	resp, err := parseOpenAISSEStreamOptions(strings.NewReader(stream), nil, nil, false)
	if err != nil {
		t.Fatalf("parseOpenAISSEStreamOptions returned error: %v", err)
	}
	if resp == nil || resp.StopReason != "tool_calls" {
		t.Fatalf("resp = %#v, want stop_reason tool_calls", resp)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "Read" {
		t.Fatalf("tool calls = %#v, want the streamed Read call kept", resp.ToolCalls)
	}
	if resp.Content != "checking" {
		t.Fatalf("content = %q, want the streamed text kept", resp.Content)
	}
}

func TestParseOpenAISSEStreamOptions_InferFinishReasonStop(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-test","model":"sample/test-model","choices":[{"index":0,"delta":{"content":"final answer"}}]}`,
		"",
	}, "\n")

	resp, err := parseOpenAISSEStreamOptions(strings.NewReader(stream), nil, nil, true)
	if err != nil {
		t.Fatalf("parseOpenAISSEStreamOptions returned error: %v", err)
	}
	if resp == nil || resp.Content != "final answer" || resp.StopReason != "stop" {
		t.Fatalf("resp = %#v, want inferred stop", resp)
	}
	if len(resp.ToolCalls) != 0 {
		t.Fatalf("unexpected tool calls: %#v", resp.ToolCalls)
	}
}

func TestParseOpenAISSEStreamOptions_InferFinishReasonTruncatedToolArgsStaysInterrupted(t *testing.T) {
	// Transport EOF (no [DONE]) with tool-call arguments cut mid-JSON: the
	// inference knob must not finalize this as a normal tool_calls stop.
	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-test","model":"sample/test-model","choices":[{"index":0,"delta":{"content":"partial answer"}}]}`,
		`data: {"id":"chatcmpl-test","model":"sample/test-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Read","arguments":"{\"path\":"}}]}}]}`,
		"",
	}, "\n\n")

	resp, err := parseOpenAISSEStreamOptions(strings.NewReader(stream), nil, nil, true)
	if err != nil {
		t.Fatalf("parseOpenAISSEStreamOptions returned error: %v", err)
	}
	if resp == nil || resp.StopReason != "interrupted" {
		t.Fatalf("resp = %#v, want interrupted", resp)
	}
	if len(resp.ToolCalls) != 0 {
		t.Fatalf("truncated tool call retained: %#v", resp.ToolCalls)
	}
}

func TestParseOpenAISSEStreamOptions_InferFinishReasonEOFCompleteToolArgs(t *testing.T) {
	// A gateway that ends the stream without [DONE] but with complete tool
	// arguments still gets the inferred tool_calls stop.
	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-test","model":"sample/test-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Read","arguments":"{\"path\":\"x\"}"}}]}}]}`,
		"",
	}, "\n")

	resp, err := parseOpenAISSEStreamOptions(strings.NewReader(stream), nil, nil, true)
	if err != nil {
		t.Fatalf("parseOpenAISSEStreamOptions returned error: %v", err)
	}
	if resp == nil || resp.StopReason != "tool_calls" {
		t.Fatalf("resp = %#v, want inferred tool_calls", resp)
	}
	if len(resp.ToolCalls) != 1 || string(resp.ToolCalls[0].Args) != `{"path":"x"}` {
		t.Fatalf("unexpected tool calls: %#v", resp.ToolCalls)
	}
}

func TestParseOpenAISSEStreamOptions_InferFinishReasonToolCalls(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-test","model":"sample/test-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"Read","arguments":""}}]}}]}`,
		`data: {"id":"chatcmpl-test","model":"sample/test-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"path\":\"x\"}"}}]}}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	resp, err := parseOpenAISSEStreamOptions(strings.NewReader(stream), nil, nil, true)
	if err != nil {
		t.Fatalf("parseOpenAISSEStreamOptions returned error: %v", err)
	}
	if resp == nil || resp.StopReason != "tool_calls" {
		t.Fatalf("resp = %#v, want inferred tool_calls", resp)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "Read" || string(resp.ToolCalls[0].Args) != `{"path":"x"}` {
		t.Fatalf("unexpected tool calls: %#v", resp.ToolCalls)
	}
}
