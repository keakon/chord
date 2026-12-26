package tui

import (
	"strings"
	"time"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tui/composer"
)

type focusedContinueAction uint8

const (
	focusedContinueFromContext focusedContinueAction = iota + 1
	focusedContinueWithDraft
	focusedContinueNothing
)

type focusedContinueActionMsg struct {
	action focusedContinueAction
	target agent.ConversationTarget
}

type agentStreamState struct {
	assistant         *Block
	assistantAppended bool
	thinking          *Block
	thinkingAppended  bool
}

// streamSegmentIdentity identifies one producer streaming segment: the turn it
// belongs to plus the request sequence within that turn. One turn holds several
// requests when tools or compaction continue it, so the turn alone cannot say
// whether an incoming delta continues the current card or belongs to a segment
// whose card is already gone.
type streamSegmentIdentity struct {
	turnID     uint64
	requestSeq uint64
}

// known reports whether the identity carries producer information. A zero
// identity comes from a path (or a test) that never tagged its deltas; such
// cards keep the legacy behavior of settling on any terminal event.
func (id streamSegmentIdentity) known() bool {
	return id.turnID != 0 || id.requestSeq != 0
}

// after reports whether id is a strictly newer segment than other.
func (id streamSegmentIdentity) after(other streamSegmentIdentity) bool {
	if id.turnID != other.turnID {
		return id.turnID > other.turnID
	}
	return id.requestSeq > other.requestSeq
}

// covers reports whether other is id or an older segment, i.e. its producer has
// finished by the time id ended.
func (id streamSegmentIdentity) covers(other streamSegmentIdentity) bool {
	return !other.after(id)
}

func (m *Model) streamState(agentID string) agentStreamState {
	if agentID == "" {
		return agentStreamState{
			assistant:         m.currentAssistantBlock,
			assistantAppended: m.assistantBlockAppended,
			thinking:          m.currentThinkingBlock,
			thinkingAppended:  m.thinkingBlockAppended,
		}
	}
	if m.subAgentStreamStates == nil {
		return agentStreamState{}
	}
	return m.subAgentStreamStates[agentID]
}

func (m *Model) hasActiveStreamBlock() bool {
	if m.currentAssistantBlock != nil || m.currentThinkingBlock != nil {
		return true
	}
	for _, state := range m.subAgentStreamStates {
		if state.assistant != nil || state.thinking != nil {
			return true
		}
	}
	return false
}

func (m *Model) storeStreamState(agentID string, state agentStreamState) {
	if agentID == "" {
		m.currentAssistantBlock = state.assistant
		m.assistantBlockAppended = state.assistantAppended
		m.currentThinkingBlock = state.thinking
		m.thinkingBlockAppended = state.thinkingAppended
		return
	}
	if state.assistant == nil && state.thinking == nil {
		delete(m.subAgentStreamStates, agentID)
		return
	}
	if m.subAgentStreamStates == nil {
		m.subAgentStreamStates = make(map[string]agentStreamState)
	}
	m.subAgentStreamStates[agentID] = state
}

func (m *Model) finalizeAssistantBlock() {
	m.finalizeAgentStream("")
	for agentID := range m.subAgentStreamStates {
		m.finalizeAgentStream(agentID)
	}
	// Streaming ended without a finalized response, so no execution-state event
	// will arrive to settle tool cards that are still mid-arguments.
	m.markAllReceivingToolCallsComplete()
	m.flushPendingLocalStatusCards()
}

// markAllReceivingToolCallsComplete settles every tool card still stuck in the
// argument-receiving state.
//
// Chat-completions providers give the UI no per-call args-end event; completion
// is inferred only when a later call starts streaming. A call with no successor
// — the last one in a batch, or any call in a truncated response — has no way
// out of the receiving state on its own and would keep rendering a live char
// counter indefinitely. Callers are the paths where streaming ends without a
// finalized response; the normal finalize path settles cards through
// execution-state events instead.
func (m *Model) markAllReceivingToolCallsComplete() {
	if m == nil || m.viewport == nil {
		return
	}
	for _, block := range m.viewport.blocks {
		if block == nil || block.Type != BlockToolCall || !block.toolArgumentsAreReceiving() {
			continue
		}
		if markToolArgsComplete(block) {
			block.InvalidateCache()
			m.updateViewportBlock(block)
		}
	}
}

