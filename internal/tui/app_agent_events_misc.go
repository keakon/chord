package tui

import (
	"slices"
	"strings"
	"time"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tui/composer"
)

// streamContinueCardTitle labels the status card rendered for a durable
// KindStreamContinue user message: the real continuation instruction that was
// appended after a preserved stream interruption and sent to the model. Live
// handling of StreamContinueEvent and restore-time rendering of the message
// share this chrome so the card looks identical before and after a restore.
const streamContinueCardTitle = "REPLY RESUMED"

// infoCardTitle names the card built from a plain runtime info event, which
// carries no title of its own.
const infoCardTitle = "NOTICE"

// lspFollowupCardTitle badges the card built from a durable
// message.KindLSPFollowup message, live and after a restore.
const lspFollowupCardTitle = "LSP DIAGNOSTICS"

// contextNoticeTitle maps a ContextNoticeEvent level to the badge the card
// carries. The levels mirror the request-scoped overlays the compaction gate
// attaches to outgoing requests; surfacing them as cards lets the user see the
// same context-pressure signal the model receives.
func contextNoticeTitle(level string) string {
	switch level {
	case "imminent":
		return "COMPACT IMMINENT"
	case "warning":
		return "COMPACT WARNING"
	case "manual":
		return "COMPACT REQUESTED"
	default:
		return "CONTEXT PRESSURE"
	}
}

// removeContextNoticeBlocks removes only withdrawn messages' cards. Survivors
// retain their viewport positions and receive their post-rewrite message index.
func (m *Model) removeContextNoticeBlocks(messageIndices []int) {
	if m == nil || m.viewport == nil || len(messageIndices) == 0 {
		return
	}
	var ids []int
	for _, block := range m.viewport.blocks {
		if block == nil || block.AgentID != "" {
			continue
		}
		before, removed := slices.BinarySearch(messageIndices, block.MsgIndex)
		if removed && block.NoticeLevel != "" {
			ids = append(ids, block.ID)
		} else {
			block.MsgIndex -= before
		}
	}
	if len(ids) == 0 {
		return
	}
	for _, id := range ids {
		m.removeViewportBlockByID(id)
	}
	m.recalcViewportSize()
	m.syncVisibleMainUserBlockMsgIndexes()
}

