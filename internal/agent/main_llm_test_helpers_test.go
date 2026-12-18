package agent

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
)

type scriptedStreamCall struct {
	resp             *message.Response
	err              error
	streams          []message.StreamDelta
	holdAfterStreams bool
}

type blockingStreamProvider struct {
	mu             sync.Mutex
	calls          []scriptedStreamCall
	streamedCh     chan struct{}
	releaseCh      chan struct{}
	seenMessages   [][]message.Message
	seenTuning     []llm.RequestTuning
	seenTurnStates []*llm.ResponsesTurnState
	callChanged    chan struct{}
}

func cloneMessages(messages []message.Message) []message.Message {
	if len(messages) == 0 {
		return nil
	}
	out := make([]message.Message, len(messages))
	copy(out, messages)
	return out
}

func (p *blockingStreamProvider) CompleteStream(
	ctx context.Context,
	_ string,
	_ string,
	_ string,
	messages []message.Message,
	_ []message.ToolDefinition,
	_ int,
	tuning llm.RequestTuning,
	cb llm.StreamCallback,
) (*message.Response, error) {
	p.mu.Lock()
	if len(p.calls) == 0 {
		p.mu.Unlock()
		return nil, io.ErrUnexpectedEOF
	}
	next := p.calls[0]
	p.calls = p.calls[1:]
	p.seenMessages = append(p.seenMessages, cloneMessages(messages))
	p.seenTuning = append(p.seenTuning, tuning)
	p.seenTurnStates = append(p.seenTurnStates, llm.ResponsesTurnStateFromContext(ctx))
	if p.callChanged != nil {
		close(p.callChanged)
		p.callChanged = nil
	}
	p.mu.Unlock()

	if cb != nil {
		for _, delta := range next.streams {
			cb(delta)
		}
	}
	if next.holdAfterStreams && p.streamedCh != nil {
		close(p.streamedCh)
		select {
		case <-p.releaseCh:
		case <-ctx.Done():
			// A held attempt must not outlive its request: the real transport
			// also returns as soon as the caller's context is cancelled.
			return nil, ctx.Err()
		}
	}
	if next.err != nil {
		return nil, next.err
	}
	if next.resp != nil {
		return next.resp, nil
	}
	return &message.Response{}, nil
}

func (p *blockingStreamProvider) Complete(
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

// snapshot returns copies of the recorded requests. Callers must not read the
// slice fields directly: CompleteStream appends to them from the SubAgent's
// async LLM goroutine.
func (p *blockingStreamProvider) snapshot() ([][]message.Message, []llm.RequestTuning) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([][]message.Message(nil), p.seenMessages...), append([]llm.RequestTuning(nil), p.seenTuning...)
}

func (p *blockingStreamProvider) turnStatesSnapshot() []*llm.ResponsesTurnState {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*llm.ResponsesTurnState(nil), p.seenTurnStates...)
}

// waitForSubAgentLLMResult waits until the SubAgent's async LLM goroutine hands
// its result to llmCh. Tests that only poll the provider's recorded requests
// return while that goroutine is still running, and it keeps writing usage
// ledger files into the parent session directory afterwards — racing t.TempDir
// cleanup ("directory not empty"). The goroutine performs every session-dir
// write before this send, so receiving the result makes the test's exit
// deterministic.
func waitForSubAgentLLMResult(t *testing.T, sub *SubAgent, timeout time.Duration) *llmResult {
	t.Helper()
	select {
	case result := <-sub.llmCh:
		return result
	case <-time.After(timeout):
		t.Fatal("timed out waiting for SubAgent async LLM request to finish")
		return nil
	}
}

func waitForAgentEventType(t *testing.T, ch <-chan Event, want string) Event {
	t.Helper()
	select {
	case evt := <-ch:
		if evt.Type != want {
			t.Fatalf("event.Type = %q, want %q (payload %#v)", evt.Type, want, evt.Payload)
		}
		return evt
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for %s", want)
		return Event{}
	}
}

func assertNoAgentEvent(t *testing.T, ch <-chan Event) {
	t.Helper()
	select {
	case evt := <-ch:
		t.Fatalf("unexpected terminal event %#v", evt)
	default:
	}
}

