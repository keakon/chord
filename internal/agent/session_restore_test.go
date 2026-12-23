package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/analytics"
	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/hook"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/mcp"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
)

func TestFilterRestoredTodosDropsStaleCompactionTodos(t *testing.T) {
	todos := []tools.TodoItem{{ID: "old", Status: "in_progress", Content: "old task"}}
	msgs := []message.Message{{Role: "user", IsCompactionSummary: true, Content: `[Context Summary]
## Current User Request
- Latest Done rejected reason: new task

## Todo State
- Active/relevant to latest request:
  - Latest Done rejected reason: new task
- Completed/background:
  - (none classified)
- Stale/superseded:
  - [in_progress] old: old task

## SubAgent State
- none`}}

	if got := filterRestoredTodosByLatestCompactionSummary(msgs, todos); len(got) != 0 {
		t.Fatalf("restored todos = %#v, want stale todos dropped", got)
	}
}

func TestRestoreUsageEvidenceReusesLedgerScanForAgentModelRefs(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := filepath.Join(projectRoot, "session")
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	ledger := analytics.NewUsageLedger(sessionDir, projectRoot)
	if err := ledger.AppendEvent(analytics.UsageEvent{
		AgentID:          "worker-1",
		SelectedModelRef: "provider/selected",
		RunningModelRef:  "provider/running",
		UsageRaw:         analytics.UsageSnapshot{InputTokens: 7},
	}); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}
	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	loaded := &loadedSessionState{}

	a.restoreSessionEvidence(loaded, sessionDir)

	refs := loaded.AgentModelRefs["worker-1"]
	if refs.Selected != "provider/selected" || refs.Running != "provider/running" {
		t.Fatalf("restored model refs = %#v", refs)
	}
	if loaded.UsageStats.InputTokens != 7 {
		t.Fatalf("restored input tokens = %d, want 7 uncached tokens", loaded.UsageStats.InputTokens)
	}
	if loaded.ContextUsage.InputTokens != 7 {
		t.Fatalf("restored context input tokens = %d, want 7", loaded.ContextUsage.InputTokens)
	}
}

// appendUsageEventLine writes one raw usage.jsonl line. Going through a ledger
// would also rewrite usage-summary.json, which the test needs to keep stale.
func appendUsageEventLine(t *testing.T, sessionDir string, event analytics.UsageEvent) {
	t.Helper()
	data, err := json.Marshal(event)
	if err != nil {
		t.Fatalf("marshal usage event: %v", err)
	}
	f, err := os.OpenFile(filepath.Join(sessionDir, "usage.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open usage.jsonl: %v", err)
	}
	if _, err := f.Write(append(data, '\n')); err != nil {
		f.Close()
		t.Fatalf("write usage.jsonl: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close usage.jsonl: %v", err)
	}
}

// TestRestoreScanFailureDoesNotPrimeSummaryCursor pins the cursor handed to the
// restored ledger: only a completed evidence scan may prime it. Priming with the
// empty cursor of a failed scan makes the first append adopt the stale on-disk
// summary — an empty cursor matches a summary that has none — so every event the
// scan missed stays uncounted and is then written back to disk.
func TestRestoreScanFailureDoesNotPrimeSummaryCursor(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "restore-scan-failure")
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	// A directory where usage.jsonl belongs fails the evidence scan (EISDIR)
	// without making the path unusable for the append below.
	if err := os.Mkdir(filepath.Join(sessionDir, "usage.jsonl"), 0o700); err != nil {
		t.Fatalf("mkdir usage.jsonl: %v", err)
	}
	staleData, err := json.Marshal(analytics.SessionUsageSummary{SessionID: "restore-scan-failure", Status: "active"})
	if err != nil {
		t.Fatalf("marshal stale summary: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessionDir, analytics.SessionUsageSummaryFileName), staleData, 0o600); err != nil {
		t.Fatalf("write stale summary: %v", err)
	}

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	loaded := &loadedSessionState{SessionPath: sessionDir}
	if _, count := a.restoreSessionEvidence(loaded, sessionDir); count != 0 || loaded.UsageScanned {
		t.Fatalf("failed scan reported scanned=%v count=%d, want false and 0", loaded.UsageScanned, count)
	}
	a.activateLoadedSession(loaded)

	if err := os.Remove(filepath.Join(sessionDir, "usage.jsonl")); err != nil {
		t.Fatalf("remove usage.jsonl placeholder: %v", err)
	}
	appendUsageEventLine(t, sessionDir, analytics.UsageEvent{
		EventID:      "evt-a",
		OccurredAt:   time.Now(),
		AgentID:      "main",
		Purpose:      "chat",
		UsageRaw:     analytics.UsageSnapshot{InputTokens: 10},
		BillingUsage: analytics.BillingUsage{InputTokens: 10, BillingTotalTokens: 10},
	})
	if err := a.usageLedger.AppendEvent(analytics.UsageEvent{
		EventID:      "evt-b",
		OccurredAt:   time.Now(),
		AgentID:      "main",
		Purpose:      "chat",
		UsageRaw:     analytics.UsageSnapshot{InputTokens: 20},
		BillingUsage: analytics.BillingUsage{InputTokens: 20, BillingTotalTokens: 20},
	}); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}
	if err := a.usageLedger.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	got := readDebouncedUsageSummary(t, sessionDir)
	if got.EventCount != 2 || got.UsageTotal.InputTokens != 30 {
		t.Fatalf("summary after append = events %d input tokens %d, want 2 and 30: the append must rebuild the stale summary instead of adopting it", got.EventCount, got.UsageTotal.InputTokens)
	}
}

func TestTokenUsageFromSessionStatsIncludesCacheReads(t *testing.T) {
	usage := tokenUsageFromSessionStats(analytics.SessionStats{
		InputTokens:      30,
		OutputTokens:     10,
		CacheReadTokens:  70,
		CacheWriteTokens: 20,
		ReasoningTokens:  4,
	})
	if usage.InputTokens != 100 || usage.OutputTokens != 10 || usage.CacheReadTokens != 70 || usage.CacheWriteTokens != 20 || usage.ReasoningTokens != 4 {
		t.Fatalf("token usage = %+v, want total input 100 with separate cache buckets", usage)
	}
}

func TestFilterRestoredTodosKeepsFallbackLayoutTodos(t *testing.T) {
	// The fallback/model-driven Todo State layout never classifies todos: the
	// stale bucket stays empty and the complete list lives in the runtime
	// snapshot, so restore must keep the runtime todos instead of dropping
	// them (a stale-looking bucket is what triggers the drop).
	todos := []tools.TodoItem{{ID: "t1", Status: "in_progress", Content: "task"}}
	msgs := []message.Message{{Role: "user", IsCompactionSummary: true, Content: `[Context Summary]
## Current User Request
- Latest user request: keep going

## Todo State
- Active/relevant to latest request:
  - (not classified by fallback; the anchor is stated under Current User Request above)
- Completed/background:
  - (none classified by fallback)
- Stale/superseded:
  - (none classified by fallback)
### Runtime TODO snapshot
- Complete pre-compaction runtime state; classify against the latest user request and reconcile with ## Progress above before acting:
  - [in_progress] t1: task

## SubAgent State
- none`}}

	if got := filterRestoredTodosByLatestCompactionSummary(msgs, todos); len(got) != 1 || got[0].ID != "t1" {
		t.Fatalf("restored todos = %#v, want runtime todos kept under the fallback layout", got)
	}
}

func TestFilterRestoredTodosKeepsTodosAfterCompaction(t *testing.T) {
	todos := []tools.TodoItem{{ID: "new", Status: "pending", Content: "new task"}}
	todoArgs := mustJSONRaw(t, map[string]any{"todos": todos})
	msgs := []message.Message{
		{Role: "user", IsCompactionSummary: true, Content: `[Context Summary]
## Todo State
- Active/relevant to latest request:
  - Latest Done rejected reason: new task
- Completed/background:
  - (none classified)
- Stale/superseded:
  - [in_progress] old: old task

## SubAgent State
- none`},
		{Role: "assistant", ToolCalls: []message.ToolCall{{ID: "todo-1", Name: tools.NameTodoWrite, Args: todoArgs}}},
	}

	got := filterRestoredTodosByLatestCompactionSummary(msgs, todos)
	if len(got) != 1 || got[0].ID != "new" {
		t.Fatalf("restored todos = %#v, want post-compaction todo kept", got)
	}
}