func (m *Model) finalizeAgentStream(agentID string) {
	m.finalizeAgentStreamForCard(agentID, false)
}

// markAgentStreamSettled records agentID's streaming cards as settled, so a
// batch the producer flushes afterwards folds back into its own card instead of
// opening a second one.
func (m *Model) markAgentStreamSettled(agentID string) {
	state := m.streamState(agentID)
	if b := state.assistant; b != nil {
		m.markStreamSegmentSettled(agentID, blockStreamSegmentIdentity(b))
	}
	if b := state.thinking; b != nil {
		m.markStreamSegmentSettled(agentID, blockStreamSegmentIdentity(b))
	}
}

// finalizeAgentStreamSettled settles agentID's streaming cards and records the
// segment they belonged to as settled, so a batch the producer flushes
// afterwards folds back into its own card instead of opening a second one.
//
// Use it only at a boundary where the producer is known to be finished — a
// preserved stream interruption being resumed, whose request already returned
// its error. It is deliberately not what finalizeAgentStream does: a transcript
// rebuild settles cards through that path while a producer may still be
// streaming, and recording the segment there would make the rest of a live
// reply merge into a card the rebuild just dropped, i.e. lose it.
func (m *Model) finalizeAgentStreamSettled(agentID string) {
	m.markAgentStreamSettled(agentID)
	m.finalizeAgentStream(agentID)
}

// settleAssistantStreamBeforeToolCard ends agentID's live assistant prefix at a
// tool-call boundary and records its segment as settled before detaching the
// card. A provider may splice a tool_call start between two content chunks of
// one message, so the same segment can flush more text after the boundary;
// recording the segment lets that tail fold back into the prefix card (via
// mergeStaleStreamTail) instead of opening a second card split mid-sentence.
//
// The thinking card is kept attached when its wire block has not closed, unlike
// finalizeAgentStreamSettled: some gateways splice a tool_use block into the
// middle of one thinking block, and settling it there would split the reasoning
// across two cards. An untagged card (no segment identity) is left unrecorded,
// preserving the legacy behavior of settling on any terminal event.
func (m *Model) settleAssistantStreamBeforeToolCard(agentID string) {
	prefix := m.streamState(agentID).assistant
	id := blockStreamSegmentIdentity(prefix)
	m.finalizeAgentStreamForCard(agentID, true)
	// Record the segment only when its prefix card survived the finalize. A card
	// the short-prefix heuristic discarded (or one that never became visible) has
	// nothing to fold a tail into, and recording it would make the tail delta
	// drop instead of opening its own card. A still-loaded settled card keeps
	// mergeStaleStreamTail's contract: the same segment's tail merges back in.
	if prefix != nil && m.streamCardForSegment(agentID, BlockAssistant, id) != nil {
		m.markStreamSegmentSettled(agentID, id)
	}
}

