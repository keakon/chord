package agent

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
)

func invalidToolCallResponse(stopReason string) *LLMResponsePayload {
	return &LLMResponsePayload{
		Content: "Partial response",
		ToolCalls: []message.ToolCall{{
			ID:   "call-1",
			Name: tools.NameShell,
			Args: json.RawMessage(llm.MalformedArgsSentinel),
		}},
		StopReason: stopReason,
	}
}

func installRecordingSubProvider(t *testing.T, sub *SubAgent, calls ...scriptedStreamCall) *blockingStreamProvider {
	t.Helper()
	provider := &blockingStreamProvider{calls: calls}
	providerCfg := llm.NewProviderConfig("sample", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"test-model": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
		},
	}, []string{"test-key"})
	sub.llmClient = llm.NewClient(providerCfg, provider, "test-model", 4096, "sys")
	return provider
}

func waitForProviderRequest(t *testing.T, provider *blockingStreamProvider, want int) ([]message.Message, llm.RequestTuning) {
	t.Helper()
	waitForBlockingStreamProviderCalls(t, provider, want)
	messages, tunes := provider.snapshot()
	if len(messages) < want || len(tunes) < want {
		t.Fatalf("recorded requests = %d/%d, want at least %d", len(messages), len(tunes), want)
	}
	return messages[want-1], tunes[want-1]
}

func invalidToolCallCorrection(messages []message.Message) (string, bool) {
	for _, msg := range messages {
		if strings.Contains(msg.Content, "not accepted") {
			return msg.Content, true
		}
	}
	return "", false
}

func assertInvalidToolCallCorrection(t *testing.T, messages []message.Message) {
	t.Helper()
	text, ok := invalidToolCallCorrection(messages)
	if !ok {
		t.Fatalf("request has no invalid-argument correction overlay: %#v", messages)
	}
	lower := strings.ToLower(text)
	if strings.Contains(lower, "truncat") {
		t.Fatalf("correction prompt claims truncation: %q", text)
	}
	if strings.Contains(lower, "no tool was executed") {
		t.Fatalf("correction prompt claims the tool never ran: %q", text)
	}
	if !strings.Contains(text, "exactly one tool call") {
		t.Fatalf("correction prompt does not request one tool call: %q", text)
	}
}

func assertNoInvalidToolCallCorrection(t *testing.T, messages []message.Message) {
	t.Helper()
	if text, ok := invalidToolCallCorrection(messages); ok {
		t.Fatalf("unexpected invalid-argument correction: %q", text)
	}
}

