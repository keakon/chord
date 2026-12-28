package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/analytics"
	"github.com/keakon/chord/internal/filedelivery"
	"github.com/keakon/chord/internal/filelock"
	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/skill"
	"github.com/keakon/chord/internal/tools"
)

// cloneMessageForForkSeed prepares a prefix message for the forked session's
// own transcript. Generated originals retain their content-addressed identities
// and are copied unchanged. Clearing ImagePath makes the fork persist its own
// copy of ordinary attachments instead of pointing at the source file, once
// the bytes are in hand. A restored session holds its attachments lazily (no
// Data, just the path and the size), so the path is dropped only when the
// payload resolves. Missing attachments abort preparation before publication.
func (a *MainAgent) cloneMessageForForkSeed(msg message.Message, dstDir string) (message.Message, error) {
	cloned, err := tools.RelocateGeneratedImages(a.parentCtx, msg, a.SessionDir(), dstDir)
	if err != nil {
		return msg, fmt.Errorf("relocate generated images: %w", err)
	}
	cloned = recovery.RelocateCheckpointPaths(cloned, a.SessionDir(), dstDir)
	cloned.JobOutputReceipt = nil
	msg = cloned
	if len(msg.Parts) == 0 {
		return msg, nil
	}
	parts := make([]message.ContentPart, len(msg.Parts))
	copy(parts, msg.Parts)
	for i := range parts {
		if !parts[i].IsBinary() || parts[i].ArtifactID != "" {
			continue
		}
		if len(parts[i].Data) == 0 && parts[i].ImagePath != "" {
			data, mime, err := a.resolveBinaryPart(parts[i])
			if err != nil {
				return msg, fmt.Errorf("resolve fork attachment: %w", err)
			}
			// The resolver may have normalized the payload, so the MIME type
			// must travel with the bytes or the fork would store a mismatched
			// pair.
			parts[i].Data = data
			parts[i].MimeType = mime
		}
		if len(parts[i].Data) == 0 {
			continue
		}
		parts[i].Data = append([]byte(nil), parts[i].Data...)
		parts[i].ImagePath = ""
	}
	cloned.Parts = parts
	return cloned, nil
}

const (
	sessionControlNew      = "new"
	sessionControlResumeID = "resume_id"
	sessionControlFork     = "fork"
)

type sessionControlPayload struct {
	Kind      string
	SessionID string
	MsgIndex  int // for sessionControlFork: fork before this message index
}

func (a *MainAgent) requestSessionControl(kind, sessionID string) {
	a.sendEvent(Event{
		Type: EventSessionControl,
		Payload: &sessionControlPayload{
			Kind:      kind,
			SessionID: sessionID,
		},
	})
}

func (a *MainAgent) handleSessionControlEvent(evt Event) {
	if a.turn != nil && a.turn.deliveryPending.Load() {
		a.emitToTUI(ToastEvent{Message: "File delivery is waiting for durable storage; retry after it settles", Level: "warn"})
		return
	}
	if a.sessionExecutionPaused() {
		a.emitToTUI(ToastEvent{Message: "Session is paused; continue it before switching sessions", Level: "warn"})
		return
	}
	payload, ok := evt.Payload.(*sessionControlPayload)
	if !ok {
		log.Errorf("handleSessionControlEvent: invalid payload type payload_type=%v", fmt.Sprintf("%T", evt.Payload))
		return
	}

	switch payload.Kind {
	case sessionControlNew:
		a.handleNewSessionCommand()
	case sessionControlResumeID:
		a.handleResumeCommand(payload.SessionID)
	case sessionControlFork:
		a.handleForkSessionCommand(payload.MsgIndex)
	default:
		log.Warnf("handleSessionControlEvent: unknown kind kind=%v", payload.Kind)
	}
}