// finalizeAgentStreamForCard settles the in-flight streaming blocks for
// agentID before another card is appended to the transcript.
//
// keepUnendedThinking keeps a thinking card attached when its wire thinking
// block has not been closed yet (no thinking_end, so no StreamThinkingEvent),
// letting later thinking deltas continue in the same card. Some
// Anthropic-compatible gateways splice a complete tool_use block into the
// middle of one thinking block; detaching here would split a single thinking
// block across two cards, usually mid-word.
func (m *Model) finalizeAgentStreamForCard(agentID string, keepUnendedThinking bool) {
	state := m.streamState(agentID)
	if state.thinking != nil && keepUnendedThinking {
		// Only bring the rendered content up to date. Streaming and
		// thinkingStreamBlockIndex stay owned by StreamThinkingEvent.
		if m.flushStreamingBlock(state.thinking, state.thinkingAppended) && m.hasDeferredStartupTranscript() {
			m.syncStartupDeferredTranscriptBlock(state.thinking)
		}
	} else if state.thinking != nil {
		state.thinking.finishStreamingContent()
		state.thinking.Streaming = false
		if state.thinkingAppended {
			if state.thinking.SettledAt.IsZero() {
				m.markBlockSettled(state.thinking)
			}
			state.thinking.InvalidateCache()
			m.viewport.UpdateBlock(state.thinking.ID)
			m.syncStartupDeferredTranscriptBlock(state.thinking)
		}
		if agentID == "" {
			m.thinkingStreamBlockIndex++
		}
		state.thinking = nil
		state.thinkingAppended = false
	}
	if state.assistant != nil {
		state.assistant.finishStreamingContent()
		state.assistant.Streaming = false
		// Heuristic: discard very-short streaming assistant prefix if it's
		// likely an orphan fragment before a tool call (e.g. "Okay," "Sure", "Let").
		// Only applies when the block was appended and the previous block is a
		// completed tool call.
		shouldDiscard := false
		if state.assistantAppended && state.assistant.Type == BlockAssistant {
			nonWS := visibleAssistantStreamContent(state.assistant.Content)
			if assistantStreamContentIsPlaceholder(nonWS) {
				shouldDiscard = true
			}
			// Check if content is 1-3 chars or a single short word (<=5 chars, letters only)
			isVeryShort := len(nonWS) <= 3 || (len(nonWS) <= 5 && isASCIILettersOnly(nonWS))
			if isVeryShort {
				// Check if previous visible block is a completed tool call
				blocks := m.viewport.visibleBlocks()
				for i, b := range blocks {
					if b == state.assistant {
						if i > 0 {
							prev := blocks[i-1]
							if prev.Type == BlockToolCall && prev.ResultDone {
								shouldDiscard = true
							}
						}
						break
					}
				}
			}
		}
		if shouldDiscard {
			m.removeViewportBlockByID(state.assistant.ID)
			state.assistant = nil
			state.assistantAppended = false
			m.storeStreamState(agentID, state)
			m.flushPendingLocalStatusCards()
			return
		}
		state.assistant.InvalidateCache()
		if state.assistantAppended {
			m.markBlockSettled(state.assistant)
		}
		m.viewport.UpdateBlock(state.assistant.ID)
		m.syncStartupDeferredTranscriptBlock(state.assistant)
		state.assistant = nil
		state.assistantAppended = false
	}
	m.storeStreamState(agentID, state)
	m.flushPendingLocalStatusCards()
}

// isASCIILettersOnly returns true if s contains only ASCII letters (a-zA-Z).
func isASCIILettersOnly(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}

func (m *Model) finalizeTurn() {
	m.finalizeAgentStream("")
}

func (m *Model) stageDraft(draft queuedDraft) tea.Cmd {
	_, imageCount := queuedDraftTextAndImageCount(draft)
	msgIndex := -1
	if m.focusedAgentID == "" && m.agent != nil {
		msgIndex = len(m.agent.GetMessages())
	}
	// The composer was just Reset() upstream; recompute viewport height before
	// AppendBlock so scrollToEnd uses the new, larger viewport and the newly
	// appended USER block is not pushed below the visible window — otherwise
	// the card's trailing rows (padBottom / marginBottom, and sometimes body
	// lines when the previous composer was multi-line) get clipped.
	m.recalcViewportSize()
	block := &Block{
		ID:             m.nextBlockID,
		Type:           BlockUser,
		Content:        userBlockTextFromParts(draft.contentParts(), draft.Content),
		AgentID:        m.focusedAgentID,
		LoopAnchor:     draft.LoopAnchor,
		ImageCount:     imageCount,
		ImageParts:     imagePartsFromContentParts(draft.contentParts()),
		PDFNames:       pdfNamesFromContentParts(draft.contentParts()),
		FileRefs:       draft.FileRefs,
		MsgIndex:       msgIndex,
		InputRequestID: draft.ID,
		StartedAt:      draft.QueuedAt,
	}
	m.nextBlockID++
	m.appendViewportBlock(block)
	m.markBlockSettled(block)
	d := draft
	if strings.TrimSpace(d.AgentID) == "" {
		d.AgentID = m.focusedAgentID
	}
	m.inflightDraft = &d
	m.maybeSetTerminalTitleFromFirstUserMessage(draft.Content, draft.Parts)
	m.syncVisibleMainUserBlockMsgIndexes()
	return m.imageProtocolCmd()
}

