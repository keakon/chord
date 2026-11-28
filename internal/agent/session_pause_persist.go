package agent

import (
	"fmt"
	"slices"

	"github.com/keakon/chord/internal/recovery"
)

// A pending mailbox row is not recoverable from the spool until its append
// succeeds. Settle these rows on the owner loop, without consuming them.
func (a *MainAgent) persistSessionPauseMailbox() error {
	a.subAgentMailboxIDsMu.Lock()
	inbox := &a.subAgentInbox
	var pending []SubAgentMailboxMessage
	for _, queue := range [][]SubAgentMailboxMessage{inbox.urgent, inbox.normal, inbox.progressQueue} {
		for _, msg := range queue {
			if msg.persistPending {
				pending = append(pending, msg)
			}
		}
	}
	a.subAgentMailboxIDsMu.Unlock()
	slices.SortStableFunc(pending, func(a, b SubAgentMailboxMessage) int { return a.CreatedAt.Compare(b.CreatedAt) })
	for _, msg := range pending {
		err := a.retrySubAgentMailboxAppend(&msg)
		a.subAgentMailboxIDsMu.Lock()
		for _, queue := range [][]SubAgentMailboxMessage{inbox.urgent, inbox.normal, inbox.progressQueue} {
			for i := range queue {
				if queue[i].MessageID == msg.MessageID {
					queue[i].persistPending, queue[i].persistFailure = msg.persistPending, msg.persistFailure
				}
			}
		}
		if progress, ok := inbox.progress[msg.AgentID]; ok && progress.MessageID == msg.MessageID {
			progress.persistPending, progress.persistFailure = msg.persistPending, msg.persistFailure
			inbox.progress[msg.AgentID] = progress
		}
		a.subAgentMailboxIDsMu.Unlock()
		if err != nil {
			return fmt.Errorf("persist mailbox message %s before releasing session: %w", msg.MessageID, err)
		}
	}
	return nil
}

func (a *MainAgent) saveInitialSessionPause(cmd *sessionPauseCommand, checkpoint *recovery.SessionPauseCheckpoint, snapshot *recovery.SessionSnapshot) {
	err := a.captureSubPauseInputs(checkpoint)
	manager := a.recoveryManager()
	if err == nil && manager == nil {
		err = fmt.Errorf("session pause has no recovery manager")
	}
	if err == nil {
		checkpoint.PendingInputs, err = manager.PersistPendingInputs(checkpoint.PendingInputs)
	}
	if err == nil {
		a.recoverySnapshotMu.Lock()
		a.pause.checkpoint = checkpoint.Clone()
		snapshot.Pause = checkpoint.Clone()
		err = manager.SaveSnapshot(snapshot)
		a.recoverySnapshotMu.Unlock()
	}
	// Preserve accepted inputs independently before checking transcript writes.
	// Capture runs after each owner has queued its staged input writes, so this
	// barrier covers them without waiting for active requests to finish. Restore
	// derives staging from the log if a crash interrupts either persistence step.
	if err == nil {
		err = a.persist.sessionPauseBarrier()
	}
	if err == nil {
		err = a.persist.strictError(manager)
	}
	if err == nil {
		err = syncSessionDurabilityBarrier(manager)
	}
	a.sendEvent(Event{Type: eventSessionPauseCheckpoint, Payload: sessionPauseResult{command: cmd, checkpoint: checkpoint, err: err}})
}

func (a *MainAgent) drainSubPauseInputs(checkpoint *recovery.SessionPauseCheckpoint, stopped map[*SubAgent]SubSessionPauseCapture) error {
	// An admitted tool may delegate another task while the session drains.
	// Join all owners before the last capture stops any of them.
	drained := make(map[*SubAgent]bool)
	var owners []*SubAgent
	for {
		before := len(owners)
		for _, sub := range a.subs.snapshotSubAgents() {
			if _, captured := stopped[sub]; captured {
				continue
			}
			if drained[sub] {
				continue
			}
			if _, err := sub.DrainSessionPause(a.parentCtx); err != nil {
				if a.subAgentByID(sub.instanceID) != sub {
					continue
				}
				return fmt.Errorf("drain task %s: %w", sub.taskID, err)
			}
			drained[sub] = true
			owners = append(owners, sub)
		}
		if len(owners) == before {
			break
		}
	}
	for _, sub := range owners {
		sub.closePauseContextAdmission()
		capture, err := sub.DrainSessionPause(a.parentCtx)
		if err != nil {
			if a.subAgentByID(sub.instanceID) != sub {
				continue
			}
			return fmt.Errorf("capture drained task %s: %w", sub.taskID, err)
		}
		if err := sub.StopAfterSessionPause(a.parentCtx); err != nil {
			return fmt.Errorf("stop drained task %s: %w", sub.taskID, err)
		}
		stopped[sub] = capture
	}
	for _, capture := range stopped {
		for _, p := range capture.PendingInputs {
			checkpoint.PendingInputs = append(checkpoint.PendingInputs, pendingPauseInput(p, capture.TaskID))
		}
		if !capture.Interrupted {
			checkpoint.ResumeTasks = append(checkpoint.ResumeTasks, capture.TaskID)
		}
	}
	return nil
}

