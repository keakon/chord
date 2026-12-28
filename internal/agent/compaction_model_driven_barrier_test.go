package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
)

func TestMaybeStartModelDrivenBarrierSkipsWithoutPending(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.newTurn("")
	if a.maybeStartModelDrivenBarrier() {
		t.Fatal("barrier must not start with no pending request")
	}
}

func TestMaybeStartModelDrivenBarrierStartsWorker(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.newTurn("")
	for _, msg := range []message.Message{
		{Role: message.RoleUser, Content: "first request"},
		{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{testToolCall("cc-1", tools.NameCompactContext)}},
	} {
		a.ctxMgr.Append(msg)
	}
	ccID, args := testCompactContextCall()
	if _, err := a.tryArmModelDrivenCheckpoint(ccID, args); err != nil {
		t.Fatalf("tryArm: %v", err)
	}
	if !a.maybeStartModelDrivenBarrier() {
		t.Fatal("barrier should start for a pending model-driven request")
	}
	if a.pendingModelDriven != nil {
		t.Fatal("pending request must be consumed by the barrier")
	}
	if !a.IsCompactionRunning() {
		t.Fatal("compaction should be running after the barrier")
	}
	if a.compactionState.trigger != compactionTriggerModelDriven {
		t.Fatalf("trigger = %q, want model_driven", a.compactionState.trigger)
	}
	if a.compactionState.continuation.kind != compactionResumeModelDriven {
		t.Fatalf("continuation kind = %q, want model_driven", a.compactionState.continuation.kind)
	}
	if a.compactionState.headSplit <= 0 {
		t.Fatalf("head split = %d, want > 0", a.compactionState.headSplit)
	}
	// The worker runs without an event loop in this test, so it never reaches
	// a terminal state here; teardown joins it via signalStopping + outputWg.
}

func TestMaybeStartModelDrivenBarrierOverridesRunningUsageCompaction(t *testing.T) {
	t.Parallel()
	a := graceTestAgent(t, 0.85)
	a.newTurn("")
	for _, msg := range []message.Message{
		{Role: message.RoleUser, Content: "first request"},
		{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{testToolCall("cc-1", tools.NameCompactContext)}},
	} {
		a.ctxMgr.Append(msg)
	}
	// At 85% of the input budget, an eligible model checkpoint can still take
	// over a usage-driven compaction started at the threshold.
	cancelCalled := false
	a.beginCompactionState(7, compactionTarget{turnID: 1, turnEpoch: 1, sessionEpoch: a.sessionEpoch}, compactionTriggerUsageDriven, continuationPlan{kind: compactionResumeAutoContinue, turnID: 1}, 5, func() { cancelCalled = true })
	ccID, args := testCompactContextCall()
	if _, err := a.tryArmModelDrivenCheckpoint(ccID, args); err != nil {
		t.Fatalf("tryArm must accept the override request: %v", err)
	}
	if a.pendingModelDriven == nil {
		t.Fatal("pending request must be armed")
	}
	if !a.maybeStartModelDrivenBarrier() {
		t.Fatal("barrier should start the model-driven worker")
	}
	if !cancelCalled {
		t.Fatal("the running usage compaction must be cancelled for the model override")
	}
	if a.compactionState.trigger != compactionTriggerModelDriven {
		t.Fatalf("trigger = %q, want model_driven (model wins over usage-driven)", a.compactionState.trigger)
	}
	if a.compactionState.planID == 7 {
		t.Fatal("compaction state must belong to the new model-driven plan")
	}
}

func TestMaybeStartModelDrivenBarrierOverridesUsageCompactionAtHardCeiling(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"running", "ready"} {
		t.Run(state, func(t *testing.T) {
			a := graceTestAgent(t, 0.95)
			a.newTurn("")
			ccID, args := testCompactContextCall()
			a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "first request"})
			a.ctxMgr.Append(message.Message{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{testToolCall(ccID, tools.NameCompactContext)}})
			a.armUsageDrivenAutoCompactRequest()
			if a.usageDrivenCompactionGraceDefers(a.ctxMgr.Snapshot()) {
				t.Fatal("the hard ceiling must bypass grace and let usage-driven compaction start")
			}

			planID, target := a.nextCompactionPlan()
			cancelCalled := false
			a.beginCompactionState(planID, target, compactionTriggerUsageDriven, continuationPlan{kind: compactionResumeAutoContinue, turnID: target.turnID}, 2, func() { cancelCalled = true })
			var readyDraft *compactionDraft
			if state == "ready" {
				readyHistory := filepath.Join(t.TempDir(), "history-1.md")
				if err := os.WriteFile(readyHistory, []byte("# archived"), 0o644); err != nil {
					t.Fatal(err)
				}
				readyDraft = &compactionDraft{PlanID: planID, AbsHistoryPath: readyHistory}
				a.compactionState.readyDraft = readyDraft
			}

			if _, err := a.tryArmModelDrivenCheckpoint(ccID, args); err != nil {
				t.Fatalf("tryArm: %v", err)
			}
			if !a.maybeStartModelDrivenBarrier() {
				t.Fatal("accepted model checkpoint must take over usage-driven compaction at the hard ceiling")
			}
			if !cancelCalled || a.compactionState.planID == planID || a.compactionState.readyDraft != nil {
				t.Fatalf("model-driven plan did not replace usage-driven plan: cancelled=%t old_plan=%d new_plan=%d draft=%p", cancelCalled, planID, a.compactionState.planID, a.compactionState.readyDraft)
			}
			if readyDraft != nil {
				if _, err := os.Stat(readyDraft.AbsHistoryPath); !os.IsNotExist(err) {
					t.Fatalf("the displaced draft's archive must be removed, stat err = %v", err)
				}
			}
			if a.pendingModelDriven != nil || a.modelDrivenProposal.status == CompactionStatusSkipped {
				t.Fatal("the accepted model checkpoint must not settle as skipped")
			}
			if a.compactionState.trigger != compactionTriggerModelDriven {
				t.Fatalf("trigger = %q, want model_driven", a.compactionState.trigger)
			}
			if !a.autoCompactRequested.Load() {
				t.Fatal("the usage-driven safety net must remain armed if the model checkpoint fails")
			}
		})
	}
}