func TestMainAgentInvalidToolCallsRetryCarriesCorrectionAndSerializesParallel(t *testing.T) {
	t.Parallel()
	a, provider := scenarioAgent(t, scriptedStreamCall{resp: &message.Response{Content: "ok", StopReason: "stop"}})
	a.newTurn("")
	a.pendingUserMessages = []pendingUserMessage{{Content: "queued follow-up", FromUser: true}}
	a.pendingSubAgentMailboxes = []*SubAgentMailboxMessage{{
		MessageID: "worker-1-1",
		AgentID:   "worker-1",
		TaskID:    "task-1",
		Kind:      SubAgentMailboxKindCompleted,
		Summary:   "finished review",
	}}
	a.turn.InLengthRecovery = true
	a.turn.LengthRecoveryCount = 1
	a.turn.LastTruncatedToolName = tools.NameShell
	a.turn.OversizeRecoveryCount = 2
	a.pendingRecoveryPrompt = lengthRecoveryPrompt(tools.NameShell)
	a.setPendingCompactionResume(&recovery.PendingCompactionResume{
		Kind:           string(compactionResumeLengthRecovery),
		Mode:           compactionResumeModeResume,
		RecoveryPrompt: lengthRecoveryPrompt(tools.NameShell),
	})

	a.handleLLMResponse(Event{Type: EventLLMResponse, TurnID: a.turn.ID, Payload: invalidToolCallResponse("stop")})

	if a.turn == nil {
		t.Fatal("turn unexpectedly cleared")
	}
	if a.turn.MalformedCount != 1 {
		t.Fatalf("MalformedCount = %d, want 1", a.turn.MalformedCount)
	}
	if a.turn.InLengthRecovery || a.turn.LengthRecoveryCount != 0 || a.turn.LastTruncatedToolName != "" {
		t.Fatalf("length recovery state = (%v, %d, %q), want cleared", a.turn.InLengthRecovery, a.turn.LengthRecoveryCount, a.turn.LastTruncatedToolName)
	}
	if a.turn.OversizeRecoveryCount != 2 {
		t.Fatalf("OversizeRecoveryCount = %d, want the unrelated budget preserved", a.turn.OversizeRecoveryCount)
	}
	if a.pendingCompactionResume != nil {
		t.Fatalf("pendingCompactionResume = %#v, want cleared", a.pendingCompactionResume)
	}
	if a.turn.PendingToolCalls.Load() != 0 || len(a.turn.toolExecutionBatches) != 0 {
		t.Fatalf("invalid tool calls were scheduled: pending=%d batches=%d", a.turn.PendingToolCalls.Load(), len(a.turn.toolExecutionBatches))
	}

	request, tuning := waitForProviderRequest(t, provider, 1)
	if tuning.OpenAI.ParallelToolCalls == nil || *tuning.OpenAI.ParallelToolCalls {
		t.Fatalf("parallel_tool_calls = %#v, want false on the correction retry", tuning.OpenAI.ParallelToolCalls)
	}
	assertInvalidToolCallCorrection(t, request)
	var queuedInput, mailbox bool
	for _, msg := range request {
		if strings.Contains(msg.Content, "cut off by the output limit") {
			t.Fatalf("retry request still carries the length-recovery prompt: %q", msg.Content)
		}
		if msg.Role == message.RoleUser && strings.Contains(msg.Content, "queued follow-up") {
			queuedInput = true
		}
		if strings.Contains(msg.Content, "finished review") {
			mailbox = true
		}
	}
	if !queuedInput {
		t.Fatalf("retry request lost queued user input: %#v", request)
	}
	if !mailbox {
		t.Fatalf("retry request lost the pending mailbox batch: %#v", request)
	}
	if a.pendingRecoveryPrompt != "" {
		t.Fatalf("correction prompt was not consumed by the retry request: %q", a.pendingRecoveryPrompt)
	}
}

func TestMainAgentInvalidToolCallsAbortWithAccurateError(t *testing.T) {
	t.Parallel()
	a, provider := scenarioAgent(t, scriptedStreamCall{resp: &message.Response{Content: "ok", StopReason: "stop"}})
	a.newTurn("")
	a.turn.MalformedCount = maxMalformedToolCalls - 1
	a.turn.malformedNoValidCallCount = maxMalformedToolCalls - 1

	a.handleLLMResponse(Event{Type: EventLLMResponse, TurnID: a.turn.ID, Payload: invalidToolCallResponse("stop")})

	var gotErr error
	for len(a.outputCh) > 0 {
		if errEvt, ok := (<-a.outputCh).(ErrorEvent); ok {
			gotErr = errEvt.Err
			break
		}
	}
	if gotErr == nil {
		t.Fatal("expected an error event after the threshold")
	}
	if !strings.Contains(gotErr.Error(), "no valid client tool call") {
		t.Fatalf("error %q does not name the invalid tool-call failure", gotErr)
	}
	if !strings.Contains(gotErr.Error(), "3 times") {
		t.Fatalf("error %q does not report the consecutive attempt count", gotErr)
	}
	if strings.Contains(strings.ToLower(gotErr.Error()), "truncat") {
		t.Fatalf("error %q still claims output truncation", gotErr)
	}
	if strings.Contains(strings.ToLower(gotErr.Error()), "no tool was executed") {
		t.Fatalf("error %q makes an unverifiable execution claim", gotErr)
	}
	if a.turn != nil {
		t.Fatal("expected the turn to stop after the threshold")
	}
	if a.pendingRecoveryPrompt != "" {
		t.Fatal("aborted turn must not queue another retry")
	}
	if messages, tunes := provider.snapshot(); len(messages) != 0 || len(tunes) != 0 {
		t.Fatalf("aborted turn dispatched a retry request: %#v", messages)
	}
	for _, msg := range a.ctxMgr.Snapshot() {
		if msg.Role == message.RoleAssistant && len(msg.ToolCalls) > 0 {
			t.Fatalf("invalid tool calls were persisted or scheduled: %#v", msg)
		}
	}
}

