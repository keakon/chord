package message

import (
	"testing"
)

func TestRepairOrphanToolResults_KeepsValidChain(t *testing.T) {
	msgs := []Message{
		{Role: "user", Content: "hi"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "call_a", Name: "Read", Args: []byte(`{}`)}}},
		{Role: "tool", ToolCallID: "call_a", Content: "ok"},
	}
	out, n := RepairOrphanToolResults(msgs)
	if n != 0 {
		t.Fatalf("removed = %d, want 0", n)
	}
	if len(out) != len(msgs) {
		t.Fatalf("len = %d, want %d", len(out), len(msgs))
	}
}

func TestRepairOrphanToolResults_NoOrphanReusesInput(t *testing.T) {
	msgs := make([]Message, 3, 8)
	msgs[0] = Message{Role: RoleUser, Content: "hi"}
	msgs[1] = Message{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "call_a", Name: "Read", Args: []byte(`{}`)}}}
	msgs[2] = Message{Role: RoleTool, ToolCallID: "call_a", Content: "ok"}
	before := msgs[:cap(msgs)]
	out, n := RepairOrphanToolResults(msgs)
	if n != 0 {
		t.Fatalf("removed = %d, want 0", n)
	}
	if len(out) != len(msgs) || &out[0] != &msgs[0] {
		t.Fatalf("expected input slice reuse, got len=%d different backing array", len(out))
	}
	if &out[0] != &before[0] {
		t.Fatal("unexpected backing array")
	}
}

func TestRepairOrphanToolResults_DropsOrphanWithoutMutatingInput(t *testing.T) {
	msgs := []Message{
		{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "call_1", Name: "Read", Args: []byte(`{}`)}}},
		{Role: RoleTool, ToolCallID: "call_1", Content: "a"},
		{Role: RoleTool, ToolCallID: "call_orphan", Content: "no assistant call"},
	}
	before := append([]Message(nil), msgs...)
	out, n := RepairOrphanToolResults(msgs)
	if n != 1 || len(out) != 2 {
		t.Fatalf("removed=%d len=%d, want 1 and 2", n, len(out))
	}
	if msgs[2].ToolCallID != "call_orphan" || len(msgs) != len(before) {
		t.Fatalf("input was mutated: %+v", msgs)
	}
	for i := range before {
		if msgs[i].ToolCallID != before[i].ToolCallID || msgs[i].Content != before[i].Content {
			t.Fatalf("input[%d] changed: %+v", i, msgs[i])
		}
	}
}

func TestRepairOrphanToolResults_DropsOrphanOutput(t *testing.T) {
	msgs := []Message{
		{Role: "assistant", ToolCalls: []ToolCall{
			{ID: "call_1", Name: "Read", Args: []byte(`{}`)},
			{ID: "call_2", Name: "Grep", Args: []byte(`{}`)},
		}},
		{Role: "tool", ToolCallID: "call_1", Content: "a"},
		{Role: "tool", ToolCallID: "call_2", Content: "b"},
		{Role: "tool", ToolCallID: "call_orphan", Content: "no assistant call"},
	}
	out, n := RepairOrphanToolResults(msgs)
	if n != 1 {
		t.Fatalf("removed = %d, want 1", n)
	}
	if len(out) != 3 {
		t.Fatalf("len = %d, want 3", len(out))
	}
	if out[2].Role != "tool" || out[2].ToolCallID != "call_2" {
		t.Fatalf("last kept message = %+v", out[2])
	}
}

func TestRepairOrphanToolResults_UserBetweenAssistantAndTool(t *testing.T) {
	msgs := []Message{
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "call_x", Name: "Shell", Args: []byte(`{}`)}}},
		{Role: "user", Content: "wait"},
		{Role: "tool", ToolCallID: "call_x", Content: "done"},
	}
	out, n := RepairOrphanToolResults(msgs)
	if n != 0 || len(out) != 3 {
		t.Fatalf("n=%d len=%d want n=0 len=3", n, len(out))
	}
}

func TestRepairOrphanToolResults_NilSlice(t *testing.T) {
	out, n := RepairOrphanToolResults(nil)
	if out != nil || n != 0 {
		t.Fatalf("out=%v n=%d", out, n)
	}
}

func TestToolMessageSupportedByHistory_NearestAssistantWins(t *testing.T) {
	msgs := []Message{
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "old", Name: "Read", Args: []byte(`{}`)}}},
		{Role: "tool", ToolCallID: "old", Content: "1"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "new", Name: "Read", Args: []byte(`{}`)}}},
		{Role: "tool", ToolCallID: "new", Content: "2"},
	}
	if !toolMessageSupportedByHistory(msgs, 3) {
		t.Fatal("expected new to match")
	}
	if toolMessageSupportedByHistory(msgs, 99) {
		t.Fatal("oob should be false")
	}
}
