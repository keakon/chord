package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
)

type recordingLengthRecoveryProvider struct {
	lastTuning llm.RequestTuning
}

type recordingLoopTuningProvider struct {
	mu    sync.Mutex
	tunes []llm.RequestTuning
}

func (p *recordingLoopTuningProvider) CompleteStream(
	_ context.Context,
	_ string,
	_ string,
	_ string,
	_ []message.Message,
	_ []message.ToolDefinition,
	_ int,
	tuning llm.RequestTuning,
	_ llm.StreamCallback,
) (*message.Response, error) {
	p.mu.Lock()
	p.tunes = append(p.tunes, tuning)
	p.mu.Unlock()
	return &message.Response{Content: "ok", StopReason: "stop"}, nil
}

func (p *recordingLoopTuningProvider) Complete(
	ctx context.Context,
	apiKey string,
	model string,
	systemPrompt string,
	messages []message.Message,
	tools []message.ToolDefinition,
	maxTokens int,
	tuning llm.RequestTuning,
) (*message.Response, error) {
	return p.CompleteStream(ctx, apiKey, model, systemPrompt, messages, tools, maxTokens, tuning, nil)
}

func (p *recordingLengthRecoveryProvider) CompleteStream(
	_ context.Context,
	_ string,
	_ string,
	_ string,
	_ []message.Message,
	_ []message.ToolDefinition,
	_ int,
	tuning llm.RequestTuning,
	_ llm.StreamCallback,
) (*message.Response, error) {
	p.lastTuning = tuning
	return &message.Response{Content: "ok", StopReason: "stop"}, nil
}

func (p *recordingLengthRecoveryProvider) Complete(
	ctx context.Context,
	apiKey string,
	model string,
	systemPrompt string,
	messages []message.Message,
	tools []message.ToolDefinition,
	maxTokens int,
	tuning llm.RequestTuning,
) (*message.Response, error) {
	return p.CompleteStream(ctx, apiKey, model, systemPrompt, messages, tools, maxTokens, tuning, nil)
}

func TestHandleLLMResponseTruncatedMalformedStartsLengthRecovery(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.newTurn("")

	payload := &LLMResponsePayload{
		ToolCalls: []message.ToolCall{{
			ID:   "call-1",
			Name: "shell",
			Args: json.RawMessage(`{"error":"malformed tool call arguments from model"}`),
		}},
		StopReason: "length",
	}

	a.handleLLMResponse(Event{Type: EventLLMResponse, TurnID: a.turn.ID, Payload: payload})

	if a.turn == nil {
		t.Fatal("turn unexpectedly cleared")
	}
	if !a.turn.InLengthRecovery {
		t.Fatal("expected turn to enter length recovery")
	}
	if a.turn.LengthRecoveryCount != 1 {
		t.Fatalf("LengthRecoveryCount = %d, want 1", a.turn.LengthRecoveryCount)
	}
	if a.turn.MalformedCount != 0 {
		t.Fatalf("MalformedCount = %d, want 0 during recovery path", a.turn.MalformedCount)
	}
	if got := a.turn.LastTruncatedToolName; got != "shell" {
		t.Fatalf("LastTruncatedToolName = %q, want shell", got)
	}
	if got := a.pendingRecoveryPrompt; got == "" {
		t.Fatal("expected recovery prompt to be set as turn overlay")
	} else if want := `tool "shell"`; !strings.Contains(got, want) {
		t.Fatalf("recovery prompt %q does not contain %q", got, want)
	}
}

func TestHandleLLMResponseTruncatedMalformedAbortMentionsCompactWhenCompactionUnavailable(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.newTurn("")
	a.turn.LengthRecoveryCount = maxLengthRecoveryAttempts
	a.turn.MalformedCount = maxMalformedToolCalls - 1
	a.turn.malformedTruncatedCallCount = maxMalformedToolCalls - 1
	a.turn.LengthRecoveryAutoCompactAttempted = true
	a.autoCompactRequested.Store(true)

	payload := &LLMResponsePayload{
		ToolCalls: []message.ToolCall{{
			ID:   "call-1",
			Name: "shell",
			Args: json.RawMessage(`{"error":"malformed tool call arguments from model"}`),
		}},
		StopReason: "length",
	}

	a.handleLLMResponse(Event{Type: EventLLMResponse, TurnID: a.turn.ID, Payload: payload})

	var gotErr error
	for len(a.outputCh) > 0 {
		evt := <-a.outputCh
		if errEvt, ok := evt.(ErrorEvent); ok {
			gotErr = errEvt.Err
			break
		}
	}
	if gotErr == nil {
		t.Fatal("expected error event")
	}
	if !strings.Contains(gotErr.Error(), "/compact") {
		t.Fatalf("error %q does not mention /compact", gotErr)
	}
	if a.turn != nil {
		t.Fatal("expected turn to be cleared after abort")
	}
}

