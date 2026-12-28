package agent

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/hook"
	"github.com/keakon/chord/internal/tools"
)

const (
	defaultEventOverflowLimit = 4096
	defaultLoopEventLimit     = 256
)

const outputDropLogMinInterval = 2 * time.Second

// Run starts the blocking event loop. It returns when ctx is cancelled,
// the agent's parent context is cancelled, or an unrecoverable error occurs.
// The caller should run this in a dedicated goroutine:
//
//	go agent.Run(ctx)
func (a *MainAgent) Run(ctx context.Context) error {
	if err := a.admitRun(); err != nil {
		return err
	}
	// Startup output can fill the TUI channel before the loop reaches
	// nextEvent. Close the stopping signal when either the Run context or the
	// constructor context is cancelled, or a reliable emit would park Run
	// before its exit defer can do it.
	stopRunCancellation := context.AfterFunc(ctx, a.signalStopping)
	stopParentCancellation := context.AfterFunc(a.parentCtx, a.signalStopping)
	if ctx.Err() != nil || a.parentCtx.Err() != nil {
		a.signalStopping()
	}
	defer stopRunCancellation()
	defer stopParentCancellation()
	log.Debugf("agent event loop started instance=%v model=%v", a.instanceID, a.modelName)
	if _, err := a.fireHook(ctx, hook.OnSessionStart, 0, map[string]any{}); err != nil {
		log.Warnf("on_session_start hook error error=%v", err)
	}
	if a.consumeStartupResumePending() {
		sessionID := a.startupResumeSessionIDValue()
		if loadedAt := a.startupResumeLoadedAtValue(); !loadedAt.IsZero() {
			log.Debugf("startup resume ready timing session=%v loaded_to_ready_ms=%v", sessionID, time.Since(loadedAt).Milliseconds())
		}
		a.emitToTUI(SessionSwitchStartedEvent{Kind: "resume", SessionID: sessionID})
		a.emitInteractiveToTUI(a.parentCtx, SessionRestoredEvent{Epoch: a.sessionEpoch})
	}
	if skipped := a.consumeStartupSkippedLockedSessions(); len(skipped) > 0 {
		a.emitToTUI(ToastEvent{Message: startupSkippedSessionsNotice(skipped), Level: "info"})
	}
	if issues := a.consumeStartupConfigIssues(); len(issues) > 0 {
		a.emitToTUI(ToastEvent{Message: startupConfigIssuesNotice(len(issues)), Level: "warn"})
	}
	if advisories := a.consumeStartupCatalogAdvisories(); len(advisories) > 0 {
		a.emitToTUI(ToastEvent{Message: catalogAdvisoriesNotice(len(advisories)), Level: "info"})
	}
	if notice := a.consumeStartupWorkDirNotice(); notice != "" {
		a.emitToTUI(ToastEvent{Message: notice, Level: "warn"})
	}

	a.restoreQuestions(a.ctxMgr.Snapshot())
	a.restoreTakeoverQuestionWait()
	a.publishRestoredQuestions()
	// Start the async persistence loop.
	a.startPersistLoop()
	a.initializeInputDelivery()
	a.reconcileWorkflowRuns()

	// WaitingOwner expiry must not depend on user speech: parked workers are
	// reclaimed by an independent wall-clock trigger (see
	// startSubAgentLifecycleSweep), not only when a user message arrives.
	a.startSubAgentLifecycleSweep(ctx)

	// Startup backfill: queue extraction for at most two recent, non-active
	// sessions (excludes the active session and imports). Runs once; the
	// worker only dispatches when auto-extraction is enabled and idle, and
	// skips sessions whose fingerprint is already covered without an LLM call.
	a.maybeScheduleStartupBackfill()

	defer func() {
		log.Debugf("agent event loop stopped instance=%v", a.instanceID)
		// 1. Signal interactive senders to stop.
		a.signalStopping()
		a.workflowAdapter.forgetApprovals("")
		a.stopQuestionWork()
		a.stopMCPAuthorizations()
		a.cancelMemoryOrganization()
		// 2. Wait for ConfirmFunc/QuestionFunc goroutines to exit.
		a.toolWg.Wait()
		// 3. Wait for async TUI producers (for example, main LLM goroutines) to
		// finish any cancellation/flush work before closing outputCh.
		a.outputWg.Wait()
		a.mcpAuthWg.Wait()
		a.mcpControlWg.Wait()
		a.hooksWg.Wait()
		// 4. Now safe to close outputCh (all producers stopped).
		a.outputMu.Lock()
		a.outputClosed.Store(true)
		close(a.outputCh)
		a.outputMu.Unlock()
		// 5. Signal Shutdown() that Run has fully exited.
		close(a.done)
	}()

	for {
		evt, err := a.nextEvent(ctx)
		if err != nil {
			return err
		}
		a.dispatch(evt)
		if a.pause.sealed.Load() {
			return nil
		}
		a.maybeClearStaleContextNotices()
	}
}

