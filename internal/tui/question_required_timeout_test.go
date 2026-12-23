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

func timedOutQuestionSnapshot(snap agent.QuestionSnapshot) agent.QuestionSnapshot {
	expired := snap
	expired.Version = snap.Version + 1
	expired.Outcome = tools.QuestionOutcomeNoResponse
	expired.Dependency = agent.QuestionDependencyTimedOut
	expired.Reason = agent.QuestionReasonInactivityTimeout
	expired.Timer = agent.QuestionTimerDisabled
	expired.Deadline = time.Time{}
	return expired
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

func TestQuestionRequiredTimeoutDoesNotRenderOrTickCountdown(t *testing.T) {
	backend := &questionResolverAgent{accepted: true}
	m := NewModelWithSize(backend, 80, 24)
	now := time.Now()
	snap := requiredQuestionSnapshot("q-tick", now.Add(5*time.Minute))
	m.mode = ModeInsert
	_ = m.handleQuestionState(snap)
	if m.question.timeoutTicking {
		t.Fatal("required question should not start a visible countdown tick")
	}
	extended := snap
	extended.Version = 2
	extended.Deadline = now.Add(10 * time.Minute)
	m.handleQuestionState(extended)
	if m.question.timeoutTicking {
		t.Fatal("required deadline extension should not start a visible countdown tick")
	}
	rendered := terminaltext.StripANSI(m.renderQuestionDialog())
	if strings.Contains(rendered, "Closes in") || strings.Contains(rendered, "Auto-select in") {
		t.Fatalf("required question rendered a countdown:\n%s", rendered)
	}
	m.handleQuestionState(timedOutQuestionSnapshot(extended))
	if m.question.request != nil || m.mode != ModeInsert {
		t.Fatalf("timed-out question without a draft stayed open: request=%v mode=%v", m.question.request, m.mode)
	}
	if len(backend.calls) != 0 {
		t.Fatalf("closing a timed-out question sent operations: %+v", backend.calls)
	}
}

func TestQuestionRequiredTimeoutClosesWithoutDraftText(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(m *Model)
	}{
		{name: "untouched"},
		{name: "option selected", setup: func(m *Model) {
			runQuestionCmd(m, m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyDown})))
		}},
		{name: "empty custom input", setup: func(m *Model) {
			runQuestionCmd(m, m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyTab})))
		}},
		{name: "blank custom input", setup: func(m *Model) {
			runQuestionCmd(m, m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyTab})))
			m.question.input.SetValue("  \n ")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &questionResolverAgent{accepted: true}
			m := NewModelWithSize(backend, 80, 24)
			m.mode = ModeInsert
			snap := requiredQuestionSnapshot("q-timeout-close", time.Now().Add(5*time.Minute))
			_ = m.handleQuestionState(snap)
			if tc.setup != nil {
				tc.setup(&m)
			}
			_ = m.handleQuestionState(timedOutQuestionSnapshot(snap))
			if m.question.request != nil || m.mode != ModeInsert {
				t.Fatalf("timed-out question stayed open: request=%v mode=%v", m.question.request, m.mode)
			}
			if len(backend.calls) != 0 {
				t.Fatalf("timeout close sent operations: %+v", backend.calls)
			}
		})
	}
}

func TestQuestionDefaultAllowedStillRendersCountdown(t *testing.T) {
	m := NewModelWithSize(nil, 80, 24)
	snap := agent.QuestionSnapshot{
		ID:       "q-default-countdown",
		Visible:  true,
		Version:  1,
		Timer:    agent.QuestionTimerArmed,
		Deadline: time.Now().Add(time.Minute),
		Item: tools.QuestionItem{
			Header:          "Choice",
			Question:        "Pick one",
			ResponsePolicy:  tools.QuestionPolicyDefaultAllowed,
			DefaultOptionID: "one",
			Options:         []tools.QuestionOption{{ID: "one", Label: "One"}, {ID: "two", Label: "Two"}},
		},
	}
	_ = m.handleQuestionState(snap)
	if !m.question.timeoutTicking {
		t.Fatal("default_allowed question did not start its countdown tick")
	}
	rendered := terminaltext.StripANSI(m.renderQuestionDialog())
	if !strings.Contains(rendered, "Auto-select in") {
		t.Fatalf("default_allowed question lost its countdown:\n%s", rendered)
	}
}