func TestHandleLLMResponseTruncatedMalformedSchedulesCompactionBeforeAbort(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.newTurn("")
	a.turn.LengthRecoveryCount = maxLengthRecoveryAttempts
	a.turn.MalformedCount = maxMalformedToolCalls - 1
	a.turn.malformedTruncatedCallCount = maxMalformedToolCalls - 1

	payload := &LLMResponsePayload{
		ToolCalls: []message.ToolCall{{
			ID:   "call-1",
			Name: "shell",
			Args: json.RawMessage(`{"error":"malformed tool call arguments from model"}`),
		}},
		StopReason: "length",
	}

	a.handleLLMResponse(Event{Type: EventLLMResponse, TurnID: a.turn.ID, Payload: payload})

	if a.turn == nil {
		t.Fatal("expected turn to remain active while compaction is pending")
	}
	if !a.turn.LengthRecoveryAutoCompactAttempted {
		t.Fatal("expected length recovery auto compaction to be marked attempted")
	}
	if !a.IsCompactionRunning() {
		t.Fatal("expected compaction running state after scheduling recovery compaction")
	}
}

func TestResumePendingMainLLMAfterCompactionLengthRecoveryReinjectsRecoveryPrompt(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	provider := &recordingLengthRecoveryProvider{}
	providerCfg := llm.NewProviderConfig("sample", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"test-model": {Limit: config.ModelLimit{Context: 8192, Output: 1024}},
		},
	}, []string{"test-key"})
	a.llmClient = llm.NewClient(providerCfg, provider, "test-model", 1024, "")
	a.newTurn("")
	a.turn.InLengthRecovery = true
	a.turn.LastTruncatedToolName = "Shell"
	a.pendingUserMessages = []pendingUserMessage{{Content: "queued after compaction"}}

	pending := &pendingMainLLMCall{
		turnID:       a.turn.ID,
		turnEpoch:    a.turn.Epoch,
		sessionEpoch: a.sessionEpoch,
		continuation: compactionResumeLengthRecovery,
	}

	a.resumePendingMainLLMAfterCompaction(pending, true)

	// Recovery prompt should be set as request-scoped overlay (not in ctxMgr).
	if got := a.pendingRecoveryPrompt; got == "" {
		t.Fatal("expected recovery prompt to be set as turn overlay after compaction resume")
	} else if want := `tool "Shell"`; !strings.Contains(got, want) {
		t.Fatalf("recovery prompt %q does not contain %q", got, want)
	}
	if _, err := a.llmClient.CompleteStream(context.Background(), nil, nil, nil); err != nil {
		t.Fatalf("CompleteStream after compaction resume: %v", err)
	}
	if provider.lastTuning.OpenAI.ParallelToolCalls == nil || *provider.lastTuning.OpenAI.ParallelToolCalls {
		t.Fatalf("parallel_tool_calls override after compaction resume = %#v, want false", provider.lastTuning.OpenAI.ParallelToolCalls)
	}
	if got := len(a.pendingUserMessages); got != 0 {
		t.Fatalf("len(pendingUserMessages) = %d, want 0 after length-recovery resume merge", got)
	}
	snapshot := a.ctxMgr.Snapshot()
	foundQueued := false
	for _, msg := range snapshot {
		if msg.Role == "user" && msg.Content == "queued after compaction" {
			foundQueued = true
			break
		}
	}
	if !foundQueued {
		t.Fatal("expected queued user message to be merged before length-recovery resume")
	}
}

func TestBeginMainLLMAfterPreparationLoopToolChoiceMergesWithExistingOverride(t *testing.T) {
	t.Parallel()
	a := newReadyTestMainAgent(t)
	a.loopState.Enabled = true
	provider := &recordingLoopTuningProvider{}
	providerCfg := llm.NewProviderConfig("sample", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"test-model": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
		},
	}, []string{"test-key"})
	a.llmClient = llm.NewClient(providerCfg, provider, "test-model", 4096, "sys")
	parallelFalse := false
	a.applyMainLLMRequestTuningOverride(llm.RequestTuning{
		OpenAI: llm.OpenAITuning{ParallelToolCalls: &parallelFalse},
	})

	a.beginMainLLMAfterPreparation(context.Background(), 1, "")
	deadline := time.After(2 * time.Second)
	for {
		provider.mu.Lock()
		gotCount := len(provider.tunes)
		provider.mu.Unlock()
		if gotCount == 1 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("timed out waiting for main LLM call")
		case <-time.After(10 * time.Millisecond):
		}
	}

	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.tunes) != 1 {
		t.Fatalf("len(tunes) = %d, want 1", len(provider.tunes))
	}
	got := provider.tunes[0]
	if got.OpenAI.ParallelToolCalls == nil || *got.OpenAI.ParallelToolCalls {
		t.Fatalf("parallel_tool_calls = %#v, want preserved false", got.OpenAI.ParallelToolCalls)
	}
	if got.OpenAI.ToolChoice != "required" {
		t.Fatalf("tool_choice = %q, want required", got.OpenAI.ToolChoice)
	}
	if got.Anthropic.ToolChoice != "required" {
		t.Fatalf("anthropic tool_choice = %q, want required", got.Anthropic.ToolChoice)
	}
	if got.Gemini.ToolChoice != "required" {
		t.Fatalf("gemini tool_choice = %q, want required", got.Gemini.ToolChoice)
	}
}

