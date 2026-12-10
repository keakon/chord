package agent

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/tools"
)

// currentRuleset returns the SubAgent's published permission snapshot. Callers
// must treat the result as immutable; see the rulesetPtr field comment.
func (s *SubAgent) currentRuleset() permission.Ruleset {
	if s == nil {
		return nil
	}
	if published := s.rulesetPtr.Load(); published != nil {
		return *published
	}
	return nil
}

// setRuleset publishes a freshly built ruleset snapshot for this SubAgent.
func (s *SubAgent) setRuleset(ruleset permission.Ruleset) {
	if s == nil {
		return
	}
	s.rulesetPtr.Store(&ruleset)
}

func (s *SubAgent) State() SubAgentState {
	state, _ := s.runtimeState.snapshot()
	if state == "" {
		return SubAgentStateRunning
	}
	return state
}

func (s *SubAgent) InstanceID() string {
	return s.instanceID
}

func (s *SubAgent) TaskID() string {
	return s.taskID
}

// Attempt returns the durable task attempt this runtime executes.
func (s *SubAgent) Attempt() uint64 {
	if s == nil {
		return 0
	}
	return s.taskAttempt.Load()
}

func (s *SubAgent) setAttempt(attempt uint64) {
	if s == nil || attempt == 0 {
		return
	}
	s.taskAttempt.Store(attempt)
}

func (s *SubAgent) AgentDefName() string {
	return s.agentDefName
}

// invalidateRuntimeDiagnostics drops the request-diagnostics snapshot published
// for this runtime so a removed runtime cannot leave a stale view behind.
func (s *SubAgent) invalidateRuntimeDiagnostics() {
	if s == nil {
		return
	}
	s.contextDiagnostics.invalidate()
}

func (s *SubAgent) LastSummary() string {
	_, summary := s.runtimeState.snapshot()
	return summary
}

func (s *SubAgent) LastMailboxID() string {
	lastMailboxID, _, _, _, _ := s.runtimeState.mailboxThreadSnapshot()
	return lastMailboxID
}

func (s *SubAgent) LastReplyThread() (replyMessageID, replyToMailboxID, replyKind, replySummary string) {
	_, replyMessageID, replyToMailboxID, replyKind, replySummary = s.runtimeState.mailboxThreadSnapshot()
	return replyMessageID, replyToMailboxID, replyKind, replySummary
}

func (s *SubAgent) LastArtifact() tools.ArtifactRef {
	ref, _ := s.runtimeState.artifactSnapshot()
	return ref
}

func (s *SubAgent) OwnerAgentID() string {
	ownerAgentID, _, _, _ := s.ownerSnapshot()
	return ownerAgentID
}

func (s *SubAgent) OwnerTaskID() string {
	_, ownerTaskID, _, _ := s.ownerSnapshot()
	return ownerTaskID
}

func (s *SubAgent) ownerSnapshot() (ownerAgentID, ownerTaskID string, depth int, joinToOwner bool) {
	if s == nil {
		return "", "", 0, false
	}
	s.ownerMu.RLock()
	defer s.ownerMu.RUnlock()
	return strings.TrimSpace(s.ownerAgentID), strings.TrimSpace(s.ownerTaskID), s.depth, s.joinToOwner
}

func (s *SubAgent) reparentToMain() {
	if s == nil {
		return
	}
	s.ownerMu.Lock()
	s.ownerAgentID = ""
	s.ownerTaskID = ""
	s.depth = 1
	s.joinToOwner = false
	s.ownerMu.Unlock()
}

func (s *SubAgent) Depth() int {
	_, _, depth, _ := s.ownerSnapshot()
	return depth
}

func (s *SubAgent) JoinToOwner() bool {
	_, _, _, joinToOwner := s.ownerSnapshot()
	return joinToOwner
}

func (s *SubAgent) PendingCompleteIntent() *AgentResult {
	return s.runtimeState.pendingCompleteSnapshot()
}

func (s *SubAgent) setPendingCompleteIntent(result *AgentResult) {
	s.runtimeState.setPendingComplete(result)
}

func (s *SubAgent) clearPendingCompleteIntent() {
	s.runtimeState.clearPendingComplete()
}

func (s *SubAgent) setPendingJobIDs(ids []string) {
	s.runtimeState.setPendingJobIDs(ids)
}

func (s *SubAgent) pendingJobIDsSnapshot() []string {
	return s.runtimeState.pendingJobIDsSnapshot()
}

