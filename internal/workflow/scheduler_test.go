package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type recordingExecutor struct {
	mu        sync.Mutex
	started   []StartTaskRequest
	handles   map[string]TaskHandle
	states    map[string]TaskState
	byKey     map[string]string
	cancelled []string
	failStart error
}

func newRecordingExecutor() *recordingExecutor {
	return &recordingExecutor{
		handles: map[string]TaskHandle{},
		states:  map[string]TaskState{},
		byKey:   map[string]string{},
	}
}

func (e *recordingExecutor) ResolveAgentSnapshot(name, pool string) (AgentCapture, error) {
	return AgentCapture{Name: name, Fingerprint: "fp:" + name}, nil
}

func (e *recordingExecutor) FindTaskBySemanticKey(key string) (string, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	id, ok := e.byKey[key]
	return id, ok
}

func (e *recordingExecutor) StartTask(_ context.Context, req StartTaskRequest) (TaskHandle, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.failStart != nil {
		return TaskHandle{}, e.failStart
	}
	e.started = append(e.started, req)
	if existing, ok := e.byKey[req.SemanticKey]; ok {
		return TaskHandle{TaskID: existing, Status: "already_exists"}, nil
	}
	taskID := fmt.Sprintf("task-%d", len(e.started))
	e.byKey[req.SemanticKey] = taskID
	e.handles[taskID] = TaskHandle{TaskID: taskID, Status: "started"}
	return e.handles[taskID], nil
}

func (e *recordingExecutor) CancelTask(taskID, reason string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cancelled = append(e.cancelled, taskID)
	e.states[taskID] = TaskState{TaskID: taskID, State: "cancelled", Summary: reason}
	return nil
}

func (e *recordingExecutor) succeed(taskID, result string) TaskState {
	e.mu.Lock()
	defer e.mu.Unlock()
	state := TaskState{TaskID: taskID, State: "completed", Result: json.RawMessage(result)}
	e.states[taskID] = state
	return state
}

func (e *recordingExecutor) startCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.started)
}

func (e *recordingExecutor) semanticKeys() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	keys := make([]string, 0, len(e.started))
	for _, req := range e.started {
		keys = append(keys, req.SemanticKey)
	}
	return keys
}

func newTestEngine(t *testing.T, exec Executor) *Engine {
	t.Helper()
	return NewEngine(t.TempDir(), exec)
}

func startTwoNodeRun(t *testing.T, e *Engine) (*RunRecord, *recordingExecutor) {
	t.Helper()
	exec := newRecordingExecutor()
	e.exec = exec
	def := validDefinition(t)
	inputs := map[string]json.RawMessage{
		"files": json.RawMessage(`["a.go","b.go"]`),
	}
	run, err := e.Start(context.Background(), def, inputs)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	return run, exec
}

func TestSchedulerStartsOnlyReadyNodes(t *testing.T) {
	e := newTestEngine(t, nil)
	run, exec := startTwoNodeRun(t, e)
	if got := exec.startCount(); got != 1 {
		t.Fatalf("started %d tasks, want 1", got)
	}
	if run.Nodes["inspect"].Status != NodeStatusRunning {
		t.Fatalf("inspect status = %s", run.Nodes["inspect"].Status)
	}
	if run.Nodes["verify"].Status != NodeStatusPending {
		t.Fatalf("verify status = %s", run.Nodes["verify"].Status)
	}
}

func TestSchedulerFanInAfterSuccess(t *testing.T) {
	e := newTestEngine(t, nil)
	run, exec := startTwoNodeRun(t, e)
	first := run.Nodes["inspect"].TaskID
	state := exec.succeed(first, `{"findings":["bug"]}`)
	if err := e.OnTaskTerminal(context.Background(), first, state); err != nil {
		t.Fatalf("OnTaskTerminal: %v", err)
	}
	if got := exec.startCount(); got != 2 {
		t.Fatalf("started %d tasks, want 2", got)
	}
	snapshot := e.Snapshot(run.RunID)
	if snapshot.Nodes["inspect"].Status != NodeStatusSucceeded {
		t.Fatalf("inspect status = %s", snapshot.Nodes["inspect"].Status)
	}
	verify := snapshot.Nodes["verify"]
	if verify.Status != NodeStatusRunning {
		t.Fatalf("verify status = %s", verify.Status)
	}
	if !strings.Contains(string(verify.Input), "bug") {
		t.Fatalf("verify input did not include mapped finding: %s", verify.Input)
	}
}

func TestSchedulerSkipsDescendantsOnFailure(t *testing.T) {
	e := newTestEngine(t, nil)
	run, exec := startTwoNodeRun(t, e)
	first := run.Nodes["inspect"].TaskID
	state := TaskState{TaskID: first, State: "failed", Summary: "worker failed"}
	exec.mu.Lock()
	exec.states[first] = state
	exec.mu.Unlock()
	if err := e.OnTaskTerminal(context.Background(), first, state); err != nil {
		t.Fatalf("OnTaskTerminal: %v", err)
	}
	snapshot := e.Snapshot(run.RunID)
	if snapshot.Status != RunStatusFailed {
		t.Fatalf("run status = %s, want failed", snapshot.Status)
	}
	if snapshot.Nodes["verify"].Status != NodeStatusSkipped {
		t.Fatalf("verify status = %s, want skipped", snapshot.Nodes["verify"].Status)
	}
	if got := exec.startCount(); got != 1 {
		t.Fatalf("started %d tasks, want 1", got)
	}
}

