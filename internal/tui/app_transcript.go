package tui

import (
	"encoding/json"
	"fmt"
	"hash/maphash"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/convformat"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/thinkingtranslate"
	"github.com/keakon/chord/internal/tools"
)

// syncVisibleMainUserBlockMsgIndexes reconciles MsgIndex for ordinary main-agent
// user blocks against the current transcript without reordering blocks that
// already match a committed message. This keeps startup-deferred/windowed
// transcripts stable while still letting optimistic user blocks become forkable
// once the backend has committed them to ctxMgr/recovery.
func (m *Model) syncVisibleMainUserBlockMsgIndexes() {
	if m.agent == nil || m.focusedAgentID != "" || m.viewport == nil {
		return
	}
	msgs := m.agent.GetMessages()
	m.restoreQuestionProjection(msgs)
	if len(msgs) == 0 {
		return
	}
	blocks := m.viewport.visibleBlocks()
	if len(blocks) == 0 {
		return
	}

	used := make(map[int]struct{}, len(blocks))
	for _, block := range blocks {
		if !mainUserBlockMsgIndexMatches(block, msgs) {
			continue
		}
		used[block.MsgIndex] = struct{}{}
	}

	for _, block := range slices.Backward(blocks) {

		if block == nil || block.Type != BlockUser || block.IsUserLocalShell() {
			continue
		}
		if mainUserBlockMsgIndexMatches(block, msgs) {
			continue
		}
		if msgIdx, ok := findMatchingMainUserMsgIndex(msgs, block, used); ok {
			block.MsgIndex = msgIdx
			used[msgIdx] = struct{}{}
		}
	}
}

// userPromptMatchesContent reports whether a durable user message carries the
// same user-visible text as content, ignoring surrounding whitespace. The
// composer keeps the raw display text in the draft — trailing spaces and
// pasted newlines included — while UserPromptPlainText normalizes the durable
// message, so every draft-to-durable comparison must normalize both sides.
func userPromptMatchesContent(msg message.Message, content string) bool {
	return strings.TrimSpace(message.UserPromptPlainText(msg)) == strings.TrimSpace(content)
}

func mainUserBlockMsgIndexMatches(block *Block, msgs []message.Message) bool {
	if block == nil || block.Type != BlockUser || block.IsUserLocalShell() {
		return false
	}
	if block.MsgIndex < 0 || block.MsgIndex >= len(msgs) {
		return false
	}
	msg := msgs[block.MsgIndex]
	if !message.IsUserAuthored(msg) {
		return false
	}
	return userPromptMatchesContent(msg, block.Content)
}

// mainUserBlockForMsgIndex returns the main-agent USER card already
// materialized for msgs[msgIndex], or nil when the viewport holds none. A
// transcript rebuild can draw a durable user message before the live
// draft-consumption event for the same submission arrives — a compaction
// rewrite restores the transcript while the queued draft is still in flight —
// so the event adopts this card instead of appending a duplicate.
func (m *Model) mainUserBlockForMsgIndex(msgs []message.Message, msgIndex int) *Block {
	if m == nil || m.viewport == nil || msgIndex < 0 {
		return nil
	}
	for _, block := range m.viewport.blocks {
		if block == nil || block.MsgIndex != msgIndex {
			continue
		}
		if block.AgentID != "" && block.AgentID != "main" {
			continue
		}
		if mainUserBlockMsgIndexMatches(block, msgs) {
			return block
		}
	}
	return nil
}

func findMatchingMainUserMsgIndex(msgs []message.Message, block *Block, used map[int]struct{}) (int, bool) {
	if block == nil {
		return 0, false
	}
	target := strings.TrimSpace(block.Content)
	if target == "" {
		return 0, false
	}
	for i, msg := range slices.Backward(msgs) {
		if _, ok := used[i]; ok {
			continue
		}

		if !message.IsUserAuthored(msg) {
			continue
		}
		if !userPromptMatchesContent(msg, target) {
			continue
		}
		return i, true
	}
	return 0, false
}

func (m *Model) rebuildViewportFromMessagesWithReason(reason string) {
	m.rebuildViewportFromMessagesPreservingActivity(reason, false)
}

