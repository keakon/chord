package tui

import (
	"strings"
	"testing"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/message"
)

func TestContextNoticeEventCreatesDurableBackedCard(t *testing.T) {
	m := NewModelWithSize(nil, 120, 30)
	m.viewport.AppendBlock(&Block{ID: 1, Type: BlockUser, Content: "hello", MsgIndex: 0})

	_ = m.handleAgentEvent(agentEventMsg{event: agent.ContextNoticeEvent{
		Level:        "warning",
		Message:      "Context will be compacted at the next safe boundary.",
		MessageIndex: 3,
	}})

	var card *Block
	for _, block := range m.viewport.blocks {
		if block != nil && block.NoticeLevel != "" {
			card = block
		}
	}
	if card == nil {
		t.Fatal("expected a context notice card")
	}
	if card.Type != BlockStatus || card.StatusTitle != "COMPACT WARNING" || card.MsgIndex != 3 {
		t.Fatalf("card = %+v, want COMPACT WARNING status anchored to message 3", card)
	}
	if card.NoticeLevel != "warning" || !strings.Contains(card.Content, "next safe boundary") {
		t.Fatalf("card = %+v, want the warning level and notice text", card)
	}
}

func TestContextNoticeClearedEventRemovesOnlyNoticeCards(t *testing.T) {
	m := NewModelWithSize(nil, 120, 30)
	m.viewport.AppendBlock(&Block{ID: 1, Type: BlockUser, Content: "hello", MsgIndex: 0})
	_ = m.handleAgentEvent(agentEventMsg{event: agent.ContextNoticeEvent{
		Level:        "pressure",
		Message:      "Context is nearing the threshold.",
		MessageIndex: 1,
	}})

	_ = m.handleAgentEvent(agentEventMsg{event: agent.ContextNoticeClearedEvent{MessageIndices: []int{1}}})

	userBlocks := 0
	for _, block := range m.viewport.blocks {
		if block == nil {
			continue
		}
		if block.NoticeLevel != "" {
			t.Fatalf("context notice card survived the cleared event: %+v", block)
		}
		if block.Type == BlockUser {
			userBlocks++
		}
	}
	if userBlocks != 1 {
		t.Fatalf("user blocks = %d, want the unrelated user card kept", userBlocks)
	}
}

func TestMessagesToBlocksRestoresContextNoticeCard(t *testing.T) {
	nextID := 0
	blocks := messagesToBlocks([]message.Message{
		{Role: message.RoleUser, Content: "hello"},
		{Role: message.RoleUser, Kind: message.KindContextNotice, Content: "Compaction is imminent.", NoticeLevel: "imminent"},
	}, &nextID)

	var card *Block
	for _, block := range blocks {
		if block != nil && block.NoticeLevel != "" {
			card = block
		}
	}
	if card == nil {
		t.Fatal("expected the restored transcript to rebuild the context notice card")
	}
	if card.Type != BlockStatus || card.StatusTitle != "COMPACT IMMINENT" || card.NoticeLevel != "imminent" {
		t.Fatalf("restored card = %+v, want COMPACT IMMINENT status", card)
	}
	if card.MsgIndex != 1 {
		t.Fatalf("restored card MsgIndex = %d, want 1", card.MsgIndex)
	}
	if card.Content != "Compaction is imminent." {
		t.Fatalf("restored card content = %q", card.Content)
	}
}