func (a *MainAgent) handleNewSessionCommand() {
	if a.deferDeliverySessionSwitch(a.handleNewSessionCommand, a.notifyExternalSwitchSuperseded) {
		return
	}
	defer a.finishSessionSwitch()
	if !a.stopCompactionForSessionSwitch() {
		return
	}
	a.emitToTUI(SessionSwitchStartedEvent{Kind: "new"})
	newSessionDir, err := a.createRuntimeSessionDir()
	if err != nil {
		a.emitToTUI(ErrorEvent{Err: fmt.Errorf("create new session: %w", err)})
		return
	}

	newLock, err := recovery.AcquireSessionLock(newSessionDir)
	if err != nil {
		a.emitToTUI(ErrorEvent{Err: fmt.Errorf("new session lock: %w", err)})
		return
	}

	oldRecovery, turnCtx, err := a.prepareSessionSwitch()
	if err != nil {
		_ = newLock.Release()
		a.emitToTUI(ErrorEvent{Err: fmt.Errorf("session switch: %w", err)})
		a.setIdleAndDrainPending()
		return
	}
	if err := a.ensureSessionBuilt(turnCtx); err != nil {
		tools.ResumeJobSession(a.SessionDir())
		_ = newLock.Release()
		a.emitToTUI(ErrorEvent{Err: fmt.Errorf("prepare new session: %w", err)})
		a.setIdleAndDrainPending()
		return
	}

	oldLock := a.sessionLock
	oldSessionDir := a.SessionDir()
	if err := a.freezeCurrentSession(oldRecovery); err != nil {
		tools.ResumeJobSession(oldSessionDir)
		_ = newLock.Release()
		a.emitToTUI(ErrorEvent{Err: err})
		return
	}
	if oldLock != nil {
		if releaseErr := oldLock.Release(); releaseErr != nil {
			log.Warnf("new session: failed to release old session lock error=%v", releaseErr)
		}
	}
	a.sessionLock = newLock
	a.resetSessionRuntimeState()
	a.installSessionTarget(newSessionDir)
	a.recordSessionCheckoutOrWarn()
	a.llmClient.SetSessionIdentity(a.mainSessionIdentity(newSessionDir))
	// Freeze is complete (persist flushed, recovery closed): queue extraction
	// for the frozen session against its captured directory.
	a.scheduleMemoryExtraction(oldSessionDir)

	a.emitToTUI(SessionRestoredEvent{Epoch: a.sessionEpoch})
	a.emitToTUI(ToastEvent{
		Message: fmt.Sprintf("Started new session %s", filepath.Base(newSessionDir)),
		Level:   "info",
	})
	a.setIdleAndDrainPending()
}

func (a *MainAgent) prepareSessionSwitch() (*recovery.RecoveryManager, context.Context, error) {
	return a.prepareSessionSwitchAfterJobSettlement(nil)
}

func (a *MainAgent) prepareSessionSwitchAfterJobSettlement(afterJobSettlement func() error) (*recovery.RecoveryManager, context.Context, error) {
	sourceSessionDir := a.SessionDir()
	a.admissionMu.Lock()
	a.admissionPaused.Store(true)
	a.admissionMu.Unlock()

	var stoppedBackground int
	var stopJobsErr error
	if a.stopJobsForSessionSwitch != nil {
		stoppedBackground, stopJobsErr = a.stopJobsForSessionSwitch(sourceSessionDir)
	} else {
		stoppedBackground, stopJobsErr = tools.StopAllJobsForSessionSwitch(sourceSessionDir)
	}
	if stopJobsErr != nil {
		a.admissionMu.Lock()
		a.admissionPaused.Store(false)
		a.admissionMu.Unlock()
		return nil, nil, stopJobsErr
	}
	if afterJobSettlement != nil {
		if err := afterJobSettlement(); err != nil {
			tools.ResumeJobSession(sourceSessionDir)
			a.admissionMu.Lock()
			a.admissionPaused.Store(false)
			a.admissionMu.Unlock()
			return nil, nil, err
		}
	}
	a.admissionMu.Lock()
	a.admissionEpoch.Add(1)
	a.admissionMu.Unlock()
	a.subs.cancelTaskActivations(fmt.Errorf("task activation cancelled by session switch"))
	a.cancelSubAgentAdmissions()
	a.newTurn("")
	turnCtx := a.turn.Ctx
	if abandoned := a.abandonSubAgentsForSessionSwitch(); abandoned > 0 {
		log.Infof("abandoned running subagents for session switch count=%v instance=%v", abandoned, a.instanceID)
	}
	if stoppedBackground > 0 {
		log.Infof("terminated background objects for session switch count=%v instance=%v", stoppedBackground, a.instanceID)
	}

	a.contextDiagnostics.invalidate()
	oldRecovery := a.recoveryManager()
	a.focusedAgent.Store(nil)
	a.setFocusedTaskID("")
	// A session switch is user-initiated navigation, not task completion:
	// reset the notification baseline after cancelling the old turn.
	a.markControlAction()
	a.pendingUserMessages = nil
	a.pendingNativeContextAppends = nil
	a.resumePendingUserDrain()
	a.clearUsageDrivenAutoCompactRequest()
	a.clearManualCompactionIntent()
	a.resetAutoCompactionFailureState()

	return oldRecovery, turnCtx, nil
}

// stopCompactionForSessionSwitch prevents a cancelled compaction worker from
// observing the new session's directory or message store. It never waits on
// the MainAgent event loop: an active worker is cancelled and this switch is
// rejected, while a completed draft waiting at the continuation barrier can
// be discarded synchronously.
func (a *MainAgent) stopCompactionForSessionSwitch() bool {
	if !a.IsCompactionRunning() {
		return true
	}

	readyDraft := a.compactionState.readyDraft
	a.cancelCompactionOnLoop()
	if readyDraft != nil {
		return true
	}

	a.emitToTUI(ErrorEvent{Err: fmt.Errorf("context compaction is stopping; retry the session switch after it finishes")})
	return false
}