func (a *MainAgent) signalStopping() {
	if a == nil || a.stoppingCh == nil {
		return
	}
	a.stoppingOnce.Do(func() { close(a.stoppingCh) })
}

func (a *MainAgent) nextEvent(ctx context.Context) (Event, error) {
	for {
		if evt, ok := a.popQueuedEvent(); ok {
			return evt, nil
		}
		select {
		case <-ctx.Done():
			return Event{}, ctx.Err()
		case <-a.parentCtx.Done():
			return Event{}, a.parentCtx.Err()
		case evt := <-a.eventCh:
			a.signalEventSpace()
			return evt, nil
		case <-a.eventWakeCh:
			continue
		}
	}
}

// dispatch routes an internal event to the appropriate handler. It runs on the
// single event-loop goroutine, so handlers do not need to synchronise access to
// turn state.
func (a *MainAgent) dispatch(evt Event) {
	defer a.advanceSessionPause()
	defer a.emitGlobalIdleIfReady()
	if a.dispatchSessionPause(evt) {
		return
	}
	switch evt.Type {
	case EventSkillDiscoveryPublish:
		if payload, ok := evt.Payload.(skillDiscoveryPublishEvent); ok {
			a.handleSkillDiscoveryPublish(payload)
		}
	case eventInputDeliveryEnvironmentChanged:
		a.delivery.environmentError = ""
		if a.delivery.snapshot.Load() != nil {
			a.publishInputDelivery()
		}
		// The input that tripped the error was left queued; with the
		// environment fixed, nothing else would pick it up.
		a.advanceInputDelivery()
	case eventInputDeliveryAdvance:
		a.advanceInputDelivery()
	case eventInputDeliveryOperation:
		a.handleDeliveryOperation(evt.Payload.(*deliveryOperation))
	case eventInputDeliveryCommitted:
		a.handleDeliveryCommitted(evt.Payload.(deliveryCommit))
	case EventMemoryControl:
		a.handleMemoryControl(evt.Payload.(*memoryControlRequest))
	case EventMemoryControlDone:
		a.handleMemoryControlDone(evt.Payload.(memoryControlResult))
	case EventQuestionConsumed:
		a.consumeQuestionResults(evt.Payload.([]string))
		if a.turn == nil && !a.questions.paused {
			a.closeCompletedQuestions()
		}
	case EventQuestionCommand:
		a.handleQuestionCommand(evt.Payload.(*questionCommand))
	case EventQuestionCommitted:
		a.handleQuestionCommitted(evt.Payload.(*questionCommit))
	case EventQuestionCommitRetry:
		a.retryQuestionCommit(evt.Payload.(*questionCommit))
	case EventUserMessage:
		a.handleUserMessage(evt)
	case eventResponsesSteerResult:
		a.handleResponsesSteerResult(evt.Payload.(responsesSteerResult))
	case eventResponsesSteerState:
		a.handleResponsesSteerLifecycle(evt.Payload.(responsesSteerLifecycleResult))
	case EventAppendContext:
		a.handleAppendContext(evt)
	case EventScriptNotification:
		if payload, ok := evt.Payload.(scriptNotificationEvent); ok {
			a.handleScriptNotificationEvent(payload)
		}
	case EventLLMResponse:
		a.handleLLMResponse(evt)
	case EventLLMFallbackBoundary:
		a.handleLLMFallbackBoundary(evt)
	case EventLLMRetryBoundary:
		a.handleLLMRetryBoundary(evt)
	case eventProgressNoticeDispatch:
		if payload, ok := evt.Payload.(progressNoticeDispatchEvent); ok && payload.sessionEpoch == a.sessionEpoch {
			a.confirmProgressNotice(payload.turn)
		}
	case EventRefreshReductionStats:
		a.handleRefreshReductionStats()
	case EventToolResult:
		a.handleToolResult(evt)
	case EventTurnCancelled:
		a.handleTurnCancelled(evt)
	case EventTurnCancelRequested:
		a.handleTurnCancelRequested(evt)
	case EventAgentError:
		a.handleAgentError(evt)
	case EventSessionControl:
		if a.prepareQuestionSessionSwitch(evt) {
			return
		}
		a.cancelMemoryOrganization()
		a.cancelMCPAuthorizations()
		a.handleSessionControlEvent(evt)
	case EventModelPoolSwitch:
		a.handleModelPoolSwitchEvent(evt)
	case eventRequestUsage:
		a.handleRequestUsage(evt.Payload.(requestUsagePayload))
	case EventNativeReceipt:
		a.handleNativeReceipt(evt)
	case EventMCPAuthControl:
		a.handleMCPAuthControlEvent(evt)
	case EventMCPAuthProgress:
		a.handleMCPAuthProgressEvent(evt)
	case EventMCPAuthDone:
		a.handleMCPAuthDoneEvent(evt)
	case EventMCPControl:
		a.handleMCPControlEvent(evt)
	case EventMCPControlDone:
		a.handleMCPControlDoneEvent(evt)
	case EventAgentDone:
		a.handleAgentDone(evt)
	case EventAgentNotify:
		a.handleAgentNotify(evt)
	case EventEscalate:
		a.handleEscalate(evt)
	case EventSubAgentMailbox:
		a.handleSubAgentMailboxEvent(evt)
	case EventSubAgentStateChanged:
		a.handleSubAgentStateChangedEvent(evt)
	case EventSubAgentIdleNudgesExhausted:
		a.handleSubAgentIdleNudgesExhaustedEvent(evt)
	case EventSubAgentCloseRequested:
		a.handleSubAgentCloseRequestedEvent(evt)
	case EventSubAgentProgressUpdated:
		a.handleSubAgentProgressUpdatedEvent(evt)
	case EventSubAgentSendMessage:
		a.handleSubAgentSendMessageEvent(evt)
	case EventSubAgentStop:
		a.handleSubAgentStopEvent(evt)
	case eventWorkflowTaskChanged:
		a.handleWorkflowTaskChangedEvent(evt.Payload.(workflowTaskEvent))
	case eventWorkflowDispatchRetry:
		a.handleWorkflowDispatchRetry(evt.Payload.(workflowDispatchRetry))
	case eventWorkflowApproval:
		r := evt.Payload.(workflowApprovalResult)
		if a.workflowAdapter.approvals[r.key] != r.entry {
			break
		}
		r.entry.ready, r.entry.err = true, r.err
		fallthrough
	case eventWorkflowCapacity:
		a.dispatchWorkflowRuns()
	case eventWorkflowControl:
		a.handleWorkflowControlEvent(evt)
	case eventExternalNavigationReady:
		ready, ok := evt.Payload.(externalNavigationReady)
		if !ok {
			break
		}
		if ready.epoch == a.recoverySessionEpoch() {
			ready.resume()
		} else if ready.superseded != nil {
			// Another switch replaced the session while the workers exited, so
			// this wait no longer owns the navigation. Tell its caller instead of
			// leaving it blocked on a reply that can never arrive.
			ready.superseded()
		}
	case EventSubAgentLifecycleSweep:
		if !a.admissionPaused.Load() {
			a.resumeTakeoverTasks()
			// The periodic sweep is also the reclaim/retry net for owned
			// mailbox residue once every worker is gone (see
			// hasSubAgentLifecycleSweepCandidates): drain first so a queued
			// descendant mailbox still wakes an idle or waiting_descendant
			// owner before the WaitingOwner expiry below could cancel it, and
			// stranded terminal-owner mailboxes route to the main inbox
			// instead of waiting for the next user message. waiting_owner stays
			// paused; its parent reply drains that owner's queue.
			a.drainRunnableMailboxWork()
			a.sweepSubAgentLifecycle()
		}
	case EventAgentLog:
		a.handleAgentLog(evt)
	case EventSubAgentRequestBoundary:
		a.handleSubAgentRequestBoundary(evt)
	case EventJobFinished:
		a.handleJobFinished(evt)
	case EventContinue:
		a.mailboxDeliveryPaused.Store(false)
		a.handleContinueFromContext("")
	case EventLoopAssessment:
		a.handleLoopAssessment(evt)
	case eventDirectoryInstructionsPrepared:
		a.handleDirectoryInstructionsPrepared(evt)
	case EventCompactionReady:
		a.handleCompactionReady(evt)
	case EventCompactionFailed:
		a.handleCompactionFailed(evt)
	case EventCompactionCancel:
		a.handleCompactionCancel()
	case EventCompactionOversizeSuspend:
		a.handleCompactionOversizeSuspend(evt)
	default:
		log.Warnf("unknown event type in agent dispatch type=%v seq=%v", evt.Type, evt.Seq)
	}
}

