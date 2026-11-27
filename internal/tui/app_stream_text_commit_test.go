package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/agent"
)

func TestStreamTextCommitReplacesLiveCardText(t *testing.T) {
	m := NewModelWithSize(nil, 80, 24)
	m.handleStreamingAgentEvent(agent.StreamTextEvent{Text: "damaged ", TurnID: 1, RequestSeq: 1})
	m.handleStreamingAgentEvent(agent.StreamTextEvent{Text: "\ufffd tail", TurnID: 1, RequestSeq: 1})
	m.currentAssistantBlock.syncStreamingContent()
	m.currentAssistantBlock.Render(80, "")
	handled, _ := m.handleStreamingAgentEvent(agent.StreamTextCommitEvent{Text: "clean terminal text", TurnID: 1, RequestSeq: 1})
	if !handled {
		t.Fatal("StreamTextCommitEvent must be handled")
	}
	block := m.currentAssistantBlock
	if block == nil {
		t.Fatal("streaming assistant block missing")
	}
	if block.Content != "clean terminal text" {
		t.Fatalf("card content = %q, want the committed terminal text", block.Content)
	}
	if block.streamContentBuilder != nil {
		t.Fatal("commit must clear the stream content builder so later deltas cannot resurrect damaged text")
	}
	rendered := strings.Join(block.Render(80, ""), "\n")
	if !strings.Contains(rendered, "clean terminal text") || strings.Contains(rendered, "damaged") {
		t.Fatalf("cached rendering did not adopt terminal text: %q", rendered)
	}
	if !block.Streaming {
		t.Fatal("commit must not settle the card; the segment end still owns settling")
	}
}

func TestStreamTextCommitEmptyTextRemovesCard(t *testing.T) {
	m := NewModelWithSize(nil, 80, 24)
	m.handleStreamingAgentEvent(agent.StreamTextEvent{Text: "streamed", TurnID: 1, RequestSeq: 1})
	m.handleStreamingAgentEvent(agent.StreamTextCommitEvent{TurnID: 1, RequestSeq: 1})
	if m.currentAssistantBlock != nil || len(m.viewport.blocks) != 0 {
		t.Fatal("empty confirmation must remove streamed card")
	}
	// A duplicate empty commit must not reopen a blank card.
	m.handleStreamingAgentEvent(agent.StreamTextCommitEvent{TurnID: 1, RequestSeq: 1})
	if len(m.viewport.blocks) != 0 {
		t.Fatal("duplicate empty commit created a card")
	}
}

func TestStreamTextCommitWithoutDeltaCreatesCard(t *testing.T) {
	m := NewModelWithSize(nil, 80, 24)
	evt := agent.StreamTextCommitEvent{Text: "terminal text", TurnID: 1, RequestSeq: 1}
	m.handleAgentEvent(agentEventMsg{event: evt})
	m.handleAgentEvent(agentEventMsg{event: evt})
	m.handleAgentEvent(agentEventMsg{event: agent.StreamSegmentEndedEvent{TurnID: 1, RequestSeq: 1}})
	if len(m.viewport.blocks) != 1 || m.viewport.blocks[0].Content != evt.Text || m.viewport.blocks[0].Streaming {
		t.Fatal("terminal-only response must produce one settled card")
	}
}

func TestStreamTextCommitFindsSettledSegmentCard(t *testing.T) {
	m := NewModelWithSize(nil, 80, 24)
	m.handleStreamingAgentEvent(agent.StreamTextEvent{Text: "damaged \ufffd", TurnID: 1, RequestSeq: 1})
	m.handleStreamingAgentEvent(agent.StreamSegmentEndedEvent{TurnID: 1, RequestSeq: 1})
	if m.currentAssistantBlock != nil {
		t.Fatal("segment end must settle the live card")
	}
	// The producer emits the commit after the final delta but a reordered
	// delivery may land it after the segment end: it must still find and fix
	// the settled card instead of opening a second one.
	handled, _ := m.handleStreamingAgentEvent(agent.StreamTextCommitEvent{Text: "clean text", TurnID: 1, RequestSeq: 1})
	if !handled {
		t.Fatal("late commit must be handled")
	}
	found := false
	for _, b := range m.viewport.blocks {
		if b != nil && b.Type == BlockAssistant && b.StreamTurnID == 1 && b.StreamRequestSeq == 1 {
			found = true
			if b.Content != "clean text" {
				t.Fatalf("settled card content = %q, want committed text", b.Content)
			}
		}
	}
	if !found {
		t.Fatal("late commit must locate the settled segment card")
	}
}

