package agent

import (
	"fmt"
	"strings"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

const subAgentContextRecoveryHeadroom = 4096

// applyModelCompactionConfig resolves the next request's model through the same
// configuration path as the main agent. Read it at each request boundary so
// model switches and fallback pool cursors do not retain another model's line.
// It returns the resolved model ref (for the reminder-line lookup) and the
// compaction threshold ratio.
func (s *SubAgent) applyModelCompactionConfig() (string, float64) {
	client, _ := s.llmSnapshot()
	modelRef := ""
	if client != nil {
		modelRef = client.NextRequestModelRef()
		if limit := client.ContextLimitForModelRef(modelRef); limit > 0 {
			reserved := s.parent.effectiveCompactionReservedInput()
			s.ctxMgr.SetTokenBudgets(limit, client.InputLimitForModelRef(modelRef), client.CompactionBudgetForModelRef(modelRef), reserved)
		}
	}
	threshold := s.parent.effectiveCompactionThreshold(modelRef)
	return modelRef, threshold
}

func (s *SubAgent) recoverFromContextLength(err error) bool {
	if s == nil || s.turn == nil || s.turn.SubAgentContextRecoveryCount >= 1 {
		return false
	}
	if !llm.IsContextLengthRecoveryRequired(err) && !llm.IsContextLengthExceeded(err) {
		return false
	}
	_, threshold := s.applyModelCompactionConfig()
	if threshold <= 0 {
		return false
	}
	messages := s.ctxMgr.Snapshot()
	target := s.ctxMgr.GetUsableInputBudget()
	if target <= 0 {
		target = s.ctxMgr.GetMaxTokens()
	}
	if target <= 0 {
		return false
	}
	if target > subAgentContextRecoveryHeadroom {
		target -= subAgentContextRecoveryHeadroom
	} else {
		target = target * 3 / 4
	}
	compressed, ok := s.compactContextForTarget(messages, target, "provider rejected an oversized request")
	if !ok {
		return false
	}
	s.turn.SubAgentContextRecoveryCount++
	log.Infof("SubAgent context length recovery compressed history agent=%v turn_id=%v before=%v after=%v target_tokens=%v", s.instanceID, s.turn.ID, len(messages), len(compressed), target)
	s.asyncCallLLMWithFlightMarked(s.turn)
	return true
}

func (s *SubAgent) prepareContextForLLM(input llmRequestInput) (prepared llmRequestInput) {
	messages := input.Messages
	// Compression must consume and persist the full history. Preview selection
	// happens only on the returned request copy.
	defer func() { prepared.Messages = projectGeneratedImagePreviews(prepared.Messages) }()
	if s == nil || len(messages) <= 2 {
		return input
	}
	modelRef, threshold := s.applyModelCompactionConfig()
	if threshold <= 0 {
		return input
	}
	budget := s.ctxMgr.GetUsableCompactionBudget()
	if budget <= 0 {
		budget = s.ctxMgr.GetMaxTokens()
	}
	if budget <= 0 {
		return input
	}
	if s.GetContextUsageState() != ctxmgr.ContextUsageObserved {
		return input
	}
	actualUsage := s.ctxMgr.EffectiveContextTokens()
	requestBudget := s.ctxMgr.GetUsableInputBudget()
	// Pressure observation stages this request's overlay and grants the
	// model-driven grace; a deferred request goes out without the
	// deterministic compaction so the model can checkpoint first.
	if s.observeSubContextPressure(modelRef, actualUsage, budget, threshold, requestBudget) {
		return input
	}
	if actualUsage < int(float64(budget)*threshold) && (requestBudget <= 0 || actualUsage < requestBudget) {
		return input
	}
	target := int(float64(budget) * threshold * 0.85)
	if requestBudget > 0 {
		target = min(target, int(float64(requestBudget)*0.85))
	}
	if compressed, ok := s.compactContextForTarget(messages, target, "proactive context budget protection"); ok {
		log.Infof("SubAgent proactively compressed context agent=%v turn_id=%v before=%v after=%v observed_tokens=%v target_tokens=%v", s.instanceID, s.turn.ID, len(messages), len(compressed), actualUsage, target)
		return snapshotLLMRequest(s.ctxMgr)
	}
	return input
}

func (s *SubAgent) compactContextForTarget(messages []message.Message, target int, reason string) ([]message.Message, bool) {
	compressed, ok, _ := s.compactContextForTargetWithCheckpoint(messages, target, reason, nil)
	return compressed, ok
}

// compactContextForTargetWithCheckpoint compresses the history to target and
// replaces its first message and removed prefix with a checkpoint whose body
// comes from buildContent — the deterministic structured checkpoint when nil,
// the model-authored continuation state for a model-driven request. It returns
// the compressed list, whether the compaction applied, and the skip reason for
// a not-applied result.
func (s *SubAgent) compactContextForTargetWithCheckpoint(messages []message.Message, target int, reason string, buildContent subCheckpointContentBuilder) ([]message.Message, bool, string) {
	return s.compactContextForTargetWithCheckpointExcludingCall(messages, target, reason, buildContent, "", false)
}

func (s *SubAgent) compactContextForTargetWithCheckpointExcludingCall(messages []message.Message, target int, reason string, buildContent subCheckpointContentBuilder, excludedCallID string, forceReset bool) ([]message.Message, bool, string) {
	// Durable rewrite is the only way compaction may proceed. Fail closed before
	// any preparation side effects when this worker has no recovery manager it
	// may write through.
	if s.recoveryManager() == nil {
		log.Warnf("SubAgent context compression could not rewrite durable history agent=%v error=recovery manager unavailable", s.instanceID)
		return nil, false, subModelDrivenSkipRewriteFailed
	}
	// A pending Complete rejection may be the only durable record of a repair
	// whose transcript writes are not settled. Retrying the clear first keeps a
	// compaction from archiving and rewriting away the only evidence of it.
	if err := s.ensureCompletionRejectionSettled(); err != nil {
		log.Warnf("SubAgent context compression blocked by an unsettled Complete rejection agent=%v error=%v", s.instanceID, err)
		return nil, false, subModelDrivenSkipRewriteFailed
	}
	beforeReconcile := s.ctxMgr.MessageCount()
	if s.parent != nil {
		s.parent.flushPersist()
		if err := s.skillPublisher.reconcileTranscriptBeforeRewrite(s.parent.persist, s.ctxMgr.Snapshot(), s.ctxMgr.Append); err != nil {
			return nil, false, subModelDrivenSkipRewriteFailed
		}
	}
	if err := s.reconcileDirectoryInstructionsAfterFlush(); err != nil {
		return nil, false, subModelDrivenSkipRewriteFailed
	}
	if s.ctxMgr.MessageCount() != beforeReconcile {
		messages = s.ctxMgr.Snapshot()
	}
	manager := s.recoveryManager()
	if manager == nil {
		return nil, false, subModelDrivenSkipRewriteFailed
	}
	if s.parent != nil {
		s.parent.flushPersist()
		if s.parent.persist.transcriptFailed(manager, s.instanceID) {
			log.Warnf("SubAgent context compression blocked by transcript persistence failure agent=%v", s.instanceID)
			return nil, false, subModelDrivenSkipRewriteFailed
		}
	}
	persistedMessages, loadErr := subAgentDurableHistoryForRewrite(s, manager)
	if loadErr != nil {
		log.Warnf("SubAgent context compression could not load durable history agent=%v error=%v", s.instanceID, loadErr)
		return nil, false, subModelDrivenSkipRewriteFailed
	}
	skillView := s.skillActivationView()
	consumedBackground := collectConsumedBackgroundResults(messages, s.taskID)
	compactionMessages := removeSettledSubAgentCompactContextCalls(removeSubAgentToolCall(messages, excludedCallID))
	compactionMessages = consumedBackground.project(compactionMessages)
	if s.compactionDropsPendingPauseInputs(messages, compactionMessages) {
		return nil, false, subModelDrivenSkipDropsPauseInput
	}
	compressed := ctxmgr.CompressForTarget(compactionMessages, target)
	// Rows whose tool facts the checkpoint must carry. CompressForTarget keeps
	// the first row, a generated header, and a tail: carry only the removed
	// prefix; the retained tail keeps its own tool facts, including file-state
	// metadata.
	var removedForEvidence []message.Message
	if forceReset && (len(compressed) == 0 || s.compactionDropsPendingPauseInputs(messages, compressed)) {
		// No recent tail fits the budget (or the one that fits would drop
		// input whose retirement is not durable): reset to the checkpoint plus
		// those inputs, so an accepted request still shrinks the history.
		compressed = forcedSubAgentCheckpointReset(compactionMessages, s.pendingPauseInputIDs())
		removedForEvidence = compactionMessages
	}
	if len(compressed) == 0 || !forceReset && len(compressed) >= len(compactionMessages) {
		return nil, false, subModelDrivenSkipCompression
	}
	if removedForEvidence == nil {
		removedForEvidence = compactionMessages[:len(compactionMessages)-(len(compressed)-2)]
	}
	taskEvidence := buildTaskEvidenceCarry(s.taskID, s.effectiveToolBaseDir(), removedForEvidence)
	// A successful compaction ends the pressure window that wrote them, so
	// the compacted context must not keep replaying pre-apply notices.
	compressed = dropContextNoticeMessages(compressed)
	archiveRef, archiveErr := s.archiveContextRecoveryHistory(messages)
	if archiveErr != nil {
		log.Warnf("SubAgent context compression could not archive durable history agent=%v error=%v", s.instanceID, archiveErr)
		return nil, false, subModelDrivenSkipArchiveFailed
	}
	removed := len(messages) - len(compressed) + 1
	var content string
	if buildContent != nil {
		content = buildContent(removed, archiveRef)
	} else {
		content = buildSubAgentStructuredCheckpoint(s, compactionMessages, removed, reason, archiveRef)
	}
	checkpoint := message.Message{
		Role: message.RoleUser,
		// The checkpoint is harness text, not user input: without the flag the
		// shared IsUserAuthored predicate reports it as user-authored, and the
		// restore path would take it for the task description. The main agent's
		// checkpoint carries the same marker.
		IsCompactionSummary:          true,
		CompactionSkillActivation:    buildSkillActivationCarry(messages, skillView, skillActivationEpoch(messages, skillView.TaskID)+1),
		CompactionTaskEvidence:       taskEvidence,
		CompactionResponseReceiptIDs: s.retainedCompactionResponseReceiptIDs(persistedMessages),
		Content:                      content,
	}
	if buildContent != nil {
		// A model-authored body labels the row so display and diagnostics can
		// tell it apart from the deterministic checkpoint.
		checkpoint.CompactionSummaryMode = compactionSummaryModeModelDriven
	}
	if len(compressed) < 2 || !strings.HasPrefix(compressed[1].Content, "[system] Context was compressed") {
		return nil, false, subModelDrivenSkipCompression
	}
	// A checkpoint starts the rebuilt history; the original first message is
	// represented by the checkpoint and the archived history, not duplicated
	// ahead of it.
	compressed = append([]message.Message{checkpoint}, compressed[2:]...)
	if s.compactionDropsPendingPauseInputs(messages, compressed) {
		return nil, false, subModelDrivenSkipDropsPauseInput
	}
	compressed = retainDirectoryInstructionFacts(messages, compressed)
	if !forceReset && estimateMessagesTokens(s.ctxMgr, compressed) >= estimateMessagesTokens(s.ctxMgr, messages) {
		return nil, false, subModelDrivenSkipCompression
	}
	// Re-resolve at the rewrite boundary so a compaction that replaced the
	// manager, or a session switch that advanced the epoch, is still checked.
	manager = s.recoveryManager()
	if manager == nil {
		log.Warnf("SubAgent context compression could not rewrite durable history agent=%v error=recovery manager unavailable", s.instanceID)
		return nil, false, subModelDrivenSkipRewriteFailed
	}
	if err := settleDroppedJobOutputReceipts(s.sessionDir, s.taskID, true, persistedMessages, compressed); err != nil {
		log.Warnf("SubAgent context compression could not settle dropped job output receipt agent=%v error=%v", s.instanceID, err)
		return nil, false, subModelDrivenSkipRewriteFailed
	}
	if rewriteErr := manager.RewriteLog(s.instanceID, compressed); rewriteErr != nil {
		log.Warnf("SubAgent context compression could not rewrite durable history agent=%v error=%v", s.instanceID, rewriteErr)
		return nil, false, subModelDrivenSkipRewriteFailed
	}
	confirmRetainedJobOutputReceipts(s.sessionDir, s.taskID, true, compressed)
	if s.parent != nil {
		s.parent.persist.clearCheckpointFailures(manager, s.instanceID)
	}
	s.ctxMgr.RestoreMessages(compressed)
	// The compacted history no longer matches the provider-confirmed input
	// baseline or any replay state learned from the replaced history.
	if client, _ := s.llmSnapshot(); client != nil {
		client.ResetReplayCompatibility()
		client.InvalidateRouting("context_compacted")
	}
	s.ctxMgr.ClearLastTokenUsage()
	s.restoreTaskToolChanges(compressed)
	// A deterministic rewrite supersedes any checkpoint outcome that was
	// waiting for the next request. The model-driven caller sets its own
	// applied notice after this method returns.
	s.setCompactionTransient("")
	// The dropped messages carried whatever skill instructions this subagent
	// had loaded, so its invoked-skill state is recomputed from what remains —
	// the same rebuild restore performs, for the same reason.
	s.restoreInvokedSkills(compressed)
	stats := highLevelContextReductionStats(s.ctxMgr, messages, compressed)
	s.reductionMu.Lock()
	s.reductionStats = stats
	s.reductionMu.Unlock()
	if s.parent != nil {
		s.parent.orchestrationMetrics.subAgentCompactions.Add(1)
		if stats.TokensSaved > 0 {
			s.parent.orchestrationMetrics.subAgentTokensSaved.Add(uint64(stats.TokensSaved))
		}
	}
	// The rewrite is the new durable truth: end the notice window (fresh
	// delivery claims, grace, and compact_context mark) and tell the TUI to
	// rebuild a focused view — every surviving block's transcript index
	// shifted with the rewrite.
	s.advanceSubNoticeWindow()
	if s.parent != nil {
		s.parent.emitToTUI(AgentTranscriptRebuiltEvent{AgentID: s.instanceID})
	}
	return compressed, true, ""
}

// forcedSubAgentCheckpointReset builds the CompressForTarget-shaped result
// (first row, generated header, kept rows) for an accepted checkpoint whose
// recent tail cannot fit: only rows carrying a protected pending input survive,
// everything else is represented by the checkpoint and the archived history.
func forcedSubAgentCheckpointReset(messages []message.Message, protectedInputIDs map[string]bool) []message.Message {
	first := message.Message{Role: message.RoleUser}
	if len(messages) > 0 {
		first = messages[0]
	}
	var kept []message.Message
	for _, msg := range messages {
		if msg.InputID != "" && protectedInputIDs[msg.InputID] {
			kept = append(kept, msg)
		}
	}
	compressed := make([]message.Message, 0, len(kept)+2)
	compressed = append(compressed, first, message.Message{
		Role:    message.RoleUser,
		Content: fmt.Sprintf("[system] Context was compressed to fit a smaller model. %d earlier messages were removed. Recent conversation continues below.", len(messages)-len(kept)),
	})
	return append(compressed, kept...)
}

func removeSubAgentToolCall(messages []message.Message, callID string) []message.Message {
	if callID == "" {
		return messages
	}
	filtered := make([]message.Message, 0, len(messages))
	for _, msg := range messages {
		if msg.Role == message.RoleTool && msg.ToolCallID == callID {
			continue
		}
		if msg.Role == message.RoleAssistant {
			declaresCall := false
			for _, call := range msg.ToolCalls {
				if call.ID == callID {
					declaresCall = true
					break
				}
			}
			if declaresCall {
				continue
			}
		}
		filtered = append(filtered, msg)
	}
	return filtered
}

func removeSettledSubAgentCompactContextCalls(messages []message.Message) []message.Message {
	successfulResults := make(map[string]struct{})
	for _, msg := range messages {
		if msg.Role == message.RoleTool && message.IsToolResultSuccessStatus(msg.ToolStatus) {
			successfulResults[msg.ToolCallID] = struct{}{}
		}
	}
	removedCalls := make(map[string]struct{})
	for _, msg := range messages {
		if msg.Role != message.RoleAssistant || len(msg.ToolCalls) != 1 ||
			tools.NormalizeName(msg.ToolCalls[0].Name) != tools.NameCompactContext {
			continue
		}
		if _, ok := successfulResults[msg.ToolCalls[0].ID]; ok {
			removedCalls[msg.ToolCalls[0].ID] = struct{}{}
		}
	}
	if len(removedCalls) == 0 {
		return messages
	}
	filtered := make([]message.Message, 0, len(messages))
	for _, msg := range messages {
		if msg.Role == message.RoleTool {
			if _, ok := removedCalls[msg.ToolCallID]; ok {
				continue
			}
		}
		if msg.Role == message.RoleAssistant && len(msg.ToolCalls) == 1 {
			if _, ok := removedCalls[msg.ToolCalls[0].ID]; ok {
				continue
			}
		}
		filtered = append(filtered, msg)
	}
	return filtered
}

func (s *SubAgent) retainedCompactionResponseReceiptIDs(histories ...[]message.Message) []string {
	if s == nil || s.parent == nil || strings.TrimSpace(s.taskID) == "" {
		return nil
	}
	retainedIDs := make(map[string]struct{})
	s.parent.subs.mu.RLock()
	for _, request := range s.parent.subs.agentRequests {
		if request == nil || request.SourceTaskID != s.taskID || request.Response == nil {
			continue
		}
		if id := strings.TrimSpace(request.Response.ResponseID); id != "" {
			retainedIDs[id] = struct{}{}
		}
	}
	s.parent.subs.mu.RUnlock()
	if len(retainedIDs) == 0 {
		return nil
	}
	seen := make(map[string]struct{})
	var ids []string
	for _, messages := range histories {
		for _, msg := range messages {
			if msg.IsCompactionSummary {
				for _, id := range msg.CompactionResponseReceiptIDs {
					id = strings.TrimSpace(id)
					if _, ok := retainedIDs[id]; id == "" || !ok {
						continue
					}
					if _, ok := seen[id]; !ok {
						seen[id] = struct{}{}
						ids = append(ids, id)
					}
				}
			}
			if msg.Mailbox == nil || msg.Mailbox.MessageType != string(AgentMessageTypeResponse) {
				continue
			}
			id := strings.TrimSpace(msg.Mailbox.MessageID)
			if _, ok := retainedIDs[id]; id == "" || !ok {
				continue
			}
			if _, ok := seen[id]; !ok {
				seen[id] = struct{}{}
				ids = append(ids, id)
			}
		}
	}
	return ids
}

func (s *SubAgent) archiveContextRecoveryHistory(messages []message.Message) (string, error) {
	if s == nil || strings.TrimSpace(s.sessionDir) == "" || strings.TrimSpace(s.instanceID) == "" {
		return "unavailable", nil
	}
	data, err := jsonx.MarshalIndent(messages, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal context archive: %w", err)
	}
	baseID := fmt.Sprintf("context-recovery-%d-%d-%d", s.turn.ID, s.turn.SubAgentContextRecoveryCount+1, time.Now().UnixNano())
	ref, err := persistSubAgentArtifact(
		s.parentCtx,
		s.sessionDir,
		s.instanceID,
		baseID,
		"context_history",
		fmt.Sprintf("SubAgent %s context recovery history", s.instanceID),
		"```json\n"+string(data)+"\n```",
	)
	if err != nil {
		return "", err
	}
	if ref.RelPath == "" {
		return "unavailable", nil
	}
	return ref.RelPath, nil
}

// A pending checkpoint must retain its transcript identity until input
// retirement is durable. Otherwise a crash cannot reconcile staged input.
func (s *SubAgent) compactionDropsPendingPauseInputs(before, after []message.Message) bool {
	protected := s.pendingPauseInputIDs()
	kept := make(map[string]bool)
	for _, msg := range after {
		if msg.InputID != "" {
			kept[msg.InputID] = true
		}
	}
	for _, msg := range before {
		if protected[msg.InputID] && !kept[msg.InputID] {
			return true
		}
	}
	return false
}

// pendingPauseInputIDs returns the inputs whose retirement is not durable yet:
// staged pause inputs and session inputs owned by this worker's task.
func (s *SubAgent) pendingPauseInputIDs() map[string]bool {
	protected := make(map[string]bool)
	for _, input := range s.stagedPauseInputs {
		if input.InputID != "" {
			protected[input.InputID] = true
		}
	}
	if s.parent != nil {
		for _, input := range s.parent.PendingSessionInputs() {
			if input.OwnerTaskID == s.taskID && input.InputID != "" {
				protected[input.InputID] = true
			}
		}
	}
	return protected
}
