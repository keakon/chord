package tui

import (
	"strings"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/tools"
)

const (
	programStatusApp = "chord"

	programStatusMessageIdle                 = "Idle"
	programStatusMessageWorking              = "Working"
	programStatusMessageWaitingForPermission = "Waiting for permission"
	programStatusMessageWaitingForAnswer     = "Waiting for an answer"
	programStatusMessageDone                 = "Done"
	programStatusMessageError                = "Error"
)

func deriveProgramStatus(m *Model) tea.ProgramStatus {
	status := tea.ProgramStatus{
		State:   tea.ProgramStateIdle,
		App:     programStatusApp,
		Message: programStatusMessageIdle,
	}
	if m == nil {
		return status
	}
	if kind, ok := m.programStatusBlockedKind(); ok {
		status.State = tea.ProgramStateBlocked
		status.Kind = kind
		switch kind {
		case tea.ProgramStatusKindPermission:
			status.Message = programStatusMessageWaitingForPermission
		default:
			status.Message = programStatusMessageWaitingForAnswer
		}
		return status
	}
	if m.programStatusHasActiveWork() || m.pendingProgramStatusAutoContinue() {
		status.State = tea.ProgramStateWorking
		status.Message = programStatusMessageWorking
		return status
	}
	if m.programStatusResult == tea.ProgramStateDone || m.programStatusResult == tea.ProgramStateError {
		status.State = m.programStatusResult
		if status.State == tea.ProgramStateDone {
			status.Message = programStatusMessageDone
		} else {
			status.Message = programStatusMessageError
		}
	}
	return status
}

func programStatusForView(m *Model) *tea.ProgramStatus {
	if m.quitting {
		return nil
	}
	return new(deriveProgramStatus(m))
}

func (m *Model) programStatusBlockedKind() (tea.ProgramStatusKind, bool) {
	if m.confirm.request != nil {
		return tea.ProgramStatusKindPermission, true
	}
	for _, dialog := range m.pendingDialogs {
		if dialog.confirm != nil {
			return tea.ProgramStatusKindPermission, true
		}
	}
	if m.programStatusLoopWaiting || m.programStatusNotifyWaiting || m.pendingUserRequiredQuestion() || m.handoffSelect.active() {
		return tea.ProgramStatusKindQuestion, true
	}
	for _, dialog := range m.pendingDialogs {
		if dialog.handoff != nil {
			return tea.ProgramStatusKindQuestion, true
		}
	}
	return "", false
}

func (m *Model) programStatusBlocked() bool {
	_, ok := m.programStatusBlockedKind()
	return ok
}

func (m *Model) pendingUserRequiredQuestion() bool {
	if m.question.request != nil {
		q, ok := m.questionRecords[m.question.requestID]
		if ok {
			if questionBlocksForUser(q) {
				return true
			}
		} else if m.question.request.Item.ResponsePolicy == tools.QuestionPolicyUserRequired {
			return true
		}
	}
	for _, q := range m.questionRecords {
		if questionBlocksForUser(q) {
			return true
		}
	}
	return false
}

func questionBlocksForUser(q agent.QuestionSnapshot) bool {
	return q.Visible &&
		q.Outcome == "" &&
		q.Dependency == agent.QuestionDependencyPending &&
		q.Item.ResponsePolicy == tools.QuestionPolicyUserRequired
}

// programStatusHasActiveWork must not count composer drafts or attachments:
// an unsent draft would otherwise report working forever and suppress done.
// Queued drafts count only through pendingProgramStatusAutoContinue.
func (m *Model) programStatusHasActiveWork() bool {
	return m.hasRuntimeWork() || m.hasActiveStreamBlock()
}

func (m *Model) pendingProgramStatusAutoContinue() bool {
	return m.queuedDraftsAutoContinue() || (!m.queueSyncEnabled && len(m.visibleQueuedDrafts()) > 0)
}

func (m *Model) latchProgramStatusResult(evt agent.GlobalIdleEvent, pendingAutoContinue bool) {
	if evt.SuppressUserNotification || evt.RunningJobs > 0 || pendingAutoContinue ||
		m.programStatusBlocked() || m.programStatusHasActiveWork() {
		return
	}
	if m.programStatusErrorPending {
		m.programStatusErrorPending = false
		m.programStatusResult = tea.ProgramStateError
		return
	}
	m.programStatusResult = tea.ProgramStateDone
}

func isProgramStatusMainAgent(agentID string) bool {
	trimmed := strings.TrimSpace(agentID)
	return trimmed == "" || trimmed == identity.MainAgentID
}

// noteProgramStatusUserInputRequired records non-modal main-agent input waits.
// Permission and handoff notifications stay backed by their modal dialog state
// so late notifications cannot stick after the dialog has already closed.
func (m *Model) noteProgramStatusUserInputRequired(evt agent.NotificationEvent) {
	if evt.Reason != agent.NotificationReasonUserInputRequired {
		return
	}
	switch evt.WaitKind {
	case agent.NotificationWaitKindPermission, agent.NotificationWaitKindHandoff:
		return
	case agent.NotificationWaitKindLoop:
		m.programStatusLoopWaiting = true
	case agent.NotificationWaitKindNotify:
		m.programStatusNotifyWaiting = true
	default:
		m.programStatusNotifyWaiting = true
	}
}

// noteProgramStatusMainError records a main-agent error for the result of the
// current work cycle. It is not shown on its own; the next GlobalIdleEvent that
// ends a real work cycle reports it unless user input or a later main reply
// cleared it first.
func (m *Model) noteProgramStatusMainError() {
	m.programStatusErrorPending = true
}

// noteProgramStatusMainReply drops a pending error once the main agent
// produces a later reply: the work cycle recovered, for example after a
// forwarded SubAgent failure or a retried request. A later main reply also
// supersedes a pending notify-protocol correction pause if work resumed
// without a direct user message.
func (m *Model) noteProgramStatusMainReply() {
	m.programStatusErrorPending = false
	m.programStatusNotifyWaiting = false
}

func (m *Model) clearProgramStatusResult() {
	m.programStatusResult = ""
	m.programStatusErrorPending = false
}

func (m *Model) clearProgramStatusMainInputState() {
	m.clearProgramStatusResult()
	m.programStatusLoopWaiting = false
	m.programStatusNotifyWaiting = false
}
