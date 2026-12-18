package agent

import (
	"maps"
	"strings"

	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"

	"github.com/keakon/chord/internal/ctxmgr"
)

// The full policy lives in the stable system prompt's "LSP diagnostic
// follow-up" section (takePendingLSPDiagnosticOverlay only fires when that
// section is injected), so this one-shot reminder just points back at it.
const pendingLSPDiagnosticOverlayText = "LSP diagnostics changed after one or more recent file-editing tool calls. Review the affected tool results' LSPReviews and apply the LSP diagnostic follow-up rules from the system prompt."

// buildTurnOverlayMessages assembles meta user messages appended after the real
// user turn by callLLM. SubAgent mailbox messages are also appended to ctxMgr
// and persisted because they are real owner-visible model input. Other runtime
// hints remain request-scoped overlays.

// appendMailboxMessageToContext persists one pending mailbox message to the
// durable conversation and reports the request overlay carrying it. It is the
// shared body of the initial-request path (buildTurnOverlayMessages) and the
// request-boundary path (injectPendingMailboxMessagesForRequest) so both attach
// the same durable text for the same mailbox row.
//
// The second return value reports whether the caller must carry the message in
// this request: a background result whose backing row is already durable is
// skipped entirely, while a duplicate SubAgent mailbox notice is still
// returned and left for the request assembler to dedupe against the messages
// slice (see applyTurnOverlayMessages), mirroring the historical behavior.
func (a *MainAgent) appendMailboxMessageToContext(mailbox *SubAgentMailboxMessage, durableMailboxIDs map[string]struct{}) (message.Message, bool) {
	if mailbox == nil {
		return message.Message{}, false
	}
	if mailbox.Kind == SubAgentMailboxKindBackgroundResult {
		content := strings.TrimSpace(mailbox.Summary)
		if content == "" {
			return message.Message{}, false
		}
		// Wrapped like every other harness injection: the durable row is a
		// bare runtime fact, not user speech, and the trust prompt only
		// recognizes the <system-reminder> marker.
		msg := message.Message{
			Role:    message.RoleUser,
			Kind:    message.KindBackgroundResult,
			Content: message.SystemReminderOverlayText(content),
			Mailbox: mailboxMetadata(mailbox),
		}
		id := strings.TrimSpace(mailbox.MessageID)
		if id != "" && mapContains(durableMailboxIDs, id) {
			return message.Message{}, false
		}
		messageIndex := a.ctxMgr.MessageCount()
		a.ctxMgr.Append(msg)
		a.persistAsyncAfter(identity.MainAgentID, msg, func(err error) {
			if err != nil {
				a.noteOverlayAppendPersistFailure(msg, identity.MainAgentID, messageIndex)
				a.notePersistenceFailure(err)
				return
			}
			a.emitToTUI(BackgroundResultAppendedEvent{Message: msg, TargetAgentID: identity.MainAgentID, MessageIndex: messageIndex})
		})
		if id != "" {
			if durableMailboxIDs == nil {
				durableMailboxIDs = make(map[string]struct{})
			}
			durableMailboxIDs[id] = struct{}{}
		}
		return msg, true
	}
	content := strings.TrimSpace(a.formatMainSubAgentMailbox(mailbox))
	if content == "" {
		return message.Message{}, false
	}
	msg := subAgentMailboxConversationMessage(mailbox, message.SystemReminderOverlayText(content))
	if id := strings.TrimSpace(mailbox.MessageID); id == "" || !mapContains(durableMailboxIDs, id) {
		messageIndex := a.ctxMgr.MessageCount()
		a.ctxMgr.Append(msg)
		a.persistAsyncAfter(identity.MainAgentID, msg, func(err error) {
			if err != nil {
				a.noteOverlayAppendPersistFailure(msg, identity.MainAgentID, messageIndex)
				a.notePersistenceFailure(err)
				return
			}
			a.emitToTUI(MailboxTranscriptAppendedEvent{Message: msg, TargetAgentID: identity.MainAgentID, MessageIndex: messageIndex})
		})
		if id != "" {
			if durableMailboxIDs == nil {
				durableMailboxIDs = make(map[string]struct{})
			}
			durableMailboxIDs[id] = struct{}{}
		}
	}
	return msg, true
}