func (m *Model) rebuildViewportFromMessagesPreservingActivity(reason string, preserveRequestActivity bool) {
	if m.agent == nil {
		return
	}
	if m.viewportBlockEpoch != m.sessionTranscriptEpoch {
		m.resetJobOutputReceiptProjection()
	}
	// Capture before any rebuild work: rebuildBlocksFromMessages aligns
	// viewportBlockEpoch, so the same-session check must run first.
	preservedShellBlocks := m.viewportOnlyUserLocalShellBlocks()
	rebuildStarted := time.Now()
	m.cancelClipboardAttachmentPaste()
	m.finalizeTurn()
	preserveAttachments := m.preserveAttachmentsOnNextRebuild
	preserveComposer := m.preserveComposerStateOnNextRebuild
	m.pendingSessionRestoreRebuild = false
	m.preserveAttachmentsOnNextRebuild = false
	m.preserveComposerStateOnNextRebuild = false
	if !preserveComposer {
		// The rebuild drops the managed drafts projected from the durable queue.
		// restoreTakeoverPendingInputs re-projects them below, but only when it
		// can see a snapshot the ViewVersion guard will accept; flag the drop so
		// an unchanged snapshot is still re-projected instead of leaving the
		// queue invisible until some unrelated operation raises the version.
		m.inputQueue.projectionStale = true
		m.queuedDrafts = nil
		m.agentComposerStates = nil
		m.editingQueuedDraftID = ""
		m.inflightDraft = nil
	}
	if !preserveAttachments && !preserveComposer {
		m.attachments = nil
	}
	m.currentAssistantBlock = nil
	m.assistantBlockAppended = false
	m.currentThinkingBlock = nil
	m.thinkingBlockAppended = false
	m.subAgentStreamStates = nil
	// Both records describe the cards the rebuild is about to drop, so they go
	// with them: a segment that starts after the rebuild reports its own end,
	// and a delta of a pre-rebuild segment can no longer be attributed to a
	// card. Keeping settledStreamSegments would be worse than clearing it — a
	// rebuild can land while a producer is still streaming, and the record
	// would then fold the rest of that live reply into a card that no longer
	// exists, dropping it instead of showing it in a card of its own.
	m.streamEndedSegments = nil
	m.settledStreamSegments = nil
	m.resetTimingStateForSessionRestore(preserveRequestActivity)
	m.closeAtMention()
	messagesStarted := time.Now()
	msgs := m.agent.GetMessages()
	messagesDuration := time.Since(messagesStarted)
	sidebarStarted := time.Now()
	m.rebuildSidebarFileEditsFromMessages(msgs)
	sidebarDuration := time.Since(sidebarStarted)
	if len(msgs) == 0 {
		m.setTranscriptDisplaySequences(nil, m.focusedAgentID)
		m.viewport.sticky = true
		replaceStarted := time.Now()
		m.viewport.ReplaceBlocks(nil)
		// The viewport is now empty, so it belongs to the current epoch: a later
		// rebuild in this session must be able to adopt again.
		m.viewportBlockEpoch = m.sessionTranscriptEpoch
		m.appendViewportOnlyLiveBlocks(preservedShellBlocks)
		replaceDuration := time.Since(replaceStarted)
		recalcStarted := time.Now()
		m.recalcViewportSize()
		recalcDuration := time.Since(recalcStarted)
		m.logTranscriptRebuildTiming(reason, 0, 0, messagesDuration, 0, 0, replaceDuration, recalcDuration, sidebarDuration, time.Since(rebuildStarted))
		return
	}
	blockBuildStarted := time.Now()
	blocks := m.rebuildBlocksFromMessages(msgs)
	blockBuildDuration := time.Since(blockBuildStarted)
	if len(blocks) == 0 {
		// Nothing to replace, so the viewport keeps whatever it held. Unlike the
		// empty-transcript branch above, the epoch is deliberately NOT aligned
		// here: if this rebuild followed a session switch, the untouched
		// viewport still shows the outgoing session's cards, and aligning would
		// let the next rebuild adopt from them. Within one session this branch
		// is already aligned, so the guard is a no-op there.
		m.logTranscriptRebuildTiming(reason, len(msgs), 0, messagesDuration, blockBuildDuration, 0, 0, 0, sidebarDuration, time.Since(rebuildStarted))
		return
	}
	clearSettledStarted := time.Now()
	clearBlocksTiming(blocks)
	m.setTranscriptDisplaySequences(blocks, m.focusedAgentID)
	clearSettledDuration := time.Since(clearSettledStarted)
	blocks = m.maybeWindowStartupTranscript(reason, blocks)
	m.viewport.sticky = true // show latest messages after restore
	replaceStarted := time.Now()
	m.viewport.ReplaceBlocks(blocks)
	m.rebindLiveViewportBlocks()
	m.appendViewportOnlyLiveBlocks(preservedShellBlocks)
	m.revalidateFocusedBlock()
	recalcStarted := time.Now()
	m.recalcViewportSize() // ensure viewport uses current layout width so background blocks align
	forceCompactionFocus := transcriptReasonForcesCompactionFocus(reason)
	m.maybeFocusVisibleCompactionSummary(forceCompactionFocus)
	recalcDuration := time.Since(recalcStarted)
	m.maybeEnforceStartupDeferredTranscriptRetention()
	replaceDuration := time.Since(replaceStarted)
	m.logTranscriptRebuildTiming(reason, len(msgs), len(blocks), messagesDuration, blockBuildDuration, clearSettledDuration, replaceDuration, recalcDuration, sidebarDuration, time.Since(rebuildStarted))
}

func (m *Model) logTranscriptRebuildTiming(reason string, messageCount, blockCount int, messagesDuration, blockBuildDuration, clearSettledDuration, replaceDuration, recalcDuration, sidebarDuration, totalDuration time.Duration) {
	if strings.TrimSpace(reason) == "" || reason == transcriptRestoreReasonUnspecified {
		return
	}
	log.Debugf("tui transcript rebuild timing reason=%v messages=%v blocks=%v message_fetch_ms=%v build_blocks_ms=%v clear_settled_ms=%v replace_blocks_ms=%v recalc_viewport_ms=%v sidebar_file_edits_ms=%v total_ms=%v", reason, messageCount, blockCount, messagesDuration.Milliseconds(), blockBuildDuration.Milliseconds(), clearSettledDuration.Milliseconds(), replaceDuration.Milliseconds(), recalcDuration.Milliseconds(), sidebarDuration.Milliseconds(), totalDuration.Milliseconds())
}

// rebuildSidebarFileEditsFromMessages scans the message history and reconstructs
// sidebar changed-file statistics from persisted FileState records, falling back
// to stored diffs, apply_patch operations, and delete result text.
func (m *Model) rebuildSidebarFileEditsFromMessages(msgs []message.Message) {
	// Reset file edits for main agent (sub-agents manage their own edits live).
	m.sidebar.ClearFileEdits("main")
	// Build tool-call-id → call index from assistant messages.
	calls := make(map[string]message.ToolCall)
	for _, msg := range msgs {
		if msg.Role != "assistant" {
			continue
		}
		for _, tc := range msg.ToolCalls {
			name := tools.NormalizeName(tc.Name)
			if name != tools.NameWrite && name != tools.NameEdit && name != tools.NameApplyPatch && name != tools.NameDelete {
				continue
			}
			tc.Name = name
			calls[tc.ID] = tc
		}
	}
	// Walk tool result messages and record file edits.
	for _, msg := range msgs {
		if msg.Role != "tool" {
			continue
		}
		call, ok := calls[msg.ToolCallID]
		if !ok {
			continue
		}
		if message.ToolResultStatus(msg.ToolStatus).IsUnsuccessful() {
			if msg.FileState.HasChanges() {
				m.addSidebarFileState("main", msg.FileState)
			}
			continue
		}
		if call.Name == tools.NameDelete {
			if !m.addSidebarFileState("main", msg.FileState) {
				for _, path := range tools.ParseDeleteResult(msg.Content).Deleted {
					m.sidebar.AddFileDelete("main", path)
				}
			}
			continue
		}
		if call.Name == tools.NameApplyPatch {
			// Older results did not persist a terminal status. Require a diff for
			// those records so failed historical calls are not treated as changes.
			if msg.ToolStatus != "" || msg.ToolDiff != "" {
				m.addApplyPatchSidebarChanges("main", call.Args, msg.Content)
			}
			continue
		}
		// A checkpoint elides the stored diff of the successful siblings in the
		// failure batch it keeps in the transcript. The changed-line counts and
		// the tracked file state survive, so a mutation without a diff still
		// counts as an edit instead of dropping out of the sidebar.
		if msg.ToolDiff == "" && msg.ToolDiffAdded == 0 && msg.ToolDiffRemoved == 0 {
			m.addSidebarFileState("main", msg.FileState)
			continue
		}
		for _, path := range extractTranscriptToolPaths(call.Args) {
			m.sidebar.AddFileEdit("main", path, msg.ToolDiffAdded, msg.ToolDiffRemoved)
		}
	}
}

