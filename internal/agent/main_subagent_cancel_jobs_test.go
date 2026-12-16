package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/tools"
)

func TestCancelSubAgentStopsTaskTreeJobsButNotSiblings(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())

	parent := newControllableTestSubAgent(t, a, "task-parent")
	parent.instanceID = "worker-parent"
	a.subs.mu.Lock()
	delete(a.subs.subAgents, "worker-1")
	a.subs.subAgents[parent.instanceID] = parent
	a.subs.mu.Unlock()
	a.syncTaskRecordFromSub(parent, "")

	child := newControllableTestSubAgent(t, a, "task-child")
	child.instanceID = "worker-child"
	child.ownerAgentID = parent.instanceID
	child.ownerTaskID = parent.taskID
	a.subs.mu.Lock()
	delete(a.subs.subAgents, "worker-1")
	a.subs.subAgents[child.instanceID] = child
	a.subs.mu.Unlock()
	a.syncTaskRecordFromSub(child, "")

	grand := newControllableTestSubAgent(t, a, "task-grand")
	grand.instanceID = "worker-grand"
	grand.ownerAgentID = child.instanceID
	grand.ownerTaskID = child.taskID
	a.subs.mu.Lock()
	delete(a.subs.subAgents, "worker-1")
	a.subs.subAgents[grand.instanceID] = grand
	a.subs.mu.Unlock()
	a.syncTaskRecordFromSub(grand, "")

	sibling := newControllableTestSubAgent(t, a, "task-sibling")
	sibling.instanceID = "worker-sibling"
	sibling.ownerAgentID = parent.instanceID
	sibling.ownerTaskID = parent.taskID
	a.subs.mu.Lock()
	delete(a.subs.subAgents, "worker-1")
	a.subs.subAgents[sibling.instanceID] = sibling
	a.subs.mu.Unlock()
	a.syncTaskRecordFromSub(sibling, "")

	childJob := startTaskJobForTest(t, child, "sleep 60")
	grandJob := startTaskJobForTest(t, grand, "sleep 60")
	siblingJob := startTaskJobForTest(t, sibling, "sleep 60")
	// A terminal descendant may still own an orphan job from the runtime that
	// started it. Parent cancellation must include that task in the scan.
	grand.setState(SubAgentStateCompleted, "finished before the orphan job stopped")
	a.syncTaskRecordFromSub(grand, "completed")

	handle, err := a.CancelSubAgent(
		tools.WithTaskID(tools.WithAgentID(context.Background(), parent.instanceID), parent.taskID),
		child.taskID,
		"stop the child subtree",
	)
	if err != nil {
		t.Fatalf("CancelSubAgent: %v", err)
	}
	if !strings.Contains(handle.Message, "stopped 2 background job(s)") {
		t.Fatalf("cancel handle message = %q, want two stopped jobs", handle.Message)
	}
	for _, jobID := range []string{childJob, grandJob} {
		state := jobStateForTest(t, a.SessionDir(), jobID)
		if state.Active() {
			t.Fatalf("descendant job %s = %#v, want inactive", jobID, state)
		}
	}
	if state := jobStateForTest(t, a.SessionDir(), siblingJob); !state.Active() {
		t.Fatalf("sibling job %s = %#v, want still active", siblingJob, state)
	}
}

func jobStateForTest(t *testing.T, sessionDir, jobID string) tools.JobState {
	t.Helper()
	for _, state := range tools.SnapshotJobsForSession(sessionDir) {
		if state.ID == jobID {
			return state
		}
	}
	t.Fatalf("job %s not found", jobID)
	return tools.JobState{}
}