func (a *MainAgent) buildTurnOverlayMessagesWithArtifactRefs() ([]message.Message, []tools.ArtifactRef) {
	// Drop notices staged by a previous request that never reached dispatch;
	// this assembly stages a fresh set.
	a.resetContextNotices()
	var overlays []message.Message
	var artifactRefs []tools.ArtifactRef

	// Take the pending mailbox batch up front: together with the mailbox
	// messages already durable in the conversation it defines which mailbox
	// messages this request carries, and the coordination snapshot must not
	// repeat a terminal completion that one of them already expresses.
	//
	// The durable half reads the whole conversation, but only msg.Mailbox of
	// each row, so it scans the manager under its read lock instead of paying
	// for a full-history Snapshot copy. Nothing below reads it unless this
	// session has SubAgents, so a session without them must not pay for it on
	// every request.
	pendingMailboxes := a.takePendingSubAgentMailboxes()
	var durableMailboxIDs map[string]struct{}
	if len(pendingMailboxes) > 0 || a.hasCoordinationTaskRecords() {
		durableMailboxIDs = a.conversationMailboxIDsFromContext()
	}

	// Stall markers feed both the relevance filter and the rendered stall lines
	// of the coordination snapshot, so they are refreshed here at the
	// request-dispatch boundary rather than inside
	// buildCoordinationSnapshotOverlay, keeping that formatter free of state
	// writes. Because this refresh always precedes the snapshot, the stored
	// SuspectedStallReason stays a live decision input for it.
	a.updateSubAgentStallMarkers()

	block, snapshotRefs := a.buildCoordinationSnapshotOverlayForRequestWithArtifactRefs(requestInjectedMailboxIDs(durableMailboxIDs, pendingMailboxes))
	if block = strings.TrimSpace(block); block != "" {
		artifactRefs = append(artifactRefs, snapshotRefs...)
		overlay := message.Message{
			Role:    "user",
			Kind:    message.KindTurnOverlay,
			Content: message.SystemReminderOverlayText(block),
		}
		if len(snapshotRefs) > 0 {
			if raw, err := jsonx.Marshal(snapshotRefs); err == nil {
				overlay.RequestArtifactRefs = raw
			}
		}
		overlays = append(overlays, overlay)
	}
	if block := a.buildWorkflowProgressOverlay(); block != "" {
		overlays = append(overlays, message.Message{
			Role:    "user",
			Kind:    message.KindTurnOverlay,
			Content: message.SystemReminderOverlayText(block),
		})
	}

	if len(pendingMailboxes) > 0 {
		for _, mailbox := range pendingMailboxes {
			msg, ok := a.appendMailboxMessageToContext(mailbox, durableMailboxIDs)
			if !ok {
				continue
			}
			overlays = append(overlays, msg)
		}
	}

	// Model-driven checkpoint outcome (skip/failure/cancel): request-scoped
	// overlay so the model learns why the checkpoint did not apply without the
	// reason becoming a durable user message that a later compaction could
	// misread as the latest request.
	if notice := strings.TrimSpace(a.pendingModelDrivenNotice); notice != "" {
		a.pendingModelDrivenNotice = ""
		overlays = append(overlays, message.Message{
			Role:    "user",
			Kind:    message.KindTurnOverlay,
			Content: message.SystemReminderOverlayText(notice),
		})
	}
	if a.stageCompletionCandidatePending && !a.stageCompletionCandidatePromptDelivered {
		a.stageCompletionCandidatePromptDelivered = true
		reminder := a.stageCompletionCandidateReminder()
		overlays = append(overlays, message.Message{Role: "user", Kind: message.KindTurnOverlay, Content: message.SystemReminderOverlayText(reminder)})
	}

	// Attach each undelivered threshold once. Grace and compaction startup
	// share the upper slot. Dispatch confirms the claims and persists matching
	// notice messages; cancellation before dispatch leaves them available.
	// The manual /compact imperative is the ladder's top level, so it attaches
	// first; stageContextNotice already cleared the lower pending texts when
	// it staged the manual level.
	if manual := strings.TrimSpace(a.takePendingContextNoticeText(contextNoticeManual)); manual != "" {
		a.noteCompactionManualAttached()
		a.stashContextNotice(contextNoticeManual, manual)
		overlays = append(overlays, message.Message{
			Role:        "user",
			Kind:        message.KindTurnOverlay,
			Content:     message.SystemReminderOverlayText(manual),
			NoticeLevel: contextNoticeManual,
		})
	}
	if reminder := strings.TrimSpace(a.takePendingContextNoticeText(contextNoticePressure)); reminder != "" {
		a.noteContextPressureReminderAttached()
		a.stashContextNotice(contextNoticePressure, reminder)
		overlays = append(overlays, message.Message{
			Role:        "user",
			Kind:        message.KindTurnOverlay,
			Content:     message.SystemReminderOverlayText(reminder),
			NoticeLevel: contextNoticePressure,
		})
	}
	if imminent := strings.TrimSpace(a.takePendingContextNoticeText(contextNoticeImminent)); imminent != "" {
		a.noteCompactionImminentAttached()
		a.stashContextNotice(contextNoticeImminent, imminent)
		overlays = append(overlays, message.Message{
			Role:        "user",
			Kind:        message.KindTurnOverlay,
			Content:     message.SystemReminderOverlayText(imminent),
			NoticeLevel: contextNoticeImminent,
		})
	}
	if warning := strings.TrimSpace(a.takePendingContextNoticeText(contextNoticeWarning)); warning != "" {
		a.noteCompactionWarningAttached()
		a.stashContextNotice(contextNoticeWarning, warning)
		overlays = append(overlays, message.Message{
			Role:        "user",
			Kind:        message.KindTurnOverlay,
			Content:     message.SystemReminderOverlayText(warning),
			NoticeLevel: contextNoticeWarning,
		})
	}

	if block := strings.TrimSpace(a.takePendingLoopContinuationPromptBlock()); block != "" {
		overlays = append(overlays, message.Message{
			Role:    "user",
			Kind:    message.KindTurnOverlay,
			Content: message.SystemReminderOverlayText(block),
		})
	}

	if followup, ok := a.buildLSPFollowupOverlay(); ok {
		overlays = append(overlays, followup)
	}
	if reminder, ok := a.buildProgressNoticeOverlay(); ok {
		overlays = append(overlays, reminder)
	}

	if block := strings.TrimSpace(a.takePendingLSPDiagnosticOverlay()); block != "" {
		overlays = append(overlays, message.Message{
			Role:    "user",
			Kind:    message.KindTurnOverlay,
			Content: message.SystemReminderOverlayText(block),
		})
	}

	// Recovery prompt from length-recovery auto compaction: it is request-scoped
	// overlay that should not persist to durable context.
	if recoveryPrompt := a.takePendingRecoveryPrompt(); recoveryPrompt != "" {
		overlays = append(overlays, message.Message{
			Role:    "user",
			Kind:    message.KindTurnOverlay,
			Content: message.SystemReminderOverlayText(recoveryPrompt),
		})
	}

	// Auto-continue prompt from usage-driven / oversize-driven compaction: keep it
	// request-scoped so the durable session history remains a clean compressed
	// summary, while the next turn explicitly resumes the task. The continue and
	// replay notes share one reminder because they always describe the same
	// compaction event.
	autoContinueParts := make([]string, 0, 2)
	if block := strings.TrimSpace(a.pendingAutoContinuePrompt); block != "" {
		autoContinueParts = append(autoContinueParts, block)
		a.pendingAutoContinuePrompt = ""
	}
	if block := strings.TrimSpace(a.pendingAutoContinueReplayPrompt); block != "" {
		autoContinueParts = append(autoContinueParts, block)
		a.pendingAutoContinueReplayPrompt = ""
	}
	if len(autoContinueParts) > 0 {
		overlays = append(overlays, message.Message{
			Role:    "user",
			Kind:    message.KindTurnOverlay,
			Content: message.SystemReminderOverlayText(strings.Join(autoContinueParts, "\n")),
		})
	}

	return overlays, tools.NormalizeArtifactRefs(artifactRefs)
}