func TestRestoreSessionAtStartupClearsTodosRestoresUsageAndQueuesToast(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "123")

	persistRestorableSession(t, sessionDir)

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	a.todoItems = []tools.TodoItem{{ID: "stale", Status: "pending", Content: "old todo"}}

	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}

	if got := len(a.GetMessages()); got != 2 {
		t.Fatalf("len(GetMessages()) = %d, want 2", got)
	}
	if todos := a.GetTodos(); len(todos) != 0 {
		t.Fatalf("len(GetTodos()) = %d, want 0", len(todos))
	}
	if summary := a.GetSessionSummary(); summary == nil || summary.ID != "123" {
		t.Fatalf("GetSessionSummary() = %+v, want session id 123", summary)
	}

	stats := a.GetUsageStats()
	if stats.LLMCalls != 1 {
		t.Fatalf("LLMCalls = %d, want 1", stats.LLMCalls)
	}
	if stats.InputTokens != 11 || stats.OutputTokens != 7 {
		t.Fatalf("usage tokens = (%d, %d), want (11, 7)", stats.InputTokens, stats.OutputTokens)
	}
	if pending, sid := a.StartupResumeStatus(); !pending || sid != "123" {
		t.Fatalf("StartupResumeStatus() = (%t, %q), want (true, %q)", pending, sid, "123")
	}

	assertRestoreToast(t, a, "123")
}

func TestRestoreSessionAtStartupKeepsContextUsageZeroWithoutSnapshotOrMessageUsage(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "123")

	persistRestorableSessionWithoutContextUsage(t, sessionDir)

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)

	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}

	current, limit := a.GetContextStats()
	if current != 0 {
		t.Fatalf("GetContextStats current = %d, want 0 without persisted usage", current)
	}
	if limit <= 0 {
		t.Fatalf("GetContextStats limit = %d, want configured limit", limit)
	}
}

func TestRestoreSessionAtStartupDefersRestoreReadyEventUntilRunStarts(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "123")
	persistRestorableSession(t, sessionDir)

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}

	select {
	case evt := <-a.Events():
		if _, ok := evt.(ToastEvent); !ok {
			t.Fatalf("event before Run = %T, want ToastEvent", evt)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for startup restore toast")
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()

	select {
	case evt := <-a.Events():
		started, ok := evt.(SessionSwitchStartedEvent)
		if !ok {
			t.Fatalf("first post-Run event = %T, want SessionSwitchStartedEvent", evt)
		}
		if started.Kind != "resume" || started.SessionID != "123" {
			t.Fatalf("SessionSwitchStartedEvent = %+v, want kind=resume session=123", started)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SessionSwitchStartedEvent after Run")
	}

	select {
	case evt := <-a.Events():
		if _, ok := evt.(SessionRestoredEvent); !ok {
			t.Fatalf("second post-Run event = %T, want SessionRestoredEvent", evt)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SessionRestoredEvent after Run")
	}

	if pending, sid := a.StartupResumeStatus(); pending || sid != "123" {
		t.Fatalf("StartupResumeStatus() after Run = (%t, %q), want (false, %q)", pending, sid, "123")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("Run() error = %v, want context canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for Run to exit")
	}
}

func TestHandleResumeCommandEmitsSessionSwitchStartedThenToast(t *testing.T) {
	projectRoot := t.TempDir()
	sourceSessionDir := testProjectSessionDir(t, projectRoot, "123")
	currentSessionDir := testProjectSessionDir(t, projectRoot, "999")

	persistRestorableSession(t, sourceSessionDir)

	a := newTestMainAgentForRestore(t, projectRoot, currentSessionDir)
	a.handleResumeCommand("123")
	if summary := a.GetSessionSummary(); summary == nil || summary.ID != "123" {
		t.Fatalf("GetSessionSummary() = %+v, want session id 123", summary)
	}

	evt := <-a.Events()
	started, ok := evt.(SessionSwitchStartedEvent)
	if !ok {
		t.Fatalf("first event = %T, want SessionSwitchStartedEvent", evt)
	}
	if started.Kind != "resume" || started.SessionID != "123" {
		t.Fatalf("SessionSwitchStartedEvent = %+v, want kind=resume session=123", started)
	}
	evt = nextNonRequestCycleEvent(t, a.Events())
	if _, ok := evt.(SessionRestoredEvent); !ok {
		t.Fatalf("second event = %T, want SessionRestoredEvent", evt)
	}
	assertRestoreToast(t, a, "123")
}

func TestHandleResumeCommandKeepsCurrentSessionWhenLoadFails(t *testing.T) {
	projectRoot := t.TempDir()
	currentSessionDir := testProjectSessionDir(t, projectRoot, "999")
	targetSessionDir := testProjectSessionDir(t, projectRoot, "123")
	if err := os.MkdirAll(targetSessionDir, 0o755); err != nil {
		t.Fatalf("mkdir target session: %v", err)
	}
	lock, err := recovery.AcquireSessionLock(targetSessionDir)
	if err != nil {
		t.Fatalf("AcquireSessionLock(target): %v", err)
	}
	if err := lock.Release(); err != nil {
		t.Fatalf("Release(target): %v", err)
	}
	if err := os.WriteFile(filepath.Join(targetSessionDir, "main.jsonl"), []byte("{broken-json\n"), 0o644); err != nil {
		t.Fatalf("write broken main.jsonl: %v", err)
	}

	persistRestorableSession(t, currentSessionDir)
	a := newTestMainAgentForRestore(t, projectRoot, currentSessionDir)
	currentLock, err := recovery.AcquireSessionLock(currentSessionDir)
	if err != nil {
		t.Fatalf("AcquireSessionLock(current): %v", err)
	}
	a.SetSessionLock(currentLock)
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup(current): %v", err)
	}
	// Drain the startup restore toast emitted by RestoreSessionAtStartup.
	<-a.Events()
	before := a.GetMessages()

	a.handleResumeCommand("123")

	evt := <-a.Events()
	if started, ok := evt.(SessionSwitchStartedEvent); !ok {
		t.Fatalf("first event = %T, want SessionSwitchStartedEvent", evt)
	} else if started.Kind != "resume" || started.SessionID != "123" {
		t.Fatalf("SessionSwitchStartedEvent = %+v, want kind=resume session=123", started)
	}

	if a.sessionDir != currentSessionDir {
		t.Fatalf("sessionDir = %q, want unchanged %q", a.sessionDir, currentSessionDir)
	}
	after := a.GetMessages()
	if len(after) != len(before) {
		t.Fatalf("len(GetMessages()) after failed resume = %d, want %d", len(after), len(before))
	}
	if _, err := recovery.AcquireSessionLock(currentSessionDir); err == nil {
		t.Fatal("current session lock should still be held after failed resume")
	}
	newLock, err := recovery.AcquireSessionLock(targetSessionDir)
	if err != nil {
		t.Fatalf("target session lock should have been released after failed resume: %v", err)
	}
	_ = newLock.Release()

	evt = <-a.Events()
	if errEvt, ok := evt.(ErrorEvent); !ok {
		t.Fatalf("event = %T, want ErrorEvent", evt)
	} else if errEvt.Err == nil {
		t.Fatal("expected non-nil resume error")
	}
}

func TestRestoreSessionAtStartupKeepsInterruptedMainToolResults(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "interrupted-main")

	persistInterruptedMainSession(t, sessionDir)

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}

	msgs := a.GetMessages()
	if got := len(msgs); got != 3 {
		t.Fatalf("len(GetMessages()) = %d, want 3", got)
	}
	if msgs[1].Role != "assistant" || len(msgs[1].ToolCalls) != 1 {
		t.Fatalf("assistant tool-call message = %#v, want one tool call", msgs[1])
	}
	if msgs[2].Role != "tool" || msgs[2].Content != "Cancelled" {
		t.Fatalf("tool result message = %#v, want persisted cancelled result", msgs[2])
	}
}

func TestRestoreSessionAtStartupPreservesRejectedDoneAsSingleToolMessage(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "rejected-done-single-tool")

	rm := recovery.NewRecoveryManager(sessionDir)
	if err := rm.PersistMessage("main", message.Message{Role: "assistant", ToolCalls: []message.ToolCall{{
		ID:   "done-1",
		Name: tools.NameDone,
		Args: []byte(`{"report":"## Completion status\ndone\n\n**Verification**: passed"}`),
	}}}); err != nil {
		t.Fatalf("PersistMessage(assistant done): %v", err)
	}
	if err := rm.PersistMessage("main", message.Message{Role: "tool", ToolCallID: "done-1", Content: "Done rejected: 按需更新文档，分析当前实现是否能正确实现 loop 和 done 的意图，提交所有改动"}); err != nil {
		t.Fatalf("PersistMessage(tool rejected done): %v", err)
	}
	if err := rm.SaveSnapshot(&recovery.SessionSnapshot{Todos: []recovery.TodoState{}}); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}
	rm.Close()

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}

	msgs := a.GetMessages()
	if got := len(msgs); got != 2 {
		t.Fatalf("len(GetMessages()) = %d, want 2", got)
	}
	if msgs[0].Role != "assistant" || len(msgs[0].ToolCalls) != 1 || msgs[0].ToolCalls[0].ID != "done-1" {
		t.Fatalf("restored assistant done call = %#v, want single Done tool call", msgs[0])
	}
	if msgs[1].Role != "tool" || msgs[1].ToolCallID != "done-1" {
		t.Fatalf("restored rejected done tool message = %#v, want single tool result for same call", msgs[1])
	}
	if !strings.Contains(msgs[1].Content, "Done rejected:") {
		t.Fatalf("restored rejected done content = %q, want rejection text", msgs[1].Content)
	}
}