func extractTranscriptToolPaths(args json.RawMessage) []string {
	if path := tools.ExtractEditPathFromArgs(args); path != "" {
		return []string{path}
	}
	var parsed struct {
		Path string `json:"path"`
	}
	if json.Unmarshal(args, &parsed) == nil && parsed.Path != "" {
		return []string{parsed.Path}
	}
	return nil
}

func (m *Model) ensureViewportCallbacks() {
	if m.viewport == nil {
		return
	}
	m.viewport.SetSpillRecovery(func() []*Block {
		return m.rebuildBlocksFromAgentMessages()
	})
}

func (m *Model) rebuildBlocksFromAgentMessages() []*Block {
	if m.agent == nil {
		return nil
	}
	msgs := m.agent.GetMessages()
	blocks := m.rebuildBlocksFromMessages(msgs)
	m.setTranscriptDisplaySequences(blocks, m.focusedAgentID)
	return blocks
}

func (m *Model) loadThinkingTranslationsForTranscript() map[string]ThinkingTranslationView {
	if m == nil || m.agent == nil {
		return nil
	}
	summary := m.agent.GetSessionSummary()
	if summary == nil || strings.TrimSpace(summary.ID) == "" {
		return nil
	}
	sessionDirProvider, ok := m.agent.(interface{ SessionDir() string })
	if !ok {
		return nil
	}
	sessionDir := strings.TrimSpace(sessionDirProvider.SessionDir())
	if sessionDir == "" {
		return nil
	}
	entries, err := recovery.LoadThinkingTranslations(sessionDir)
	if err != nil {
		log.Debugf("load thinking translations failed session=%s err=%v", summary.ID, err)
		return nil
	}
	if len(entries) == 0 {
		return nil
	}
	out := make(map[string]ThinkingTranslationView, len(entries))
	for _, entry := range entries {
		translated := thinkingtranslate.ExtractTranslationEnvelope(entry.Translated)
		if strings.TrimSpace(entry.MessageID) == "" || entry.BlockIndex < 0 || translated == "" {
			continue
		}
		key := thinkingTranslationTranscriptKey(entry.MessageID, entry.BlockIndex)
		out[key] = ThinkingTranslationView{
			TargetLang:   strings.TrimSpace(entry.TargetLang),
			Content:      translated,
			OriginalHash: strings.TrimSpace(entry.OriginalHash),
		}
	}
	return out
}

func thinkingTranslationTranscriptKey(messageID string, blockIndex int) string {
	return fmt.Sprintf("%s:%d", strings.TrimSpace(messageID), blockIndex)
}

func (m *Model) rebuildBlocksFromMessages(msgs []message.Message) []*Block {
	if len(msgs) == 0 {
		return nil
	}

	m.trackJobOutputReceiptProjection(msgs)
	var nextID int
	blocks := messagesToBlocksWithThinkingTranslations(msgs, &nextID, m.loadThinkingTranslationsForTranscript())
	for _, block := range blocks {
		if block != nil {
			block.displayWorkingDir = m.workingDir
		}
	}
	m.adoptRebuiltBlockState(blocks)
	return blocks
}

// adoptRebuiltBlockState carries block IDs and per-card view state from the
// transcript currently in the viewport onto a freshly rebuilt block list built
// from the agent's messages. Cards are matched by durable identity, never by
// position: a durable compaction replaces the archived head with a single
// summary card, so every surviving row shifts and positional pairing would
// copy one card's collapse / detail / focus / timing state onto a different
// card (for example folding an Edit card that should stay expanded). Cards
// with no identity match in the previous transcript — a rewritten transcript
// or a brand-new card — keep their freshly built state and receive an unused
// ID; repeated identities (for example the same text in two transcripts) still
// pair, consumed in transcript order.
//
// Adoption is scoped to one session. A session switch leaves the outgoing
// cards in the viewport, and their content can match the incoming transcript
// exactly (the same first prompt, the same canned reply) without being the same
// card, so a rebuild that crosses a session epoch adopts nothing.
func (m *Model) adoptRebuiltBlockState(blocks []*Block) {
	oldBlocks := m.viewport.blocks
	if m.viewportBlockEpoch != m.sessionTranscriptEpoch {
		oldBlocks = nil
	}
	// A changed occurrence count means at least one duplicate row was added or
	// removed, so transcript order cannot prove which old card survived.
	unmatched := make(map[string][]*Block, len(oldBlocks))
	oldKeyCounts := make(map[string]int, len(oldBlocks))
	for _, old := range oldBlocks {
		key := rebuiltBlockIdentityKey(old)
		if key == "" {
			continue
		}
		unmatched[key] = append(unmatched[key], old)
		oldKeyCounts[key]++
	}
	newKeyCounts := make(map[string]int, len(blocks))
	for _, block := range blocks {
		if key := rebuiltBlockIdentityKey(block); key != "" {
			newKeyCounts[key]++
		}
	}
	for key, oldCount := range oldKeyCounts {
		if oldCount != newKeyCounts[key] {
			delete(unmatched, key)
		}
	}
	nextFreshID := max(m.nextBlockID, highestBlockID(oldBlocks)+1)
	for _, block := range blocks {
		if block == nil {
			continue
		}
		key := rebuiltBlockIdentityKey(block)
		if key != "" {
			if queue := unmatched[key]; len(queue) > 0 {
				old := queue[0]
				unmatched[key] = queue[1:]
				block.ID = old.ID
				preserveRebuiltBlockState(old, block)
				continue
			}
		}
		block.ID = nextFreshID
		nextFreshID++
	}
	m.nextBlockID = nextFreshID
	m.viewportBlockEpoch = m.sessionTranscriptEpoch
}

