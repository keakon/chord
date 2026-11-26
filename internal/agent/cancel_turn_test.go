package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
)

func drainAgentEvents(events <-chan AgentEvent) []AgentEvent {
	var out []AgentEvent
	for {
		select {
		case ev := <-events:
			out = append(out, ev)
		default:
			return out
		}
	}
}

func nextNonRequestCycleEvent(t *testing.T, events <-chan AgentEvent) AgentEvent {
	t.Helper()
	for {
		evt := nextAgentEvent(t, events)
		if _, ok := evt.(RequestCycleStartedEvent); ok {
			continue
		}
		return evt
	}
}

func TestCancelCurrentTurnWithoutPendingToolsEmitsIdle(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)

	a.newTurn("")
	if a.turn == nil {
		t.Fatal("expected active turn")
	}
	turnID := a.turn.ID

	if cancelled := a.CancelCurrentTurn(); !cancelled {
		t.Fatal("CancelCurrentTurn() = false, want true")
	}

	a.handleTurnCancelled(Event{
		Type:   EventTurnCancelled,
		TurnID: turnID,
		Payload: &TurnCancelledPayload{
			TurnID: turnID,
		},
	})

	if a.turn != nil {
		t.Fatal("expected turn to be cleared after cancellation")
	}

	evt := nextNonRequestCycleEvent(t, a.Events())
	if _, ok := evt.(AgentActivityEvent); !ok {
		t.Fatalf("first event type = %T, want AgentActivityEvent", evt)
	}
	evt = nextNonRequestCycleEvent(t, a.Events())
	if _, ok := evt.(IdleEvent); !ok {
		t.Fatalf("second event type = %T, want IdleEvent", evt)
	}
}

func TestCancelCurrentTurnDoesNotWaitForFullOutput(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	drainAgentEvents(a.Events())

	requestID := "cancel-output-req"
	ch := a.interaction.registerConfirm(requestID, testWalltimeTarget("main"), confirmIdentity{ToolName: "delete", AgentID: "main"}, a.turn.Ctx)
	defer a.interaction.unregisterConfirm(requestID)
	_ = ch
	if err := a.interaction.deliverConfirm(a.turn.Ctx, requestID, func() error { return nil }); err != nil {
		t.Fatalf("deliverConfirm: %v", err)
	}
	for len(a.outputCh) < cap(a.outputCh) {
		a.outputCh <- InfoEvent{}
	}

	done := make(chan bool, 1)
	go func() { done <- a.CancelCurrentTurn() }()
	select {
	case cancelled := <-done:
		if !cancelled {
			t.Fatal("CancelCurrentTurn() = false, want true")
		}
	case <-time.After(time.Second):
		drainAgentEvents(a.Events())
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("cancel did not unblock after draining output")
		}
		t.Fatal("CancelCurrentTurn blocked on a full output channel; a synchronous TUI caller cannot drain it")
	}
	drainAgentEvents(a.Events())
}

