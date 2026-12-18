package agent

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/tools"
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

func cancelTaskTreeForTest(t *testing.T, a *MainAgent, taskID string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		a.cancelTaskTreeInternal(taskID, "test cleanup")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Errorf("cancelTaskTreeInternal(%q) did not finish during cleanup", taskID)
	}
}

func TestTerminalParentCascadeRejectsDelegateAfterChildSnapshot(t *testing.T) {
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
	parent.depth = 1
	child.delegation = config.DelegationConfig{MaxChildren: 10, MaxDepth: 3}
	child.ownerMu.Lock()
	child.ownerAgentID = parent.instanceID
	child.ownerTaskID = parent.taskID
	child.depth = 2
	child.joinToOwner = true
	child.ownerMu.Unlock()
	a.syncTaskRecordFromSub(parent, "")
	a.syncTaskRecordFromSub(child, "")

	delegate := tools.NewDelegateTool(subAgentDelegateCreator{parent: a, ruleset: child.currentRuleset})
	delegateCtx := tools.WithTaskID(
		tools.WithAgentID(context.Background(), child.instanceID),
		child.taskID,
	)
	delegateCtx, cancelDelegate := context.WithCancel(delegateCtx)
	var delegateAttempted bool
	var delegateErr error
	done := make(chan struct{})
	a.terminalCommitGuardHook = func() {
		if delegateAttempted || !child.isStopping() {
			return
		}
		delegateAttempted = true
		_, delegateErr = delegate.Execute(delegateCtx, []byte(`{"description":"nested work","agent_type":"worker"}`))
	}
	t.Cleanup(func() {
		cancelDelegate()
		select {
		case <-done:
			for _, taskID := range a.directChildTaskIDs(child.taskID) {
				cancelTaskTreeForTest(t, a, taskID)
			}
		case <-time.After(5 * time.Second):
			t.Error("terminal parent cascade did not stop during cleanup")
		}
	})

	go func() {
		a.handleSubAgentCloseRequestedEvent(Event{
			Type:     EventSubAgentCloseRequested,
			SourceID: parent.instanceID,
			Payload: &SubAgentCloseRequestedPayload{
				Reason: "parent failed", ClosedReason: "parent failed", FinalState: SubAgentStateFailed,
			},
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("terminal parent cascade did not finish")
	}

	if !delegateAttempted {
		t.Fatal("Delegate was not attempted after the child stop gate closed")
	}
	if delegateErr == nil {
		t.Fatal("Delegate succeeded after its owner began terminal cascade")
	}
	if !strings.Contains(delegateErr.Error(), "delegate owner task is no longer active") {
		t.Fatalf("Delegate error = %v, want inactive owner rejection", delegateErr)
	}
	if got := a.directChildTaskIDs(child.taskID); len(got) != 0 {
		t.Fatalf("nonterminal descendants remain under cancelled child: %v", got)
	}
	if record := a.taskRecordByTaskID(child.taskID); record == nil || record.State != string(SubAgentStateCancelled) {
		t.Fatalf("child record = %#v, want cancelled", record)
	}
}

func TestTerminalCascadeIncludesDelegatePublishedAfterItStarts(t *testing.T) {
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
	parent.depth = 1
	child.delegation = config.DelegationConfig{MaxChildren: 10, MaxDepth: 3}
	child.ownerMu.Lock()
	child.ownerAgentID = parent.instanceID
	child.ownerTaskID = parent.taskID
	child.depth = 2
	child.joinToOwner = true
	child.ownerMu.Unlock()
	a.syncTaskRecordFromSub(parent, "")
	a.syncTaskRecordFromSub(child, "")

	publishPaused := make(chan struct{})
	releasePublish := make(chan struct{})
	childSnapshotReached := make(chan struct{})
	releaseChildSnapshot := make(chan struct{})
	var releaseOnce sync.Once
	var releaseSnapshotOnce sync.Once
	var pauseOnce sync.Once
	var childSnapshotOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releasePublish) }) }
	releaseSnapshot := func() { releaseSnapshotOnce.Do(func() { close(releaseChildSnapshot) }) }
	a.taskRegistryPersistHook = func() {
		pauseOnce.Do(func() {
			// CreateSubAgent invokes this after its final owner check, while
			// admissionMu is still held and before publishing the runtime.
			close(publishPaused)
			select {
			case <-releasePublish:
			case <-time.After(15 * time.Second):
				t.Error("timed out waiting to release delegate publication")
			}
		})
	}
	a.taskCascadeVisitHook = func(taskID string) {
		if taskID != child.taskID {
			return
		}
		childSnapshotOnce.Do(func() {
			close(childSnapshotReached)
			select {
			case <-releaseChildSnapshot:
			case <-time.After(15 * time.Second):
				t.Error("timed out waiting to release child snapshot")
			}
		})
	}

	delegateCtx := tools.WithTaskID(
		tools.WithAgentID(context.Background(), child.instanceID),
		child.taskID,
	)
	delegateCtx, cancelDelegate := context.WithTimeout(delegateCtx, 10*time.Second)
	type createResult struct {
		handle tools.TaskHandle
		err    error
	}
	created := make(chan createResult, 1)
	cascadeStarted := make(chan struct{})
	cascadeDone := make(chan struct{})
	var result createResult
	createResultReceived := false
	cascadeLaunched := false
	t.Cleanup(func() {
		release()
		releaseSnapshot()
		cancelDelegate()
		if cascadeLaunched {
			select {
			case <-cascadeDone:
			case <-time.After(5 * time.Second):
				t.Error("terminal cascade did not stop during cleanup")
			}
		}
		if !createResultReceived {
			select {
			case result = <-created:
				createResultReceived = true
			case <-time.After(5 * time.Second):
				t.Error("CreateSubAgent did not stop during cleanup")
			}
		}
		if record := a.taskRecordByTaskID(result.handle.TaskID); record != nil && isNonTerminalTaskState(record.State) {
			cancelTaskTreeForTest(t, a, result.handle.TaskID)
		}
	})
	go func() {
		handle, err := a.CreateSubAgent(delegateCtx, tools.SubAgentRequest{
			Description: "nested work",
			AgentType:   "worker",
		})
		created <- createResult{handle: handle, err: err}
	}()

	select {
	case <-publishPaused:
	case <-time.After(5 * time.Second):
		release()
		cancelDelegate()
		t.Fatal("CreateSubAgent did not pause before publication")
	}

	cascadeLaunched = true
	go func() {
		close(cascadeStarted)
		a.cancelTaskTreeInternal(parent.taskID, "terminal cascade test")
		close(cascadeDone)
	}()
	select {
	case <-cascadeStarted:
	case <-time.After(5 * time.Second):
		release()
		cancelDelegate()
		t.Fatal("terminal cascade did not start")
	}
	release()
	select {
	case <-childSnapshotReached:
	case <-time.After(5 * time.Second):
		t.Fatal("terminal cascade did not reach the child snapshot")
	}
	descendants := a.directChildTaskIDs(child.taskID)
	if len(descendants) != 1 {
		t.Fatalf("published direct descendants before cascade snapshot = %v, want one task", descendants)
	}
	publishedTaskID := descendants[0]
	if record := a.taskRecordByTaskID(publishedTaskID); record == nil ||
		record.OwnerTaskID != child.taskID || !isNonTerminalTaskState(record.State) {
		t.Fatalf("published descendant record = %#v, want nonterminal child of %q", record, child.taskID)
	}
	releaseSnapshot()

	select {
	case result = <-created:
		createResultReceived = true
	case <-time.After(5 * time.Second):
		cancelDelegate()
		t.Fatal("CreateSubAgent did not finish after publication was released")
	}
	cancelDelegate()
	if result.err != nil {
		t.Fatalf("CreateSubAgent: %v", result.err)
	}
	if result.handle.Status != "started" || result.handle.TaskID == "" {
		t.Fatalf("CreateSubAgent handle = %#v, want a started task", result.handle)
	}
	if result.handle.TaskID != publishedTaskID {
		t.Fatalf("CreateSubAgent task_id = %q, snapshot saw %q", result.handle.TaskID, publishedTaskID)
	}

	select {
	case <-cascadeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("terminal cascade did not finish")
	}
	record := a.taskRecordByTaskID(result.handle.TaskID)
	if record == nil || record.State != string(SubAgentStateCancelled) {
		t.Fatalf("published descendant record = %#v, want cancelled", record)
	}
	if a.subAgentByTaskID(result.handle.TaskID) != nil {
		t.Fatalf("published descendant %q still has a live runtime", result.handle.TaskID)
	}
	if got := a.directChildTaskIDs(child.taskID); len(got) != 0 {
		t.Fatalf("nonterminal descendants remain under cancelled child: %v", got)
	}
}