func (m *Model) sendDraft(draft queuedDraft) tea.Cmd {
	if draft.ID == "" {
		draft.ID = m.nextDraftID()
	}
	cmd := m.stageDraft(draft)
	if m.agent != nil {
		targetAgentID := m.focusedAgentID
		if strings.TrimSpace(draft.AgentID) != "" {
			targetAgentID = draft.AgentID
		}
		if isProgramStatusMainAgent(targetAgentID) {
			m.clearProgramStatusMainInputState()
		} else {
			m.clearProgramStatusResult()
		}
		if targeted, ok := m.agent.(agent.TargetedConversationController); ok && len(draft.Parts) > 0 {
			targeted.SendUserMessageWithPartsToTarget(m.focusedConversationTarget(m.focusedAgentID), draft.Parts, draft.ID)
			return cmd
		}
		if len(draft.Parts) > 0 {
			m.agent.SendUserMessageWithParts(draft.Parts)
		} else {
			m.agent.SendUserMessage(draft.Content)
		}
	}
	return cmd
}

func (m *Model) drainQueuedDrafts() tea.Cmd {
	if m.takeoverInputFrozen() || m.takeover.status.State == recovery.SessionPauseReady {
		return nil
	}
	agentID := normalizeDraftAgentID(m.focusedAgentID)
	idx := -1
	for i, draft := range m.queuedDrafts {
		if draft.Withdrawn || draft.DeliveryManaged || strings.HasPrefix(draft.ID, "restored:") {
			continue
		}
		if normalizeDraftAgentID(draft.AgentID) == agentID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil
	}
	draft := m.removeQueuedDraftAt(idx)
	if draft.QueuedAt.IsZero() {
		draft.QueuedAt = time.Now()
	}
	m.finalizeTurn()
	protoCmd := m.sendDraft(draft)
	m.recalcViewportSize()
	return tea.Batch(m.startAnimTick(), protoCmd)
}

func (m *Model) resetStreamingToIdle() {
	m.finalizeAssistantBlock()
	m.markAgentIdle(identity.MainAgentID)
	m.stopActiveAnimationIfIdle()
}

// touchStreamDelta records that a visible streaming delta was received for the
// given agent. streamingStale uses this timestamp to distinguish "long-running
// but active streaming" from "connection silently lost".
func (m *Model) touchStreamDelta(agentID string) {
	if agentID == "" {
		agentID = identity.MainAgentID
	}
	m.streamLastDeltaAt[agentID] = time.Now()
}

func (m *Model) inflightDraftBelongsToAgent(agentID string) bool {
	if m.inflightDraft == nil {
		return false
	}
	return normalizeDraftAgentID(m.inflightDraft.AgentID) == normalizeDraftAgentID(agentID)
}

func (m *Model) streamingStale() bool {
	aid := m.focusedAgentID
	if aid == "" {
		aid = identity.MainAgentID
	}
	a, ok := m.activities[aid]
	if !ok || a.Type != agent.ActivityStreaming {
		return false
	}
	lastDelta, ok := m.streamLastDeltaAt[aid]
	if !ok || lastDelta.IsZero() {
		start, ok := m.activityStartTime[aid]
		if !ok || start.IsZero() {
			return false
		}
		return time.Since(start) > 5*time.Minute
	}
	return time.Since(lastDelta) > 5*time.Minute
}