func TestStreamTextCommitOlderSegmentDoesNotTouchNewerCard(t *testing.T) {
	m := NewModelWithSize(nil, 80, 24)
	m.handleStreamingAgentEvent(agent.StreamTextEvent{Text: "older segment", TurnID: 1, RequestSeq: 1})
	m.handleStreamingAgentEvent(agent.StreamSegmentEndedEvent{TurnID: 1, RequestSeq: 1})
	m.handleStreamingAgentEvent(agent.StreamTextEvent{Text: "newer segment streaming", TurnID: 1, RequestSeq: 2})
	handled, _ := m.handleStreamingAgentEvent(agent.StreamTextCommitEvent{Text: "older final", TurnID: 1, RequestSeq: 1})
	if !handled {
		t.Fatal("older-segment commit must be handled")
	}
	if m.currentAssistantBlock == nil || m.currentAssistantBlock.Content != "newer segment streaming" {
		content := "<nil>"
		if m.currentAssistantBlock != nil {
			content = m.currentAssistantBlock.Content
		}
		t.Fatalf("live card content = %q, want the newer segment untouched", content)
	}
	// The older segment's settled card still gets its replacement.
	for _, b := range m.viewport.blocks {
		if b != nil && b.Type == BlockAssistant && b.StreamRequestSeq == 1 {
			if b.Content != "older final" {
				t.Fatalf("older card content = %q, want its committed text", b.Content)
			}
		}
	}
}

func TestStreamTextCommitMissingStaleCardDoesNotReopen(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*Model)
	}{
		{"settled", func(m *Model) { m.handleStreamingAgentEvent(agent.StreamSegmentEndedEvent{TurnID: 1, RequestSeq: 1}) }},
		{"newer assistant", func(m *Model) {
			m.handleStreamingAgentEvent(agent.StreamTextEvent{Text: "new", TurnID: 1, RequestSeq: 2})
		}},
		{"newer thinking", func(m *Model) {
			m.handleStreamingAgentEvent(agent.StreamThinkingDeltaEvent{Text: "new", TurnID: 1, RequestSeq: 2})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewModelWithSize(nil, 80, 24)
			tc.setup(&m)
			before := len(m.viewport.blocks)
			m.handleStreamingAgentEvent(agent.StreamTextCommitEvent{Text: "old", TurnID: 1, RequestSeq: 1})
			if len(m.viewport.blocks) != before {
				t.Fatal("stale commit opened a card")
			}
		})
	}
}

func TestStreamTextCommitReplacesSpilledCard(t *testing.T) {
	m := NewModelWithSize(nil, 80, 24)
	store, err := newViewportSpillStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	m.viewport.spill = store
	m.handleStreamingAgentEvent(agent.StreamTextEvent{Text: "damaged text", TurnID: 1, RequestSeq: 1})
	b := m.currentAssistantBlock
	m.handleStreamingAgentEvent(agent.StreamSegmentEndedEvent{TurnID: 1, RequestSeq: 1})
	if !m.viewport.spillBlock(b) {
		t.Fatal("spill failed")
	}
	m.handleStreamingAgentEvent(agent.StreamTextCommitEvent{Text: "clean text", TurnID: 1, RequestSeq: 1})
	if err := b.ensureMaterialized(); err != nil {
		t.Fatal(err)
	}
	if b.Content != "clean text" {
		t.Fatalf("after reload: %q", b.Content)
	}
	// Re-eviction must serialize corrected content, not reuse the old snapshot.
	if !m.viewport.spillBlock(b) {
		t.Fatal("second spill failed")
	}
	if err := b.ensureMaterialized(); err != nil {
		t.Fatal(err)
	}
	if b.Content != "clean text" {
		t.Fatalf("after second reload: %q", b.Content)
	}
}

func TestStreamTextCommitUnchangedPreservesRenderCache(t *testing.T) {
	m := NewModelWithSize(nil, 80, 24)
	m.handleStreamingAgentEvent(agent.StreamTextEvent{Text: "confirmed text", TurnID: 1, RequestSeq: 1})
	b := m.currentAssistantBlock
	b.syncStreamingContent()
	b.lineCache = []string{"cached line"}
	m.handleStreamingAgentEvent(agent.StreamTextCommitEvent{Text: "confirmed text", TurnID: 1, RequestSeq: 1})
	if b.streamContentBuilder != nil || len(b.lineCache) != 1 {
		t.Fatal("unchanged confirmation invalidated rendering or retained builder")
	}
}

func TestStreamTextCommitLateEmptyRemovesSettledCard(t *testing.T) {
	m := NewModelWithSize(nil, 80, 24)
	m.handleStreamingAgentEvent(agent.StreamTextEvent{Text: "draft", TurnID: 1, RequestSeq: 1})
	m.handleStreamingAgentEvent(agent.StreamSegmentEndedEvent{TurnID: 1, RequestSeq: 1})
	m.handleStreamingAgentEvent(agent.StreamTextCommitEvent{TurnID: 1, RequestSeq: 1})
	if len(m.viewport.blocks) != 0 {
		t.Fatal("late empty confirmation retained the settled card")
	}
}

