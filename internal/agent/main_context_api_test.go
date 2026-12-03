package agent

import (
	"strings"
	"testing"

	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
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
