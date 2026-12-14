package agent

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/keakon/chord/internal/identity"
	"github.com/keakon/chord/internal/recovery"
)

type deliveryOperation struct {
	admittedBeforePause bool
	userIntentApplied   bool
	failed              func(error)
	loadOnly            bool
	acceptedOrder       int64
	submit              *SubmitInput
	update              *UpdateInput
	delete              *DeleteInput
	control             *QueueControl
	inputID             string
	resumePermitted     func() bool
	mutate              func(*recovery.InputDeliveryState) error
	finish              func()
	syncTranscript      bool
	// barrier orders finish behind every earlier delivery operation without
	// changing the queue: no apply, no revision bump, no durable write.
	barrier bool
}

func (op *deliveryOperation) identity() (string, InputTarget) {
	switch {
	case op.submit != nil:
		return op.submit.OperationID, op.submit.Target
	case op.update != nil:
		return op.update.OperationID, op.update.Target
	case op.delete != nil:
		return op.delete.OperationID, op.delete.Target
	case op.control != nil:
		return op.control.OperationID, op.control.Target
	default:
		return "", InputTarget{}
	}
}

type deliveryCommit struct {
	owner  *recoveryOwnership
	op     *deliveryOperation
	state  *recovery.InputDeliveryState
	err    error
	loaded bool
}

func (a *MainAgent) publishInputDelivery() {
	live := make(map[string]bool)
	if state := a.delivery.committed; state != nil {
		for _, input := range state.Inputs {
			live[input.InputID] = true
		}
	}
	for _, op := range a.delivery.pending {
		live[op.inputID] = true
	}
	if op := a.delivery.inflight; op != nil {
		live[op.inputID] = true
	}
	for id := range a.delivery.acceptedOrders {
		if !live[id] {
			delete(a.delivery.acceptedOrders, id)
		}
	}
	a.delivery.viewVersion++
	snapshot := &InputQueueSnapshot{Target: a.InputDeliveryTarget(), ViewVersion: a.delivery.viewVersion, State: a.delivery.committed.Clone(), RestoredHeld: a.delivery.restoredHeld}
	if a.delivery.environmentError != "" {
		snapshot.Blocked = a.delivery.environmentError
	}
	if a.delivery.loading {
		snapshot.Blocked = "Restored input queue is being reconciled"
	}
	if a.delivery.persistenceError != nil {
		snapshot.Blocked = a.delivery.persistenceError.Error()
	}
	a.delivery.snapshot.Store(snapshot)
	a.emitToTUI(InputQueueChangedEvent{Snapshot: snapshot.Clone()})
}

func (a *MainAgent) emitDeliveryResult(op *deliveryOperation, result string, err error) {
	id, target := op.identity()
	event := InputQueueOperationResultEvent{OperationID: id, Target: target, InputID: op.inputID, Result: result}
	if state := a.delivery.committed; state != nil {
		event.QueueRevision = state.Revision
		for _, input := range state.Inputs {
			if input.InputID == op.inputID {
				event.ItemRevision = input.Revision
			}
		}
	}
	if err != nil {
		event.Reason = err.Error()
	}
	if id != "" {
		a.emitToTUI(event)
	}
	if op.submit != nil && op.submit.RequestID != "" {
		status := InputQueued
		if result == InputQueueUnknown {
			status = InputUnknown
		} else if result != InputQueueCommitted {
			status = InputRejected
		}
		a.emitToTUI(InputResultEvent{Target: &target, RequestID: op.submit.RequestID, Status: status, Message: event.Reason, InputID: event.InputID, Revision: event.ItemRevision, QueueRevision: event.QueueRevision})
	}
}