func deferredCompleteResult(count int) string {
	switch {
	case count <= 0:
		return "Completion deferred: waiting for child task before final completion."
	case count == 1:
		return "Completion deferred: waiting for 1 child task before final completion."
	default:
		return fmt.Sprintf("Completion deferred: waiting for %d child tasks before final completion.", count)
	}
}

func (s *SubAgent) enterWaitingDescendant(reason string) {
	if s == nil {
		return
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "Waiting for child task"
	}
	if !s.setState(SubAgentStateWaitingDescendant, reason) {
		log.Warnf("sub-agent cannot enter waiting_descendant agent=%v", s.instanceID)
		return
	}
	s.parent.noteSubAgentStateTransition(s, SubAgentStateWaitingDescendant)
	s.parent.releaseSubAgentSlot(s)
	s.parent.emitActivity(s.instanceID, ActivityIdle, "")
	s.parent.emitToTUI(AgentStatusEvent{
		AgentID: s.instanceID,
		Status:  string(SubAgentStateWaitingDescendant),
		Message: reason,
	})
	s.parent.syncSubAgentPersists(s, "")
	s.parent.saveRecoverySnapshot()
	s.parent.parkSubAgent(s.instanceID)
}

// appendCompleteToolResult records the engine's answer to a Complete call.
// The status is explicit per call site: a deferred delivery was accepted, a
// rejected one was not, and the card (live and after restore) must agree with
// the transcript instead of claiming success for both.
func (s *SubAgent) appendCompleteToolResult(callID, resultContent string, status message.ToolResultStatus) {
	s.appendControlToolResult(callID, tools.NameComplete, "", resultContent, status)
}

// appendControlToolResult records the engine's answer to a control tool call
// (complete, escalate): the tool result message, its persisted record, and the
// card all carry the same explicit status.
func (s *SubAgent) appendControlToolResult(callID, name, argsJSON, resultContent string, status message.ToolResultStatus) {
	if strings.TrimSpace(callID) == "" {
		return
	}
	toolMsg := controlToolResultMessage(callID, resultContent, status)
	s.ctxMgr.Append(toolMsg)
	s.persistMessageAsync(toolMsg, name+" tool result", nil)
	s.emitControlToolResult(callID, name, argsJSON, resultContent, status)
}

func controlToolResultMessage(callID, resultContent string, status message.ToolResultStatus) message.Message {
	return message.Message{
		Role:       "tool",
		ToolCallID: callID,
		Content:    resultContent,
		ToolStatus: string(status),
	}
}

func (s *SubAgent) emitControlToolResult(callID, name, argsJSON, resultContent string, status message.ToolResultStatus) {
	if s == nil {
		return
	}
	if s.turn != nil {
		s.turn.removeStreamingToolCall(callID)
	}
	if s.parent == nil {
		return
	}
	event := ToolResultEvent{
		CallID:   callID,
		Name:     name,
		ArgsJSON: argsJSON,
		Result:   resultContent,
		Status:   status,
		AgentID:  s.instanceID,
	}
	s.parent.emitToTUI(event)
}

// appendCompletionRejectionRepair writes the rejected Complete tool result and
// the correction prompt, then waits for both durable writes before returning.
// The caller dispatches the next LLM request only on success, so the model can
// never be asked to repair a rejection the transcript does not record.
func (s *SubAgent) appendCompletionRejectionRepair(callID, reason, instruction string) error {
	if s == nil || s.turn == nil {
		return fmt.Errorf("cannot record a Complete rejection without an active turn")
	}
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return fmt.Errorf("cannot record a Complete rejection without a call id")
	}
	content := completionRejectionToolResultContent(reason)
	toolMsg := controlToolResultMessage(callID, content, message.ToolStatusError)
	s.ctxMgr.Append(toolMsg)
	toolBarrier, toolEnqueued := s.persistMessageBarrier(toolMsg, tools.NameComplete+" rejection tool result")
	s.emitControlToolResult(callID, tools.NameComplete, "", content, message.ToolStatusError)

	promptMsg := message.Message{Role: "user", Content: instruction, Kind: message.KindCompletionRepair}
	s.ctxMgr.Append(promptMsg)
	promptBarrier, promptEnqueued := s.persistMessageBarrier(promptMsg, "completion repair prompt")

	if err := errors.Join(
		persistBarrierFailure("rejected Complete tool result", s.waitPersistBarrier(toolBarrier, toolEnqueued)),
		persistBarrierFailure("completion repair prompt", s.waitPersistBarrier(promptBarrier, promptEnqueued)),
	); err != nil {
		return err
	}
	// Both transcript writes are durable, so the pending repair can be cleared.
	// A failed clear keeps the pending marker: the next request or compaction
	// entry retries it, and nothing may dispatch until that succeeds.
	s.completionRecoveryMu.Lock()
	pending := cloneCompletionRejectionPending(s.pendingCompletionRejection)
	s.completionRecoveryMu.Unlock()
	if pending == nil {
		return nil
	}
	if s.parent != nil {
		if err := s.parent.clearCompletionRejectionPending(s.taskID, pending); err != nil {
			return fmt.Errorf("clear pending Complete rejection: %w", err)
		}
	}
	s.clearInMemoryCompletionRejectionPending(pending)
	return nil
}

