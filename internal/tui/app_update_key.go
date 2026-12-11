package tui

import (
	"time"

	tea "github.com/keakon/bubbletea/v2"
)

func (m *Model) handleKeyMsg(msg tea.KeyMsg) tea.Cmd {
	// The read-only history layer owns the keyboard while it is open: no key
	// reaches the live session, and Ctrl+C leaves the layer instead of
	// quitting the process.
	if m.compactionHistoryActive() {
		return m.handleCompactionHistoryKey(msg)
	}
	if m.takeoverInputFrozen() {
		return m.handleTakeoverKey(msg)
	}
	if m.interactionSuppressed() {
		if isCtrlC(msg) {
			return m.handleCtrlC()
		}
		return nil
	}
	if m.compactionHistoryActionFires(msg) {
		return m.openCompactionHistory()
	}
	// Ctrl+C is handled globally (quit or cancel) before mode-specific handlers.
	// Some terminals send Ctrl+C as rune 3 (ETX) or as Code=='c'+ModCtrl; match all.
	if isCtrlC(msg) {
		return m.handleCtrlC()
	}
	// The Normal-mode quit handler needs the pending state to recognize the
	// second press of the configured Quit binding; every other key clears it.
	if m.mode != ModeNormal || !keyMatches(msg.String(), m.keyMap.Quit) {
		m.clearPendingQuitForKey()
	}

	// Super+C (cmd+c) – copy: in some terminals (e.g. Ghostty) the key
	// event is forwarded to the application. Copy the current content:
	// mouse selection, focused block, or input text.
	if isSuperC(msg) {
		return m.handleSuperCopy()
	}
	// Super+V (cmd+v) is text-only. Clipboard attachments use the explicit
	// insert_attach_clipboard binding (Ctrl+V by default).
	if isSuperV(msg) {
		switch m.mode {
		case ModeInputHistorySearch:
			return m.pasteInputHistoryClipboard()
		case ModeInsert:
			m.clipboardPasteSuppressUntil = time.Now().Add(150 * time.Millisecond)
			return m.pasteComposerTextFromClipboard()
		case ModeConfirm:
			if m.confirm.editing || m.confirm.denyingWithReason {
				return pasteTextFromClipboard()
			}
		}
	}

	return m.handleModeKey(msg)
}

func (m *Model) handleModeKey(msg tea.KeyMsg) tea.Cmd {
	switch m.mode {
	case ModeInputHistorySearch, ModeInputHistoryClearConfirm:
		return m.handleInputHistoryKey(msg)
	case ModeInsert:
		return m.handleInsertKey(msg)
	case ModeNormal:
		return m.handleNormalKey(msg)
	case ModeDirectory:
		return m.handleDirectoryKey(msg)
	case ModeConfirm:
		return m.handleConfirmKey(msg)
	case ModeQuestion:
		return m.handleQuestionKey(msg)
	case ModeSearch:
		return m.handleSearchKey(msg)
	case ModeModelSelect:
		return m.handleModelSelectKey(msg)
	case ModeRoleSelect:
		return m.handleRoleSelectKey(msg)
	case ModeMCPSelect:
		return m.handleMCPSelectKey(msg)
	case ModeSkillSelect:
		return m.handleSkillSelectKey(msg)
	case ModeMemoryPanel:
		return m.handleMemoryPanelKey(msg)
	case ModeSessionSelect:
		return m.handleSessionSelectKey(msg)
	case ModeSessionDeleteConfirm:
		return m.handleSessionDeleteConfirmKey(msg)
	case ModeHandoffSelect:
		return m.handleHandoffSelectKey(msg)
	case ModeStatus:
		return m.handleStatusPanelKey(msg)
	case ModeUsageStats:
		return m.handleUsageStatsKey(msg)
	case ModeErrorPanel:
		return m.handleErrorPanelKey(msg)
	case ModeHelp:
		return m.handleHelpKey(msg)
	case ModeContentViewer:
		return m.handleContentViewerKey(msg)
	case ModeFileViewer:
		return m.handleFileViewerKey(msg)
	case ModeImageViewer:
		return m.handleImageViewerKey(msg)
	case ModeInputQueue:
		return m.handleInputQueueKey(msg)
	case ModeRules:
		return m.handleRulesKey(msg)
	case ModeStopJobConfirm:
		return m.handleStopJobConfirmKey(msg)
	case ModeContext:
		return m.handleContextOverlayKey(msg)
	case ModeJobsOverlay:
		return m.handleJobsOverlayKey(msg)
	default:
		return nil
	}
}
