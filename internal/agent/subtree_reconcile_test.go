package agent

import (
	"context"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
)

func newSubtreeTestSubAgent(t *testing.T, parent *MainAgent, instanceID, taskID string) *SubAgent {
	t.Helper()
	ctx, cancel := context.WithCancel(parent.parentCtx)
	sub := NewSubAgent(SubAgentConfig{
		InstanceID:   instanceID,
		TaskID:       taskID,
		AgentDefName: "worker",
		TaskDesc:     "do work",
		LLMClient:    newTestLLMClient(),
		Recovery:     parent.recoveryManager(),
		Parent:       parent,
		ParentCtx:    ctx,
		Cancel:       cancel,
		BaseTools:    parent.tools,
		WorkDir:      parent.contentRoot,
		SessionDir:   parent.sessionDir,
		ModelName:    "test-model",
	})
	parent.subs.add(sub)
	parent.syncTaskRecordFromSub(sub, "")
	return sub
}

func TestTerminalParentCancelsJoinedDescendants(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 3)
	parent := newSubtreeTestSubAgent(t, a, "worker-parent", "parent-task")
	parent.ownerMu.Lock()
	parent.depth = 1
	parent.ownerMu.Unlock()

	child := newSubtreeTestSubAgent(t, a, "worker-child", "child-task")
	child.ownerMu.Lock()
	child.ownerAgentID = parent.instanceID
	child.ownerTaskID = parent.taskID
	child.depth = 2
	child.joinToOwner = true
	child.ownerMu.Unlock()
	a.syncTaskRecordFromSub(child, "")

	a.handleSubAgentCloseRequestedEvent(Event{SourceID: parent.instanceID, Payload: &SubAgentCloseRequestedPayload{
		Reason: "parent failed", ClosedReason: "parent failed", FinalState: SubAgentStateFailed,
	}})

	if got := a.taskRecordByTaskID(child.taskID); got == nil || got.State != string(SubAgentStateCancelled) {
		t.Fatalf("joined child record = %#v, want cancelled", got)
	}
}

func TestTerminalParentCascadeClosesJoinedChildGateBeforeSettlement(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 3)
	parent := newSubtreeTestSubAgent(t, a, "worker-parent", "parent-task")
	child := newSubtreeTestSubAgent(t, a, "worker-child", "child-task")
	if !parent.setState(SubAgentStateRunning, "working") {
		t.Fatal("failed to set parent runtime running")
	}
	if !child.setState(SubAgentStateRunning, "working") {
		t.Fatal("failed to set child runtime running")
	}
	child.ownerMu.Lock()
	child.ownerAgentID = parent.instanceID
	child.ownerTaskID = parent.taskID
	child.depth = 2
	child.joinToOwner = true
	child.ownerMu.Unlock()
	a.syncTaskRecordFromSub(child, "")
	if !child.enqueueUserMessage(pendingUserMessage{Content: "follow up"}) {
		t.Fatal("failed to queue child input")
	}

	if _, _, err := a.commitTerminalTask(parent, SubAgentStateFailed, "parent failed", "parent failed", nil); err != nil {
		t.Fatalf("commit parent failure: %v", err)
	}

	hookCalls := 0
	a.terminalCommitGuardHook = func() {
		record := a.taskRecordByTaskID(child.taskID)
		if record == nil {
			t.Error("child task record is missing at settlement hook")
			return
		}
		settlements, err := loadTaskSettlements(a.sessionDir)
		if err != nil {
			t.Errorf("load settlements at hook: %v", err)
			return
		}
		settlement := settlements[taskAttemptKey{TaskID: child.taskID, Attempt: record.Attempt}]
		if settlement == nil {
			return
		}
		hookCalls++
		if got := child.State(); got != SubAgentStateRunning {
			t.Errorf("child state at settlement hook = %q, want running", got)
		}
		if !child.isStopping() {
			t.Error("child turn-admission gate remained open at settlement hook")
		}
		if child.canStartUserTurn() {
			t.Error("canStartUserTurn() = true at settlement hook")
		}
		if child.hasPendingUserInput() {
			t.Error("queued child input survived until the settlement hook")
		}
		if record.State != string(SubAgentStateRunning) {
			t.Errorf("child task record state at settlement hook = %q, want running", record.State)
		}
		if record.CancellationDroppedInputs != 1 {
			t.Errorf("cancellation_dropped_inputs at settlement hook = %d, want 1", record.CancellationDroppedInputs)
		}
		if settlement.Outcome != string(SubAgentStateCancelled) {
			t.Errorf("child settlement at hook = %#v, want appended cancelled settlement", settlement)
		}
	}

	a.handleSubAgentCloseRequestedEvent(Event{SourceID: parent.instanceID, Payload: &SubAgentCloseRequestedPayload{
		Reason: "parent failed", ClosedReason: "parent failed", FinalState: SubAgentStateFailed,
	}})

	if hookCalls != 1 {
		t.Fatalf("terminal commit hook calls = %d, want 1 for joined-child cascade", hookCalls)
	}
	if got := child.State(); got != SubAgentStateCancelled {
		t.Fatalf("child runtime state = %q, want cancelled", got)
	}
	record := a.taskRecordByTaskID(child.taskID)
	if record == nil || record.State != string(SubAgentStateCancelled) ||
		!record.SettlementDurable || record.LatestSettlement == nil ||
		record.LatestSettlement.Outcome != string(SubAgentStateCancelled) {
		t.Fatalf("child task record = %#v, want durable cancelled settlement", record)
	}
	if !record.RuntimeParked || a.subAgentByTaskID(child.taskID) != nil {
		t.Fatalf("child runtime/park state = (parked=%v, live=%v), want parked with no live runtime", record.RuntimeParked, a.subAgentByTaskID(child.taskID) != nil)
	}
}