func (m *Model) isAgentBusy() bool {
	return m.focusedAgentBusyForIdleSweep()
}

func (m *Model) focusedAgentIDOrMain() string {
	if m.focusedAgentID == "" {
		return identity.MainAgentID
	}
	return m.focusedAgentID
}

func (m *Model) focusedAgentHasRuntimeActivity() bool {
	aid := m.focusedAgentIDOrMain()
	a, ok := m.activities[aid]
	if !ok {
		return false
	}
	return runtimeActivityBusy(a)
}

func runtimeActivityBusy(a agent.AgentActivityEvent) bool {
	switch a.Type {
	case agent.ActivityIdle:
		return false
	case agent.ActivityPreparing, agent.ActivityCooling, agent.ActivityCompacting,
		agent.ActivityConnecting, agent.ActivityWaitingHeaders, agent.ActivityWaitingToken,
		agent.ActivityStreaming, agent.ActivityExecuting, agent.ActivityRetrying, agent.ActivityRetryingKey:
		return true
	default:
		return false
	}
}

func (m *Model) focusedAgentBusyForIdleSweep() bool {
	if m.inflightDraftBelongsToAgent(m.focusedAgentIDOrMain()) {
		return true
	}
	if m.mode == ModeConfirm && m.confirm.request != nil {
		return true
	}
	if m.mode == ModeQuestion && m.question.request != nil {
		return true
	}
	if m.viewport != nil {
		if m.viewport.HasUserLocalShellPending() || m.viewport.HasPendingToolWork() {
			return true
		}
	}
	return m.focusedAgentHasRuntimeActivity()
}

// lastContinuableMessage returns the newest transcript message tryContinue can
// resume from. Local-only records such as question_state facts trail the
// conversation in the snapshot without ever taking part in a turn, so the scan
// skips them instead of letting an inactive tail swallow the key press.
func lastContinuableMessage(msgs []message.Message) (message.Message, bool) {
	if index := message.LastConversationMessageIndex(msgs); index >= 0 {
		return msgs[index], true
	}
	return message.Message{}, false
}

func (m *Model) tryContinue() tea.Cmd {
	if m.takeoverInputFrozen() {
		return nil
	}
	if m.agent == nil || m.continueBlocked() {
		return nil
	}
	backend := m.agent
	focusedAgentID := m.focusedAgentID
	if m.focusedAgentIDOrMain() != "main" {
		target := m.focusedConversationTarget(focusedAgentID)
		targeted, hasTargeted := backend.(agent.TargetedConversationController)
		return tea.Batch(m.startActiveAnimation(), func() tea.Msg {
			msgs := backend.GetMessages()
			if hasTargeted {
				msgs = targeted.GetMessagesForTarget(target)
			}
			if len(msgs) == 0 {
				return focusedContinueActionMsg{target: target}
			}
			last, ok := lastContinuableMessage(msgs)
			if !ok {
				return focusedContinueActionMsg{action: focusedContinueNothing, target: target}
			}
			switch last.Role {
			case message.RoleUser, message.RoleTool:
				return focusedContinueActionMsg{action: focusedContinueFromContext, target: target}
			case message.RoleAssistant:
				if len(last.ToolCalls) > 0 {
					return focusedContinueActionMsg{action: focusedContinueFromContext, target: target}
				} else if len(last.ThinkingBlocks) > 0 && strings.TrimSpace(last.Content) == "" {
					return focusedContinueActionMsg{action: focusedContinueFromContext, target: target}
				} else if last.StopReason == "stop" || last.StopReason == "end_turn" {
					return focusedContinueActionMsg{action: focusedContinueWithDraft, target: target}
				} else {
					return focusedContinueActionMsg{action: focusedContinueFromContext, target: target}
				}
			}
			return nil
		})
	}
	msgs := backend.GetMessages()
	if len(msgs) == 0 {
		return nil
	}
	last, ok := lastContinuableMessage(msgs)
	if !ok {
		return m.enqueueToast("Nothing to continue in this conversation", "warn")
	}
	switch last.Role {
	case message.RoleUser, message.RoleTool:
		m.clearProgramStatusMainInputState()
		backend.ContinueFromContext()
	case message.RoleAssistant:
		if len(last.ToolCalls) > 0 {
			m.clearProgramStatusMainInputState()
			backend.ContinueFromContext()
		} else if len(last.ThinkingBlocks) > 0 && strings.TrimSpace(last.Content) == "" {
			m.clearProgramStatusMainInputState()
			backend.ContinueFromContext()
		} else if last.StopReason == "stop" || last.StopReason == "end_turn" {
			return tea.Batch(m.startActiveAnimation(), m.sendDraft(queuedDraft{Content: "continue"}))
		} else {
			m.clearProgramStatusMainInputState()
			backend.ContinueFromContext()
		}
	}
	return m.startActiveAnimation()
}