func TestMainAgentMixedMalformedResponsesAbortWithAccurateError(t *testing.T) {
	t.Parallel()
	a, provider := scenarioAgent(t, scriptedStreamCall{resp: &message.Response{Content: "ok", StopReason: "stop"}})
	a.newTurn("")
	a.turn.MalformedCount = maxMalformedToolCalls - 1
	a.turn.malformedTruncatedCallCount = 1
	a.turn.malformedNoValidCallCount = 1

	a.handleLLMResponse(Event{Type: EventLLMResponse, TurnID: a.turn.ID, Payload: invalidToolCallResponse("stop")})

	var gotErr error
	for len(a.outputCh) > 0 {
		if errEvt, ok := (<-a.outputCh).(ErrorEvent); ok {
			gotErr = errEvt.Err
			break
		}
	}
	if gotErr == nil {
		t.Fatal("expected an error event after the threshold")
	}
	if !strings.Contains(gotErr.Error(), "1 with output truncation") || !strings.Contains(gotErr.Error(), "2 with no valid client tool call") {
		t.Fatalf("mixed failure error %q does not report both failure kinds", gotErr)
	}
	if strings.Contains(gotErr.Error(), "no valid client tool call 3 times") || strings.Contains(gotErr.Error(), "0 with") {
		t.Fatalf("mixed failure error %q falsely describes every attempt as fully invalid", gotErr)
	}
	if a.turn != nil {
		t.Fatal("expected the turn to stop after the threshold")
	}
	if messages, tunes := provider.snapshot(); len(messages) != 0 || len(tunes) != 0 {
		t.Fatalf("aborted turn dispatched a retry request: %#v", messages)
	}
}

func TestMainAgentAcceptedToolCallsKeepTheirCalls(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		payload *LLMResponsePayload
		wantIDs []string
	}{
		{
			name: "mixed",
			payload: &LLMResponsePayload{
				Content: "Partial response",
				ToolCalls: []message.ToolCall{
					{ID: "bad-1", Name: tools.NameShell, Args: json.RawMessage(llm.MalformedArgsSentinel)},
					{ID: "good-1", Name: tools.NameRead, Args: json.RawMessage(`{"path":"README.md"}`)},
				},
				StopReason: "stop",
			},
			wantIDs: []string{"good-1"},
		},
		{
			name: "parallel",
			payload: &LLMResponsePayload{
				ToolCalls: []message.ToolCall{
					{ID: "call-1", Name: tools.NameRead, Args: json.RawMessage(`{"path":"a.txt"}`)},
					{ID: "call-2", Name: tools.NameRead, Args: json.RawMessage(`{"path":"b.txt"}`)},
				},
				StopReason: "tool_calls",
			},
			wantIDs: []string{"call-1", "call-2"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newTestMainAgent(t, t.TempDir())
			a.newTurn("")
			a.handleLLMResponse(Event{Type: EventLLMResponse, TurnID: a.turn.ID, Payload: tc.payload})
			if a.turn == nil {
				t.Fatal("turn unexpectedly cleared")
			}
			if a.pendingRecoveryPrompt != "" {
				t.Fatalf("accepted response queued a correction retry: %q", a.pendingRecoveryPrompt)
			}
			if a.turn.MalformedCount != 0 {
				t.Fatalf("MalformedCount = %d, want 0", a.turn.MalformedCount)
			}
			snapshot := a.ctxMgr.Snapshot()
			if len(snapshot) == 0 {
				t.Fatal("expected the accepted assistant message in context")
			}
			last := snapshot[len(snapshot)-1]
			if len(last.ToolCalls) != len(tc.wantIDs) {
				t.Fatalf("accepted tool calls = %+v, want %v", last.ToolCalls, tc.wantIDs)
			}
			for i, id := range tc.wantIDs {
				if last.ToolCalls[i].ID != id {
					t.Fatalf("accepted tool calls = %+v, want %v", last.ToolCalls, tc.wantIDs)
				}
			}
		})
	}
}

