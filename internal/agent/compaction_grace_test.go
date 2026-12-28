package agent

import (
	"strings"
	"testing"

	"github.com/keakon/chord/internal/analytics"
	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

// graceTestAgent returns an agent with compact_context visible whose usage
// sits at the given fraction of a 0.8-threshold budget. The pressure reminder
// is marked delivered for the current window, modeling the gradual climb that
// justifies a grace countdown: a crossing whose window never delivered the
// reminder reads as abrupt and bypasses the grace outright.
func graceTestAgent(t *testing.T, usage float64) *MainAgent {
	t.Helper()
	a := newTestMainAgent(t, t.TempDir())
	const budget = 1000000
	a.ctxMgr = ctxmgr.NewManagerWithTokenBudgets(budget, budget, budget, 0, 0.8)
	a.ctxMgr.UpdateFromUsage(message.TokenUsage{InputTokens: int(budget * usage)})
	a.modelDrivenCompactionEnabled.Store(true)
	a.tools.Register(tools.NewCompactContextTool(tools.CompactContextValidator{ContinuationStateMaxTokens: CompactContinuationStateMaxTokens}))
	a.requestBatches.reserve(a.sessionEpoch, 0) // batch 1 = last completed request
	a.notePressureStage(pressureStageReminded, a.currentOverlayWindowKey())
	a.syncOverlayWindowClaim(&a.overlayClaims.reminder, a.currentOverlayWindowKey())
	a.overlayClaims.mu.Lock()
	a.overlayClaims.reminder.delivered = true
	a.overlayClaims.mu.Unlock()
	return a
}

func TestCompactionGraceDefersTwoBatchesThenExpires(t *testing.T) {
	t.Parallel()
	a := graceTestAgent(t, 0.85)
	snapshot := a.ctxMgr.Snapshot()

	// First crossing: grace starts on the current batch and the imminent
	// notice is queued exactly once.
	if !a.usageDrivenCompactionGraceDefers(snapshot) {
		t.Fatal("first crossing with compact_context visible must defer the compaction start")
	}
	if a.compactionGraceStartBatch != 1 {
		t.Fatalf("grace start batch = %d, want 1", a.compactionGraceStartBatch)
	}
	notice := a.pendingCompactionImminent
	if notice == "" || !strings.Contains(notice, "compact_context") || notice != compactionThresholdNoticeText ||
		strings.Contains(notice, "<system-reminder>") || strings.Contains(notice, "</system-reminder>") {
		t.Fatalf("imminent notice = %q, want bare text naming compact_context and the 2-request window", notice)
	}
	// The retention semantics must stay in this notice: the checkpoint wrapper
	// states them too, but the model only reads that after the switch, so
	// dropping them here leaves it deciding whether to checkpoint while it
	// still reads compaction as a reset.
	if !strings.Contains(notice, "archived history files") {
		t.Fatalf("imminent notice = %q, want the post-compaction retention semantics", notice)
	}
	a.pendingCompactionImminent = ""

	// Same batch again (the request was cancelled before dispatch and is
	// being retried): still deferred, and the notice is re-queued with the
	// full window still ahead (the notice is sticky for the grace, so a
	// retried request that never saw it is not left silent).
	if !a.usageDrivenCompactionGraceDefers(snapshot) {
		t.Fatal("same-batch re-gate must still defer")
	}
	if a.pendingCompactionImminent != compactionThresholdNoticeText {
		t.Fatalf("same-batch re-queue must carry the same threshold text, got %q", a.pendingCompactionImminent)
	}

	// One batch later: still inside the grace, and the countdown now reports
	// the true remaining request.
	a.requestBatches.reserve(a.sessionEpoch, 1) // batch 2
	if !a.usageDrivenCompactionGraceDefers(snapshot) {
		t.Fatal("one batch into the grace must still defer")
	}
	if a.pendingCompactionImminent != compactionThresholdNoticeText {
		t.Fatalf("second-round notice must keep stable text until first delivery, got %q", a.pendingCompactionImminent)
	}

	// Two batches later: expired — compaction starts and the window is spent.
	a.requestBatches.reserve(a.sessionEpoch, 2) // batch 3
	if a.usageDrivenCompactionGraceDefers(snapshot) {
		t.Fatal("grace must expire after minCompactionGracePeriodBatches")
	}
	if !a.compactionGraceExhausted || a.compactionGraceStartBatch != 0 {
		t.Fatalf("expired grace must mark the window exhausted, got exhausted=%v start=%d", a.compactionGraceExhausted, a.compactionGraceStartBatch)
	}
	// Same window, another crossing: no second grace.
	if a.usageDrivenCompactionGraceDefers(snapshot) {
		t.Fatal("an exhausted window must not re-open the grace")
	}

	// A fresh window (durable apply / session switch / model change) re-arms.
	a.clearCompactionGrace()
	if !a.usageDrivenCompactionGraceDefers(snapshot) {
		t.Fatal("a cleared window must grant the grace again")
	}
}

func TestCheckpointPressureNoticesSharePreparationContract(t *testing.T) {
	for _, audience := range []contextPressureAudience{contextPressureAudienceMain, contextPressureAudienceWorker} {
		for _, notice := range []string{
			buildContextPressureReminderTextFor(audience),
			compactionThresholdNoticeTextFor(audience),
		} {
			if strings.Count(notice, contextCheckpointPreparation) != 1 {
				t.Fatal("pressure notices must share one self-contained preparation contract")
			}
			for _, protected := range []string{
				"not a cancellation request",
				"does not itself cancel, stop, or reassign independent delegated tasks or background jobs",
				"preserve their task IDs, current status, and completed results",
				"Cancel them only when the latest user goal or the task state itself requires it.",
			} {
				if !strings.Contains(notice, protected) {
					t.Fatalf("pressure notice must include protection %q, got %q", protected, notice)
				}
			}
		}
	}
}

func TestCheckpointPressureUrgencyEscalates(t *testing.T) {
	for _, test := range []struct {
		name      string
		audience  contextPressureAudience
		finalOnly string
	}{
		{
			name: "main", audience: contextPressureAudienceMain,
			finalOnly: "Skip the checkpoint only when every part of the latest user request is done and only the final response remains.",
		},
		{
			name: "worker", audience: contextPressureAudienceWorker,
			finalOnly: "Skip the checkpoint only when every part of the delegated task is done and only the final report remains.",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			reminder := buildContextPressureReminderTextFor(test.audience)
			warning := compactionThresholdNoticeTextFor(test.audience)
			if !strings.Contains(reminder, "prepare the checkpoint as soon as possible; do not continue the current task or begin unrelated work.") {
				t.Fatalf("approaching-threshold notice must prioritize checkpoint preparation, got %q", reminder)
			}
			if !strings.Contains(warning, "prepare the checkpoint immediately; do not continue the current task or begin unrelated work.") {
				t.Fatalf("reached-threshold notice must prioritize checkpoint preparation, got %q", warning)
			}
			for _, notice := range []string{reminder, warning} {
				_, action, ok := strings.Cut(notice, "\n")
				if !ok {
					t.Fatalf("pressure notice must separate its heading from the action contract, got %q", notice)
				}
				finalOnlyPrefix := test.finalOnly + " " + test.audience.inputWait + "Otherwise "
				if !strings.HasPrefix(action, finalOnlyPrefix) {
					t.Fatalf("pressure notice must enter the Otherwise checkpoint path immediately after its final-only exception, got %q", notice)
				}
				for _, protected := range []string{
					"not a cancellation request",
					"does not itself cancel, stop, or reassign independent delegated tasks or background jobs",
					"preserve their task IDs, current status, and completed results",
					"Cancel them only when the latest user goal or the task state itself requires it.",
				} {
					if !strings.Contains(notice, protected) {
						t.Fatalf("pressure notice must state %q, got %q", protected, notice)
					}
				}
				if !strings.Contains(notice, test.finalOnly) {
					t.Fatalf("pressure notice must allow skipping only when the task is complete and only its final deliverable remains, got %q", notice)
				}
				if !strings.Contains(notice, test.audience.inputWait) {
					t.Fatalf("pressure notice must preserve input-wait behavior, got %q", notice)
				}
			}
		})
	}
}