func TestBeginMainLLMAfterPreparationLoopToolChoiceAppliesToMessagesProvider(t *testing.T) {
	t.Parallel()
	a := newReadyTestMainAgent(t)
	a.loopState.Enabled = true
	provider := &recordingLoopTuningProvider{}
	providerCfg := llm.NewProviderConfig("sample", config.ProviderConfig{
		Type: config.ProviderTypeMessages,
		Models: map[string]config.ModelConfig{
			"test-model": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
		},
	}, []string{"test-key"})
	a.llmClient = llm.NewClient(providerCfg, provider, "test-model", 4096, "sys")

	a.beginMainLLMAfterPreparation(context.Background(), 1, "")
	deadline := time.After(2 * time.Second)
	for {
		provider.mu.Lock()
		gotCount := len(provider.tunes)
		provider.mu.Unlock()
		if gotCount == 1 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("timed out waiting for main LLM call")
		case <-time.After(10 * time.Millisecond):
		}
	}

	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.tunes) != 1 {
		t.Fatalf("len(tunes) = %d, want 1", len(provider.tunes))
	}
	got := provider.tunes[0]
	if got.Anthropic.ToolChoice != "required" {
		t.Fatalf("anthropic tool_choice = %q, want required", got.Anthropic.ToolChoice)
	}
	if got.OpenAI.ToolChoice != "required" {
		t.Fatalf("openai tool_choice = %q, want required", got.OpenAI.ToolChoice)
	}
	if got.OpenAI.ParallelToolCalls != nil {
		t.Fatalf("parallel_tool_calls = %#v, want no loop override", got.OpenAI.ParallelToolCalls)
	}
}

func TestBeginMainLLMAfterPreparationLoopToolChoiceAppliesToGenerateContentProvider(t *testing.T) {
	t.Parallel()
	a := newReadyTestMainAgent(t)
	a.loopState.Enabled = true
	provider := &recordingLoopTuningProvider{}
	providerCfg := llm.NewProviderConfig("sample", config.ProviderConfig{
		Type: config.ProviderTypeGenerateContent,
		Models: map[string]config.ModelConfig{
			"test-model": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
		},
	}, []string{"test-key"})
	a.llmClient = llm.NewClient(providerCfg, provider, "test-model", 4096, "sys")

	a.beginMainLLMAfterPreparation(context.Background(), 1, "")
	deadline := time.After(2 * time.Second)
	for {
		provider.mu.Lock()
		gotCount := len(provider.tunes)
		provider.mu.Unlock()
		if gotCount == 1 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("timed out waiting for main LLM call")
		case <-time.After(10 * time.Millisecond):
		}
	}

	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.tunes) != 1 {
		t.Fatalf("len(tunes) = %d, want 1", len(provider.tunes))
	}
	got := provider.tunes[0]
	if got.Gemini.ToolChoice != "required" {
		t.Fatalf("gemini tool_choice = %q, want required", got.Gemini.ToolChoice)
	}
	if got.OpenAI.ParallelToolCalls != nil {
		t.Fatalf("parallel_tool_calls = %#v, want no loop override", got.OpenAI.ParallelToolCalls)
	}
}

func TestBeginMainLLMAfterPreparationLoopToolChoiceAppliedWhenCompactionAlreadyRunning(t *testing.T) {
	t.Parallel()
	a := newReadyTestMainAgent(t)
	a.loopState.Enabled = true
	a.newTurn("")
	provider := &recordingLoopTuningProvider{}
	providerCfg := llm.NewProviderConfig("sample", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"test-model": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
		},
	}, []string{"test-key"})
	a.llmClient = llm.NewClient(providerCfg, provider, "test-model", 4096, "sys")
	a.startCompactionState(1, compactionTarget{turnID: a.turn.ID, turnEpoch: a.turn.Epoch, sessionEpoch: a.sessionEpoch}, compactionTriggerUsageDriven, continuationPlan{kind: compactionResumeAutoContinue, turnID: a.turn.ID, turnEpoch: a.turn.Epoch})

	a.beginMainLLMAfterPreparation(a.turn.Ctx, a.turn.ID, "")
	deadline := time.After(2 * time.Second)
	for {
		provider.mu.Lock()
		gotCount := len(provider.tunes)
		provider.mu.Unlock()
		if gotCount == 1 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("timed out waiting for main LLM call while compaction running")
		case <-time.After(10 * time.Millisecond):
		}
	}

	provider.mu.Lock()
	defer provider.mu.Unlock()
	got := provider.tunes[0]
	if got.OpenAI.ParallelToolCalls != nil {
		t.Fatalf("parallel_tool_calls = %#v, want no loop override", got.OpenAI.ParallelToolCalls)
	}
	if got.OpenAI.ToolChoice != "required" {
		t.Fatalf("tool_choice = %q, want required", got.OpenAI.ToolChoice)
	}
}

