package tui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/tui/terminaltext"
)

func requiredQuestionSnapshot(id string, deadline time.Time) agent.QuestionSnapshot {
	return agent.QuestionSnapshot{
		ID:      id,
		Visible: true,
		Version: 1,
		Item: tools.QuestionItem{
			Header:         "Choice",
			Question:       "Pick one",
			Options:        []tools.QuestionOption{{ID: "one", Label: "One"}, {ID: "two", Label: "Two"}},
			ResponsePolicy: tools.QuestionPolicyUserRequired,
		},
		Timer:     agent.QuestionTimerArmed,
		Duration:  int64(5 * time.Minute),
		Remaining: int64(5 * time.Minute),
		Deadline:  deadline,
	}
}

func TestQuestionRequiredInteractionPreservesDeadlineAndThrottles(t *testing.T) {
	backend := &questionResolverAgent{accepted: true}
	m := NewModelWithSize(backend, 80, 24)
	now := time.Now()
	snap := requiredQuestionSnapshot("q-required", now.Add(5*time.Minute))
	m.mode = ModeInsert
	m.handleQuestionState(snap)
	if m.question.request == nil || m.mode != ModeQuestion {
		t.Fatalf("question dialog did not open: request=%v mode=%v", m.question.request, m.mode)
	}
	runQuestionCmd(&m, m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyDown})))
	if len(backend.interacts) != 1 {
		t.Fatalf("interaction operations = %d, want 1", len(backend.interacts))
	}
	if m.question.deadline != snap.Deadline || m.question.interacted {
		t.Fatalf("required interaction changed deadline=%v interacted=%v", m.question.deadline, m.question.interacted)
	}
	if cmd := m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyDown})); cmd == nil {
		t.Fatal("throttled interaction did not schedule a trailing tick")
	}
	if len(backend.interacts) != 1 {
		t.Fatalf("immediate second interaction was not throttled: %d", len(backend.interacts))
	}
	if !m.question.interactQueued {
		t.Fatal("throttled interaction was not queued")
	}
	extended := snap
	extended.Version = 2
	extended.Deadline = now.Add(10 * time.Minute)
	m.handleQuestionState(extended)
	if m.question.deadline != extended.Deadline {
		t.Fatalf("extended deadline = %v, want %v", m.question.deadline, extended.Deadline)
	}
	m.question.lastInteract = time.Now().Add(-questionInteractInterval - time.Millisecond)
	runQuestionCmd(&m, m.handleQuestionInteractTick(questionInteractTickMsg{generation: m.questionGeneration, requestID: snap.ID}))
	if len(backend.interacts) != 2 {
		t.Fatalf("trailing interaction operations = %d, want 2", len(backend.interacts))
	}
	if backend.interacts[0].OperationID == backend.interacts[1].OperationID {
		t.Fatal("interaction operations reused an operation ID")
	}
	m.question.interacting = true
	rendered := terminaltext.StripANSI(m.renderQuestionDialog())
	for _, unwanted := range []string{"Cancelling automatic selection", "Automatic selection cancelled"} {
		if strings.Contains(rendered, unwanted) {
			t.Fatalf("required question rendered optional cancellation text %q:\n%s", unwanted, rendered)
		}
	}
}

func TestQuestionRequiredTimeoutStartsAndStopsCountdownTicks(t *testing.T) {
	backend := &questionResolverAgent{accepted: true}
	m := NewModelWithSize(backend, 80, 24)
	now := time.Now()
	snap := requiredQuestionSnapshot("q-tick", now.Add(5*time.Minute))
	m.mode = ModeInsert
	_ = m.handleQuestionState(snap)
	if !m.question.timeoutTicking {
		t.Fatal("required question with a deadline did not start countdown ticks")
	}
	extended := snap
	extended.Version = 2
	extended.Deadline = now.Add(10 * time.Minute)
	m.handleQuestionState(extended)
	if !m.question.timeoutTicking {
		t.Fatal("deadline extension cleared the active countdown tick chain")
	}
	expired := extended
	expired.Version = 3
	expired.Outcome = tools.QuestionOutcomeNoResponse
	expired.Dependency = agent.QuestionDependencyTimedOut
	expired.Reason = agent.QuestionReasonInactivityTimeout
	expired.Deadline = time.Time{}
	m.handleQuestionState(expired)
	if m.question.request != nil || m.mode != ModeInsert {
		t.Fatalf("timed-out question dialog stayed open: request=%v mode=%v", m.question.request, m.mode)
	}
}