func (a *MainAgent) finishSessionSwitch() {
	a.contextDiagnostics.reset()
	a.initializeInputDelivery()
	a.admissionPaused.Store(false)
	a.questions.switching = false
	a.reconcileWorkflowRuns()
}

func (a *MainAgent) abandonSubAgentsForSessionSwitch() int {
	// Every switch entry point stops and settles started external workers
	// before calling this. A delegation that admitted concurrently with the
	// switch can still land here started: its close event is re-sent with the
	// worker attached to the payload, and closeExternalWorker settles it (or,
	// once another switch replaced the session, releases its runtime slot)
	// instead of leaking it.
	a.subs.mu.Lock()
	if a.subs.liveCountLocked() == 0 {
		a.subs.mu.Unlock()
		return 0
	}

	ids, runtimes := a.subs.removeAllLiveLocked()
	a.subs.mu.Unlock()

	for i, id := range ids {
		rt := runtimes[i]
		a.fileTrack.ReleaseAll(id)
		switch worker := rt.(type) {
		case *SubAgent:
			a.terminateSubAgentForSessionSwitch(worker, id)
			tools.StopAllJobsForAgent(id, "terminated on session switch")
			worker.cancel()
			worker.closeLLMClient()
		case *externalWorker:
			worker.terminateForSessionSwitch("terminated on session switch")
			tools.StopAllJobsForAgent(id, "terminated on session switch")
		}
		a.releaseRuntimeSlot(rt)
	}

	return len(ids)
}

func (a *MainAgent) terminateSubAgentForSessionSwitch(sub *SubAgent, agentID string) {
	if sub == nil {
		return
	}
	const reason = "terminated on session switch"
	if strings.TrimSpace(sub.taskID) != "" {
		if _, _, err := a.commitTerminalTask(sub, SubAgentStateCancelled, reason, reason, nil); err != nil {
			log.Warnf("session switch settlement failed agent=%v task_id=%v error=%v", agentID, sub.taskID, err)
		}
	} else if !sub.setState(SubAgentStateCancelled, reason) {
		log.Warnf("session switch cancellation rejected agent=%v", agentID)
	} else {
		a.noteSubAgentStateTransition(sub, SubAgentStateCancelled)
		a.persistSubAgentMeta(sub)
	}
	a.syncTaskRecordFromSub(sub, reason)
}

func (a *MainAgent) freezeCurrentSession(oldRecovery *recovery.RecoveryManager) error {
	if oldRecovery == nil {
		return nil
	}
	if a.walltime != nil {
		a.walltime.flush()
	}
	a.flushPersist()
	if a.ctxMgr != nil {
		if err := a.skillPublisher.reconcileAfterFlush(a.persist, a.ctxMgr.Snapshot(), a.ctxMgr.Append); err != nil {
			return fmt.Errorf("reconcile skill discovery before session freeze: %w", err)
		}
	}
	if err := a.reconcileDirectoryInstructionsAfterFlush(); err != nil {
		return err
	}
	a.saveRecoverySnapshot()
	// Unpublish before closing: a sub-agent or tool goroutine that outlives the
	// switch then resolves nil instead of a manager whose handles are gone, and
	// the epoch check in recoveryManagerForEpoch keeps it from ever resolving
	// the successor session's manager for this session's work.
	a.clearRecoveryManagerIf(oldRecovery)
	if err := oldRecovery.Close(); err != nil {
		log.Warnf("failed to close previous session recovery manager error=%v", err)
	}
	return nil
}