func TestCancelCurrentTurnWithPendingToolsPersistsCancelledToolResult(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)

	a.newTurn("")
	if a.turn == nil {
		t.Fatal("expected active turn")
	}
	turnID := a.turn.ID
	assistant := message.Message{
		Role: "assistant",
		ToolCalls: []message.ToolCall{{
			ID:   "tool-1",
			Name: "web_fetch",
			Args: []byte(`{"url":"https://missing.example","timeout_ms":40000}`),
		}},
	}
	a.ctxMgr.Append(assistant)
	a.persistAsync("main", assistant)
	a.flushPersist()
	a.turn.PendingToolCalls.Store(1)
	a.turn.recordPendingToolCall(PendingToolCall{CallID: "tool-1", Name: "web_fetch", ArgsJSON: `{"url":"https://missing.example","timeout_ms":40000}`})

	if cancelled := a.CancelCurrentTurn(); !cancelled {
		t.Fatal("CancelCurrentTurn() = false, want true")
	}

	a.handleTurnCancelled(Event{
		Type:   EventTurnCancelled,
		TurnID: turnID,
		Payload: &TurnCancelledPayload{
			TurnID: turnID,
			Calls:  []PendingToolCall{{CallID: "tool-1", Name: "web_fetch", ArgsJSON: `{"url":"https://missing.example","timeout_ms":40000}`}},
		},
	})
	a.flushPersist()

	msgs := a.GetMessages()
	if len(msgs) != 2 {
		t.Fatalf("len(GetMessages()) = %d, want 2", len(msgs))
	}
	if msgs[0].Role != "assistant" || len(msgs[0].ToolCalls) != 1 {
		t.Fatalf("first message = %#v, want assistant tool call", msgs[0])
	}
	if msgs[1].Role != "tool" || msgs[1].Content != "Cancelled" {
		t.Fatalf("second message = %#v, want cancelled tool result", msgs[1])
	}

	restored, err := a.recoveryManager().LoadMessages("main")
	if err != nil {
		t.Fatalf("LoadMessages(main): %v", err)
	}
	if len(restored) != 2 {
		t.Fatalf("len(restored main messages) = %d, want 2", len(restored))
	}
	if restored[1].Role != "tool" || restored[1].Content != "Cancelled" {
		t.Fatalf("restored tool message = %#v, want cancelled tool result", restored[1])
	}
}

func TestCancelCurrentTurnDoesNotCancelCompletedToolCalls(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)

	a.newTurn("")
	if a.turn == nil {
		t.Fatal("expected active turn")
	}
	turnID := a.turn.ID
	a.ctxMgr.Append(message.Message{Role: "assistant", ToolCalls: []message.ToolCall{
		{ID: "tool-done-1", Name: "read", Args: []byte(`{"path":"README.md"}`)},
		{ID: "tool-running-2", Name: "read", Args: []byte(`{"path":"README.md"}`)},
		{ID: "tool-done-3", Name: "read", Args: []byte(`{"path":"README.md"}`)},
		{ID: "tool-queued-4", Name: "read", Args: []byte(`{"path":"README.md"}`)},
	}})
	for _, callID := range []string{"tool-done-1", "tool-running-2", "tool-done-3", "tool-queued-4"} {
		a.turn.recordPendingToolCall(PendingToolCall{CallID: callID, Name: "read", ArgsJSON: `{"path":"README.md"}`})
		a.turn.recordStreamingToolCall(PendingToolCall{CallID: callID, Name: "read", ArgsJSON: `{"path":"README.md"}`})
	}
	a.turn.markToolCallCompleted("tool-done-1")
	a.turn.markToolCallCompleted("tool-done-3")

	if cancelled := a.CancelCurrentTurn(); !cancelled {
		t.Fatal("CancelCurrentTurn() = false, want true")
	}

	a.handleTurnCancelled(Event{
		Type:   EventTurnCancelled,
		TurnID: turnID,
		Payload: &TurnCancelledPayload{
			TurnID:              turnID,
			MarkToolCallsFailed: true,
			Calls: []PendingToolCall{
				{CallID: "tool-done-1", Name: "read", ArgsJSON: `{"path":"README.md"}`},
				{CallID: "tool-running-2", Name: "read", ArgsJSON: `{"path":"README.md"}`},
				{CallID: "tool-done-3", Name: "read", ArgsJSON: `{"path":"README.md"}`},
				{CallID: "tool-queued-4", Name: "read", ArgsJSON: `{"path":"README.md"}`},
			},
		},
	})

	events := drainAgentEvents(a.Events())
	failedByCallID := make(map[string]message.ToolResultStatus)
	for _, evt := range events {
		if res, ok := evt.(ToolResultEvent); ok {
			failedByCallID[res.CallID] = res.Status
		}
	}
	if _, ok := failedByCallID["tool-done-1"]; ok {
		t.Fatal("completed tool-done-1 unexpectedly received terminal cancellation result")
	}
	if _, ok := failedByCallID["tool-done-3"]; ok {
		t.Fatal("completed tool-done-3 unexpectedly received terminal cancellation result")
	}
	if got := failedByCallID["tool-running-2"]; got != message.ToolStatusError {
		t.Fatalf("tool-running-2 status = %q, want %q", got, message.ToolStatusError)
	}
	if got := failedByCallID["tool-queued-4"]; got != message.ToolStatusError {
		t.Fatalf("tool-queued-4 status = %q, want %q", got, message.ToolStatusError)
	}
}