// sendEvent queues events from asynchronous producers. Once the primary
// channel and bounded overflow are full, producers wait for capacity or
// shutdown. Main-loop handlers must use queueLoopEvent so they never wait on
// capacity that only the loop itself can release.
func (a *MainAgent) sendEvent(evt Event) bool {
	return a.sendEventUntil(evt, nil)
}

// sendEventUntil preserves event ordering while allowing request admission to
// stop when its caller is cancelled. A nil done channel waits until shutdown.
func (a *MainAgent) sendEventUntil(evt Event, done <-chan struct{}) bool {
	for {
		select {
		case <-done:
			return false
		case <-a.stoppingCh:
			return false
		default:
		}
		a.eventMu.Lock()
		if a.trySendEventLocked(evt) {
			a.eventMu.Unlock()
			return true
		}
		a.eventBackpressure.Add(1)
		a.eventMu.Unlock()
		select {
		case <-a.eventSpaceCh:
		case <-done:
			return false
		case <-a.stoppingCh:
			return false
		}
	}
}

func (a *MainAgent) queueLoopEvent(evt Event) {
	if assessment, ok := evt.Payload.(*LoopAssessment); ok && evt.Type == EventLoopAssessment {
		assessment.Target, assessment.WorkID = a.InputDeliveryTarget(), a.delivery.currentWorkID
		if a.turn != nil {
			assessment.TurnEpoch = a.turn.Epoch
		}
	}
	if !a.started.Load() {
		a.sendEvent(evt)
		return
	}
	a.eventMu.Lock()
	if a.coalesceQueuedEventLocked(a.loopEvents, evt) {
		a.eventCoalesced.Add(1)
		a.eventMu.Unlock()
		return
	}
	if len(a.loopEvents) >= a.loopEventLimit {
		if idx := firstCoalescibleEventIndex(a.loopEvents); idx >= 0 {
			a.loopEvents = append(a.loopEvents[:idx], a.loopEvents[idx+1:]...)
			a.eventCoalesced.Add(1)
		} else {
			// Loop-owned causal follow-ups cannot block waiting for capacity that
			// only this goroutine can release, and dropping one would corrupt tool
			// or mailbox ordering. Preserve it and surface the invariant breach.
			log.Errorf("main-loop follow-up event reserve exceeded limit=%v type=%v", a.loopEventLimit, evt.Type)
		}
	}
	evt = a.sequenceEvent(evt)
	a.loopEvents = append(a.loopEvents, evt)
	a.updateEventOverflowPeakLocked()
	a.eventMu.Unlock()
	a.wakeDeferredEvents()
}

