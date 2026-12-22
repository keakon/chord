package tui

import (
	"time"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/identity"
)

// focusAgentForRequest orients the viewport to the agent whose confirm or
// question request is about to open. Every model-initiated dialog — permission
// confirm, Done approval, and the Question tool — must be shown against the
// transcript that produced it, so the view switches to the asking agent,
// including the main agent (whose view is the empty focus id). Nothing changes
// when that agent is already focused.
func (m *Model) focusAgentForRequest(agentID string) {
	target := agentID
	if target == identity.MainAgentID {
		target = ""
	}
	if target == m.focusedAgentID {
		return
	}
	m.setFocusedAgent(target)
}

// dialogActive reports whether a model-initiated modal dialog is on screen.
// The TUI renders a single modal at a time, so a request that arrives while one
// is open waits in pendingDialogs instead of replacing the visible dialog.
// Handoff counts as active while its plan-content viewer is open on top of it:
// the decision is still pending.
func (m *Model) dialogActive() bool {
	return m.confirm.request != nil || m.question.request != nil || m.handoffSelect.active() || m.stopJobConfirm.active()
}

func (m *Model) handleConfirmRequest(msg confirmRequestMsg) tea.Cmd {
	return m.enqueueDialog(pendingDialog{confirm: &msg, arrivedAt: time.Now()})
}

// presentConfirmRequest installs a confirmation dialog (permission ask, Done
// approval) as the active modal. prevMode is restored once the dialog closes;
// it is passed in rather than read from m.mode so a queued dialog restores the
// mode that was active before the queue started. arrivedAt is when the request
// reached the TUI: the agent counts its timeout from request creation, so the
// displayed deadline anchors there rather than resetting to show a full timeout
// the agent may already have auto-resolved.
func (m *Model) presentConfirmRequest(msg confirmRequestMsg, prevMode Mode, arrivedAt time.Time) tea.Cmd {
	if m.historyActive() {
		m.closeInputHistory()
		prevMode = ModeInsert
	}
	m.exitRenderFreeze()
	m.focusAgentForRequest(msg.request.AgentID)
	m.confirm = confirmState{
		request:   &msg.request,
		requestID: msg.request.RequestID,
		prevMode:  prevMode,
		arrivedAt: arrivedAt,
	}
	m.terminalTitleRequestSeen = m.displayState == stateForeground
	var timeoutCmd tea.Cmd
	if msg.request.Timeout > 0 {
		m.confirm.deadline = arrivedAt.Add(msg.request.Timeout)
		timeoutCmd = confirmTimeoutTick()
	}
	cmd := m.switchModeWithIME(ModeConfirm)
	m.recalcViewportSize()
	idleCmd := m.updateBackgroundIdleSweepState()
	flushCmd := m.requestStreamBoundaryFlush()
	titleCmd := m.syncTerminalTitleState()
	return tea.Batch(cmd, idleCmd, flushCmd, titleCmd, timeoutCmd)
}

func (m *Model) handleConfirmTimeoutTick() tea.Cmd {
	// The chain follows the request, not the mode: viewing the Done report
	// switches to ModeContentViewer, and mode-gated renewal would stop the
	// countdown there with no path to restart it, leaving a dialog the broker
	// has already auto-denied on screen.
	if m.confirm.request != nil && !m.confirm.deadline.IsZero() {
		if time.Now().After(m.confirm.deadline) {
			if m.mode == ModeContentViewer && m.contentViewer.prevMode == ModeConfirm {
				// Drop the viewer state without restoring its mode so
				// finishDialog can restore the mode the confirm was opened over.
				m.contentViewer = contentViewerState{}
			}
			return m.resolveConfirm(ConfirmResult{Action: ConfirmDeny})
		}
		m.recalcViewportSize()
		return confirmTimeoutTick()
	}
	return nil
}

// presentQuestionRequest installs a Question dialog as the active modal.
// prevMode is restored once the dialog closes; it is passed in rather than read
// from m.mode so a queued dialog restores the mode that was active before the
// queue started, matching presentConfirmRequest. The countdown anchors to the
// request's own absolute deadline rather than to the moment the dialog reached
// the screen, so time spent queued behind another modal never extends it.
// user_required deadlines remain enforced by Core but do not render a countdown.
func (m *Model) presentQuestionRequest(dlg questionDialog, prevMode Mode) tea.Cmd {
	if m.historyActive() {
		m.closeInputHistory()
		prevMode = ModeInsert
	}
	m.questionGeneration++
	m.exitRenderFreeze()
	ei := newQuestionTextarea(m.width)
	m.question = questionState{
		request:   &dlg.request,
		requestID: dlg.requestID,
		selected:  make(map[int]bool),
		prevMode:  prevMode,
		input:     ei,
	}
	if submission, ok := m.questionDrafts[dlg.requestID]; ok {
		m.restoreQuestionSubmissionDraft(submission)
		delete(m.questionDrafts, dlg.requestID)
	}
	m.terminalTitleRequestSeen = m.displayState == stateForeground
	m.question.deadline = dlg.request.Deadline
	var timeoutCmd tea.Cmd
	if questionShowsCountdown(dlg.request.Item) && !dlg.request.Deadline.IsZero() {
		m.question.timeoutTicking = true
		timeoutCmd = questionTimeoutTick(m.questionGeneration)
	}
	var focusCmd tea.Cmd
	if len(dlg.request.Item.Options) == 0 {
		focusCmd = m.question.input.Focus()
	}
	cmd := m.switchModeWithIME(ModeQuestion)
	m.recalcViewportSize()
	idleCmd := m.updateBackgroundIdleSweepState()
	flushCmd := m.requestStreamBoundaryFlush()
	titleCmd := m.syncTerminalTitleState()
	return tea.Batch(cmd, focusCmd, idleCmd, flushCmd, titleCmd, timeoutCmd)
}

func (m *Model) handleQuestionTimeoutTick(tick questionTimeoutTickMsg) tea.Cmd {
	if tick.generation != m.questionGeneration {
		return nil
	}
	if m.question.request == nil || m.question.deadline.IsZero() {
		m.question.timeoutTicking = false
		return nil
	}
	if !questionShowsCountdown(m.question.request.Item) {
		m.question.timeoutTicking = false
		return nil
	}
	if time.Now().After(m.question.deadline) {
		// The broker owns termination: it closes the request as
		// no_response and pushes the resolved event that dismisses this
		// dialog. The TUI only stops its countdown here.
		m.question.timeoutTicking = false
		m.recalcViewportSize()
		return nil
	}
	m.recalcViewportSize()
	return questionTimeoutTick(m.questionGeneration)
}

// handleQuestionResolved drops the active or queued question dialog matching
// the closed request. Duplicate, unknown, and stale-session IDs have no effect,
// and a request ID identifies exactly one dialog so a late close never touches
// a newer question.
func (m *Model) handleQuestionResolved(requestID string) tea.Cmd {
	if requestID == "" {
		return nil
	}
	if m.question.request != nil && m.question.requestID == requestID {
		prevMode := m.question.prevMode
		m.question.interacting = false
		m.question = questionState{}
		m.terminalTitleRequestSeen = false
		m.recalcViewportSize()
		titleCmd := m.syncTerminalTitleState()
		cmds := []tea.Cmd{titleCmd}
		if m.displayState == stateBackground {
			cmds = append(cmds, m.updateBackgroundIdleSweepState())
		}
		return m.finishDialog(prevMode, cmds...)
	}
	return nil
}