func TestQuestionRequiredTimeoutKeepsDraftWithUnchangedControls(t *testing.T) {
	backend := &questionResolverAgent{accepted: true}
	m := NewModelWithSize(backend, 80, 24)
	now := time.Now()
	snap := requiredQuestionSnapshot("q-timeout-draft", now.Add(5*time.Minute))
	snap.Item.Multiple = true
	m.mode = ModeInsert
	_ = m.handleQuestionState(snap)
	runQuestionCmd(&m, m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeySpace})))
	runQuestionCmd(&m, m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyTab})))
	m.question.input.SetValue("draft answer")

	_ = m.handleQuestionState(timedOutQuestionSnapshot(snap))
	if m.question.request == nil || m.mode != ModeQuestion {
		t.Fatalf("timed-out question with a draft closed: request=%v mode=%v", m.question.request, m.mode)
	}
	if m.question.deadline != (time.Time{}) || m.question.timeoutTicking {
		t.Fatalf("timed-out question kept timer state: deadline=%v ticking=%v", m.question.deadline, m.question.timeoutTicking)
	}
	if !m.question.custom || m.question.input.Value() != "draft answer" || !m.question.selected[0] {
		t.Fatalf("timeout changed dialog state: custom=%v text=%q selected=%v", m.question.custom, m.question.input.Value(), m.question.selected)
	}
	rendered := terminaltext.StripANSI(m.renderQuestionDialog())
	for _, want := range []string{"Question timed out; an answer now is sent as a late reply.", "Pick one", "Tab/Esc", "options"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("timed-out question dialog missing %q:\n%s", want, rendered)
		}
	}
	if strings.Contains(rendered, "Closes in") || strings.Contains(rendered, "Auto-select in") {
		t.Fatalf("timed-out required question still rendered a countdown:\n%s", rendered)
	}

	runQuestionCmd(&m, m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEscape})))
	if m.question.request == nil || m.question.custom || m.question.input.Value() != "draft answer" {
		t.Fatalf("first Esc did not return to options: request=%v custom=%v text=%q", m.question.request, m.question.custom, m.question.input.Value())
	}
	rendered = terminaltext.StripANSI(m.renderQuestionDialog())
	if !strings.Contains(rendered, "close") || strings.Contains(rendered, "cancel") {
		t.Fatalf("timed-out option list should offer Esc close, not cancel:\n%s", rendered)
	}
	runQuestionCmd(&m, m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyTab})))
	if !m.question.custom || m.question.input.Value() != "draft answer" {
		t.Fatalf("Tab did not return to the kept draft: custom=%v text=%q", m.question.custom, m.question.input.Value())
	}
	runQuestionCmd(&m, m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEscape})))
	runQuestionCmd(&m, m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEscape})))
	if len(backend.calls) != 0 {
		t.Fatalf("Esc after timeout sent question operation: %+v", backend.calls)
	}
	if m.question.request != nil || m.mode != ModeInsert {
		t.Fatalf("second Esc did not only close the dialog: request=%v mode=%v", m.question.request, m.mode)
	}
}

func TestQuestionRequiredTimeoutKeepsDraftFromOptionList(t *testing.T) {
	backend := &questionResolverAgent{accepted: true}
	m := NewModelWithSize(backend, 80, 24)
	m.mode = ModeInsert
	snap := requiredQuestionSnapshot("q-timeout-option", time.Now().Add(5*time.Minute))
	_ = m.handleQuestionState(snap)
	runQuestionCmd(&m, m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyTab})))
	m.question.input.SetValue("draft answer")
	runQuestionCmd(&m, m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEscape})))

	_ = m.handleQuestionState(timedOutQuestionSnapshot(snap))
	if m.question.request == nil || m.question.custom {
		t.Fatalf("draft kept behind the option list did not keep the option view: request=%v custom=%v", m.question.request, m.question.custom)
	}
	runQuestionCmd(&m, m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: '2', Text: "2"})))
	if len(backend.calls) != 1 {
		t.Fatalf("late option calls = %+v, want one call", backend.calls)
	}
	call := backend.calls[0]
	if call.op != agent.QuestionOpRevise || call.custom || len(call.answers) != 1 || call.answers[0] != "two" {
		t.Fatalf("late option operation = %+v, want revise option answer", call)
	}
}