// rebuiltBlockIdentitySeed salts the content digests below. It is generated
// per process, which is enough because identities only pair blocks within a
// single live transcript.
var rebuiltBlockIdentitySeed = maphash.MakeSeed()

// rebuiltBlockIdentityDigest keeps identity keys bounded: keying on the raw
// content would copy the whole transcript on every rebuild, and a spilled card
// does not hold its content at all.
func rebuiltBlockIdentityDigest(content string) string {
	return strconv.FormatUint(maphash.String(rebuiltBlockIdentitySeed, content), 16)
}

// rebuiltBlockIdentityKey returns the durable identity a card carries across a
// transcript rebuild, or "" when the card has none and must be treated as new.
// The identity is the card's own content or tool call ID, not its message
// index: compaction shifts every surviving message index when the archived head
// is replaced by the summary, so index-based matching would mispair rows.
// Tool call IDs are unique per invocation; content keys are consumed one-to-one
// in transcript order, which keeps repeated identical rows paired in order.
// A cold card no longer holds Content, so it falls back to the identity
// captured when it was spilled.
func rebuiltBlockIdentityKey(block *Block) string {
	if block == nil {
		return ""
	}
	if block.spillCold && block.spillIdentityKey != "" {
		return block.spillIdentityKey
	}
	switch block.Type {
	case BlockToolCall:
		if block.ToolID == "" {
			return ""
		}
		return "tool\x00" + block.ToolID
	case BlockCompactionSummary:
		raw := strings.TrimSpace(block.CompactionSummaryRaw)
		if raw == "" {
			return ""
		}
		return "summary\x00" + rebuiltBlockIdentityDigest(raw)
	case BlockUser:
		if block.Content == "" {
			return ""
		}
		return "user\x00" + block.AgentID + "\x00" + rebuiltBlockIdentityDigest(block.Content)
	case BlockAssistant:
		if block.Content == "" {
			return ""
		}
		return "assistant\x00" + block.AgentID + "\x00" + rebuiltBlockIdentityDigest(block.Content)
	case BlockThinking:
		if block.Content == "" {
			return ""
		}
		return "thinking\x00" + block.AgentID + "\x00" + rebuiltBlockIdentityDigest(block.Content)
	case BlockStatus:
		if block.MailboxMessageID != "" {
			return "mailbox\x00" + block.AgentID + "\x00" + block.MailboxMessageID
		}
		if block.BackgroundObjectID != "" {
			return "background\x00" + block.AgentID + "\x00" + block.BackgroundObjectID
		}
		if block.StatusTitle == "" && block.Content == "" {
			return ""
		}
		return "status\x00" + block.AgentID + "\x00" + block.StatusTitle + "\x00" + rebuiltBlockIdentityDigest(block.Content)
	default:
		return ""
	}
}

func highestBlockID(blocks []*Block) int {
	maxID := -1
	for _, block := range blocks {
		if block != nil && block.ID > maxID {
			maxID = block.ID
		}
	}
	return maxID
}

func preserveRebuiltBlockState(src, dst *Block) {
	if src == nil || dst == nil || src.Type != dst.Type {
		return
	}
	dst.Focused = src.Focused
	switch dst.Type {
	case BlockCompactionSummary:
		if strings.TrimSpace(src.CompactionSummaryRaw) == "" || strings.TrimSpace(dst.CompactionSummaryRaw) == "" {
			return
		}
		if strings.TrimSpace(src.CompactionSummaryRaw) != strings.TrimSpace(dst.CompactionSummaryRaw) {
			return
		}
		// Compaction cards are always fully expanded; only timing is preserved.
		dst.StartedAt = src.StartedAt
		dst.SettledAt = src.SettledAt
	default:
		copyMutableBlockViewState(dst, src)
		// A rebuilt card is derived from a committed message, so it is never
		// streaming. The live card it replaces can still carry Streaming=true
		// when this rebuild captured the messages before the stream's end event
		// was processed; no stream state survives the rebuild to clear the bit,
		// so copying it would leave the card stuck mid-stream forever.
		dst.Streaming = false
	}
}

func toolResultStatusFromRestoredContent(content string) message.ToolResultStatus {
	switch message.ClassifyToolResultContent(content) {
	case message.ToolResultClassCancelled:
		return message.ToolStatusCancelled
	case message.ToolResultClassError:
		return message.ToolStatusError
	default:
		return message.ToolStatusSuccess
	}
}

func toolResultStatusFromRestoredMessage(msg message.Message) message.ToolResultStatus {
	switch strings.TrimSpace(msg.ToolStatus) {
	case string(message.ToolStatusError):
		return message.ToolStatusError
	case string(message.ToolStatusCancelled):
		return message.ToolStatusCancelled
	case string(message.ToolStatusSuccess):
		return message.ToolStatusSuccess
	default:
		return toolResultStatusFromRestoredContent(msg.Content)
	}
}

// messagesToBlocks converts a slice of conversation messages into viewport
// blocks (user, assistant, tool call/result). Updates nextID for block IDs.
func contentOrPartsText(msg message.Message) string {
	if len(msg.Parts) > 0 {
		return userBlockTextFromParts(msg.Parts, msg.Content)
	}
	return msg.Content
}

// A durable context notice is persisted wrapped so the model reads it as a
// system reminder, while the live ContextNoticeEvent carries the bare text.
// Restore strips the wrapper (message.StripSystemReminderOverlay) so the
// rebuilt card matches what was shown live. Durable background-job results
// keep the wrapper for the same reason and get the same strip when their
// cards and copy content are rebuilt.

func assistantThinkingBlocksForTranscript(msg message.Message) []message.ThinkingBlock {
	if len(msg.ThinkingBlocks) > 0 {
		return msg.ThinkingBlocks
	}
	if !msg.RawReasoningDisplayable() {
		return nil
	}
	return []message.ThinkingBlock{{Thinking: msg.ReasoningContent}}
}

