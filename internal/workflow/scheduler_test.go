package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type recordingExecutor struct {
	mu            sync.Mutex
	started       []StartTaskRequest
	handles       map[string]TaskHandle
	states        map[string]TaskState
	byKey         map[string]string
	cancelled     []string
	failStart     error
	failCancel    error
	cancelPending bool
}

func newRecordingExecutor() *recordingExecutor {
	return &recordingExecutor{
		handles: map[string]TaskHandle{},
		states:  map[string]TaskState{},
		byKey:   map[string]string{},
	}
}

func (e *recordingExecutor) ResolveAgentSnapshot(name, pool string) (AgentCapture, string, error) {
	if pool == "" {
		pool = "default"
	}
	return AgentCapture{Name: name, Fingerprint: "fp:" + name}, pool, nil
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

func (e *recordingExecutor) CancelTask(taskID, reason string) (TaskState, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.failCancel != nil {
		return TaskState{}, e.failCancel
	}
	e.cancelled = append(e.cancelled, taskID)
	if e.cancelPending {
		return TaskState{TaskID: taskID}, nil
	}
	e.states[taskID] = TaskState{TaskID: taskID, State: "cancelled", Summary: reason}
	return e.states[taskID], nil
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

func TestCreateRunDoesNotWriteAfterLoadFailure(t *testing.T) {
	dir := t.TempDir()
	path := testRunPath(dir, "wf")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	original := []byte(`null`)
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}

	e := NewEngine(dir, newRecordingExecutor())
	loadErr := e.RestoreRuns(LoadRuns(dir))
	if loadErr == nil {
		t.Fatal("LoadRuns unexpectedly succeeded")
	}
	def := &Definition{Name: "sample", Nodes: []Node{{ID: "inspect", Agent: "reviewer", Prompt: "Inspect the sample"}}}
	if _, err := e.CreateRun(def, nil); !errors.Is(err, loadErr) {
		t.Fatalf("CreateRun error = %v, want load error %v", err, loadErr)
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(original) {
		t.Fatalf("workflow record changed after failed load: got %s, want %s", after, original)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := e.RestoreRuns(LoadRuns(dir)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateRun(def, nil); err != nil {
		t.Fatalf("CreateRun after successful reload: %v", err)
	}
}

func TestWorkflowTaskRunIDRequiresBoundNode(t *testing.T) {
	e := newTestEngine(t, newRecordingExecutor())
	const runID = "wf-bound"
	admittedKey := SemanticKeyPrefix + runID + ":inspect:1:reviewer"
	pendingKey := SemanticKeyPrefix + runID + ":verify:1:reviewer"
	runs := map[string]*RunRecord{runID: {RunID: runID, Status: RunStatusFailed, Nodes: map[string]*NodeRun{
		"inspect": {ID: "inspect", Status: NodeStatusSucceeded, TaskID: "task-inspect", SemanticKey: admittedKey},
		"verify":  {ID: "verify", Status: NodeStatusDispatching, SemanticKey: pendingKey},
	}}}
	if err := e.RestoreRuns(runs, nil); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		ref  TaskRef
		want bool
	}{
		{"admitted task", TaskRef{TaskID: "task-inspect", SemanticKey: admittedKey}, true},
		{"admission without a task", TaskRef{SemanticKey: pendingKey}, true},
		{"other task with an admitted key", TaskRef{TaskID: "task-other", SemanticKey: admittedKey}, false},
		{"admitted task under another run", TaskRef{TaskID: "task-inspect", SemanticKey: SemanticKeyPrefix + "wf-other:inspect:1:reviewer"}, false},
		{"task without a workflow key", TaskRef{TaskID: "task-inspect"}, false},
	} {
		got, bound, err := e.WorkflowTaskRunID(test.ref)
		if err != nil || bound != test.want || bound && got != runID {
			t.Fatalf("%s: WorkflowTaskRunID = %q, %v, %v; want bound %v", test.name, got, bound, err, test.want)
		}
	}

	loadErr := errors.New("sample load failure")
	if err := e.RestoreRuns(nil, loadErr); !errors.Is(err, loadErr) {
		t.Fatalf("RestoreRuns = %v", err)
	}
	if _, bound, err := e.WorkflowTaskRunID(TaskRef{TaskID: "task-inspect"}); err != nil || bound {
		t.Fatalf("task without a workflow key after load failure = %v, %v; want unbound without error", bound, err)
	}
	if _, _, err := e.WorkflowTaskRunID(TaskRef{TaskID: "task-inspect", SemanticKey: admittedKey}); !errors.Is(err, loadErr) {
		t.Fatalf("workflow task after load failure = %v, want load error", err)
	}
}

func createAndDispatch(ctx context.Context, e *Engine, def *Definition, inputs map[string]json.RawMessage) (*RunRecord, error) {
	if err := Validate(def, ValidateOptions{}); err != nil {
		return nil, err
	}
	id, err := e.CreateRun(def, inputs)
	if err != nil {
		return nil, err
	}
	err = e.Dispatch(ctx, nil)
	return e.Snapshot(id), err
}

func observeAndDispatch(ctx context.Context, e *Engine, state TaskState) error {
	if err := e.ObserveTask(state); err != nil {
		return err
	}
	return e.Dispatch(ctx, nil)
}

func reconcileAndDispatch(ctx context.Context, e *Engine, exec *recordingExecutor) error {
	blocked := e.Reconcile(func(ref TaskRef) (TaskState, error) {
		id := ref.TaskID
		if id == "" {
			id, _ = exec.FindTaskBySemanticKey(ref.SemanticKey)
		}
		state := exec.states[id]
		state.TaskID = id
		return state, nil
	})
	for _, err := range blocked {
		return err
	}
	return e.Dispatch(ctx, nil)
}

func startTwoNodeRun(t *testing.T, e *Engine) (*RunRecord, *recordingExecutor) {
	t.Helper()
	exec := newRecordingExecutor()
	return startTwoNodeRunWithExecutor(t, e, exec, exec)
}

func startTwoNodeRunWithExecutor(t *testing.T, e *Engine, executor Executor, recording *recordingExecutor) (*RunRecord, *recordingExecutor) {
	t.Helper()
	e.exec = executor
	def := validDefinition(t)
	inputs := map[string]json.RawMessage{
		"files": json.RawMessage(`["a.go","b.go"]`),
	}
	run, err := createAndDispatch(t.Context(), e, def, inputs)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	return run, recording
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
	if err := observeAndDispatch(t.Context(), e, state); err != nil {
		t.Fatalf("observe terminal task: %v", err)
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

type bindingFailureExecutor struct {
	*recordingExecutor
	afterStart func()
}

func (x bindingFailureExecutor) StartTask(ctx context.Context, req StartTaskRequest) (TaskHandle, error) {
	handle, err := x.recordingExecutor.StartTask(ctx, req)
	if err == nil {
		x.afterStart()
	}
	return handle, err
}

func TestSchedulerObservesTaskAfterBindingWriteFailure(t *testing.T) {
	exec := newRecordingExecutor()
	e := newTestEngine(t, exec)
	dir := filepath.Join(e.sessionDir, workflowRunsDir)
	backup := dir + ".backup"
	e.exec = bindingFailureExecutor{exec, func() {
		if err := os.Rename(dir, backup); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir, []byte("blocked"), 0o600); err != nil {
			t.Fatal(err)
		}
	}}
	run, err := createAndDispatch(t.Context(), e, validDefinition(t), map[string]json.RawMessage{
		"files": json.RawMessage(`["a.go"]`),
	})
	if err == nil || run == nil {
		t.Fatalf("binding write did not fail after persisting intent: %+v, %v", run, err)
	}
	node := run.Nodes["inspect"]
	if node.Status != NodeStatusDispatching || node.TaskID != "" {
		t.Fatalf("failed write committed the binding: %+v", node)
	}
	taskID, found := exec.FindTaskBySemanticKey(node.SemanticKey)
	if !found {
		t.Fatal("worker not admitted before binding failed")
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(backup, dir); err != nil {
		t.Fatal(err)
	}
	e.exec = exec
	state := exec.succeed(taskID, `{"findings":["sample finding"]}`)
	state.SemanticKey = node.SemanticKey
	if err := observeAndDispatch(t.Context(), e, state); err != nil {
		t.Fatal(err)
	}
	runs, err := LoadRuns(e.sessionDir)
	if err != nil {
		t.Fatal(err)
	}
	saved := runs[run.RunID]
	if n := saved.Nodes["inspect"]; n.TaskID != taskID || n.Status != NodeStatusSucceeded {
		t.Fatalf("did not settle original worker: %+v", n)
	}
	if n := saved.Nodes["verify"]; n.Status != NodeStatusRunning || !strings.Contains(string(n.Input), "sample finding") {
		t.Fatalf("dependent did not receive the result: %+v", n)
	}
	if keys := exec.semanticKeys(); len(keys) != 2 || keys[0] != node.SemanticKey || keys[1] == node.SemanticKey {
		t.Fatalf("unexpected admissions: %v", keys)
	}
}

func TestSchedulerNoOpDoesNotRewriteRuns(t *testing.T) {
	e := newTestEngine(t, nil)
	run, _ := startTwoNodeRun(t, e)
	path := testRunPath(e.sessionDir, run.RunID)
	stamp := time.Unix(1234567890, 0)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if err := e.Reconcile(func(ref TaskRef) (TaskState, error) {
		return TaskState{TaskID: ref.TaskID}, nil
	}); len(err) != 0 {
		t.Fatal(err)
	}
	if err := e.Dispatch(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	stat, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !stat.ModTime().Equal(stamp) {
		t.Fatalf("no-op replaced persisted run: mtime = %v, want %v", stat.ModTime(), stamp)
	}
	if got := e.Snapshot(run.RunID).UpdatedAt; !got.Equal(run.UpdatedAt) {
		t.Fatalf("no-op changed run timestamp from %v to %v", run.UpdatedAt, got)
	}
}

func TestSchedulerAdvanceLeavesHistoricalRecordsUntouched(t *testing.T) {
	dir := t.TempDir()
	history := &RunRecord{
		RunID: "finished", Name: "previous", Status: RunStatusSucceeded,
		Definition: &Definition{Nodes: []Node{{ID: "inspect"}}},
		Nodes:      map[string]*NodeRun{"inspect": {ID: "inspect", Agent: "reviewer", TaskID: "previous-task", Status: NodeStatusSucceeded}},
		Agents:     map[string]AgentCapture{"reviewer": {Name: "reviewer", Fingerprint: "previous"}},
	}
	if err := SaveRun(dir, history); err != nil {
		t.Fatal(err)
	}
	path := testRunPath(dir, history.RunID)
	stamp := time.Unix(1234567890, 0)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	e := NewEngine(dir, nil)
	if err := e.RestoreRuns(LoadRuns(dir)); err != nil {
		t.Fatal(err)
	}
	run, exec := startTwoNodeRun(t, e)
	if err := observeAndDispatch(t.Context(), e, exec.succeed(run.Nodes["inspect"].TaskID, `{"findings":[]}`)); err != nil {
		t.Fatal(err)
	}
	verify := e.Snapshot(run.RunID).Nodes["verify"]
	if verify.Status != NodeStatusRunning || verify.TaskID == "" {
		t.Fatalf("dependent was not admitted: %+v", verify)
	}
	if err := observeAndDispatch(t.Context(), e, exec.succeed(verify.TaskID, `{"confirmed":true}`)); err != nil {
		t.Fatal(err)
	}
	stat, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !stat.ModTime().Equal(stamp) {
		t.Fatal("advancing another run rewrote a historical record")
	}
	if len(e.activeRuns()) != 0 || len(e.ActiveProgressSnapshot()) != 0 {
		t.Fatal("a finished run remained active")
	}
	capture, bound, err := e.AgentCaptureForTask(TaskRef{TaskID: "previous-task"})
	if err != nil || !bound || capture != history.Agents["reviewer"] {
		t.Fatalf("historical task role = %+v, bound = %t, error = %v", capture, bound, err)
	}
	fresh := NewEngine(dir, exec)
	if err := fresh.RestoreRuns(LoadRuns(dir)); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{history.RunID, run.RunID} {
		if record := fresh.Snapshot(id); record == nil || record.Status != RunStatusSucceeded {
			t.Fatalf("restored run %q = %+v, want succeeded", id, record)
		}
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
	if err := observeAndDispatch(t.Context(), e, state); err != nil {
		t.Fatalf("observe terminal task: %v", err)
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
	if err := observeAndDispatch(t.Context(), e, state); err != nil {
		t.Fatalf("observe terminal task: %v", err)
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
	if err := observeAndDispatch(t.Context(), e, state); err != nil {
		t.Fatal(err)
	}
	bad := TaskState{TaskID: first, State: "failed", Summary: "late failure"}
	if err := observeAndDispatch(t.Context(), e, bad); err != nil {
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
	if err := observeAndDispatch(t.Context(), e, state); err != nil {
		t.Fatalf("retry dispatch: %v", err)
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

func TestSchedulerWaitsForDurableCancellation(t *testing.T) {
	e := newTestEngine(t, nil)
	run, exec := startTwoNodeRun(t, e)
	exec.cancelPending = true
	if err := e.Cancel(run.RunID, "user stopped"); !errors.Is(err, ErrCancellationPending) {
		t.Fatalf("Cancel error = %v, want pending cancellation", err)
	}
	pending := e.Snapshot(run.RunID)
	if pending.Status != RunStatusCancelling || pending.Nodes["inspect"].Status != NodeStatusRunning ||
		pending.Nodes["verify"].Status != NodeStatusCancelled {
		t.Fatalf("pending cancellation state = %+v", pending)
	}
	path := testRunPath(e.sessionDir, run.RunID)
	beforeRetry, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Cancel(run.RunID, "user stopped"); !errors.Is(err, ErrCancellationPending) {
		t.Fatalf("retry Cancel error = %v, want pending cancellation", err)
	}
	afterRetry, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterRetry) != string(beforeRetry) {
		t.Fatal("unchanged cancellation retry rewrote the record")
	}
	state := TaskState{TaskID: run.Nodes["inspect"].TaskID, State: "cancelled", Summary: "user stopped"}
	if err := e.ObserveTask(state); err != nil {
		t.Fatal(err)
	}
	blocked := e.Reconcile(func(TaskRef) (TaskState, error) { return state, nil })
	if err := e.Dispatch(t.Context(), blocked); !errors.Is(err, ErrCancellationPending) {
		t.Fatalf("dispatch with node settled but cancellation pending = %v", err)
	}
	exec.cancelPending = false
	if err := e.Dispatch(t.Context(), nil); err != nil {
		t.Fatalf("complete cancellation: %v", err)
	}
	if got := e.Snapshot(run.RunID).Status; got != RunStatusCancelled {
		t.Fatalf("final run status = %s, want cancelled", got)
	}
}

func TestSchedulerCancelFailureDoesNotBlockOtherRuns(t *testing.T) {
	e := newTestEngine(t, nil)
	stopping, exec := startTwoNodeRun(t, e)
	cancelErr := errors.New("worker cannot be stopped")
	exec.failCancel = cancelErr
	if err := e.Cancel(stopping.RunID, "stop"); !errors.Is(err, cancelErr) {
		t.Fatalf("initial cancel error = %v", err)
	}
	ready, err := e.CreateRun(&Definition{Name: "other", Nodes: []Node{
		{ID: "inspect", Agent: "worker", Prompt: "inspect"},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Dispatch(t.Context(), nil); !errors.Is(err, cancelErr) {
		t.Fatalf("dispatch error = %v, want cancellation failure", err)
	}
	if got := e.Snapshot(ready).Nodes["inspect"].Status; got != NodeStatusRunning {
		t.Fatalf("independent run node = %s, want running", got)
	}
	if got := e.Snapshot(stopping.RunID).Status; got != RunStatusCancelling {
		t.Fatalf("blocked run = %s, want cancelling", got)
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
	if err := restored.RestoreRuns(LoadRuns(e.sessionDir)); err != nil {
		t.Fatalf("LoadRuns: %v", err)
	}
	fresh := restored.Snapshot(run.RunID)
	fresh.Nodes["inspect"].TaskID = ""
	fresh.Nodes["inspect"].Status = NodeStatusDispatching
	if err := SaveRun(e.sessionDir, fresh); err != nil {
		t.Fatal(err)
	}
	if err := restored.RestoreRuns(LoadRuns(e.sessionDir)); err != nil {
		t.Fatalf("reload after crash simulation: %v", err)
	}
	exec.mu.Lock()
	exec.started = nil
	exec.mu.Unlock()

	if err := reconcileAndDispatch(t.Context(), restored, exec); err != nil {
		t.Fatalf("reconcile: %v", err)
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
	if err := freshEngine.RestoreRuns(LoadRuns(e.sessionDir)); err != nil {
		t.Fatal(err)
	}
	fresh := freshEngine.Snapshot(run.RunID)
	fresh.Nodes["inspect"].TaskID = ""
	fresh.Nodes["inspect"].Status = NodeStatusDispatching
	if err := SaveRun(e.sessionDir, fresh); err != nil {
		t.Fatal(err)
	}
	if err := freshEngine.RestoreRuns(LoadRuns(e.sessionDir)); err != nil {
		t.Fatalf("reload after crash simulation: %v", err)
	}
	// Remove the durable task so lookup misses, simulating a crash before
	// admission wrote the task record.
	exec.mu.Lock()
	delete(exec.byKey, semanticKey)
	firstDescription := exec.started[0].Description
	exec.started = nil
	exec.mu.Unlock()

	if err := reconcileAndDispatch(t.Context(), freshEngine, exec); err != nil {
		t.Fatalf("reconcile and dispatch: %v", err)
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
	r, err := createAndDispatch(t.Context(), e, d, nil)
	if err != nil || r.Nodes["step"].Status != NodeStatusDispatching {
		t.Fatalf("busy: %+v, %v", r, err)
	}
	e.exec = x
	if err := e.Dispatch(t.Context(), nil); err != nil {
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
	if err := SaveRun(e.sessionDir, r); err != nil {
		t.Fatal(err)
	}
	if err := e.RestoreRuns(LoadRuns(e.sessionDir)); err != nil {
		t.Fatal(err)
	}
	x.succeed(r.Nodes["inspect"].TaskID, `{"findings":[]}`)
	if err := reconcileAndDispatch(t.Context(), e, x); err != nil {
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
	run, err := createAndDispatch(t.Context(), e, def, map[string]json.RawMessage{
		"files": json.RawMessage(`["a.go"]`),
	})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(testRunPath(dir, run.RunID))
	if err != nil {
		t.Fatalf("run record not written: %v", err)
	}
	if !strings.Contains(string(data), "chordwf:") {
		t.Fatalf("run record lacks semantic key: %s", data)
	}
}
