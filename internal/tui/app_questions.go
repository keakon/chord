package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	tea "github.com/keakon/bubbletea/v2"
	"github.com/keakon/x/ansi"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

type questionOperationMsg struct {
	id         string
	generation uint64
	operation  string
	receipt    agent.QuestionReceipt
	err        error
}

type questionSubmission struct {
	request      QuestionRequest
	requestID    string
	prevMode     Mode
	operation    string
	custom       bool
	selected     map[int]bool
	text         string
	sessionEpoch uint64
}

func (m *Model) questionOperation(op agent.QuestionOperation) tea.Cmd {
	backend := m.agent
	generation := m.questionGeneration
	if backend == nil {
		return nil
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		receipt, err := backend.ApplyQuestionOperation(ctx, op)
		return questionOperationMsg{id: op.QuestionID, generation: generation, operation: op.Operation, receipt: receipt, err: err}
	}
}
func questionOperationID(id, op string) string {
	return fmt.Sprintf("tui:%s:%s:%d", id, op, time.Now().UnixNano())
}

func isTimedOutQuestion(q agent.QuestionSnapshot) bool {
	return q.Outcome == tools.QuestionOutcomeNoResponse && q.Dependency == agent.QuestionDependencyTimedOut
}

func questionShowsCountdown(item tools.QuestionItem) bool {
	return item.ResponsePolicy == tools.QuestionPolicyDefaultAllowed || item.ResponsePolicy == tools.QuestionPolicyOptional
}

func (m *Model) activeQuestionTimedOut() bool {
	if m.question.request == nil {
		return false
	}
	q, ok := m.questionRecords[m.question.requestID]
	return ok && isTimedOutQuestion(q)
}

// questionHasDraftText reports whether the active dialog's text input holds a
// non-blank draft, including one kept after returning to the option list.
func (m *Model) questionHasDraftText() bool {
	return strings.TrimSpace(m.question.input.Value()) != ""
}

func (m *Model) handleQuestionState(q agent.QuestionSnapshot) tea.Cmd {
	if m.questionRecords == nil {
		m.questionRecords = map[string]agent.QuestionSnapshot{}
		m.questionShown = map[string]bool{}
	}
	if m.questionShown == nil {
		m.questionShown = map[string]bool{}
	}
	if old, ok := m.questionRecords[q.ID]; ok && old.Version >= q.Version {
		return nil
	}
	m.questionRecords[q.ID] = q
	// A timed-out dialog stays open only to protect text the user already
	// typed; without a draft there is nothing to lose, so it closes like any
	// other terminal question.
	keepTimedOutDialog := m.question.requestID == q.ID && m.question.request != nil && isTimedOutQuestion(q) && m.questionHasDraftText()
	if ((!q.Visible && q.Outcome == "") || q.Outcome != "") && !keepTimedOutDialog {
		m.removeQueuedQuestion(q.ID)
		return m.handleQuestionResolved(q.ID)
	}
	if m.question.requestID == q.ID && m.question.request != nil {
		req := questionRequestFromSnapshot(q)
		m.question.request = &req
		m.question.deadline = q.Deadline
		if keepTimedOutDialog {
			m.question.deadline = time.Time{}
			m.question.timeoutTicking = false
			m.question.interacting = false
			m.question.interactQueued = false
			m.question.interactTickScheduled = false
		} else if q.Deadline.IsZero() {
			m.question.timeoutTicking = false
		}
		m.question.interacted = q.Timer == agent.QuestionTimerCancelled && q.Item.ResponsePolicy != tools.QuestionPolicyUserRequired
		m.question.renderCacheText = ""
		var tick tea.Cmd
		if !questionShowsCountdown(q.Item) {
			m.question.timeoutTicking = false
		} else if !q.Deadline.IsZero() && !m.question.timeoutTicking {
			m.question.timeoutTicking = true
			tick = questionTimeoutTick(m.questionGeneration)
		}
		return tea.Batch(tick, m.confirmQuestionPresentation())
	}
	if !m.questionShown[q.ID] {
		m.questionShown[q.ID] = true
		return m.enqueueDialog(pendingDialog{questionID: q.ID, arrivedAt: time.Now()})
	}
	return nil
}

func questionRequestFromSnapshot(q agent.QuestionSnapshot) QuestionRequest {
	return QuestionRequest{Item: q.Item, Deadline: q.Deadline, AgentID: q.AgentID}
}

// Automatic presentation is not user interaction and must not cancel a timer.
func (m *Model) presentQuestionByID(id string, prev Mode) tea.Cmd {
	q, ok := m.questionRecords[id]
	if !ok {
		return nil
	}
	if draft, ok := m.questionDrafts[id]; ok {
		prev = draft.prevMode
	}
	cmd := m.presentQuestionRequest(questionDialog{request: questionRequestFromSnapshot(q), requestID: id}, prev)
	if q.Outcome != "" {
		return cmd
	}
	return tea.Batch(cmd, m.confirmQuestionPresentation())
}

