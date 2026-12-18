package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/hook"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/tools"
)

// synchronizedTaskHookRecorder records background hook envelopes from any
// goroutine. The end-to-end external-worker tests fire hooks from worker run
// loops, so unlike recordingBackgroundHookManager this recorder is safe for
// concurrent appends and snapshot reads.
type synchronizedTaskHookRecorder struct {
	mu        sync.Mutex
	envelopes []hook.Envelope
}

func (m *synchronizedTaskHookRecorder) Fire(context.Context, hook.Envelope) (*hook.Result, error) {
	return &hook.Result{Action: hook.ActionContinue}, nil
}

func (m *synchronizedTaskHookRecorder) FireBackground(_ context.Context, env hook.Envelope) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.envelopes = append(m.envelopes, env)
}

func (m *synchronizedTaskHookRecorder) RunAutomation(context.Context, hook.Envelope) ([]hook.AutomationJobResult, error) {
	return nil, nil
}

func (*synchronizedTaskHookRecorder) HasSyncHooks(string) bool { return false }

func (m *synchronizedTaskHookRecorder) snapshot(point string) []hook.Envelope {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []hook.Envelope
	for _, env := range m.envelopes {
		if env.Point == point {
			out = append(out, env)
		}
	}
	return out
}

func taskHookEnvelopes(hooks *recordingBackgroundHookManager, point string) []hook.Envelope {
	var out []hook.Envelope
	for _, env := range hooks.envelopes {
		if env.Point == point {
			out = append(out, env)
		}
	}
	return out
}

func makeTaskHookFileList(n int) []string {
	files := make([]string, n)
	for i := range files {
		files[i] = strings.Repeat("d", i%7+1) + "/file-" + strings.Repeat("x", i%5) + ".go"
	}
	return files
}

func TestCreateSubAgentFiresTaskStartHookOnce(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	hooks := &recordingBackgroundHookManager{}
	a.hookEngine = hooks
	configureNestedDelegationTestRuntime(a, 2)
	a.providerModelRef = "sample/selected-main"
	a.runningModelRef = "sample/running-main"
	focused := newControllableTestSubAgent(t, a, "unrelated-task")
	a.focusedAgent.Store(focused)

	handle, err := a.CreateSubAgent(context.Background(), tools.SubAgentRequest{Description: "child work", AgentType: "worker"})
	if err != nil {
		t.Fatalf("CreateSubAgent: %v", err)
	}
	if handle.Status != "started" {
		t.Fatalf("handle.Status = %q, want started", handle.Status)
	}

	starts := taskHookEnvelopes(hooks, hook.OnTaskStart)
	if len(starts) != 1 {
		t.Fatalf("on_task_start count = %d, want 1 (all envelopes: %#v)", len(starts), hooks.envelopes)
	}
	env := starts[0]
	if env.SessionID != filepath.Base(a.SessionDir()) {
		t.Fatalf("session_id = %q, want the registration session", env.SessionID)
	}
	if env.SelectedModel != "sample/selected-main" || env.RunningModel != "sample/running-main" {
		t.Fatalf("models = (%q, %q), want the main owner's selected and running models", env.SelectedModel, env.RunningModel)
	}
	if env.AgentKind != "main" || env.AgentID != a.instanceID {
		t.Fatalf("envelope emitter = (%q, %q), want the main owner (%q, main)", env.AgentID, env.AgentKind, a.instanceID)
	}
	if env.TurnID != a.currentTurnID() {
		t.Fatalf("envelope turn_id = %d, want the owner's current turn %d", env.TurnID, a.currentTurnID())
	}
	data, ok := env.Data.(map[string]any)
	if !ok {
		t.Fatalf("envelope data type = %T, want map[string]any", env.Data)
	}
	rec := a.taskRecordByTaskID(handle.TaskID)
	if rec == nil {
		t.Fatal("expected durable task record for the admitted task")
	}
	if data["task_id"] != rec.TaskID {
		t.Fatalf("task_id = %#v, want %q", data["task_id"], rec.TaskID)
	}
	if data["attempt"] != uint64(1) {
		t.Fatalf("attempt = %#v, want 1", data["attempt"])
	}
	if data["agent_def_name"] != "worker" {
		t.Fatalf("agent_def_name = %#v, want worker", data["agent_def_name"])
	}
	if data["task_desc"] != "child work" {
		t.Fatalf("task_desc = %#v, want the delegation description", data["task_desc"])
	}
	if data["state"] != string(SubAgentStateRunning) {
		t.Fatalf("state = %#v, want running", data["state"])
	}
	if data["external"] != false {
		t.Fatalf("external = %#v, want false for a SubAgent worker", data["external"])
	}
	if _, ok := data["owner_agent_id"]; !ok {
		t.Fatalf("owner_agent_id missing from start data: %#v", data)
	}
	if _, ok := data["owner_task_id"]; !ok {
		t.Fatalf("owner_task_id missing from start data: %#v", data)
	}
	for _, completionOnly := range []string{"outcome", "summary", "reported_files_changed", "actual_files_changed", "changed_files", "file_attribution_incomplete"} {
		if _, ok := data[completionOnly]; ok {
			t.Fatalf("start data carries completion-only field %q: %#v", completionOnly, data)
		}
	}
}