func TestCompactionGraceOnlyWhileCompactContextVisible(t *testing.T) {
	t.Parallel()
	a := graceTestAgent(t, 0.85)
	snapshot := a.ctxMgr.Snapshot()
	a.modelDrivenCompactionEnabled.Store(false)
	if a.usageDrivenCompactionGraceDefers(snapshot) {
		t.Fatal("the default path (tool invisible) must keep the immediate compaction start")
	}
	if a.compactionGraceStartBatch != 0 || a.compactionGraceExhausted || a.pendingCompactionImminent != "" {
		t.Fatal("an invisible tool must not touch the grace state")
	}
}

func TestCompactionGraceHardCeilingBypass(t *testing.T) {
	t.Parallel()
	// Usage already at 0.96 of the usable budget on the first crossing: the
	// grace is skipped outright so the next request cannot ride into an
	// oversize rejection, and the window counts as spent.
	a := graceTestAgent(t, 0.96)
	snapshot := a.ctxMgr.Snapshot()
	if a.usageDrivenCompactionGraceDefers(snapshot) {
		t.Fatal("usage above the hard ceiling must bypass the grace")
	}
	if !a.compactionGraceExhausted || a.pendingCompactionImminent != "" {
		t.Fatal("hard-ceiling bypass must mark the window exhausted without queuing a notice")
	}

	// Abnormal growth inside an active grace cuts it short.
	a = graceTestAgent(t, 0.85)
	snapshot = a.ctxMgr.Snapshot()
	if !a.usageDrivenCompactionGraceDefers(snapshot) {
		t.Fatal("first crossing must defer")
	}
	a.ctxMgr.UpdateFromUsage(message.TokenUsage{InputTokens: 970000})
	if a.usageDrivenCompactionGraceDefers(snapshot) {
		t.Fatal("crossing the hard ceiling mid-grace must end the grace immediately")
	}
	if !a.compactionGraceExhausted || a.compactionGraceStartBatch != 0 {
		t.Fatal("hard-ceiling cut must exhaust the window")
	}
}