func firstCoalescibleEventIndex(queue []Event) int {
	for i := range queue {
		if coalescibleEventType(queue[i].Type) {
			return i
		}
	}
	return -1
}

func (a *MainAgent) sequenceEvent(evt Event) Event {
	if evt.Seq == 0 {
		evt.Seq = a.eventSeq.Add(1)
	}
	return evt
}

func (a *MainAgent) wakeDeferredEvents() {
	select {
	case a.eventWakeCh <- struct{}{}:
	default:
	}
}

func (a *MainAgent) popQueuedEvent() (Event, bool) {
	a.eventMu.Lock()
	defer a.eventMu.Unlock()
	select {
	case evt := <-a.eventCh:
		a.signalEventSpace()
		return evt, true
	default:
	}
	if len(a.deferredEvents) == 0 && len(a.loopEvents) == 0 {
		return Event{}, false
	}
	useLoop := len(a.deferredEvents) == 0 || len(a.loopEvents) > 0 && a.loopEvents[0].Seq < a.deferredEvents[0].Seq
	var evt Event
	if useLoop {
		evt = a.loopEvents[0]
		a.loopEvents[0] = Event{}
		a.loopEvents = a.loopEvents[1:]
	} else {
		evt = a.deferredEvents[0]
		a.deferredEvents[0] = Event{}
		a.deferredEvents = a.deferredEvents[1:]
		a.signalEventSpace()
	}
	if len(a.deferredEvents) > 0 || len(a.loopEvents) > 0 {
		a.wakeDeferredEvents()
	}
	return evt, true
}

func (a *MainAgent) hasDeferredEvents() bool {
	a.eventMu.Lock()
	defer a.eventMu.Unlock()
	return len(a.deferredEvents) > 0 || len(a.loopEvents) > 0
}

func (a *MainAgent) signalEventSpace() {
	select {
	case a.eventSpaceCh <- struct{}{}:
	default:
	}
}

func (a *MainAgent) updateEventOverflowPeakLocked() {
	depth := uint64(len(a.deferredEvents) + len(a.loopEvents))
	for {
		peak := a.eventOverflowPeak.Load()
		if depth <= peak || a.eventOverflowPeak.CompareAndSwap(peak, depth) {
			return
		}
	}
}

