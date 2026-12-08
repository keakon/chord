package llm

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/toolname"
)

// A malformed provider argument stream is replaced with the sentinel for
// execution, but the original bytes must survive in RawArgs so the Complete
// rejection snapshot can show what the model actually submitted.
const malformedRawArgs = `{"path":"a.md"}{"path":"b.md"}`

func assertMalformedRawArgsCaptured(t *testing.T, call message.ToolCall) {
	t.Helper()
	if string(call.Args) != MalformedArgsSentinel {
		t.Fatalf("Args = %s, want the malformed sentinel", call.Args)
	}
	if call.RawArgs != malformedRawArgs {
		t.Fatalf("RawArgs = %q, want %q", call.RawArgs, malformedRawArgs)
	}
}

func TestFinalizeToolCallsCapturesMalformedRawArgs(t *testing.T) {
	calls := map[int]*openAIToolAccumulator{0: {id: "call-1", name: "read"}}
	calls[0].args.WriteString(malformedRawArgs)
	resp := &message.Response{}
	finalizeToolCalls(calls, resp, nil, false)
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("tool calls = %#v, want 1", resp.ToolCalls)
	}
	assertMalformedRawArgsCaptured(t, resp.ToolCalls[0])
}

func TestFinalizeGeminiToolCallsCapturesMalformedRawArgs(t *testing.T) {
	calls := map[int]*openAIToolAccumulator{0: {id: "call-1", name: "read"}}
	calls[0].args.WriteString(malformedRawArgs)
	resp := &message.Response{}
	finalizeGeminiToolCalls(calls, resp, nil, false)
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("tool calls = %#v, want 1", resp.ToolCalls)
	}
	assertMalformedRawArgsCaptured(t, resp.ToolCalls[0])
}

func TestGeminiEmptyFunctionCallArgsLeaveRawArgsUnavailable(t *testing.T) {
	resp := &message.Response{}
	parts := &geminiTextPartAccumulator{resp: resp, open: -1}
	call, err := parts.functionCall(geminiPart{FunctionCall: &geminiFunctionCall{Name: toolname.Complete}}, nil, 1, 0)
	if err != nil {
		t.Fatalf("functionCall: %v", err)
	}
	if call == nil {
		t.Fatal("functionCall returned no accumulator")
	}
	calls := map[int]*openAIToolAccumulator{0: call}
	finalizeGeminiToolCalls(calls, resp, nil, false)
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("tool calls = %#v, want 1", resp.ToolCalls)
	}
	got := resp.ToolCalls[0]
	if string(got.Args) != "{}" {
		t.Fatalf("Args = %s, want the execution fallback object", got.Args)
	}
	if got.RawArgs != "" {
		t.Fatalf("RawArgs = %q, want unavailable for an empty provider functionCall", got.RawArgs)
	}
}

func TestFinalizeResponsesToolCallCapturesMalformedRawArgs(t *testing.T) {
	calls := map[int]*responsesToolAccumulator{0: {id: "call-1", name: "read"}}
	calls[0].args.WriteString(malformedRawArgs)
	resp := &message.Response{}
	finalizeOneResponsesToolCall(calls, 0, resp, nil, false, nil, map[string]bool{})
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("tool calls = %#v, want 1", resp.ToolCalls)
	}
	assertMalformedRawArgsCaptured(t, resp.ToolCalls[0])
}

func TestAppendAnthropicStreamBlockCapturesMalformedRawArgs(t *testing.T) {
	var input strings.Builder
	input.WriteString(malformedRawArgs)
	block := &contentBlock{blockType: "tool_use", toolID: "call-1", toolName: "read", toolInput: input}
	resp := &message.Response{}
	appendAnthropicStreamBlock(resp, block, false, nil)
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("tool calls = %#v, want 1", resp.ToolCalls)
	}
	assertMalformedRawArgsCaptured(t, resp.ToolCalls[0])
}

func TestFinalizeToolCallsCapturesCompleteRawArgsBeforeJSONStringUnwrap(t *testing.T) {
	const unwrapped = `{"summary":"done"}`
	quoted, err := json.Marshal(unwrapped)
	if err != nil {
		t.Fatalf("marshal quoted args: %v", err)
	}
	calls := map[int]*openAIToolAccumulator{0: {id: "call-1", name: toolname.Complete}}
	calls[0].args.Write(quoted)
	resp := &message.Response{}
	finalizeToolCalls(calls, resp, nil, false)
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("tool calls = %#v, want 1", resp.ToolCalls)
	}
	call := resp.ToolCalls[0]
	if string(call.Args) != unwrapped {
		t.Fatalf("Args = %s, want the unwrapped object", call.Args)
	}
	if call.RawArgs != string(quoted) {
		t.Fatalf("RawArgs = %q, want the provider bytes before unwrapping", call.RawArgs)
	}
}

func TestFinalizersCaptureValidCompleteRawArgs(t *testing.T) {
	const providerArgs = `{"summary":"done"}`
	check := func(t *testing.T, call message.ToolCall) {
		t.Helper()
		if call.RawArgs != providerArgs {
			t.Fatalf("RawArgs = %q, want %q", call.RawArgs, providerArgs)
		}
	}

	t.Run("gemini", func(t *testing.T) {
		calls := map[int]*openAIToolAccumulator{0: {id: "call-1", name: toolname.Complete}}
		calls[0].args.WriteString(providerArgs)
		resp := &message.Response{}
		finalizeGeminiToolCalls(calls, resp, nil, false)
		if len(resp.ToolCalls) != 1 {
			t.Fatalf("tool calls = %#v, want 1", resp.ToolCalls)
		}
		check(t, resp.ToolCalls[0])
	})

	t.Run("responses", func(t *testing.T) {
		calls := map[int]*responsesToolAccumulator{0: {id: "call-1", name: toolname.Complete}}
		calls[0].args.WriteString(providerArgs)
		resp := &message.Response{}
		finalizeOneResponsesToolCall(calls, 0, resp, nil, false, nil, map[string]bool{})
		if len(resp.ToolCalls) != 1 {
			t.Fatalf("tool calls = %#v, want 1", resp.ToolCalls)
		}
		check(t, resp.ToolCalls[0])
	})

	t.Run("anthropic", func(t *testing.T) {
		var input strings.Builder
		input.WriteString(providerArgs)
		block := &contentBlock{blockType: "tool_use", toolID: "call-1", toolName: toolname.Complete, toolInput: input}
		resp := &message.Response{}
		appendAnthropicStreamBlock(resp, block, false, nil)
		if len(resp.ToolCalls) != 1 {
			t.Fatalf("tool calls = %#v, want 1", resp.ToolCalls)
		}
		check(t, resp.ToolCalls[0])
	})
}
