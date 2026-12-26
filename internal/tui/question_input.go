package tui

import (
	"maps"
	"slices"
	"strings"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/tools"
)

// handleQuestionKey processes key events while in ModeQuestion.
func (m *Model) handleQuestionKey(msg tea.KeyMsg) tea.Cmd {
	activity := m.questionKeyIsActivity(msg)
	cmd := m.handleQuestionKeyInput(msg)
	var interact tea.Cmd
	if activity && m.question.request != nil {
		interact = m.beginQuestionInteraction()
	}
	return tea.Batch(interact, cmd)
}

func (m *Model) questionKeyIsActivity(msg tea.KeyMsg) bool {
	if m.question.request == nil {
		return false
	}
	key := msg.Key()
	q := m.question.request.Item
	if m.question.custom || len(q.Options) == 0 {
		if key.Text != "" {
			return true
		}
		switch key.Code {
		case tea.KeySpace, tea.KeyBackspace, tea.KeyDelete, tea.KeyEnter, tea.KeyTab,
			tea.KeyLeft, tea.KeyRight, tea.KeyUp, tea.KeyDown, tea.KeyHome, tea.KeyEnd:
			return true
		}
		if key.Mod&tea.ModCtrl != 0 {
			switch key.Code {
			case 'a', 'b', 'd', 'e', 'f', 'h', 'k', 'n', 'p', 'u', 'w', 'y':
				return true
			}
		}
		if key.Mod&tea.ModAlt != 0 && (key.Code == tea.KeyBackspace || key.Code == tea.KeyDelete) {
			return true
		}
		return false
	}
	if key.Mod != 0 {
		return false
	}
	switch key.Code {
	case tea.KeyUp, tea.KeyDown, tea.KeySpace, tea.KeyEnter, tea.KeyTab, 'j', 'k':
		return true
	}
	return key.Code >= '1' && key.Code <= '9'
}

func (m *Model) handleQuestionKeyInput(msg tea.KeyMsg) tea.Cmd {
	if m.question.request == nil {
		return nil
	}
	if msg.String() == "esc" {
		// In the custom text input Esc returns to the option list; only the
		// option list (and text-only questions) bind Esc to cancel. A
		// timed-out question has nothing left to cancel, so that Esc only
		// closes the dialog without sending an answer.
		if m.question.custom && m.leaveQuestionCustomInput() {
			return nil
		}
		if m.activeQuestionTimedOut() {
			return m.handleQuestionResolved(m.question.requestID)
		}
		return m.cancelQuestion()
	}
	if msg.String() == "pgup" || msg.String() == "pgdown" {
		delta := max(m.question.visibleBodyHeight, 1)
		if msg.String() == "pgup" {
			delta = -delta
		}
		if m.scrollQuestion(delta) {
			return nil
		}
		// The question body has no more room: page the conversation instead,
		// matching the pointer-aware wheel behavior.
		if msg.String() == "pgup" {
			return m.pageTranscript(-1)
		}
		return m.pageTranscript(1)
	}
	q := m.question.request.Item

	// If custom text input is focused, route most keys to the textarea.
	if m.question.custom || len(q.Options) == 0 {
		return m.handleQuestionTextKey(msg)
	}

	return m.handleQuestionOptionKey(msg, q)
}

// handleQuestionOptionKey handles keys while navigating the option list.
func (m *Model) handleQuestionOptionKey(msg tea.KeyMsg, q tools.QuestionItem) tea.Cmd {
	key := msg.String()
	if key == "j" || key == "k" || key == "up" || key == "down" || key == "space" || (len(key) == 1 && key >= "1" && key <= "9") {
		m.question.followCursor = true
	}
	optCount := len(q.Options) + 1 // +1 for the "custom" virtual entry
	if msg.Key().Code == tea.KeySpace {
		idx := m.question.cursor
		if idx == len(q.Options) {
			// Space on "custom" entry → switch to text input
			m.question.custom = true
			m.question.input.Focus()
			m.recalcViewportSize()
			return textareaBlinkCmd()
		}
		if q.Multiple {
			if m.question.selected[idx] {
				delete(m.question.selected, idx)
			} else {
				m.question.selected[idx] = true
			}
		}
		return nil
	}

	switch {
	// Navigation
	case msg.Key().Code == tea.KeyDown || msg.String() == "j":
		if m.question.cursor < optCount-1 {
			m.question.cursor++
		}
		return nil
	case msg.Key().Code == tea.KeyUp || msg.String() == "k":
		if m.question.cursor > 0 {
			m.question.cursor--
		}
		return nil

	// Confirm / submit
	case isPlainKey(msg, tea.KeyEnter):
		idx := m.question.cursor
		// "Custom" virtual entry
		if idx == len(q.Options) {
			m.question.custom = true
			m.question.input.Focus()
			m.recalcViewportSize()
			return textareaBlinkCmd()
		}
		if q.Multiple {
			// Enter in multi-select mode: if nothing toggled, toggle current + submit
			if len(m.question.selected) == 0 {
				m.question.selected[idx] = true
			}
			return m.submitCurrentQuestion(q)
		}
		// Single-select: pick current
		m.question.selected = map[int]bool{idx: true}
		return m.submitCurrentQuestion(q)

	// Number keys 1-9 for quick selection
	case len(msg.String()) == 1 && msg.String() >= "1" && msg.String() <= "9":
		num := int(msg.String()[0] - '0')
		idx := num - 1
		if idx < len(q.Options) {
			if q.Multiple {
				if m.question.selected[idx] {
					delete(m.question.selected, idx)
				} else {
					m.question.selected[idx] = true
				}
			} else {
				m.question.selected = map[int]bool{idx: true}
				return m.submitCurrentQuestion(q)
			}
		}
		return nil

	// Tab → switch to custom input
	case msg.Key().Code == tea.KeyTab:
		m.question.custom = true
		m.question.input.Focus()
		m.recalcViewportSize()
		return textareaBlinkCmd()
	}

	return nil
}