func (a *MainAgent) coalesceQueuedEventLocked(queue []Event, evt Event) bool {
	if !coalescibleEventType(evt.Type) {
		return false
	}
	for i, q := range slices.Backward(queue) {
		if coalescibleEventsMatch(q, evt) {
			copy(queue[i:], queue[i+1:])
			queue[len(queue)-1] = a.sequenceEvent(evt)
			return true
		}
	}
	return false
}

func coalescibleEventType(t string) bool {
	switch t {
	case EventSubAgentProgressUpdated:
		return true
	default:
		return false
	}
}

// coalescibleEventsMatch reports whether a queued event would be replaced by
// the incoming one. Field comparison avoids building a key string per queued
// event per send while progress events stream.
func coalescibleEventsMatch(queued, evt Event) bool {
	switch evt.Type {
	case EventSubAgentProgressUpdated:
		return queued.Type == evt.Type && queued.SourceID == evt.SourceID
	default:
		return false
	}
}

type EventQueueStats struct {
	OverflowCurrent uint64
	OverflowPeak    uint64
	Coalesced       uint64
	Backpressure    uint64
}

func (a *MainAgent) EventQueueStats() EventQueueStats {
	a.eventMu.Lock()
	current := len(a.deferredEvents) + len(a.loopEvents)
	a.eventMu.Unlock()
	return EventQueueStats{
		OverflowCurrent: uint64(current),
		OverflowPeak:    a.eventOverflowPeak.Load(),
		Coalesced:       a.eventCoalesced.Load(),
		Backpressure:    a.eventBackpressure.Load(),
	}
}

func (a *MainAgent) emitGlobalIdleIfReady() bool {
	if a.deliveryPreventsGlobalIdle() {
		a.globalIdle.Store(false)
		return false
	}
	if a.sessionExecutionPaused() {
		return false
	}
	a.drainRunnableMailboxWork()
	// Real work is marked when a MainAgent or SubAgent turn starts. Queued
	// automatic work keeps the agent from going idle but cannot create a
	// completion notification on its own.
	if a.currentTurn() != nil || a.loopKeepsMainBusy() || a.hasActiveSubAgentWork() {
		a.globalIdle.Store(false)
		return false
	}
	if a.hasQueuedAutomaticWork() {
		a.globalIdle.Store(false)
		return false
	}
	if a.remindMainOfStalledRequests() {
		a.globalIdle.Store(false)
		return false
	}
	a.parkQuiescentSubAgents()
	if !a.globalIdle.CompareAndSwap(false, true) {
		return false
	}
	workEpoch := a.realWorkEpoch.Load()
	suppress := workEpoch == a.lastIdleWorkEpoch
	a.lastIdleWorkEpoch = workEpoch
	a.emitInteractiveToTUI(a.parentCtx, GlobalIdleEvent{
		SuppressUserNotification: suppress,
		RunningJobs:              tools.PendingWakeJobs(a.SessionDir()),
	})
	a.fireHookBackground(a.parentCtx, hook.OnIdle, a.lastIdleTurnID.Load(), map[string]any{})
	return true
}

func (a *MainAgent) drainRunnableMailboxWork() {
	if a.sessionExecutionPaused() {
		return
	}
	if a.mailboxDeliveryPaused.Load() {
		return
	}
	a.retryWaitingJobWakes()
	if a.currentTurn() == nil {
		a.drainSubAgentInbox()
	}
	a.drainQueuedOwnedSubAgentMailboxes()
	if a.currentTurn() == nil {
		// Forwarding a settled owner's mailbox into the main inbox does not
		// start delivery on its own. Drain again so the forwarded message
		// does not have to wait for another event to wake main.
		a.drainSubAgentInbox()
	}
}

func (a *MainAgent) drainQueuedOwnedSubAgentMailboxes() {
	// The owner-queue maps are shared with TUI-facing goroutines, so the owner
	// scan runs under subAgentMailboxIDsMu; the per-owner drains claim and
	// mutate the queues under the same lock internally.
	//
	// This runs on every dispatched event, so the no-work common case must not
	// allocate scan containers.
	a.subAgentMailboxIDsMu.Lock()
	empty := len(a.ownedSubAgentMailboxes) == 0 && len(a.ownedMailboxSpool) == 0
	var ownerIDs []string
	var seenOwners map[string]struct{}
	if !empty {
		ownerIDs = make([]string, 0, len(a.ownedSubAgentMailboxes))
		seenOwners = make(map[string]struct{}, len(a.ownedSubAgentMailboxes)+len(a.ownedMailboxSpool))
	}
	for ownerID, queued := range a.ownedSubAgentMailboxes {
		if len(queued) == 0 {
			continue
		}
		// Any non-empty owner queue is a drain candidate, progress-only
		// included: routing decides what is deliverable now (a parked owner's
		// progress stays queued), so the scan must not pre-filter by kind or a
		// later transition (owner rehydrated or settled) would have no trigger.
		ownerIDs = append(ownerIDs, ownerID)
		seenOwners[ownerID] = struct{}{}
	}
	for ownerID, queued := range a.ownedMailboxSpool {
		if len(queued) == 0 {
			continue
		}
		if _, seen := seenOwners[ownerID]; !seen {
			ownerIDs = append(ownerIDs, ownerID)
		}
	}
	a.subAgentMailboxIDsMu.Unlock()
	for _, ownerID := range ownerIDs {
		a.drainOwnedSubAgentMailboxes(ownerID)
	}
}

