package ctxmgr

import (
	"errors"
	"testing"

	"github.com/keakon/chord/internal/message"
)

func TestHistoryGenerationTracksRewritesOnly(t *testing.T) {
	m := NewManager(10000, 0)
	m.Append(message.Message{Role: message.RoleUser, Content: "sample"})
	msgs, g := m.SnapshotWithGeneration()
	if g != 0 || len(msgs) != 1 {
		t.Fatal("append changed generation")
	}
	msgs[0].Content = "mutated"
	if m.Snapshot()[0].Content != "sample" {
		t.Fatal("snapshot alias")
	}
	m.DropLastMessages(0)
	if m.HistoryGeneration() != 0 {
		t.Fatal("no-op changed generation")
	}
	m.RestoreMessages(msgs)
	if m.HistoryGeneration() != 1 {
		t.Fatal("restore")
	}
	if err := m.ReplacePrefixAtomic(1, nil, func([]message.Message) ([]message.Message, error) { return nil, errors.New("sample") }); err == nil || m.HistoryGeneration() != 1 {
		t.Fatal("failed replacement changed generation")
	}
	if err := m.ReplacePrefixAtomic(1, nil, nil); err != nil || m.HistoryGeneration() != 2 {
		t.Fatal("replace")
	}
	m.DropLastMessages(1)
	if m.HistoryGeneration() != 2 {
		t.Fatal("empty drop changed generation")
	}
	m.Append(message.Message{Role: message.RoleTool, ToolCallID: "missing", Content: "sample"})
	if m.RepairOrphanToolMessagesInPlace() != 1 || m.HistoryGeneration() != 3 {
		t.Fatal("repair")
	}
	if m.RepairOrphanToolMessagesInPlace() != 0 || m.HistoryGeneration() != 3 {
		t.Fatal("no-op repair")
	}
	m.Append(message.Message{Role: message.RoleUser, Content: "sample"})
	m.DropLastMessages(1)
	if m.HistoryGeneration() != 4 {
		t.Fatal("drop")
	}
}

func TestSnapshotForRequestWithGenerationCopiesOnlyOuterSlice(t *testing.T) {
	m := NewManager(10000, 0)
	msg := message.Message{
		Role:    message.RoleAssistant,
		Content: "original",
		Parts:   []message.ContentPart{{Type: message.ContentPartText, Text: "shared"}},
		ToolCalls: []message.ToolCall{{
			ID: "call-1",
		}},
		ResponsesOutput: []message.ResponsesOutputItem{{
			Content: []message.ResponsesOutputContent{{Text: "response"}},
		}},
	}
	m.Append(msg)

	request, generation := m.SnapshotForRequestWithGeneration()
	if generation != 0 || len(request) != 1 {
		t.Fatalf("request snapshot = len %d, generation %d; want len 1, generation 0", len(request), generation)
	}
	request[0].Content = "request-only"
	request = append(request, message.Message{Role: message.RoleUser, Content: "tail"})
	if len(m.messages) != 1 || m.messages[0].Content != "original" {
		t.Fatalf("outer request snapshot changed Manager history: %+v", m.messages)
	}
	if &request[0].Parts[0] != &m.messages[0].Parts[0] || &request[0].ToolCalls[0] != &m.messages[0].ToolCalls[0] ||
		&request[0].ResponsesOutput[0].Content[0] != &m.messages[0].ResponsesOutput[0].Content[0] {
		t.Fatal("request snapshot did not retain shared nested storage")
	}

	empty := NewManager(10000, 0)
	requestEmpty, requestGeneration := empty.SnapshotForRequestWithGeneration()
	deepEmpty, deepGeneration := empty.SnapshotWithGeneration()
	if requestGeneration != deepGeneration || len(requestEmpty) != len(deepEmpty) || (requestEmpty == nil) != (deepEmpty == nil) {
		t.Fatalf("empty request snapshot = (%#v, %d), deep snapshot = (%#v, %d); want matching empty semantics", requestEmpty, requestGeneration, deepEmpty, deepGeneration)
	}

	m.RestoreMessages([]message.Message{{Role: message.RoleUser, Content: "rewritten"}})
	_, generation = m.SnapshotForRequestWithGeneration()
	if generation != 1 {
		t.Fatalf("request snapshot generation after restore = %d, want 1", generation)
	}
}