// A nested delegation's lifecycle events are announced by the owner SubAgent,
// not by the main agent: the envelope identity follows DurableTaskRecord's
// owner, while the worker's identity stays in data.task_*.
func TestCreateSubAgentFromSubAgentOwnerAnnouncesOwnerInEnvelope(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	hooks := &recordingBackgroundHookManager{}
	a.hookEngine = hooks
	configureNestedDelegationTestRuntime(a, 2)
	parent := newControllableTestSubAgent(t, a, "adhoc-parent")
	a.providerModelRef = "sample/selected-main"
	a.runningModelRef = "sample/running-main"
	parent.depth = 1
	parent.delegation = config.DelegationConfig{MaxChildren: 2, MaxDepth: 2}

	handle, err := a.CreateSubAgent(tools.WithTaskID(tools.WithAgentID(context.Background(), parent.instanceID), parent.taskID), tools.SubAgentRequest{Description: "child work", AgentType: "worker"})
	if err != nil {
		t.Fatalf("CreateSubAgent: %v", err)
	}
	if handle.Status != "started" {
		t.Fatalf("handle.Status = %q, want started", handle.Status)
	}
	starts := taskHookEnvelopes(hooks, hook.OnTaskStart)
	if len(starts) != 1 {
		t.Fatalf("on_task_start count = %d, want 1", len(starts))
	}
	env := starts[0]
	if env.AgentID != parent.instanceID || env.AgentKind != "sub" {
		t.Fatalf("envelope emitter = (%q, %q), want the owner SubAgent (%q, sub)", env.AgentID, env.AgentKind, parent.instanceID)
	}
	if selected, running := subSelectedModelRef(parent), subRunningModelRef(parent); selected == "" || env.SelectedModel != selected || env.RunningModel != running {
		t.Fatalf("models = (%q, %q), want nested owner models (%q, %q)", env.SelectedModel, env.RunningModel, selected, running)
	}
	data := env.Data.(map[string]any)
	if data["owner_agent_id"] != parent.instanceID || data["owner_task_id"] != parent.taskID {
		t.Fatalf("owner identity = (%#v, %#v), want (%q, %q)", data["owner_agent_id"], data["owner_task_id"], parent.instanceID, parent.taskID)
	}
	if data["depth"] != parent.depth+1 {
		t.Fatalf("depth = %#v, want %d", data["depth"], parent.depth+1)
	}
}

func TestRehydrateSameAttemptDoesNotFireTaskStartHook(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	hooks := &recordingBackgroundHookManager{}
	a.hookEngine = hooks
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"restorer": {
			Name:   "restorer",
			Mode:   config.AgentModeSubAgent,
			Models: map[string][]string{"default": {"sample/test-model"}},
		},
	})
	a.SetLLMFactory(func(string, []string, string) (*llm.Client, error) { return newTestLLMClient(), nil })
	record := &DurableTaskRecord{
		TaskID:           "adhoc-rehydrate-same-attempt",
		AgentDefName:     "restorer",
		TaskDesc:         "resume parked work",
		State:            string(SubAgentStateWaitingOwner),
		ResumePolicy:     taskResumePolicyNotify,
		LatestInstanceID: "restorer-old",
		InstanceHistory:  []string{"restorer-old"},
		RuntimeParked:    true,
	}
	a.setTaskRecords(map[string]*DurableTaskRecord{record.TaskID: cloneDurableTaskRecord(record)})

	if _, _, err := a.rehydrateTask(record); err != nil {
		t.Fatalf("rehydrateTask: %v", err)
	}
	if starts := taskHookEnvelopes(hooks, hook.OnTaskStart); len(starts) != 0 {
		t.Fatalf("same-attempt rehydrate fired on_task_start: %#v", starts)
	}
}