func TestRestoreSessionAtStartupRestoresSubAgentInterruptedToolResults(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "interrupted-sub")

	persistInterruptedSubAgentSession(t, sessionDir)

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	a.agentConfigs = map[string]*config.AgentConfig{
		"restorer": {Name: "restorer", Mode: "subagent"},
	}
	a.SetLLMFactory(func(systemPrompt string, agentModels []string, variant string) (*llm.Client, error) {
		return newTestLLMClient(), nil
	})
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}

	if sub := a.subAgentByID("agent-1"); sub != nil {
		t.Fatal("restored sub-agent should remain parked")
	}
	rec := a.taskRecordByInstanceID("agent-1")
	if rec == nil || !rec.RuntimeParked {
		t.Fatalf("task record = %#v, want parked restored task", rec)
	}
	msgs, err := loadTaskHistoryMessages(a.recoveryManager(), rec, nil)
	if err != nil {
		t.Fatalf("loadTaskHistoryMessages: %v", err)
	}
	if got := len(msgs); got != 2 {
		t.Fatalf("len(task history) = %d, want 2", got)
	}
	if msgs[1].Role != "tool" || !strings.Contains(msgs[1].Content, "Model stopped before completing this tool call") {
		t.Fatalf("sub tool result message = %#v, want persisted failure result", msgs[1])
	}
}

func TestRestoreSessionAtStartupDropsOrphanToolResults(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "orphan-tool-result")

	persistOrphanToolResultSession(t, sessionDir)

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}

	msgs := a.GetMessages()
	if got := len(msgs); got != 1 {
		t.Fatalf("len(GetMessages()) = %d, want 1", got)
	}
	if msgs[0].Role != "user" {
		t.Fatalf("msgs[0] = %#v, want user only", msgs[0])
	}
}

func TestRestoreSessionAtStartupRestoresPendingCompactionResume(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "pending-compaction-resume")

	rm := recovery.NewRecoveryManager(sessionDir)
	if err := rm.PersistMessage("main", message.Message{Role: "user", Content: "finish the refactor safely"}); err != nil {
		t.Fatalf("PersistMessage(user): %v", err)
	}
	if err := rm.SaveSnapshot(&recovery.SessionSnapshot{
		Todos: []recovery.TodoState{},
		PendingCompactionResume: &recovery.PendingCompactionResume{
			Kind:       string(compactionResumeAutoContinue),
			Mode:       compactionResumeModeReplayUserIntent,
			UserIntent: "finish the refactor safely",
		},
	}); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}
	rm.Close()

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}
	if a.pendingCompactionResume == nil {
		t.Fatal("expected pending compaction resume to be restored")
	}

	a.applyPendingCompactionResumeOverlaysForContinue()
	if got := a.pendingAutoContinuePrompt; got == "" {
		t.Fatal("expected auto-continue prompt restored before continue turn")
	}
	if got := a.pendingAutoContinueReplayPrompt; !strings.Contains(got, "finish the refactor safely") {
		t.Fatalf("pendingAutoContinueReplayPrompt = %q, want restored user intent", got)
	}
	if a.pendingCompactionResume != nil {
		t.Fatal("expected pending compaction resume to be consumed on continue")
	}
}

// TestRestoreSessionAtStartupResumesCrashedModelDrivenContinuation pins the
// crash window between a model-driven checkpoint apply and its continuation
// response: the transcript ends in the model-driven checkpoint while the
// snapshot still carries the auto-continue intent, so a restored session must
// resume on an explicit instruction instead of a bare checkpoint.
func TestRestoreSessionAtStartupResumesCrashedModelDrivenContinuation(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "model-driven-auto-continue")
	rm := recovery.NewRecoveryManager(sessionDir)
	checkpoint := "[Context Summary]\n## Current User Request\n- Latest user request: finish the parser refactor\n\n## Next Step\n- run the parser tests\n\n[Context compressed]\nEarlier conversation was compacted into this model-driven context checkpoint."
	if err := rm.PersistMessage("main", message.Message{
		Role:                  "user",
		Content:               checkpoint,
		IsCompactionSummary:   true,
		CompactionSummaryMode: compactionSummaryModeModelDriven,
	}); err != nil {
		t.Fatalf("PersistMessage(checkpoint): %v", err)
	}
	if err := rm.SaveSnapshot(&recovery.SessionSnapshot{PendingCompactionResume: &recovery.PendingCompactionResume{
		Kind: string(compactionResumeAutoContinue),
		Mode: compactionResumeModeSyntheticContinue,
	}}); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}
	rm.Close()

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}
	if a.pendingCompactionResume == nil || a.pendingCompactionResume.AwaitUserInput {
		t.Fatalf("pendingCompactionResume = %#v, want a live auto-continue resume", a.pendingCompactionResume)
	}
	a.applyPendingCompactionResumeOverlaysForContinue()
	if got := a.pendingAutoContinuePrompt; !strings.Contains(got, "compaction completed successfully") {
		t.Fatalf("pendingAutoContinuePrompt = %q, want the auto-continue instruction", got)
	}
	if a.pendingCompactionResume != nil {
		t.Fatal("expected the resume to be consumed by the continue")
	}
}

func TestRestoreCompactionResumeWithFileReferenceAfterUnknownSummary(t *testing.T) {
	root := t.TempDir()
	dir := testProjectSessionDir(t, root, "file-reference-resume")
	rm := recovery.NewRecoveryManager(dir)
	for _, msg := range []message.Message{
		{Role: message.RoleUser, IsCompactionSummary: true, Content: "## Current User Request\n- Unknown: no reliable latest-request anchor was preserved."},
		{Role: message.RoleUser, Parts: []message.ContentPart{{Type: message.ContentPartText, Text: "<file path=\"sample.txt\">\nsample\n</file>"}}},
	} {
		if err := rm.PersistMessage("main", msg); err != nil {
			t.Fatal(err)
		}
	}
	if err := rm.SaveSnapshot(&recovery.SessionSnapshot{PendingCompactionResume: &recovery.PendingCompactionResume{
		Kind: string(compactionResumeAutoContinue), Mode: compactionResumeModeSyntheticContinue,
	}}); err != nil {
		t.Fatal(err)
	}
	rm.Close()
	a := newTestMainAgentForRestore(t, root, dir)
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatal(err)
	}
	if text, found := a.latestRecoverableUserIntent(); !found || text != "" {
		t.Fatalf("file reference: text=%q found=%v", text, found)
	}
	a.applyPendingCompactionResumeOverlaysForContinue()
	if a.pendingAutoContinuePrompt == "" || a.pendingAutoContinueReplayPrompt != "" {
		t.Fatalf("restored continuation: auto=%q replay=%q", a.pendingAutoContinuePrompt, a.pendingAutoContinueReplayPrompt)
	}
}

func TestRestoreSessionAtStartupPausesUnknownCompactionResume(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "unknown-compaction-resume")
	rm := recovery.NewRecoveryManager(sessionDir)
	if err := rm.PersistMessage("main", message.Message{Role: "user", IsCompactionSummary: true, Content: "## Current User Request\n- Unknown: no reliable latest-request anchor was preserved."}); err != nil {
		t.Fatalf("PersistMessage(summary): %v", err)
	}
	if err := rm.SaveSnapshot(&recovery.SessionSnapshot{PendingCompactionResume: &recovery.PendingCompactionResume{Kind: string(compactionResumeAutoContinue)}}); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}
	rm.Close()

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}
	if a.pendingCompactionResume == nil || !a.pendingCompactionResume.AwaitUserInput {
		t.Fatalf("pendingCompactionResume = %#v, want AwaitUserInput", a.pendingCompactionResume)
	}
}