func TestStreamTextCommitMalformedRetryRetractionIsRequestScoped(t *testing.T) {
	for _, agentID := range []string{"", "sub-1"} {
		for _, tc := range []struct {
			name             string
			endBeforeRetract bool
		}{
			{name: "retract before late end"},
			{name: "retract after end", endBeforeRetract: true},
		} {
			t.Run(agentID+"/"+tc.name, func(t *testing.T) {
				m := NewModelWithSize(nil, 80, 24)
				m.focusedAgentID = "focused-agent"
				m.handleStreamingAgentEvent(agent.StreamTextEvent{
					AgentID: "focused-agent", Text: "focused reply", TurnID: 9, RequestSeq: 1,
				})

				m.handleStreamingAgentEvent(agent.StreamTextEvent{
					AgentID: agentID, Text: "previous valid reply", TurnID: 1, RequestSeq: 1,
				})
				m.handleStreamingAgentEvent(agent.StreamTextCommitEvent{
					AgentID: agentID, Text: "previous valid reply", TurnID: 1, RequestSeq: 1,
				})
				m.handleStreamingAgentEvent(agent.StreamSegmentEndedEvent{
					AgentID: agentID, TurnID: 1, RequestSeq: 1,
				})

				// The malformed attempt's body can arrive in multiple deltas, but
				// they belong to one request-scoped assistant card.
				m.handleStreamingAgentEvent(agent.StreamTextEvent{
					AgentID: agentID, Text: "discarded ", TurnID: 1, RequestSeq: 2,
				})
				m.handleStreamingAgentEvent(agent.StreamTextEvent{
					AgentID: agentID, Text: "body", TurnID: 1, RequestSeq: 2,
				})
				m.handleStreamingAgentEvent(agent.StreamTextCommitEvent{
					AgentID: agentID, Text: "discarded body", TurnID: 1, RequestSeq: 2,
				})

				retract := func() {
					m.handleStreamingAgentEvent(agent.StreamTextCommitEvent{
						AgentID: agentID, TurnID: 1, RequestSeq: 2,
					})
				}
				end := func() {
					m.handleStreamingAgentEvent(agent.StreamSegmentEndedEvent{
						AgentID: agentID, TurnID: 1, RequestSeq: 2,
					})
				}
				retry := func() {
					m.handleStreamingAgentEvent(agent.StreamTextEvent{
						AgentID: agentID, Text: "normal retry output", TurnID: 1, RequestSeq: 3,
					})
				}
				if tc.endBeforeRetract {
					end()
					retry()
					retract()
				} else {
					retract()
					retry()
					// Some handlers can consume the queued result before its
					// producer's deferred segment-end event is delivered.
					end()
				}

				var sawPrevious, sawRetry, sawFocused bool
				for _, block := range m.viewport.blocks {
					if block == nil || block.Type != BlockAssistant {
						continue
					}
					switch {
					case block.AgentID == agentID && block.StreamTurnID == 1 && block.StreamRequestSeq == 1:
						sawPrevious = true
						if block.Content != "previous valid reply" {
							t.Fatalf("previous reply content = %q, want it unchanged", block.Content)
						}
					case block.AgentID == agentID && block.StreamTurnID == 1 && block.StreamRequestSeq == 2:
						t.Fatalf("discarded request card remains: %+v", block)
					case block.AgentID == agentID && block.StreamTurnID == 1 && block.StreamRequestSeq == 3:
						sawRetry = true
						if block.streamAccumulatedContent() != "normal retry output" {
							t.Fatalf("retry content = %q, want its own output", block.streamAccumulatedContent())
						}
					case block.AgentID == "focused-agent" && block.StreamTurnID == 9 && block.StreamRequestSeq == 1:
						sawFocused = true
						if block.streamAccumulatedContent() != "focused reply" {
							t.Fatalf("focused content = %q, want it unchanged", block.streamAccumulatedContent())
						}
					}
				}
				if !sawPrevious || !sawRetry || !sawFocused {
					t.Fatalf("visible cards: previous=%v retry=%v focused=%v", sawPrevious, sawRetry, sawFocused)
				}
			})
		}
	}
}

// Empty tool replies must not scan a growing conversation. Setup is outside
// timing; each iteration confirms a response with no assistant card.
func BenchmarkStreamTextCommitToolOnly(b *testing.B) {
	for _, size := range []int{10, 10000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			m := NewModelWithSize(nil, 80, 24)
			for i := range size {
				m.viewport.blocks = append(m.viewport.blocks, &Block{ID: i, Type: BlockAssistant})
			}
			evt := agent.StreamTextCommitEvent{TurnID: 1, RequestSeq: 1}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				m.commitStreamText(evt)
			}
		})
	}
}
