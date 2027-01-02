package tui

import (
	"strings"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/tools"
)

func (m *Model) handleSessionAgentEvent(event agent.AgentEvent) (bool, agentEventEffects) {
	var effects agentEventEffects
	switch evt := event.(type) {
	case agent.WorkflowRunChangedEvent:
		effects.addFollowup(m.applyWorkflowProgress(evt))
		return true, effects
	case agent.RunningModelChangedEvent:
		if m.runningModelEventMatchesFocus(evt) {
			m.noteRunningModelDisplay(evt.AgentID, evt.ProviderModelRef, evt.RunningModelRef)
		}
		if evt.AgentID == "" || evt.AgentID == mainPoolSwitchKey {
			m.clearPendingPoolSwitch(agent.ModelPoolSelectorTarget{Kind: agent.ModelPoolSelectorTargetMainRole}, true)
		}
		refreshSidebar := true
		if strings.TrimSpace(evt.AgentID) != "" {
			refreshSidebar = !m.sidebar.UpdateSubAgentModelRefs(evt.AgentID, evt.ProviderModelRef, evt.RunningModelRef)
		}
		effects.refreshSidebar = refreshSidebar
		effects.invalidateUsage = true
		return true, effects
	case agent.ModelPoolSelectionChangedEvent:
		m.updatePendingPoolSwitchForSelection(evt)
		m.invalidateDrawCaches()
		effects.invalidateUsage = true
		return true, effects
	case agent.ModelSelectEvent:
		m.inflightDraft = nil
		target := m.takeModelPoolTargetForSlash(evt.Target)
		if m.compactionHistoryActive() {
			m.compactionHistory.pendingIntent = compactionHistoryIntent{kind: compactionHistoryIntentModel, model: target}
			return true, effects
		}
		effects.addFollowup(m.openModelSelectFor(target))
		return true, effects
	case agent.RoleSelectEvent:
		m.inflightDraft = nil
		if m.compactionHistoryActive() {
			m.compactionHistory.pendingIntent = compactionHistoryIntent{kind: compactionHistoryIntentRole}
			return true, effects
		}
		effects.addFollowup(m.openRoleSelect())
		return true, effects
	case agent.MCPSelectEvent:
		m.inflightDraft = nil
		if m.compactionHistoryActive() {
			m.compactionHistory.pendingIntent = compactionHistoryIntent{kind: compactionHistoryIntentMCP}
			return true, effects
		}
		effects.addFollowup(m.openMCPSelect())
		return true, effects
	case agent.SkillSelectEvent:
		m.inflightDraft = nil
		if m.compactionHistoryActive() {
			m.compactionHistory.pendingIntent = compactionHistoryIntent{kind: compactionHistoryIntentSkill}
			return true, effects
		}
		m.openSkillSelect()
		return true, effects
	case agent.SessionSelectEvent:
		if m.compactionHistoryActive() {
			m.compactionHistory.pendingIntent = compactionHistoryIntent{
				kind:       compactionHistoryIntentSession,
				sessions:   evt.Sessions,
				prefetched: evt.Prefetched,
			}
			return true, effects
		}
		effects.addFollowup(m.openSessionSelect(evt.Sessions, evt.Prefetched))
		return true, effects
	case agent.SessionSwitchStartedEvent:
		if m.mode == ModeContext {
			m.contextOverlay.view = agent.ContextDiagnosticsView{UnavailableReason: "not_observed"}
			m.contextOverlay.scroll = 0
			m.contextOverlay.cacheKey = ""
		}
		m.beginSessionSwitch(evt.Kind, evt.SessionID)
		// At startup there is no outgoing session. Its durable mailbox
		// events may already have arrived before the restore signal.
		if !m.startupRestorePending {
			m.mailboxQueue = nil
		}
		// The session the history belonged to is being replaced: its snapshots
		// are no longer the user's history, so the layer closes and its
		// pending load is invalidated.
		_ = m.disposeCompactionHistory()
		// Queued and on-screen dialogs belong to the session being replaced;
		// its requests are already dead by the time the switch starts.
		effects.addFollowup(m.resetDialogsOnSessionSwitch())
		return true, effects
	case agent.SessionRestoredEvent:
		if !evt.PreserveComposerState {
			m.agentSessionEpoch = evt.Epoch
			m.advanceWorkflowEpoch(evt.Epoch)
			m.resetWorkflowCompletion()
			m.syncWorkflowCompletionCapability()
		}
		m.thinkingStreamMsgIndex = -1
		m.thinkingStreamBlockIndex = 0
		m.pendingSessionRestoreRebuild = true
		m.preserveComposerStateOnNextRebuild = evt.PreserveComposerState
		reason := transcriptRestoreReasonSession
		if m.startupRestorePending {
			reason = transcriptRestoreReasonStartup
		}
		m.resetPendingScrollFlush()
		m.setFocusedAgent("")
		effects.refreshSidebar = true
		effects.invalidateUsage = true
		effects.addFollowup(func() tea.Msg {
			return sessionRestoredRebuildMsg{
				reason:                  reason,
				preserveRequestActivity: evt.PreserveRequestActivity,
			}
		})
		return true, effects
	case agent.MainSessionPersistedEvent:
		if m.quitting || m.startupRestorePending || m.sessionSwitch.active() || evt.Epoch != m.agentSessionEpoch {
			return true, effects
		}
		effects.addFollowup(m.syncProgramResume())
		return true, effects
	case agent.SessionTitleChangedEvent:
		if evt.Title != "" {
			m.setTerminalTitleFromMessage(evt.Title)
		} else {
			m.updateTerminalTitleFromRestoredSession()
		}
		return true, effects
	case agent.ConfirmRequestEvent:
		if evt.ArgsJSON != "" {
			if block, ok := m.findLastPendingToolBlockByName(evt.ToolName); ok {
				m.recordTUIDiagnostic("confirm-request", "tool=%s block=%d args_len=%d", evt.ToolName, block.ID, len(evt.ArgsJSON))
				block.Content = evt.ArgsJSON
				if toolNameKey(evt.ToolName) == tools.NameDone && strings.TrimSpace(evt.DoneReport) != "" {
					block.DoneReport = evt.DoneReport
				}
				block.InvalidateCache()
				m.updateViewportBlock(block)
			}
		}
		req := ConfirmRequest{
			ToolName:            evt.ToolName,
			ArgsJSON:            evt.ArgsJSON,
			DoneReport:          evt.DoneReport,
			RequestID:           evt.RequestID,
			Timeout:             evt.Timeout,
			NeedsApproval:       append([]string(nil), evt.NeedsApproval...),
			AlreadyAllowed:      append([]string(nil), evt.AlreadyAllowed...),
			NeedsApprovalRules:  append([]permission.Rule(nil), evt.NeedsApprovalRules...),
			AlreadyAllowedRules: append([]permission.Rule(nil), evt.AlreadyAllowedRules...),
			ForceDenyReason:     evt.ForceDenyReason,
			AgentID:             evt.AgentID,
			PathScope:           evt.PathScope,
		}
		effects.addFollowup(m.handleConfirmRequest(confirmRequestMsg{request: req}))
		return true, effects
	case agent.ConfirmResolvedEvent:
		// The wait already ended (auto-deny on timeout or cancellation); a
		// dialog still showing the request must close without answering.
		effects.addFollowup(m.dismissResolvedConfirm(evt.RequestID))
		return true, effects
	case agent.QuestionTranscriptEvent:
		for _, block := range messagesToBlocks([]message.Message{evt.Message}, &m.nextBlockID) {
			block.MsgIndex = evt.MessageIndex
			m.appendViewportBlock(block)
			m.markBlockSettled(block)
		}
		m.recalcViewportSize()
		return true, effects
	case agent.QuestionWaitStateEvent:
		m.questionWaitBinding = evt.BindingID
		m.questionWaiting = make(map[string]bool, len(evt.QuestionIDs))
		for _, id := range evt.QuestionIDs {
			m.questionWaiting[id] = true
		}
		return true, effects
	case agent.QuestionStateEvent:
		effects.addFollowup(m.handleQuestionState(evt.Question))
		return true, effects
	case agent.QuestionOperationResultEvent:
		effects.addFollowup(m.handleQuestionOperationResult(evt))
		return true, effects
	default:
		return false, effects
	}
}

func (m *Model) runningModelEventMatchesFocus(evt agent.RunningModelChangedEvent) bool {
	focused := m.focusedAgentIDOrMain()
	if focused != "main" {
		return evt.AgentID == focused
	}
	return evt.AgentID == "" || evt.AgentID == "main"
}