func (a *MainAgent) resetSessionRuntimeState() {
	a.skillPublisher = newSkillDiscoveryPublisher(skillDiscoveryPublisherOptions{})
	if r := a.directoryInstructions.Swap(nil); r != nil {
		r.cancel()
	}
	a.directoryPreparation = nil
	a.resetInputDeliverySession()
	a.pendingNativeContextAppends = nil
	a.nativeReceipt.Store(nil)
	a.resetHostedCallers()
	a.compactionFiles.reset()
	a.resetCacheEvidence()
	a.resetLLMModelRun()
	a.mailboxDeliveryPaused.Store(false)
	a.mailboxRestoreHeld = false
	// A session switch is a session boundary: the replaced session's queued
	// mailbox state (main-inbox queues, staged batch, per-owner queues,
	// spool ids, memory budget) must not flow into the next session — see
	// resetSubAgentMailboxRuntime.
	a.resetSubAgentMailboxRuntime()
	a.scriptNotifyFingerprints = nil
	loopWasEnabled := a.loopState.Enabled
	a.loopState.disable()
	a.setPendingLoopContinuation(nil)
	a.pendingLSPDiagnosticOverlay = ""
	a.pendingRecoveryPrompt = ""
	a.clearPendingThinkingReplay()
	a.pendingAutoContinuePrompt = ""
	a.pendingAutoContinueReplayPrompt = ""
	a.clearPendingCompactionResume()
	// Model-driven checkpoint intent is session-scoped: the frozen session's
	// snapshot already persisted its proposal (freeze runs before this
	// reset), so the next session must not inherit an armed proposal or an
	// unconsumed one-shot notice from it.
	a.modelDrivenProposal = modelDrivenProposalState{}
	a.pendingModelDrivenNotice = ""
	if loopWasEnabled {
		a.refreshSystemPrompt()
		a.emitLoopStateChanged()
	}
	a.beginSkillBodyHistoryTransition()
	a.ctxMgr.RestoreMessages(nil)
	a.restoreQuestions(nil)
	a.installContextNoticePresence(nil)
	a.fileTrack = filelock.NewFileTracker()
	a.lazyReadMemo.reset()
	a.clearEvidenceCandidates()
	a.ctxMgr.RestoreStats(message.TokenUsage{})
	a.ctxMgr.ClearLastTokenUsage()
	// The cleared observation described the previous session's model/context.
	a.setUsageObservationModelRef("")
	a.resetContextReductionStats()
	a.resetSessionRetentionSignals()
	if a.usageTracker != nil {
		a.usageTracker.RestoreStats(analytics.SessionStats{})
	}
	if a.lspSessionResetFn != nil {
		a.lspSessionResetFn()
	}
	a.todoMu.Lock()
	a.todoItems = nil
	a.todoMu.Unlock()
	a.skillsMu.Lock()
	a.invokedSkills = make(map[string]*skill.Meta)
	a.skillsMu.Unlock()
	a.setTaskRecords(nil)
	// Pending debounced persists belong to the previous session; a late flush
	// must never write old meta files into the new session directory.
	a.subPersists.reset()
	a.resetTaskCoordination(a.sessionEpoch, nil)
	a.resetAgentRequests(nil)
	a.explicitUserTurnCount.Store(0)
	a.subs.resetStateEnteredTurns()
}

func (a *MainAgent) advanceSessionIdentity(sessionDir string) {
	// Every session identity change passes here, so this is the one place that
	// revokes the replaced session's Shell job capabilities.
	a.revokeScriptNotifySession()
	generation := a.historyGeneration()
	a.stateMu.Lock()
	a.sessionEpoch++
	epoch := a.sessionEpoch
	a.sessionDir = sessionDir
	// Publish the boundary with the epoch: a sidebar read must never observe a
	// new session identity whose replaced history is still admitted.
	a.skillInvocationCache.noteSessionAdvanced(epoch, generation)
	a.stateMu.Unlock()
}

func (a *MainAgent) installSessionTarget(sessionDir string) {
	tools.ResumeJobSession(sessionDir)
	a.contextDiagnostics.reset()
	// Session switch invalidates the batch-relative model-driven gates: the
	// request-batch counter restarts in the new session, so the last apply /
	// skip anchors from the old epoch are meaningless (and could otherwise
	// underflow against a freshly resumed counter). The new session's first
	// model-driven request is treated as interval-satisfied.
	a.lastModelDrivenApplyBatch = 0
	a.lastModelDrivenCheckpointFingerprint = ""
	a.lastModelDrivenSkipBatch = 0
	a.lastModelDrivenSkipReason = ""
	// A session switch starts a fresh compaction window for the
	// reminder-class overlay claims too.
	a.compactionWindowGeneration = 0
	a.clearCompactionGrace()
	a.resetThinkingTranslationSeen()
	a.advanceSessionIdentity(sessionDir)
	// The switch has succeeded: this target is now the live session, and the
	// replaced session's transcript uncertainty is a session-scoped gate, not
	// evidence. The prepared manifest, backup and staging file stay untouched
	// for a later restore; only the in-memory gate is cleared. A failed switch
	// returns before installing the target and must keep the old gate.
	a.transcriptUncertain.clear()
	if a.workflowEngine != nil {
		a.resetWorkflowSession(sessionDir)
	}
	a.installPausedSession(&loadedSessionState{SessionPath: sessionDir})
	a.ensureLLMSessionIdentity(a.llmClient)
	// The target directory may have been compacted by another process while
	// this session was not active; raise the per-directory allocator floor to
	// the on-disk maximum so freshly allocated history indexes cannot collide
	// with (and truncate) an archive that appeared while we were away.
	if err := a.reseedCompactionIndexAllocator(sessionDir); err != nil {
		log.Warnf("reseed compaction index allocator for session switch target error=%v path=%v", err, sessionDir)
	}
	// Allocators for directories this process no longer works on are dropped
	// so the per-directory map cannot grow with every switch.
	a.pruneCompactionIndexAllocators(sessionDir)
	if a.fileBackups != nil {
		a.fileBackups.SetSessionDir(sessionDir)
	}
	a.installRecoveryManager(recovery.NewRecoveryManager(sessionDir))
	if a.usageLedger != nil {
		a.usageLedger.Close()
	}
	a.usageLedger = analytics.NewUsageLedger(sessionDir, a.contentRoot)
	if a.walltime != nil {
		a.walltime.repointLedger(a.usageLedger)
		a.walltime.restoreStats(nil)
	}
	a.setTaskRecords(nil)
	// Pending debounced persists belong to the previous session; a late flush
	// must never write old meta files into the new session directory.
	a.subPersists.reset()
	a.resetTaskCoordination(a.sessionEpoch, nil)
	a.resetAgentRequests(nil)
	a.setSessionSummary(buildSessionSummaryForDir(sessionDir, a.sessionLock != nil))
	a.resetSessionBuildState()
	// Persistence health belongs to the session directory that was diagnosed.
	// If the target is also unwritable, its first write degrades immediately.
	a.resetPersistenceHealthForSessionTarget()
	if a.sessionTargetChangedFn != nil {
		a.sessionTargetChangedFn(sessionDir)
	}
}