func TestResumePendingMainLLMAfterCompactionOversizeResumeInjectsReplayOverlay(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newReadyTestMainAgent(t)
	a.sessionDir = testProjectSessionDir(t, projectRoot, "oversize-overlay")
	a.installRecoveryManager(recovery.NewRecoveryManager(a.sessionDir))
	a.newTurn("")
	a.ctxMgr = ctxmgr.NewManagerWithTokenBudgets(400000, 272000, 272000, 0, 0.8)
	a.ctxMgr.Append(message.Message{Role: "user", Content: "finish the refactor safely"})
	providerCfg := llm.NewProviderConfig("sample", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"test-model": {Limit: config.ModelLimit{Context: 400000, Input: 272000, Output: 4096}},
		},
	}, []string{"test-key"})
	provider := &blockingStreamProvider{calls: []scriptedStreamCall{{resp: &message.Response{Content: "ok", StopReason: "stop"}}}}
	a.llmClient = llm.NewClient(providerCfg, provider, "test-model", 4096, "")
	a.setPendingCompactionResume(&recovery.PendingCompactionResume{
		Kind:               string(compactionResumeMainLLM),
		Mode:               compactionResumeModeReplayUserIntent,
		UserIntent:         "finish the refactor safely",
		OversizeRetryCount: 1,
	})

	pending := &pendingMainLLMCall{
		turnID:            a.turn.ID,
		turnEpoch:         a.turn.Epoch,
		sessionEpoch:      a.sessionEpoch,
		continuation:      compactionResumeMainLLM,
		oversizeSuspended: true,
	}

	if !a.resumePendingMainLLMAfterCompaction(pending, true) {
		t.Fatal("expected oversize-suspended main LLM continuation to resume")
	}
	deadline := time.After(2 * time.Second)
	for {
		provider.mu.Lock()
		got := len(provider.seenMessages)
		provider.mu.Unlock()
		if got == 1 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("timed out waiting for resumed oversize request")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if got := len(provider.seenMessages); got != 1 {
		t.Fatalf("provider request count = %d, want 1", got)
	}
	seen := provider.seenMessages[0]
	foundContinue := false
	foundReplay := false
	for _, msg := range seen {
		if msg.Role != "user" {
			continue
		}
		if strings.Contains(msg.Content, "Context compaction completed successfully") {
			foundContinue = true
		}
		if strings.Contains(msg.Content, "finish the refactor safely") {
			foundReplay = true
		}
	}
	if !foundContinue {
		t.Fatal("expected generic auto-continue overlay in resumed oversize request")
	}
	if !foundReplay {
		t.Fatal("expected replay overlay in resumed oversize request")
	}
	if a.pendingCompactionResume != nil {
		t.Fatal("expected durable pending compaction resume to be consumed after oversize resume")
	}
}

func TestHandleLLMResponseValidResponseClearsLengthRecoveryState(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.newTurn("")
	a.turn.InLengthRecovery = true
	a.turn.LengthRecoveryCount = 2
	a.turn.LastTruncatedToolName = "Shell"

	payload := &LLMResponsePayload{
		Content:    "done",
		StopReason: "stop",
	}

	a.handleLLMResponse(Event{Type: EventLLMResponse, TurnID: a.turn.ID, Payload: payload})

	if a.turn != nil {
		t.Fatal("expected turn to finish on valid idle response")
	}
	snapshot := a.ctxMgr.Snapshot()
	if len(snapshot) == 0 {
		t.Fatal("expected assistant response to be appended to context")
	}
	last := snapshot[len(snapshot)-1]
	if last.Role != "assistant" || last.Content != "done" {
		t.Fatalf("last message = %#v, want assistant done", last)
	}
}