func TestMaybeStartModelDrivenBarrierDiscardsReadyUsageDraft(t *testing.T) {
	t.Parallel()
	a := graceTestAgent(t, 0.85)
	a.newTurn("")
	for _, msg := range []message.Message{
		{Role: message.RoleUser, Content: "first request"},
		{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{testToolCall("cc-1", tools.NameCompactContext)}},
	} {
		a.ctxMgr.Append(msg)
	}
	// A usage-driven draft is ready and waiting for the continuation barrier
	// (Case C). The model's checkpoint arrives in the tool batch before that
	// barrier resolves: the barrier must discard the ready draft (removing its
	// orphan history files) and start the model-driven worker instead.
	readyHistory := filepath.Join(t.TempDir(), "history-1.md")
	if err := os.WriteFile(readyHistory, []byte("# archived"), 0o644); err != nil {
		t.Fatal(err)
	}
	a.beginCompactionState(7, compactionTarget{turnID: 1, turnEpoch: 1, sessionEpoch: a.sessionEpoch}, compactionTriggerUsageDriven, continuationPlan{kind: compactionResumeAutoContinue, turnID: 1}, 5, nil)
	a.compactionState.readyDraft = &compactionDraft{PlanID: 7, AbsHistoryPath: readyHistory}
	ccID, args := testCompactContextCall()
	if _, err := a.tryArmModelDrivenCheckpoint(ccID, args); err != nil {
		t.Fatalf("tryArm must accept the override request: %v", err)
	}
	if !a.maybeStartModelDrivenBarrier() {
		t.Fatal("barrier should start the model-driven worker")
	}
	if a.compactionState.readyDraft != nil {
		t.Fatal("ready draft must be discarded on the model override")
	}
	if _, err := os.Stat(readyHistory); !os.IsNotExist(err) {
		t.Fatalf("orphan ready history must be removed, stat err = %v", err)
	}
	if a.compactionState.trigger != compactionTriggerModelDriven {
		t.Fatalf("trigger = %q, want model_driven", a.compactionState.trigger)
	}
}

func TestMaybeStartModelDrivenBarrierDoesNotThrottleRepeatedRequest(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.newTurn("")
	a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "first request"})
	a.ctxMgr.Append(message.Message{
		Role:      message.RoleAssistant,
		ToolCalls: []message.ToolCall{testToolCall("cc-1", tools.NameCompactContext)},
	})
	a.requestBatches.mu.Lock()
	a.requestBatches.sessionEpoch = a.sessionEpoch
	a.requestBatches.sequence = 5
	a.requestBatches.mu.Unlock()
	// A request in the same batch as the previous apply is still eligible.
	a.lastModelDrivenApplyBatch = 5
	ccID, args := testCompactContextCall()
	if _, err := a.tryArmModelDrivenCheckpoint(ccID, args); err != nil {
		t.Fatalf("tryArm must accept the checkpoint request: %v", err)
	}
	if !a.maybeStartModelDrivenBarrier() {
		t.Fatal("barrier must start a worker for a repeated checkpoint request")
	}
	if a.pendingModelDriven != nil {
		t.Fatal("pending request must be consumed by the barrier")
	}
	if !a.IsCompactionRunning() || a.compactionState.trigger != compactionTriggerModelDriven {
		t.Fatalf("repeated checkpoint must own the compaction slot, running=%v trigger=%q", a.IsCompactionRunning(), a.compactionState.trigger)
	}
}

