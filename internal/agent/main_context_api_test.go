package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
)

func TestMainContextStatsMarkOnlyKnownModelSwitchAsStale(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.ctxMgr = ctxmgr.NewManagerWithTokenBudgets(1000, 1000, 1000, 0, 0.8)
	a.SetProviderModelRef("sample/model-a")
	a.llmMu.Lock()
	a.runningModelRef = "sample/model-a"
	a.llmMu.Unlock()
	a.ctxMgr.UpdateFromUsage(message.TokenUsage{InputTokens: 700})
	a.setUsageObservationModelRef("sample/model-a")

	if got, limit := a.GetContextStats(); got != 700 || a.GetContextUsageState() != ctxmgr.ContextUsageObserved {
		t.Fatalf("matching model context = %d (%v), want 700 (observed), limit=%d", got, a.GetContextUsageState(), limit)
	}

	a.setUsageObservationModelRef("")
	if got := a.GetContextUsageState(); got != ctxmgr.ContextUsageStale {
		t.Fatalf("usage without current-model ownership = %v, want stale until ownership is confirmed", got)
	}
	a.setUsageObservationModelRef("sample/model-a")

	a.llmMu.Lock()
	a.runningModelRef = "sample/model-b"
	a.llmMu.Unlock()
	if got, _ := a.GetContextStats(); got != 700 {
		t.Fatalf("context stats after model switch = %d, want stale display 700", got)
	}
	if got := a.GetContextUsageState(); got != ctxmgr.ContextUsageStale {
		t.Fatalf("context state after model switch = %v, want stale", got)
	}

	a.ctxMgr.RestoreContextReading(650)
	a.llmMu.Lock()
	a.usageObservationModelRef = ""
	a.llmMu.Unlock()
	if got, _ := a.GetContextStats(); got != 650 {
		t.Fatalf("restored context = %d, want stale display value 650", got)
	}
	if got := a.GetContextUsageState(); got != ctxmgr.ContextUsageRestored {
		t.Fatalf("restored context state = %v, want restored", got)
	}
}

func TestGetResidentMemoryBreakdownIgnoresParkedTaskHistory(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-resident")
	sub.appendPendingUserMessage(pendingUserMessage{Content: strings.Repeat("resident-history-", 256)})
	a.flushPersist()
	sub.setState(SubAgentStateCancelled, "done")
	a.syncTaskRecordFromSub(sub, "done")
	if !a.parkSubAgent(sub.instanceID) {
		t.Fatal("parkSubAgent() = false")
	}
	a.SwitchFocus(sub.instanceID)
	if target := a.focusedAgentSnapshot(); !target.parked {
		t.Fatalf("focused target = %#v, want parked", target)
	}
	if got := a.GetResidentMemoryBreakdown(); got.Total() != 0 {
		t.Fatalf("parked resident breakdown = %#v, want zero", got)
	}
	if got := a.GetContextBytes(); got == 0 {
		t.Fatal("parked context bytes = 0, want the transcript readable from disk")
	}
}

type contextBytesParameterCounter struct {
	tools.Tool
	calls int
}

func (t *contextBytesParameterCounter) Parameters() map[string]any {
	t.calls++
	return t.Tool.Parameters()
}

func TestGetContextBytesDoesNotBuildUnfrozenToolSchemas(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.ruleset = permission.Ruleset{{Permission: "*", Pattern: "*", Action: permission.ActionAllow}}
	readTool := &contextBytesParameterCounter{Tool: tools.ReadTool{}}
	a.tools.Register(readTool)

	visible := a.stableVisibleLLMTools()
	defs := llmToolDefinitionsFromVisibleTools(visible)
	if readTool.calls == 0 {
		t.Fatal("test setup did not build the read tool schema")
	}
	want := a.ctxMgr.ContextPayloadBytes() + toolDefinitionBytes(defs)
	readTool.calls = 0

	if got := a.GetContextBytes(); got != want {
		t.Fatalf("context bytes = %d, want %d", got, want)
	}
	if readTool.calls != 0 {
		t.Fatalf("GetContextBytes built %d tool schemas, want none", readTool.calls)
	}
}

func TestGetContextBytesUsesFrozenToolDefinitionText(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.ruleset = permission.Ruleset{{Permission: "*", Pattern: "*", Action: permission.ActionAllow}}
	readTool := &contextBytesParameterCounter{Tool: tools.ReadTool{}}
	a.tools.Register(readTool)
	a.freezeToolSurfaceFromDefinitions([]message.ToolDefinition{{
		Name:        "frozen_tool",
		Description: "frozen description",
		InputSchema: map[string]any{"large": strings.Repeat("schema", 100)},
	}})

	want := a.ctxMgr.ContextPayloadBytes() + len("frozen_tool") + len("frozen description")
	if got := a.GetContextBytes(); got != want {
		t.Fatalf("context bytes = %d, want frozen definition text bytes %d", got, want)
	}
	if readTool.calls != 0 {
		t.Fatalf("GetContextBytes built %d live tool schemas for frozen definitions, want none", readTool.calls)
	}
}

