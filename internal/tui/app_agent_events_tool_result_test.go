package tui

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/tui/terminaltext"
)

func TestQuestionToolResultEventPreservesStructuredReceipt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    string
		payload string
		want    string
	}{
		{name: "accepted", args: `{"questions":[{"header":"Destination","question":"Where should files go?"}],"wait":false}`, payload: `{"status":"accepted","batch_id":"batch-1","question_ids":["question-1"]}`, want: "Questions sent; awaiting answers."},
		{name: "resolved", args: `{"questions":[{"header":"Destination","question":"Where should files go?","options":[{"id":"local","label":"Save locally"}]}]}`, payload: `{"status":"resolved","answers":[{"question_id":"question-1","header":"Destination","outcome":"answered","selected_ids":["local"],"selected":["Save locally"]}]}`, want: "✓ 1. Save locally"},
		{name: "interrupted", args: `{"wait_for":["question-1"]}`, payload: `{"status":"wait_interrupted","pending_ids":["question-1"]}`, want: "1 question still awaiting an answer."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewModelWithSize(&sessionControlAgent{}, 100, 30)
			block, _ := m.ensureToolCallBlock("question-call", tools.NameQuestion, tc.args, "", agent.ToolCallExecutionStateRunning, false)
			notes := []string{"Sample diagnostic"}
			result := tc.payload + "\n" + notes[0]
			event := agent.ToolResultEvent{CallID: block.ToolID, Name: tools.NameQuestion, ArgsJSON: tc.args, Result: result, Payload: tc.payload, Notes: notes, Status: message.ToolStatusSuccess}
			m.handleToolResultEvent(event)
			m.handleToolResultEvent(event)
			if block.ResultPayload != tc.payload || !slices.Equal(block.ResultNotes, notes) {
				t.Fatalf("receipt lost: payload=%q notes=%v", block.ResultPayload, block.ResultNotes)
			}
			view := terminaltext.StripANSI(strings.Join(block.Render(100, ""), "\n"))
			if !strings.Contains(view, tc.want) || strings.Contains(view, `"status"`) || strings.Count(view, notes[0]) != 1 {
				t.Fatalf("unexpected live result:\n%s", view)
			}

			nextID := block.ID
			restored := messagesToBlocks([]message.Message{
				{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: block.ToolID, Name: tools.NameQuestion, Args: json.RawMessage(tc.args)}}},
				{Role: message.RoleTool, ToolCallID: block.ToolID, ToolStatus: string(event.Status), Content: result, ToolPayload: tc.payload, ToolNotes: notes},
			}, &nextID)
			if len(restored) != 1 {
				t.Fatalf("restored block count=%d", len(restored))
			}
			if restoredView := terminaltext.StripANSI(strings.Join(restored[0].Render(100, ""), "\n")); restoredView != view {
				t.Fatalf("restored and live views differ:\nlive:\n%s\nrestored:\n%s", view, restoredView)
			}
			notes[0] = "Changed source note"
			if block.ResultNotes[0] != "Sample diagnostic" {
				t.Fatal("card retained the event's mutable notes slice")
			}
		})
	}
}

func TestToolResultEventUpdatesIndependentFieldsWithUnchangedContent(t *testing.T) {
	m := NewModelWithSize(&sessionControlAgent{}, 100, 30)
	block, _ := m.ensureToolCallBlock("question-call", tools.NameQuestion, `{"wait_for":["question-1"]}`, "", agent.ToolCallExecutionStateRunning, false)
	event := agent.ToolResultEvent{CallID: block.ToolID, Name: tools.NameQuestion, Result: "Sample result", Payload: `{"status":"resolved"}`, Status: message.ToolStatusSuccess}
	m.handleToolResultEvent(event)
	event.Payload = `{"status":"wait_interrupted","pending_ids":["question-1"]}`
	m.handleToolResultEvent(event)
	if block.ResultPayload != event.Payload {
		t.Fatal("unchanged combined content suppressed a payload update")
	}
	event.Notes = []string{"Sample diagnostic"}
	m.handleToolResultEvent(event)
	if !slices.Equal(block.ResultNotes, event.Notes) {
		t.Fatal("unchanged combined content suppressed a notes update")
	}
	view := terminaltext.StripANSI(strings.Join(block.Render(100, ""), "\n"))
	if !strings.Contains(view, "1 question still awaiting an answer.") || strings.Count(view, event.Notes[0]) != 1 {
		t.Fatalf("updated receipt was not rendered:\n%s", view)
	}
}

func TestOrphanReadToolResultRebuildsToolCallCard(t *testing.T) {
	m := NewModelWithSize(nil, 100, 30)
	event := agent.ToolResultEvent{
		CallID:   "read-call",
		Name:     tools.NameRead,
		ArgsJSON: `{"path":"internal/agent/sample.go","limit":20}`,
		Result:   "READ_RESULT lines=1-2 total=2\npackage agent\n\nfunc sample() {}",
		Status:   message.ToolStatusSuccess,
	}

	m.handleToolResultEvent(event)

	blocks := m.viewport.visibleBlocks()
	if len(blocks) != 1 {
		t.Fatalf("block count = %d, want 1", len(blocks))
	}
	block := blocks[0]
	if block.Type != BlockToolCall || block.ToolID != event.CallID || block.ToolName != tools.NameRead {
		t.Fatalf("rebuilt block = %#v, want matching read tool-call block", block)
	}
	if !block.ResultDone || block.RawArgs != event.ArgsJSON || block.ResultContent != event.Result {
		t.Fatalf("rebuilt block did not retain call and result: %#v", block)
	}

	view := terminaltext.StripANSI(strings.Join(block.Render(100, ""), "\n"))
	if !strings.Contains(view, "TOOL CALL #1") || !strings.Contains(view, "internal/agent/sample.go") || strings.Contains(view, "TOOL RESULT") {
		t.Fatalf("unexpected orphan read render:\n%s", view)
	}
	if strings.Contains(view, "func sample()") {
		t.Fatalf("collapsed read card should hide source content:\n%s", view)
	}
	if !block.ToggleAtWidth(100) {
		t.Fatal("read card with result content should be expandable")
	}
	expanded := terminaltext.StripANSI(strings.Join(block.Render(100, ""), "\n"))
	if !strings.Contains(expanded, "func sample()") {
		t.Fatalf("expanded read card should show source content:\n%s", expanded)
	}
}

func TestOrphanReadToolResultDoesNotStealDifferentPendingCall(t *testing.T) {
	m := NewModelWithSize(nil, 100, 30)
	pending, _ := m.ensureToolCallBlock("pending-read", tools.NameRead, `{"path":"first.go"}`, "", agent.ToolCallExecutionStateRunning, false)
	event := agent.ToolResultEvent{
		CallID:   "orphan-read",
		Name:     tools.NameRead,
		ArgsJSON: `{"path":"second.go"}`,
		Result:   "READ_RESULT lines=1-1 total=1\npackage sample",
		Status:   message.ToolStatusSuccess,
	}

	m.handleToolResultEvent(event)

	if pending.ResultDone || pending.ToolID != "pending-read" {
		t.Fatalf("unrelated pending call was adopted: %#v", pending)
	}
	block, ok := m.findToolBlockByToolID(event.CallID)
	if !ok || block == pending {
		t.Fatalf("orphan result block = %#v, found=%v; want a separate call block", block, ok)
	}
	if block.Type != BlockToolCall || block.RawArgs != event.ArgsJSON || !block.ResultDone {
		t.Fatalf("orphan result block = %#v, want its own completed read call", block)
	}
}