// takePendingRecoveryPrompt consumes the pending recovery prompt (one-shot).
// Returns the pending prompt if any, or empty string if none.
func (a *MainAgent) takePendingRecoveryPrompt() string {
	if a.pendingRecoveryPrompt == "" {
		return ""
	}
	prompt := a.pendingRecoveryPrompt
	a.pendingRecoveryPrompt = ""
	return prompt
}

// takePendingLSPDiagnosticOverlay consumes the pending LSP diagnostic overlay
// (one-shot). Returns the pending overlay if any, or empty string if none.
func (a *MainAgent) takePendingLSPDiagnosticOverlay() string {
	if a.pendingLSPDiagnosticOverlay == "" {
		return ""
	}
	if !a.shouldInjectLSPDiagnosticPrompt() {
		a.pendingLSPDiagnosticOverlay = ""
		return ""
	}
	prompt := a.pendingLSPDiagnosticOverlay
	a.pendingLSPDiagnosticOverlay = ""
	return prompt
}

// queueLSPDiagnosticOverlayFromContext arms the one-shot LSP overlay when an
// edit-like result carries diagnostics that differ from the newest ones already
// recorded for the same path. The history lookup goes through ScanBackward, so
// no Snapshot copy is made per tool result.
func (a *MainAgent) queueLSPDiagnosticOverlayFromContext(payload *ToolResultPayload) {
	if a == nil || a.ctxMgr == nil {
		return
	}
	if lspDiagnosticOverlayDue(payload, func(path string) ([]message.LSPReview, bool) {
		return latestLSPReviewsFromContext(a.ctxMgr, path)
	}) {
		a.pendingLSPDiagnosticOverlay = pendingLSPDiagnosticOverlayText
	}
}