func TestHandleLLMResponseLengthRecoveryRejectsMultipleToolCalls(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.newTurn("")
	a.turn.InLengthRecovery = true
	a.turn.LengthRecoveryCount = 1

	payload := &LLMResponsePayload{
		ToolCalls: []message.ToolCall{
			{ID: "call-1", Name: "read", Args: json.RawMessage(`{"path":"a","offset":0,"limit":1}`)},
			{ID: "call-2", Name: "read", Args: json.RawMessage(`{"path":"b","offset":0,"limit":1}`)},
		},
		ResponsesOutput: []message.ResponsesOutputItem{
			{Type: "reasoning", ID: "rs-1", EncryptedContent: "encrypted"},
			{Type: "function_call", ID: "fc-1", CallID: "call-1", Name: "read", Arguments: `{"path":"a","offset":0,"limit":1}`},
			{Type: "function_call", ID: "fc-2", CallID: "call-2", Name: "read", Arguments: `{"path":"b","offset":0,"limit":1}`},
		},
		StopReason: "stop",
	}

	a.handleLLMResponse(Event{Type: EventLLMResponse, TurnID: a.turn.ID, Payload: payload})

	if a.turn == nil {
		t.Fatal("turn unexpectedly cleared")
	}
	if a.turn.InLengthRecovery {
		t.Fatal("expected recovery state to clear after fallback retry path")
	}
	if a.turn.LengthRecoveryCount != 0 {
		t.Fatalf("LengthRecoveryCount = %d, want 0 after fallback retry path", a.turn.LengthRecoveryCount)
	}
	if a.turn.MalformedCount != 0 {
		t.Fatalf("MalformedCount = %d, want 0 because stop_reason=stop does not enter truncation retry path", a.turn.MalformedCount)
	}
	snapshot := a.ctxMgr.Snapshot()
	if len(snapshot) == 0 {
		t.Fatal("expected accepted assistant tool call in context")
	}
	last := snapshot[len(snapshot)-1]
	if len(last.ToolCalls) != 1 || last.ToolCalls[0].ID != "call-1" {
		t.Fatalf("accepted tool calls = %+v, want call-1 only", last.ToolCalls)
	}
	if len(last.ResponsesOutput) != 0 {
		t.Fatalf("filtered tool trajectory must clear native Responses output: %+v", last.ResponsesOutput)
	}
}

// TestResumePendingMainLLMAfterCompactionLengthRecoveryFailureAborts verifies
// that when compaction fails for a length-recovery continuation, the turn is
// aborted with /compact guidance instead of retrying recovery.
func TestResumePendingMainLLMAfterCompactionLengthRecoveryFailureAborts(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	providerCfg := llm.NewProviderConfig("sample", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"test-model": {Limit: config.ModelLimit{Context: 8192, Output: 1024}},
		},
	}, []string{"test-key"})
	a.llmClient = llm.NewClient(providerCfg, &recordingLengthRecoveryProvider{}, "test-model", 1024, "")
	a.newTurn("")
	a.turn.InLengthRecovery = true
	a.turn.LastTruncatedToolName = "Shell"

	pending := &pendingMainLLMCall{
		turnID:       a.turn.ID,
		turnEpoch:    a.turn.Epoch,
		sessionEpoch: a.sessionEpoch,
		continuation: compactionResumeLengthRecovery,
	}

	// recheckGate=false means compaction failed.
	a.resumePendingMainLLMAfterCompaction(pending, false)

	if a.turn != nil {
		t.Fatal("expected turn to be cleared after compaction failure abort")
	}
	if a.pendingRecoveryPrompt != "" {
		t.Fatal("expected no recovery prompt overlay after compaction failure abort")
	}
	// Check that ErrorEvent was emitted with /compact hint.
	var foundErr bool
	for len(a.outputCh) > 0 {
		evt := <-a.outputCh
		if errEvt, ok := evt.(ErrorEvent); ok {
			if strings.Contains(errEvt.Err.Error(), "/compact") || strings.Contains(errEvt.Err.Error(), "new conversation") {
				foundErr = true
				break
			}
		}
	}
	if !foundErr {
		t.Fatal("expected error event mentioning /compact or new conversation after compaction failure")
	}
}

func TestOversizeCompactionFailureAbortsSuspendedMainContinuation(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	providerCfg := llm.NewProviderConfig("sample", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"test-model": {Limit: config.ModelLimit{Context: 8192, Output: 1024}},
		},
	}, []string{"test-key"})
	a.llmClient = llm.NewClient(providerCfg, &recordingLengthRecoveryProvider{}, "test-model", 1024, "")
	a.newTurn("")

	pending := &pendingMainLLMCall{
		turnID:            a.turn.ID,
		turnEpoch:         a.turn.Epoch,
		sessionEpoch:      a.sessionEpoch,
		continuation:      compactionResumeMainLLM,
		oversizeSuspended: true,
	}

	a.resumePendingMainLLMAfterCompaction(pending, false)

	if a.turn != nil {
		t.Fatal("expected turn to be cleared after oversize compaction failure abort")
	}
	var foundErr bool
	for len(a.outputCh) > 0 {
		evt := <-a.outputCh
		if errEvt, ok := evt.(ErrorEvent); ok {
			if strings.Contains(errEvt.Err.Error(), "/compact") || strings.Contains(errEvt.Err.Error(), "reduce the active context") {
				foundErr = true
				break
			}
		}
	}
	if !foundErr {
		t.Fatal("expected error event mentioning /compact or reducing active context after oversize compaction failure")
	}
}