// TestMaybeStartModelDrivenBarrierReleasesStaleForegroundActivity pins the
// status-bar side of the barrier: the tool batch that just ended holds the
// shared main activity slot on "executing", and the barrier freezes the turn
// behind the checkpoint worker. The slot must be handed over, or the status bar
// keeps showing the stale executing state for the whole worker run.
func TestMaybeStartModelDrivenBarrierReleasesStaleForegroundActivity(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.newTurn("")
	for _, msg := range []message.Message{
		{Role: message.RoleUser, Content: "first request"},
		{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{testToolCall("cc-1", tools.NameCompactContext)}},
	} {
		a.ctxMgr.Append(msg)
	}
	// The tool phase that just ended holds the foreground slot.
	a.emitActivity("main", ActivityExecuting, "1 tools")
	drainAgentEvents(a.outputCh)
	if !a.mainSlotForeground.Load() {
		t.Fatal("precondition: ActivityExecuting must hold the foreground slot")
	}

	ccID, args := testCompactContextCall()
	if _, err := a.tryArmModelDrivenCheckpoint(ccID, args); err != nil {
		t.Fatalf("tryArm: %v", err)
	}
	if !a.maybeStartModelDrivenBarrier() {
		t.Fatal("barrier should start for a pending model-driven request")
	}

	sawCompacting := false
	for _, ev := range drainAgentEvents(a.outputCh) {
		act, ok := ev.(AgentActivityEvent)
		if !ok {
			continue
		}
		if act.AgentID == "main" && act.Type == ActivityCompacting && act.Detail == compactionActivityDetail {
			sawCompacting = true
		}
		if act.AgentID == "main" && act.Type == ActivityExecuting {
			t.Fatalf("stale executing activity must not be re-emitted at the barrier: %+v", act)
		}
	}
	if !sawCompacting {
		t.Fatal("the barrier must hand the activity slot to compaction immediately")
	}
	if a.mainSlotForeground.Load() {
		t.Fatal("mainSlotForeground must be released while the frozen turn waits for the checkpoint")
	}
}

func TestModelDrivenRuntimeStateFingerprintIgnoresSubAgentOrder(t *testing.T) {
	base := modelDrivenBarrierSnapshot{
		todos: []tools.TodoItem{{ID: "t1", Content: "first"}},
		subAgents: []SubAgentInfo{
			{InstanceID: "inst-b", TaskID: "task-b", State: "running"},
			{InstanceID: "inst-a", TaskID: "task-a", State: "running"},
		},
		backgroundObjects:  []recovery.BackgroundObjectState{{ID: "bg-1"}},
		queuedUserMessages: []message.Message{{Role: message.RoleUser, Content: "queued"}},
		evidenceItems:      []evidenceItem{{Kind: evidenceToolDiff, Key: "ev", Excerpt: "diff"}},
	}
	shuffled := base
	shuffled.subAgents = []SubAgentInfo{
		{InstanceID: "inst-a", TaskID: "task-a", State: "running"},
		{InstanceID: "inst-b", TaskID: "task-b", State: "running"},
	}
	if got, want := modelDrivenRuntimeStateFingerprint(base), modelDrivenRuntimeStateFingerprint(shuffled); got != want {
		t.Fatalf("fingerprint changed with unchanged live SubAgent order: %s != %s", got, want)
	}

	// A genuine state change must still be detected.
	changed := base
	changed.subAgents = []SubAgentInfo{
		{InstanceID: "inst-a", TaskID: "task-a", State: "completed"},
		{InstanceID: "inst-b", TaskID: "task-b", State: "running"},
	}
	if got, want := modelDrivenRuntimeStateFingerprint(base), modelDrivenRuntimeStateFingerprint(changed); got == want {
		t.Fatal("fingerprint must change when a live SubAgent state changes")
	}
}

// TestMaybeStartModelDrivenBarrierTurnNilSettlesProposal pins the barrier
// no-turn settle: a pending request whose turn died before the tool-batch
// barrier must not leave the proposal record stuck in preparing/accepted — the
// barrier settles it through the normal terminal (cancelled) path so the
// persisted record and a later restore never report intent that can no longer
// be applied.
func TestMaybeStartModelDrivenBarrierTurnNilSettlesProposal(t *testing.T) {
	t.Parallel()
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	a.modelDrivenProposal = modelDrivenProposalState{
		requestID: "cc-1",
		status:    modelDrivenProposalAccepted,
		reason:    "accepted by runtime validation",
		argsJSON:  `{"active_objective":"a","next_step":"b"}`,
	}
	a.pendingModelDriven = &modelDrivenCheckpointRequest{
		ToolCallID: "cc-1",
		Args:       tools.CompactContextArgs{ActiveObjective: "a", NextStep: "b"},
	}
	if a.turn != nil {
		t.Fatal("fixture requires a turn-less agent")
	}
	if a.maybeStartModelDrivenBarrier() {
		t.Fatal("barrier must not start a worker when the turn is gone")
	}
	if a.pendingModelDriven != nil {
		t.Fatal("pending request must be consumed by the barrier")
	}
	if a.modelDrivenProposal.status != CompactionStatusCancelled {
		t.Fatalf("proposal status = %q, want cancelled (terminal)", a.modelDrivenProposal.status)
	}
	if a.modelDrivenProposal.argsJSON != "" {
		t.Fatalf("terminal settle must clear the audit args copy, got %q", a.modelDrivenProposal.argsJSON)
	}
}