// lspDiagnosticOverlayDue is the overlay gate, separated from where the
// previous reviews come from so it can be exercised without a live agent.
// latest reports the newest recorded reviews for a path, and whether any exist.
func lspDiagnosticOverlayDue(payload *ToolResultPayload, latest func(path string) ([]message.LSPReview, bool)) bool {
	if payload == nil || latest == nil {
		return false
	}
	if payload.Name != tools.NameEdit && payload.Name != tools.NameApplyPatch && payload.Name != tools.NameWrite {
		return false
	}
	if len(payload.LSPReviews) == 0 || !hasNonZeroLSPReviews(payload.LSPReviews) {
		return false
	}
	path := reviewedToolPayloadPath(payload)
	if path == "" {
		return false
	}
	prev, ok := latest(path)
	if !ok {
		return true
	}
	return !sameLSPReviews(prev, payload.LSPReviews)
}

func reviewedToolPayloadPath(payload *ToolResultPayload) string {
	if payload == nil {
		return ""
	}
	if payload.FileState != nil && len(payload.FileState.Writes) > 0 {
		return payload.FileState.Writes[0].Path
	}
	return extractHookFilePath([]byte(payload.ArgsJSON))
}

// latestLSPReviewsFromContext scans the manager backward under its read lock
// for the newest LSP review of path, avoiding a full Snapshot copy per
// edit-like tool result.
func latestLSPReviewsFromContext(mgr *ctxmgr.Manager, path string) ([]message.LSPReview, bool) {
	if mgr == nil || path == "" {
		return nil, false
	}
	var (
		out []message.LSPReview
		ok  bool
	)
	mgr.ScanBackward(func(msg *message.Message) bool {
		if len(msg.LSPReviews) == 0 || reviewedToolMessagePath(*msg) != path {
			return false
		}
		out = append([]message.LSPReview(nil), msg.LSPReviews...)
		ok = true
		return true
	})
	return out, ok
}

