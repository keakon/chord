package agent

import (
	"context"
	"crypto/rand"
	"fmt"
	"slices"
	"strings"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/recovery"
)

type takeoverConfirmation struct {
	activation recovery.TakeoverActivation
	reply      chan error
}

type takeoverConfirmationResult struct {
	takeoverConfirmation
	checkpoint *recovery.SessionPauseCheckpoint
	err        error
}

func (a *MainAgent) takeoverActivation(id recovery.TakeoverCheckpointIdentity) recovery.TakeoverActivation {
	target := a.InputDeliveryTarget()
	return recovery.TakeoverActivation{TakeoverCheckpointIdentity: id, TargetRuntimeID: target.RuntimeID, TargetSessionEpoch: target.SessionEpoch}
}

func (a *MainAgent) ConfirmSessionTakeover(ctx context.Context, activation recovery.TakeoverActivation) error {
	req := takeoverConfirmation{activation: activation, reply: make(chan error, 1)}
	if !a.sendEventUntil(Event{Type: eventSessionTakeoverConfirm, Payload: req}, ctx.Done()) {
		if err := ctx.Err(); err != nil {
			return err
		}
		return ErrAgentShutdown
	}
	select {
	case err := <-req.reply:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-a.stoppingCh:
		return ErrAgentShutdown
	}
}

func (a *MainAgent) confirmSessionTakeover(req takeoverConfirmation) {
	expected := a.pause.takeover
	if expected == nil || req.activation != a.takeoverActivation(*expected) || a.sessionLock == nil || a.shuttingDown.Load() {
		req.reply <- pauseError("target_not_ready", "takeover confirmation does not match the installed target")
		return
	}
	if !a.pause.restored {
		if a.sessionExecutionPaused() {
			req.reply <- pauseError("target_not_ready", "the target is transferring again")
			return
		}
		req.reply <- nil
		return
	}
	if a.pause.resumeSaving || a.pause.confirmAfterDelivery != nil {
		req.reply <- pauseError("target_not_ready", "takeover confirmation is already being saved")
		return
	}
	if a.delivery.persistenceError != nil && a.delivery.inflight == nil && len(a.delivery.pending) == 0 {
		// An earlier reconciliation failed before activation. A new explicit
		// confirmation may reload, but must not use a stale queue revision.
		a.delivery.owner = nil
	}
	a.initializeInputDelivery()
	if a.delivery.inflight != nil || len(a.delivery.pending) != 0 {
		a.pause.confirmAfterDelivery = &req
		return
	}
	if err := a.delivery.persistenceError; err != nil {
		req.reply <- fmt.Errorf("reconcile takeover input delivery: %w", err)
		return
	}
	a.recoverySnapshotMu.Lock()
	checkpoint := a.pause.checkpoint.Clone()
	a.recoverySnapshotMu.Unlock()
	manager := a.recoveryManager()
	if manager == nil || !checkpoint.MatchesTakeover(*expected) {
		req.reply <- pauseError("target_not_ready", "the takeover checkpoint is not writable")
		return
	}
	checkpoint.Paused = false
	checkpoint.ActivationConfirmed = true
	if work := checkpoint.ResumeMain; work != nil {
		if work.WorkID == "" {
			work.WorkID = rand.Text()
		}
		if deliveryWorkSettled(a.delivery.committed, work.WorkID) {
			checkpoint.ResumeMain = nil
			checkpoint.MainWaitingForQuestions = false
		} else if err := a.prepareContextContinuation(true); err != nil {
			req.reply <- fmt.Errorf("prepare takeover continuation: %w", err)
			return
		}
	}
	checkpoint.ResumeTasks = slices.DeleteFunc(checkpoint.ResumeTasks, func(id string) bool {
		return !canContinueTakeoverTask(a.taskRecordByTaskID(id))
	})
	a.pause.resumeSaving = true
	a.outputWg.Go(func() {
		a.recoverySnapshotMu.Lock()
		// A producer can write a fresher snapshot after the owner built its
		// copy. Changing only Pause preserves that producer's committed state.
		latest, err := manager.Recover()
		if err == nil {
			latest.Pause = checkpoint.Clone()
			err = manager.SaveSnapshot(latest)
		}
		if err == nil {
			a.pause.checkpoint = checkpoint.Clone()
		}
		a.recoverySnapshotMu.Unlock()
		a.sendEvent(Event{Type: eventSessionTakeoverConfirmed, Payload: takeoverConfirmationResult{takeoverConfirmation: req, checkpoint: checkpoint, err: err}})
	})
}