func TestCompactionGraceIgnoresEstimatedHardCeiling(t *testing.T) {
	t.Parallel()
	a := graceTestAgent(t, 0.85)
	a.ctxMgr = ctxmgr.NewManagerWithTokenBudgets(1000000, 1000000, 1000000, 0, 0.8)
	a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: strings.Repeat("x", 1000)})
	a.ctxMgr.UpdateFromUsage(message.TokenUsage{InputTokens: 850000})
	snapshot := a.ctxMgr.Snapshot()
	if !a.usageDrivenCompactionGraceDefers(snapshot) {
		t.Fatal("observed threshold crossing must start grace")
	}

	a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: strings.Repeat("y", 1000)})
	a.ctxMgr.NoteMissingUsage()
	decision := a.ctxMgr.AutoCompactDecision()
	if decision.UsageState != ctxmgr.ContextUsageEstimated || decision.EffectiveInputTokens < 950000 {
		t.Fatalf("estimated reading = %d (%v), want an estimate above the hard ceiling", decision.EffectiveInputTokens, decision.UsageState)
	}
	if compactionGraceHardCeilingReached(decision) {
		t.Fatal("estimated usage must not reach the hard ceiling")
	}
	if !a.usageDrivenCompactionGraceDefers(snapshot) {
		t.Fatal("estimated usage must not end an active grace period")
	}
	if !a.compactionGraceActive || a.compactionGraceExhausted {
		t.Fatalf("estimate changed grace state: active=%v exhausted=%v", a.compactionGraceActive, a.compactionGraceExhausted)
	}
}

func TestCompactionGraceEndsWhenModelDrivenSettlesWithoutApply(t *testing.T) {
	t.Parallel()
	a := graceTestAgent(t, 0.85)
	snapshot := a.ctxMgr.Snapshot()
	if !a.usageDrivenCompactionGraceDefers(snapshot) {
		t.Fatal("first crossing must defer")
	}
	// The model requested a checkpoint and it failed to apply: it took its
	// shot, so the safety net must not be deferred any further.
	a.settleModelDrivenOutcome(CompactionStatusFailed, "the checkpoint request failed: durable rewrite failed")
	if !a.compactionGraceExhausted || a.compactionGraceStartBatch != 0 {
		t.Fatalf("an unapplied model-driven checkpoint must end the grace, got exhausted=%v start=%d", a.compactionGraceExhausted, a.compactionGraceStartBatch)
	}
	if a.usageDrivenCompactionGraceDefers(snapshot) {
		t.Fatal("after an unapplied model-driven checkpoint the compaction must start on the next gate")
	}
}