func TestRehydrateNewAttemptFiresTaskStartHook(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	hooks := &recordingBackgroundHookManager{}
	a.hookEngine = hooks
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"restorer": {
			Name:   "restorer",
			Mode:   config.AgentModeSubAgent,
			Models: map[string][]string{"default": {"sample/test-model"}},
		},
	})
	a.SetLLMFactory(func(string, []string, string) (*llm.Client, error) { return newTestLLMClient(), nil })
	record := &DurableTaskRecord{
		TaskID:           "adhoc-rehydrate-new-attempt",
		AgentDefName:     "restorer",
		TaskDesc:         "redo settled work",
		State:            string(SubAgentStateCompleted),
		ResumePolicy:     taskResumePolicyNotify,
		LatestInstanceID: "restorer-old",
		InstanceHistory:  []string{"restorer-old"},
		RuntimeParked:    true,
	}
	a.setTaskRecords(map[string]*DurableTaskRecord{record.TaskID: cloneDurableTaskRecord(record)})

	if _, _, err := a.rehydrateTask(record); err != nil {
		t.Fatalf("rehydrateTask: %v", err)
	}
	starts := taskHookEnvelopes(hooks, hook.OnTaskStart)
	if len(starts) != 1 {
		t.Fatalf("on_task_start count = %d, want 1 for the attempt-bumping rehydrate", len(starts))
	}
	data := starts[0].Data.(map[string]any)
	if data["attempt"] != uint64(2) {
		t.Fatalf("attempt = %#v, want 2 for the reopened attempt", data["attempt"])
	}
	if data["task_id"] != record.TaskID || data["agent_def_name"] != "restorer" {
		t.Fatalf("start identity = %#v, want the reactivated task", data)
	}
}

func TestBeginNextAttemptFiresTaskStartHook(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	hooks := &recordingBackgroundHookManager{}
	a.hookEngine = hooks
	sub := newControllableTestSubAgent(t, a, "task-next-attempt-hooks")

	if _, _, err := a.commitTerminalTask(sub, SubAgentStateCompleted, "done", "task completed", nil); err != nil {
		t.Fatalf("commitTerminalTask: %v", err)
	}
	if err := a.beginNextTaskAttemptForLiveSub(sub); err != nil {
		t.Fatalf("beginNextTaskAttemptForLiveSub: %v", err)
	}
	starts := taskHookEnvelopes(hooks, hook.OnTaskStart)
	if len(starts) != 1 {
		t.Fatalf("on_task_start count = %d, want 1 for the reopened attempt", len(starts))
	}
	data := starts[0].Data.(map[string]any)
	if data["attempt"] != uint64(2) || data["state"] != string(SubAgentStateIdle) {
		t.Fatalf("new attempt start data = %#v, want attempt 2 in idle", data)
	}
	rec := a.taskRecordByTaskID(sub.taskID)
	if rec == nil || rec.Attempt != 2 {
		t.Fatalf("record attempt after reopen = %+v, want 2", rec)
	}
}

func TestCommitTerminalTaskFiresTaskCompleteHookOnce(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	hooks := &recordingBackgroundHookManager{}
	a.hookEngine = hooks
	sub := newControllableTestSubAgent(t, a, "task-complete-hooks")

	completion := &CompletionEnvelope{
		Summary:                   "finished the refactor",
		ReportedFilesChanged:      []string{"reported/a.go", "reported/b.go"},
		ActualFilesChanged:        []string{"actual/a.go"},
		FileAttributionIncomplete: true,
	}
	settlement, durable, err := a.commitTerminalTask(sub, SubAgentStateCompleted, "self reported", "task completed", completion)
	if err != nil || !durable {
		t.Fatalf("commitTerminalTask = (settlement=%#v, durable=%v, err=%v), want a durable settlement", settlement, durable, err)
	}

	completions := taskHookEnvelopes(hooks, hook.OnTaskComplete)
	if len(completions) != 1 {
		t.Fatalf("on_task_complete count = %d, want 1 (all envelopes: %#v)", len(completions), hooks.envelopes)
	}
	env := completions[0]
	if env.AgentKind != "main" || env.AgentID != a.instanceID {
		t.Fatalf("envelope emitter = (%q, %q), want the main owner", env.AgentID, env.AgentKind)
	}
	data, ok := env.Data.(map[string]any)
	if !ok {
		t.Fatalf("envelope data type = %T, want map[string]any", env.Data)
	}
	if data["task_id"] != sub.taskID {
		t.Fatalf("task_id = %#v, want %q", data["task_id"], sub.taskID)
	}
	if data["attempt"] != uint64(1) {
		t.Fatalf("attempt = %#v, want 1", data["attempt"])
	}
	if data["agent_def_name"] != "worker" {
		t.Fatalf("agent_def_name = %#v, want worker", data["agent_def_name"])
	}
	if data["outcome"] != string(SubAgentStateCompleted) {
		t.Fatalf("outcome = %#v, want completed", data["outcome"])
	}
	if _, ok := data["state"]; ok {
		t.Fatalf("complete data carries a state field duplicating outcome: %#v", data)
	}
	if data["summary"] != "self reported" {
		t.Fatalf("summary = %#v, want the settlement summary", data["summary"])
	}
	if data["external"] != false {
		t.Fatalf("external = %#v, want false for a SubAgent worker", data["external"])
	}
	if got, ok := data["reported_files_changed"].([]string); !ok || len(got) != 2 || got[0] != "reported/a.go" || got[1] != "reported/b.go" {
		t.Fatalf("reported_files_changed = %#v, want the worker self-report", data["reported_files_changed"])
	}
	if got, ok := data["actual_files_changed"].([]string); !ok || len(got) != 1 || got[0] != "actual/a.go" {
		t.Fatalf("actual_files_changed = %#v, want the runtime observation", data["actual_files_changed"])
	}
	if got, ok := data["changed_files"].([]any); !ok || len(got) != 1 || got[0].(map[string]any)["path"] != "actual/a.go" {
		t.Fatalf("changed_files = %#v, want a mirror of the observed actual_files_changed", data["changed_files"])
	}
	if data["reported_files_changed_truncated"] != false || data["actual_files_changed_truncated"] != false {
		t.Fatalf("truncation flags = (%#v, %#v), want both false", data["reported_files_changed_truncated"], data["actual_files_changed_truncated"])
	}
	if data["file_attribution_incomplete"] != true {
		t.Fatalf("file_attribution_incomplete = %#v, want the settlement envelope value", data["file_attribution_incomplete"])
	}

	// Re-committing the identical durable settlement appends nothing to the
	// journal, so it must not re-announce the outcome.
	if _, _, err := a.commitTerminalTask(sub, SubAgentStateCompleted, "self reported", "task completed", completion); err != nil {
		t.Fatalf("duplicate commitTerminalTask: %v", err)
	}
	if completions := taskHookEnvelopes(hooks, hook.OnTaskComplete); len(completions) != 1 {
		t.Fatalf("on_task_complete count after duplicate commit = %d, want 1", len(completions))
	}
}