func (a *MainAgent) finishSessionTakeoverConfirmation(result takeoverConfirmationResult) {
	if a.pause.takeover == nil || result.activation != a.takeoverActivation(*a.pause.takeover) {
		result.reply <- pauseError("target_not_ready", "target changed before takeover confirmation")
		return
	}
	a.pause.resumeSaving = false
	if result.err != nil {
		a.notePersistenceFailure(result.err)
		result.reply <- fmt.Errorf("save takeover confirmation: %w", result.err)
		return
	}
	if err := a.sessionExecutionGate().Resume(); err != nil {
		result.reply <- err
		return
	}
	a.pause.restored = false
	a.pause.inputMu.Lock()
	a.pause.inputClosed = false
	a.pause.inputMu.Unlock()
	a.setSessionPauseStatus(func(s *recovery.SessionPauseStatus) { s.State = "running" })
	a.pause.takeoverTasks = slices.Clone(result.checkpoint.ResumeTasks)
	a.pause.takeoverPending.Store(len(a.pause.takeoverTasks) != 0)
	a.parkRestoredControlInputs()
	if work := result.checkpoint.ResumeMain; work != nil {
		a.pause.takeoverMain = new(*work)
		a.delivery.currentWorkID, a.delivery.currentOrigin = work.WorkID, work.Origin
		if result.checkpoint.MainWaitingForQuestions {
			if a.questions.paused {
				a.resumeQuestionWork()
			}
			a.resumeRequiredQuestionWork()
			if a.questions.waiting {
				a.emitActivity(identity.MainAgentID, ActivityWaitingInput, "Waiting for required answers")
			}
		} else {
			a.startTransferredMainWork(work.WorkID)
		}
	} else {
		a.questions.waiting = false
		a.questionWaiting.Store(len(a.questions.waits) > 0)
		// An idle source can still have durable mailbox results from draining.
		// Restore its delivery policy without starting unrelated queued inputs.
		hold := result.checkpoint.MailboxDeliveryHold
		a.mailboxDeliveryPaused.Store(hold != "")
		a.mailboxRestoreHeld = hold == recovery.MailboxHoldRestore
	}
	a.resumeTakeoverTasks()
	a.reconcileWorkflowRuns()
	result.reply <- nil
}

func (a *MainAgent) startTransferredMainWork(workID string) {
	a.releaseRestoredHold()
	a.mailboxDeliveryPaused.Store(false)
	a.continueMainFromContext(workID, true)
}

func (a *MainAgent) saveTakeoverQuestionWait(workID string, waiting bool) error {
	return a.updateTakeoverCheckpoint(a.recoverySessionEpoch(), func(p *recovery.SessionPauseCheckpoint) bool {
		if p.ResumeMain == nil || p.ResumeMain.WorkID != workID || p.MainWaitingForQuestions == waiting {
			return false
		}
		p.MainWaitingForQuestions = waiting
		return true
	})
}

func (a *MainAgent) retireMainTakeoverWork(workID string) {
	if work := a.pause.takeoverMain; work == nil || work.WorkID != workID {
		return
	}
	if err := a.updateTakeoverCheckpoint(a.recoverySessionEpoch(), func(p *recovery.SessionPauseCheckpoint) bool {
		if p.ResumeMain == nil || p.ResumeMain.WorkID != workID {
			return false
		}
		p.ResumeMain = nil
		p.MainWaitingForQuestions = false
		return true
	}); err != nil {
		a.notePersistenceFailure(err)
		return
	}
	a.pause.takeoverMain = nil
}