func TestQuestionDecisionCardShowsTimeoutIsNotConsent(t *testing.T) {
	fact := agent.QuestionFact{
		Operation: "expire",
		Updates: []agent.QuestionSnapshot{{
			Item:       tools.QuestionItem{Header: "Publish", Question: "Publish the release?"},
			Outcome:    tools.QuestionOutcomeNoResponse,
			Dependency: agent.QuestionDependencyTimedOut,
			Reason:     agent.QuestionReasonInactivityTimeout,
		}},
		Result: &tools.QuestionAnswer{Outcome: tools.QuestionOutcomeNoResponse},
	}
	block := questionTranscriptBlock(questionDecisionMessage(t, message.KindQuestionResult, fact), 1)
	if block == nil {
		t.Fatal("timeout has no decision card")
	}
	want := agent.QuestionDecisionNoticeForFact(fact)
	if !strings.Contains(block.Content, want) || !strings.Contains(want, "not user consent or authorization") {
		t.Fatalf("timeout card %q missing notice %q", block.Content, want)
	}
}

func TestQuestionRequiredQueuedInteractionResumesAfterReceipt(t *testing.T) {
	backend := &questionResolverAgent{accepted: true}
	m := NewModelWithSize(backend, 80, 24)
	now := time.Now()
	snap := requiredQuestionSnapshot("q-inflight", now.Add(5*time.Minute))
	m.mode = ModeInsert
	_ = m.handleQuestionState(snap)
	runQuestionCmd(&m, m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyDown})))
	if len(backend.interacts) != 1 {
		t.Fatalf("first interaction operations = %d, want 1", len(backend.interacts))
	}
	m.question.interacting = true
	m.question.lastInteract = time.Now().Add(-questionInteractInterval - time.Millisecond)
	_ = m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyDown}))
	if !m.question.interactQueued {
		t.Fatal("interaction during an in-flight operation was dropped")
	}
	cmd := m.handleQuestionOperation(questionOperationMsg{id: snap.ID, generation: m.questionGeneration, operation: agent.QuestionOpInteract, receipt: agent.QuestionReceipt{Accepted: true}})
	if cmd == nil {
		t.Fatal("queued interaction did not resume after the in-flight receipt")
	}
	runQuestionCmd(&m, cmd)
	if len(backend.interacts) != 2 {
		t.Fatalf("interaction operations after receipt = %d, want 2", len(backend.interacts))
	}
	if m.question.interactQueued {
		t.Fatal("queued interaction remained pending after it was sent")
	}
}

func TestQuestionRequiredInteractionBypassesThrottleNearDeadline(t *testing.T) {
	backend := &questionResolverAgent{accepted: true}
	m := NewModelWithSize(backend, 80, 24)
	now := time.Now()
	snap := requiredQuestionSnapshot("q-urgent", now.Add(5*time.Minute))
	m.mode = ModeInsert
	_ = m.handleQuestionState(snap)
	runQuestionCmd(&m, m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyDown})))
	if len(backend.interacts) != 1 {
		t.Fatalf("first interaction operations = %d, want 1", len(backend.interacts))
	}
	m.question.deadline = time.Now().Add(questionInteractDeadlineMargin / 2)
	m.question.lastInteract = time.Now()
	runQuestionCmd(&m, m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyDown})))
	if len(backend.interacts) != 2 {
		t.Fatalf("near-deadline interaction operations = %d, want immediate second operation", len(backend.interacts))
	}
	if m.question.interactQueued || m.question.interactTickScheduled {
		t.Fatalf("near-deadline interaction queued=%v tickScheduled=%v, want immediate send", m.question.interactQueued, m.question.interactTickScheduled)
	}
}

func TestQuestionRequiredIgnoresUnrelatedKeysForInteraction(t *testing.T) {
	backend := &questionResolverAgent{accepted: true}
	m := NewModelWithSize(backend, 80, 24)
	now := time.Now()
	snap := requiredQuestionSnapshot("q-unrelated", now.Add(5*time.Minute))
	m.mode = ModeInsert
	_ = m.handleQuestionState(snap)
	_ = m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyF1}))
	_ = m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyPgUp}))
	_ = m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyPgDown}))
	if len(backend.interacts) != 0 {
		t.Fatalf("unrelated or scrolling keys sent %d interaction operations, want 0", len(backend.interacts))
	}
	runQuestionCmd(&m, m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyDown})))
	if len(backend.interacts) != 1 {
		t.Fatalf("answer navigation operations = %d, want 1", len(backend.interacts))
	}
}

func TestQuestionRequiredMouseScrollingDoesNotResetTimeout(t *testing.T) {
	backend := &questionResolverAgent{accepted: true}
	m := NewModelWithSize(backend, 80, 24)
	now := time.Now()
	snap := requiredQuestionSnapshot("q-scroll", now.Add(5*time.Minute))
	m.mode = ModeInsert
	_ = m.handleQuestionState(snap)

	for _, mouse := range []tea.MouseWheelMsg{
		{X: 0, Y: 0, Button: tea.MouseWheelUp},
		{X: 79, Y: 0, Button: tea.MouseWheelDown},
	} {
		cmd, handled := m.handleModalMouseMsg(mouse)
		if !handled {
			t.Fatal("question modal did not handle the mouse wheel")
		}
		runQuestionCmd(&m, cmd)
	}
	if len(backend.interacts) != 0 {
		t.Fatalf("mouse scrolling sent %d interaction operations, want 0", len(backend.interacts))
	}
}