func (a *MainAgent) createRuntimeSessionDir() (string, error) {
	sessionsDir, err := a.projectSessionsDir()
	if err != nil {
		return "", err
	}
	return recovery.CreateNewSessionDir(sessionsDir)
}

// ForkSession queues a fork of the current session at msgIndex. The fork
// creates a new session seeded with messages[:msgIndex] as history; the
// message at msgIndex is returned via ForkSessionEvent so the TUI can load
// it into the composer.
func (a *MainAgent) ForkSession(msgIndex int) {
	a.sendEvent(Event{
		Type: EventSessionControl,
		Payload: &sessionControlPayload{
			Kind:     sessionControlFork,
			MsgIndex: msgIndex,
		},
	})
}

func (a *MainAgent) editTailUserMessageInPlace(prefix []message.Message, forkMsg message.Message) error {
	if manager := a.recoveryManager(); manager != nil {
		persisted, err := manager.LoadMessages(identity.MainAgentID)
		if err != nil {
			return fmt.Errorf("load current session log before rewrite: %w", err)
		}
		if err := settleDroppedJobOutputReceipts(a.sessionDir, "", false, persisted, prefix); err != nil {
			return err
		}
		if err := a.rewriteMainLog(manager, prefix); err != nil {
			return fmt.Errorf("rewrite current session log: %w", err)
		}
		confirmRetainedJobOutputReceipts(a.sessionDir, "", false, prefix)
	}

	if r := a.directoryInstructions.Swap(nil); r != nil {
		r.cancel()
	}
	a.directoryPreparation = nil
	a.ctxMgr.RestoreMessages(prefix)
	a.restoreQuestions(prefix)
	a.installContextNoticePresence(prefix)
	a.fileTrack = filelock.NewFileTracker()
	a.restoreMainTrackedFileState(prefix)
	a.resetRuntimeEvidenceFromMessages(prefix)
	if a.lspSessionLoadFn != nil {
		a.lspSessionLoadFn(prefix)
	}

	// The rewritten prefix can start with a compaction checkpoint instead of a
	// real prompt. Record the first user-authored message; only when the prefix
	// has none fall back to the checkpoint text and flag it as synthetic so
	// session lists and previews do not present it as the user's prompt.
	firstUser := ""
	firstUserIsCompactionSummary := false
	headIsCompactionSummary := false
	for _, msg := range prefix {
		if msg.Role == message.RoleUser && msg.IsCompactionSummary {
			// The loop stops at the first real prompt, so any checkpoint seen
			// here precedes it and the transcript head is synthetic.
			headIsCompactionSummary = true
			continue
		}
		if !message.IsUserAuthored(msg) {
			continue
		}
		if text := message.UserPromptPlainText(msg); strings.TrimSpace(text) != "" {
			firstUser = text
			break
		}
	}
	if strings.TrimSpace(firstUser) == "" {
		for _, msg := range prefix {
			if msg.Role != message.RoleUser || !msg.IsCompactionSummary {
				continue
			}
			if text := message.UserPromptPlainText(msg); strings.TrimSpace(text) != "" {
				firstUser = text
				firstUserIsCompactionSummary = true
				break
			}
		}
	}
	// A compacted prefix cannot witness the original request any more: its
	// first user-authored message is a mid-session prompt, and the transcript
	// scan that stands in for a missing preview skips the checkpoint and
	// returns that same prompt. The checkpoint's anchors block is then the only
	// candidate left, and the durable one — written while the real head was
	// still observable, copied forward verbatim ever after. Only an uncompacted
	// prefix may name its own head.
	//
	// This only ever fills a hole: an original that is already recorded stays
	// as it is, so the ledger and this in-memory summary keep agreeing. Deciding
	// which candidate *wins* is captureOriginalFirstUserHint's job, and it ranks
	// the anchors first.
	originalHint := ""
	if summary := a.GetSessionSummary(); summary != nil {
		originalHint = strings.TrimSpace(summary.OriginalFirstUserMessage)
	}
	if originalHint == "" {
		originalHint = strings.TrimSpace(latestCompactionAnchors(prefix).OriginalRequest)
	}
	if originalHint == "" && !headIsCompactionSummary {
		originalHint = strings.TrimSpace(firstUser)
	}
	if a.usageLedger != nil {
		var err error
		switch {
		case firstUserIsCompactionSummary || headIsCompactionSummary:
			// A compacted prefix cannot witness the original request, even when
			// the preview is a real mid-session prompt rather than the
			// checkpoint card itself. ForCompaction records that so later
			// SetFirstUserMessage cannot promote the preview.
			err = a.usageLedger.RewriteFirstUserMessageWithOriginalForCompaction(firstUser, originalHint)
		case originalHint != "":
			err = a.usageLedger.RewriteFirstUserMessageWithOriginal(firstUser, originalHint)
		default:
			err = a.usageLedger.RewriteFirstUserMessage(firstUser)
		}
		if err != nil {
			return fmt.Errorf("rewrite usage summary first user message: %w", err)
		}
	}
	a.updateSessionSummary(func(summary *SessionSummary) {
		if summary == nil {
			return
		}
		summary.FirstUserMessage = strings.TrimSpace(firstUser)
		summary.FirstUserMessageIsCompactionSummary = firstUserIsCompactionSummary || headIsCompactionSummary
		if strings.TrimSpace(firstUser) == "" {
			summary.OriginalFirstUserMessage = ""
			return
		}
		// The original is only ever filled in, never re-derived from the
		// rewritten transcript, and only from a hint that already knew it.
		if summary.OriginalFirstUserMessage == "" {
			summary.OriginalFirstUserMessage = originalHint
		}
	})

	todos := rebuildTodosFromMessages(prefix)
	a.todoMu.Lock()
	a.todoItems = append([]tools.TodoItem(nil), todos...)
	a.todoMu.Unlock()

	a.emitToTUI(SessionRestoredEvent{Epoch: a.sessionEpoch})
	a.publishRestoredQuestions()
	a.emitToTUI(ForkSessionEvent{Parts: forkMsgParts(forkMsg)})
	a.emitToTUI(ToastEvent{
		Message: "Removed the tail user message from the current session and loaded it into the composer",
		Level:   "info",
	})
	return nil
}