// hasQueuedAutomaticWork reports work the agent will start on its own. The
// durable pendingCompactionResume is deliberately absent: once no turn is
// running, nothing consumes it automatically. It stays recorded so a restore
// or an explicit continue resumes on its instruction, while a running
// compaction that may still apply it is covered by IsCompactionRunning.
func (a *MainAgent) hasQueuedAutomaticWork() bool {
	return len(a.eventCh) > 0 ||
		a.hasDeferredEvents() ||
		(!a.pendingUserDrainSuspended && len(a.pendingUserMessages) > 0) ||
		a.hasRunnableMailboxWork() ||
		strings.TrimSpace(a.pendingRecoveryPrompt) != "" ||
		strings.TrimSpace(a.pendingAutoContinuePrompt) != "" ||
		strings.TrimSpace(a.pendingAutoContinueReplayPrompt) != "" ||
		a.IsCompactionRunning() ||
		a.mcpTransitionActive.Load()
}

func (a *MainAgent) hasRunnableMailboxWork() bool {
	if a.mailboxDeliveryPaused.Load() {
		return false
	}
	// The main-inbox queues, the staged batch, and the owner-queue maps are
	// all shared with the TUI-facing manual-delivery path, so the whole state
	// scan runs under subAgentMailboxIDsMu; spooled message reloads (which
	// take the same lock through the consumed check) happen on the claimed
	// copies below.
	a.subAgentMailboxIDsMu.Lock()
	// The main-inbox spool queues (spoolUrgent/spoolNormal) are deliberately
	// not counted: any spooled row that can actually be delivered is drained
	// (and opens a turn) before global idle is judged, so counting it here
	// would only risk suppressing idle for rows the drain would surface.
	pendingMainWork := len(a.subAgentInbox.urgent) > 0 || len(a.subAgentInbox.normal) > 0 ||
		len(a.pendingSubAgentMailboxes) > 0 || len(a.activeSubAgentMailboxes) > 0 ||
		a.activeSubAgentMailbox != nil
	// A main-inbox progress snapshot is a wake candidate: progress/notice is
	// delivered to an idle main (see stageNextSubAgentMailboxBatch), so while
	// one is pending the main must not report full idle. The check only runs
	// between turns, and every snapshot is routable to the main and consumed
	// by the next drain, so it cannot suppress global idle indefinitely.
	// deferredProgress is deliberately not counted: a delivery there waits on a
	// cooldown-gated retry, and counting it would keep the main from ever
	// reaching global idle. The periodic lifecycle sweep is what keeps that
	// retry alive (see hasSubAgentLifecycleSweepCandidates).
	pendingProgress := len(a.subAgentInbox.progress) > 0 || len(a.subAgentInbox.progressQueue) > 0 || len(a.subAgentInbox.progressPending) > 0
	// Only owned messages that are routable right now count as pending mailbox
	// work. A message spooled under a parked owner that this mailbox cannot
	// wake (for example one not addressed by the owner's own descendant) is
	// temporarily unroutable: routing refuses it on every drain, so counting it
	// here would suppress global idle forever.
	// Only non-progress messages can be routable work (the loop below skips
	// progress), and progress snapshots dominate owner queues during bursts,
	// so filtering during the copy keeps the per-event clone small. The copy
	// exists because routability checks run after the lock is released.
	queuedMsgs := make([]SubAgentMailboxMessage, 0)
	for _, queued := range a.ownedSubAgentMailboxes {
		for _, msg := range queued {
			if msg.Kind != SubAgentMailboxKindProgress {
				queuedMsgs = append(queuedMsgs, msg)
			}
		}
	}
	spooledIDs := make([]string, 0)
	for _, spooled := range a.ownedMailboxSpool {
		spooledIDs = append(spooledIDs, spooled...)
	}
	a.subAgentMailboxIDsMu.Unlock()
	if pendingMainWork || pendingProgress {
		return true
	}
	for _, msg := range queuedMsgs {
		if msg.Kind != SubAgentMailboxKindProgress && a.ownedMailboxMessageRoutable(msg) {
			return true
		}
	}
	for _, messageID := range spooledIDs {
		msg, found, err := a.loadSpooledMailbox(messageID)
		if err != nil || !found || msg == nil {
			// A message that cannot even be reloaded is not actionable work;
			// drainOwnedSubAgentMailboxes drops or keeps it on the same
			// verdict, so it must not suppress global idle either.
			continue
		}
		if msg.Kind != SubAgentMailboxKindProgress && a.ownedMailboxMessageRoutable(*msg) {
			return true
		}
	}
	return false
}