func reviewedToolMessagePath(msg message.Message) string {
	if msg.FileState != nil && len(msg.FileState.Writes) > 0 {
		return msg.FileState.Writes[0].Path
	}
	return ""
}

func hasNonZeroLSPReviews(reviews []message.LSPReview) bool {
	for _, review := range reviews {
		if review.Errors > 0 || review.Warnings > 0 {
			return true
		}
	}
	return false
}

func sameLSPReviews(a, b []message.LSPReview) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// injectTurnOverlays appends transient turn overlays after the conversation
// tail. Durable mailbox messages do not use this path. Returns a new slice when
// overlays are injected, otherwise the original slice unchanged.
//
// The tail is the only cache-safe position for request-scoped content: these
// overlays vanish (or change) on the next request, so placing them anywhere
// earlier would change the prompt prefix at that point and invalidate every
// downstream prompt-cache breakpoint. Appending also puts the runtime hint
// closest to the work it applies to, and never separates an assistant tool_use
// from its tool_result.
func injectTurnOverlays(messages []message.Message, overlays []message.Message) []message.Message {
	if len(overlays) == 0 {
		return messages
	}
	out := make([]message.Message, 0, len(messages)+len(overlays))
	out = append(out, messages...)
	out = append(out, overlays...)
	return out
}

// applyTurnOverlayMessages appends durable mailbox overlays in their persisted
// conversation position, then appends the transient overlays after them. The
// second return value is the number of transient messages appended at the tail;
// callers use it to keep the newest prompt-cache breakpoint on the last durable
// message.
func applyTurnOverlayMessages(messages, overlays []message.Message) ([]message.Message, int) {
	transient := make([]message.Message, 0, len(overlays))
	for _, overlay := range overlays {
		if overlay.Kind == message.KindSubAgentMailbox {
			messageID := ""
			if overlay.Mailbox != nil {
				messageID = overlay.Mailbox.MessageID
			}
			if !containsSubAgentMailboxMessage(messages, messageID) {
				messages = append(messages, overlay)
			}
			continue
		}
		transient = append(transient, overlay)
	}
	return injectTurnOverlays(messages, transient), len(transient)
}

func containsSubAgentMailboxMessage(messages []message.Message, messageID string) bool {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return false
	}
	for _, msg := range messages {
		if msg.Kind == message.KindSubAgentMailbox && msg.Mailbox != nil && strings.TrimSpace(msg.Mailbox.MessageID) == messageID {
			return true
		}
	}
	return false
}

func containsBackgroundResultMessage(messages []message.Message, messageID string) bool {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return false
	}
	for _, msg := range messages {
		if msg.Kind == message.KindBackgroundResult && msg.Mailbox != nil && strings.TrimSpace(msg.Mailbox.MessageID) == messageID {
			return true
		}
	}
	return false
}