// waitForBlockingStreamProviderCalls waits for recorded requests using a gate
// captured under the same lock as request recording, avoiding missed wakeups.
func waitForBlockingStreamProviderCalls(t *testing.T, p *blockingStreamProvider, want int) {
	t.Helper()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	for {
		p.mu.Lock()
		count := len(p.seenMessages)
		if count >= want {
			p.mu.Unlock()
			return
		}
		if p.callChanged == nil {
			p.callChanged = make(chan struct{})
		}
		changed := p.callChanged
		p.mu.Unlock()
		select {
		case <-changed:
		case <-deadline.C:
			t.Fatalf("blocking provider calls = %d, want at least %d", count, want)
		}
	}
}

func newReadyTestMainAgent(t *testing.T) *MainAgent {
	t.Helper()
	a := newTestMainAgent(t, t.TempDir())
	a.markAgentsMDReady()
	a.MarkSkillsReady()
	a.markMCPReady()
	prepareMainRequestDirectoryFixture(t, a)
	return a
}

// setCachedWorkDirForTest pins the startup directory through promptMetaMu: the
// async git status fetch reads it from a background goroutine.
func setCachedWorkDirForTest(a *MainAgent, dir string) {
	a.promptMetaMu.Lock()
	a.cachedWorkDir = dir
	a.promptMetaMu.Unlock()
}

func setCachedAgentsMDForTest(a *MainAgent, content string) {
	r := newDirectoryInstructionRuntime(context.Background(), directoryInstructionBinding{CheckoutRoot: "/repo", ContentRoot: "/repo", WorkDir: "/repo"})
	f := directoryTestFact(".", content)
	if content != "" {
		r.initial = directoryInstructionSnapshot{Observations: map[string]directoryInstructionObservation{".": {Status: "present", SourcePath: f.SourcePath, Body: f.Body, BodyHash: f.BodyHash}}}
	}
	v := buildDirectoryInstructionView(r.initial, nil, r.binding)
	r.view.Store(&v)
	a.directoryInstructions.Store(r)
}

func TestAutoContinuePromptIsInjectedAsOneShotOverlay(t *testing.T) {
	t.Parallel()
	a := newReadyTestMainAgent(t)
	a.pendingAutoContinuePrompt = autoContinuePrompt()
	overlays := a.buildTurnOverlayMessages()
	if len(overlays) == 0 {
		t.Fatal("expected auto-continue overlay to be present")
	}
	found := false
	for _, o := range overlays {
		if strings.Contains(o.Content, "Context compaction completed successfully") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected auto-continue prompt in overlays")
	}
	if a.pendingAutoContinuePrompt != "" {
		t.Fatal("expected auto-continue prompt to be consumed one-shot")
	}
	overlays2 := a.buildTurnOverlayMessages()
	for _, o := range overlays2 {
		if strings.Contains(o.Content, "Context compaction completed successfully") {
			t.Fatal("auto-continue overlay should not persist after first use")
		}
	}
}

func TestAutoContinueReplayPromptIsInjectedAsOneShotOverlay(t *testing.T) {
	t.Parallel()
	a := newReadyTestMainAgent(t)
	a.pendingAutoContinueReplayPrompt = autoContinueReplayPrompt("finish the refactor safely")
	overlays := a.buildTurnOverlayMessages()
	if len(overlays) == 0 {
		t.Fatal("expected auto-continue replay overlay to be present")
	}
	found := false
	for _, o := range overlays {
		if strings.Contains(o.Content, "finish the refactor safely") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected auto-continue replay prompt in overlays")
	}
	if a.pendingAutoContinueReplayPrompt != "" {
		t.Fatal("expected auto-continue replay prompt to be consumed one-shot")
	}
}