func reliableOutputEventLog(evt AgentEvent) (string, []any, bool) {
	switch e := evt.(type) {
	case SessionTransferEvent:
		return "TUI output channel full, waiting to deliver session transfer", []any{"transfer_id", e.Status.TransferID, "state", e.Status.State}, true
	case SessionPendingInputsUpdatedEvent:
		return "TUI output channel full, waiting to deliver pending input acknowledgement", nil, true
	case InputQueueChangedEvent, InputQueueOperationResultEvent:
		return "TUI output channel full, waiting to deliver input queue state", nil, true
	case InputResultEvent:
		return "TUI output channel full, waiting to deliver input result", []any{"request_id", e.RequestID}, true
	case AgentActivityEvent:
		if e.Type == ActivityIdle {
			return "", nil, false
		}
		return "TUI output channel full, waiting to deliver agent activity event", []any{
			"activity", e.Type,
			"agent_id", e.AgentID,
		}, true
	case ToolCallUpdateEvent:
		if !e.ArgsStreamingDone {
			return "", nil, false
		}
		return "TUI output channel full, waiting to deliver tool-arg completion event", []any{
			"event_type", fmt.Sprintf("%T", evt),
			"tool_id", e.ID,
		}, true
	case CompactionStatusEvent:
		if e.Status == CompactionStatusProgress {
			return "", nil, false
		}
		return "TUI output channel full, waiting to deliver compaction status event", []any{
			"event_type", fmt.Sprintf("%T", evt),
			"status", e.Status,
		}, true
	case WorkflowRunChangedEvent:
		return "TUI output channel full, waiting to deliver workflow progress", []any{"run_id", e.Progress.RunID}, true
	case SubAgentDisplayChangedEvent, QuestionWaitStateEvent, QuestionStateEvent, QuestionTranscriptEvent, QuestionOperationResultEvent, ToolCallStartEvent, ToolCallDiscardEvent, ToolCallExecutionEvent, ToolResultEvent, SessionRestoredEvent, MainSessionPersistedEvent, WorkDirChangedEvent, SessionTitleChangedEvent, PendingDraftConsumedEvent, ForkSessionEvent, ErrorEvent, AgentStatusEvent, AgentStartedEvent, AgentNotifyEvent, MailboxQueuedEvent, MailboxDeliveryDroppedEvent, MailboxDeliveryResolvedEvent, MailboxTranscriptAppendedEvent, BackgroundResultAppendedEvent, AgentDoneEvent, GlobalIdleEvent, NotificationEvent, InfoEvent, ToastEvent, AssistantMessageEvent, LoopNoticeEvent, LoopStateChangedEvent, YoloModeChangedEvent, RunningModelChangedEvent, ContextNoticeEvent, ContextNoticeClearedEvent, ProgressNoticeEvent, LSPFollowupEvent, AgentTranscriptRebuiltEvent, StreamSegmentEndedEvent, StreamTextCommitEvent, SubAgentInputDeliveryEvent, ConfirmResolvedEvent, ToolAskPolicyDeniedEvent, ModelPoolSelectionChangedEvent:
		return "TUI output channel full, waiting to deliver critical event", []any{
			"event_type", fmt.Sprintf("%T", evt),
		}, true
	default:
		return "", nil, false
	}
}

func outputEventType(evt AgentEvent) string {
	if evt == nil {
		return "<nil>"
	}
	return reflect.TypeOf(evt).String()
}

func (a *MainAgent) shouldLogDroppedOutputEvent(eventType string, now time.Time) (bool, int) {
	a.outputDropLogMu.Lock()
	defer a.outputDropLogMu.Unlock()
	if a.outputDropLogLastByType == nil {
		a.outputDropLogLastByType = make(map[string]time.Time)
	}
	if a.outputDropLogSuppressedByType == nil {
		a.outputDropLogSuppressedByType = make(map[string]int)
	}
	last := a.outputDropLogLastByType[eventType]
	if last.IsZero() || now.Sub(last) >= outputDropLogMinInterval {
		suppressed := a.outputDropLogSuppressedByType[eventType]
		a.outputDropLogSuppressedByType[eventType] = 0
		a.outputDropLogLastByType[eventType] = now
		return true, suppressed
	}
	a.outputDropLogSuppressedByType[eventType]++
	return false, 0
}