func (m *Model) handleQuestionOperationResult(evt agent.QuestionOperationResultEvent) tea.Cmd {
	submission, ok := m.questionSubmissions[evt.OperationID]
	if !ok {
		if evt.Receipt.Accepted {
			return nil
		}
		reason := evt.Receipt.Error
		if reason == "" {
			reason = "question operation was not accepted"
		}
		return m.enqueueToast("Question: "+reason, "warn")
	}
	delete(m.questionSubmissions, evt.OperationID)
	if evt.Receipt.Accepted {
		return nil
	}
	reason := evt.Receipt.Error
	if reason == "" {
		reason = "question operation was not accepted"
	}
	toast := m.enqueueToast("Question: "+reason, "warn")
	if submission.sessionEpoch != m.sessionTranscriptEpoch || strings.Contains(reason, "outcome requires recovery") {
		return toast
	}
	if q, exists := m.questionRecords[submission.requestID]; exists && q.Outcome != "" &&
		!(submission.operation == agent.QuestionOpRevise && isTimedOutQuestion(q)) {
		return toast
	}
	return tea.Batch(toast, m.restoreQuestionSubmission(submission))
}

func (m *Model) restoreQuestionSubmission(submission questionSubmission) tea.Cmd {
	if m.question.request != nil && m.question.requestID == submission.requestID {
		m.restoreQuestionSubmissionDraft(submission)
		return nil
	}
	if m.questionRecords == nil {
		m.questionRecords = make(map[string]agent.QuestionSnapshot)
	}
	if _, exists := m.questionRecords[submission.requestID]; !exists {
		m.questionRecords[submission.requestID] = agent.QuestionSnapshot{
			ID:       submission.requestID,
			Item:     submission.request.Item,
			Deadline: submission.request.Deadline,
			Visible:  true,
		}
	}
	if m.questionDrafts == nil {
		m.questionDrafts = make(map[string]questionSubmission)
	}
	m.questionDrafts[submission.requestID] = submission
	m.removeQueuedQuestion(submission.requestID)
	m.pendingDialogs = append(m.pendingDialogs, pendingDialog{questionID: submission.requestID, arrivedAt: time.Now()})
	if m.question.request == nil && !m.dialogActive() && m.mode == submission.prevMode {
		m.removeQueuedQuestion(submission.requestID)
		return m.presentQuestionByID(submission.requestID, submission.prevMode)
	}
	return nil
}

func (m *Model) restoreQuestionSubmissionDraft(submission questionSubmission) {
	m.question.custom = submission.custom
	m.question.selected = make(map[int]bool, len(submission.selected))
	maps.Copy(m.question.selected, submission.selected)
	m.question.input.SetValue(submission.text)
	if submission.custom || len(submission.request.Item.Options) == 0 {
		m.question.input.Focus()
	} else {
		m.question.input.Blur()
	}
	m.question.renderCacheText = ""
	m.recalcViewportSize()
}

func (m *Model) beginQuestionInteraction() tea.Cmd {
	if m.question.request == nil {
		return nil
	}
	q, ok := m.questionRecords[m.question.requestID]
	if !ok || q.Outcome != "" || q.Timer == agent.QuestionTimerDisabled || q.Timer == agent.QuestionTimerCancelled {
		return nil
	}
	if q.Item.ResponsePolicy == tools.QuestionPolicyUserRequired {
		if q.Timer != agent.QuestionTimerArmed {
			return nil
		}
		now := time.Now()
		if !m.question.deadline.IsZero() && !now.Before(m.question.deadline) {
			return nil
		}
		if m.question.interacting {
			m.question.interactQueued = true
			return nil
		}
		if !m.questionInteractionUrgent(now) {
			if wait := m.questionInteractionWait(now); wait > 0 {
				m.question.interactQueued = true
				if m.question.interactTickScheduled {
					return nil
				}
				m.question.interactTickScheduled = true
				return questionInteractTick(m.questionGeneration, m.question.requestID, wait)
			}
		}
		m.question.lastInteract = now
		m.question.interactQueued = false
	} else if m.question.interacted || m.question.interacting {
		return nil
	}
	m.question.interacting = true
	m.question.renderCacheText = ""
	return m.questionOperation(agent.QuestionOperation{Operation: agent.QuestionOpInteract, OperationID: questionOperationID(q.ID, agent.QuestionOpInteract), QuestionID: q.ID})
}

func (m *Model) questionInteractionUrgent(now time.Time) bool {
	if m.question.deadline.IsZero() {
		return false
	}
	remaining := m.question.deadline.Sub(now)
	return remaining > 0 && remaining <= questionInteractDeadlineMargin
}

func (m *Model) questionInteractionWait(now time.Time) time.Duration {
	wait := time.Duration(0)
	if !m.question.lastInteract.IsZero() {
		if since := now.Sub(m.question.lastInteract); since < questionInteractInterval {
			wait = questionInteractInterval - since
		}
	}
	if !m.question.deadline.IsZero() {
		remaining := m.question.deadline.Sub(now) - questionInteractDeadlineMargin
		if remaining < wait {
			wait = max(remaining, 0)
		}
	}
	return wait
}