// injectPendingMailboxMessagesForRequest attaches mailbox arrivals to a retry
// round or fallback request, mirroring the queued-user-message guarantee: any
// mailbox row waiting in the inbox when the next model request dispatches rides
// that request. It runs on the event loop at the LLM request boundary, after the
// queued user messages were merged, so the durable order stays user input then
// mailbox, and the request order matches it by inserting before the transient
// tail overlays.
//
// Only durable mailbox rows are injected here. Transient turn overlays
// (coordination snapshot, pressure reminders) were already assembled for the
// initial attempt and stay at the tail; rebuilding them per retry would move
// the cacheable prefix on every retry round or fallback.
func (a *MainAgent) injectPendingMailboxMessagesForRequest(messages []message.Message, tailOverlayCount int) []message.Message {
	if a == nil || a.ctxMgr == nil {
		return messages
	}
	a.stageSubAgentMailboxesForRequest()
	pending := a.takePendingSubAgentMailboxes()
	if len(pending) == 0 {
		return messages
	}
	durableMailboxIDs := a.conversationMailboxIDsFromContext()
	var toInject []message.Message
	for _, mailbox := range pending {
		msg, ok := a.appendMailboxMessageToContext(mailbox, durableMailboxIDs)
		if !ok {
			continue
		}
		messageID := ""
		if msg.Mailbox != nil {
			messageID = strings.TrimSpace(msg.Mailbox.MessageID)
		}
		switch msg.Kind {
		case message.KindSubAgentMailbox:
			if messageID != "" && (containsSubAgentMailboxMessage(messages, messageID) || containsSubAgentMailboxMessage(toInject, messageID)) {
				continue
			}
		case message.KindBackgroundResult:
			if messageID != "" && (containsBackgroundResultMessage(messages, messageID) || containsBackgroundResultMessage(toInject, messageID)) {
				continue
			}
		default:
			continue
		}
		toInject = append(toInject, msg)
	}
	if len(toInject) == 0 {
		return messages
	}
	return insertBoundaryMessages(messages, toInject, tailOverlayCount)
}

// hasCoordinationTaskRecords reports whether this session has any SubAgent task
// record. It is the cheap precondition for the conversation snapshot the
// coordination overlay needs: with no records the overlay renders nothing, so
// the mailbox-dedupe set it would consume cannot change the request.
func (a *MainAgent) hasCoordinationTaskRecords() bool {
	if a == nil {
		return false
	}
	a.subs.mu.RLock()
	defer a.subs.mu.RUnlock()
	return len(a.subs.taskRecords) > 0
}

// conversationMailboxIDs collects the message IDs of mailbox rows already
// durable in the conversation (delivered on earlier requests). It also counts
// a durable background result, which is stored as a KindBackgroundResult
// message carrying the same mailbox metadata. The set answers "was this
// mailbox already appended" in one pass instead of one scan of the conversation
// per pending mailbox.
func conversationMailboxIDs(conversation []message.Message) map[string]struct{} {
	ids := make(map[string]struct{})
	for _, msg := range conversation {
		if msg.Mailbox == nil || (msg.Kind != message.KindSubAgentMailbox && msg.Kind != message.KindBackgroundResult) {
			continue
		}
		if id := strings.TrimSpace(msg.Mailbox.MessageID); id != "" {
			ids[id] = struct{}{}
		}
	}
	return ids
}

// conversationMailboxIDsFromContext is the manager-backed form of
// conversationMailboxIDs: the set only reads msg.Mailbox, so a read-locked
// scan replaces the full-history Snapshot deep copy the caller would otherwise
// build just for this aggregation.
func (a *MainAgent) conversationMailboxIDsFromContext() map[string]struct{} {
	ids := make(map[string]struct{})
	a.ctxMgr.ScanBackward(func(msg *message.Message) bool {
		if msg.Mailbox == nil || (msg.Kind != message.KindSubAgentMailbox && msg.Kind != message.KindBackgroundResult) {
			return false
		}
		if id := strings.TrimSpace(msg.Mailbox.MessageID); id != "" {
			ids[id] = struct{}{}
		}
		return false
	})
	return ids
}

func mapContains(set map[string]struct{}, key string) bool {
	_, ok := set[key]
	return ok
}

// requestInjectedMailboxIDs collects the message IDs of every SubAgent mailbox
// already part of the request being assembled: the durable ones plus the
// pending batch about to be appended now. buildCoordinationSnapshotOverlay uses
// this set to skip terminal completions whose completed-mailbox text is in the
// same request.
func requestInjectedMailboxIDs(durableMailboxIDs map[string]struct{}, pendingMailboxes []*SubAgentMailboxMessage) map[string]struct{} {
	if len(durableMailboxIDs) == 0 && len(pendingMailboxes) == 0 {
		return nil
	}
	injected := make(map[string]struct{}, len(durableMailboxIDs)+len(pendingMailboxes))
	maps.Copy(injected, durableMailboxIDs)
	for _, mailbox := range pendingMailboxes {
		if mailbox == nil {
			continue
		}
		if id := strings.TrimSpace(mailbox.MessageID); id != "" {
			injected[id] = struct{}{}
		}
	}
	return injected
}

