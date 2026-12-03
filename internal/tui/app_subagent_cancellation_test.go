package tui

import (
	"strings"
	"testing"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tui/terminaltext"
)

func TestSubAgentCancellationCardLiveAndRestored(t *testing.T) {
	msg := message.Message{
		Role: message.RoleUser,
		Kind: message.KindSubAgentCancellation,
		SubAgentCancellation: &message.SubAgentCancellationMetadata{
			AgentID: "worker-1", TaskID: "task-1", Attempt: 2,
			Actor: "stopped by main agent", Reason: "stop requested", DroppedInputs: 3,
		},
	}
	nextID := 1
	restored := messagesToBlocks([]message.Message{msg}, &nextID)
	if len(restored) != 1 {
		t.Fatalf("restored block count = %d, want 1", len(restored))
	}

	model := NewModelWithSize(nil, 100, 30)
	model.focusedAgentID = "worker-1"
	event := agent.SubAgentCancellationAppendedEvent{Message: msg, MessageIndex: 0, AgentID: "worker-1"}
	_ = model.handleAgentEvent(agentEventMsg{event: event})
	_ = model.handleAgentEvent(agentEventMsg{event: event})

	var live *Block
	for _, block := range model.viewport.blocks {
		if block.Type == BlockStatus && block.StatusTitle == subAgentCancellationCardTitle {
			if live != nil {
				t.Fatal("duplicate live cancellation cards")
			}
			live = block
		}
	}
	if live == nil {
		t.Fatal("live cancellation card was not appended")
	}
	if live.StatusTitle != restored[0].StatusTitle || live.Content != restored[0].Content ||
		live.AgentID != restored[0].AgentID || live.MsgIndex != restored[0].MsgIndex {
		t.Fatalf("live card = %#v, restored card = %#v", live, restored[0])
	}
	view := terminaltext.StripANSI(strings.Join(live.Render(100, ""), "\n"))
	if !strings.Contains(view, "AGENT CANCELLED") || !strings.Contains(view, "Queued inputs discarded: 3") {
		t.Fatalf("rendered cancellation card = %q", view)
	}

	unfocused := NewModelWithSize(nil, 100, 30)
	_ = unfocused.handleAgentEvent(agentEventMsg{event: event})
	if len(unfocused.viewport.blocks) != 0 {
		t.Fatalf("unfocused transcript received cancellation card: %#v", unfocused.viewport.blocks)
	}
}

func TestSubAgentCancellationEventRefreshesSidebarSnapshot(t *testing.T) {
	backend := newInfoPanelAgent()
	backend.subAgents = []agent.SubAgentInfo{{
		InstanceID: "worker-1",
		State:      string(agent.SubAgentStateCancelled),
	}}
	model := NewModelWithSize(backend, 100, 30)
	model.refreshSidebar()
	model.cachedInfoPanelFP = "stale"
	model.cachedInfoPanelOut = "stale"

	backend.subAgents[0].CompletedBeforeClarificationCancel = true
	msg := message.Message{
		Role: message.RoleUser,
		Kind: message.KindSubAgentCancellation,
		SubAgentCancellation: &message.SubAgentCancellationMetadata{
			AgentID: "worker-1", TaskID: "task-1", Attempt: 2,
			Actor: "stopped by main agent", Reason: "stop requested",
		},
	}
	_ = model.handleAgentEvent(agentEventMsg{event: agent.SubAgentCancellationAppendedEvent{
		Message: msg, MessageIndex: 0, AgentID: "worker-1",
	}})

	entry := model.sidebar.Agents()[1]
	if !entry.CompletedBeforeClarificationCancel {
		t.Fatal("sidebar did not refresh the updated SubAgent snapshot")
	}
	if entry.Status != string(agent.SubAgentStateCancelled) {
		t.Fatalf("cached status = %q, want cancelled status preserved", entry.Status)
	}
	if got := model.sidebar.AgentsSummary(); got != "2/2" {
		t.Fatalf("summary = %q, want completed task counted", got)
	}
	if model.cachedInfoPanelFP != "" || model.cachedInfoPanelOut != "" {
		t.Fatal("sidebar refresh did not invalidate the cached info panel")
	}
	for _, block := range model.viewport.blocks {
		if block.Type == BlockStatus && block.StatusTitle == subAgentCancellationCardTitle {
			t.Fatal("unfocused cancellation event added a cancellation card")
		}
	}
}