func TestCommitTerminalTaskFiresCompleteForFailedAndCancelled(t *testing.T) {
	for _, tc := range []struct {
		state   SubAgentState
		summary string
	}{
		{state: SubAgentStateFailed, summary: "model pool exhausted"},
		{state: SubAgentStateCancelled, summary: "cancelled by owner"},
	} {
		t.Run(string(tc.state), func(t *testing.T) {
			t.Parallel()
			a := newTestMainAgent(t, t.TempDir())
			hooks := &recordingBackgroundHookManager{}
			a.hookEngine = hooks
			sub := newControllableTestSubAgent(t, a, "task-complete-"+string(tc.state))

			if _, durable, err := a.commitTerminalTask(sub, tc.state, tc.summary, "closed", nil); err != nil || !durable {
				t.Fatalf("commitTerminalTask = (durable=%v, err=%v), want a durable settlement", durable, err)
			}
			completions := taskHookEnvelopes(hooks, hook.OnTaskComplete)
			if len(completions) != 1 {
				t.Fatalf("on_task_complete count = %d, want 1", len(completions))
			}
			data := completions[0].Data.(map[string]any)
			if data["outcome"] != string(tc.state) {
				t.Fatalf("outcome = %#v, want %q", data["outcome"], tc.state)
			}
			if data["summary"] != tc.summary {
				t.Fatalf("summary = %#v, want %q", data["summary"], tc.summary)
			}
			if got, ok := data["changed_files"].([]any); !ok || len(got) != 0 {
				t.Fatalf("changed_files = %#v, want an empty list without a completion envelope", data["changed_files"])
			}
		})
	}
}

func TestDetachedSettlementFiresTaskCompleteHook(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	hooks := &recordingBackgroundHookManager{}
	a.hookEngine = hooks
	record := &DurableTaskRecord{
		TaskID:       "task-detached-hooks",
		AgentDefName: "worker",
		TaskDesc:     "parked task",
		Attempt:      1,
		State:        string(SubAgentStateWaitingOwner),
		OwnerAgentID: "worker-previous",
		OwnerTaskID:  "parked-owner",
	}
	a.setTaskRecords(map[string]*DurableTaskRecord{
		record.TaskID: record,
		record.OwnerTaskID: {
			TaskID:           record.OwnerTaskID,
			LatestInstanceID: record.OwnerAgentID,
			SelectedModelRef: "sample/parked-selected",
			RunningModelRef:  "sample/parked-running",
		},
	})

	if got := a.settleDetachedTerminalTask(record.TaskID, SubAgentStateCancelled, "expired while parked", "expired"); got != SubAgentStateCancelled {
		t.Fatalf("settleDetachedTerminalTask = %v, want cancelled", got)
	}
	completions := taskHookEnvelopes(hooks, hook.OnTaskComplete)
	if len(completions) != 1 {
		t.Fatalf("on_task_complete count = %d, want 1", len(completions))
	}
	data := completions[0].Data.(map[string]any)
	if data["task_id"] != record.TaskID || data["outcome"] != string(SubAgentStateCancelled) {
		t.Fatalf("detached completion data = %#v, want the settled outcome", data)
	}
	if data["attempt"] != uint64(1) {
		t.Fatalf("attempt = %#v, want 1", data["attempt"])
	}
	// The detached sweep runs outside any turn: the owner's envelope turn_id is
	// unset rather than a stale turn.
	if completions[0].TurnID != 0 {
		t.Fatalf("detached completion turn_id = %d, want 0", completions[0].TurnID)
	}
	env := completions[0]
	if env.AgentID != record.OwnerAgentID || env.AgentKind != "sub" ||
		env.SelectedModel != "sample/parked-selected" || env.RunningModel != "sample/parked-running" {
		t.Fatalf("detached completion owner = (%q, %q, %q, %q), want the parked owner's identity and recorded models",
			env.AgentID, env.AgentKind, env.SelectedModel, env.RunningModel)
	}
}