func (m *Model) handleQuestionInteractTick(msg questionInteractTickMsg) tea.Cmd {
	if msg.generation != m.questionGeneration || m.question.request == nil || m.question.requestID != msg.requestID || !m.question.interactQueued {
		return nil
	}
	m.question.interactTickScheduled = false
	if m.question.interacting {
		return nil
	}
	return m.beginQuestionInteraction()
}

func (m *Model) removeQueuedQuestion(id string) {
	m.pendingDialogs = slices.DeleteFunc(m.pendingDialogs, func(d pendingDialog) bool { return d.questionID == id })
}

func (m *Model) handleQuestionOperation(msg questionOperationMsg) tea.Cmd {
	// Receipts can arrive after a terminal event or session switch.
	if msg.generation != m.questionGeneration || m.question.request == nil || m.question.requestID != msg.id {
		return nil
	}
	if msg.err != nil || !msg.receipt.Accepted {
		reason := msg.receipt.Error
		if msg.err != nil {
			reason = msg.err.Error()
		}
		if m.question.requestID == msg.id {
			m.question.interacting = false
			if msg.operation == agent.QuestionOpInteract {
				m.question.lastInteract = time.Time{}
				m.question.interactQueued = false
			}
		}
		return m.enqueueToast("Question: "+reason, "warn")
	}
	if m.question.requestID == msg.id {
		switch msg.operation {
		case agent.QuestionOpInteract:
			m.question.interacting = false
			if q, ok := m.questionRecords[msg.id]; ok && q.Item.ResponsePolicy != tools.QuestionPolicyUserRequired {
				m.question.interacted = true
				m.question.deadline = time.Time{}
			}
			m.question.renderCacheText = ""
			if m.question.interactQueued {
				return m.beginQuestionInteraction()
			}
		case agent.QuestionOpAnswer, agent.QuestionOpWithdraw:
			return m.handleQuestionResolved(msg.id)
		}
	}
	return nil
}
func (m *Model) restoreQuestionProjection(msgs []message.Message) {
	records := map[string]agent.QuestionSnapshot{}
	for _, msg := range msgs {
		if len(msg.Question) == 0 {
			continue
		}
		var fact agent.QuestionFact
		if json.Unmarshal(msg.Question, &fact) != nil {
			continue
		}
		for _, q := range fact.Updates {
			if old, ok := records[q.ID]; !ok || q.Version > old.Version {
				records[q.ID] = q
			}
		}
	}
	for id, q := range m.questionRecords {
		if loaded, ok := records[id]; !ok || q.Version > loaded.Version {
			records[id] = q
		}
	}
	m.questionRecords = records
	if m.questionShown == nil {
		m.questionShown = map[string]bool{}
	}
	var visible []agent.QuestionSnapshot
	for _, q := range records {
		if q.Visible && q.Outcome == "" && !m.questionShown[q.ID] {
			visible = append(visible, q)
		}
	}
	slices.SortFunc(visible, func(a, b agent.QuestionSnapshot) int {
		if a.TurnID != b.TurnID {
			if a.TurnID < b.TurnID {
				return -1
			}
			return 1
		}
		if a.BatchID == b.BatchID {
			return a.Index - b.Index
		}
		return strings.Compare(a.ID, b.ID)
	})
	for _, q := range visible {
		m.questionShown[q.ID] = true
		if m.question.requestID != q.ID {
			m.pendingDialogs = append(m.pendingDialogs, pendingDialog{questionID: q.ID, arrivedAt: time.Now()})
		}
	}
}

// A timer can start only when the answer UI and its default are visible.
func (m *Model) confirmQuestionPresentation() tea.Cmd {
	if m.mode != ModeQuestion || m.question.request == nil || m.question.interacted || m.question.interacting {
		return nil
	}
	// The read-only history layer covers the screen, so the question is not
	// visible: reporting it here would arm its default-answer timer for a
	// question the user cannot see. A timer that already started keeps
	// running; only a new presentation is withheld.
	if m.compactionHistoryActive() {
		return nil
	}
	q := m.questionRecords[m.question.requestID]
	if q.Timer != agent.QuestionTimerAwaiting && q.Timer != agent.QuestionTimerSuspended {
		return nil
	}
	rendered := ansi.Strip(m.renderQuestionDialog())
	if q.Item.DefaultOptionID != "" {
		for _, o := range q.Item.Options {
			if o.ID == q.Item.DefaultOptionID && !strings.Contains(rendered, "Default: "+sanitizeToolDisplayText(o.Label)) {
				return nil
			}
		}
	}
	if m.question.visibleBodyHeight <= 0 {
		return nil
	}
	return m.questionOperation(agent.QuestionOperation{Operation: agent.QuestionOpPresented, OperationID: fmt.Sprintf("tui:presented:%s:%d", q.ID, q.Version), QuestionID: q.ID, Version: q.Version, BindingID: q.BindingID, SupportsInteraction: true})
}