func TestCancelCurrentTurnDiscardsSpeculativeToolCardWithoutPersistingToolMessage(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)

	a.newTurn("")
	if a.turn == nil {
		t.Fatal("expected active turn")
	}
	turnID := a.turn.ID
	a.turn.recordStreamingToolCall(PendingToolCall{
		CallID:   "stream-write-1",
		Name:     "write",
		ArgsJSON: `{"path":".chord/plans/plan-002.md","content":"partial"}`,
	})

	if cancelled := a.CancelCurrentTurn(); !cancelled {
		t.Fatal("CancelCurrentTurn() = false, want true")
	}

	a.handleTurnCancelled(Event{
		Type:   EventTurnCancelled,
		TurnID: turnID,
		Payload: &TurnCancelledPayload{
			TurnID: turnID,
			Calls: []PendingToolCall{{
				CallID:   "stream-write-1",
				Name:     "write",
				ArgsJSON: `{"path":".chord/plans/plan-002.md","content":"partial"}`,
			}},
		},
	})
	a.flushPersist()

	if msgs := a.GetMessages(); len(msgs) != 0 {
		t.Fatalf("len(GetMessages()) = %d, want 0 (speculative tool call must not persist)", len(msgs))
	}
	if restored, err := a.recoveryManager().LoadMessages("main"); err != nil {
		t.Fatalf("LoadMessages(main): %v", err)
	} else if len(restored) != 0 {
		t.Fatalf("len(restored main messages) = %d, want 0", len(restored))
	}

	events := drainAgentEvents(a.Events())
	var sawDiscard bool
	for _, evt := range events {
		switch ev := evt.(type) {
		case ToolCallDiscardEvent:
			if ev.ID == "stream-write-1" {
				sawDiscard = true
			}
		case ToolResultEvent:
			if ev.CallID == "stream-write-1" {
				t.Fatalf("unexpected ToolResultEvent for discarded speculative call: %#v", ev)
			}
		}
	}
	if !sawDiscard {
		t.Fatal("expected speculative Write tool card to be discarded")
	}
}