func TestApplyPendingCompactionResumeOverlaysForContinueRestoresReplayPrompt(t *testing.T) {
	t.Parallel()
	a := newReadyTestMainAgent(t)
	a.setPendingCompactionResume(&recovery.PendingCompactionResume{
		Kind:       string(compactionResumeAutoContinue),
		Mode:       compactionResumeModeReplayUserIntent,
		UserIntent: "finish the refactor safely",
	})

	a.applyPendingCompactionResumeOverlaysForContinue()

	if got := a.pendingAutoContinuePrompt; got == "" {
		t.Fatal("expected auto-continue prompt to be restored from durable state")
	}
	if got := a.pendingAutoContinueReplayPrompt; !strings.Contains(got, "finish the refactor safely") {
		t.Fatalf("pendingAutoContinueReplayPrompt = %q, want latest user intent", got)
	}
	if a.pendingCompactionResume != nil {
		t.Fatal("expected durable pending compaction resume to be consumed")
	}
}

func TestApplyPendingCompactionResumeOverlaysForContinueSyntheticModeSkipsReplay(t *testing.T) {
	t.Parallel()
	a := newReadyTestMainAgent(t)
	a.setPendingCompactionResume(&recovery.PendingCompactionResume{
		Kind:       string(compactionResumeAutoContinue),
		Mode:       compactionResumeModeSyntheticContinue,
		UserIntent: "finish the refactor safely",
	})

	a.applyPendingCompactionResumeOverlaysForContinue()

	if got := a.pendingAutoContinuePrompt; got == "" {
		t.Fatal("expected auto-continue prompt in synthetic continue mode")
	}
	if got := a.pendingAutoContinueReplayPrompt; got != "" {
		t.Fatalf("pendingAutoContinueReplayPrompt = %q, want empty for synthetic continue", got)
	}
}

func TestApplyPendingCompactionResumeOverlaysForContinueRestoresOversizeRetryCountIntoNextTurn(t *testing.T) {
	t.Parallel()
	a := newReadyTestMainAgent(t)
	a.setPendingCompactionResume(&recovery.PendingCompactionResume{
		Kind:               string(compactionResumeAutoContinue),
		Mode:               compactionResumeModeReplayUserIntent,
		UserIntent:         "finish the refactor safely",
		OversizeRetryCount: maxOversizeRecoveryAttempts,
	})

	a.applyPendingCompactionResumeOverlaysForContinue()
	a.newTurn("")

	if a.turn == nil {
		t.Fatal("expected new turn")
	}
	if got := a.turn.OversizeRecoveryCount; got != maxOversizeRecoveryAttempts {
		t.Fatalf("OversizeRecoveryCount = %d, want %d", got, maxOversizeRecoveryAttempts)
	}
}

func TestChooseCompactionResumeModeUsesSyntheticContinueWhenToolSideEffectsPending(t *testing.T) {
	t.Parallel()
	a := newReadyTestMainAgent(t)
	a.newTurn("")
	a.turn.PendingToolMeta["call-1"] = PendingToolCall{CallID: "call-1", Name: "write"}
	if got := a.chooseCompactionResumeMode("finish the refactor safely"); got != compactionResumeModeSyntheticContinue {
		t.Fatalf("chooseCompactionResumeMode() = %q, want synthetic_continue", got)
	}
}

func waitForToastEvent(t *testing.T, ch <-chan AgentEvent, want string) ToastEvent {
	t.Helper()
	timeout := time.After(2 * time.Second)
	for {
		select {
		case evt := <-ch:
			toast, ok := evt.(ToastEvent)
			if !ok {
				continue
			}
			if strings.Contains(toast.Message, want) {
				return toast
			}
		case <-timeout:
			t.Fatalf("timed out waiting for toast containing %q", want)
		}
	}
}

// buildTurnOverlayMessages returns only the overlay messages of a request
// assembly, for tests that do not inspect cited artifact refs.
func (a *MainAgent) buildTurnOverlayMessages() []message.Message {
	overlays, _ := a.buildTurnOverlayMessagesWithArtifactRefs()
	return overlays
}

// formatSubAgentMailboxInjectionText renders a mailbox message for a reader
// that cannot open artifacts directly.
func formatSubAgentMailboxInjectionText(msg *SubAgentMailboxMessage) string {
	return formatSubAgentMailboxInjectionTextForReader(msg, false)
}