func (m *Model) handleMiscAgentEvent(event agent.AgentEvent) (bool, agentEventEffects) {
	var effects agentEventEffects
	switch evt := event.(type) {
	case agent.LoopNoticeEvent:
		m.invalidateStatusBarAgentSnapshot()
		m.invalidateDrawCaches()
		m.finalizeTurn()
		content := strings.TrimSpace(evt.Text)
		if content == "" {
			return true, effects
		}
		m.exitRenderFreeze()
		wasNearBottom := m.viewport != nil && (m.viewport.sticky || m.viewport.TotalLines()-m.viewport.height-m.viewport.offset <= 1)
		block := &Block{ID: m.nextBlockID, Type: BlockStatus, StatusTitle: evt.Title, Content: content, Collapsed: true}
		m.nextBlockID++
		m.appendViewportBlock(block)
		m.markBlockSettled(block)
		if wasNearBottom && m.viewport != nil {
			m.viewport.ScrollToBottom()
		}
		return true, effects
	case agent.StreamContinueEvent:
		// A preserved stream interruption is being resumed. Settle the
		// interrupted assistant card first. Text mirrors the durable
		// KindStreamContinue message that was just appended (empty when the
		// pool resumes from the trailing interrupted assistant turn without
		// extra input), so a non-empty Text is rendered as the status card for
		// that message — what the user sees is exactly what the model was sent,
		// never a display-only notice.
		//
		// The interrupted request's producer is finished (its error already
		// reached the loop), so its segment is recorded as settled: a batch it
		// flushed after this boundary folds into the card just settled rather
		// than opening a second card holding the tail of the same reply.
		m.invalidateStatusBarAgentSnapshot()
		m.invalidateDrawCaches()
		m.finalizeAgentStreamSettled(evt.AgentID)
		content := strings.TrimSpace(evt.Text)
		if content == "" {
			return true, effects
		}
		m.exitRenderFreeze()
		wasNearBottom := m.viewport != nil && (m.viewport.sticky || m.viewport.TotalLines()-m.viewport.height-m.viewport.offset <= 1)
		block := &Block{ID: m.nextBlockID, Type: BlockStatus, StatusTitle: streamContinueCardTitle, Content: content, AgentID: evt.AgentID, Collapsed: true}
		m.nextBlockID++
		m.appendViewportBlock(block)
		m.markBlockSettled(block)
		if wasNearBottom && m.viewport != nil {
			m.viewport.ScrollToBottom()
		}
		return true, effects
	case agent.LoopStateChangedEvent:
		// Disabling the loop also ends a loop-exit decision wait; no later
		// user-message event is required to release that prompt.
		if m.agent == nil || m.agent.CurrentLoopState() == "" {
			m.programStatusLoopWaiting = false
		}
		effects.invalidateUsage = true
		m.invalidateDrawCaches()
		return true, effects
	case agent.YoloModeChangedEvent:
		effects.invalidateUsage = true
		m.invalidateDrawCaches()
		return true, effects
	case agent.ErrorEvent:
		if evt.Silent {
			m.recordAgentError(evt.AgentID, evt.Err, evt.Provider, evt.Model, evt.Key, evt.AccountID, evt.Email, true)
			// Silent retry errors arrive mid-stream while the attempt is being
			// retried; finalizing the streaming block or exiting render freeze
			// here would prematurely settle a card that the retry continues.
			return true, effects
		}
		// A non-retriable error with no fallback is emitted once as a silent
		// retry attempt and again here as the final error; record the final one
		// only when it does not merely repeat that last retry record.
		if !m.finalErrorDuplicatesLastRetry(evt.Err) {
			m.recordAgentError(evt.AgentID, evt.Err, evt.Provider, evt.Model, evt.Key, evt.AccountID, evt.Email, false)
		}
		m.clearSessionSwitch()
		m.finalizeAgentStream(evt.AgentID)
		block := &Block{ID: m.nextBlockID, Type: BlockError, Content: evt.Err.Error(), AgentID: evt.AgentID}
		m.nextBlockID++
		m.appendViewportBlock(block)
		m.markBlockSettled(block)
		if isProgramStatusMainAgent(evt.AgentID) {
			m.noteProgramStatusMainError()
		}
		m.exitRenderFreeze()
		return true, effects
	case agent.RoleChangedEvent:
		m.resetWorkflowCompletion()
		m.syncWorkflowCompletionCapability()
		effects.refreshSidebar = true
		m.invalidateDrawCaches()
		return true, effects
	case agent.HandoffEvent:
		m.finalizeTurn()
		// The handoff tool card itself shows the plan path and stays
		// non-terminal until the user confirms, rejects, or cancels, so no
		// separate "Plan saved to:" assistant block is inserted here. The
		// Queue the selector immediately to preserve arrival order within the
		// event batch, behind any dialog already on screen.
		effects.addFollowup(m.handleHandoffSelectRequest(handoffSelectRequestMsg{planPath: evt.PlanPath, requestID: evt.RequestID, agentID: evt.AgentID}))
		return true, effects
	case agent.HandoffCancelledEvent:
		// The runtime discarded a handoff wait before the user decided (a new
		// user message or a released mailbox delivery superseded it). Drop the
		// matching selector from the queue and close it if it is on screen, so
		// a stale modal cannot linger or steal the user's next reply. Never
		// ResolveHandoff here: the runtime already cancelled the wait.
		reqID := strings.TrimSpace(evt.RequestID)
		if reqID == "" {
			return true, effects
		}
		hit := false
		kept := m.pendingDialogs[:0]
		for _, d := range m.pendingDialogs {
			if d.handoff != nil && strings.TrimSpace(d.handoff.requestID) == reqID {
				hit = true
				continue
			}
			kept = append(kept, d)
		}
		m.pendingDialogs = kept
		selectorMatches := m.handoffSelect.active() && strings.TrimSpace(m.handoffSelect.requestID) == reqID
		if selectorMatches && m.mode == ModeContentViewer && m.contentViewer.prevMode == ModeHandoffSelect {
			// The plan viewer sits on top of the selector; close both layers so
			// the view cannot fall back to the cancelled ModeHandoffSelect.
			effects.addFollowup(m.closeContentViewer())
		}
		if selectorMatches {
			prevMode := m.handoffSelect.prevMode
			m.clearHandoffSelect()
			m.recalcViewportSize()
			effects.addFollowup(m.finishDialog(prevMode, m.syncTerminalTitleState()))
			hit = true
		}
		if hit {
			text := "Handoff request cancelled"
			if reason := strings.TrimSpace(evt.Reason); reason != "" {
				text = "Handoff request cancelled: " + reason
			}
			effects.addFollowup(m.enqueueToast(text, "warn"))
		}
		return true, effects
	case agent.InfoEvent:
		if isLoopInfoMessage(evt.Message) {
			effects.addFollowup(m.enqueueToast(evt.Message, "info"))
			return true, effects
		}
		if title, content, ok := formatExportStatusCard(evt.Message); ok {
			m.appendLocalStatusCard(title, content)
			return true, effects
		}
		m.finalizeAgentStream(evt.AgentID)
		// The generic NOTICE carries command replies (/role status, /models
		// status, /mcp status) and runtime diagnostics, so it starts expanded:
		// the reader asked for the output, and a bare NOTICE badge would hide
		// it. A notice still folds once the reader presses Space.
		block := &Block{ID: m.nextBlockID, Type: BlockStatus, StatusTitle: infoCardTitle, Content: evt.Message, AgentID: evt.AgentID}
		m.nextBlockID++
		m.appendViewportBlock(block)
		m.markBlockSettled(block)
		return true, effects
	case agent.ContextNoticeEvent:
		if evt.AgentID != m.focusedAgentID {
			return true, effects
		}
		if m.viewport != nil {
			for _, block := range m.viewport.blocks {
				if block != nil && block.Type == BlockStatus && block.NoticeLevel != "" &&
					block.AgentID == evt.AgentID && block.MsgIndex == evt.MessageIndex {
					return true, effects
				}
			}
		}
		// Surface the same context-pressure signal the model receives as a
		// card. The agent persisted the notice as a KindContextNotice message
		// before emitting this event, so the card is backed by a real
		// transcript slot (MsgIndex) that a restored session rebuilds from.
		// Emitted once per compaction window, never per-request, so it does
		// not spam. AgentID attributes the card to the emitting SubAgent; the
		// empty string is the main session.
		block := &Block{ID: m.nextBlockID, Type: BlockStatus, StatusTitle: contextNoticeTitle(evt.Level), Content: evt.Message, AgentID: evt.AgentID, MsgIndex: evt.MessageIndex, NoticeLevel: evt.Level, Collapsed: true}
		m.nextBlockID++
		m.appendViewportBlock(block)
		m.markBlockSettled(block)
		return true, effects
	case agent.SubAgentCancellationAppendedEvent:
		effects.refreshSidebar = true
		if evt.AgentID != m.focusedAgentID {
			return true, effects
		}
		block := newSubAgentCancellationBlock(m.nextBlockID, evt.MessageIndex, evt.Message)
		if block == nil {
			return true, effects
		}
		if m.viewport != nil {
			for _, current := range m.viewport.blocks {
				if current != nil && current.Type == BlockStatus &&
					current.StatusTitle == subAgentCancellationCardTitle &&
					current.AgentID == block.AgentID && current.Content == block.Content {
					return true, effects
				}
			}
		}
		m.nextBlockID++
		m.appendViewportBlock(block)
		m.markBlockSettled(block)
		return true, effects
	case agent.AgentTranscriptRebuiltEvent:
		// A SubAgent compaction rewrote its durable transcript in place: every
		// block's MsgIndex in a view of that transcript shifted with the
		// rewrite. Rebuild the focused view when it shows the compacting
		// agent; other views are untouched.
		if evt.AgentID != "" && evt.AgentID == m.focusedAgentID && m.agent != nil && m.viewport != nil {
			m.rebuildFocusedViewport(evt.AgentID, evt.AgentID)
			m.viewport.ScrollToBottom()
			m.invalidateDrawCaches()
		}
		return true, effects
	case agent.ContextNoticeClearedEvent:
		m.removeContextNoticeBlocks(evt.MessageIndices)
		return true, effects
	case agent.LSPFollowupEvent:
		// The agent persisted the follow-up as a KindLSPFollowup message before
		// emitting this event; MsgIndex ties the card to that message so a
		// restored session rebuilds the same card.
		block := &Block{ID: m.nextBlockID, Type: BlockStatus, StatusTitle: lspFollowupCardTitle, Content: evt.Message, AgentID: evt.AgentID, MsgIndex: evt.MessageIndex, Collapsed: true}
		m.nextBlockID++
		m.appendViewportBlock(block)
		m.markBlockSettled(block)
		return true, effects
	case agent.ProgressNoticeEvent:
		m.appendProgressNotice(evt.MessageIndex, evt.Message)
		return true, effects
	case agent.BackgroundResultAppendedEvent:
		// The result is durable now: drop its pending-area entry and build the
		// JOB RESULT card from the exact persisted text, using the same parser
		// the restore path uses so live and restored cards render identically.
		if evt.Message.Mailbox != nil {
			m.removeQueuedMailbox(evt.Message.Mailbox.MessageID)
		}
		if key, ok := backgroundResultReceiptIdentity(evt.Message); ok {
			messageID := strings.TrimSpace(evt.Message.Mailbox.MessageID)
			if _, consumed := m.jobOutputReceipts[key]; consumed {
				m.removeBackgroundResultCardByMessageID(messageID)
				return true, effects
			}
			if messageID != "" {
				if m.backgroundResultMessages == nil {
					m.backgroundResultMessages = make(map[jobOutputReceiptIdentity]string)
				}
				m.backgroundResultMessages[key] = messageID
			}
		}
		agentID := evt.TargetAgentID
		if agentID == "main" {
			agentID = ""
		}
		// The durable row keeps the <system-reminder> wrapper for the model;
		// the card and its copy content show the bare result text, matching the
		// restore path.
		raw := message.StripSystemReminderOverlay(evt.Message.Content)
		formatted := formatBackgroundResultCard(raw)
		backgroundID := formatted.headlineID
		if evt.Message.Mailbox != nil {
			// The durable mailbox row identity is the card key, so re-delivery
			// of the same row updates its card without relying on the job ID.
			if messageID := strings.TrimSpace(evt.Message.Mailbox.MessageID); messageID != "" {
				backgroundID = messageID
			}
		}
		if block, ok := m.findStatusBlockByBackgroundObject(backgroundID); ok {
			block.applyBackgroundResultContent(formatted, raw)
			block.StatusTitle = backgroundResultCardTitle
			block.AgentID = agentID
			if evt.Message.Mailbox != nil {
				block.MailboxMessageID = strings.TrimSpace(evt.Message.Mailbox.MessageID)
			}
			block.MsgIndex = evt.MessageIndex
			block.InvalidateCache()
			m.updateViewportBlock(block)
			m.markBlockSettled(block)
		} else {
			block := &Block{ID: m.nextBlockID, Type: BlockStatus, StatusTitle: backgroundResultCardTitle, AgentID: agentID, BackgroundObjectID: backgroundID, MsgIndex: evt.MessageIndex, Collapsed: true}
			block.applyBackgroundResultContent(formatted, raw)
			if evt.Message.Mailbox != nil {
				block.MailboxMessageID = strings.TrimSpace(evt.Message.Mailbox.MessageID)
			}
			m.nextBlockID++
			m.appendViewportBlock(block)
			m.markBlockSettled(block)
		}
		return true, effects
	case agent.PersistenceHealthEvent:
		m.persistenceDegraded = evt.Degraded
		return true, effects
	case agent.MemoryHealthEvent:
		// The pill is rendered from the live agent state, so only the draw
		// caches must be dropped for the next frame to pick the new health up.
		m.invalidateDrawCaches()
		return true, effects
	case agent.MCPDetailEvent:
		m.openMCPDetail(evt.Ref, evt.AgentDefinition)
		return true, effects
	case agent.MCPAuthLocalProgressEvent:
		if m.mode == ModeMCPSelect {
			m.invalidateDrawCaches()
		}
		return true, effects
	case agent.MCPStatusChangedEvent:
		if m.mode == ModeMCPSelect {
			m.refreshMCPSelectItems()
			m.invalidateDrawCaches()
		}
		return true, effects
	case agent.ToastEvent:
		message, category := evt.Message, evt.Category
		if agentID := strings.TrimSpace(evt.AgentID); agentID != "" && agentID != "main" {
			label := agentID
			for _, entry := range m.sidebar.Agents() {
				if entry.ID == agentID {
					label = sidebarEntryDisplayName(entry)
					break
				}
			}
			message = label + ": " + message
			if category != "" {
				category = agentID + ":" + category
			}
		}
		effects.addFollowup(m.enqueueToastWithCategory(message, evt.Level, category))
		if m.shouldPriorityFlushToast(evt.Level) {
			effects.addFollowup(m.requestStreamBoundaryFlush())
		}
		return true, effects
	case agent.UsageUpdatedEvent:
		effects.invalidateUsage = true
		return true, effects
	case agent.ForkSessionEvent:
		if len(evt.Parts) > 0 {
			m.clearActiveSearch()
			m.editingQueuedDraftID = ""
			text, inlinePastes := composer.DisplayTextAndInlinePastes(evt.Parts, "")
			nextPasteSeq := 0
			for _, paste := range inlinePastes {
				if paste.Seq > nextPasteSeq {
					nextPasteSeq = paste.Seq
				}
			}
			if text == "" {
				draft := queuedDraftFromParts(evt.Parts)
				text, _ = queuedDraftTextAndImageCount(draft)
			}
			m.input.SetDisplayValueAndPastes(text, inlinePastes, nextPasteSeq)
			m.input.SyncHeight()
			m.attachments = attachmentsFromParts(evt.Parts)
			if m.pendingSessionRestoreRebuild {
				m.preserveAttachmentsOnNextRebuild = true
			}
			cmd := m.switchModeWithIME(ModeInsert)
			m.recalcViewportSize()
			effects.addFollowup(tea.Batch(m.input.Focus(), cmd))
		}
		return true, effects
	default:
		return false, effects
	}
}