// GetContextPayloadStats is the sidebar render pass's single snapshot of the
// focused context payload. It must agree with the individual getters in every
// focus mode so one render can replace two reads without changing what the
// panel shows, and both numbers must come from the same routing decision.
func TestGetContextPayloadStatsMatchesFocusedContextGetters(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	assertMatchesGetters := func(t *testing.T, wantNonZero bool) {
		t.Helper()
		stats := a.GetContextPayloadStats()
		wantCount, wantBytes := a.GetContextMessageCount(), a.GetContextBytes()
		if stats.Messages != wantCount || stats.Bytes != wantBytes {
			t.Fatalf("combined context payload stats = %#v, want the individual getters' %d messages / %d bytes", stats, wantCount, wantBytes)
		}
		if wantNonZero && (stats.Messages == 0 || stats.Bytes == 0) {
			t.Fatalf("combined context payload stats = %#v, want non-zero messages and bytes", stats)
		}
	}

	// Main agent: message count plus payload bytes, including tool-definition text.
	a.ctxMgr.Append(message.Message{Role: "user", Content: "main context"})
	assertMatchesGetters(t, true)

	// Live SubAgent: its own context manager and frozen tool definitions.
	sub := newControllableTestSubAgent(t, a, "task-payload-stats")
	sub.appendPendingUserMessage(pendingUserMessage{Content: "live worker history"})
	a.flushPersist()
	a.SwitchFocus(sub.instanceID)
	assertMatchesGetters(t, true)

	// Parked task: both numbers come from the durable transcript.
	sub.setState(SubAgentStateCompleted, "done")
	a.syncTaskRecordFromSub(sub, "done")
	if !a.parkSubAgent(sub.instanceID) {
		t.Fatal("parkSubAgent() = false")
	}
	a.SwitchFocus(sub.instanceID)
	if target := a.focusedAgentSnapshot(); !target.parked {
		t.Fatalf("focused target = %#v, want parked", target)
	}
	assertMatchesGetters(t, true)
}

func TestSettledTaskContextPayloadStatsMatchTranscriptGetters(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.ctxMgr.Append(message.Message{Role: "user", Content: "main context"})

	const taskID = "settled-payload-task"
	const instanceID = "settled-payload-worker-1"
	a.setTaskRecords(map[string]*DurableTaskRecord{
		taskID: {
			TaskID:            taskID,
			AgentDefName:      "worker",
			LatestInstanceID:  instanceID,
			InstanceHistory:   []string{instanceID},
			State:             string(SubAgentStateCompleted),
			ResumePolicy:      taskResumePolicyNotify,
			SettlementDurable: true,
			UpdatedAt:         time.Now(),
		},
	})
	manager := a.recoveryManager()
	for _, content := range []string{"settled ask", "settled reply"} {
		if err := manager.PersistMessage(instanceID, message.Message{Role: "user", Content: content}); err != nil {
			t.Fatalf("persist settled transcript: %v", err)
		}
	}
	a.SwitchFocus(instanceID)
	if target := a.focusedAgentSnapshot(); !target.settled {
		t.Fatalf("focused target = %#v, want settled", target)
	}

	stats := a.GetContextPayloadStats()
	if stats.Messages != 2 || stats.Bytes <= 0 {
		t.Fatalf("settled context payload stats = %#v, want the 2 transcript rows and non-zero bytes", stats)
	}
	if gotCount, gotBytes := a.GetContextMessageCount(), a.GetContextBytes(); stats.Messages != gotCount || stats.Bytes != gotBytes {
		t.Fatalf("settled combined stats = %#v, want the individual getters' %d messages / %d bytes", stats, gotCount, gotBytes)
	}
}