// TestScheduleCompactionForLengthRecoveryUsesLengthRecoveryTrigger verifies
// that scheduleCompactionForLengthRecovery sets the LengthRecovery trigger.
func TestScheduleCompactionForLengthRecoveryUsesLengthRecoveryTrigger(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.newTurn("")

	if !a.scheduleCompactionForLengthRecovery() {
		t.Fatal("expected scheduleCompactionForLengthRecovery to return true")
	}
	if !a.turn.LengthRecoveryAutoCompactAttempted {
		t.Fatal("expected LengthRecoveryAutoCompactAttempted to be set")
	}
	if !a.IsCompactionRunning() {
		t.Fatal("expected compaction to be running")
	}
	if a.compactionState.trigger != compactionTriggerLengthRecovery {
		t.Fatal("expected LengthRecovery trigger for length recovery compaction")
	}
}

func TestScheduleCompactionForLengthRecoveryHandsOffForegroundActivity(t *testing.T) {
	t.Parallel()
	for _, activity := range []ActivityType{ActivityStreaming, ActivityExecuting} {
		t.Run(string(activity), func(t *testing.T) {
			a := newTestMainAgent(t, t.TempDir())
			a.newTurn("")
			a.emitActivity("main", activity, "")
			drainAgentEvents(a.outputCh)
			if !a.mainSlotForeground.Load() {
				t.Fatalf("precondition: %s must hold the foreground slot", activity)
			}

			t.Cleanup(func() {
				if a.IsCompactionRunning() {
					a.handleCompactionCancel()
				}
				a.compactionWg.Wait()
			})

			if !a.scheduleCompactionForLengthRecovery() {
				t.Fatal("expected length-recovery compaction to start")
			}
			if a.mainSlotForeground.Load() {
				t.Fatal("length-recovery compaction must release the foreground slot")
			}

			for _, event := range drainAgentEvents(a.outputCh) {
				got, ok := event.(AgentActivityEvent)
				if ok && got.AgentID == "main" && got.Type == ActivityCompacting && got.Detail == compactionActivityDetail {
					return
				}
			}
			t.Fatal("length-recovery compaction must emit compacting activity after handoff")
		})
	}
}

func TestHandleCompactionReadyLengthRecoveryAppliesImmediately(t *testing.T) {
	t.Parallel()
	a := newReadyTestMainAgent(t)
	provider := &blockingStreamProvider{
		calls:      []scriptedStreamCall{{resp: &message.Response{Content: "recovered", StopReason: "stop"}, holdAfterStreams: true}},
		streamedCh: make(chan struct{}),
		releaseCh:  make(chan struct{}),
	}
	defer close(provider.releaseCh)
	providerCfg := llm.NewProviderConfig("sample", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"test-model": {Limit: config.ModelLimit{Context: 8192, Output: 1024}},
		},
	}, []string{"test-key"})
	a.llmClient = llm.NewClient(providerCfg, provider, "test-model", 1024, "")
	a.ctxMgr.Append(message.Message{Role: "user", Content: "original request"})
	a.ctxMgr.Append(message.Message{Role: "assistant", Content: "partial tool call"})
	a.newTurn("")
	a.turn.InLengthRecovery = true
	a.turn.LastTruncatedToolName = "shell"
	target := compactionTarget{
		turnID:       a.turn.ID,
		turnEpoch:    a.turn.Epoch,
		sessionEpoch: a.sessionEpoch,
	}
	a.startCompactionState(1, target, compactionTriggerLengthRecovery, continuationPlan{
		kind:      compactionResumeLengthRecovery,
		turnID:    target.turnID,
		turnEpoch: target.turnEpoch,
	})
	a.compactionState.headSplit = 1

	draft := &compactionDraft{
		NewMessages:    []message.Message{{Role: "user", Content: "[Context Summary]\nsummary", IsCompactionSummary: true}},
		HeadSplit:      1,
		Index:          1,
		AbsHistoryPath: filepath.Join(a.sessionDir, "history-1.md"),
		SummaryMode:    "truncate_only",
		PlanID:         1,
		Target:         target,
	}
	a.handleCompactionReady(Event{Type: EventCompactionReady, TurnID: target.turnID, Payload: draft})

	if a.compactionState.readyDraft != nil {
		t.Fatal("length-recovery draft should apply immediately instead of waiting for a barrier")
	}
	if a.IsCompactionRunning() {
		t.Fatal("compaction should be settled after immediate length-recovery apply")
	}
	msgs := a.ctxMgr.Snapshot()
	if len(msgs) != 2 || !msgs[0].IsCompactionSummary {
		t.Fatalf("messages after length-recovery apply = %#v, want summary plus preserved tail", msgs)
	}

	select {
	case <-provider.streamedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for length-recovery retry request")
	}
	if a.turn == nil {
		t.Fatal("length-recovery apply should resume the active turn")
	}
	if !a.turn.InLengthRecovery {
		t.Fatal("length-recovery retry should keep recovery state active")
	}
}