func (m *Model) handleHygieneAgentEvent(event agent.AgentEvent) (bool, agentEventEffects) {
	var effects agentEventEffects
	switch event.(type) {
	case agent.EnvStatusUpdateEvent:
		m.syncWorkflowCompletionCapability()
		effects.refreshSidebar = true
		if m.mode == ModeMCPSelect {
			m.refreshMCPSelectItems()
		}
		return true, effects
	case agent.RateLimitUpdatedEvent, agent.KeyPoolChangedEvent, agent.TodosUpdatedEvent:
		effects.invalidateUsage = true
		return true, effects
	default:
		return false, effects
	}
}

// scheduleKeyPoolTick schedules a one-shot refresh when key cooldown may end.
// Uses a bounded wait to avoid tight loops and to limit wakeups on long cooldowns.
func (m *Model) scheduleKeyPoolTick() tea.Cmd {
	type keyPooler interface {
		KeyPoolNextTransition() time.Duration
	}
	if m.agent == nil {
		return nil
	}
	now := time.Now()
	d := time.Duration(0)
	if kp, ok := m.agent.(keyPooler); ok {
		d = kp.KeyPoolNextTransition()
	}
	const minWait = 200 * time.Millisecond
	snap := m.agent.CurrentRateLimitSnapshot()
	if snapDelay := nextRateLimitSnapshotDisplayTransition(snap, now); snapDelay > 0 && (d == 0 || snapDelay < d) {
		d = snapDelay
	}
	if m.hasActiveAgentActivity() && snap != nil && !snap.CapturedAt.IsZero() {
		pollDelay := snap.CapturedAt.Add(codexActiveRateLimitPollInterval).Sub(now)
		if pollDelay <= 0 {
			pollDelay = codexActiveRateLimitPollInterval
		}
		if d == 0 || pollDelay < d {
			d = pollDelay
		}
	}
	if d <= 0 {
		return nil
	}
	if d < minWait {
		d = minWait
	}
	gen := m.keyPoolTickGen
	return tickCmd(d, func(time.Time) tea.Msg {
		return keyPoolTickMsg{gen: gen}
	})
}