func TestCompactionGraceSurvivesModelDrivenSettleBelowThreshold(t *testing.T) {
	t.Parallel()
	// An unapplied checkpoint early in the window — usage below the line, no
	// grace active, no usage-driven request armed — is not a shot at the safety net:
	// the grace the window has not granted yet must survive, so the later
	// crossing still gets its deferral and its imminent notice.
	a := graceTestAgent(t, 0.5)
	a.settleModelDrivenOutcome(CompactionStatusFailed, "the checkpoint request failed: durable rewrite failed")
	if a.compactionGraceExhausted || a.compactionGraceStartBatch != 0 {
		t.Fatalf("a settle below the threshold must not touch the grace, got exhausted=%v start=%d", a.compactionGraceExhausted, a.compactionGraceStartBatch)
	}
	a.ctxMgr.UpdateFromUsage(message.TokenUsage{InputTokens: 850000})
	if !a.usageDrivenCompactionGraceDefers(a.ctxMgr.Snapshot()) {
		t.Fatal("the later crossing must still be granted the grace")
	}
	if a.pendingCompactionImminent == "" {
		t.Fatal("the later crossing must still queue the imminent notice")
	}
}

func TestCompactionGraceEndsWhenModelDrivenSettlesAfterArmedCrossing(t *testing.T) {
	t.Parallel()
	// The crossing was observed on the response (usage-driven request armed)
	// but the gate has not started the grace yet when the model's checkpoint
	// settles without applying: that is a shot at the safety net, so the
	// window's grace is spent and the next gate starts compaction.
	a := graceTestAgent(t, 0.85)
	a.autoCompactRequested.Store(true)
	a.settleModelDrivenOutcome(CompactionStatusFailed, "the checkpoint request failed: durable rewrite failed")
	if !a.compactionGraceExhausted {
		t.Fatal("a settle after the armed crossing must exhaust the grace")
	}
	if a.usageDrivenCompactionGraceDefers(a.ctxMgr.Snapshot()) {
		t.Fatal("after the exhausted grace the compaction must start on the next gate")
	}
}

// Batch 0 is a legitimate start batch: before any request batch has been
// reserved the gate reads 0. A zero start batch must therefore not be read as
// "no grace running", or the first crossing would restart the grace on every
// request and re-record its analytics stage each time.
func TestCompactionGraceStartsAtBatchZeroWithoutRestarting(t *testing.T) {
	t.Parallel()
	a := graceTestAgent(t, 0.85)
	// Undo the helper's reservation so currentRequestBatch reports 0.
	a.requestBatches = requestBatchState{}
	snapshot := a.ctxMgr.Snapshot()
	if got := a.currentRequestBatch(snapshot); got != 0 {
		t.Fatalf("premise broken: current batch = %d, want 0 so the zero-value case is exercised", got)
	}

	// The observable symptom of treating batch 0 as "not started" is a repeated
	// "started" stage: the state after either code path looks the same, but a
	// restart re-records the analytics event on every request.
	started := 0
	a.usageEventSink = func(evt analytics.UsageEvent) {
		if evt.Purpose == analytics.UsagePurposeCompactionGrace && evt.Diagnostic["stage"] == "started" {
			started++
		}
	}

	if !a.usageDrivenCompactionGraceDefers(snapshot) {
		t.Fatal("first crossing must defer")
	}
	if !a.compactionGraceActive || a.compactionGraceStartBatch != 0 {
		t.Fatalf("grace active=%v start=%d, want active at batch 0", a.compactionGraceActive, a.compactionGraceStartBatch)
	}
	// A second crossing at the same batch must be recognised as the same grace
	// still running, not as a fresh start.
	if !a.usageDrivenCompactionGraceDefers(snapshot) {
		t.Fatal("second crossing inside the grace must still defer")
	}
	if started != 1 {
		t.Fatalf("grace recorded %d 'started' stages at batch 0, want exactly 1", started)
	}
}