func TestAppendCompletedInterruptedToolResultPersistsPayload(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	providerCfg := llm.NewProviderConfig("test", config.ProviderConfig{
		Type: config.ProviderTypeMessages,
		Models: map[string]config.ModelConfig{
			"test-model": {
				Limit:      config.ModelLimit{Context: 8192, Output: 1024},
				Modalities: &config.ModelModalities{Input: []string{"text", "image", "pdf"}},
			},
		},
	}, []string{"test-key"})
	a.llmClient = llm.NewClient(providerCfg, stubProvider{}, "test-model", 1024, "")
	call := message.ToolCall{
		ID:   "spec-read-1",
		Name: "read",
		Args: []byte(`{"path":"README.md"}`),
	}
	a.ctxMgr.Append(message.Message{Role: "assistant", ToolCalls: []message.ToolCall{call}})
	a.persistAsync("main", message.Message{Role: "assistant", ToolCalls: []message.ToolCall{call}})
	a.flushPersist()
	a.appendCompletedInterruptedToolResult(&ToolResultPayload{
		CallID:   call.ID,
		Name:     call.Name,
		ArgsJSON: string(call.Args),
		Result:   "     1\thello",
		Images: []message.ContentPart{
			{Type: "image", MimeType: "image/png", Data: []byte("png")},
			{Type: "pdf", MimeType: "application/pdf", Data: []byte("%PDF-1.7"), FileName: "report.pdf"},
		},
		TurnID: 1,
	})
	a.flushPersist()

	msgs := a.GetMessages()
	foundTool := false
	for _, msg := range msgs {
		if msg.Role == "tool" && msg.ToolCallID == call.ID {
			foundTool = true
			if msg.ToolStatus != message.ToolStatusSuccess {
				t.Fatalf("tool status=%q, want success", msg.ToolStatus)
			}
			if !strings.Contains(msg.Content, "hello") {
				t.Fatalf("tool content=%q, want completed read result payload", msg.Content)
			}
			if len(msg.Parts) != 3 {
				t.Fatalf("len(tool parts) = %d, want text + image + pdf", len(msg.Parts))
			}
			if msg.Parts[0].Type != "text" || !strings.Contains(msg.Parts[0].Text, "hello") {
				t.Fatalf("tool text part = %#v, want completed read result payload", msg.Parts[0])
			}
			if msg.Parts[1].Type != "image" || msg.Parts[1].MimeType != "image/png" {
				t.Fatalf("tool image part = %#v, want png image", msg.Parts[1])
			}
			if msg.Parts[2].Type != "pdf" || msg.Parts[2].MimeType != "application/pdf" || msg.Parts[2].FileName != "report.pdf" {
				t.Fatalf("tool pdf part = %#v, want report.pdf", msg.Parts[2])
			}
		}
	}
	if !foundTool {
		t.Fatal("expected completed speculative tool result to be persisted immediately")
	}

	restored, err := a.recoveryManager().LoadMessages("main")
	if err != nil {
		t.Fatalf("LoadMessages(main): %v", err)
	}
	restoredTool := false
	for _, msg := range restored {
		if msg.Role == "tool" && msg.ToolCallID == call.ID {
			restoredTool = true
			if msg.ToolStatus != message.ToolStatusSuccess {
				t.Fatalf("restored tool status=%q, want success", msg.ToolStatus)
			}
			if len(msg.Parts) != 3 || msg.Parts[1].Type != "image" || msg.Parts[2].Type != "pdf" {
				t.Fatalf("restored tool parts = %#v, want text + image + pdf", msg.Parts)
			}
		}
	}
	if !restoredTool {
		t.Fatal("expected completed speculative tool result in persisted recovery log")
	}

	foundEvent := false
	for _, evt := range drainAgentEvents(a.Events()) {
		toolEvt, ok := evt.(ToolResultEvent)
		if !ok || toolEvt.CallID != call.ID {
			continue
		}
		foundEvent = true
		if len(toolEvt.Parts) != 3 || toolEvt.Parts[1].Type != "image" || toolEvt.Parts[2].Type != "pdf" {
			t.Fatalf("tool event parts = %#v, want text + image + pdf", toolEvt.Parts)
		}
	}
	if !foundEvent {
		t.Fatal("expected completed speculative tool result event")
	}
}