// handleForkSessionCommand creates a new session seeded with messages before
// msgIndex, emits SessionRestoredEvent + ForkSessionEvent so the TUI can
// load the forked message into the composer.
func (a *MainAgent) handleForkSessionCommand(msgIndex int) {
	if a.deferDeliverySessionSwitch(func() { a.handleForkSessionCommand(msgIndex) }, a.notifyExternalSwitchSuperseded) {
		return
	}
	defer a.finishSessionSwitch()
	if !a.stopCompactionForSessionSwitch() {
		return
	}
	sourceSessionDir := a.SessionDir()
	msgs := a.ctxMgr.Snapshot()
	if msgIndex < 0 || msgIndex >= len(msgs) {
		log.Warnf("handleForkSessionCommand: msgIndex out of range msgIndex=%v len=%v", msgIndex, len(msgs))
		a.setIdleAndDrainPending()
		return
	}

	// The message at msgIndex becomes the editable draft; prefix is messages before it.
	prefix := append([]message.Message(nil), msgs[:msgIndex]...)
	forkMsg := msgs[msgIndex]
	forkedFrom := filepath.Base(sourceSessionDir)
	if !message.IsUserAuthored(forkMsg) {
		log.Warnf("handleForkSessionCommand: msgIndex does not point to a user-authored message msgIndex=%v role=%v kind=%v", msgIndex, forkMsg.Role, forkMsg.Kind)
		a.setIdleAndDrainPending()
		return
	}

	if msgIndex == len(msgs)-1 {
		if err := a.editTailUserMessageInPlace(prefix, forkMsg); err != nil {
			a.emitToTUI(ErrorEvent{Err: fmt.Errorf("edit tail user message: %w", err)})
			a.setIdleAndDrainPending()
			return
		}
		a.setIdleForComposerEdit()
		return
	}

	a.emitToTUI(SessionSwitchStartedEvent{Kind: "fork"})
	newSessionDir, err := a.createRuntimeSessionDir()
	if err != nil {
		a.emitToTUI(ErrorEvent{Err: fmt.Errorf("fork session: create dir: %w", err)})
		a.setIdleAndDrainPending()
		return
	}

	newLock, err := recovery.AcquireSessionLock(newSessionDir)
	if err != nil {
		a.emitToTUI(ErrorEvent{Err: fmt.Errorf("fork session: acquire lock: %w", err)})
		a.setIdleAndDrainPending()
		return
	}

	prepared := false
	defer func() {
		if prepared {
			return
		}
		if err := newLock.Release(); err != nil {
			log.Warnf("fork session: release unprepared session lock error=%v", err)
		}
		if err := os.RemoveAll(newSessionDir); err != nil {
			log.Warnf("fork session: remove unprepared session error=%v", err)
		}
	}()

	// Seed the target session before touching the current one so failures keep
	// the current session intact. Fork must follow the same acquire-before-
	// activate rule as /resume and /new: if target preparation fails, we release
	// the new lock and leave the old session/lock untouched.
	// Fork copies the source session's persisted manual-MCP enabled intent so the
	// forked session reconnects the same servers (connections are rebuilt fresh).
	forkMeta := recovery.SessionMeta{ForkedFrom: forkedFrom}
	if sourceMeta, loadErr := recovery.LoadSessionMeta(sourceSessionDir); loadErr == nil && sourceMeta != nil {
		forkMeta.MCPEnabledServers = recovery.NormalizeMCPEnabledServers(sourceMeta.MCPEnabledServers)
	} else if loadErr != nil {
		log.Warnf("fork session: failed to load source metadata for MCP intent error=%v", loadErr)
	}
	if err := recovery.SaveSessionMeta(newSessionDir, forkMeta); err != nil {
		a.emitToTUI(ErrorEvent{Err: fmt.Errorf("fork session: save metadata: %w", err)})
		a.setIdleAndDrainPending()
		return
	}
	if err := recovery.CopyCompactionArchives(sourceSessionDir, newSessionDir, 0); err != nil {
		a.emitToTUI(ErrorEvent{Err: fmt.Errorf("fork session: copy compaction archives: %w", err)})
		a.setIdleAndDrainPending()
		return
	}
	ensureJobIDCounter := tools.EnsureJobIDCounterAtLeast
	if a.ensureForkJobIDCounter != nil {
		ensureJobIDCounter = a.ensureForkJobIDCounter
	}
	ensureArtifactIDCounter := tools.EnsureArtifactIDCounterAtLeast
	if a.ensureForkArtifactIDCounter != nil {
		ensureArtifactIDCounter = a.ensureForkArtifactIDCounter
	}

	var seededMessages int
	var forkJobCounterErr, forkArtifactCounterErr, forkArtifactCopyErr, forkTranscriptErr error
	oldRecovery, _, err := a.prepareSessionSwitchAfterJobSettlement(func() error {
		seeded, seedErr := recovery.SeedForkTranscript(newSessionDir, len(prefix), func(i int) (message.Message, error) {
			return a.cloneMessageForForkSeed(prefix[i], newSessionDir)
		}, func(preparedPrefix []message.Message) error {
			var artifactCopies tools.ForkArtifactCopier
			for _, msg := range preparedPrefix {
				artifactCopies.AddMessage(msg)
			}
			if err := filedelivery.CopyArtifacts(a.parentCtx, artifactCopies.Files(), sourceSessionDir, newSessionDir); err != nil {
				forkArtifactCopyErr = fmt.Errorf("fork session: copy referenced artifacts: %w", err)
				return forkArtifactCopyErr
			}
			sourceFloor, err := tools.JobIDCounterHighWater(a.parentCtx, sourceSessionDir)
			if err != nil {
				forkJobCounterErr = fmt.Errorf("fork session: read source job id sequence: %w", err)
				return forkJobCounterErr
			}
			floor := max(sourceFloor, structuredJobIDSequenceFloor(preparedPrefix))
			if err := ensureJobIDCounter(a.parentCtx, newSessionDir, floor); err != nil {
				forkJobCounterErr = fmt.Errorf("fork session: seed job id sequence: %w", err)
				return forkJobCounterErr
			}
			// The copied prefix cites artifact ids from the source session; seed
			// the fork's counter above both the source high water and every id the
			// prefix records so none of them is issued again for a different file.
			sourceArtifactFloor, err := tools.ArtifactIDCounterHighWater(a.parentCtx, sourceSessionDir)
			if err != nil {
				forkArtifactCounterErr = fmt.Errorf("fork session: read source artifact id sequence: %w", err)
				return forkArtifactCounterErr
			}
			artifactFloor := max(sourceArtifactFloor, tools.ArtifactIDSequenceFloor(preparedPrefix))
			if err := ensureArtifactIDCounter(a.parentCtx, newSessionDir, artifactFloor); err != nil {
				forkArtifactCounterErr = fmt.Errorf("fork session: seed artifact id sequence: %w", err)
				return forkArtifactCounterErr
			}
			return nil
		})
		if seedErr != nil {
			forkTranscriptErr = fmt.Errorf("fork session: seed prefix: %w", seedErr)
			return forkTranscriptErr
		}
		prefix = seeded
		seededMessages = len(seeded)
		return nil
	})
	if err != nil {
		switch {
		case forkJobCounterErr != nil:
			a.emitToTUI(ErrorEvent{Err: forkJobCounterErr})
		case forkArtifactCounterErr != nil:
			a.emitToTUI(ErrorEvent{Err: forkArtifactCounterErr})
		case forkArtifactCopyErr != nil:
			a.emitToTUI(ErrorEvent{Err: forkArtifactCopyErr})
		case forkTranscriptErr != nil:
			a.emitToTUI(ErrorEvent{Err: forkTranscriptErr})
		default:
			a.emitToTUI(ErrorEvent{Err: fmt.Errorf("session switch: %w", err)})
		}
		a.setIdleAndDrainPending()
		return
	}
	oldLock := a.sessionLock
	oldSessionDir := sourceSessionDir
	if err := a.freezeCurrentSession(oldRecovery); err != nil {
		tools.ResumeJobSession(oldSessionDir)
		a.emitToTUI(ErrorEvent{Err: err})
		return
	}
	if oldLock != nil {
		if releaseErr := oldLock.Release(); releaseErr != nil {
			log.Warnf("fork session: failed to release old session lock error=%v", releaseErr)
		}
	}
	a.sessionLock = newLock
	prepared = true
	a.resetSessionRuntimeState()
	a.installSessionTarget(newSessionDir)
	a.recordSessionCheckoutOrWarn()
	a.llmClient.SetSessionIdentity(a.mainSessionIdentity(newSessionDir))
	a.scheduleMemoryExtraction(oldSessionDir)

	if r := a.directoryInstructions.Swap(nil); r != nil {
		r.cancel()
	}
	a.directoryPreparation = nil
	a.ctxMgr.RestoreMessages(prefix)
	a.restoreQuestions(prefix)
	a.installContextNoticePresence(prefix)
	// The forked session carries the copied history prefix: reset the mount
	// bookkeeping so the next build re-baselines enabled manual MCP tools at
	// top level (the cache is cold here) and later toggles resume dynamic
	// declarations.
	a.resetMCPMountSurface()
	a.restoreMainTrackedFileState(prefix)
	a.resetRuntimeEvidenceFromMessages(prefix)
	todos := rebuildTodosFromMessages(prefix)
	a.todoMu.Lock()
	a.todoItems = append([]tools.TodoItem(nil), todos...)
	a.todoMu.Unlock()
	if a.lspSessionLoadFn != nil {
		a.lspSessionLoadFn(prefix)
	}

	a.emitToTUI(SessionRestoredEvent{Epoch: a.sessionEpoch})
	a.publishRestoredQuestions()
	a.emitToTUI(ForkSessionEvent{Parts: forkMsgParts(forkMsg)})
	a.emitToTUI(ToastEvent{
		Message: fmt.Sprintf("Forked session %s from %s with %d prior messages; draft loaded into composer", filepath.Base(newSessionDir), forkedFrom, seededMessages),
		Level:   "info",
	})
	a.setIdleForComposerEdit()
}