func TestTaskCompleteHookFiresOnFirstSuccessfulSettlementRetry(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	hooks := &recordingBackgroundHookManager{}
	a.hookEngine = hooks
	sub := newControllableTestSubAgent(t, a, "task-retry-hooks")
	dir := a.SessionDir()
	path := taskSettlementJournalPath(dir)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, durable, err := a.commitTerminalTask(sub, SubAgentStateCompleted, "finished", "task completed", nil); durable || err == nil {
		t.Fatalf("blocked append = (durable=%v, err=%v), want a failed journal append", durable, err)
	}
	if got := taskHookEnvelopes(hooks, hook.OnTaskComplete); len(got) != 0 {
		t.Fatalf("failed append emitted a completion: %#v", got)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	key := taskAttemptKey{TaskID: sub.taskID, Attempt: 1}
	for range 2 {
		record, err := a.retryTaskSettlementDurability(key)
		if err != nil || record == nil || !record.SettlementDurable {
			t.Fatalf("retry = (%+v, %v), want a durable settlement", record, err)
		}
		got := taskHookEnvelopes(hooks, hook.OnTaskComplete)
		if len(got) != 1 {
			t.Fatalf("completion count = %d, want 1", len(got))
		}
		data := got[0].Data.(map[string]any)
		if got[0].SessionID != filepath.Base(dir) || data["task_id"] != key.TaskID || data["attempt"] != key.Attempt ||
			data["outcome"] != string(SubAgentStateCompleted) {
			t.Fatalf("completion = %#v, want the settlement from the original session", got[0])
		}
	}
}

func TestDetachedSettlementRollbackDoesNotFireTaskCompleteHook(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	hooks := &recordingBackgroundHookManager{}
	a.hookEngine = hooks
	record := &DurableTaskRecord{
		TaskID:       "task-detached-rollback-hooks",
		AgentDefName: "worker",
		TaskDesc:     "parked task",
		Attempt:      1,
		State:        string(SubAgentStateWaitingOwner),
	}
	a.setTaskRecords(map[string]*DurableTaskRecord{record.TaskID: cloneDurableTaskRecord(record)})

	// The guard accepts the stale-scan record read but refuses at the commit
	// point, so the journal append lands and must then be rolled back.
	calls := 0
	guard := func(*DurableTaskRecord) bool {
		calls++
		return calls == 1
	}
	if got := a.settleDetachedTerminalTaskGuarded(record.TaskID, SubAgentStateCancelled, "expired", "expired", guard); got != "" {
		t.Fatalf("settleDetachedTerminalTaskGuarded = %q, want the guarded back-off to return no outcome", got)
	}
	if calls != 2 {
		t.Fatalf("guard calls = %d, want 2 (record read + commit check)", calls)
	}
	settlements, err := loadTaskSettlements(a.sessionDir)
	if err != nil || len(settlements) != 0 {
		t.Fatalf("settlement journal after rolled-back detached guard = %#v, %v, want the append rolled back", settlements, err)
	}
	if completions := taskHookEnvelopes(hooks, hook.OnTaskComplete); len(completions) != 0 {
		t.Fatalf("rolled-back detached settlement fired on_task_complete: %#v", completions)
	}
}

func TestLiveGuardedCommitRollbackDoesNotFireTaskCompleteHook(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	hooks := &recordingBackgroundHookManager{}
	a.hookEngine = hooks
	sub := newControllableTestSubAgent(t, a, "task-live-rollback-hooks")
	sub.setState(SubAgentStateWaitingOwner, "needs main reply")
	a.noteSubAgentStateTransition(sub, SubAgentStateWaitingOwner)
	a.subs.mu.Lock()
	if rec := a.subs.taskRecords[sub.taskID]; rec != nil {
		rec.State = string(SubAgentStateWaitingOwner)
	}
	a.subs.mu.Unlock()

	// The owner reply lands between the journal append and the guarded CAS, so
	// the refused expiry rolls its Cancelled append back.
	a.terminalCommitGuardHook = func() {
		a.terminalCommitGuardHook = nil
		sub.setState(SubAgentStateRunning, "owner resumed the worker")
	}
	if _, _, err := a.commitTerminalTaskFrom(sub, SubAgentStateWaitingOwner, SubAgentStateCancelled, "expired", "expired", nil); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("guarded terminal commit error = %v, want the reactivation to refuse the expiry", err)
	}
	if completions := taskHookEnvelopes(hooks, hook.OnTaskComplete); len(completions) != 0 {
		t.Fatalf("rolled-back guarded settlement fired on_task_complete: %#v", completions)
	}

	if _, _, err := a.commitTerminalTask(sub, SubAgentStateCompleted, "done later", "task completed", nil); err != nil {
		t.Fatalf("completion after rolled-back guard: %v", err)
	}
	completions := taskHookEnvelopes(hooks, hook.OnTaskComplete)
	if len(completions) != 1 {
		t.Fatalf("on_task_complete count after genuine completion = %d, want 1", len(completions))
	}
	if data := completions[0].Data.(map[string]any); data["outcome"] != string(SubAgentStateCompleted) {
		t.Fatalf("genuine completion outcome = %#v, want completed", data["outcome"])
	}
}