func TestMessagesToBlocksStripsContextNoticeReminderWrapper(t *testing.T) {
	nextID := 0
	const bare = "Compaction is imminent."
	blocks := messagesToBlocks([]message.Message{
		{Role: message.RoleUser, Kind: message.KindContextNotice, Content: "<system-reminder>\n" + bare + "\n</system-reminder>", NoticeLevel: "imminent"},
	}, &nextID)

	if len(blocks) != 1 {
		t.Fatalf("len(blocks) = %d, want 1", len(blocks))
	}
	card := blocks[0]
	if card.Type != BlockStatus || card.StatusTitle != "COMPACT IMMINENT" {
		t.Fatalf("restored card = %+v, want COMPACT IMMINENT status", card)
	}
	if card.Content != bare {
		t.Fatalf("restored card content = %q, want the bare notice text %q", card.Content, bare)
	}

	// The live card carries the bare text; restore must match it exactly.
	m := NewModelWithSize(nil, 120, 30)
	_ = m.handleAgentEvent(agentEventMsg{event: agent.ContextNoticeEvent{Level: "imminent", Message: bare, MessageIndex: 1}})
	var live *Block
	for _, block := range m.viewport.blocks {
		if block != nil && block.NoticeLevel != "" {
			live = block
		}
	}
	if live == nil {
		t.Fatal("expected a live context notice card")
	}
	if live.Content != card.Content {
		t.Fatalf("live card content = %q, restored card content = %q, want them equal", live.Content, card.Content)
	}
}

func TestContextNoticePartialWithdrawalKeepsSurvivorPosition(t *testing.T) {
	m := NewModelWithSize(nil, 120, 30)
	lower := &Block{ID: 1, Type: BlockStatus, NoticeLevel: "pressure", MsgIndex: 1}
	upper := &Block{ID: 3, Type: BlockStatus, NoticeLevel: "warning", MsgIndex: 3}
	tail := &Block{ID: 4, Type: BlockUser, Content: "continue", MsgIndex: 4}
	m.viewport.AppendBlock(lower)
	m.viewport.AppendBlock(&Block{ID: 2, Type: BlockAssistant, Content: "working", MsgIndex: 2})
	m.viewport.AppendBlock(upper)
	m.viewport.AppendBlock(tail)
	m.removeContextNoticeBlocks([]int{1})
	if len(m.viewport.blocks) != 3 || m.viewport.blocks[1] != upper || m.viewport.blocks[2] != tail {
		t.Fatal("surviving notice moved out of its transcript position")
	}
	if upper.MsgIndex != 2 {
		t.Fatalf("survivor message index=%d, want 2", upper.MsgIndex)
	}
	m.removeContextNoticeBlocks([]int{2})
	for _, block := range m.viewport.blocks {
		if block.NoticeLevel != "" {
			t.Fatal("second withdrawal must use the shifted index")
		}
	}
}

func TestContextNoticeEventAttributesSubAgentCard(t *testing.T) {
	m := NewModelWithSize(nil, 120, 30)
	m.focusedAgentID = "worker-1"
	m.viewport.AppendBlock(&Block{ID: 1, Type: BlockUser, Content: "hello", MsgIndex: 0})

	_ = m.handleAgentEvent(agentEventMsg{event: agent.ContextNoticeEvent{
		Level:        "imminent",
		Message:      "Compaction is imminent.",
		MessageIndex: 2,
		AgentID:      "worker-1",
	}})

	var card *Block
	for _, block := range m.viewport.blocks {
		if block != nil && block.NoticeLevel != "" {
			card = block
		}
	}
	if card == nil {
		t.Fatal("expected a context notice card")
	}
	if card.AgentID != "worker-1" {
		t.Fatalf("card agent = %q, want the emitting SubAgent", card.AgentID)
	}
}

func TestContextNoticeEventDoesNotDuplicateRestoredCardOrShowUnfocusedAgent(t *testing.T) {
	const agentID = "worker-1"
	const noticeText = "Compaction is imminent."
	fa := &focusedMessagesAgent{messagesByFocus: map[string][]message.Message{
		"": {{Role: message.RoleUser, Content: "main"}},
		agentID: {
			{Role: message.RoleUser, Content: "task"},
			{Role: message.RoleUser, Kind: message.KindContextNotice, Content: noticeText, NoticeLevel: "imminent"},
		},
	}}
	m := NewModelWithSize(fa, 120, 30)
	event := agent.ContextNoticeEvent{
		Level:        "imminent",
		Message:      noticeText,
		MessageIndex: 1,
		AgentID:      agentID,
	}

	_ = m.handleAgentEvent(agentEventMsg{event: event})
	for _, block := range m.viewport.blocks {
		if block != nil && block.NoticeLevel != "" && block.AgentID == agentID {
			t.Fatalf("unfocused agent notice appeared in the main view: %+v", block)
		}
	}

	m.setFocusedAgent(agentID)
	_ = m.handleAgentEvent(agentEventMsg{event: event})
	_ = m.handleAgentEvent(agentEventMsg{event: event})

	var notices int
	for _, block := range m.viewport.blocks {
		if block != nil && block.NoticeLevel != "" && block.AgentID == agentID && block.MsgIndex == event.MessageIndex {
			notices++
		}
	}
	if notices != 1 {
		t.Fatalf("focused transcript contains %d copies of the notice, want 1", notices)
	}
}