func TestSchedulerRejectsSchemaViolatingResult(t *testing.T) {
	e := newTestEngine(t, nil)
	run, exec := startTwoNodeRun(t, e)
	first := run.Nodes["inspect"].TaskID
	state := exec.succeed(first, `{"other":"value"}`)
	if err := e.OnTaskTerminal(context.Background(), first, state); err != nil {
		t.Fatalf("OnTaskTerminal: %v", err)
	}
	snapshot := e.Snapshot(run.RunID)
	if snapshot.Nodes["inspect"].Status != NodeStatusFailed {
		t.Fatalf("inspect status = %s, want failed", snapshot.Nodes["inspect"].Status)
	}
	if !strings.Contains(snapshot.Nodes["inspect"].Error, "schema") {
		t.Fatalf("inspect error = %q", snapshot.Nodes["inspect"].Error)
	}
}

func TestSchedulerDuplicateTerminalIsIgnored(t *testing.T) {
	e := newTestEngine(t, nil)
	run, exec := startTwoNodeRun(t, e)
	first := run.Nodes["inspect"].TaskID
	state := exec.succeed(first, `{"findings":[]}`)
	if err := e.OnTaskTerminal(context.Background(), first, state); err != nil {
		t.Fatal(err)
	}
	bad := TaskState{TaskID: first, State: "failed", Summary: "late failure"}
	if err := e.OnTaskTerminal(context.Background(), first, bad); err != nil {
		t.Fatal(err)
	}
	snapshot := e.Snapshot(run.RunID)
	if snapshot.Nodes["inspect"].Status != NodeStatusSucceeded {
		t.Fatalf("inspect status flipped to %s", snapshot.Nodes["inspect"].Status)
	}
}

func TestSchedulerDuplicateTerminalRetriesDispatch(t *testing.T) {
	e := newTestEngine(t, nil)
	run, exec := startTwoNodeRun(t, e)
	first := run.Nodes["inspect"].TaskID
	e.mu.Lock()
	e.runs[run.RunID].Nodes["inspect"].Status = NodeStatusSucceeded
	e.runs[run.RunID].Nodes["inspect"].Result = json.RawMessage(`{"findings":["bug"]}`)
	e.mu.Unlock()
	state := exec.succeed(first, `{"findings":["bug"]}`)
	if err := e.OnTaskTerminal(context.Background(), first, state); err != nil {
		t.Fatalf("retry OnTaskTerminal: %v", err)
	}
	if got := e.Snapshot(run.RunID).Nodes["verify"].Status; got != NodeStatusRunning {
		t.Fatalf("verify status = %s, want running after retry", got)
	}
}