func (a *MainAgent) saveFinalSessionPause(checkpoint *recovery.SessionPauseCheckpoint) {
	// This is an owner-loop barrier after every sub producer has stopped and
	// before the immutable snapshot leaves the loop.
	a.sessionExecutionGate().Freeze()
	a.pause.saving = true
	checkpoint.CheckpointComplete = true
	checkpoint.PendingInputs = deduplicatePauseInputs(checkpoint.PendingInputs)
	slices.SortStableFunc(checkpoint.PendingInputs, comparePauseInputs)
	a.setSessionPauseStatus(func(s *recovery.SessionPauseStatus) {
		s.State = recovery.SessionPauseSaving
		s.PendingInputCount = len(checkpoint.PendingInputs) + a.managedDeliveryInputCount()
		s.CheckpointID = checkpoint.CheckpointID
	})
	snapshot := a.buildRecoverySnapshot()
	snapshot.Pause = checkpoint.Clone()
	a.pause.finalSnapshot = snapshot
	// The retry snapshot remains immutable on the owner loop. Persistence
	// replaces attachment references only in its worker-owned copy.
	workerSnapshot := *snapshot
	workerSnapshot.Pause = snapshot.Pause.Clone()
	snapshot = &workerSnapshot
	go func() {
		err := a.sealSessionPauseProducers()
		if a.walltime != nil {
			a.walltime.flush()
		}
		if err == nil {
			err = a.flushSessionPausePersistence()
		}
		manager := a.recoveryManager()
		if err == nil && manager == nil {
			err = fmt.Errorf("session pause has no recovery writer")
		}
		if err == nil {
			err = syncSessionDurabilityBarrier(manager)
		}
		if err == nil {
			a.recoverySnapshotMu.Lock()
			var inputs []recovery.PendingInput
			inputs, err = manager.PersistPendingInputs(checkpoint.PendingInputs)
			if err == nil {
				checkpoint.PendingInputs = inputs
				a.pause.checkpoint = checkpoint.Clone()
				snapshot.Pause = checkpoint.Clone()
				err = manager.SaveSnapshot(snapshot)
			}
			a.recoverySnapshotMu.Unlock()
		}
		if err == nil {
			a.shuttingDown.Store(true)
			a.closePersistLoopUntil(nil)
			<-a.persist.done
			err = a.persist.strictError(manager)
			if err == nil {
				err = a.persist.rememberSessionPauseCloseFailure(manager.Close())
			}
			if err == nil && a.usageLedger != nil {
				err = a.persist.rememberSessionPauseCloseFailure(a.usageLedger.Close())
			}
			if err == nil {
				err = a.persist.rememberSessionPauseCloseFailure(a.persist.strictError(manager))
			}
		}
		if err == nil {
			a.clearRecoveryManagerIf(manager)
		}
		a.sendEvent(Event{Type: eventSessionPauseSaved, Payload: sessionPauseResult{checkpoint: checkpoint, err: err}})
	}()
}

func deduplicatePauseInputs(inputs []recovery.PendingInput) []recovery.PendingInput {
	seen := make(map[string]int, len(inputs))
	out := inputs[:0]
	for _, input := range inputs {
		if i, ok := seen[input.InputID]; ok {
			if input.Revision > out[i].Revision {
				out[i] = input
			}
			continue
		}
		seen[input.InputID] = len(out)
		out = append(out, input)
	}
	return out
}
