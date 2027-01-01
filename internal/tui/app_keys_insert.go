package tui

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/imageutil"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tui/composer"
	"github.com/keakon/chord/internal/tui/filecompletion"
)

func localShellUserLine(display string) string {
	if display == "" {
		return "!"
	}
	return "!" + display
}

func localShellCommandFromParts(display string, parts []message.ContentPart) string {
	return userBlockTextFromParts(parts, display)
}

// clampSlashCompleteSelected maps a stale completion index onto the current
// match list. Filtering the prefix does not reset the index, so an index left
// over from a longer list lands on the last row — the row the dropdown
// highlights — rather than falling back to the first match.
func clampSlashCompleteSelected(selected, n int) int {
	if n <= 0 {
		return 0
	}
	if selected >= n {
		return n - 1
	}
	if selected < 0 {
		return 0
	}
	return selected
}

func (m *Model) applySlashCompletion(sel slashCommand) {
	m.input.SetDisplayValueAndPastes(sel.Cmd+" ", nil, 0)
	m.input.CursorEnd()
	m.input.SyncHeight()
	m.slashCompleteSelected = 0
	m.recalcViewportSize()
}

func (m *Model) maybeExportDiagnosticsShortcut(key string) tea.Cmd {
	if !keyMatches(key, m.keyMap.Diagnostics) {
		return nil
	}
	trigger := key
	if strings.TrimSpace(trigger) == "" {
		trigger = "diagnostics"
	}
	m.recordTUIDiagnostic("local-command", "shortcut:%s", trigger)
	return m.exportDiagnosticsBundleNow("shortcut:" + trigger)
}

func (m *Model) maybeMCPShortcut(key string) (bool, tea.Cmd) {
	if !keyMatches(key, m.keyMap.MCP) {
		return false, nil
	}
	if m.runtimeStartupBlocked() {
		return true, m.notifyRuntimeStartupBlocked()
	}
	if m.agent == nil {
		return true, nil
	}
	trigger := key
	if strings.TrimSpace(trigger) == "" {
		trigger = "mcp"
	}
	m.recordTUIDiagnostic("local-command", "shortcut:%s", trigger)
	return true, m.openMCPSelect()
}

// sendSlashShortcut binds a key to a slash command that is routed to the agent
// (e.g. `/tier fast`, `/yolo on`). Returns whether the binding consumed the key
// along with any UI command produced while handling it.
func (m *Model) sendSlashShortcut(key string, binding []string, command string) (bool, tea.Cmd) {
	if !keyMatches(key, binding) {
		return false, nil
	}
	if m.runtimeStartupBlocked() {
		return true, m.notifyRuntimeStartupBlocked()
	}
	if m.agent == nil {
		return true, nil
	}
	m.recordTUIDiagnostic("agent-command", "shortcut:%s %s", key, command)
	m.rememberModelPoolTargetForSlash(command)
	m.clearProgramStatusResult()
	m.agent.SendUserMessage(command)
	return true, nil
}