func TestSchedulerCancelStopsWorkers(t *testing.T) {
	e := newTestEngine(t, nil)
	run, exec := startTwoNodeRun(t, e)
	if err := e.Cancel(run.RunID, "user stopped"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	snapshot := e.Snapshot(run.RunID)
	if snapshot.Status != RunStatusCancelled {
		t.Fatalf("run status = %s", snapshot.Status)
	}
	if len(exec.cancelled) != 1 || exec.cancelled[0] != run.Nodes["inspect"].TaskID {
		t.Fatalf("cancelled tasks = %v", exec.cancelled)
	}
}

// TestRestoreAdoptsTaskWithUnknownAdmissionResult covers the crash window
// where the dispatch intent was persisted but the CreateSubAgent result was
// never observed. Restore must find the existing task by semantic key and must
// not start a second worker.
func TestRestoreAdoptsTaskWithUnknownAdmissionResult(t *testing.T) {
	e := newTestEngine(t, nil)
	run, exec := startTwoNodeRun(t, e)
	node := run.Nodes["inspect"]
	semanticKey := node.SemanticKey

	// Simulate a fresh process: only durable state survives.
	restored := NewEngine(e.sessionDir, exec)
	if err := restored.LoadRuns(); err != nil {
		t.Fatalf("LoadRuns: %v", err)
	}
	fresh := restored.Snapshot(run.RunID)
	fresh.Nodes["inspect"].TaskID = ""
	fresh.Nodes["inspect"].Status = NodeStatusDispatching
	if err := SaveRuns(e.sessionDir, map[string]*RunRecord{run.RunID: fresh}); err != nil {
		t.Fatal(err)
	}
	if err := restored.LoadRuns(); err != nil {
		t.Fatalf("reload after crash simulation: %v", err)
	}
	exec.mu.Lock()
	exec.started = nil
	exec.mu.Unlock()

	if err := restored.Restore(context.Background(), exec.states); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if got := exec.startCount(); got != 0 {
		t.Fatalf("Restore started %d new tasks, want 0", got)
	}
	snapshot := restored.Snapshot(run.RunID)
	if snapshot.Nodes["inspect"].TaskID != node.TaskID {
		t.Fatalf("adopted task_id = %q, want %q", snapshot.Nodes["inspect"].TaskID, node.TaskID)
	}
	if got := restored.Snapshot(run.RunID).Nodes["inspect"].SemanticKey; got != semanticKey {
		t.Fatalf("run semantic key = %q, want %q", got, semanticKey)
	}
}

// TestRestoreReissuesSameSemanticKey covers the crash window where the intent
// was persisted but admission never happened. Reissuing the same key is safe
// because the registry hard-dedupes by semantic_task_key.
func TestRestoreReissuesSameSemanticKey(t *testing.T) {
	e := newTestEngine(t, nil)
	run, exec := startTwoNodeRun(t, e)
	node := run.Nodes["inspect"]
	semanticKey := node.SemanticKey

	freshEngine := NewEngine(e.sessionDir, exec)
	if err := freshEngine.LoadRuns(); err != nil {
		t.Fatal(err)
	}
	fresh := freshEngine.Snapshot(run.RunID)
	fresh.Nodes["inspect"].TaskID = ""
	fresh.Nodes["inspect"].Status = NodeStatusDispatching
	if err := SaveRuns(e.sessionDir, map[string]*RunRecord{run.RunID: fresh}); err != nil {
		t.Fatal(err)
	}
	if err := freshEngine.LoadRuns(); err != nil {
		t.Fatalf("reload after crash simulation: %v", err)
	}
	// Remove the durable task so lookup misses, simulating a crash before
	// admission wrote the task record.
	exec.mu.Lock()
	delete(exec.byKey, semanticKey)
	firstDescription := exec.started[0].Description
	exec.started = nil
	exec.mu.Unlock()

	if err := freshEngine.Restore(context.Background(), exec.states); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if got := exec.startCount(); got != 1 {
		t.Fatalf("Restore started %d tasks, want 1", got)
	}
	if keys := exec.semanticKeys(); len(keys) != 1 || keys[0] != semanticKey {
		t.Fatalf("semantic keys = %v, want %q", keys, semanticKey)
	}
	if exec.started[0].Description != firstDescription {
		t.Fatalf("restored input differs: %q != %q", exec.started[0].Description, firstDescription)
	}
}

type capacityExecutor struct{ *recordingExecutor }

func (x capacityExecutor) StartTask(context.Context, StartTaskRequest) (TaskHandle, error) {
	return TaskHandle{Status: "child_limit_reached"}, nil
}

func TestWorkflowCapacityReleasedByOrdinaryTask(t *testing.T) {
	x := newRecordingExecutor()
	e := newTestEngine(t, capacityExecutor{x})
	d := &Definition{Version: 1, Name: "batch", Nodes: []Node{{ID: "step", Agent: "worker", Prompt: "inspect"}}}
	r, err := e.Start(context.Background(), d, nil)
	if err != nil || r.Nodes["step"].Status != NodeStatusPending {
		t.Fatalf("busy: %+v, %v", r, err)
	}
	e.exec = x
	if err := e.OnTaskTerminal(context.Background(), "ordinary", TaskState{State: "completed"}); err != nil {
		t.Fatal(err)
	}
	if x.startCount() != 1 {
		t.Fatalf("starts=%d", x.startCount())
	}
}

func TestWorkflowChangedRoleBlocksRestore(t *testing.T) {
	e := newTestEngine(t, nil)
	r, x := startTwoNodeRun(t, e)
	r.Agents["verifier"] = AgentCapture{Name: "verifier", Fingerprint: "previous"}
	if err := SaveRuns(e.sessionDir, map[string]*RunRecord{r.RunID: r}); err != nil {
		t.Fatal(err)
	}
	if err := e.LoadRuns(); err != nil {
		t.Fatal(err)
	}
	x.succeed(r.Nodes["inspect"].TaskID, `{"findings":[]}`)
	if err := e.Restore(context.Background(), x.states); err != nil {
		t.Fatal(err)
	}
	if n := e.Snapshot(r.RunID).Nodes["verify"]; n.Status != NodeStatusFailed || !strings.Contains(n.Error, "changed") || x.startCount() != 1 {
		t.Fatalf("unexpected resumed node: %+v", n)
	}
}

func TestRunRecordSurvivesProcessRestart(t *testing.T) {
	dir := t.TempDir()
	exec := newRecordingExecutor()
	e := NewEngine(dir, exec)
	def := validDefinition(t)
	if _, err := e.Start(context.Background(), def, map[string]json.RawMessage{
		"files": json.RawMessage(`["a.go"]`),
	}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "workflows", "runs.json"))
	if err != nil {
		t.Fatalf("run record not written: %v", err)
	}
	if !strings.Contains(string(data), "chordwf:") {
		t.Fatalf("run record lacks semantic key: %s", data)
	}
}