func (a *MainAgent) emitReliableToTUI(evt AgentEvent, warnMsg string, warnAttrs ...any) {
	a.outputMu.RLock()
	if a.outputClosed.Load() {
		a.outputMu.RUnlock()
		return
	}
	select {
	case a.outputCh <- evt:
		a.outputMu.RUnlock()
		return
	default:
		a.outputMu.RUnlock()
		log.Warnf("%s attrs=%v", warnMsg, warnAttrs)
	}
	select {
	case <-a.stoppingCh:
		return
	default:
	}
	a.outputMu.RLock()
	if a.outputClosed.Load() {
		a.outputMu.RUnlock()
		return
	}
	select {
	case a.outputCh <- evt:
		a.outputMu.RUnlock()
	case <-a.stoppingCh:
		a.outputMu.RUnlock()
	}
}

// emitToTUI sends an AgentEvent to the output channel. Most events are
// best-effort and may be dropped when the channel is full so streaming and
// tool execution goroutines never block on UI throughput. The events whose
// reliableOutputEventLog branch matches are instead delivered with blocking
// semantics guarded by stoppingCh; reliableOutputEventLog is the single source
// of truth for that set, so this comment does not enumerate it. This is safe to
// call from any goroutine.
func (a *MainAgent) emitToTUI(evt AgentEvent) {
	if a.shuttingDown.Load() {
		return
	}
	switch e := evt.(type) {
	case StreamTextEvent:
		if strings.TrimSpace(e.AgentID) != "" && !a.shouldEmitSubAgentStreaming(e.AgentID) {
			return
		}
	case StreamThinkingDeltaEvent:
		if strings.TrimSpace(e.AgentID) != "" && !a.shouldEmitSubAgentStreaming(e.AgentID) {
			return
		}
	case StreamThinkingEvent:
		if strings.TrimSpace(e.AgentID) != "" && !a.shouldEmitSubAgentStreaming(e.AgentID) {
			return
		}
	case StreamTextCommitEvent:
		// A card created while focused can survive a focus switch. An empty
		// commit only retracts that card; it cannot create unfocused output.
		if e.Text != "" && strings.TrimSpace(e.AgentID) != "" && !a.shouldEmitSubAgentStreaming(e.AgentID) {
			return
		}
	}
	if warnMsg, warnAttrs, ok := reliableOutputEventLog(evt); ok {
		a.emitReliableToTUI(evt, warnMsg, warnAttrs...)
		return
	}
	select {
	case <-a.stoppingCh:
		return
	default:
	}
	a.outputMu.RLock()
	defer a.outputMu.RUnlock()
	if a.outputClosed.Load() {
		return
	}
	select {
	case a.outputCh <- evt:
	default:
		eventType := outputEventType(evt)
		if shouldLog, suppressed := a.shouldLogDroppedOutputEvent(eventType, time.Now()); shouldLog {
			if suppressed > 0 {
				log.Warnf("TUI output channel full, dropping event event_type=%v suppressed_since_last=%v", eventType, suppressed)
			} else {
				log.Warnf("TUI output channel full, dropping event event_type=%v", eventType)
			}
		}
	}
}

func (a *MainAgent) shouldEmitSubAgentStreaming(agentID string) bool {
	if strings.TrimSpace(agentID) == "" {
		return true
	}
	if focused := a.focusedAgent.Load(); focused != nil {
		return focused.instanceID == agentID
	}
	a.focusedTaskMu.RLock()
	focusedTaskID := a.focusedTaskID
	a.focusedTaskMu.RUnlock()
	if focusedTaskID != "" {
		if worker, ok := a.subs.runtimeByTaskID(focusedTaskID).(*externalWorker); ok {
			return worker.instanceID == agentID
		}
	}
	return false
}

// emitInteractiveToTUI sends a reliable interactive event.
// to the output channel with blocking semantics. Unlike emitToTUI, it will wait
// for space in the channel, but respects ctx cancellation and stoppingCh to avoid
// blocking forever during shutdown.
func (a *MainAgent) emitInteractiveToTUI(ctx context.Context, evt AgentEvent) error {
	select {
	case <-a.stoppingCh:
		return ErrAgentShutdown
	default:
	}
	a.outputMu.RLock()
	defer a.outputMu.RUnlock()
	if a.outputClosed.Load() {
		return ErrAgentShutdown
	}
	select {
	case a.outputCh <- evt:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-a.stoppingCh:
		return ErrAgentShutdown
	}
}