func (m *Model) handleInsertKey(msg tea.KeyMsg) (result tea.Cmd) {
	var historyCmd tea.Cmd
	defer func() { result = tea.Batch(result, historyCmd) }()
	if drawn := m.workflowCompletion.drawn; drawn.cmd.Workflow {
		defer func() {
			if m.input.Value() != drawn.value || m.slashCompleteSelected != drawn.index || m.mode != ModeInsert {
				m.workflowCompletion.drawn = drawnWorkflowChoice{}
			}
		}()
	}
	key := msg.String()
	if keyMatches(key, m.keyMap.Stop) {
		return m.stopCurrentOperation()
	}
	if keyMatches(key, m.keyMap.InsertUndo) {
		return m.undoComposerEdit()
	}
	defer m.beginComposerEdit(composer.IsTextKey(msg) && key != "!" && !m.input.HasSelection())()
	if cmd := m.maybeExportDiagnosticsShortcut(key); cmd != nil {
		return cmd
	}
	if keyMatches(key, m.keyMap.InsertHistorySearch) {
		return m.openInputHistory(false)
	}
	if handled, cmd := m.maybeYoloShortcut(key); handled {
		return cmd
	}
	if handled, cmd := m.maybeMCPShortcut(key); handled {
		return cmd
	}
	m.clearPendingQuit()
	// Business bindings retain priority over textarea editing bindings.
	composerAction := keyMatches(key, m.keyMap.InsertEscape) || keyMatches(key, m.keyMap.InsertSubmit) || keyMatches(key, m.keyMap.InsertSubmitAfterCompletion) ||
		keyMatches(key, m.keyMap.InsertAttachClipboard) || keyMatches(key, m.keyMap.InsertAttachFile) ||
		keyMatches(key, m.keyMap.InsertClearInput) || keyMatches(key, m.keyMap.SwitchRole) ||
		keyMatches(key, m.keyMap.SwitchAgent) || keyMatches(key, m.keyMap.SwitchModel) ||
		keyMatches(key, m.keyMap.InsertPageUp) || keyMatches(key, m.keyMap.InsertPageDown)
	if !composerAction {
		if cmd, handled := m.input.HandleSelectionKey(msg); handled {
			m.syncAttachmentsToInlineImagePlaceholders()
			m.input.SyncHeight()
			m.recalcViewportSize()
			if key == "@" && !m.atMentionOpen {
				return tea.Batch(cmd, m.openAtMentionAtCursor())
			}
			return tea.Batch(cmd, m.syncAtMentionIfOpen())
		}
	}
	// Copy/selection bindings have already been handled. Other positioning and
	// mode actions cancel the range before following their normal route.
	if key != "" {
		m.input.ClearSelection()
	}
	if m.atMentionOpen {
		switch {
		case keyMatches(key, m.keyMap.InsertEscape):
			m.closeAtMention()
			m.recalcViewportSize()
			return nil
		case key == "tab", keyMatches(key, m.keyMap.InsertSubmit):
			if m.atMentionList != nil && m.atMentionList.Len() > 0 {
				cmd := m.insertAtMentionSelection()
				m.input.SyncHeight()
				m.recalcViewportSize()
				return cmd
			}
			m.closeAtMention()
			m.recalcViewportSize()
			return nil
		case key == "up" || keyMatches(key, m.keyMap.InsertHistoryUp):
			if m.atMentionList != nil {
				if m.atMentionList.CursorAt() == 0 {
					m.atMentionList.CursorToBottom()
				} else {
					m.atMentionList.CursorUp()
				}
			}
			return nil
		case key == "down" || keyMatches(key, m.keyMap.InsertHistoryDown):
			if m.atMentionList != nil {
				if m.atMentionList.CursorAt() == m.atMentionList.Len()-1 {
					m.atMentionList.CursorToTop()
				} else {
					m.atMentionList.CursorDown()
				}
			}
			return nil
		}
	}

	if m.input.ProtectInlinePastesOnKey(msg) {
		m.recalcViewportSize()
		return m.syncAtMentionIfOpen()
	}

	switch {
	case keyMatches(key, m.keyMap.InsertEscape):
		cmd := m.switchModeWithIME(ModeNormal)
		m.recalcViewportSize()
		return cmd

	case key == "backspace" || key == "ctrl+h":
		if m.input.BangMode() && m.input.Value() == "" {
			m.input.SetBangMode(false)
			m.recalcViewportSize()
			return nil
		}
		if paste, ok := m.input.RemoveInlinePasteAtCursor(); ok {
			m.removeAttachmentForInlinePaste(paste)
			m.input.SyncHeight()
			m.recalcViewportSize()
			if m.atMentionOpen {
				return m.syncAtMentionQuery()
			}
			return nil
		}
		cmd := m.input.Update(msg)
		m.syncAttachmentsToInlineImagePlaceholders()
		m.input.SyncHeight()
		m.recalcViewportSize()
		if m.atMentionOpen {
			return tea.Batch(cmd, m.syncAtMentionQuery())
		}
		return cmd

	case key == "delete" || key == "ctrl+d":
		if paste, ok := m.input.RemoveInlinePasteForwardAtCursor(); ok {
			m.removeAttachmentForInlinePaste(paste)
			m.input.SyncHeight()
			m.recalcViewportSize()
			if m.atMentionOpen {
				return m.syncAtMentionQuery()
			}
			return nil
		}
		cmd := m.input.Update(msg)
		m.syncAttachmentsToInlineImagePlaceholders()
		m.input.SyncHeight()
		m.recalcViewportSize()
		if m.atMentionOpen {
			return tea.Batch(cmd, m.syncAtMentionQuery())
		}
		return cmd

	case key == "!":
		if !m.input.BangMode() && m.input.Value() == "" && m.input.Line() == 0 && m.input.Column() == 0 {
			m.input.SetBangMode(true)
			m.recalcViewportSize()
			return nil
		}
		cmd := m.input.Update(msg)
		m.syncAttachmentsToInlineImagePlaceholders()
		m.input.SyncHeight()
		m.recalcViewportSize()
		return cmd

	case keyMatches(key, m.keyMap.InsertNewline):
		m.input.PrepareNewline()
		cmd := m.input.Update(msg)
		m.syncAttachmentsToInlineImagePlaceholders()
		m.input.SyncHeight()
		m.recalcViewportSize()
		return cmd

	case keyMatches(key, m.keyMap.InsertSubmit), keyMatches(key, m.keyMap.InsertSubmitAfterCompletion):
		if m.takeoverInputFrozen() {
			return m.enqueueToast("Session transfer is in progress; input remains paused", "info")
		}
		if m.runtimeStartupBlocked() {
			return m.notifyRuntimeStartupBlocked()
		}
		if m.clipboardAttachmentPending && m.clipboardAttachmentAgentID == m.focusedAgentID {
			return m.enqueueToast("Reading clipboard attachment; wait for it to finish before sending", "info")
		}
		policy := recovery.InputDeliveryNextRequest
		if keyMatches(key, m.keyMap.InsertSubmitAfterCompletion) {
			policy = recovery.InputDeliveryAfterCompletion
		}
		currentValue := m.input.Value()
		matches := m.getSlashCompletions(currentValue)
		selected := m.selectedSlashCompletion(matches)
		if workflowInput(currentValue) && (m.workflowCompletionAvailable() || !m.hasCustomWorkflowCommand()) {
			w, ok := m.agent.(workflowController)
			if !ok || m.focusedAgentID != "" || !w.CanRunWorkflow() {
				return m.enqueueToast(workflowToastCannotRun, "warn")
			}
			if len(m.attachments) > 0 || policy != recovery.InputDeliveryNextRequest {
				return m.enqueueToast(workflowToastRejectAttachments, "warn")
			}
			if !selected.Workflow || selected.Cmd == workflowCommand {
				query := strings.TrimSpace(strings.TrimPrefix(currentValue, workflowCommand))
				if query == "" {
					return m.enqueueToast(workflowToastNoneAvailable, "info")
				}
				return m.enqueueToast(fmt.Sprintf(workflowToastNotFoundFormat, query), "warn")
			}
			name := strings.TrimPrefix(selected.Cmd, workflowCommand+" ")
			m.input.SetDisplayValueAndPastes(selected.Cmd, nil, 0)
			historyCmd = m.recordSubmittedInput(m.captureSubmittedInput())
			m.input.Reset()
			m.slashCompleteSelected = 0
			return func() tea.Msg {
				id, err := w.StartSavedWorkflow(name)
				if err != nil {
					return workflowNotice{err.Error(), "error"}
				}
				return workflowNotice{fmt.Sprintf(workflowToastStartedFormat, id), "info"}
			}
		}
		if selected.Cmd != "" && !selected.EnterGuard && policy == recovery.InputDeliveryNextRequest {
			trimmedInput := strings.TrimSpace(currentValue)
			// Clamp the same way the dropdown does. Typing narrows the list
			// without resetting the index, and an out-of-range index is the
			// last highlighted row, not "no selection" (which would submit
			// matches[0] instead of the highlighted command).
			if selected.Workflow && selected.Cmd == workflowCommand {
				m.applySlashCompletion(selected)
				return m.refreshWorkflowNames()
			}
			if !strings.EqualFold(trimmedInput, strings.TrimSpace(selected.Cmd)) {
				m.input.SetDisplayValueAndPastes(selected.Cmd, nil, 0)
				currentValue = m.input.Value()
			}
		}
		submitted := m.captureSubmittedInput()
		raw := strings.TrimSpace(currentValue)
		var value string
		if m.input.BangMode() {
			value = "!" + raw
		} else {
			value = raw
		}
		if value == "" && len(m.attachments) == 0 {
			if policy == recovery.InputDeliveryAfterCompletion {
				return nil
			}
			return m.tryContinue()
		}
		if policy == recovery.InputDeliveryAfterCompletion && (m.focusedAgentID != "" || agent.IsUnsupportedAfterCompletionInput(value)) {
			return m.enqueueToast("This input cannot run after completion; the draft was preserved", "warn")
		}
		if strings.TrimSpace(value) == "/queue" || strings.HasPrefix(strings.TrimSpace(value), "/queue ") {
			return m.handleInputQueueCommand(value)
		}

		if value == historyCommand || strings.HasPrefix(value, historyCommand+" ") {
			return m.routeInputHistoryCommand(value, submitted)
		}
		if value == takeoverCommand || strings.HasPrefix(value, takeoverCommand+" ") {
			return m.startTakeoverCommand(value)
		}
		if len(m.attachments) == 0 && strings.EqualFold(value, "/help") {
			m.recordTUIDiagnostic("local-command", "%s", value)
			historyCmd = m.recordSubmittedInput(submitted)
			m.input.Reset()
			m.slashCompleteSelected = 0
			return m.openHelp()
		}
		if fields := strings.Fields(value); len(fields) > 0 && strings.EqualFold(fields[0], contextCommand) {
			if len(fields) != 1 {
				return m.enqueueToast("/context takes no arguments", "info")
			}
			m.input.AddCurrentToHistory()
			m.input.Reset()
			m.slashCompleteSelected = 0
			return m.openContextOverlay()
		}
		if len(m.attachments) == 0 && strings.EqualFold(value, statusCommand) {
			m.recordTUIDiagnostic("local-command", "%s", value)
			historyCmd = m.recordSubmittedInput(submitted)
			m.input.Reset()
			m.slashCompleteSelected = 0
			return m.openStatusPanel()
		}
		if len(m.attachments) == 0 && strings.EqualFold(value, "/stats") {
			m.recordTUIDiagnostic("local-command", "%s", value)
			historyCmd = m.recordSubmittedInput(submitted)
			m.input.Reset()
			m.slashCompleteSelected = 0
			m.openUsageStats()
			return nil
		}
		if m.input.BangMode() {
			if len(m.attachments) > 0 {
				return m.enqueueToast("Remove images before running terminal commands", "warn")
			}
			display := m.input.DisplayValue()
			contentParts := m.input.ContentParts()
			cmdStr := localShellCommandFromParts(display, contentParts)
			userLine := localShellUserLine(display)
			if strings.TrimSpace(cmdStr) != "" {
				historyCmd = m.recordSubmittedInput(submitted)
			}
			m.input.Reset()
			m.finalizeTurn()
			shellID := m.nextBlockID
			m.nextBlockID++
			userBlock := &Block{ID: shellID, Type: BlockUser, Content: userLine, AgentID: m.focusedAgentID, ImageCount: 0, Collapsed: false, UserLocalShell: true, UserLocalShellCmd: cmdStr, UserLocalShellPending: strings.TrimSpace(cmdStr) != "", MsgIndex: -1}
			if userBlock.UserLocalShellPending {
				userBlock.StartedAt = time.Now()
			}
			m.appendViewportBlock(userBlock)
			m.recalcViewportSize()
			if strings.TrimSpace(cmdStr) == "" {
				userBlock.UserLocalShellPending = false
				userBlock.InvalidateCache()
				m.syncStartupDeferredTranscriptBlock(userBlock)
				m.markBlockSettled(userBlock)
				return m.enqueueToast("Empty command after !", "warn")
			}
			wd, _ := os.Getwd()
			return tea.Batch(shellBangCmd(wd, userLine, cmdStr, m.focusedAgentID, shellID, m.sessionTranscriptEpoch), m.startAnimTick())
		}

		inlineParts := m.input.ContentParts()
		inlinePasteTexts := m.input.InlinePasteRawContents()
		hasInlinePastes := m.input.HasInlinePastes()
		trimmed := strings.TrimSpace(value)
		if m.agent != nil && len(m.attachments) == 0 && !hasInlinePastes {
			// Local-only commands run on the agent's event loop without a turn.
			// They must be recognized by the same predicate the agent uses to
			// route them, or the TUI starts echoing a USER card for one the
			// agent handles locally (or vice versa).
			if trimmed == agent.MemoryCommand {
				historyCmd = m.recordSubmittedInput(submitted)
				m.input.Reset()
				return m.openMemoryPanel(nil)
			}
			if trimmed == agent.MemoryOrganizeCommand || strings.HasPrefix(trimmed, agent.MemoryOrganizeCommand+" ") {
				instruction := strings.TrimSpace(strings.TrimPrefix(trimmed, agent.MemoryOrganizeCommand))
				historyCmd = m.recordSubmittedInput(submitted)
				m.input.Reset()
				return m.openMemoryPanel(&instruction)
			}
			if agent.IsTUILocalOnlySlashCommand(trimmed) || agent.IsLoopSlashCommand(trimmed) {
				m.recordTUIDiagnostic("agent-command", "%s", trimmed)
				historyCmd = m.recordSubmittedInput(submitted)
				m.input.Reset()
				m.rememberModelPoolTargetForSlash(trimmed)
				m.clearProgramStatusResult()
				m.agent.SendUserMessage(value)
				return nil
			}
			switch {
			case trimmed == "/new":
				m.recordTUIDiagnostic("agent-command", "%s", trimmed)
				historyCmd = m.recordSubmittedInput(submitted)
				m.input.Reset()
				m.beginSessionSwitch("new", "")
				m.agent.NewSession()
				m.resetTerminalTitle()
				return nil
			case trimmed == "/resume":
				m.recordTUIDiagnostic("agent-command", "%s", trimmed)
				historyCmd = m.recordSubmittedInput(submitted)
				m.input.Reset()
				m.agent.ResumeSession()
				return nil
			case strings.HasPrefix(trimmed, "/resume "):
				m.recordTUIDiagnostic("agent-command", "%s", trimmed)
				targetID := strings.TrimSpace(strings.TrimPrefix(trimmed, "/resume "))
				historyCmd = m.recordSubmittedInput(submitted)
				m.input.Reset()
				m.beginSessionSwitch("resume", targetID)
				m.agent.ResumeSessionID(targetID)
				return nil
			case trimmed == "/rules":
				m.recordTUIDiagnostic("local-command", "%s", trimmed)
				historyCmd = m.recordSubmittedInput(submitted)
				m.input.Reset()
				m.slashCompleteSelected = 0
				return m.openRules()
			}
		}
		fileRefTexts := append([]string{value}, inlinePasteTexts...)
		fileRefs := filecompletion.DisplayRefs(filecompletion.DedupeRefs(filecompletion.ParseRefs(fileRefTexts, m.workingDir), m.workingDir))
		if m.agent != nil && m.focusedAgentID != "" && len(m.attachments) == 0 && !hasInlinePastes && len(fileRefs) == 0 {
			historyCmd = m.recordSubmittedInput(submitted)
			m.input.Reset()
			draft := queuedDraft{ID: m.draftIDForSubmit(), Content: value, DisplayContent: value, FileRefs: fileRefs, QueuedAt: time.Now(), AgentID: m.focusedAgentID}
			if !m.shouldQueueDraft() {
				m.finalizeTurn()
				m.editingQueuedDraftID = ""
				return m.sendDraft(draft)
			}
			synced := m.syncQueuedDraft(draft)
			draft.Mirrored = synced
			if !synced {
				m.queueSyncEnabled = false
			}
			m.queuedDrafts = append(m.queuedDrafts, draft)
			m.recalcViewportSize()
			return nil
		}
		var draft queuedDraft
		composerParts := inlineParts
		if len(composerParts) == 0 && value != "" {
			composerParts = []message.ContentPart{{Type: message.ContentPartText, Text: value}}
		}
		fileRefParts := m.buildFileRefParts(value, composerParts, inlinePasteTexts...)
		if fileRefParts != nil || len(m.attachments) > 0 || len(inlineParts) > 0 {
			var parts []message.ContentPart
			if fileRefParts != nil {
				parts = fileRefParts
			} else if len(inlineParts) > 0 {
				parts = append(parts, inlineParts...)
			} else if value != "" {
				parts = []message.ContentPart{{Type: message.ContentPartText, Text: value}}
			}

			// Manual @ image references never enter the attachment bar, so the
			// final parts can carry images the composer attachments do not.
			hasImageParts := slices.ContainsFunc(parts, func(part message.ContentPart) bool {
				return part.Type == message.ContentPartImage
			})
			if len(m.attachments) > 0 || hasImageParts {
				loaded := make([]Attachment, len(m.attachments))
				for i, a := range m.attachments {
					loaded[i] = a
					if len(loaded[i].Data) == 0 && strings.TrimSpace(loaded[i].ImagePath) != "" {
						data, mimeType, err := imageutil.ReadAttachmentFile(context.Background(), loaded[i].ImagePath)
						if err != nil {
							return m.enqueueToast(fmt.Sprintf("Failed to read image %s: %v", loaded[i].FileName, err), "error")
						}
						// Re-reading a restored draft must re-normalize and adopt
						// the MIME type that matches the bytes it produced.
						loaded[i].Data = data
						loaded[i].MimeType = mimeType
						loaded[i] = m.markAttachmentSupport(loaded[i])
					}
				}
				parts = interleaveAttachments(parts, loaded)
			}
			draft = queuedDraft{Parts: parts, FileRefs: fileRefs, Content: value, DisplayContent: draftListDisplayText(parts, value), QueuedAt: time.Now(), AgentID: m.focusedAgentID}
			m.attachments = nil
			m.recalcViewportSize()
		} else {
			draft = queuedDraft{Content: value, DisplayContent: value, FileRefs: fileRefs, QueuedAt: time.Now(), AgentID: m.focusedAgentID}
		}
		draft.ID = m.draftIDForSubmit()
		historyCmd = m.recordSubmittedInput(submitted)
		m.input.Reset()
		if m.agent != nil && m.focusedAgentID == "" {
			draft.DeliveryPolicy = policy
			return m.submitManagedDraft(draft)
		}
		if m.shouldQueueDraft() {
			synced := m.syncQueuedDraft(draft)
			draft.Mirrored = synced
			if !synced {
				m.queueSyncEnabled = false
			}
			m.queuedDrafts = append(m.queuedDrafts, draft)
			m.recalcViewportSize()
			return nil
		}
		m.finalizeTurn()
		m.editingQueuedDraftID = ""
		return m.sendDraft(draft)

	case len(m.getSlashCompletions(m.input.Value())) > 0 &&
		(keyMatches(key, m.keyMap.InsertHistoryUp) || keyMatches(key, m.keyMap.InsertHistoryDown) ||
			(!(m.workflowCompletionAvailable() && workflowInput(m.input.Value())) &&
				(key == "j" || key == "k") &&
				!m.selectedSlashCompletion(m.getSlashCompletions(m.input.Value())).EnterGuard)):
		matches := m.getSlashCompletions(m.input.Value())
		if m.slashCompleteSelected >= len(matches) {
			m.slashCompleteSelected = len(matches) - 1
		}
		if m.slashCompleteSelected < 0 {
			m.slashCompleteSelected = 0
		}
		if key == "down" || key == "j" || keyMatches(key, m.keyMap.InsertHistoryDown) {
			m.slashCompleteSelected++
			if m.slashCompleteSelected >= len(matches) {
				m.slashCompleteSelected = 0
			}
		} else {
			m.slashCompleteSelected--
			if m.slashCompleteSelected < 0 {
				m.slashCompleteSelected = len(matches) - 1
			}
		}
		return nil

	case keyMatches(key, m.keyMap.InsertHistoryUp):
		if !m.hasComposerContent() {
			if cmd := m.loadLastUserMessageToComposer(); cmd != nil {
				return cmd
			}
			if m.hasComposerContent() {
				return nil
			}
		}
		m.input.HistoryUp()
		m.recalcViewportSize()
		return nil

	case keyMatches(key, m.keyMap.InsertHistoryDown):
		m.input.HistoryDown()
		m.recalcViewportSize()
		return nil

	// Page the transcript without leaving insert mode. Intentionally shadows
	// the textarea's own pgup/pgdown cursor paging: the input box is clamped
	// to a few lines, so scrolling back through earlier output wins.
	case keyMatches(key, m.keyMap.InsertPageDown):
		return m.pageTranscript(1)

	case keyMatches(key, m.keyMap.InsertPageUp):
		return m.pageTranscript(-1)

	case keyMatches(key, m.keyMap.SwitchModel):
		return m.openModelSelect()

	case keyMatches(key, m.keyMap.InsertAttachClipboard):
		return m.pasteAttachmentFromClipboard()

	case keyMatches(key, m.keyMap.InsertAttachFile):
		return m.pickImageFile()

	case keyMatches(key, m.keyMap.InsertClearInput):
		m.cancelClipboardAttachmentPaste()
		m.input.SetDisplayValueAndPastes("", nil, 0)
		m.input.SyncHeight()
		m.attachments = nil
		m.closeAtMention()
		m.recalcViewportSize()
		return nil

	default:
		value := m.input.Value()
		matches := m.getSlashCompletions(value)
		if key == "tab" {
			selected := m.selectedSlashCompletion(matches)
			_, acceptedWorkflow := acceptedWorkflowChoice(value, matches)
			if selected.Cmd != "" && !acceptedWorkflow {
				m.applySlashCompletion(selected)
				if selected.Workflow && selected.Cmd == workflowCommand {
					return m.refreshWorkflowNames()
				}
				return nil
			}
		}
		if len(matches) > 0 && (key == "down" || key == "up" ||
			(!(m.workflowCompletionAvailable() && workflowInput(value)) && (key == "j" || key == "k") &&
				!m.selectedSlashCompletion(matches).EnterGuard)) {
			if m.slashCompleteSelected >= len(matches) {
				m.slashCompleteSelected = len(matches) - 1
			}
			if m.slashCompleteSelected < 0 {
				m.slashCompleteSelected = 0
			}
			switch key {
			case "down", "j":
				m.slashCompleteSelected++
				if m.slashCompleteSelected >= len(matches) {
					m.slashCompleteSelected = 0
				}
				return nil
			case "up", "k":
				m.slashCompleteSelected--
				if m.slashCompleteSelected < 0 {
					m.slashCompleteSelected = len(matches) - 1
				}
				return nil
			}
		}
		// Explicit role and view bindings also work while composing a message.
		if keyMatches(key, m.keyMap.SwitchRole) {
			return m.switchMainRoleFromView()
		}

		if keyMatches(key, m.keyMap.SwitchAgent) {
			return m.handleSwitchAgent()
		}
		// Do not pass an unhandled Tab through to the composer.
		if key == "tab" {
			return nil
		}

		cmd := m.input.Update(msg)
		m.syncAttachmentsToInlineImagePlaceholders()
		m.input.SyncHeight()
		m.recalcViewportSize()
		if !workflowInput(value) && workflowInput(m.input.Value()) {
			return tea.Batch(cmd, m.refreshWorkflowNames())
		}
		if m.atMentionOpen {
			cmd = tea.Batch(cmd, m.syncAtMentionQuery())
		} else if key == "@" {
			cmd = tea.Batch(cmd, m.openAtMentionAtCursor())
		}
		return cmd
	}
}
