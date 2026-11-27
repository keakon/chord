package tui

import (
	"errors"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/tui/terminaltext"
	"github.com/keakon/chord/internal/workflow"
)

func TestWorkflowProgressRendersWithoutChangingMainActivity(t *testing.T) {
	m := NewModelWithSize(newInfoPanelAgent(), 120, 34)
	m.handleAgentEvent(agentEventMsg{event: agent.IdleEvent{}})
	_ = m.View()
	initialBlocks := len(m.viewport.blocks)
	progress := agent.WorkflowRunChangedEvent{Epoch: 1, Progress: workflow.RunProgress{
		RunID: "wf-1", Name: "review", Status: workflow.RunStatusRunning, Total: 5, Running: 4,
	}}
	m.handleAgentEvent(agentEventMsg{event: progress})
	assertStatus := func(needle string) {
		t.Helper()
		lines := strings.Split(strings.TrimRight(terminaltext.StripANSI(m.View().Content), "\n"), "\n")
		if got := lines[len(lines)-1]; !strings.Contains(got, needle) {
			t.Fatalf("status line = %q, missing %q", got, needle)
		}
	}
	assertStatus("Workflow review 0/5 done")
	welcome := terminaltext.StripANSI(m.View().Content)
	if !strings.Contains(welcome, "Workflow running. You can continue chatting.") ||
		!strings.Contains(welcome, "review · 0/5 tasks completed · 4 running") {
		t.Fatalf("empty-session welcome should show active workflow progress:\n%s", welcome)
	}
	progress.Progress.Done, progress.Progress.Running, progress.Progress.NeedsResume = 3, 0, 1
	m.handleAgentEvent(agentEventMsg{event: progress})
	assertStatus("3/5 done · resume")
	welcome = terminaltext.StripANSI(m.View().Content)
	if !strings.Contains(welcome, "review · 3/5 tasks completed · 1 need resume") {
		t.Fatalf("empty-session welcome did not refresh workflow progress:\n%s", welcome)
	}
	body := terminaltext.StripANSI(m.buildInfoPanelWorkflowsBlock(34))
	if !strings.Contains(body, "WORKFLOWS") || !strings.Contains(body, "3/5 tasks completed") {
		t.Fatalf("missing workflow details:\n%s", body)
	}
	if m.isFocusedAgentBusy() || len(m.viewport.blocks) != initialBlocks || m.activeToast != nil {
		t.Fatal("active workflow changed main request state, transcript or toast")
	}
}

func TestWorkflowProgressScopesTerminalNoticeToSession(t *testing.T) {
	m := NewModel(newInfoPanelAgent())
	done := agent.WorkflowRunChangedEvent{Epoch: 1, Progress: workflow.RunProgress{
		RunID: "wf-1", Name: "review", Status: workflow.RunStatusSucceeded, Total: 1, Done: 1,
	}}
	m.handleAgentEvent(agentEventMsg{event: done})
	if m.activeToast == nil || !strings.Contains(m.activeToast.Message, "review: succeeded") {
		t.Fatal("terminal notice missing")
	}
	m.handleAgentEvent(agentEventMsg{event: done})
	if len(m.toastQueue) != 0 {
		t.Fatal("duplicate terminal notice")
	}
	m.handleAgentEvent(agentEventMsg{event: agent.SessionRestoredEvent{PreserveComposerState: true}})
	if len(m.workflowProgress.runs) != 1 {
		t.Fatal("compaction removed current workflow progress")
	}
	m.handleAgentEvent(agentEventMsg{event: agent.SessionSwitchStartedEvent{Kind: "resume"}})
	m.handleAgentEvent(agentEventMsg{event: agent.ErrorEvent{Err: errors.New("switch failed")}})
	if len(m.workflowProgress.runs) != 1 {
		t.Fatal("failed switch removed current workflow progress")
	}
	m.handleAgentEvent(agentEventMsg{event: agent.SessionRestoredEvent{Epoch: 2}})
	m.handleAgentEvent(agentEventMsg{event: done})
	if len(m.workflowProgress.runs) != 0 {
		t.Fatal("prior session's progress resurfaced")
	}
	restored := done
	restored.Epoch, restored.Restored = 2, true
	m.handleAgentEvent(agentEventMsg{event: restored})
	if len(m.workflowProgress.runs) != 1 || len(m.toastQueue) != 0 {
		t.Fatal("restored run was not recorded silently")
	}
}