func TestRestoreSessionAtStartupRestoresTodoOrderFromSnapshot(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "todo-order")

	rm := recovery.NewRecoveryManager(sessionDir)
	if err := rm.PersistMessage("main", message.Message{Role: "user", Content: "resume todos"}); err != nil {
		t.Fatalf("PersistMessage(user): %v", err)
	}
	if err := rm.PersistMessage("main", message.Message{Role: "assistant", Content: "ok"}); err != nil {
		t.Fatalf("PersistMessage(assistant): %v", err)
	}
	want := []recovery.TodoState{
		{ID: "2", Status: "in_progress", Content: "Phase 2"},
		{ID: "3", Status: "pending", Content: "Phase 3"},
		{ID: "1", Status: "completed", Content: "Phase 1"},
	}
	if err := rm.SaveSnapshot(&recovery.SessionSnapshot{Todos: want}); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}
	rm.Close()

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}
	got := a.GetTodos()
	if len(got) != len(want) {
		t.Fatalf("len(GetTodos()) = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].ID != want[i].ID || got[i].Status != want[i].Status || got[i].Content != want[i].Content {
			t.Fatalf("todo[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestRestoreSessionAtStartupRestoresActiveRoleFromSnapshot(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "role-restore")

	persistRestorableSession(t, sessionDir)

	rm := recovery.NewRecoveryManager(sessionDir)
	if err := rm.SaveSnapshot(&recovery.SessionSnapshot{
		Todos:      []recovery.TodoState{},
		ActiveRole: "planner",
	}); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}
	rm.Close()

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"builder": config.DefaultBuilderAgent(),
		"planner": config.DefaultPlannerAgent(),
	})
	if got := a.CurrentRole(); got != "builder" {
		t.Fatalf("CurrentRole() before restore = %q, want builder", got)
	}

	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}

	if got := a.CurrentRole(); got != "planner" {
		t.Fatalf("CurrentRole() after restore = %q, want planner", got)
	}
}

func TestRestoreSessionAtStartupRestoresActiveRoleModelFromSnapshot(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "role-model-restore")

	persistRestorableSession(t, sessionDir)

	rm := recovery.NewRecoveryManager(sessionDir)
	if err := rm.SaveSnapshot(&recovery.SessionSnapshot{
		Todos:      []recovery.TodoState{},
		ActiveRole: "executor",
	}); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}
	rm.Close()

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"builder": {
			Name:   "builder",
			Mode:   config.AgentModeMain,
			Models: map[string][]string{"default": {"build/one"}},
		},
		"executor": {
			Name:   "executor",
			Mode:   config.AgentModeMain,
			Models: map[string][]string{"default": {"exec/one"}},
		},
	})
	a.SetProviderModelRef("build/one")
	a.SetModelSwitchFactory(func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		if providerModel != "exec/one" {
			t.Fatalf("providerModel = %q, want exec/one", providerModel)
		}
		return newRoleSwitchClient(t, "exec", "one", 16384, "exec-key"), "one", 16384, nil
	})

	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}

	if got := a.CurrentRole(); got != "executor" {
		t.Fatalf("CurrentRole() after restore = %q, want executor", got)
	}
	if got := a.ProviderModelRef(); got != "exec/one" {
		t.Fatalf("ProviderModelRef() after restore = %q, want exec/one", got)
	}
	if got := a.RunningModelRef(); got != "exec/one" {
		t.Fatalf("RunningModelRef() after restore = %q, want exec/one", got)
	}
}

func TestRestoreSessionAtStartupRestoresModelPoolFromSnapshot(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "role-model-pool-restore")

	persistRestorableSession(t, sessionDir)

	rm := recovery.NewRecoveryManager(sessionDir)
	if err := rm.SaveSnapshot(&recovery.SessionSnapshot{
		Todos:                     []recovery.TodoState{},
		ActiveRole:                "executor",
		ModelPoolCurrentModelPool: "strong",
	}); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}
	rm.Close()

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	policy := NewRuntimeModelPoolPolicy()
	policy.SetCurrentModelPool("fast")
	a.SetModelPoolPolicy(policy, "")
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"builder": {
			Name:   "builder",
			Mode:   config.AgentModeMain,
			Models: map[string][]string{"fast": {"build/fast"}, "strong": {"build/strong"}},
		},
		"executor": {
			Name:   "executor",
			Mode:   config.AgentModeMain,
			Models: map[string][]string{"fast": {"exec/fast"}, "strong": {"exec/strong"}},
		},
	})
	a.SetProviderModelRef("build/fast")
	a.SetModelSwitchFactory(func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		if providerModel != "exec/strong" {
			t.Fatalf("providerModel = %q, want exec/strong", providerModel)
		}
		return newRoleSwitchClient(t, "exec", "strong", 16384, "exec-key"), "strong", 16384, nil
	})

	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}

	if got := a.MainModelPoolName(); got != "strong" {
		t.Fatalf("MainModelPoolName() after restore = %q, want strong", got)
	}
	if got := a.ProviderModelRef(); got != "exec/strong" {
		t.Fatalf("ProviderModelRef() after restore = %q, want exec/strong", got)
	}
}

func TestFocusedModelStateForParkedSubAgentUsesDurableRefsAndConfigPool(t *testing.T) {
	a := newTestMainAgentForRestore(t, t.TempDir(), t.TempDir())
	a.SetModelPoolPolicy(NewRuntimeModelPoolPolicy(), "")
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"builder": {Name: "builder", Mode: config.AgentModeMain, Models: map[string][]string{"default": {"main/model"}}},
		"explorer": {
			Name:    "explorer",
			Mode:    config.AgentModeSubAgent,
			Models:  map[string][]string{"gpt-5.6-sol": {"provider-x/gpt-5.6-sol"}},
			Variant: "high",
		},
	})
	a.subs.mu.Lock()
	a.subs.taskRecords["adhoc-1"] = &DurableTaskRecord{
		TaskID:           "adhoc-1",
		AgentDefName:     "explorer",
		LatestInstanceID: "explorer-6",
		RuntimeParked:    true,
		SelectedModelRef: "provider-y/gpt-5.6-sol@high",
		RunningModelRef:  "provider-x/gpt-5.6-sol@high",
	}
	a.subs.mu.Unlock()
	a.SwitchFocus("explorer-6")

	got := a.FocusedModelState()
	if got.SelectedRef != "provider-y/gpt-5.6-sol@high" || got.RunningRef != "provider-x/gpt-5.6-sol@high" {
		t.Fatalf("focused refs = %#v", got)
	}
	if got.DisplayRef != "provider-x/gpt-5.6-sol@high" {
		t.Fatalf("display ref = %q, want durable running ref with variant", got.DisplayRef)
	}
	if got.PoolName != "gpt-5.6-sol" || !slices.Equal(got.PoolNames, []string{"gpt-5.6-sol"}) {
		t.Fatalf("focused pools = %q %#v", got.PoolName, got.PoolNames)
	}
}

func TestRestoreSessionAtStartupRestoresModelPoolFromSnapshotWithoutLeakingLastPicked(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "role-model-pool-last-picked")

	persistRestorableSession(t, sessionDir)

	rm := recovery.NewRecoveryManager(sessionDir)
	if err := rm.SaveSnapshot(&recovery.SessionSnapshot{
		Todos:                     []recovery.TodoState{},
		ActiveRole:                "executor",
		ModelPoolCurrentModelPool: "strong",
	}); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}
	rm.Close()

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	policy := NewRuntimeModelPoolPolicy()
	policy.SetCurrentModelPool("fast")
	policy.SetLastPicked("executor", "strong", "exec/strong-b")
	a.SetModelPoolPolicy(policy, "")
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"builder": {
			Name:   "builder",
			Mode:   config.AgentModeMain,
			Models: map[string][]string{"fast": {"build/fast"}, "strong": {"build/strong"}},
		},
		"executor": {
			Name:   "executor",
			Mode:   config.AgentModeMain,
			Models: map[string][]string{"fast": {"exec/fast"}, "strong": {"exec/strong-a", "exec/strong-b"}},
		},
	})
	a.SetProviderModelRef("build/fast")
	a.SetModelSwitchFactory(func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		if providerModel != "exec/strong-a" {
			t.Fatalf("providerModel = %q, want exec/strong-a", providerModel)
		}
		return newRoleSwitchClient(t, "exec", "strong-a", 16384, "exec-key"), "strong-a", 16384, nil
	})

	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}

	if got := a.MainModelPoolName(); got != "strong" {
		t.Fatalf("MainModelPoolName() after restore = %q, want strong", got)
	}
	if got := a.ProviderModelRef(); got != "exec/strong-a" {
		t.Fatalf("ProviderModelRef() after restore = %q, want exec/strong-a", got)
	}
}