// TestCancelCurrentTurnStreamSegmentEndFollowsFlushedTail pins the ESC-cancel
// producer ordering. The cancelled turn ends immediately and its IdleEvent is
// emitted right away; the request goroutine still flushes the last text and
// thinking batches afterwards and only then reports the end of its streaming
// segment, on the same output channel. The TUI settles the streaming card on
// that report, so the tail is rendered before the card closes instead of opening
// a second card holding the rest of the reply (see StreamSegmentEndedEvent).
// Both kinds of delta carry the segment identity the TUI attributes them by.
func TestCancelCurrentTurnStreamSegmentEndFollowsFlushedTail(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	providerCfg := llm.NewProviderConfig("sample/test-provider", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"test-model": {Limit: config.ModelLimit{Context: 128000, Output: 4096}},
		},
	}, []string{"test-key"})
	provider := &shutdownBlockingProvider{
		started:        make(chan struct{}),
		release:        make(chan struct{}),
		thinkingDeltas: []string{"weighing ", "options"},
		textDeltas:     []string{"first chunk ", "second chunk"},
	}
	a.swapLLMClientWithRef(llm.NewClient(providerCfg, provider, "test-model", 4096, "sys"), "test-model", 128000, "sample/test-provider/test-model")
	a.markAgentsMDReady()
	a.MarkSkillsReady()
	a.markMCPReady()

	a.newTurn("")
	turnID := a.turn.ID
	a.spawnMainLLMResponseGoroutine(a.turn.Ctx, turnID, llmRequestInput{Messages: []message.Message{{Role: "user", Content: "hello"}}}, "")
	<-provider.started

	if cancelled := a.CancelCurrentTurn(); !cancelled {
		t.Fatal("CancelCurrentTurn() = false, want true")
	}
	a.dispatch(Event{
		Type:   EventTurnCancelled,
		TurnID: turnID,
		Payload: &TurnCancelledPayload{
			TurnID: turnID,
		},
	})

	if a.turn != nil {
		t.Fatal("the cancelled turn must end as soon as it is handled, without waiting for the producer")
	}

	// The producer wakes on the cancelled context, flushes its buffered text and
	// reports the segment end last.
	a.outputWg.Wait()

	var text, thinking string
	sawThinkingStarted := false
	sawThinkingCommit := false
	sawEnd := false
	for _, evt := range drainAgentEvents(a.Events()) {
		switch evt := evt.(type) {
		case ThinkingStartedEvent:
			if sawEnd {
				t.Fatal("ThinkingStartedEvent emitted after StreamSegmentEndedEvent")
			}
			if evt.TurnID != turnID || evt.RequestSeq == 0 {
				t.Fatalf("ThinkingStartedEvent identity = (turn %d, request %d), want turn %d and a request sequence", evt.TurnID, evt.RequestSeq, turnID)
			}
			sawThinkingStarted = true
		case StreamThinkingDeltaEvent:
			if sawEnd {
				t.Fatalf("thinking delta %q emitted after StreamSegmentEndedEvent", evt.Text)
			}
			if evt.TurnID != turnID || evt.RequestSeq == 0 {
				t.Fatalf("thinking delta identity = (turn %d, request %d), want turn %d and a request sequence", evt.TurnID, evt.RequestSeq, turnID)
			}
			thinking += evt.Text
		case StreamThinkingEvent:
			if sawEnd {
				t.Fatal("thinking commit emitted after StreamSegmentEndedEvent")
			}
			if evt.TurnID != turnID || evt.RequestSeq == 0 {
				t.Fatalf("thinking commit identity = (turn %d, request %d), want turn %d and a request sequence", evt.TurnID, evt.RequestSeq, turnID)
			}
			sawThinkingCommit = true
		case StreamTextEvent:
			if sawEnd {
				t.Fatalf("text delta %q emitted after StreamSegmentEndedEvent", evt.Text)
			}
			if evt.TurnID != turnID || evt.RequestSeq == 0 {
				t.Fatalf("text delta identity = (turn %d, request %d), want turn %d and a request sequence", evt.TurnID, evt.RequestSeq, turnID)
			}
			text += evt.Text
		case StreamSegmentEndedEvent:
			sawEnd = true
			if evt.TurnID != turnID {
				t.Fatalf("segment end turn = %d, want %d", evt.TurnID, turnID)
			}
			if evt.RequestSeq == 0 {
				t.Fatal("segment end must carry the request sequence that produced the text")
			}
		}
	}
	if !sawEnd {
		t.Fatal("StreamSegmentEndedEvent must be emitted after the producer's final flush")
	}
	if thinking != "weighing options" {
		t.Fatalf("streamed thinking = %q, want the reasoning the cancelled request flushed", thinking)
	}
	if !sawThinkingStarted {
		t.Fatal("ThinkingStartedEvent must carry the cancelled request's segment identity")
	}
	if !sawThinkingCommit {
		t.Fatal("the thinking block must be committed before the segment end")
	}
	if text != "first chunk second chunk" {
		t.Fatalf("streamed text = %q, want the full text flushed by the cancelled request", text)
	}
}