type transcriptToolResult struct {
	deliveredFiles []message.DeliveredFile
	argsJSON       string
	result         string
	// payload is the tool's own output before notes; notes are the diagnostic
	// lines the runtime appended. Both are empty in transcripts written before
	// the split, where result holds the combination.
	payload        string
	notes          []string
	status         message.ToolResultStatus
	audit          *message.ToolArgsAudit
	diff           string
	duration       time.Duration
	doneReport     string
	displayArgs    func(toolName, argsJSON, result string) string
	imageParts     []BlockImagePart
	resetExecution bool
	recoveryState  string
}

func newTranscriptToolCallBlock(nextID int, tc message.ToolCall) *Block {
	argsStr := string(tc.Args)
	if argsStr == "" {
		argsStr = "{}"
	}
	toolName := tools.NormalizeName(tc.Name)
	b := &Block{
		ID:       nextID,
		Type:     BlockToolCall,
		Content:  stableToolDisplayArgs(toolName, argsStr, ""),
		RawArgs:  argsStr,
		ToolName: toolName,
		ToolID:   tc.ID,
	}
	initToolCardFoldState(b, toolName)
	applyDoneReportFromArgs(b, argsStr, "")
	return b
}

func applyDoneReportFromArgs(block *Block, argsJSON, preferred string) {
	if block == nil || toolNameKey(block.ToolName) != tools.NameDone {
		return
	}
	if strings.TrimSpace(preferred) != "" {
		block.DoneReport = preferred
		return
	}
	if parsed, err := tools.ParseDoneArgs(json.RawMessage(argsJSON)); err == nil && strings.TrimSpace(parsed.Report) != "" {
		block.DoneReport = strings.TrimSpace(parsed.Report)
	}
}

func applyStableToolResultToBlock(block *Block, result transcriptToolResult) {
	if block == nil {
		return
	}
	block.streamArgs = nil
	block.ResultContent = result.result
	block.DeliveredFiles = message.CloneDeliveredFiles(result.deliveredFiles)
	// A restored transcript carries the payload and notes separately when they
	// were recorded; older sessions only have the combined text, and the card
	// falls back to it.
	block.ResultPayload = result.payload
	block.ResultNotes = append([]string(nil), result.notes...)
	if result.argsJSON != "" {
		block.RawArgs = result.argsJSON
	}
	block.Audit = result.audit.Clone()
	if result.imageParts != nil {
		block.ImageParts = result.imageParts
	}
	applyDoneReportFromArgs(block, block.RawArgs, result.doneReport)
	if result.displayArgs != nil {
		displayArgsJSON := block.RawArgs
		// RawArgs holds the model's original request doc (captured at start or
		// restored from the session). The card body must show the arguments
		// that actually ran — after user edits, hooks, or automatic sanitizing
		// — while ignored fields are rendered as struck-through callouts from
		// Audit.IgnoredArgs. EffectiveArgsJSON is always that executed
		// document, so prefer it whenever present.
		if block.Audit != nil && strings.TrimSpace(block.Audit.EffectiveArgsJSON) != "" {
			displayArgsJSON = block.Audit.EffectiveArgsJSON
		}
		if displayArgs := result.displayArgs(block.ToolName, displayArgsJSON, block.ResultContent); displayArgs != "" {
			block.Content = displayArgs
		}
	}
	block.ResultStatus = result.status
	block.RecoveryState = result.recoveryState
	block.ResultDone = true
	if result.resetExecution {
		block.ToolExecutionState = ""
		block.ToolQueuedByExecutionEvent = false
		block.ToolProgress = nil
	}
	if result.duration > 0 {
		block.PersistedDuration = int64(result.duration)
	}
	if result.diff != "" {
		block.Diff = result.diff
	}
	applyTaskHandleFromResult(block)
}

func applyTaskHandleFromResult(block *Block) {
	if block == nil || block.ToolName != tools.NameDelegate || block.ResultStatus == message.ToolStatusError || strings.TrimSpace(block.ResultContent) == "" {
		return
	}
	if handle, _, ok := parseTaskToolHandle(block.ResultContent); ok {
		if handle.AgentID != "" {
			block.LinkedAgentID = handle.AgentID
		}
		if handle.TaskID != "" {
			block.LinkedTaskID = handle.TaskID
		}
	} else if id := parseTaskResultInstanceID(block.ResultContent); id != "" {
		block.LinkedAgentID = id
	}
}

// contextCheckpointArchiveNote replaces the checkpoint elision marker in the
// transcript. The marker is written for the model (it must know the body sits
// in the archive); printed verbatim as card body text it would surface internal
// wording in the conversation.
const contextCheckpointArchiveNote = "[result archived by context checkpoint]"

// toolResultContentForDisplay maps the checkpoint elision marker to the
// user-facing note, leaving every other result untouched.
func toolResultContentForDisplay(content string) string {
	if _, ok := message.ToolResultElidedBytes(content); !ok {
		return content
	}
	return contextCheckpointArchiveNote
}

func messagesToBlocks(msgs []message.Message, nextID *int) []*Block {
	return messagesToBlocksWithThinkingTranslations(msgs, nextID, nil)
}

const subAgentCancellationCardTitle = "AGENT CANCELLED"

func newSubAgentCancellationBlock(id, messageIndex int, msg message.Message) *Block {
	metadata := msg.SubAgentCancellation
	if metadata == nil {
		return nil
	}
	taskID := strings.TrimSpace(metadata.TaskID)
	if taskID == "" {
		taskID = "unknown task"
	}
	content := fmt.Sprintf("Task %s attempt %d was cancelled.", taskID, metadata.Attempt)
	if actor := strings.TrimSpace(metadata.Actor); actor != "" {
		content += "\nActor: " + actor
	}
	if reason := strings.TrimSpace(metadata.Reason); reason != "" {
		content += "\nReason: " + reason
	}
	if metadata.DroppedInputs > 0 {
		content += fmt.Sprintf("\nQueued inputs discarded: %d", metadata.DroppedInputs)
	}
	return &Block{
		ID:          id,
		Type:        BlockStatus,
		StatusTitle: subAgentCancellationCardTitle,
		Content:     content,
		MsgIndex:    messageIndex,
		AgentID:     metadata.AgentID,
	}
}