func TestRestoreSessionAtStartupFallsBackToProjectModelPoolForHistoricalSnapshot(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "role-model-pool-historical")

	persistRestorableSession(t, sessionDir)

	rm := recovery.NewRecoveryManager(sessionDir)
	if err := rm.SaveSnapshot(&recovery.SessionSnapshot{
		Todos:      []recovery.TodoState{},
		ActiveRole: "executor",
	}); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}
	rm.Close()

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	policy := NewRuntimeModelPoolPolicy()
	policy.SetCurrentModelPool("fast")
	a.SetModelPoolPolicy(policy, "")
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"builder": {
			Name:   "builder",
			Mode:   config.AgentModeMain,
			Models: map[string][]string{"fast": {"build/fast"}, "strong": {"build/strong"}},
		},
		"executor": {
			Name:   "executor",
			Mode:   config.AgentModeMain,
			Models: map[string][]string{"fast": {"exec/fast"}, "strong": {"exec/strong"}},
		},
	})
	a.SetProviderModelRef("build/fast")
	a.SetModelSwitchFactory(func(providerModel string, _ []string, _ string) (*llm.Client, string, int, error) {
		if providerModel != "exec/fast" {
			t.Fatalf("providerModel = %q, want exec/fast", providerModel)
		}
		return newRoleSwitchClient(t, "exec", "fast", 16384, "exec-key"), "fast", 16384, nil
	})

	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}

	if got := a.MainModelPoolName(); got != "fast" {
		t.Fatalf("MainModelPoolName() after restore = %q, want fast", got)
	}
	if got := a.ProviderModelRef(); got != "exec/fast" {
		t.Fatalf("ProviderModelRef() after restore = %q, want exec/fast", got)
	}
}

func TestRestoreSessionAtStartupSkipsUnknownSnapshotRole(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "unknown-role")

	persistRestorableSession(t, sessionDir)

	rm := recovery.NewRecoveryManager(sessionDir)
	if err := rm.SaveSnapshot(&recovery.SessionSnapshot{
		Todos:      []recovery.TodoState{},
		ActiveRole: "reviewer",
	}); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}
	rm.Close()

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"builder": config.DefaultBuilderAgent(),
	})

	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}

	if got := a.CurrentRole(); got != "builder" {
		t.Fatalf("CurrentRole() after restore = %q, want builder", got)
	}
}

func TestRestoreSessionAtStartupRestoresSubAgentMailboxState(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "mailbox-state")

	persistMailboxRestoreSession(t, sessionDir)

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	a.agentConfigs = map[string]*config.AgentConfig{
		"restorer": {Name: "restorer", Description: "restore helper", Mode: "subagent"},
	}
	a.SetLLMFactory(func(systemPrompt string, agentModels []string, variant string) (*llm.Client, error) {
		client := llm.NewClient(llm.NewProviderConfig("test", config.ProviderConfig{
			Type: config.ProviderTypeMessages,
			Models: map[string]config.ModelConfig{
				"test-model": {
					Limit: config.ModelLimit{Context: 8192, Output: 1024},
				},
			},
		}, nil), nil, "test-model", 1024, "")
		client.SetSystemPrompt(systemPrompt)
		return client, nil
	})
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}
	if a.currentTurn() != nil {
		t.Fatal("restoring mailbox state started a main turn")
	}
	if !a.mailboxDeliveryPaused.Load() {
		t.Fatal("restoring mailbox state did not pause mailbox delivery")
	}
	// A duplicate ID must not release the restore hold even if the event
	// claims to be a completion.
	a.dispatch(Event{
		Type:     EventSubAgentMailbox,
		SourceID: "agent-1",
		Payload: &SubAgentMailboxMessage{
			MessageID: "agent-1-1",
			AgentID:   "agent-1",
			TaskID:    "restored",
			Kind:      SubAgentMailboxKindCompleted,
		},
	})
	if a.currentTurn() != nil || !a.mailboxDeliveryPaused.Load() {
		t.Fatal("replaying a queued mailbox released the restore hold")
	}
	a.handleSubAgentMailboxEvent(Event{
		Type:     EventSubAgentMailbox,
		SourceID: "agent-1",
		Payload: &SubAgentMailboxMessage{
			MessageID: "agent-1-2",
			AgentID:   "agent-1",
			TaskID:    "restored",
			Kind:      SubAgentMailboxKindCompleted,
			Priority:  SubAgentMailboxPriorityUrgent,
			Summary:   "completed after startup restore",
		},
	})
	if a.currentTurn() == nil || a.mailboxDeliveryPaused.Load() {
		t.Fatal("live completion did not wake the restored main")
	}
	if len(a.pendingSubAgentMailboxes) != 2 ||
		a.pendingSubAgentMailboxes[0].MessageID != "agent-1-1" ||
		a.pendingSubAgentMailboxes[1].MessageID != "agent-1-2" {
		t.Fatalf("main turn did not stage the backlog and live completion in order: %+v", a.pendingSubAgentMailboxes)
	}

	subagents := a.GetSubAgents()
	if len(subagents) != 1 {
		t.Fatalf("len(GetSubAgents()) = %d, want 1", len(subagents))
	}
	if subagents[0].State != string(SubAgentStateCompleted) {
		t.Fatalf("subagents[0].State = %q, want %q", subagents[0].State, SubAgentStateCompleted)
	}
	if subagents[0].LastSummary != "completed after startup restore" {
		t.Fatalf("subagents[0].LastSummary = %q, want latest completion summary", subagents[0].LastSummary)
	}
}

func TestRestoreSessionAtStartupSkipsConsumedMailboxMessages(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "mailbox-consumed")

	persistMailboxRestoreSession(t, sessionDir)

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}
	if len(a.subAgentInbox.urgent) != 1 {
		t.Fatalf("len(urgent) = %d, want 1", len(a.subAgentInbox.urgent))
	}
	a.mailboxDeliveryPaused.Store(false)
	a.handleContinueFromContext("")
	if a.activeSubAgentMailbox == nil {
		t.Fatal("expected activeSubAgentMailbox after drain")
	}
	a.setIdleAndDrainPending()

	a2 := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	a2.agentConfigs = map[string]*config.AgentConfig{
		"restorer": {Name: "restorer", Description: "restore helper", Mode: "subagent"},
	}
	a2.SetLLMFactory(func(systemPrompt string, agentModels []string, variant string) (*llm.Client, error) {
		client := llm.NewClient(llm.NewProviderConfig("test", config.ProviderConfig{
			Type: config.ProviderTypeMessages,
			Models: map[string]config.ModelConfig{
				"test-model": {
					Limit: config.ModelLimit{Context: 8192, Output: 1024},
				},
			},
		}, nil), nil, "test-model", 1024, "")
		client.SetSystemPrompt(systemPrompt)
		return client, nil
	})
	if err := a2.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup(second): %v", err)
	}
	if len(a2.subAgentInbox.urgent) != 0 {
		t.Fatalf("len(urgent) after consumed restore = %d, want 0", len(a2.subAgentInbox.urgent))
	}
	a2.handleSubAgentMailboxEvent(Event{
		Type: EventSubAgentMailbox,
		Payload: &SubAgentMailboxMessage{
			MessageID:   "agent-1-1",
			AgentID:     "agent-1",
			TaskID:      "restored",
			Kind:        SubAgentMailboxKindDecisionRequired,
			Priority:    SubAgentMailboxPriorityInterrupt,
			Summary:     "replayed after restore",
			RequiresAck: true,
		},
	})
	if len(a2.subAgentInbox.urgent) != 0 {
		t.Fatalf("consumed replay was queued after restore, urgent=%d", len(a2.subAgentInbox.urgent))
	}
}

// TestRestoredMailboxEventDeduplicatesQueuedMessageID pins that a mailbox
// event whose MessageID is already queued for delivery in this session (here:
// the message was re-delivered from the durable log by RestoreSessionAtStartup)
// is dropped instead of queueing a second copy for the owner. It is the
// duplicate side of the completion-event discriminator; the legitimate
// in-process deliver-only dispatch — a completion mailbox that handleAgentDone
// persisted and applied but has not queued yet — is pinned by
// TestAgentDoneCompletionMailboxEventDeliversExactlyOnceWithoutRewriting.
func TestRestoredMailboxEventDeduplicatesQueuedMessageID(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "mailbox-replay-queued")
	persistMailboxRestoreSession(t, sessionDir)

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}
	a.handleSubAgentMailboxEvent(Event{
		Type: EventSubAgentMailbox,
		Payload: &SubAgentMailboxMessage{
			MessageID:   "agent-1-1",
			AgentID:     "agent-1",
			TaskID:      "restored",
			Kind:        SubAgentMailboxKindDecisionRequired,
			Priority:    SubAgentMailboxPriorityInterrupt,
			Summary:     "duplicate replay before consumption",
			RequiresAck: true,
		},
	})
	if got := len(a.subAgentInbox.urgent); got != 1 {
		t.Fatalf("urgent mailbox count after duplicate replay = %d, want 1", got)
	}
	msgs, err := loadSubAgentMailboxMessages(sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	if got := len(msgs); got != 1 {
		t.Fatalf("persisted mailbox count after duplicate replay = %d, want 1", got)
	}
}