func (a *MainAgent) startNextDeliveryOperation() {
	if a.delivery.inflight != nil || len(a.delivery.pending) == 0 {
		return
	}
	op := a.delivery.pending[0]
	owner := a.currentRecoveryOwnership()
	if owner == nil || owner.manager == nil {
		a.delivery.pending = a.delivery.pending[1:]
		a.rejectDeliveryOperation(op, InputQueueRejected, fmt.Errorf("durable input queue requires session storage"))
		a.startNextDeliveryOperation()
		return
	}
	if previous := a.delivery.owner; previous != nil && previous.epoch == owner.epoch && previous.dir == owner.dir {
		a.delivery.owner = owner
	}
	if a.delivery.owner != owner {
		a.delivery.inflight = op
		transcript := a.ctxMgr.Snapshot()
		liveWorkID := ""
		if a.turn != nil {
			liveWorkID = a.turn.DeliveryWorkID
		} else if a.pause.restored && a.pause.takeover != nil {
			a.recoverySnapshotMu.Lock()
			if checkpoint := a.pause.checkpoint; checkpoint != nil && checkpoint.ResumeMain != nil {
				liveWorkID = checkpoint.ResumeMain.WorkID
			}
			a.recoverySnapshotMu.Unlock()
		}
		a.outputWg.Go(func() {
			state, err := owner.manager.LoadInputDelivery()
			if err == nil && state != nil {
				restored := recovery.ReconcileInputDelivery(state, transcript, liveWorkID)
				state, err = owner.manager.SaveInputDelivery(state.Revision, restored)
			}
			a.sendEvent(Event{Type: eventInputDeliveryCommitted, Payload: deliveryCommit{owner: owner, op: op, state: state, err: err, loaded: true}})
		})
		return
	}
	a.delivery.pending = a.delivery.pending[1:]
	if op == a.delivery.permit && a.sessionExecutionPaused() {
		// The target will reacquire the permit for the original active work.
		// A claim or staged input doesn't by itself authorize dispatch.
		a.delivery.permit = nil
		a.startNextDeliveryOperation()
		return
	}
	if a.delivery.persistenceError != nil {
		a.rejectDeliveryOperation(op, InputQueueUnknown, a.delivery.persistenceError)
		a.startNextDeliveryOperation()
		return
	}
	if op.barrier {
		// Settle through the event loop rather than inline so finish never
		// re-enters whoever queued the barrier.
		a.delivery.inflight = op
		committed := a.delivery.committed
		a.outputWg.Go(func() {
			a.sendEvent(Event{Type: eventInputDeliveryCommitted, Payload: deliveryCommit{owner: owner, op: op, state: committed}})
		})
		return
	}
	if a.delivery.committed == nil && op.submit != nil && a.immediateDispatchEligible(op, op.submit) {
		// Loading an absent queue at startup must not turn an ordinary idle
		// send into the first durable queue transaction. A submit that is not
		// immediately dispatchable (cancel-covered, busy, paused) stays durable
		// instead: re-dispatching it here would loop forever.
		a.handleDeliveryOperation(op)
		return
	}
	state := a.delivery.committed.Clone()
	if state == nil {
		state = &recovery.InputDeliveryState{SessionID: filepath.Base(owner.dir)}
	}
	base := state.Revision
	var err error
	if op.mutate != nil {
		err = op.mutate(state)
	} else {
		err = a.applyDeliveryOperation(op, state)
	}
	if err != nil {
		result := InputQueueRejected
		if errors.Is(err, recovery.ErrInputDeliveryConflict) {
			result = InputQueueConflict
		}
		a.rejectDeliveryOperation(op, result, err)
		a.startNextDeliveryOperation()
		return
	}
	pruneDeliveryWorks(state, a.delivery.currentWorkID, a.pause.takeoverMain)
	state.Revision++
	if err := recovery.ValidateInputDelivery(state, state.SessionID); err != nil {
		a.rejectDeliveryOperation(op, InputQueueRejected, err)
		a.startNextDeliveryOperation()
		return
	}
	a.delivery.inflight = op
	pump := a.persist
	stop := a.stoppingCh
	a.outputWg.Go(func() {
		var err error
		if op.syncTranscript {
			err = pump.syncMainTranscript(owner.manager, stop)
		}
		var committed *recovery.InputDeliveryState
		if err == nil {
			committed, err = owner.manager.SaveInputDelivery(base, state)
		}
		a.sendEvent(Event{Type: eventInputDeliveryCommitted, Payload: deliveryCommit{owner: owner, op: op, state: committed, err: err}})
	})
}

func (p *persistencePump) syncMainTranscript(manager *recovery.RecoveryManager, stop <-chan struct{}) error {
	barrier := make(chan struct{})
	if p == nil || !p.enqueue(persistEntry{barrier: barrier}, stop) {
		return errPersistenceQueueUnavailable
	}
	select {
	case <-barrier:
		if err := p.strictError(manager); err != nil {
			return err
		}
		return manager.SyncMessages(identity.MainAgentID)
	case <-stop:
		return errPersistenceStopping
	}
}