func TestHandleTurnCancelledIgnoresStaleEventAfterNewTurn(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)

	a.newTurn("")
	if a.turn == nil {
		t.Fatal("expected first active turn")
	}
	staleTurnID := a.turn.ID

	a.newTurn("")
	if a.turn == nil {
		t.Fatal("expected second active turn")
	}
	currentTurnID := a.turn.ID
	if currentTurnID == staleTurnID {
		t.Fatal("expected new turn ID")
	}

	a.handleTurnCancelled(Event{
		Type:   EventTurnCancelled,
		TurnID: staleTurnID,
		Payload: &TurnCancelledPayload{
			TurnID: staleTurnID,
		},
	})

	if a.turn == nil {
		t.Fatal("stale cancellation unexpectedly cleared current turn")
	}
	if a.turn.ID != currentTurnID {
		t.Fatalf("turn ID = %d, want %d", a.turn.ID, currentTurnID)
	}

	for {
		select {
		case evt := <-a.Events():
			if _, ok := evt.(RequestCycleStartedEvent); ok {
				continue
			}
			t.Fatalf("unexpected event after stale cancellation: %T", evt)
		default:
			return
		}
	}
}

// TestCancelTurnParksMailboxDeliveryUntilUserAction pins the mailbox half of the
// parked-queue contract on the cancel path: closing out a cancelled turn marks
// the batch it had not consumed as retryable and re-queues it, and that retry
// must wait for the next explicit user action. Otherwise the next global idle
// starts a fresh turn by itself and a user cancel reads as inert (Escape looks
// like it did nothing).
func TestCancelTurnParksMailboxDeliveryUntilUserAction(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	if a.turn == nil {
		t.Fatal("expected active turn")
	}
	mailbox := &SubAgentMailboxMessage{
		MessageID: "worker-1-1",
		AgentID:   "worker-1",
		TaskID:    "task-1",
		Kind:      SubAgentMailboxKindCompleted,
		Summary:   "finished review",
	}
	a.activeSubAgentMailboxes = []*SubAgentMailboxMessage{mailbox}
	a.activeSubAgentMailbox = mailbox
	a.activeSubAgentMailboxAck = true

	if !a.CancelCurrentTurn() {
		t.Fatal("CancelCurrentTurn() = false, want true")
	}
	var cancelEvt Event
	select {
	case cancelEvt = <-a.eventCh:
		if _, ok := cancelEvt.Payload.(*TurnCancelledPayload); !ok {
			t.Fatalf("payload = %T, want *TurnCancelledPayload", cancelEvt.Payload)
		}
	default:
		t.Fatal("expected a turn-cancelled event")
	}
	a.handleTurnCancelled(cancelEvt)
	drainAgentEvents(a.outputCh)

	if a.turn != nil {
		t.Fatal("expected turn to be cleared after cancellation")
	}
	if !a.mailboxDeliveryPaused.Load() {
		t.Fatal("a cancelled main turn must park mailbox delivery")
	}
	if a.hasRunnableMailboxWork() {
		t.Fatal("a parked mailbox retry must not count as runnable automatic work")
	}
	if !a.emitGlobalIdleIfReady() {
		t.Fatal("global idle must be reportable while the retry waits for a user action")
	}
	if a.turn != nil {
		t.Fatal("a parked mailbox retry must not start a turn on its own")
	}
	if queued := len(a.subAgentInbox.urgent) + len(a.subAgentInbox.normal); queued == 0 {
		t.Fatal("the retryable mailbox message must stay queued for the next user action")
	}
	a.dispatch(Event{
		Type: EventSubAgentMailbox,
		Payload: &SubAgentMailboxMessage{
			MessageID: "worker-2-1",
			AgentID:   "worker-2",
			TaskID:    "task-2",
			Kind:      SubAgentMailboxKindCompleted,
			Summary:   "another review completed after cancellation",
		},
	})
	if a.turn != nil || !a.mailboxDeliveryPaused.Load() {
		t.Fatal("a new completion must not release a user cancellation hold")
	}

	// The next explicit user action resumes delivery, and the retry rides that
	// request instead of opening a turn on its own.
	a.handleUserMessage(Event{Payload: "the next action"})
	if a.mailboxDeliveryPaused.Load() {
		t.Fatal("a user action must resume mailbox delivery")
	}
	waitForAgentState(t, "mailbox retry staged by the next user action", func() bool {
		return len(a.pendingSubAgentMailboxes) > 0 || len(a.activeSubAgentMailboxes) > 0 ||
			countSubAgentMailboxMessages(a.ctxMgr.Snapshot(), mailbox.MessageID) == 1
	})
	drainAgentEvents(a.outputCh)
}