func TestRestoreSessionDeduplicatesPersistedMailboxMessageID(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "mailbox-duplicate-disk")
	persistMailboxRestoreSession(t, sessionDir)

	path := filepath.Join(sessionDir, "subagents", "mailbox.jsonl")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("OpenFile(mailbox.jsonl): %v", err)
	}
	err = json.NewEncoder(f).Encode(SubAgentMailboxMessage{
		MessageID: "agent-1-1",
		AgentID:   "agent-1",
		TaskID:    "restored",
		Kind:      SubAgentMailboxKindDecisionRequired,
		Priority:  SubAgentMailboxPriorityInterrupt,
		Summary:   "duplicate persisted record",
		CreatedAt: time.Now(),
	})
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatalf("append duplicate mailbox: %v", err)
	}

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}
	if got := len(a.subAgentInbox.urgent); got != 1 {
		t.Fatalf("urgent mailbox count after persisted duplicate restore = %d, want 1", got)
	}
}

// TestRestoreSkipsMailboxMessageWithDurableTranscriptRow pins the at-least-once
// window fix for phenomenon two: a mailbox message is appended to the main
// transcript at request dispatch, but its consumed ack is written only at turn
// teardown. A process that dies inside that window leaves the message durable
// in the mailbox log and unconsumed; restoring must not re-deliver it, because
// the model has already seen (and may have acted on) its durable transcript
// row. A not-yet-delivered message (no transcript row) must still replay.
func TestRestoreSkipsMailboxMessageWithDurableTranscriptRow(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "mailbox-appended-no-ack")
	if err := os.MkdirAll(filepath.Join(sessionDir, "subagents"), 0o755); err != nil {
		t.Fatalf("MkdirAll(subagents): %v", err)
	}
	rm := recovery.NewRecoveryManager(sessionDir)
	delivered := []message.Message{
		{Role: "user", Content: "hello"},
		{Role: "assistant", Content: "Working on it"},
		{
			Role:    "user",
			Kind:    message.KindSubAgentMailbox,
			Content: "<system-reminder>\nSubAgent mailbox update for agent-1-1\n</system-reminder>",
			Mailbox: &message.MailboxMetadata{
				MessageID:   "agent-1-1",
				AgentID:     "agent-1",
				TaskID:      "restored",
				Kind:        string(SubAgentMailboxKindDecisionRequired),
				MessageType: string(AgentMessageTypeRequest),
			},
		},
	}
	for _, msg := range delivered {
		if err := rm.PersistMessage("main", msg); err != nil {
			t.Fatalf("PersistMessage(main): %v", err)
		}
	}
	for _, msg := range []message.Message{
		{Role: "user", Content: "Investigate issue"},
		{Role: "assistant", Content: "Investigating"},
	} {
		if err := rm.PersistMessage("agent-1", msg); err != nil {
			t.Fatalf("PersistMessage(agent-1): %v", err)
		}
	}
	if err := rm.SaveSnapshot(&recovery.SessionSnapshot{
		ContextReading: 2,
		ActiveAgents: []recovery.AgentSnapshot{{
			InstanceID:   "agent-1",
			AgentDefName: "restorer",
			TaskID:       "restored",
			TaskDesc:     "Investigate issue",
		}},
	}); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}
	f, err := os.Create(filepath.Join(sessionDir, "subagents", "mailbox.jsonl"))
	if err != nil {
		t.Fatalf("Create(mailbox.jsonl): %v", err)
	}
	enc := json.NewEncoder(f)
	for _, msg := range []SubAgentMailboxMessage{
		{
			MessageID:   "agent-1-1",
			AgentID:     "agent-1",
			TaskID:      "restored",
			Kind:        SubAgentMailboxKindDecisionRequired,
			Priority:    SubAgentMailboxPriorityInterrupt,
			Summary:     "already delivered, ack never persisted",
			Payload:     "already delivered, ack never persisted",
			RequiresAck: true,
			CreatedAt:   time.Now(),
		},
		{
			MessageID:   "agent-1-2",
			AgentID:     "agent-1",
			TaskID:      "restored",
			Kind:        SubAgentMailboxKindDecisionRequired,
			Priority:    SubAgentMailboxPriorityInterrupt,
			Summary:     "never delivered before the crash",
			Payload:     "never delivered before the crash",
			RequiresAck: true,
			CreatedAt:   time.Now(),
		},
	} {
		if err := enc.Encode(msg); err != nil {
			_ = f.Close()
			t.Fatalf("Encode(mailbox): %v", err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close(mailbox): %v", err)
	}
	rm.Close()

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}
	queued := append([]SubAgentMailboxMessage{}, a.subAgentInbox.urgent...)
	queued = append(queued, a.subAgentInbox.normal...)
	if len(queued) != 1 || queued[0].MessageID != "agent-1-2" {
		t.Fatalf("restored main inbox = %#v, want only agent-1-2 (agent-1-1 already durable in the transcript)", queued)
	}
	if _, ok := a.subAgentInbox.progress["agent-1"]; ok {
		t.Fatalf("restored progress map unexpectedly holds a message: %#v", a.subAgentInbox.progress)
	}
	// Nothing was consumed by the restore itself: the durable messages stay
	// pending delivery, exactly as before the fix.
	if _, err := os.Stat(filepath.Join(sessionDir, "subagents", "mailbox-acks.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("restore wrote mailbox acks: %v", err)
	}
}

func TestRestoreSessionAtStartupAdvancesSubAgentMailboxSeq(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "mailbox-seq")

	persistMailboxRestoreSessionWithID(t, sessionDir, "agent-1-7")

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatalf("RestoreSessionAtStartup: %v", err)
	}

	next := a.nextSubAgentMailboxMessageID("agent-1")
	if next != "agent-1-8" {
		t.Fatalf("nextSubAgentMailboxMessageID() = %q, want %q", next, "agent-1-8")
	}
}

func TestSetIdleAndDrainPendingDoesNotConsumeMailboxWhenAckFalse(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "mailbox-ack-false")
	persistMailboxRestoreSession(t, sessionDir)

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	msgs, err := loadSubAgentMailboxMessages(sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("len(msgs) = %d, want 1", len(msgs))
	}
	a.activeSubAgentMailbox = &msgs[0]
	a.activeSubAgentMailboxAck = false
	a.setIdleAndDrainPending()

	msgs, err = loadSubAgentMailboxMessages(sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages(after): %v", err)
	}
	if msgs[0].Consumed {
		t.Fatal("mailbox was consumed even though ack=false")
	}
	if len(a.subAgentInbox.urgent) != 1 {
		t.Fatalf("len(urgent) after requeue = %d, want 1", len(a.subAgentInbox.urgent))
	}
	acks, err := loadSubAgentMailboxAcks(sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxAcks(after): %v", err)
	}
	ack, ok := acks[msgs[0].MessageID]
	if !ok {
		t.Fatalf("retryable ack for %q not found", msgs[0].MessageID)
	}
	if ack.Outcome != "retryable" {
		t.Fatalf("ack.Outcome = %q, want retryable", ack.Outcome)
	}
}

func TestSetIdleAndDrainPendingConsumesMailboxWhenAckTrue(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "mailbox-ack-true")
	persistMailboxRestoreSession(t, sessionDir)

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	msgs, err := loadSubAgentMailboxMessages(sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("len(msgs) = %d, want 1", len(msgs))
	}
	a.activeSubAgentMailbox = &msgs[0]
	a.activeSubAgentMailboxAck = true
	a.setIdleAndDrainPending()

	msgs, err = loadSubAgentMailboxMessages(sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages(after): %v", err)
	}
	if !msgs[0].Consumed {
		t.Fatal("mailbox was not consumed even though ack=true")
	}
	acks, err := loadSubAgentMailboxAcks(sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxAcks: %v", err)
	}
	ack, ok := acks[msgs[0].MessageID]
	if !ok {
		t.Fatalf("ack for %q not found", msgs[0].MessageID)
	}
	if ack.TurnID != 0 {
		t.Fatalf("ack.TurnID = %d, want 0 when no active turn", ack.TurnID)
	}
}

