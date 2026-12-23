package agent

import (
	"strings"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/recovery"
)

const maxOversizeRecoveryAttempts = 2

func clonePendingCompactionResume(state *recovery.PendingCompactionResume) *recovery.PendingCompactionResume {
	if state == nil {
		return nil
	}
	copy := *state
	return &copy
}

// cloneModelDrivenProposalSnapshot returns a shallow copy of the proposal
// snapshot carried through a restore, so the loaded state never aliases the
// session file's decoded object.
func cloneModelDrivenProposalSnapshot(state *recovery.ModelDrivenProposalSnapshot) *recovery.ModelDrivenProposalSnapshot {
	if state == nil {
		return nil
	}
	copy := *state
	return &copy
}

func (a *MainAgent) snapshotPendingCompactionResume() *recovery.PendingCompactionResume {
	if a == nil {
		return nil
	}
	if state := clonePendingCompactionResume(a.pendingCompactionResume); state != nil {
		return state
	}
	if a.turn == nil || (!a.turn.InLengthRecovery && a.turn.OversizeRecoveryCount == 0) {
		return nil
	}
	state := &recovery.PendingCompactionResume{}
	if a.turn.InLengthRecovery {
		state.Kind = string(compactionResumeLengthRecovery)
		state.Mode = compactionResumeModeResume
		state.RecoveryPrompt = strings.TrimSpace(a.pendingRecoveryPrompt)
		if state.RecoveryPrompt == "" {
			state.RecoveryPrompt = lengthRecoveryPrompt(a.turn.LastTruncatedToolName)
		}
	}
	if a.turn.OversizeRecoveryCount > 0 {
		if state.Kind == "" {
			state.Kind = string(compactionResumeAutoContinue)
		}
		state.OversizeRetryCount = a.turn.OversizeRecoveryCount
		state.OversizeSuspended = true
		state.UserIntent, _ = a.latestRecoverableUserIntent()
		if strings.TrimSpace(state.Mode) == "" {
			state.Mode = a.chooseCompactionResumeMode(state.UserIntent)
		}
	}
	if state.Kind == "" && strings.TrimSpace(state.RecoveryPrompt) == "" && strings.TrimSpace(state.UserIntent) == "" && state.OversizeRetryCount == 0 && !state.OversizeSuspended {
		return nil
	}
	return state
}

func (a *MainAgent) setPendingCompactionResume(state *recovery.PendingCompactionResume) {
	if a == nil {
		return
	}
	a.pendingCompactionResume = clonePendingCompactionResume(state)
}

func (a *MainAgent) clearPendingCompactionResume() {
	if a == nil {
		return
	}
	a.pendingCompactionResume = nil
}

func (a *MainAgent) syncPendingCompactionResumeSnapshot() {
	if a == nil || a.recoveryManager() == nil || a.shuttingDown.Load() {
		return
	}
	a.setPendingCompactionResume(a.snapshotPendingCompactionResume())
	a.saveRecoverySnapshot()
}

func (a *MainAgent) armOversizeAutoContinueResume() {
	if a == nil {
		return
	}
	intent, found := a.latestRecoverableUserIntent()
	state := &recovery.PendingCompactionResume{
		Kind:               string(compactionResumeAutoContinue),
		UserIntent:         intent,
		OversizeRetryCount: 0,
	}
	state.Mode = a.chooseCompactionResumeMode(state.UserIntent)
	if !found &&
		!a.hasQueuedUserInputForRecovery() &&
		!a.hasPendingToolSideEffectsForRecovery() &&
		!a.hasOutstandingMailboxPressureForRecovery() {
		state.AwaitUserInput = true
	}
	if a.turn != nil {
		state.OversizeRetryCount = a.turn.OversizeRecoveryCount
	}
	a.setPendingCompactionResume(state)
	a.syncPendingCompactionResumeSnapshot()
}

func (a *MainAgent) armLengthRecoveryResume(prompt string) {
	if a == nil {
		return
	}
	state := &recovery.PendingCompactionResume{
		Kind:           string(compactionResumeLengthRecovery),
		Mode:           compactionResumeModeResume,
		RecoveryPrompt: strings.TrimSpace(prompt),
	}
	a.setPendingCompactionResume(state)
	a.syncPendingCompactionResumeSnapshot()
}