// TestCancelCurrentTurnSettlesPendingConfirmBeforeIdle pins the cancel-path
// event order integrators depend on: the terminal ConfirmResolvedEvent for a
// confirmation the cancelled turn had parked must reach consumers before the
// turn's idle close-out. An idle that overtakes the resolution reads as "no
// pending interaction", so a confirm_resolved arriving after it describes a
// request the client already dropped and can no longer retire. The resolution
// is settled by the event loop's cancellation closeout, not by the synchronous
// CancelCurrentTurn caller, so the caller can return without waiting for output
// capacity.
func TestCancelCurrentTurnSettlesPendingConfirmBeforeIdle(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())

	a.newTurn("")
	if a.turn == nil {
		t.Fatal("expected active turn")
	}
	turnID := a.turn.ID

	waiterDone := make(chan error, 1)
	go func() {
		_, err := a.AwaitConfirm(a.turn.Ctx, "delete", `{"paths":["target.txt"]}`, 0, nil, nil)
		waiterDone <- err
	}()

	// The request event is emitted after the confirm is registered, so seeing
	// it guarantees the cancellation path has a pending confirm to settle.
	var request ConfirmRequestEvent
	for {
		evt := nextAgentEvent(t, a.Events())
		if req, ok := evt.(ConfirmRequestEvent); ok {
			request = req
			break
		}
	}
	if request.ToolName != "delete" || request.AgentID != "main" {
		t.Fatalf("ConfirmRequestEvent = %+v, want tool delete owned by main", request)
	}

	if cancelled := a.CancelCurrentTurn(); !cancelled {
		t.Fatal("CancelCurrentTurn() = false, want true")
	}
	a.handleTurnCancelled(Event{
		Type:   EventTurnCancelled,
		TurnID: turnID,
		Payload: &TurnCancelledPayload{
			TurnID: turnID,
		},
	})

	var resolved ConfirmResolvedEvent
	resolvedCount := 0
	resolvedAt, idleAt := -1, -1
	for i, evt := range drainAgentEvents(a.Events()) {
		switch evt := evt.(type) {
		case ConfirmResolvedEvent:
			resolved = evt
			resolvedCount++
			resolvedAt = i
		case IdleEvent:
			idleAt = i
		}
	}
	if resolvedCount == 0 {
		t.Fatal("ConfirmResolvedEvent must be queued by the cancellation closeout")
	}
	if resolvedCount > 1 {
		t.Fatalf("%d ConfirmResolvedEvents queued, want exactly one", resolvedCount)
	}
	if idleAt >= 0 && resolvedAt > idleAt {
		t.Fatalf("ConfirmResolvedEvent at %d arrived after idle at %d", resolvedAt, idleAt)
	}
	if resolved.Outcome != ConfirmOutcomeCancelled || resolved.RequestID != request.RequestID ||
		resolved.ToolName != "delete" || resolved.AgentID != "main" {
		t.Fatalf("ConfirmResolvedEvent = %+v, want cancelled resolution for request %q", resolved, request.RequestID)
	}

	select {
	case <-waiterDone:
	case <-time.After(5 * time.Second):
		t.Fatal("parked awaitConfirm did not return after the turn was cancelled")
	}
}