func TestCompactionGraceClearedOnModelChangeAndSessionSwitch(t *testing.T) {
	t.Parallel()
	a := graceTestAgent(t, 0.85)
	a.compactionGraceStartBatch = 1
	a.compactionGraceActive = true
	a.compactionGraceExhausted = true
	a.pendingCompactionImminent = "stale"
	// A real model change (appliedCompactionModelRef already set to another
	// model) re-derives the threshold and drops the old window's grace.
	a.appliedCompactionModelRef = "other/model"
	a.applyModelCompactionConfig()
	if a.compactionGraceStartBatch != 0 || a.compactionGraceActive || a.compactionGraceExhausted || a.pendingCompactionImminent != "" {
		t.Fatal("model change must clear the grace state")
	}

	a.compactionGraceStartBatch = 1
	a.compactionGraceActive = true
	a.compactionGraceExhausted = true
	a.installSessionTarget(a.sessionDir)
	if a.compactionGraceStartBatch != 0 || a.compactionGraceActive || a.compactionGraceExhausted {
		t.Fatal("session switch must clear the grace state")
	}
}

func TestCompactionImminentClaimAndOverlay(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	// The grace queue arms the notice for every deferred request (optimization
	// 2.9); attaching consumes the pending text and marks deliveryPending
	// without consuming the claim (a cancelled dispatch stays reusable).
	a.queueCompactionImminentNotice()
	if a.pendingCompactionImminent != compactionThresholdNoticeText {
		t.Fatalf("queued imminent notice = %q, want the upper-threshold notice", a.pendingCompactionImminent)
	}
	overlays := a.buildTurnOverlayMessages()
	if len(overlays) != 1 || overlays[0].Kind != message.KindTurnOverlay || !strings.Contains(overlays[0].Content, "<system-reminder>\n") || !strings.Contains(overlays[0].Content, "\n</system-reminder>") {
		t.Fatalf("imminent overlay not attached as a wrapped turn overlay: %#v", overlays)
	}
	if a.pendingCompactionImminent != "" {
		t.Fatal("attaching must consume the pending notice")
	}
	// A retried grace request re-queues the notice with the true remaining
	// countdown, and the dispatch confirmation then marks the claim delivered
	// (delivered_first).
	a.queueCompactionImminentNotice()
	if a.pendingCompactionImminent != compactionThresholdNoticeText {
		t.Fatalf("retried request must re-queue the countdown notice, got %q", a.pendingCompactionImminent)
	}
	if overlays := a.buildTurnOverlayMessages(); len(overlays) != 1 || a.pendingCompactionImminent != "" {
		t.Fatalf("re-attach must consume the re-queued notice, got %#v", overlays)
	}
	a.markOverlayClaimsDelivered()
	claim := a.syncOverlayWindowClaim(&a.overlayClaims.imminent, a.overlayWindowKey(a.sessionEpoch, int(a.compactionWindowGeneration), a.ctxMgr.TokenBudgetsEpoch()))
	if !claim.delivered || claim.deliveryPending {
		t.Fatalf("dispatch must confirm the imminent delivery, got %+v", claim)
	}
	// The reminder claim is independent of the imminent claim: delivering the
	// imminent notice never consumes a fresh reminder claim.
	if claim := a.syncOverlayWindowClaim(&a.overlayClaims.reminder, a.overlayWindowKey(a.sessionEpoch, int(a.compactionWindowGeneration), a.ctxMgr.TokenBudgetsEpoch())); claim.delivered || claim.ccCalled {
		t.Fatal("imminent delivery must not leak into the reminder claim")
	}
	// A new compaction window resets the imminent claim, so the next grace in
	// a fresh window records a delivered_first again.
	a.overlayClaims.mu.Lock()
	a.overlayClaims.imminent = reminderOverlayClaim{windowEpoch: a.sessionEpoch, windowIndex: int(a.compactionWindowGeneration), budgetEpoch: a.ctxMgr.TokenBudgetsEpoch(), delivered: true}
	a.overlayClaims.mu.Unlock()
	if claim := a.syncOverlayWindowClaim(&a.overlayClaims.imminent, a.overlayWindowKey(a.sessionEpoch, int(a.compactionWindowGeneration)+1, a.ctxMgr.TokenBudgetsEpoch())); claim.delivered {
		t.Fatal("a new compaction window must reset the imminent claim")
	}
}