func messagesToBlocksWithThinkingTranslations(msgs []message.Message, nextID *int, translations map[string]ThinkingTranslationView) []*Block {
	blocks := make([]*Block, 0, len(msgs))
	toolIDToBlock := make(map[string]*Block)
	consumedJobResults := consumedBackgroundResultMessageIDs(msgs)

	for msgIdx, msg := range msgs {
		if msg.Kind == message.KindQuestionState || msg.Kind == message.KindLSPReview || msg.Kind == message.KindDirectoryInstructions || msg.Kind == message.KindSkillDiscovery {
			continue
		}
		if block := questionTranscriptBlock(msg, *nextID); block != nil {
			block.MsgIndex = msgIdx
			*nextID++
			blocks = append(blocks, block)
			continue
		}
		switch msg.Role {
		case "user":
			if msg.Kind == message.KindBackgroundResult {
				if msg.Mailbox != nil {
					if _, consumed := consumedJobResults[strings.TrimSpace(msg.Mailbox.MessageID)]; consumed {
						continue
					}
				}
				// The durable row keeps the <system-reminder> wrapper for the
				// model; the rebuilt card and its copy content show the bare
				// result text.
				raw := message.StripSystemReminderOverlay(msg.Content)
				formatted := formatBackgroundResultCard(raw)
				backgroundID := formatted.headlineID
				mailboxMessageID := ""
				if msg.Mailbox != nil {
					mailboxMessageID = strings.TrimSpace(msg.Mailbox.MessageID)
					if mailboxMessageID != "" {
						// Same key the live event path applies: the durable row
						// identity, so rebuild adoption and re-delivery match
						// even when a later process reuses the per-process
						// job-N id for a different job.
						backgroundID = mailboxMessageID
					}
				}
				block := &Block{
					ID:                 *nextID,
					Type:               BlockStatus,
					StatusTitle:        backgroundResultCardTitle,
					BackgroundObjectID: backgroundID,
					MailboxMessageID:   mailboxMessageID,
					MsgIndex:           msgIdx,
					Collapsed:          true,
				}
				block.applyBackgroundResultContent(formatted, raw)
				blocks = append(blocks, block)
				*nextID++
				continue
			}
			if msg.Kind == message.KindSubAgentMailbox && msg.Mailbox != nil {
				block := newSubAgentMailboxBlock(*nextID, msg.Mailbox.Kind, msg.Mailbox.Subtype, msg.Mailbox.AgentID, msg.Mailbox.TaskID, msg.Content, "")
				block.MailboxMessageID = strings.TrimSpace(msg.Mailbox.MessageID)
				block.MsgIndex = msgIdx
				*nextID++
				blocks = append(blocks, block)
				continue
			}
			if msg.Kind == message.KindSubAgentCancellation {
				if block := newSubAgentCancellationBlock(*nextID, msgIdx, msg); block != nil {
					*nextID++
					blocks = append(blocks, block)
				}
				continue
			}
			if msg.Kind == message.KindLoopNotice {
				raw := contentOrPartsText(msg)
				title, body := "", raw
				if t, b, ok := strings.Cut(raw, "\n"); ok {
					title = strings.TrimSpace(t)
					body = strings.TrimSpace(b)
				}
				blocks = append(blocks, &Block{
					ID:          *nextID,
					Type:        BlockStatus,
					StatusTitle: title,
					Content:     body,
					MsgIndex:    msgIdx,
					Collapsed:   true,
				})
				*nextID++
				continue
			}
			// A durable stream-continuation message is rendered as a status card
			// with the same chrome the live StreamContinueEvent uses, so a
			// restored session shows the card exactly as it appeared live.
			if msg.Kind == message.KindStreamContinue {
				blocks = append(blocks, &Block{
					ID:          *nextID,
					Type:        BlockStatus,
					StatusTitle: streamContinueCardTitle,
					Content:     msg.Content,
					MsgIndex:    msgIdx,
					Collapsed:   true,
				})
				*nextID++
				continue
			}
			// A durable context-pressure notice rebuilds the same card the
			// live ContextNoticeEvent appended, so a restored session shows
			// the notice exactly as it appeared when it dispatched.
			if msg.Kind == message.KindLSPFollowup {
				blocks = append(blocks, &Block{
					ID:          *nextID,
					Type:        BlockStatus,
					StatusTitle: lspFollowupCardTitle,
					Content:     message.StripSystemReminderOverlay(contentOrPartsText(msg)),
					MsgIndex:    msgIdx,
					Collapsed:   true,
				})
				*nextID++
				continue
			}
			if msg.Kind == message.KindContextNotice {
				blocks = append(blocks, &Block{
					ID:          *nextID,
					Type:        BlockStatus,
					StatusTitle: contextNoticeTitle(msg.NoticeLevel),
					Content:     message.StripSystemReminderOverlay(contentOrPartsText(msg)),
					MsgIndex:    msgIdx,
					NoticeLevel: msg.NoticeLevel,
					Collapsed:   true,
				})
				*nextID++
				continue
			}
			if msg.Kind == message.KindProgressNotice {
				blocks = append(blocks, newProgressNoticeBlock(*nextID, msgIdx, contentOrPartsText(msg)))
				*nextID++
				continue
			}
			var userBlock *Block
			imgCount := 0
			for _, p := range msg.Parts {
				if p.Type == "image" {
					imgCount++
				}
			}
			content := userBlockTextFromParts(msg.Parts, msg.Content)
			if imgCount == 0 {
				parseContent := msg.Content
				if strings.TrimSpace(parseContent) == "" {
					parseContent = content
				}
				if ul, cmd, out, failed, ok := convformat.TryParseUserShellPersistedMessage(parseContent); ok {
					userBlock = &Block{
						ID:                    *nextID,
						Type:                  BlockUser,
						Content:               ul,
						Collapsed:             true,
						UserLocalShell:        true,
						UserLocalShellCmd:     cmd,
						UserLocalShellPending: false,
						UserLocalShellResult:  out,
						UserLocalShellFailed:  failed,
						MsgIndex:              msgIdx,
					}
				}
			}
			if userBlock == nil {
				if msg.IsCompactionSummary {
					userBlock = &Block{
						ID:                    *nextID,
						Type:                  BlockCompactionSummary,
						CompactionSummaryRaw:  content,
						DeliveredFiles:        message.CloneDeliveredFiles(msg.CompactionDeliveredFiles),
						CompactionSummaryMode: strings.TrimSpace(msg.CompactionSummaryMode),
						CompactionManual:      msg.CompactionManual,
						Content:               content,
						MsgIndex:              -1,
					}
				} else {
					userBlock = &Block{
						ID:             *nextID,
						Type:           BlockUser,
						Content:        content,
						FileRefs:       fileRefsFromParts(msg.Parts),
						ImageCount:     imgCount,
						ImageParts:     imagePartsFromContentParts(msg.Parts),
						PDFNames:       pdfNamesFromContentParts(msg.Parts),
						MsgIndex:       msgIdx,
						InputRequestID: msg.InputRequestID,
					}
				}
			}
			blocks = append(blocks, userBlock)
			*nextID++
		case "assistant":
			// Emit each thinking block as an independent BlockThinking so they
			// can be focused / copied individually.
			for blockIndex, tb := range assistantThinkingBlocksForTranscript(msg) {
				thinking := strings.TrimSpace(tb.Thinking)
				// A part that is only a generated section heading carries no
				// reasoning to show, so skip it instead of materializing an empty
				// THINKING card.
				if thinking != "" && !thinkingContentIsPlaceholder(tb.Thinking) {
					block := &Block{
						ID:                 *nextID,
						Type:               BlockThinking,
						Content:            tb.Thinking,
						MsgIndex:           msgIdx,
						ThinkingBlockIndex: blockIndex,
					}
					if len(translations) > 0 {
						messageID := fmt.Sprintf("msgidx:%d", msgIdx)
						if view, ok := translations[thinkingTranslationTranscriptKey(messageID, blockIndex)]; ok && strings.TrimSpace(view.Content) != "" {
							if view.OriginalHash == "" || view.OriginalHash == recovery.ThinkingTranslationOriginalHash(tb.Thinking) {
								block.ThinkingTranslations = make([]ThinkingTranslationView, blockIndex+1)
								block.ThinkingTranslations[blockIndex] = view
							}
						}
					}
					blocks = append(blocks, block)
					*nextID++
				}
			}
			// Emit assistant body (text) as a separate block.
			if assistantContentHasVisibleText(msg.Content) {
				blocks = append(blocks, &Block{
					ID:              *nextID,
					Type:            BlockAssistant,
					Content:         msg.Content,
					FileLinkBaseDir: msg.FileLinkBaseDir,
					MsgIndex:        msgIdx,
				})
				*nextID++
			}
			for _, display := range tools.NativeToolDisplays(msg.NativeTools) {
				if _, exists := toolIDToBlock[display.ID]; exists {
					continue
				}
				b := newTranscriptToolCallBlock(*nextID, message.ToolCall{ID: display.ID, Name: display.Name, Args: json.RawMessage(display.Args)})
				b.MsgIndex = msgIdx
				applyStableToolResultToBlock(b, transcriptToolResult{result: display.Result, payload: display.Result, imageParts: imagePartsFromContentParts(display.Parts), status: message.ToolResultStatus(display.Status), displayArgs: stableToolDisplayArgs, resetExecution: true})
				blocks = append(blocks, b)
				toolIDToBlock[display.ID] = b
				*nextID++
			}
			for _, tc := range msg.ToolCalls {
				b := newTranscriptToolCallBlock(*nextID, tc)
				b.MsgIndex = msgIdx
				blocks = append(blocks, b)
				toolIDToBlock[tc.ID] = b
				*nextID++
			}
		case "tool":
			if b, ok := toolIDToBlock[msg.ToolCallID]; ok {
				applyStableToolResultToBlock(b, transcriptToolResult{
					result:         toolResultContentForDisplay(msg.Content),
					payload:        msg.ToolPayload,
					notes:          msg.ToolNotes,
					deliveredFiles: msg.DeliveredFiles,
					imageParts:     imagePartsFromContentParts(msg.Parts),
					status:         toolResultStatusFromRestoredMessage(msg),
					audit:          msg.Audit,
					diff:           msg.ToolDiff,
					duration:       time.Duration(msg.ToolDurationMs) * time.Millisecond,
					displayArgs:    stableToolDisplayArgs,
					resetExecution: true,
					recoveryState:  msg.ToolRecoveryState,
				})
			}
		}
	}
	return blocks
}