// handleQuestionTextKey handles keys while the custom text input is focused.
func (m *Model) handleQuestionTextKey(msg tea.KeyMsg) tea.Cmd {
	switch {
	case isPlainKey(msg, tea.KeyEnter):
		text := m.question.input.Value()
		if strings.TrimSpace(text) == "" {
			return nil // ignore empty submit
		}
		return m.resolveQuestion([]string{text})

	case msg.Key().Code == tea.KeyTab:
		// Tab goes back to option selection.
		m.leaveQuestionCustomInput()
		return nil

	default:
		var cmd tea.Cmd
		m.question.input, cmd = m.question.input.Update(msg)
		return cmd
	}
}

// leaveQuestionCustomInput returns from the custom text input to the option
// list and keeps the draft. It reports whether there was an option list to
// return to; text-only questions have none.
func (m *Model) leaveQuestionCustomInput() bool {
	if m.question.request == nil || len(m.question.request.Item.Options) == 0 {
		return false
	}
	m.question.custom = false
	m.question.followCursor = true
	m.question.input.Blur()
	m.recalcViewportSize()
	return true
}

// submitCurrentQuestion submits selected options in their display order.
func (m *Model) submitCurrentQuestion(q tools.QuestionItem) tea.Cmd {
	var selected []string
	for i, option := range q.Options {
		if m.question.selected[i] {
			selected = append(selected, option.ID)
		}
	}
	if len(selected) == 0 {
		return nil // nothing selected, no-op
	}
	return m.resolveQuestion(selected)
}

// submitQuestionOperation queues a local question decision and releases the
// modal as soon as the agent accepts it into the ordered event stream.
func (m *Model) submitQuestionOperation(op agent.QuestionOperation) tea.Cmd {
	if m.question.request == nil {
		return nil
	}
	if m.agent == nil {
		return m.enqueueToast("Question: agent is unavailable", "warn")
	}
	op.OperationID = questionOperationID(m.question.requestID, op.Operation)
	request := *m.question.request
	request.Item.Options = slices.Clone(request.Item.Options)
	selected := make(map[int]bool, len(m.question.selected))
	maps.Copy(selected, m.question.selected)
	submission := questionSubmission{
		request:      request,
		requestID:    m.question.requestID,
		prevMode:     m.question.prevMode,
		operation:    op.Operation,
		custom:       m.question.custom,
		selected:     selected,
		text:         m.question.input.Value(),
		sessionEpoch: m.sessionTranscriptEpoch,
	}
	if err := m.agent.SubmitQuestionOperation(op); err != nil {
		return m.enqueueToast("Question: "+err.Error(), "warn")
	}
	switch op.Operation {
	case agent.QuestionOpAnswer, agent.QuestionOpRevise, agent.QuestionOpWithdraw, agent.QuestionOpReplace:
		m.clearProgramStatusResult()
	}
	if m.questionSubmissions == nil {
		m.questionSubmissions = make(map[string]questionSubmission)
	}
	m.questionSubmissions[op.OperationID] = submission
	return m.handleQuestionResolved(m.question.requestID)
}

// cancelQuestion withdraws the question's requirement. A question can only be
// answered or cancelled — there is no "declined" state that keeps the
// requirement pending while hiding the dialog — so Esc cancels it from the
// option list, and it is the only binding that does; in the custom text input
// Esc first returns to the option list. The withdrawal carries an explicit
// user-facing sentence naming the question, so the transcript reads like any
// other cancelled tool call instead of a raw question ID. Every other key,
// Ctrl+W included, stays an ordinary editing key: a terminal that intercepts it
// never delivers it here, so app-side removal would only disable word deletion
// where the binding does work.
func (m *Model) cancelQuestion() tea.Cmd {
	userText := "Cancelled this question"
	if header := strings.TrimSpace(m.question.request.Item.Header); header != "" {
		userText += ": " + header
	}
	return m.submitQuestionOperation(agent.QuestionOperation{
		Operation:  agent.QuestionOpWithdraw,
		QuestionID: m.question.requestID,
		UserText:   userText,
	})
}

// resolveQuestion submits an explicit answer. The dialog closes after Core
// acknowledgment; failed submissions keep the dialog for retry.
func (m *Model) resolveQuestion(answers []string) tea.Cmd {
	operation := agent.QuestionOpAnswer
	if m.activeQuestionTimedOut() {
		operation = agent.QuestionOpRevise
	}
	return m.submitQuestionOperation(agent.QuestionOperation{
		Operation:  operation,
		QuestionID: m.question.requestID,
		Answers:    answers,
		Custom:     m.question.custom || len(m.question.request.Item.Options) == 0,
	})
}

func textareaBlinkCmd() tea.Cmd {
	return tea.Cmd(nil)
}