// armModelDrivenAutoContinueResume records the durable resume intent for a
// model-driven checkpoint that was just applied. The in-process continuation
// resumes the same turn through a transient notice that dies with the process,
// so without this the intent would live only in memory: a crash before that
// continuation's response lands would restore a session holding a bare
// checkpoint and no instruction to continue on it. Mirrors
// armOversizeAutoContinueResume; the next successful main response retires it.
func (a *MainAgent) armModelDrivenAutoContinueResume() {
	if a == nil {
		return
	}
	intent, _ := a.latestRecoverableUserIntent()
	state := &recovery.PendingCompactionResume{
		Kind:       string(compactionResumeAutoContinue),
		UserIntent: intent,
	}
	state.Mode = a.chooseCompactionResumeMode(state.UserIntent)
	a.setPendingCompactionResume(state)
	a.syncPendingCompactionResumeSnapshot()
}

func (a *MainAgent) applyPendingCompactionResumeOverlays(state *recovery.PendingCompactionResume) {
	if a == nil {
		return
	}
	if state == nil {
		state = a.pendingCompactionResume
	}
	state = clonePendingCompactionResume(state)
	if state == nil {
		return
	}
	if state.AwaitUserInput {
		state.Kind = string(compactionResumeIdle)
		state.Mode = ""
		state.UserIntent = ""
	}
	if a.compactionResumeSuperseded(state) {
		// The newer request already leads the transcript; quoting the
		// recorded one as the latest request would steer the model back.
		state.Mode = compactionResumeModeResume
		state.UserIntent = ""
	}
	if strings.TrimSpace(state.Mode) == "" {
		state.Mode = a.chooseCompactionResumeMode(state.UserIntent)
	}
	switch compactionContinuationKind(strings.TrimSpace(state.Kind)) {
	case compactionResumeLengthRecovery:
		if prompt := strings.TrimSpace(state.RecoveryPrompt); prompt != "" {
			a.pendingRecoveryPrompt = prompt
		}
	case compactionResumeAutoContinue, compactionResumeMainLLM:
		a.pendingAutoContinuePrompt = autoContinuePrompt()
		switch strings.TrimSpace(state.Mode) {
		case compactionResumeModeReplayUserIntent:
			if replay := autoContinueReplayPrompt(strings.TrimSpace(state.UserIntent)); replay != "" {
				a.pendingAutoContinueReplayPrompt = replay
			}
		case compactionResumeModeResume, compactionResumeModeSyntheticContinue, "":
			// Resume/synthetic continue intentionally do not replay the prior user
			// turn as a transient user overlay. Resume relies on the compacted
			// transcript plus any queued input/mailbox updates; synthetic continue
			// keeps the task moving without risking side-effectful user-turn replay.
		}
	}
}

// compactionResumeSuperseded reports whether a user request newer than the one
// the resume intent recorded has reached the transcript, such as a message sent
// after the checkpoint's continuation failed. The intent then describes work
// the user has moved past. An intent recorded without a request, or a
// transcript whose latest request was compacted away, is not superseded: there
// is no newer request to prove it.
func (a *MainAgent) compactionResumeSuperseded(state *recovery.PendingCompactionResume) bool {
	if a == nil || state == nil {
		return false
	}
	recorded := strings.TrimSpace(state.UserIntent)
	if recorded == "" {
		return false
	}
	latest, found := a.latestRecoverableUserIntent()
	return found && latest != recorded
}

func (a *MainAgent) applyPendingCompactionResumeOverlaysForContinue() {
	if a == nil || a.pendingCompactionResume == nil {
		return
	}
	state := clonePendingCompactionResume(a.pendingCompactionResume)
	if state == nil {
		return
	}
	if a.compactionResumeSuperseded(state) {
		// A newer request settled without retiring the intent (it failed or
		// was cancelled before a response landed). Continuing resumes that
		// request from the transcript, not the checkpoint's continuation.
		log.Infof("dropping superseded compaction resume intent kind=%v mode=%v", state.Kind, state.Mode)
		a.clearPendingCompactionResume()
		a.saveRecoverySnapshot()
		return
	}
	a.applyPendingCompactionResumeOverlays(state)
	if state.OversizeRetryCount > 0 {
		a.newTurnOversizeRecoveryCount = state.OversizeRetryCount
	}
	a.clearPendingCompactionResume()
	a.saveRecoverySnapshot()
}