func TestQuestionRequiredTimeoutAnswerUsesRevisionAndRestoresRejectedDraft(t *testing.T) {
	backend := &questionResolverAgent{accepted: false}
	m := NewModelWithSize(backend, 80, 24)
	now := time.Now()
	snap := requiredQuestionSnapshot("q-timeout-revise", now.Add(5*time.Minute))
	m.mode = ModeInsert
	_ = m.handleQuestionState(snap)
	runQuestionCmd(&m, m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyTab})))
	m.question.input.SetValue("late answer")
	_ = m.handleQuestionState(timedOutQuestionSnapshot(snap))

	runQuestionCmd(&m, m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter})))
	if len(backend.calls) != 1 {
		t.Fatalf("revision calls = %+v, want one call", backend.calls)
	}
	call := backend.calls[0]
	if call.op != agent.QuestionOpRevise || !call.custom || len(call.answers) != 1 || call.answers[0] != "late answer" {
		t.Fatalf("late answer operation = %+v, want revise custom answer", call)
	}
	if m.question.request == nil || !m.question.custom || m.question.input.Value() != "late answer" {
		t.Fatalf("rejected late answer did not restore draft: request=%v custom=%v text=%q", m.question.request, m.question.custom, m.question.input.Value())
	}
}

func TestQuestionRequiredTimeoutRejectedRevisionDraftSurvivesPendingQueue(t *testing.T) {
	for _, blocker := range []string{"confirm", "mode"} {
		t.Run(blocker, func(t *testing.T) {
			backend := &questionResolverAgent{accepted: false}
			m := NewModelWithSize(backend, 80, 24)
			m.mode = ModeInsert
			snap := requiredQuestionSnapshot("q-timeout-queued-revision", time.Now().Add(5*time.Minute))
			_ = m.handleQuestionState(snap)
			runQuestionCmd(&m, m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyTab})))
			m.question.input.SetValue("late answer")
			_ = m.handleQuestionState(timedOutQuestionSnapshot(snap))

			_ = m.handleQuestionKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))
			if m.question.request != nil || len(backend.results) != 1 {
				t.Fatalf("revision setup: active question=%v results=%d", m.question.request, len(backend.results))
			}
			if blocker == "confirm" {
				m.handleConfirmRequest(confirmRequestMsg{request: ConfirmRequest{
					ToolName:  tools.NameEdit,
					RequestID: "confirm-blocker",
				}})
			} else {
				m.mode = ModeSearch
			}

			_ = m.handleQuestionOperationResult(backend.results[0])
			if len(m.pendingDialogs) != 1 || m.pendingDialogs[0].questionID != snap.ID {
				t.Fatalf("rejected revision draft was not queued: %+v", m.pendingDialogs)
			}
			if q := m.questionRecords[snap.ID]; q.Outcome != tools.QuestionOutcomeNoResponse {
				t.Fatalf("late revision changed original outcome to %q", q.Outcome)
			}

			if blocker == "confirm" {
				_ = m.resolveConfirm(ConfirmResult{Action: ConfirmDeny})
			} else {
				m.mode = ModeInsert
				_ = m.tryPresentNextDialog()
			}
			if m.question.request == nil || m.question.requestID != snap.ID ||
				!m.question.custom || m.question.input.Value() != "late answer" {
				t.Fatalf("rejected draft was not restored: request=%v id=%q custom=%v text=%q",
					m.question.request, m.question.requestID, m.question.custom, m.question.input.Value())
			}
			if q := m.questionRecords[snap.ID]; q.Outcome != tools.QuestionOutcomeNoResponse {
				t.Fatalf("restoring draft changed original outcome to %q", q.Outcome)
			}
		})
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