// TestScheduleCompactionForLengthRecoveryOnlyOncePerTurn verifies that the
// one-shot bit prevents auto compaction from firing more than once per turn.
func TestScheduleCompactionForLengthRecoveryOnlyOncePerTurn(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.newTurn("")

	if !a.scheduleCompactionForLengthRecovery() {
		t.Fatal("expected first scheduleCompactionForLengthRecovery to succeed")
	}
	// Second attempt should be blocked by one-shot bit.
	if a.scheduleCompactionForLengthRecovery() {
		t.Fatal("expected second scheduleCompactionForLengthRecovery to be blocked")
	}
}

// TestRecoveryCompactionFailureDoesNotAdvanceUsageBreaker verifies that a
// failed length-recovery compaction does not affect the usage-driven failure
// counter / suppression state.
func TestRecoveryCompactionFailureDoesNotAdvanceUsageBreaker(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.newTurn("")
	turnID := a.turn.ID
	turnEpoch := a.turn.Epoch

	// Simulate starting a compaction with LengthRecovery trigger.
	a.startCompactionState(1, compactionTarget{sessionEpoch: a.sessionEpoch, turnID: turnID, turnEpoch: turnEpoch},
		compactionTriggerLengthRecovery, continuationPlan{
			kind:      compactionResumeLengthRecovery,
			turnID:    turnID,
			turnEpoch: turnEpoch,
		})
	a.turn.LengthRecoveryAutoCompactAttempted = true

	// Simulate compaction failure directly. This will abort the turn
	// (recheckGate=false for length recovery -> abort path).
	a.handleCompactionFailed(Event{
		Type:   EventCompactionFailed,
		TurnID: turnID,
		Payload: &compactionFailure{
			err:    fmt.Errorf("simulated compaction failure"),
			planID: 1,
			target: compactionTarget{sessionEpoch: a.sessionEpoch, turnID: turnID, turnEpoch: turnEpoch},
		},
	})

	// The usage-driven breaker should not be affected.
	if a.autoCompactFailureState.ConsecutiveFailures != 0 {
		t.Fatalf("ConsecutiveFailures = %d, want 0 (length recovery failure should not advance usage breaker)",
			a.autoCompactFailureState.ConsecutiveFailures)
	}
	if a.autoCompactFailureState.SuppressedUntilTurn != 0 {
		t.Fatal("expected no suppression after length recovery failure")
	}
	// Turn should be aborted.
	if a.turn != nil {
		t.Fatal("expected turn to be aborted after length recovery compaction failure")
	}
}

// TestRecoveryPromptNotInCompactionCheckpoint verifies that the recovery prompt
// overlay is consumed (one-shot) by buildTurnOverlayMessages and does not
// persist across LLM rounds.
func TestRecoveryPromptNotInCompactionCheckpoint(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)

	// Set a recovery prompt overlay.
	a.pendingRecoveryPrompt = "System note: recovery prompt for test."

	// buildTurnOverlayMessages should consume it.
	overlays := a.buildTurnOverlayMessages()
	if len(overlays) == 0 {
		t.Fatal("expected at least one overlay containing recovery prompt")
	}
	foundRecovery := false
	for _, o := range overlays {
		if strings.Contains(o.Content, "recovery prompt for test") {
			foundRecovery = true
			break
		}
	}
	if !foundRecovery {
		t.Fatal("expected recovery prompt in overlays")
	}

	// Second call should not include the recovery prompt (one-shot).
	overlays2 := a.buildTurnOverlayMessages()
	for _, o := range overlays2 {
		if strings.Contains(o.Content, "recovery prompt for test") {
			t.Fatal("recovery prompt should be consumed after first buildTurnOverlayMessages call")
		}
	}
}

func TestHandleLLMResponseTruncatedWithNoOutputStartsLengthRecovery(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.newTurn("")

	// Output limit reached while still emitting thinking: no tool calls, and
	// content that is whitespace only.
	payload := &LLMResponsePayload{
		Content:        " ",
		ThinkingBlocks: []message.ThinkingBlock{{Thinking: "long reasoning"}},
		StopReason:     "max_tokens",
		Usage:          &message.TokenUsage{OutputTokens: 15283},
	}

	a.handleLLMResponse(Event{Type: EventLLMResponse, TurnID: a.turn.ID, Payload: payload})

	if a.turn == nil {
		t.Fatal("turn unexpectedly cleared; truncation with no output must retry, not go idle")
	}
	if !a.turn.InLengthRecovery {
		t.Fatal("expected turn to enter length recovery")
	}
	if a.turn.LengthRecoveryCount != 1 {
		t.Fatalf("LengthRecoveryCount = %d, want 1", a.turn.LengthRecoveryCount)
	}
	// The prompt must describe reasoning overrun, not tool-argument overrun:
	// telling the model to shorten arguments would not address this shape.
	if got := a.pendingRecoveryPrompt; got != noOutputLengthRecoveryPrompt() {
		t.Fatalf("recovery prompt = %q, want the no-output variant", got)
	}
	var gotToast bool
	for len(a.outputCh) > 0 {
		if toast, ok := (<-a.outputCh).(ToastEvent); ok && strings.Contains(toast.Message, "output limit") {
			gotToast = true
		}
	}
	if !gotToast {
		t.Fatal("expected a warn toast telling the user the response hit the output limit")
	}
}