func TestSetIdleAndDrainPendingRecordsReplySummaryInAck(t *testing.T) {
	projectRoot := t.TempDir()
	sessionDir := testProjectSessionDir(t, projectRoot, "mailbox-reply-summary")
	persistMailboxRestoreSession(t, sessionDir)

	a := newTestMainAgentForRestore(t, projectRoot, sessionDir)
	msgs, err := loadSubAgentMailboxMessages(sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxMessages: %v", err)
	}
	a.ctxMgr.Append(message.Message{Role: "assistant", Content: "Handled mailbox and replied to user."})
	a.activeSubAgentMailbox = &msgs[0]
	a.activeSubAgentMailboxAck = true
	a.setIdleAndDrainPending()

	acks, err := loadSubAgentMailboxAcks(sessionDir)
	if err != nil {
		t.Fatalf("loadSubAgentMailboxAcks: %v", err)
	}
	ack, ok := acks[msgs[0].MessageID]
	if !ok {
		t.Fatalf("ack for %q not found", msgs[0].MessageID)
	}
	if ack.ReplySummary != "Handled mailbox and replied to user." {
		t.Fatalf("ack.ReplySummary = %q, want %q", ack.ReplySummary, "Handled mailbox and replied to user.")
	}
}

func persistRestorableSession(t *testing.T, sessionDir string) {
	t.Helper()

	rm := recovery.NewRecoveryManager(sessionDir)
	if err := rm.PersistMessage("main", message.Message{Role: "user", Content: "hello"}); err != nil {
		t.Fatalf("PersistMessage(user): %v", err)
	}
	if err := rm.PersistMessage("main", message.Message{Role: "assistant", Content: "world"}); err != nil {
		t.Fatalf("PersistMessage(assistant): %v", err)
	}
	if err := analytics.NewUsageLedger(sessionDir, filepath.Dir(sessionDir)).AppendEvent(analytics.UsageEvent{
		AgentID:          "main",
		SelectedModelRef: "test/model",
		RunningModelRef:  "test/model",
		UsageRaw:         analytics.UsageSnapshot{InputTokens: 11, OutputTokens: 7},
	}); err != nil {
		t.Fatalf("AppendEvent(usage): %v", err)
	}
	if err := rm.SaveSnapshot(&recovery.SessionSnapshot{
		Todos:          []recovery.TodoState{},
		ContextReading: 0,
	}); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}
	rm.Close()
}

func persistRestorableSessionWithoutContextUsage(t *testing.T, sessionDir string) {
	t.Helper()

	rm := recovery.NewRecoveryManager(sessionDir)
	if err := rm.PersistMessage("main", message.Message{Role: "user", Content: "hello"}); err != nil {
		t.Fatalf("PersistMessage(user): %v", err)
	}
	if err := rm.PersistMessage("main", message.Message{Role: "assistant", Content: "world"}); err != nil {
		t.Fatalf("PersistMessage(assistant): %v", err)
	}
	if err := rm.SaveSnapshot(&recovery.SessionSnapshot{Todos: []recovery.TodoState{}}); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}
	rm.Close()
}

func persistInterruptedMainSession(t *testing.T, sessionDir string) {
	t.Helper()

	rm := recovery.NewRecoveryManager(sessionDir)
	if err := rm.PersistMessage("main", message.Message{Role: "user", Content: "check docs"}); err != nil {
		t.Fatalf("PersistMessage(user): %v", err)
	}
	assistant := message.Message{
		Role: "assistant",
		ToolCalls: []message.ToolCall{{
			ID:   "tool-main-1",
			Name: "web_fetch",
			Args: []byte(`{"url":"https://slow.example","timeout_ms":40000}`),
		}},
	}
	if err := rm.PersistMessage("main", assistant); err != nil {
		t.Fatalf("PersistMessage(assistant tool call): %v", err)
	}
	if err := rm.PersistMessage("main", message.Message{Role: "tool", ToolCallID: "tool-main-1", Content: "Cancelled"}); err != nil {
		t.Fatalf("PersistMessage(cancelled tool result): %v", err)
	}
	if err := rm.SaveSnapshot(&recovery.SessionSnapshot{Todos: []recovery.TodoState{}}); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}
	rm.Close()
}

func persistOrphanToolResultSession(t *testing.T, sessionDir string) {
	t.Helper()

	rm := recovery.NewRecoveryManager(sessionDir)
	if err := rm.PersistMessage("main", message.Message{Role: "user", Content: "inspect session"}); err != nil {
		t.Fatalf("PersistMessage(user): %v", err)
	}
	if err := rm.PersistMessage("main", message.Message{Role: "tool", ToolCallID: "missing", Content: "unexpected"}); err != nil {
		t.Fatalf("PersistMessage(orphan tool result): %v", err)
	}
	if err := rm.SaveSnapshot(&recovery.SessionSnapshot{Todos: []recovery.TodoState{}}); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}
	rm.Close()
}

func persistInterruptedSubAgentSession(t *testing.T, sessionDir string) {
	t.Helper()

	rm := recovery.NewRecoveryManager(sessionDir)
	if err := rm.PersistMessage("main", message.Message{Role: "user", Content: "delegate task"}); err != nil {
		t.Fatalf("PersistMessage(main user): %v", err)
	}
	if err := rm.PersistMessage("main", message.Message{Role: "assistant", Content: "ok"}); err != nil {
		t.Fatalf("PersistMessage(main assistant): %v", err)
	}
	subAssistant := message.Message{
		Role: "assistant",
		ToolCalls: []message.ToolCall{{
			ID:   "tool-sub-1",
			Name: "web_fetch",
			Args: []byte(`{"url":"https://missing.example"}`),
		}},
	}
	if err := rm.PersistMessage("agent-1", subAssistant); err != nil {
		t.Fatalf("PersistMessage(sub assistant tool call): %v", err)
	}
	if err := rm.PersistMessage("agent-1", message.Message{Role: "tool", ToolCallID: "tool-sub-1", Content: "Model stopped before completing this tool call: context deadline exceeded"}); err != nil {
		t.Fatalf("PersistMessage(sub failed tool result): %v", err)
	}
	if err := rm.SaveSnapshot(&recovery.SessionSnapshot{
		Todos: []recovery.TodoState{},
		ActiveAgents: []recovery.AgentSnapshot{{
			InstanceID:   "agent-1",
			TaskID:       "restored",
			AgentDefName: "restorer",
			TaskDesc:     "Fetch docs",
		}},
	}); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}
	rm.Close()
}

func persistMailboxRestoreSession(t *testing.T, sessionDir string) {
	persistMailboxRestoreSessionWithID(t, sessionDir, "agent-1-1")
}