// maxPendingOverlayAppends bounds the deferred card-event backlog. The list is
// only populated by transcript writes that failed, and a persistence recovery
// drains it; overflow switches recovery to the authoritative transcript rather
// than retaining an unbounded duplicate of its messages. The replay starts at
// the oldest dropped index so cards from before the backlog remain settled.
const maxPendingOverlayAppends = 128

// pendingOverlayAppend is one durable-mailbox or background-result card event
// whose backing transcript write failed. msg is the exact value appended to
// ctxmgr, so a flush re-emits the same card the successful write would have.
// For a context notice the bare card text is stored alongside instead of being
// derived from msg, whose Content keeps the <system-reminder> wrapper the
// model must see and the card must not.
type pendingOverlayAppend struct {
	msg          message.Message
	targetAgent  string
	messageIndex int
	noticeLevel  string
	noticeText   string
}

// noteOverlayAppendPersistFailure remembers a card event whose transcript write
// failed so a later persistence recovery can re-emit it. The backing message is
// already in ctxmgr and future requests dedupe on the in-memory row, so without
// the deferred event the TUI would keep the message's waiting row until the
// session switches.
func (a *MainAgent) noteOverlayAppendPersistFailure(msg message.Message, targetAgentID string, messageIndex int) {
	if a == nil {
		return
	}
	a.pendingOverlayAppendsMu.Lock()
	defer a.pendingOverlayAppendsMu.Unlock()
	if a.pendingOverlayReconcile {
		return
	}
	if len(a.pendingOverlayAppends) >= maxPendingOverlayAppends {
		a.beginPendingOverlayReconcileLocked(messageIndex)
		return
	}
	a.pendingOverlayAppends = append(a.pendingOverlayAppends, pendingOverlayAppend{
		msg:          msg,
		targetAgent:  targetAgentID,
		messageIndex: messageIndex,
	})
}

// beginPendingOverlayReconcileLocked switches from retaining failed card
// payloads to replaying the transcript. The replay starts at the oldest
// dropped index, so a later flush neither skips a failed card nor re-emits
// cards that already reached the viewport.
func (a *MainAgent) beginPendingOverlayReconcileLocked(messageIndex int) {
	from := messageIndex
	for _, p := range a.pendingOverlayAppends {
		if p.messageIndex < from {
			from = p.messageIndex
		}
	}
	if from < 0 {
		from = 0
	}
	a.pendingOverlayAppends = nil
	a.pendingOverlayReconcile = true
	a.pendingOverlayReconcileFrom = from
}

// noteContextNoticePersistFailure remembers a context-notice card whose
// transcript write failed so a later persistence recovery can re-emit it. The
// backing row is already in ctxmgr and later requests replay it to the model,
// so the pressure-cycle reservation is NOT released: re-staging would append a
// second row the model sees twice. Only the card is deferred.
func (a *MainAgent) noteContextNoticePersistFailure(level, text string, messageIndex int) {
	if a == nil {
		return
	}
	a.pendingOverlayAppendsMu.Lock()
	defer a.pendingOverlayAppendsMu.Unlock()
	if a.pendingOverlayReconcile {
		return
	}
	if len(a.pendingOverlayAppends) >= maxPendingOverlayAppends {
		a.beginPendingOverlayReconcileLocked(messageIndex)
		return
	}
	a.pendingOverlayAppends = append(a.pendingOverlayAppends, pendingOverlayAppend{
		messageIndex: messageIndex,
		noticeLevel:  level,
		noticeText:   text,
	})
}