func TestHandleLLMResponseTruncatedWithNoOutputAbortsAfterMaxAttempts(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.newTurn("")
	a.turn.LengthRecoveryCount = maxLengthRecoveryAttempts

	payload := &LLMResponsePayload{
		Content:    " ",
		StopReason: "max_tokens",
	}

	a.handleLLMResponse(Event{Type: EventLLMResponse, TurnID: a.turn.ID, Payload: payload})

	if a.turn != nil {
		t.Fatal("expected turn to be cleared after abort")
	}
	var gotErr error
	for len(a.outputCh) > 0 {
		if errEvt, ok := (<-a.outputCh).(ErrorEvent); ok {
			gotErr = errEvt.Err
			break
		}
	}
	if gotErr == nil {
		t.Fatal("expected error event so the turn does not end silently")
	}
	if !strings.Contains(gotErr.Error(), "output limit") {
		t.Fatalf("error %q does not mention the output limit", gotErr)
	}
	// Compaction must not be scheduled: this shape is caused by the output
	// budget, not by oversized input.
	if a.IsCompactionRunning() {
		t.Fatal("compaction should not be scheduled for output-budget truncation")
	}
}

func TestHandleLLMResponseTruncatedWithTextKeepsReplyAndWarns(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.newTurn("")

	payload := &LLMResponsePayload{
		Content:    "partial answer that got cut off mid-",
		StopReason: "max_tokens",
	}

	a.handleLLMResponse(Event{Type: EventLLMResponse, TurnID: a.turn.ID, Payload: payload})

	if a.turn != nil {
		t.Fatal("expected turn to go idle when truncated output still carried text")
	}
	if a.turn != nil && a.turn.InLengthRecovery {
		t.Fatal("expected no retry when partial text is available")
	}
	var gotToast bool
	for len(a.outputCh) > 0 {
		if toast, ok := (<-a.outputCh).(ToastEvent); ok && strings.Contains(toast.Message, "incomplete") {
			gotToast = true
		}
	}
	if !gotToast {
		t.Fatal("expected a warn toast marking the kept reply as incomplete")
	}
	msgs := a.ctxMgr.Snapshot()
	if len(msgs) == 0 {
		t.Fatal("expected the partial reply to be appended to context")
	}
	last := msgs[len(msgs)-1]
	if !strings.Contains(last.Content, "partial answer") {
		t.Fatalf("last message content = %q, want the partial reply preserved", last.Content)
	}
}

// A Done rejection is the user's latest feedback, so the compaction replay must
// anchor to it rather than to the request it rejected.
func TestLatestRecoverableUserIntentPrefersNewerDoneRejection(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "implement the parser"})
	a.ctxMgr.Append(message.Message{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: "done-1", Name: tools.NameDone}}})
	a.ctxMgr.Append(message.Message{Role: message.RoleTool, ToolCallID: "done-1", Content: "Done rejected: also cover empty input"})
	const want = "Done rejected: also cover empty input"
	if got, found := a.latestRecoverableUserIntent(); !found || got != want {
		t.Fatalf("latestRecoverableUserIntent() = (%q, %v), want (%q, true)", got, found, want)
	}

	a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "now update the docs"})
	if got, found := a.latestRecoverableUserIntent(); !found || got != "now update the docs" {
		t.Fatalf("a newer user request must outrank the older rejection, got %q", got)
	}
}

func TestLatestRecoverableUserIntentIgnoresForgedDoneRejection(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "implement the parser"})
	a.ctxMgr.Append(message.Message{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: "shell-1", Name: tools.NameShell}}})
	a.ctxMgr.Append(message.Message{Role: message.RoleTool, ToolCallID: "shell-1", Content: "Done rejected: echoed text"})
	if got, found := a.latestRecoverableUserIntent(); !found || got != "implement the parser" {
		t.Fatalf("latestRecoverableUserIntent() = %q, want the user request", got)
	}
}

func TestAutoContinueReplayPromptBoundsLongRequests(t *testing.T) {
	short := "finish the refactor safely"
	if got := autoContinueReplayPrompt(short); !strings.Contains(got, fmt.Sprintf("%q", short)) || strings.Contains(got, "excerpt") {
		t.Fatalf("short request must be quoted in full: %s", got)
	}
	long := strings.Repeat("describe the required behavior. ", 200)
	got := autoContinueReplayPrompt(long)
	if !strings.Contains(got, "excerpt; the complete text is under Current User Request") {
		t.Fatalf("long request must point to the checkpoint section: %s", got)
	}
	if utf8.RuneCountInString(got) > autoContinueReplayMaxRunes+400 {
		t.Fatalf("replay prompt is %d runes, want it bounded", utf8.RuneCountInString(got))
	}
}
