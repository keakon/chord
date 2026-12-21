package tui

import (
	"errors"
	"strings"
	"testing"

	tea "github.com/keakon/bubbletea/v2"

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
	assertWorkflowStatusHidden := func() {
		t.Helper()
		lines := strings.Split(strings.TrimRight(terminaltext.StripANSI(m.View().Content), "\n"), "\n")
		if got := lines[len(lines)-1]; strings.Contains(got, "Workflow") || strings.Contains(got, "nodes finished") {
			t.Fatalf("workflow progress should not occupy the status line: %q", got)
		}
	}
	assertWorkflowStatusHidden()
	panel := func() string { return terminaltext.StripANSI(m.renderInfoPanel(80, 80)) }
	if text := panel(); strings.Contains(text, "WORKFLOWS") || strings.Contains(text, "review") {
		t.Fatalf("running workflow in sidebar:\n%s", text)
	}
	welcome := terminaltext.StripANSI(m.View().Content)
	if !strings.Contains(welcome, "Workflow running. You can continue chatting.") ||
		!strings.Contains(welcome, "review · 0/5 nodes finished · 4 running") {
		t.Fatalf("empty-session welcome should show active workflow progress:\n%s", welcome)
	}
	progress.Progress.Done, progress.Progress.Running, progress.Progress.NeedsResume = 3, 0, 1
	progress.Progress.Nodes = []workflow.NodeProgress{
		{ID: "inspect", Status: workflow.NodeStatusNeedsResume},
		{ID: "combine", Status: workflow.NodeStatusPending, WaitingFor: []string{"inspect"}},
	}
	m.handleAgentEvent(agentEventMsg{event: progress})
	assertWorkflowStatusHidden()
	welcome = terminaltext.StripANSI(m.View().Content)
	if !strings.Contains(welcome, "review · 3/5 nodes finished · 1 need resume") {
		t.Fatalf("empty-session welcome did not refresh workflow progress:\n%s", welcome)
	}
	if text := panel(); !strings.Contains(text, "resume needed: 1") || strings.Contains(text, "WORKFLOWS") {
		t.Fatalf("sidebar should only show resume notice:\n%s", text)
	}
	m.openStatusPanel()
	for _, want := range []string{"WORKFLOWS · 1", "3/5", "inspect · needs resume", "combine · pending · waiting for inspect"} {
		if text := panel(); !strings.Contains(text, want) {
			t.Fatalf("missing %q in workflow details:\n%s", want, text)
		}
	}
	m.closeStatusPanel()
	progress.Progress.NeedsResume, progress.Progress.Running = 0, 1
	m.handleAgentEvent(agentEventMsg{event: progress})
	if text := panel(); strings.Contains(text, "resume needed") || strings.Contains(text, "WORKFLOWS") {
		t.Fatalf("resumed workflow still in sidebar:\n%s", text)
	}
	if m.isFocusedAgentBusy() || len(m.viewport.blocks) != initialBlocks || m.activeToast != nil {
		t.Fatal("active workflow changed main request state, transcript or toast")
	}
}

func TestWorkflowProgressScopesTerminalNoticeToSession(t *testing.T) {
	m := NewModel(newInfoPanelAgent())
	m.handleAgentEvent(agentEventMsg{event: agent.WorkflowRunChangedEvent{Epoch: 1, Progress: workflow.RunProgress{
		RunID: "wf-1", Name: "review", Status: workflow.RunStatusRunning, Total: 1, NeedsResume: 1,
	}}})
	done := agent.WorkflowRunChangedEvent{Epoch: 1, Progress: workflow.RunProgress{
		RunID: "wf-1", Name: "review", Status: workflow.RunStatusSucceeded, Total: 1, Done: 1,
	}}
	m.handleAgentEvent(agentEventMsg{event: done})
	if m.workflowProgress.needsResume != 0 || len(m.renderWelcomeWorkflowLines(80)) != 0 {
		t.Fatal("terminal workflow still appears in active progress")
	}
	if m.activeToast == nil || !strings.Contains(m.activeToast.Message, "review: succeeded") {
		t.Fatal("terminal notice missing")
	}
	m.openStatusPanel()
	if text := terminaltext.StripANSI(m.renderInfoPanel(60, 80)); !strings.Contains(text, "✓ review") || !strings.Contains(text, "1/1") {
		t.Fatalf("completed workflow missing from status:\n%s", text)
	}
	m.closeStatusPanel()
	if text := terminaltext.StripANSI(m.renderInfoPanel(60, 80)); strings.Contains(text, "WORKFLOWS") || strings.Contains(text, "✓ review") {
		t.Fatalf("completed workflow still in sidebar:\n%s", text)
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

func TestStatusPanelRerunKeyStartsPickerAfterClosing(t *testing.T) {
	a := &workflowTestAgent{}
	m := NewModelWithSize(a, 120, 34)
	m.syncWorkflowCompletionCapability()
	m.mode = ModeNormal
	m.openStatusPanel()
	cmd := m.handleStatusPanelKey(tea.KeyPressMsg(tea.Key{Code: 'r', Text: "r"}))
	if m.mode == ModeStatus {
		t.Fatal("status panel stayed open over the rerun picker")
	}
	if cmd == nil {
		t.Fatal("r did not start a rerun")
	}
	var notices []workflowNotice
	var collect func(tea.Cmd)
	collect = func(c tea.Cmd) {
		switch msg := c().(type) {
		case tea.BatchMsg:
			for _, inner := range msg {
				if inner != nil {
					collect(inner)
				}
			}
		case workflowNotice:
			notices = append(notices, msg)
		}
	}
	collect(cmd)
	if a.reruns != 1 || len(notices) != 1 || !strings.Contains(notices[0].text, "wf-2") {
		t.Fatalf("reruns=%d notices=%+v", a.reruns, notices)
	}

	a.disabled = true
	m.syncWorkflowCompletionCapability()
	m.openStatusPanel()
	m.handleStatusPanelKey(tea.KeyPressMsg(tea.Key{Code: 'r', Text: "r"}))
	if a.reruns != 1 || m.mode != ModeStatus {
		t.Fatalf("r with workflows unavailable: reruns=%d mode=%v", a.reruns, m.mode)
	}
}