func TestTerminalParentReparentsDetachedChildToMain(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 3)
	parent := newSubtreeTestSubAgent(t, a, "worker-parent", "parent-task")
	child := newSubtreeTestSubAgent(t, a, "worker-child", "child-task")
	child.ownerMu.Lock()
	child.ownerAgentID = parent.instanceID
	child.ownerTaskID = parent.taskID
	child.depth = 2
	child.joinToOwner = false
	child.ownerMu.Unlock()
	a.syncTaskRecordFromSub(child, "")

	a.handleSubAgentCloseRequestedEvent(Event{SourceID: parent.instanceID, Payload: &SubAgentCloseRequestedPayload{
		Reason: "parent failed", ClosedReason: "parent failed", FinalState: SubAgentStateFailed,
	}})

	if child.OwnerAgentID() != "" || child.OwnerTaskID() != "" || child.Depth() != 1 || child.JoinToOwner() {
		t.Fatalf("detached child owner = (%q, %q, depth=%d, join=%v), want main", child.OwnerAgentID(), child.OwnerTaskID(), child.Depth(), child.JoinToOwner())
	}
	if got := a.taskRecordByTaskID(child.taskID); got == nil || got.OwnerAgentID != "" || got.OwnerTaskID != "" || got.JoinToOwner {
		t.Fatalf("detached child record = %#v, want main ownership", got)
	}
}

func TestTerminalParentCloseKeepsSettledOutcomeAndJoinedChild(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 3)
	parent := newSubtreeTestSubAgent(t, a, "worker-parent", "parent-task")
	child := newSubtreeTestSubAgent(t, a, "worker-child", "child-task")
	child.ownerMu.Lock()
	child.ownerAgentID = parent.instanceID
	child.ownerTaskID = parent.taskID
	child.depth = 2
	child.joinToOwner = true
	child.ownerMu.Unlock()
	a.syncTaskRecordFromSub(child, "")
	if _, _, err := a.commitTerminalTask(parent, SubAgentStateCompleted, "done", "task completed", nil); err != nil {
		t.Fatalf("commitTerminalTask: %v", err)
	}

	// A stale cancel close can arrive after completion. The immutable
	// completion settlement must win; treating the requested cancel as the
	// parent outcome would incorrectly cascade-cancel the joined child.
	a.handleSubAgentCloseRequestedEvent(Event{SourceID: parent.instanceID, Payload: &SubAgentCloseRequestedPayload{
		Reason: "stopped by main agent", ClosedReason: "stopped by main agent", FinalState: SubAgentStateCancelled,
	}})

	if got := a.taskRecordByTaskID(parent.taskID); got == nil || got.State != string(SubAgentStateCompleted) {
		t.Fatalf("parent record = %#v, want completed settlement preserved", got)
	}
	if got := a.taskRecordByTaskID(child.taskID); got == nil || got.State != string(SubAgentStateRunning) {
		t.Fatalf("joined child record = %#v, want running child preserved", got)
	}
}

func TestRepairRestoredTaskTree(t *testing.T) {
	records := map[string]*DurableTaskRecord{
		"terminal": {TaskID: "terminal", State: string(SubAgentStateFailed)},
		"joined":   {TaskID: "joined", OwnerTaskID: "terminal", OwnerAgentID: "old", JoinToOwner: true, State: string(SubAgentStateRunning)},
		"detached": {TaskID: "detached", OwnerTaskID: "terminal", OwnerAgentID: "old", JoinToOwner: false, State: string(SubAgentStateRunning), Depth: 2},
		"waiting":  {TaskID: "waiting", State: string(SubAgentStateWaitingDescendant)},
	}
	if !repairRestoredTaskTree(records, nil) {
		t.Fatal("repairRestoredTaskTree() = false, want repairs")
	}
	if records["joined"].State != string(SubAgentStateCancelled) {
		t.Fatalf("joined state = %q, want cancelled", records["joined"].State)
	}
	if records["detached"].OwnerTaskID != "" || records["detached"].OwnerAgentID != "" || records["detached"].Depth != 1 {
		t.Fatalf("detached record = %#v, want main ownership", records["detached"])
	}
	if records["waiting"].State != string(SubAgentStateIdle) || records["waiting"].ResumePolicy != taskResumePolicyNotify {
		t.Fatalf("waiting record = %#v, want resumable idle", records["waiting"])
	}
}

func TestTerminalParentUsesRecordJoinPolicy(t *testing.T) {
	cfg := config.DelegationConfig{}
	if cfg.ChildJoinEnabled() != true {
		t.Fatal("default child join policy changed; subtree tests assume joined by default")
	}
}

func TestCancelTaskTreeInternalTerminatesOnOwnershipCycle(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	now := time.Now()
	a.subs.mu.Lock()
	a.subs.taskRecords["task-a"] = &DurableTaskRecord{TaskID: "task-a", OwnerTaskID: "task-b", State: string(SubAgentStateIdle), UpdatedAt: now}
	a.subs.taskRecords["task-b"] = &DurableTaskRecord{TaskID: "task-b", OwnerTaskID: "task-a", State: string(SubAgentStateIdle), UpdatedAt: now}
	a.subs.mu.Unlock()

	done := make(chan struct{})
	go func() {
		a.cancelTaskTreeInternal("task-a", "cycle test")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelTaskTreeInternal did not terminate on a cyclic registry")
	}
	for _, id := range []string{"task-a", "task-b"} {
		if rec := a.taskRecordByTaskID(id); rec == nil || rec.State != string(SubAgentStateCancelled) {
			t.Fatalf("record %s = %#v, want cancelled", id, rec)
		}
	}
}