func TestExternalSettlementFiresTaskCompleteHook(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	hooks := &recordingBackgroundHookManager{}
	a.hookEngine = hooks
	configureExternalTestRuntime(t, a, "claude", `"*": allow`)
	w := newTestExternalRuntime(t, a, "task-external-hooks")
	w.agentDef = a.agentConfigs["external-worker"]
	w.backend = *w.agentDef.Backend
	w.sessionEpoch = a.currentRecoveryOwnership().epoch
	// This fixture never launched a process; its cleanup is proven.
	w.processEnded = true
	a.subs.mu.Lock()
	a.subs.taskRecords[w.taskID].ExternalSession = &ExternalTaskSession{Backend: config.BackendKindClaudeCode}
	a.subs.mu.Unlock()

	// The worker holds the recovery owner of its journal. Make an accidental
	// lookup of the main agent's current directory distinguishable.
	journalDir := a.currentRecoveryOwnership().dir
	a.sessionDir = t.TempDir()
	w.finishSuccess("Fixture done.")
	if !w.terminalSettlementDurable {
		t.Fatal("external settlement was not durable")
	}
	completions := taskHookEnvelopes(hooks, hook.OnTaskComplete)
	if len(completions) != 1 {
		t.Fatalf("on_task_complete count = %d, want 1", len(completions))
	}
	if completions[0].SessionID != filepath.Base(journalDir) {
		t.Fatalf("session_id = %q, want journal session %q", completions[0].SessionID, filepath.Base(journalDir))
	}
	data := completions[0].Data.(map[string]any)
	if data["task_id"] != w.taskID || data["outcome"] != string(SubAgentStateCompleted) {
		t.Fatalf("external completion identity = %#v, want the settled task", data)
	}
	if data["external"] != true {
		t.Fatalf("external = %#v, want true for an external backend task", data["external"])
	}
	if data["summary"] != "Fixture done." {
		t.Fatalf("summary = %#v, want the settlement summary", data["summary"])
	}
}

func TestExternalSettlementJournalFailureDoesNotFireTaskCompleteHook(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	hooks := &recordingBackgroundHookManager{}
	a.hookEngine = hooks
	configureExternalTestRuntime(t, a, "claude", `"*": allow`)
	w := newTestExternalRuntime(t, a, "task-external-hook-failure")
	w.agentDef = a.agentConfigs["external-worker"]
	w.backend = *w.agentDef.Backend
	w.processEnded = true
	// Barrier: the settlement journal path is a directory, so the append fails.
	path := taskSettlementJournalPath(a.SessionDir())
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}

	w.finishSuccess("Fixture done.")
	if w.terminalSettlementDurable {
		t.Fatal("settlement reported durable despite the journal failure")
	}
	if completions := taskHookEnvelopes(hooks, hook.OnTaskComplete); len(completions) != 0 {
		t.Fatalf("failed settlement append fired on_task_complete: %#v", completions)
	}
}