func TestSubAgentInvalidToolCallsRetryCarriesCorrectionAndSerializesParallel(t *testing.T) {
	t.Parallel()
	_, sub := newMixedBatchTestSubAgent(t)
	provider := installRecordingSubProvider(t, sub,
		scriptedStreamCall{resp: &message.Response{Content: "ok", StopReason: "stop"}},
		scriptedStreamCall{resp: &message.Response{Content: "ok again", StopReason: "stop"}},
	)

	sub.handleLLMResponse(&llmResult{
		turnID: sub.turn.ID,
		resp: &message.Response{
			Content:    "Partial response",
			ToolCalls:  []message.ToolCall{{ID: "call-1", Name: tools.NameShell, Args: json.RawMessage(llm.MalformedArgsSentinel)}},
			StopReason: "stop",
		},
	})

	if sub.turn == nil {
		t.Fatal("turn unexpectedly cleared")
	}
	if sub.turn.MalformedCount != 1 {
		t.Fatalf("MalformedCount = %d, want 1", sub.turn.MalformedCount)
	}
	if sub.turn.PendingToolCalls.Load() != 0 || len(sub.turn.toolExecutionBatches) != 0 {
		t.Fatalf("invalid tool calls were scheduled: pending=%d batches=%d", sub.turn.PendingToolCalls.Load(), len(sub.turn.toolExecutionBatches))
	}

	result := waitForSubAgentLLMResult(t, sub, time.Second)
	if result.err != nil {
		t.Fatalf("correction retry failed: %v", result.err)
	}
	request, tuning := waitForProviderRequest(t, provider, 1)
	if tuning.OpenAI.ParallelToolCalls == nil || *tuning.OpenAI.ParallelToolCalls {
		t.Fatalf("parallel_tool_calls = %#v, want false on the correction retry", tuning.OpenAI.ParallelToolCalls)
	}
	assertInvalidToolCallCorrection(t, request)

	sub.llmWG.Wait()
	assertNoInvalidToolCallCorrection(t, sub.ctxMgr.Snapshot())
	if sub.turn.pendingInvalidToolCallPrompt != "" {
		t.Fatalf("correction prompt was not consumed by the retry request: %q", sub.turn.pendingInvalidToolCallPrompt)
	}

	sub.asyncCallLLMWithFlightMarked(sub.turn)
	result = waitForSubAgentLLMResult(t, sub, time.Second)
	if result.err != nil {
		t.Fatalf("follow-up request failed: %v", result.err)
	}
	sub.llmWG.Wait()
	messages, tunes := provider.snapshot()
	if len(messages) != 2 || len(tunes) != 2 {
		t.Fatalf("recorded requests = %d/%d, want 2/2", len(messages), len(tunes))
	}
	assertNoInvalidToolCallCorrection(t, messages[1])
	if tunes[1].OpenAI.ParallelToolCalls != nil {
		t.Fatalf("serialized tuning leaked into the following request: %#v", tunes[1].OpenAI.ParallelToolCalls)
	}
}

func TestSubAgentTruncatedInvalidToolCallsKeepExistingRetry(t *testing.T) {
	t.Parallel()
	_, sub := newMixedBatchTestSubAgent(t)
	provider := installRecordingSubProvider(t, sub, scriptedStreamCall{resp: &message.Response{Content: "ok", StopReason: "stop"}})

	sub.handleLLMResponse(&llmResult{
		turnID: sub.turn.ID,
		resp: &message.Response{
			Content:    "Partial response",
			ToolCalls:  []message.ToolCall{{ID: "call-1", Name: tools.NameShell, Args: json.RawMessage(llm.MalformedArgsSentinel)}},
			StopReason: "length",
		},
	})

	if sub.turn == nil {
		t.Fatal("turn unexpectedly cleared")
	}
	if sub.turn.MalformedCount != 1 {
		t.Fatalf("MalformedCount = %d, want 1", sub.turn.MalformedCount)
	}
	result := waitForSubAgentLLMResult(t, sub, time.Second)
	if result.err != nil {
		t.Fatalf("truncated retry failed: %v", result.err)
	}
	request, tuning := waitForProviderRequest(t, provider, 1)
	assertNoInvalidToolCallCorrection(t, request)
	if tuning.OpenAI.ParallelToolCalls != nil {
		t.Fatalf("truncated retry forcibly serialized parallel tool calls: %#v", tuning.OpenAI.ParallelToolCalls)
	}
}