func TestGetContextPayloadStatsReportsZeroWhenTranscriptLoadFails(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-payload-error")
	sub.appendPendingUserMessage(pendingUserMessage{Content: "unreadable transcript"})
	a.flushPersist()
	sub.setState(SubAgentStateCompleted, "done")
	a.syncTaskRecordFromSub(sub, "done")
	if !a.parkSubAgent(sub.instanceID) {
		t.Fatal("parkSubAgent() = false")
	}
	a.SwitchFocus(sub.instanceID)
	if target := a.focusedAgentSnapshot(); !target.parked {
		t.Fatalf("focused target = %#v, want parked", target)
	}

	// A self-referencing symlink makes os.Open fail with ELOOP, which is not
	// "file absent": the loader reports an error and both numbers must be zero.
	logPath := filepath.Join(a.sessionDir, "agents", sub.instanceID+".jsonl")
	if err := os.Remove(logPath); err != nil {
		t.Fatalf("remove parked transcript: %v", err)
	}
	if err := os.Symlink(logPath, logPath); err != nil {
		t.Fatalf("break parked transcript: %v", err)
	}

	if stats := a.GetContextPayloadStats(); stats != (ContextPayloadStats{}) {
		t.Fatalf("combined stats for an unreadable transcript = %#v, want zeros", stats)
	}
	if got := a.GetContextMessageCount(); got != 0 {
		t.Fatalf("context message count for an unreadable transcript = %d, want 0", got)
	}
	if got := a.GetContextBytes(); got != 0 {
		t.Fatalf("context bytes for an unreadable transcript = %d, want 0", got)
	}
}

func TestParkedTaskContextStatsCacheTracksTranscriptAndJournalChanges(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())

	const taskID = "settled-cache-task"
	const instanceID = "settled-cache-worker-1"
	a.setTaskRecords(map[string]*DurableTaskRecord{
		taskID: {
			TaskID:            taskID,
			AgentDefName:      "worker",
			LatestInstanceID:  instanceID,
			InstanceHistory:   []string{instanceID},
			State:             string(SubAgentStateCompleted),
			ResumePolicy:      taskResumePolicyNotify,
			SettlementDurable: true,
			UpdatedAt:         time.Now(),
		},
	})
	manager := a.recoveryManager()
	if err := os.WriteFile(filepath.Join(a.sessionDir, recovery.ToolActivityFilename), nil, 0o600); err != nil {
		t.Fatalf("create empty tool-activity journal: %v", err)
	}
	if err := manager.PersistMessage(instanceID, message.Message{Role: message.RoleUser, Content: "settled ask"}); err != nil {
		t.Fatalf("persist user transcript: %v", err)
	}
	if err := manager.PersistMessage(instanceID, message.Message{
		Role:      message.RoleAssistant,
		ToolCalls: []message.ToolCall{{ID: "call-1", Name: "shell"}},
	}); err != nil {
		t.Fatalf("persist assistant tool call: %v", err)
	}
	a.SwitchFocus(instanceID)

	withoutJournal := a.GetContextPayloadStats()
	if withoutJournal.Messages != 3 || withoutJournal.Bytes <= 0 {
		t.Fatalf("initial settled stats = %#v, want 3 messages (including the repaired orphan tool result) and positive bytes", withoutJournal)
	}
	if got := a.GetContextPayloadStats(); got != withoutJournal {
		t.Fatalf("cached settled stats = %#v, want %#v", got, withoutJournal)
	}

	if err := manager.AppendToolActivity(recovery.ToolActivityRecord{
		CallID: "call-1", AgentID: instanceID, Tool: "shell", State: recovery.ToolActivityStateStarted,
	}); err != nil {
		t.Fatalf("AppendToolActivity(call-1): %v", err)
	}
	withJournal := a.GetContextPayloadStats()
	if withJournal.Messages != withoutJournal.Messages {
		t.Fatalf("settled stats messages changed with journal = %#v, want %d", withJournal, withoutJournal.Messages)
	}
	if withJournal.Bytes == withoutJournal.Bytes {
		t.Fatalf("settled stats bytes did not change after journal classification: %#v", withJournal)
	}
	if gotCount, gotBytes := a.GetContextMessageCount(), a.GetContextBytes(); gotCount != withJournal.Messages || gotBytes != withJournal.Bytes {
		t.Fatalf("individual getters = (%d, %d), want cached snapshot (%d, %d)", gotCount, gotBytes, withJournal.Messages, withJournal.Bytes)
	}

	if err := manager.AppendToolActivity(recovery.ToolActivityRecord{
		CallID: "other-call", AgentID: "unrelated-agent", Tool: "shell", State: recovery.ToolActivityStateStarted,
	}); err != nil {
		t.Fatalf("AppendToolActivity(unrelated): %v", err)
	}
	if got := a.GetContextPayloadStats(); got != withJournal {
		t.Fatalf("settled stats changed on unrelated agent append: %#v, want %#v", got, withJournal)
	}

	if err := manager.PersistMessage(instanceID, message.Message{Role: message.RoleUser, Content: "follow-up"}); err != nil {
		t.Fatalf("persist follow-up: %v", err)
	}
	afterAppend := a.GetContextPayloadStats()
	if afterAppend.Messages != withJournal.Messages+1 || afterAppend.Bytes <= withJournal.Bytes {
		t.Fatalf("settled stats after transcript append = %#v, want increased count/bytes from %#v", afterAppend, withJournal)
	}
}