// TestExternalTaskLifecycleHooksFireAcrossAttempts drives the real external
// backend through two attempts: the fresh admission and the attempt-bumping
// resume each announce exactly one start, and each settled attempt announces
// exactly one completion.
func TestExternalTaskLifecycleHooksFireAcrossAttempts(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	script := writeFakeClaude(t, `
printf '%s\n' '{"type":"system","subtype":"init","session_id":"11111111-1111-4111-8111-111111111111"}'
printf '%s\n' '{"type":"result","subtype":"success","result":"Done."}'
`)
	a := newTestMainAgent(t, root)
	hooks := &synchronizedTaskHookRecorder{}
	a.hookEngine = hooks
	configureExternalTestRuntime(t, a, script, `"*": allow`)

	handle, err := a.CreateSubAgent(context.Background(), tools.SubAgentRequest{AgentType: "external-worker", Description: "Initial input."})
	if err != nil {
		t.Fatal(err)
	}
	first := driveExternalTask(t, a, handle.TaskID)
	if first.State != string(SubAgentStateCompleted) || first.ExternalSession == nil || !first.ExternalSession.SessionEstablished {
		t.Fatalf("first attempt = %+v", first.ExternalSession)
	}
	// The settled attempt is reopened: the external resume bumps the attempt
	// and must announce the new attempt like a fresh admission.
	a.subs.mu.Lock()
	record := a.subs.taskRecords[handle.TaskID]
	record.ExternalSession.SessionEstablished = false
	record.ExternalSession.ProcessEnded = true
	a.subs.mu.Unlock()
	if _, err := a.rehydrateExternalTask(record, "Fresh input.", nil); err != nil {
		t.Fatalf("fresh-session rehydrate: %v", err)
	}
	second := driveExternalTask(t, a, handle.TaskID)
	if second.Attempt != 2 || second.State != string(SubAgentStateCompleted) {
		t.Fatalf("second attempt = %+v", second)
	}

	starts := hooks.snapshot(hook.OnTaskStart)
	if len(starts) != 2 {
		t.Fatalf("on_task_start count = %d, want one per attempt", len(starts))
	}
	for _, env := range starts {
		data := env.Data.(map[string]any)
		if data["task_id"] != handle.TaskID || data["external"] != true {
			t.Fatalf("start data = %#v, want the external task", data)
		}
		if env.AgentKind != "main" || env.AgentID == "" {
			t.Fatalf("start envelope emitter = (%q, %q), want the main owner", env.AgentID, env.AgentKind)
		}
	}
	if data := starts[1].Data.(map[string]any); data["attempt"] != uint64(2) {
		t.Fatalf("resume start attempt = %#v, want 2", data["attempt"])
	}
	completions := hooks.snapshot(hook.OnTaskComplete)
	if len(completions) != 2 {
		t.Fatalf("on_task_complete count = %d, want one per attempt", len(completions))
	}
	if data := completions[1].Data.(map[string]any); data["attempt"] != uint64(2) || data["outcome"] != string(SubAgentStateCompleted) || data["external"] != true {
		t.Fatalf("second completion data = %#v", data)
	}
}

func TestTaskHookPayloadTruncationBoundaries(t *testing.T) {
	t.Parallel()
	longText := strings.Repeat("s", taskHookMaxTextBytes+100)
	record := &DurableTaskRecord{
		TaskID:       "task-truncate",
		AgentDefName: "worker",
		TaskDesc:     longText,
		Attempt:      2,
		LastSummary:  longText,
	}
	settlement := &TaskSettlement{
		TaskID:  record.TaskID,
		Attempt: 2,
		Outcome: string(SubAgentStateCompleted),
		Summary: longText,
		Completion: &CompletionEnvelope{
			ReportedFilesChanged: makeTaskHookFileList(taskHookMaxFileEntries + 1),
			ActualFilesChanged:   makeTaskHookFileList(taskHookMaxFileEntries),
		},
	}

	data := buildTaskCompleteHookData(record, settlement)
	if got := data["summary"].(string); len(got) != taskHookMaxTextBytes || got != longText[:taskHookMaxTextBytes] {
		t.Fatalf("summary length = %d, want the %d-byte prefix", len(got), taskHookMaxTextBytes)
	}
	if got := data["task_desc"].(string); len(got) != taskHookMaxTextBytes {
		t.Fatalf("task_desc length = %d, want the %d-byte prefix", len(got), taskHookMaxTextBytes)
	}
	reported, ok := data["reported_files_changed"].([]string)
	if !ok || len(reported) != taskHookMaxFileEntries || reported[0] != settlement.Completion.ReportedFilesChanged[0] {
		t.Fatalf("reported_files_changed = %#v, want the first %d entries", data["reported_files_changed"], taskHookMaxFileEntries)
	}
	if data["reported_files_changed_truncated"] != true {
		t.Fatalf("reported truncation flag = %#v, want true at %d entries", data["reported_files_changed_truncated"], taskHookMaxFileEntries+1)
	}
	actual, ok := data["actual_files_changed"].([]string)
	if !ok || len(actual) != taskHookMaxFileEntries {
		t.Fatalf("actual_files_changed = %#v, want all %d entries", data["actual_files_changed"], taskHookMaxFileEntries)
	}
	if changed, ok := data["changed_files"].([]any); !ok || len(changed) != taskHookMaxFileEntries || changed[0].(map[string]any)["path"] != actual[0] {
		t.Fatalf("changed_files = %#v, want the truncated observed list", data["changed_files"])
	}
	if data["actual_files_changed_truncated"] != false {
		t.Fatalf("actual truncation flag = %#v, want false at the boundary", data["actual_files_changed_truncated"])
	}

	// Exactly the entry cap is not truncated.
	settlement.Completion.ReportedFilesChanged = makeTaskHookFileList(taskHookMaxFileEntries)
	data = buildTaskCompleteHookData(record, settlement)
	if data["reported_files_changed_truncated"] != false {
		t.Fatal("reported truncation flag = true exactly at the entry cap")
	}

	// No completion envelope: the lists stay present, empty arrays instead of
	// nil, so hook consumers always see a JSON array.
	settlement.Completion = nil
	data = buildTaskCompleteHookData(record, settlement)
	for _, key := range []string{"reported_files_changed", "actual_files_changed"} {
		if got, ok := data[key].([]string); !ok || len(got) != 0 {
			t.Fatalf("%s without envelope = %#v (%T), want an empty list", key, data[key], data[key])
		}
	}
	if got, ok := data["changed_files"].([]any); !ok || len(got) != 0 {
		t.Fatalf("changed_files without envelope = %#v (%T), want an empty list", data["changed_files"], data["changed_files"])
	}
	if data["file_attribution_incomplete"] != false {
		t.Fatalf("file_attribution_incomplete without envelope = %#v, want false", data["file_attribution_incomplete"])
	}
	if got := data["summary"].(string); got != longText[:taskHookMaxTextBytes] {
		t.Fatalf("summary without envelope = %d bytes, want the record summary prefix", len(got))
	}

	// A multi-byte summary truncates on a rune boundary, not mid-rune.
	settlement.Summary = strings.Repeat("甲", taskHookMaxTextBytes)
	data = buildTaskCompleteHookData(record, settlement)
	summary := data["summary"].(string)
	if !utf8.ValidString(summary) || len(summary) > taskHookMaxTextBytes || len(summary) == 0 {
		t.Fatalf("multi-byte summary = %d bytes, want a valid UTF-8 prefix within %d bytes", len(summary), taskHookMaxTextBytes)
	}

	startData := buildTaskStartHookData(record, false)
	if got := startData["task_desc"].(string); len(got) != taskHookMaxTextBytes {
		t.Fatalf("start task_desc length = %d, want the %d-byte prefix", len(got), taskHookMaxTextBytes)
	}
}