func TestSubAgentInvalidToolCallsAbortWithAccurateError(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	provider := installRecordingSubProvider(t, sub, scriptedStreamCall{resp: &message.Response{Content: "ok", StopReason: "stop"}})
	sub.turn.MalformedCount = maxMalformedToolCalls - 1
	sub.turn.malformedNoValidCallCount = maxMalformedToolCalls - 1

	sub.handleLLMResponse(&llmResult{
		turnID: sub.turn.ID,
		resp: &message.Response{
			Content:    "Partial response",
			ToolCalls:  []message.ToolCall{{ID: "call-1", Name: tools.NameShell, Args: json.RawMessage(llm.MalformedArgsSentinel)}},
			StopReason: "stop",
		},
	})

	var gotErr error
	deadline := time.After(time.Second)
	for gotErr == nil {
		select {
		case evt := <-parent.eventCh:
			if evt.Type == EventAgentError {
				gotErr, _ = evt.Payload.(error)
			}
		case <-deadline:
			t.Fatal("timed out waiting for the SubAgent error event")
		}
	}
	if !strings.Contains(gotErr.Error(), "no valid client tool call") {
		t.Fatalf("error %q does not name the invalid tool-call failure", gotErr)
	}
	if !strings.Contains(gotErr.Error(), "3 times") {
		t.Fatalf("error %q does not report the consecutive attempt count", gotErr)
	}
	if strings.Contains(strings.ToLower(gotErr.Error()), "truncat") {
		t.Fatalf("error %q still claims output truncation", gotErr)
	}
	if strings.Contains(strings.ToLower(gotErr.Error()), "no tool was executed") {
		t.Fatalf("error %q makes an unverifiable execution claim", gotErr)
	}
	if sub.turn.PendingToolCalls.Load() != 0 || len(sub.turn.toolExecutionBatches) != 0 {
		t.Fatalf("invalid tool calls were scheduled: pending=%d batches=%d", sub.turn.PendingToolCalls.Load(), len(sub.turn.toolExecutionBatches))
	}
	if messages, tunes := provider.snapshot(); len(messages) != 0 || len(tunes) != 0 {
		t.Fatalf("aborted SubAgent dispatched a retry request: %#v", messages)
	}
}

func TestSubAgentMixedMalformedResponsesAbortWithAccurateError(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	provider := installRecordingSubProvider(t, sub, scriptedStreamCall{resp: &message.Response{Content: "ok", StopReason: "stop"}})
	sub.turn.MalformedCount = maxMalformedToolCalls - 1
	sub.turn.malformedTruncatedCallCount = 1
	sub.turn.malformedNoValidCallCount = 1

	sub.handleLLMResponse(&llmResult{
		turnID: sub.turn.ID,
		resp: &message.Response{
			Content:    "Partial response",
			ToolCalls:  []message.ToolCall{{ID: "call-1", Name: tools.NameShell, Args: json.RawMessage(llm.MalformedArgsSentinel)}},
			StopReason: "stop",
		},
	})

	var gotErr error
	deadline := time.After(time.Second)
	for gotErr == nil {
		select {
		case evt := <-parent.eventCh:
			if evt.Type == EventAgentError {
				gotErr, _ = evt.Payload.(error)
			}
		case <-deadline:
			t.Fatal("timed out waiting for the SubAgent error event")
		}
	}
	if !strings.Contains(gotErr.Error(), "1 with output truncation") || !strings.Contains(gotErr.Error(), "2 with no valid client tool call") {
		t.Fatalf("mixed failure error %q does not report both failure kinds", gotErr)
	}
	if strings.Contains(gotErr.Error(), "no valid client tool call 3 times") {
		t.Fatalf("mixed failure error %q falsely describes every attempt as fully invalid", gotErr)
	}
	if messages, tunes := provider.snapshot(); len(messages) != 0 || len(tunes) != 0 {
		t.Fatalf("aborted SubAgent dispatched a retry request: %#v", messages)
	}
}
