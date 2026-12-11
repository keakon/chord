package agent

import (
	"context"
	"encoding/json"
	"maps"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/tools"
)

func workerCompactCallJSON(t *testing.T, objective, step string, extra map[string]any) string {
	t.Helper()
	args := map[string]any{
		"active_objective": objective,
		"next_step":        step,
		"completed":        []string{"moved the parser into its own file"},
		"decisions":        []string{"keep one shared parser"},
		"open_issues":      []string{"flaky retry test"},
		"state_files":      []string{"notes/20261030-refactor.md"},
	}
	maps.Copy(args, extra)
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	return string(raw)
}

// armWorkerCompactCall appends the declaring assistant message (a sole
// compact_context call) to the worker transcript and returns the call ID.
func armWorkerCompactCall(t *testing.T, sub *SubAgent, raw string) string {
	t.Helper()
	callID := "call-cc-worker"
	sub.ctxMgr.Append(message.Message{
		Role:      message.RoleAssistant,
		ToolCalls: []message.ToolCall{{ID: callID, Name: tools.NameCompactContext, Args: json.RawMessage(raw)}},
	})
	return callID
}

func acceptSubCompactContextAtOpenBatch(sub *SubAgent, callID, raw string) {
	sub.turn.PendingToolCalls.Store(2)
	sub.handleToolResult(&toolResult{
		CallID:   callID,
		Name:     tools.NameCompactContext,
		ArgsJSON: raw,
		Result:   "raw tool output",
		TurnID:   sub.turn.ID,
	})
}

func workerCompactionHistory() []message.Message {
	messages := []message.Message{{Role: message.RoleUser, Content: "refactor the parser"}}
	for range 12 {
		messages = append(messages,
			message.Message{Role: message.RoleAssistant, Content: strings.Repeat("analysis ", 300)},
			message.Message{Role: message.RoleUser, Content: "keep going"},
		)
	}
	return messages
}