func persistBarrierFailure(what string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("persist %s: %w", what, err)
}

func (s *SubAgent) StateChangedAt() time.Time {
	_, changedAt := s.runtimeState.artifactSnapshot()
	return changedAt
}

// requestStop closes this runtime's turn-admission gate. Every caller that is
// about to settle a task calls it before cancelling the active turn, so no
// queued message can start a request while the settlement is being committed.
func (s *SubAgent) requestStop() {
	if s == nil {
		return
	}
	s.stopping.Store(true)
}

func (s *SubAgent) isStopping() bool {
	return s != nil && s.stopping.Load()
}

// rejectsNewTurns reports whether this task has stopped accepting new turns: a
// stop was requested, or the runtime already reached a terminal state. It is
// the single gate every turn-admission entry shares (user input, continue
// signals, queued continues, silence recovery, input reservations), so no entry
// can start an LLM request on a task that has settled or is about to.
func (s *SubAgent) rejectsNewTurns() bool {
	return s != nil && (s.stopping.Load() || isTerminalSubAgentState(s.State()))
}

func (s *SubAgent) setState(state SubAgentState, summary string) bool {
	if !s.runtimeState.set(state, summary) {
		// A rejected transition is an invariant violation in the coordination
		// layer, not a user-visible failure: surface it loudly instead of
		// silently dropping the write.
		if s.parent != nil {
			s.parent.orchestrationMetrics.recordRejectedStateTransition(s.State(), state)
		}
		log.Warnf("sub-agent state transition rejected agent=%v from=%q to=%q", s.instanceID, s.State(), state)
		return false
	}
	if state == SubAgentStateRunning {
		s.signalWake()
	}
	if isTerminalSubAgentState(state) && s.parent != nil {
		s.parent.forgetHostedCaller(s.instanceID)
	}
	return true
}

// setStateFrom is the SubAgent-level compare-and-transition wrapper used by a
// guarded terminal commit (see commitTerminalTaskFrom): it only moves the
// runtime from the expected state and reports failure when a concurrent
// reactivation already moved it.
func (s *SubAgent) setStateFrom(from, to SubAgentState, summary string) bool {
	if s == nil {
		return false
	}
	if !s.runtimeState.setFrom(from, to, summary) {
		if s.parent != nil {
			s.parent.orchestrationMetrics.recordRejectedStateTransition(s.State(), to)
		}
		log.Warnf("sub-agent state transition rejected agent=%v expected_from=%q actual=%q to=%q", s.instanceID, from, s.State(), to)
		return false
	}
	if to == SubAgentStateRunning {
		s.signalWake()
	}
	if isTerminalSubAgentState(to) && s.parent != nil {
		s.parent.forgetHostedCaller(s.instanceID)
	}
	return true
}

func (s *SubAgent) restoreState(state SubAgentState, summary string) {
	s.runtimeState.restore(state, summary)
}

func (s *SubAgent) updateProgress(summary string) bool {
	return s.runtimeState.updateProgress(summary)
}

func (s *SubAgent) resetForAttempt(summary string) bool {
	return s.runtimeState.resetForAttempt(summary)
}

func (s *SubAgent) rollbackState(expected, state SubAgentState, summary string) bool {
	return s.runtimeState.rollback(expected, state, summary)
}

func (s *SubAgent) setLastMailboxID(id string) {
	s.runtimeState.setLastMailboxID(id)
}

func (s *SubAgent) setReplyThread(replyMessageID, replyToMailboxID, replyKind, replySummary string) {
	s.runtimeState.setReplyThread(replyMessageID, replyToMailboxID, replyKind, replySummary)
}

func (s *SubAgent) setLastArtifact(ref tools.ArtifactRef) {
	s.runtimeState.setLastArtifact(ref)
}