func (a *MainAgent) handleDeliveryCommitted(commit deliveryCommit) {
	if a.delivery.inflight != commit.op {
		return
	}
	a.delivery.inflight = nil
	published := false
	if a.currentRecoveryOwnership() != commit.owner {
		a.emitDeliveryResult(commit.op, InputQueueUnknown, fmt.Errorf("input queue session changed; refresh its state"))
		a.delivery.owner = nil
		a.startNextDeliveryOperation()
		return
	}
	a.delivery.owner = commit.owner
	// Only a session restore marks the load as loading; a reload after a
	// storage recovery keeps inputs the user submitted live runnable.
	restoring := commit.loaded && a.delivery.loading
	if commit.loaded {
		a.delivery.loading = false
	}
	if commit.err != nil {
		a.delivery.persistenceError = commit.err
		a.notePersistenceFailure(commit.err)
		if commit.loaded && len(a.delivery.pending) > 0 {
			a.delivery.pending = a.delivery.pending[1:]
		}
		result := InputQueueRejected
		if _, ok := errors.AsType[*recovery.InputDeliveryCommitUnknownError](commit.err); ok {
			result = InputQueueUnknown
		}
		a.emitDeliveryResult(commit.op, result, commit.err)
		if commit.op.failed != nil {
			commit.op.failed(commit.err)
		}
	} else {
		a.delivery.committed = commit.state
		if commit.loaded {
			a.delivery.persistenceError = nil
		}
		if commit.loaded && commit.op.loadOnly && len(a.delivery.pending) > 0 {
			a.delivery.pending = a.delivery.pending[1:]
		}
		if restoring {
			// Reconciliation can return claimed rows to the queue, so the hold
			// follows the reconciled state rather than the file read at restore.
			a.delivery.restoredHeld = deliveryHasQueuedInput(commit.state)
		}
		if !commit.loaded {
			if commit.op.mutate == nil && !commit.op.barrier {
				a.delivery.environmentError = ""
			}
			if commit.op.submit != nil {
				// A new submission is the user re-engaging with the session.
				a.delivery.restoredHeld = false
			}
			if commit.op.submit != nil && commit.op.submit.DeliveryPolicy == recovery.InputDeliveryNextRequest {
				if !a.sessionExecutionPaused() {
					a.resumePendingUserDrain()
				}
				if !a.cancelCoversAcceptedOrder(commit.op.acceptedOrder) {
					a.mailboxDeliveryPaused.Store(false)
				}
			}
			if commit.op.update != nil && commit.op.acceptedOrder > 0 {
				// Saving edited content is a new user intent: refresh the row's
				// accepted order so an earlier cancel watermark cannot retire it,
				// and release the drain that cancellation parked. A policy-only
				// update carries no order and leaves both untouched.
				if a.delivery.acceptedOrders == nil {
					a.delivery.acceptedOrders = make(map[string]int64)
				}
				a.delivery.acceptedOrders[commit.op.inputID] = commit.op.acceptedOrder
				a.delivery.restoredHeld = false
				policy := recovery.InputDeliveryPolicy("")
				for _, input := range commit.state.Inputs {
					if input.InputID != commit.op.inputID {
						continue
					}
					policy = input.DeliveryPolicy
					break
				}
				if policy == recovery.InputDeliveryNextRequest && !a.cancelCoversAcceptedOrder(commit.op.acceptedOrder) && !a.sessionExecutionPaused() {
					a.resumePendingUserDrain()
					a.mailboxDeliveryPaused.Store(false)
				}
				if (a.turn == nil || a.turn.Ctx.Err() != nil) && policy == recovery.InputDeliveryNextRequest && !a.cancelCoversAcceptedOrder(commit.op.acceptedOrder) {
					// A request or permit bound to the cancelled turn can no
					// longer resume. Drop it and advance explicitly; otherwise
					// resumeDeliveryRequest consumes the stale boundary without
					// scheduling another attempt.
					if request := a.delivery.request; request != nil && (a.turn == nil || request.turnID == a.turn.ID) {
						a.delivery.request = nil
					}
					if permit := a.delivery.permit; permit != nil && !permit.resumePermitted() {
						a.delivery.permit = nil
					}
					a.queueLoopEvent(Event{Type: eventInputDeliveryAdvance})
				} else if policy == recovery.InputDeliveryNextRequest && !a.cancelCoversAcceptedOrder(commit.op.acceptedOrder) {
					if a.turn == nil && !a.sessionExecutionPaused() && len(a.delivery.pending) == 0 && a.delivery.inflight == nil {
						a.queueLoopEvent(Event{Type: eventInputDeliveryAdvance})
					} else if a.turn != nil && a.turn.Ctx.Err() != nil {
						a.queueLoopEvent(Event{Type: eventInputDeliveryAdvance})
					}
				}
			}
			// The TUI decides its notice from the snapshot it can read when this
			// result arrives, so publish the settled queue before the result. A
			// later publish would leave the reader racing the agent's event loop.
			a.publishInputDelivery()
			published = true
			a.emitDeliveryResult(commit.op, InputQueueCommitted, nil)
			if commit.op.finish != nil {
				commit.op.finish()
			}
		}
	}
	if !published {
		a.publishInputDelivery()
	}
	a.startNextDeliveryOperation()
	if a.pause.confirmAfterDelivery != nil && a.delivery.inflight == nil && len(a.delivery.pending) == 0 {
		confirmation := *a.pause.confirmAfterDelivery
		a.pause.confirmAfterDelivery = nil
		if commit.err != nil {
			confirmation.reply <- fmt.Errorf("reconcile takeover input delivery: %w", commit.err)
		} else {
			a.confirmSessionTakeover(confirmation)
		}
	}
	if a.delivery.inflight == nil && len(a.delivery.pending) == 0 && a.delivery.persistenceError == nil && a.turn == nil && a.compactionState.readyDraft != nil {
		a.applyReadyDraft()
	}
	a.resumeDeliveryRequest()
}

func (a *MainAgent) rejectDeliveryOperation(op *deliveryOperation, result string, err error) {
	a.emitDeliveryResult(op, result, err)
	if op.mutate != nil && op.failed == nil {
		a.delivery.persistenceError = err
		a.publishInputDelivery()
	}
	if op.failed != nil {
		op.failed(err)
	}
}