// TestConfirmResolutionEmittedExactlyOnceAcrossCancelAndWaiter pins the claim
// contract the cancel-path ordering relies on: whichever of the cancellation
// settlement and the unblocking waiter claims the terminal resolution first,
// the other side must not emit a second ConfirmResolvedEvent. The settlement
// only takes confirms whose waiter context is already cancelled and whose
// request was delivered — a confirm parked by a live subagent or external
// worker context, or a request that never reached a consumer, stays with the
// waiter.
func TestConfirmResolutionEmittedExactlyOnceAcrossCancelAndWaiter(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())

	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	liveCtx := context.Background()
	identity := confirmIdentity{ToolName: "delete", AgentID: "main"}

	// A delivered confirm whose waiter context is cancelled settles exactly
	// once, and the waiter loses its claim.
	requestID := "claim-once-req"
	a.interaction.registerConfirm(requestID, testWalltimeTarget("main"), identity, cancelCtx)
	deliverTestConfirm(t, a.interaction, requestID)

	var cancelEmits []string
	a.interaction.emitCancelledConfirmResolutions(func(requestID string, _ confirmIdentity, _ string) {
		cancelEmits = append(cancelEmits, requestID)
	})
	if len(cancelEmits) != 1 || cancelEmits[0] != requestID {
		t.Fatalf("cancellation emitted %v, want the pending delete confirm", cancelEmits)
	}
	waiterEmits := 0
	a.interaction.emitConfirmResolvedOnce(requestID, func() { waiterEmits++ })
	if waiterEmits != 0 {
		t.Fatal("a resolution already claimed by the cancellation settlement must not be emitted by the waiter")
	}
	a.interaction.unregisterConfirm(requestID)

	a.interaction.registerConfirm(requestID, testWalltimeTarget("main"), identity, cancelCtx)
	deliverTestConfirm(t, a.interaction, requestID)
	a.interaction.emitConfirmResolvedOnce(requestID, func() { waiterEmits++ })
	if waiterEmits != 1 {
		t.Fatalf("waiter emitted %d resolutions, want 1", waiterEmits)
	}
	cancelEmits = nil
	a.interaction.emitCancelledConfirmResolutions(func(requestID string, _ confirmIdentity, _ string) {
		cancelEmits = append(cancelEmits, requestID)
	})
	if len(cancelEmits) != 0 {
		t.Fatalf("cancellation emitted %v after the waiter held the claim, want none", cancelEmits)
	}
	a.interaction.unregisterConfirm(requestID)

	// A confirm whose waiter context is still live outlives the abort: the
	// settlement skips it and the waiter keeps its claim available.
	parkedID := "parked-req"
	a.interaction.registerConfirm(parkedID, testWalltimeTarget("main"), identity, liveCtx)
	deliverTestConfirm(t, a.interaction, parkedID)
	a.interaction.emitCancelledConfirmResolutions(func(requestID string, _ confirmIdentity, _ string) {
		t.Fatalf("cancellation settled live-context confirm %v", requestID)
	})
	parkedEmits := 0
	a.interaction.emitConfirmResolvedOnce(parkedID, func() { parkedEmits++ })
	if parkedEmits != 1 {
		t.Fatalf("the surviving confirm's waiter emitted %d resolutions, want 1", parkedEmits)
	}
	a.interaction.unregisterConfirm(parkedID)

	// A cancelled confirm whose request was never delivered resolves nothing:
	// no consumer saw the dialog, so there is no resolution to report.
	undeliveredID := "undelivered-req"
	a.interaction.registerConfirm(undeliveredID, testWalltimeTarget("main"), identity, cancelCtx)
	a.interaction.emitCancelledConfirmResolutions(func(requestID string, _ confirmIdentity, _ string) {
		t.Fatalf("cancellation settled undelivered confirm %v", requestID)
	})
	undeliveredEmits := 0
	a.interaction.emitConfirmResolvedOnce(undeliveredID, func() { undeliveredEmits++ })
	if undeliveredEmits != 1 {
		t.Fatalf("the undelivered confirm's waiter emitted %d resolutions, want 1", undeliveredEmits)
	}
	a.interaction.unregisterConfirm(undeliveredID)
}