// notifyInterruptedTail surfaces the restored state that would otherwise stay
// invisible: the newest message the model can see is a user message it never
// answered because the turn was interrupted after the message was committed
// without starting a request. Enter continues from there.
func (m *Model) notifyInterruptedTail() tea.Cmd {
	if m.agent == nil || m.focusedAgentID != "" || m.continueBlocked() {
		return nil
	}
	last, ok := lastContinuableMessage(m.agent.GetMessages())
	if !ok || last.Role != message.RoleUser || !message.IsUserAuthored(last) {
		return nil
	}
	return m.enqueueToastWithCategory("The last message was interrupted before a reply; press Enter to continue", "warn", "interrupted-tail")
}

func (m *Model) focusedConversationTarget(agentID string) agent.ConversationTarget {
	target := agent.ConversationTarget{AgentID: agentID}
	for _, sub := range m.agent.GetSubAgents() {
		if sub.InstanceID == agentID {
			target.TaskID = sub.TaskID
			break
		}
	}
	return target
}

func (m *Model) continueBlocked() bool {
	if m == nil {
		return true
	}
	if m.inflightDraftBelongsToAgent(m.focusedAgentIDOrMain()) {
		return true
	}
	if m.mode == ModeConfirm && m.confirm.request != nil {
		return true
	}
	if m.mode == ModeQuestion && m.question.request != nil {
		return true
	}
	if m.viewport != nil && m.viewport.HasUserLocalShellPending() {
		return true
	}
	return m.focusedAgentHasRuntimeActivity()
}

func (m *Model) loadLastUserMessageToComposer() tea.Cmd {
	if m.agent == nil {
		return nil
	}
	msgs := m.agent.GetMessages()
	var last *message.Message
	for i := len(msgs) - 1; i >= 0; i-- {
		// Only input the user actually typed is recallable. Synthetic
		// user-role messages (compaction summaries, mailbox deliveries,
		// notices, job results) render as their own cards and never entered
		// the composer.
		if message.IsUserAuthored(msgs[i]) {
			last = &msgs[i]
			break
		}
	}
	if last == nil {
		return nil
	}
	var parts []message.ContentPart
	if len(last.Parts) > 0 {
		parts = last.Parts
	} else if last.Content != "" {
		parts = []message.ContentPart{{Type: message.ContentPartText, Text: last.Content}}
	}
	if len(parts) == 0 {
		return nil
	}
	m.editingQueuedDraftID = ""
	text, inlinePastes := composer.DisplayTextAndInlinePastes(parts, "")
	nextPasteSeq := 0
	for _, paste := range inlinePastes {
		if paste.Seq > nextPasteSeq {
			nextPasteSeq = paste.Seq
		}
	}
	if text == "" {
		draft := queuedDraftFromParts(parts)
		text, _ = queuedDraftTextAndImageCount(draft)
	}
	m.input.SetDisplayValueAndPastes(text, inlinePastes, nextPasteSeq)
	m.input.BeginDraft()
	m.input.SyncHeight()
	m.attachments = attachmentsFromParts(parts)
	m.recalcViewportSize()
	return nil
}