func (a *MainAgent) retireSubTakeoverTask(epoch uint64, taskID string) {
	if err := a.updateTakeoverCheckpoint(epoch, func(p *recovery.SessionPauseCheckpoint) bool {
		i := slices.Index(p.ResumeTasks, taskID)
		if i < 0 {
			return false
		}
		p.ResumeTasks = slices.Delete(p.ResumeTasks, i, i+1)
		return true
	}); err != nil {
		a.notePersistenceFailure(err)
	}
}

// Task owners also use this boundary after establishing a durable outcome.
func (a *MainAgent) updateTakeoverCheckpoint(epoch uint64, update func(*recovery.SessionPauseCheckpoint) bool) error {
	a.recoverySnapshotMu.Lock()
	defer a.recoverySnapshotMu.Unlock()
	owner := a.currentRecoveryOwnership()
	if owner == nil || owner.epoch != epoch {
		return nil
	}
	p := a.pause.checkpoint.Clone()
	if p == nil || !p.ActivationConfirmed || !update(p) {
		return nil
	}
	manager := owner.manager
	snap, err := manager.Recover()
	if err != nil {
		return fmt.Errorf("load takeover checkpoint for retirement: %w", err)
	}
	snap.Pause = p
	if err := manager.SaveSnapshot(snap); err != nil {
		return fmt.Errorf("save takeover continuation retirement: %w", err)
	}
	a.pause.checkpoint = p
	return nil
}

func (a *MainAgent) parkRestoredControlInputs() {
	runnable := a.pendingUserMessages[:0]
	for _, p := range a.pendingUserMessages {
		if strings.HasPrefix(strings.TrimSpace(p.Content), "/") {
			a.pause.parkedInputs[identity.MainAgentID] = append(a.pause.parkedInputs[identity.MainAgentID], p)
		} else {
			runnable = append(runnable, p)
		}
	}
	a.pendingUserMessages = runnable
}

func deliveryWorkSettled(state *recovery.InputDeliveryState, id string) bool {
	if state == nil {
		return false
	}
	for _, work := range state.Works {
		if work.WorkID == id {
			return work.Outcome != recovery.DeliveryWorkActive
		}
	}
	return false
}

func (a *MainAgent) resumeTakeoverTasks() {
	if !a.pause.takeoverPending.Load() || a.sessionExecutionPaused() || a.admissionPaused.Load() || a.shuttingDown.Load() {
		return
	}
	markers := a.takeoverTaskMarkers()
	remaining := a.pause.takeoverTasks[:0]
	for _, id := range a.pause.takeoverTasks {
		record := a.taskRecordByTaskID(id)
		if !slices.Contains(markers, id) || !canContinueTakeoverTask(record) {
			continue
		}
		if existing := a.subAgentByTaskID(id); existing != nil {
			if !existing.continueAfterTakeover() {
				remaining = append(remaining, id)
			}
			continue
		}
		if cap(a.sem) > 0 && len(a.sem) >= cap(a.sem) {
			remaining = append(remaining, id)
			continue
		}
		sub, _, _, err := a.getOrRehydrateTask(record)
		if err != nil {
			log.Warnf("could not resume transferred task task_id=%v error=%v", id, err)
			remaining = append(remaining, id)
			continue
		}
		if !sub.continueAfterTakeover() {
			remaining = append(remaining, id)
		}
	}
	a.pause.takeoverTasks = remaining
	a.pause.takeoverPending.Store(len(remaining) != 0)
}

func (a *MainAgent) takeoverTaskMarkers() []string {
	a.recoverySnapshotMu.Lock()
	defer a.recoverySnapshotMu.Unlock()
	if p := a.pause.checkpoint; p != nil {
		return slices.Clone(p.ResumeTasks)
	}
	return nil
}

func canContinueTakeoverTask(record *DurableTaskRecord) bool {
	if record == nil || record.ExternalSession != nil {
		return false
	}
	switch SubAgentState(record.State) {
	case SubAgentStateIdle, SubAgentStateRunning:
		return true
	default:
		return false
	}
}