func TestSubAgentWorkerCompactContextRegistrationConditions(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	t.Cleanup(sub.cancel)
	base := tools.NewRegistry()
	base.Register(tools.NewCompactContextTool(tools.CompactContextValidator{}))

	sub.registerWorkerCompactContextTool(parent, base, sub.currentRuleset())
	if sub.compactContextRegistered {
		t.Fatal("worker tool must not register while the parent feature is disabled")
	}

	parent.modelDrivenCompactionEnabled.Store(true)
	denied := permission.Ruleset{{Permission: tools.NameCompactContext, Pattern: "*", Action: permission.ActionDeny}}
	sub.registerWorkerCompactContextTool(parent, base, denied)
	if sub.compactContextRegistered {
		t.Fatal("worker tool must not register under a deny rule")
	}

	sub.registerWorkerCompactContextTool(parent, base, sub.currentRuleset())
	if !sub.compactContextRegistered {
		t.Fatal("worker tool must register when enabled, present in the base registry and allowed")
	}
	tool, ok := sub.tools.Get(tools.NameCompactContext)
	if !ok {
		t.Fatal("compact_context missing from the worker registry")
	}
	if !strings.Contains(tool.Description(), "delegated task") {
		t.Fatalf("worker registry carries the main description: %q", tool.Description())
	}

	// state_files spellings anchor at this worker's own checkout: an absolute
	// path inside the effective base dir normalizes, one outside is rejected.
	// The validation is purely lexical, so no file needs to exist.
	workDir := sub.effectiveToolBaseDir()
	insideRaw, err := json.Marshal(map[string]any{
		"active_objective": "a",
		"next_step":        "b",
		"state_files":      []string{filepath.ToSlash(filepath.Join(workDir, "notes", "task.md"))},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	accepted, err := tool.Execute(context.Background(), insideRaw)
	if err != nil {
		t.Fatalf("state_files inside the worker checkout must be accepted: %v", err)
	}
	if !strings.Contains(accepted, "accepted") {
		t.Fatalf("unexpected acceptance text: %q", accepted)
	}
	outsideRaw, err := json.Marshal(map[string]any{
		"active_objective": "a",
		"next_step":        "b",
		"state_files":      []string{filepath.ToSlash(filepath.Join(workDir, "..", "outside.md"))},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if _, err := tool.Execute(context.Background(), outsideRaw); err == nil {
		t.Fatal("state_files escaping the worker checkout must be rejected")
	}
}

func TestSubAgentModelDrivenCheckpointAppliesAtBatchClose(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	t.Cleanup(sub.cancel)
	parent.modelDrivenCompactionEnabled.Store(true)
	sub.compactContextRegistered = true
	sub.taskDesc = "preserve the delegated task"
	sub.ownerAgentID = "main"

	messages := workerCompactionHistory()
	sub.ctxMgr.RestoreMessages(messages)
	raw := workerCompactCallJSON(t, "finish the delegated refactor", "run the package tests", nil)
	callID := armWorkerCompactCall(t, sub, raw)
	acceptSubCompactContextAtOpenBatch(sub, callID, raw)
	if results := toolResultsForCall(sub.ctxMgr.Snapshot(), callID); len(results) != 1 || results[0].ToolStatus != message.ToolStatusSuccess || results[0].Content != requestAcceptedToolResult {
		t.Fatalf("accepted tool result = %+v, want request-accepted success before apply", results)
	}
	sub.turn.PendingToolCalls.Store(0)
	sub.consumePendingModelDrivenCompaction()

	if sub.turn.PendingModelDrivenCompaction != nil {
		t.Fatal("pending checkpoint request must be consumed at the batch close")
	}
	snapshot := sub.ctxMgr.Snapshot()
	if len(snapshot) >= len(messages) {
		t.Fatalf("history did not compact: before=%d after=%d", len(messages), len(snapshot))
	}
	if !snapshot[0].IsCompactionSummary {
		t.Fatalf("first compacted message is not the checkpoint: %+v", snapshot[0])
	}
	for _, msg := range snapshot {
		if msg.Role == message.RoleTool && msg.ToolCallID == callID {
			t.Fatal("checkpoint tool result must not survive in the rebuilt history")
		}
		for _, call := range msg.ToolCalls {
			if call.ID == callID {
				t.Fatal("checkpoint tool call must not survive in the rebuilt history")
			}
		}
	}
	if _, dropped := message.RepairOrphanToolResults(snapshot); dropped != 0 {
		t.Fatalf("compaction left %d orphan tool results", dropped)
	}
	event := awaitToolResultEvent(t, parent.Events(), callID)
	if event.Status != message.ToolStatusSuccess {
		t.Fatalf("TUI result status = %q, want request-accepted success", event.Status)
	}
	if event.Result != requestAcceptedToolResult {
		t.Fatalf("TUI result = %q, want the request-accepted text", event.Result)
	}
	if event.AgentID != sub.instanceID {
		t.Fatalf("TUI result agent = %q, want %q", event.AgentID, sub.instanceID)
	}
	if len(snapshot) > 1 && snapshot[1].IsCompactionSummary {
		t.Fatalf("second compacted message is another checkpoint: %+v", snapshot[1])
	}
	checkpoint := snapshot[0]
	if checkpoint.CompactionSummaryMode != message.CompactionSummaryModeModelDriven {
		t.Fatalf("checkpoint summary mode = %q, want %q", checkpoint.CompactionSummaryMode, message.CompactionSummaryModeModelDriven)
	}
	for _, want := range []string{
		"[system] SubAgent context checkpoint:",
		"- Active objective: finish the delegated refactor",
		"- Next step: run the package tests",
		"- Decisions:\n  - keep one shared parser",
		"- Open problems:\n  - flaky retry test",
		"- State files: notes/20261030-refactor.md",
		subAgentCheckpointSkillsPrefix,
		"- Initial assignment: preserve the delegated task",
		"- Owner: main/",
		"Full pre-checkpoint history: ",
	} {
		if !strings.Contains(checkpoint.Content, want) {
			t.Fatalf("model-driven checkpoint missing %q:\n%s", want, checkpoint.Content)
		}
	}
	// The continuation guidance rides on the next request, not the transcript.
	if transient := sub.takeCompactionTransient(); !strings.Contains(transient, "checkpoint was applied") || !strings.Contains(transient, subCheckpointVerificationGuidance) {
		t.Fatalf("applied transient = %q, want the verification guidance", transient)
	}
}

func TestSubAgentModelDrivenCheckpointAppliesWithLargeArguments(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	t.Cleanup(sub.cancel)
	parent.modelDrivenCompactionEnabled.Store(true)
	sub.compactContextRegistered = true

	var messages []message.Message
	for range 4 {
		messages = append(messages, workerCompactionHistory()...)
	}
	sub.ctxMgr.RestoreMessages(messages)
	// A large compact_context call must not consume the retained-tail budget
	// or survive into the rebuilt context.
	findings := make([]string, 16)
	for i := range findings {
		findings[i] = strings.Repeat("verified finding with its evidence and conditions ", 6)
	}
	raw := workerCompactCallJSON(t, "finish the delegated refactor", "run the package tests", map[string]any{
		"completed": findings,
		"decisions": findings,
	})
	if len(raw) < 8000 {
		t.Fatalf("arguments too small to cover the large-checkpoint path: %d bytes", len(raw))
	}
	callID := armWorkerCompactCall(t, sub, raw)
	acceptSubCompactContextAtOpenBatch(sub, callID, raw)
	sub.turn.PendingToolCalls.Store(0)
	sub.consumePendingModelDrivenCompaction()

	snapshot := sub.ctxMgr.Snapshot()
	if len(snapshot) >= len(messages) {
		t.Fatalf("large checkpoint did not apply: before=%d after=%d transient=%q", len(messages), len(snapshot), sub.takeCompactionTransient())
	}
	if !snapshot[0].IsCompactionSummary || snapshot[0].CompactionSummaryMode != message.CompactionSummaryModeModelDriven {
		t.Fatalf("first compacted message = %+v, want a model-driven checkpoint", snapshot[0])
	}
}

func TestSubAgentModelDrivenCheckpointLowGainSkipsWithTransient(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	t.Cleanup(sub.cancel)
	parent.modelDrivenCompactionEnabled.Store(true)
	sub.compactContextRegistered = true
	// See the apply test: the direct consumer call keeps the LLM continuation
	// out of the assertion while exercising the same batch-close path.
	messages := []message.Message{
		{Role: message.RoleUser, Content: "small task"},
		{Role: message.RoleAssistant, Content: strings.Repeat("short ", 40)},
	}
	sub.ctxMgr.RestoreMessages(messages)
	raw := workerCompactCallJSON(t, "finish the small task", "report back", nil)
	callID := armWorkerCompactCall(t, sub, raw)
	acceptSubCompactContextAtOpenBatch(sub, callID, raw)
	sub.turn.PendingToolCalls.Store(0)
	sub.consumePendingModelDrivenCompaction()

	if sub.turn.PendingModelDrivenCompaction != nil {
		t.Fatal("pending request must be consumed even when skipped")
	}
	if got := len(sub.ctxMgr.Snapshot()); got != len(messages)+2 {
		t.Fatalf("history changed on skip: want the untouched %d plus assistant and result, got %d", len(messages), got)
	}
	results := toolResultsForCall(sub.ctxMgr.Snapshot(), callID)
	if len(results) != 1 || results[0].ToolStatus != message.ToolStatusSuccess || results[0].Content != requestAcceptedToolResult {
		t.Fatalf("skip replaced the accepted tool result: %+v", results)
	}
	event := awaitToolResultEvent(t, parent.Events(), callID)
	if event.Status != message.ToolStatusSuccess || event.Result != requestAcceptedToolResult {
		t.Fatalf("tool result event = status %q text %q, want request-accepted success", event.Status, event.Result)
	}
	transient := sub.takeCompactionTransient()
	if !strings.Contains(transient, "Context checkpoint not applied") || !strings.Contains(transient, "low-gain") {
		t.Fatalf("skip transient = %q, want the not-applied reason", transient)
	}
	deadline := time.After(2 * time.Second)
	for {
		select {
		case evt := <-parent.Events():
			if toast, ok := evt.(ToastEvent); ok && strings.Contains(toast.Message, "Context checkpoint not applied") {
				if toast.AgentID != sub.instanceID {
					t.Fatalf("toast agent = %q, want %q", toast.AgentID, sub.instanceID)
				}
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for the skip toast")
		}
	}
}

func TestSubAgentModelDrivenCheckpointRejectsSiblingCallBeforeEvent(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	t.Cleanup(sub.cancel)
	parent.modelDrivenCompactionEnabled.Store(true)
	sub.compactContextRegistered = true

	messages := workerCompactionHistory()
	sub.ctxMgr.RestoreMessages(messages)
	raw := workerCompactCallJSON(t, "finish the delegated refactor", "run the package tests", nil)
	callID := "call-cc-sibling"
	sub.ctxMgr.Append(message.Message{
		Role: message.RoleAssistant,
		ToolCalls: []message.ToolCall{
			{ID: callID, Name: tools.NameCompactContext, Args: json.RawMessage(raw)},
			{ID: "call-read-1", Name: tools.NameRead},
		},
	})

	sub.handleToolResult(&toolResult{
		CallID:   callID,
		Name:     tools.NameCompactContext,
		ArgsJSON: raw,
		Result:   requestAcceptedToolResult,
		TurnID:   sub.turn.ID,
	})

	if sub.turn.PendingModelDrivenCompaction != nil {
		t.Fatal("a sibling call must not arm a checkpoint request")
	}
	toolMsg := lastToolMessage(t, sub)
	if toolMsg.ToolStatus != message.ToolStatusError {
		t.Fatalf("tool status = %q, want error for a non-sole call", toolMsg.ToolStatus)
	}
	if !strings.Contains(toolMsg.Content, "Context checkpoint rejected") {
		t.Fatalf("tool result = %q, want the rejection text", toolMsg.Content)
	}
	if got := len(sub.ctxMgr.Snapshot()); got != len(messages)+2 {
		t.Fatalf("history = %d messages, want the untouched %d plus assistant and result", got, len(messages))
	}
}

func TestSubAgentModelDrivenCheckpointContentKeepsSkillsContract(t *testing.T) {
	t.Parallel()
	_, sub := newMixedBatchTestSubAgent(t)
	t.Cleanup(sub.cancel)
	raw := workerCompactCallJSON(t, "obj", "step", nil)
	parsed, err := tools.CompactContextValidator{}.ParseCompactContextArgs(json.RawMessage(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	messages := []message.Message{
		{Role: message.RoleUser, Content: "refactor the parser"},
		{Role: message.RoleAssistant, Content: strings.Repeat("analysis ", 40)},
	}
	checkpoint := newSubModelDrivenCheckpointContent(sub, messages, parsed, subModelDrivenApplyReason)
	content := checkpoint.build(7, "archives/worker-1.md")
	for _, want := range []string{
		"[system] SubAgent context checkpoint: 7 earlier messages were removed for " + subModelDrivenApplyReason,
		"- Skills loaded earlier: none",
		"- Initial assignment: do work",
		"Full pre-checkpoint history: archives/worker-1.md.",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("model-driven checkpoint missing %q:\n%s", want, content)
		}
	}
	// The skills recognizer accepts the model-driven body as the newest
	// checkpoint: a second compaction must read this row instead of falling
	// back to an older one. parseSubAgentCheckpointSkills drives the same
	// prefix match collectSubAgentCheckpointSkillNamesWithOverflow uses.
	if _, omitted, _ := parseSubAgentCheckpointSkills(content); omitted != 0 {
		t.Fatalf("fresh checkpoint carried an unexpected omission count")
	}
}