// flushPendingOverlayAppends re-emits the deferred card events in order, once a
// persistence recovery has made their messages durable again (the
// assistant-message intent barrier, or a full transcript checkpoint rewrite).
func (a *MainAgent) flushPendingOverlayAppends() {
	if a == nil {
		return
	}
	a.pendingOverlayAppendsMu.Lock()
	pending := a.pendingOverlayAppends
	reconcile := a.pendingOverlayReconcile
	reconcileFrom := a.pendingOverlayReconcileFrom
	a.pendingOverlayAppends = nil
	a.pendingOverlayReconcile = false
	a.pendingOverlayReconcileFrom = 0
	a.pendingOverlayAppendsMu.Unlock()
	if reconcile {
		for offset, msg := range a.ctxMgr.SnapshotFrom(reconcileFrom) {
			index := reconcileFrom + offset
			switch msg.Kind {
			case message.KindBackgroundResult:
				if msg.Mailbox != nil {
					a.emitToTUI(BackgroundResultAppendedEvent{Message: msg, TargetAgentID: identity.MainAgentID, MessageIndex: index})
				}
			case message.KindSubAgentMailbox:
				if msg.Mailbox != nil {
					a.emitToTUI(MailboxTranscriptAppendedEvent{Message: msg, TargetAgentID: identity.MainAgentID, MessageIndex: index})
				}
			case message.KindLSPFollowup:
				a.emitToTUI(LSPFollowupEvent{Message: message.StripSystemReminderOverlay(msg.Content), MessageIndex: index})
			case message.KindProgressNotice:
				a.emitToTUI(ProgressNoticeEvent{Message: message.StripSystemReminderOverlay(msg.Content), MessageIndex: index})
			case message.KindContextNotice:
				if msg.NoticeLevel != "" {
					a.emitToTUI(ContextNoticeEvent{Level: msg.NoticeLevel, Message: message.StripSystemReminderOverlay(msg.Content), MessageIndex: index})
				}
			}
		}
		return
	}
	for _, p := range pending {
		if p.noticeLevel != "" {
			a.emitToTUI(ContextNoticeEvent{Level: p.noticeLevel, Message: p.noticeText, MessageIndex: p.messageIndex})
			continue
		}
		switch p.msg.Kind {
		case message.KindBackgroundResult:
			a.emitToTUI(BackgroundResultAppendedEvent{Message: p.msg, TargetAgentID: p.targetAgent, MessageIndex: p.messageIndex})
		case message.KindSubAgentMailbox:
			a.emitToTUI(MailboxTranscriptAppendedEvent{Message: p.msg, TargetAgentID: p.targetAgent, MessageIndex: p.messageIndex})
		case message.KindLSPFollowup:
			a.emitToTUI(LSPFollowupEvent{Message: message.StripSystemReminderOverlay(p.msg.Content), MessageIndex: p.messageIndex})
		case message.KindProgressNotice:
			a.emitToTUI(ProgressNoticeEvent{Message: message.StripSystemReminderOverlay(p.msg.Content), MessageIndex: p.messageIndex})
		}
	}
}

// clearPendingOverlayAppends drops the deferred card events at a session
// boundary: the replaced session's messages are gone, so re-emitting their
// cards into the new session's viewport would be wrong.
func (a *MainAgent) clearPendingOverlayAppends() {
	if a == nil {
		return
	}
	a.pendingOverlayAppendsMu.Lock()
	a.pendingOverlayAppends = nil
	a.pendingOverlayReconcile = false
	a.pendingOverlayReconcileFrom = 0
	a.pendingOverlayAppendsMu.Unlock()
}

func (a *MainAgent) stageCompletionCandidateReminder() string {
	reminder := "The TODO list reached a terminal state; this does not establish that the current user request is complete. Check remaining work and verification. "
	if a.compactContextVisible() {
		reminder += "If only the final response remains, deliver it without compact_context. Otherwise continue the work; a stage boundary alone is not a reason to checkpoint."
	} else {
		reminder += "If only the final response remains, deliver it; otherwise continue the work."
	}
	return reminder
}