func forkMsgParts(msg message.Message) []message.ContentPart {
	if len(msg.Parts) > 0 {
		copied := make([]message.ContentPart, len(msg.Parts))
		copy(copied, msg.Parts)
		return copied
	}
	if msg.Content != "" {
		return []message.ContentPart{{Type: "text", Text: msg.Content}}
	}
	return nil
}

func structuredJobIDSequenceFloor(messages []message.Message) uint64 {
	var floor uint64
	toolCalls := make(map[string]message.ToolCall)
	for _, msg := range messages {
		if msg.Role == message.RoleAssistant {
			for _, call := range msg.ToolCalls {
				if call.ID != "" {
					toolCalls[call.ID] = call
				}
			}
			continue
		}
		if msg.Role == message.RoleTool &&
			msg.ToolStatus == message.ToolStatusSuccess {
			call, ok := toolCalls[msg.ToolCallID]
			if ok && (call.Name == tools.NameJobOutput || call.Name == tools.NameJobKill) {
				observeJobToolArgsFloor(&floor, call.Args)
				if msg.Audit != nil && msg.Audit.EffectiveArgsJSON != "" {
					observeJobToolArgsFloor(&floor, []byte(msg.Audit.EffectiveArgsJSON))
				}
			}
		}
		if msg.Kind == message.KindBackgroundResult && msg.Mailbox != nil {
			observeJobResultMessageID(&floor, msg.Mailbox.MessageID)
		}
	}
	return floor
}

func observeJobToolArgsFloor(floor *uint64, argsJSON []byte) {
	var args struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(argsJSON, &args); err == nil {
		observeJobIDFloor(floor, args.JobID)
	}
}

func observeJobIDFloor(floor *uint64, id string) {
	value, err := strconv.ParseUint(strings.TrimSpace(id), 10, 64)
	if err == nil && value > *floor {
		*floor = value
	}
}

func observeJobResultMessageID(floor *uint64, messageID string) {
	id, ok := strings.CutPrefix(strings.TrimSpace(messageID), tools.JobResultMessageIDPrefix)
	if !ok {
		return
	}
	observeJobIDFloor(floor, id)
}