func persistMailboxRestoreSessionWithID(t *testing.T, sessionDir, mailboxID string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(sessionDir, "subagents"), 0o755); err != nil {
		t.Fatalf("MkdirAll(subagents): %v", err)
	}
	rm := recovery.NewRecoveryManager(sessionDir)
	msgs := []message.Message{
		{Role: "user", Content: "Investigate issue"},
		{Role: "assistant", Content: "Working on it"},
	}
	for _, msg := range msgs {
		if err := rm.PersistMessage("agent-1", msg); err != nil {
			t.Fatalf("PersistMessage(agent-1): %v", err)
		}
	}
	if err := rm.PersistMessage("main", message.Message{Role: "user", Content: "hello"}); err != nil {
		t.Fatalf("PersistMessage(main): %v", err)
	}
	if err := rm.SaveSnapshot(&recovery.SessionSnapshot{
		ContextReading: 2,
		ActiveAgents: []recovery.AgentSnapshot{{
			InstanceID:   "agent-1",
			AgentDefName: "restorer",
			TaskID:       "restored",
			TaskDesc:     "Investigate issue",
		}},
	}); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}
	mailbox := []SubAgentMailboxMessage{{
		MessageID:   mailboxID,
		AgentID:     "agent-1",
		TaskID:      "restored",
		Kind:        SubAgentMailboxKindDecisionRequired,
		Priority:    SubAgentMailboxPriorityInterrupt,
		Summary:     "need approval to continue",
		Payload:     "need approval to continue",
		RequiresAck: true,
		CreatedAt:   time.Now(),
	}}
	f, err := os.Create(filepath.Join(sessionDir, "subagents", "mailbox.jsonl"))
	if err != nil {
		t.Fatalf("Create(mailbox.jsonl): %v", err)
	}
	enc := json.NewEncoder(f)
	for _, msg := range mailbox {
		if err := enc.Encode(msg); err != nil {
			_ = f.Close()
			t.Fatalf("Encode(mailbox): %v", err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close(mailbox): %v", err)
	}
	rm.Close()
}

func assertRestoreToast(t *testing.T, a *MainAgent, sessionID string) {
	t.Helper()

	evt := <-a.Events()
	toast, ok := evt.(ToastEvent)
	if !ok {
		t.Fatalf("event = %T, want ToastEvent", evt)
	}
	if toast.Level != "info" {
		t.Fatalf("toast.Level = %q, want info", toast.Level)
	}
	if !strings.Contains(toast.Message, sessionID) || !strings.Contains(toast.Message, "2 messages restored") {
		t.Fatalf("unexpected toast message: %q", toast.Message)
	}
}

func testProjectSessionsDir(t *testing.T, projectRoot string) string {
	t.Helper()
	locator := newAgentTestPathLocator(projectRoot)
	pl, err := locator.EnsureProject(projectRoot)
	if err != nil {
		t.Fatalf("EnsureProject: %v", err)
	}
	return pl.ProjectSessionsDir
}

func testProjectSessionDir(t *testing.T, projectRoot, sessionID string) string {
	t.Helper()
	return filepath.Join(testProjectSessionsDir(t, projectRoot), sessionID)
}

func newTestMainAgentForRestore(t *testing.T, projectRoot, sessionDir string) *MainAgent {
	t.Helper()
	providerCfg := llm.NewProviderConfig("test", config.ProviderConfig{
		Type: config.ProviderTypeMessages,
		Models: map[string]config.ModelConfig{
			"test-model": {
				Limit: config.ModelLimit{
					Context: 8192,
					Output:  1024,
				},
			},
		},
	}, nil)
	a := NewMainAgent(
		context.Background(),
		llm.NewClient(providerCfg, nil, "test-model", 1024, ""),
		ctxmgr.NewManager(8192, 0),
		tools.NewRegistry(),
		&hook.NoopEngine{},
		sessionDir,
		"test-model",
		projectRoot,
		projectRoot,
		&config.Config{},
		nil,
		mcp.ClientInfo{Name: "chord-test", Version: "test"},
		newAgentTestPathLocator(projectRoot),
	)
	a.startPersistLoop()
	registerTestMainAgentCleanup(t, a)
	return a
}

func TestRecoverySnapshotPreservesModelDrivenProposal(t *testing.T) {
	a := &MainAgent{
		modelDrivenProposal: modelDrivenProposalState{
			requestID: "call-restore",
			status:    "accepted",
			argsJSON:  `{"active_objective":"preserve state"}`,
		},
		ctxMgr:                          ctxmgr.NewManager(1000, 1000),
		stageCompletionCandidateTurnID:  7,
		stageCompletionCandidatePending: true,
	}
	snapshot := a.buildRecoverySnapshot()
	if snapshot.ModelDrivenProposal == nil {
		t.Fatal("model-driven proposal snapshot = nil")
	}
	if snapshot.ModelDrivenProposal.RequestID != "call-restore" {
		t.Fatalf("proposal request ID = %q", snapshot.ModelDrivenProposal.RequestID)
	}
	if snapshot.ModelDrivenProposal.Status != "accepted" {
		t.Fatalf("proposal status = %q", snapshot.ModelDrivenProposal.Status)
	}
	if !strings.Contains(snapshot.ModelDrivenProposal.ArgsJSON, "preserve state") {
		t.Fatalf("proposal args = %q", snapshot.ModelDrivenProposal.ArgsJSON)
	}
	if snapshot.StageCompletionCandidateTurnID != 7 || !snapshot.StageCompletionCandidatePending {
		t.Fatalf("stage completion candidate = turn=%d pending=%v", snapshot.StageCompletionCandidateTurnID, snapshot.StageCompletionCandidatePending)
	}
}

func TestActivateLoadedSessionDropsPreviousSessionModelDrivenState(t *testing.T) {
	projectRoot := t.TempDir()
	a := newTestMainAgent(t, projectRoot)
	// Session A armed a compact_context request and still owes the model a
	// not-applied notice. Resume into B whose loaded snapshot carries no
	// proposal: neither may leak across the boundary.
	a.armModelDrivenProposal("call-session-a", tools.CompactContextArgs{ActiveObjective: "compact session a"}, `{"active_objective":"compact session a"}`, "accepted by runtime validation")
	a.pendingModelDrivenNotice = "Context checkpoint not applied: projected savings too small. The session continues on the previous context."

	a.activateLoadedSession(&loadedSessionState{SessionPath: a.sessionDir})

	if !a.modelDrivenProposal.isEmpty() {
		t.Fatalf("model-driven proposal after activating proposal-less session = %+v, want empty", a.modelDrivenProposal)
	}
	if a.pendingModelDrivenNotice != "" {
		t.Fatalf("pending model-driven notice after activating proposal-less session = %q, want empty", a.pendingModelDrivenNotice)
	}
}

func persistRestorableSessionWithUnappliedProposal(t *testing.T, sessionDir string) {
	t.Helper()

	rm := recovery.NewRecoveryManager(sessionDir)
	if err := rm.PersistMessage("main", message.Message{Role: "user", Content: "hello"}); err != nil {
		t.Fatalf("PersistMessage(user): %v", err)
	}
	if err := rm.PersistMessage("main", message.Message{Role: "assistant", Content: "world"}); err != nil {
		t.Fatalf("PersistMessage(assistant): %v", err)
	}
	if err := rm.SaveSnapshot(&recovery.SessionSnapshot{
		Todos: []recovery.TodoState{},
		ModelDrivenProposal: &recovery.ModelDrivenProposalSnapshot{
			RequestID: "call-session-b",
			Status:    modelDrivenProposalAccepted,
			ArgsJSON:  `{"active_objective":"preserve state"}`,
			Reason:    "accepted by runtime validation",
			UpdatedAt: time.Now(),
		},
	}); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}
	rm.Close()
}

func TestHandleResumeCommandRestoresAcceptedProposalFromSnapshot(t *testing.T) {
	projectRoot := t.TempDir()
	sourceSessionDir := testProjectSessionDir(t, projectRoot, "123")
	currentSessionDir := testProjectSessionDir(t, projectRoot, "999")

	persistRestorableSessionWithUnappliedProposal(t, sourceSessionDir)

	a := newTestMainAgentForRestore(t, projectRoot, currentSessionDir)
	a.handleResumeCommand("123")

	if a.modelDrivenProposal.isEmpty() {
		t.Fatal("resumed session lost the snapshot's model-driven proposal")
	}
	if a.modelDrivenProposal.requestID != "call-session-b" || a.modelDrivenProposal.status != modelDrivenProposalAccepted {
		t.Fatalf("resumed proposal metadata = request=%q status=%q, want request=call-session-b status=accepted", a.modelDrivenProposal.requestID, a.modelDrivenProposal.status)
	}
	if !strings.Contains(a.modelDrivenProposal.argsJSON, "preserve state") {
		t.Fatalf("resumed proposal args = %q, want preserved audit copy", a.modelDrivenProposal.argsJSON)
	}
	if notice := a.pendingModelDrivenNotice; notice == "" || !strings.Contains(notice, "was not applied") {
		t.Fatalf("pending recovery notice = %q, want a not-applied notice", notice)
	}
}

func TestFilterRestoredTodosDropsOnlyClassifiedStaleIDs(t *testing.T) {
	todos := []tools.TodoItem{
		{ID: "old", Status: "in_progress", Content: "old task"},
		{ID: "keep", Status: "pending", Content: "current task"},
	}
	msgs := []message.Message{{Role: "user", IsCompactionSummary: true, Content: `[Context Summary]
## Current User Request
- Latest user request: keep going

## Todo State
- Active/relevant to latest request:
  - [pending] keep: current task
- Completed/background:
  - (none)
- Stale/superseded:
  - [进行中] old: old task

## SubAgent State
- none`}}

	got := filterRestoredTodosByLatestCompactionSummary(msgs, todos)
	if len(got) != 1 || got[0].ID != "keep" {
		t.Fatalf("restored todos = %#v, want only the non-stale ID kept", got)
	}
}

func TestFilterRestoredTodosKeepsAllWhenStaleIDsAreUnparseable(t *testing.T) {
	todos := []tools.TodoItem{{ID: "old", Status: "in_progress", Content: "old task"}}
	msgs := []message.Message{{Role: "user", IsCompactionSummary: true, Content: `[Context Summary]
## Current User Request
- Latest user request: keep going

## Todo State
- Active/relevant to latest request:
  - (none)
- Completed/background:
  - (none)
- Stale/superseded:
  - an old task with no stable ID

## SubAgent State
- none`}}

	got := filterRestoredTodosByLatestCompactionSummary(msgs, todos)
	if len(got) != 1 || got[0].ID != "old" {
		t.Fatalf("restored todos = %#v, want unparseable stale entries to keep todos", got)
	}
}