func TestAgentTranscriptRebuiltEventRebuildsFocusedSubAgentView(t *testing.T) {
	fa := &focusedMessagesAgent{messagesByFocus: map[string][]message.Message{
		"worker-1": {
			{Role: message.RoleUser, Content: "task"},
			{Role: message.RoleUser, Kind: message.KindContextNotice, Content: "Compaction is imminent.", NoticeLevel: "imminent"},
		},
		"": {{Role: message.RoleUser, Content: "main"}},
	}}
	m := NewModelWithSize(fa, 120, 30)
	m.setFocusedAgent("worker-1")
	m.viewport.AppendBlock(&Block{ID: 999, Type: BlockUser, Content: "stale pre-rewrite block", MsgIndex: 42, AgentID: "worker-1"})

	_ = m.handleAgentEvent(agentEventMsg{event: agent.AgentTranscriptRebuiltEvent{AgentID: "worker-1"}})

	var notice *Block
	stale := false
	for _, block := range m.viewport.blocks {
		if block == nil {
			continue
		}
		if block.ID == 999 {
			stale = true
		}
		if block.NoticeLevel != "" {
			notice = block
		}
	}
	if stale {
		t.Fatal("stale pre-rewrite block survived the rebuild")
	}
	if notice == nil {
		t.Fatal("rebuilt view must carry the restored notice card")
	}
	if notice.MsgIndex != 1 || notice.AgentID != "worker-1" {
		t.Fatalf("rebuilt notice = index:%d agent:%q, want index 1 attributed to worker-1", notice.MsgIndex, notice.AgentID)
	}

	// An event for another agent leaves this view untouched.
	countBefore := len(m.viewport.blocks)
	_ = m.handleAgentEvent(agentEventMsg{event: agent.AgentTranscriptRebuiltEvent{AgentID: "worker-2"}})
	if len(m.viewport.blocks) != countBefore {
		t.Fatal("a rebuild for another agent must not touch the focused view")
	}
}

func TestAgentTranscriptRebuiltEventShowsSubAgentCheckpointFirst(t *testing.T) {
	fa := &focusedMessagesAgent{messagesByFocus: map[string][]message.Message{
		"worker-1": {
			{Role: message.RoleUser, IsCompactionSummary: true, CompactionSummaryMode: message.CompactionSummaryModeModelDriven, Content: "[system] SubAgent context checkpoint"},
			{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: "call-shell", Name: "shell"}}},
			{Role: message.RoleTool, ToolCallID: "call-shell", Content: "done", ToolStatus: message.ToolStatusSuccess},
		},
		"": {{Role: message.RoleUser, Content: "main"}},
	}}
	m := NewModelWithSize(fa, 120, 30)
	m.setFocusedAgent("worker-1")
	_ = m.handleAgentEvent(agentEventMsg{event: agent.AgentTranscriptRebuiltEvent{AgentID: "worker-1"}})

	blocks := m.viewport.visibleBlocks()
	if len(blocks) < 2 || blocks[0].Type != BlockCompactionSummary {
		t.Fatalf("rebuilt SubAgent view starts with %#v, want checkpoint before follow-up work", blocks)
	}
	if blocks[1].Type != BlockToolCall || blocks[1].ToolID != "call-shell" || !blocks[1].ResultDone {
		t.Fatalf("message after checkpoint = %#v, want completed follow-up tool call", blocks[1])
	}
}