// TestTaskCompleteHookObservedFilesDriveFilters pins the filter contract: the
// payload's changed_files key feeds the engine's path and changed-file filters,
// so min_changed_files applies to the runtime-observed list, not the worker's
// self-report.
func TestTaskCompleteHookObservedFilesDriveFilters(t *testing.T) {
	t.Parallel()
	record := &DurableTaskRecord{TaskID: "task-filter", AgentDefName: "worker", Attempt: 1}
	settlement := &TaskSettlement{
		TaskID:  record.TaskID,
		Attempt: 1,
		Outcome: string(SubAgentStateCompleted),
		Completion: &CompletionEnvelope{
			ReportedFilesChanged: []string{"self-reported/a.go", "self-reported/b.go", "self-reported/c.go"},
			ActualFilesChanged:   []string{"observed/one.go"},
		},
	}
	env := newHookEnvelope(hook.OnTaskComplete, "/tmp/sessions/test", 0, "main-1", "main", t.TempDir(), "sample/test-model", "sample/test-model", buildTaskCompleteHookData(record, settlement))

	// ran reports whether an observer hook with the given filters actually
	// executed, detected through its marker file.
	ran := func(t *testing.T, def hook.HookDef) bool {
		t.Helper()
		marker := filepath.Join(t.TempDir(), "marker")
		def.Name = "probe"
		def.Point = hook.OnTaskComplete
		def.Command = hook.Command{Shell: "touch " + marker}
		engine := hook.NewCommandEngineFromList([]hook.HookDef{def})
		if _, err := engine.Fire(context.Background(), env); err != nil {
			t.Fatalf("observer hook fire: %v", err)
		}
		_, err := os.Stat(marker)
		return err == nil
	}

	if ran(t, hook.HookDef{MinChangedFiles: 2}) {
		t.Fatal("min_changed_files=2 hook ran although only one file was observed")
	}
	if !ran(t, hook.HookDef{MinChangedFiles: 1}) {
		t.Fatal("min_changed_files=1 hook was skipped with one observed file")
	}
	if !ran(t, hook.HookDef{Paths: []string{"observed/*.go"}}) {
		t.Fatal("paths filter did not match the observed changed file")
	}
	if ran(t, hook.HookDef{Paths: []string{"self-reported/*.go"}}) {
		t.Fatal("paths filter matched the worker self-reported list instead of the observed one")
	}
	// only_on_error never applies: task payloads carry no error key.
	if ran(t, hook.HookDef{OnlyOnError: true}) {
		t.Fatal("only_on_error hook ran for a task event")
	}
}