type jobOutputReceiptIdentity struct {
	jobID   string
	taskID  string
	attempt uint64
}

func jobOutputReceiptIdentityFromReceipt(receipt *message.JobOutputReceipt) (jobOutputReceiptIdentity, bool) {
	if receipt == nil {
		return jobOutputReceiptIdentity{}, false
	}
	key := jobOutputReceiptIdentity{
		jobID:   strings.TrimSpace(receipt.JobID),
		taskID:  strings.TrimSpace(receipt.TaskID),
		attempt: receipt.Attempt,
	}
	if key.jobID == "" || (key.taskID == "" && key.attempt != 0) || (key.taskID != "" && key.attempt == 0) {
		return jobOutputReceiptIdentity{}, false
	}
	return key, true
}

func jobOutputReceiptIdentityFromMessage(msg message.Message) (jobOutputReceiptIdentity, bool) {
	if msg.Role != message.RoleTool || msg.ToolStatus != string(message.ToolStatusSuccess) ||
		msg.ToolRecoveryState != "" || strings.TrimSpace(msg.ToolCallID) == "" {
		return jobOutputReceiptIdentity{}, false
	}
	return jobOutputReceiptIdentityFromReceipt(msg.JobOutputReceipt)
}

func backgroundResultReceiptIdentity(msg message.Message) (jobOutputReceiptIdentity, bool) {
	if msg.Kind != message.KindBackgroundResult || msg.Mailbox == nil {
		return jobOutputReceiptIdentity{}, false
	}
	messageID := strings.TrimSpace(msg.Mailbox.MessageID)
	jobID := ""
	if id, ok := strings.CutPrefix(messageID, tools.JobResultMessageIDPrefix); ok {
		jobID = strings.TrimSpace(id)
	}
	if jobID == "" {
		jobID = parseBackgroundResult(message.StripSystemReminderOverlay(msg.Content)).id
	}
	key := jobOutputReceiptIdentity{jobID: jobID}
	if msg.Mailbox.SourceTaskID != "" || msg.Mailbox.SourceAttempt != 0 {
		key.taskID = strings.TrimSpace(msg.Mailbox.SourceTaskID)
		key.attempt = msg.Mailbox.SourceAttempt
	} else if msg.Mailbox.TaskID != "" {
		key.taskID = strings.TrimSpace(msg.Mailbox.TaskID)
		key.attempt = msg.Mailbox.TargetAttempt
	}
	if key.jobID == "" || (key.taskID == "" && key.attempt != 0) || (key.taskID != "" && key.attempt == 0) {
		return jobOutputReceiptIdentity{}, false
	}
	return key, true
}

func (m *Model) resetJobOutputReceiptProjection() {
	m.jobOutputReceipts = nil
	m.backgroundResultMessages = nil
}

func (m *Model) trackJobOutputReceiptProjection(msgs []message.Message) {
	if m == nil {
		return
	}
	for _, msg := range msgs {
		if key, ok := jobOutputReceiptIdentityFromMessage(msg); ok {
			if m.jobOutputReceipts == nil {
				m.jobOutputReceipts = make(map[jobOutputReceiptIdentity]struct{})
			}
			m.jobOutputReceipts[key] = struct{}{}
		}
	}
	for _, msg := range msgs {
		key, ok := backgroundResultReceiptIdentity(msg)
		if !ok || strings.TrimSpace(msg.Mailbox.MessageID) == "" {
			continue
		}
		if _, consumed := m.jobOutputReceipts[key]; consumed {
			continue
		}
		if m.backgroundResultMessages == nil {
			m.backgroundResultMessages = make(map[jobOutputReceiptIdentity]string)
		}
		m.backgroundResultMessages[key] = strings.TrimSpace(msg.Mailbox.MessageID)
	}
}

func (m *Model) noteJobOutputReceipt(receipt *message.JobOutputReceipt) {
	if m == nil {
		return
	}
	key, ok := jobOutputReceiptIdentityFromReceipt(receipt)
	if !ok {
		return
	}
	if m.jobOutputReceipts == nil {
		m.jobOutputReceipts = make(map[jobOutputReceiptIdentity]struct{})
	}
	m.jobOutputReceipts[key] = struct{}{}
	if messageID := m.backgroundResultMessages[key]; messageID != "" {
		m.removeBackgroundResultCardByMessageID(messageID)
		delete(m.backgroundResultMessages, key)
	}
}

func (m *Model) removeBackgroundResultCardByMessageID(messageID string) {
	messageID = strings.TrimSpace(messageID)
	if m == nil || m.viewport == nil || messageID == "" {
		return
	}
	var target *Block
	for _, block := range m.viewport.blocks {
		if block != nil && block.Type == BlockStatus && block.StatusTitle == backgroundResultCardTitle &&
			strings.TrimSpace(block.MailboxMessageID) == messageID {
			target = block
			break
		}
	}
	if target == nil {
		target, _ = m.findDeferredBlock(func(block *Block) bool {
			return block.Type == BlockStatus && block.StatusTitle == backgroundResultCardTitle &&
				strings.TrimSpace(block.MailboxMessageID) == messageID
		})
	}
	if target == nil {
		return
	}
	m.removeViewportBlockByID(target.ID)
	m.recalcViewportSize()
	m.invalidateDrawCaches()
}

func consumedBackgroundResultMessageIDs(msgs []message.Message) map[string]struct{} {
	consumed := make(map[string]struct{})
	receipts := make(map[jobOutputReceiptIdentity]struct{})
	for _, msg := range msgs {
		receipt, ok := jobOutputReceiptIdentityFromMessage(msg)
		if !ok {
			continue
		}
		receipts[receipt] = struct{}{}
	}
	if len(receipts) == 0 {
		return consumed
	}
	for _, msg := range msgs {
		key, ok := backgroundResultReceiptIdentity(msg)
		if !ok || strings.TrimSpace(msg.Mailbox.MessageID) == "" {
			continue
		}
		if _, ok := receipts[key]; ok {
			consumed[strings.TrimSpace(msg.Mailbox.MessageID)] = struct{}{}
		}
	}
	return consumed
}

// parseTaskResultInstanceID extracts the SubAgent instance ID from the Task
// tool result string, e.g. "SubAgent reviewer-4 created and started ...".
// Returns empty string if not found.
func parseTaskResultInstanceID(result string) string {
	var handle struct {
		AgentID string `json:"agent_id"`
	}
	if json.Unmarshal([]byte(result), &handle) == nil && strings.TrimSpace(handle.AgentID) != "" {
		return strings.TrimSpace(handle.AgentID)
	}
	const prefix = "SubAgent "
	if !strings.HasPrefix(result, prefix) {
		return ""
	}
	rest := result[len(prefix):]
	end := strings.IndexAny(rest, " \t\n")
	if end < 0 {
		end = len(rest)
	}
	id := strings.TrimSpace(rest[:end])
	// Accept any ID that contains a dash followed by digits (e.g. "reviewer-4").
	if id == "" {
		return ""
	}
	dashIdx := strings.LastIndex(id, "-")
	if dashIdx < 0 || dashIdx == len(id)-1 {
		return ""
	}
	suffix := id[dashIdx+1:]
	for _, c := range suffix {
		if c < '0' || c > '9' {
			return ""
		}
	}
	return id
}

// filterBlocksByAgent returns the subset of blocks visible for the given agent.
// If agentID is empty, all blocks are returned (show-all mode). If agentID is
// "main", only main-agent blocks are shown (empty AgentID, or "main" from
// runtime events that carry identity.MainAgentID): main view does not mix in
// subagent blocks. Otherwise only blocks whose AgentID matches are included.
func filterBlocksByAgent(blocks []*Block, agentID string) []*Block {
	if agentID == "" {
		return blocks
	}
	filtered := make([]*Block, 0, len(blocks))
	for _, b := range blocks {
		if agentID == "main" {
			if b.AgentID == "" || b.AgentID == "main" {
				filtered = append(filtered, b)
			}
		} else if b.AgentID == agentID {
			filtered = append(filtered, b)
		}
	}
	return filtered
}
