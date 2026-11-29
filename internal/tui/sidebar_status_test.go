package tui

import (
	"strings"
	"testing"

	"github.com/keakon/lipgloss/v2"

	"github.com/keakon/chord/internal/agent"
	uitheme "github.com/keakon/chord/internal/tui/theme"
)

func TestSidebarStatusCategories(t *testing.T) {
	s := NewSidebar(uitheme.Default())
	s.Update(nil, "main", "orchestrator")
	if s.AgentsSummary() != "0 agents" || s.Visible() {
		t.Fatal("empty child list")
	}
	for _, state := range []string{
		"running", "waiting_main", "waiting_descendant", "completed", "done",
		"failed", "error", "cancelled", "idle", "", "unexpected",
	} {
		s.agents = append(s.agents, SidebarEntry{ID: state, Status: state})
	}
	want := "11"
	if got := s.AgentsSummary(); got != want {
		t.Fatalf("summary=%q want=%q", got, want)
	}
	if statusIndicator("") != "◇" {
		t.Fatal("unknown indicator")
	}
}

func TestSidebarRowsRenderStateAsIconOnly(t *testing.T) {
	for _, tc := range []struct {
		status string
		text   string
	}{
		{"running", "running"},
		{"waiting_main", "awaiting owner"},
		{"waiting_descendant", "awaiting child"},
		{"completed", "delivered"},
		{"failed", "failed"},
		{"cancelled", "cancelled"},
		{"idle", "idle"},
		{"", "unknown"},
	} {
		line := sidebarEntryText(SidebarEntry{ID: "worker", TaskDesc: "ship tests", Status: tc.status}, false, 60)
		if !strings.HasPrefix(line, "  "+statusIndicator(tc.status)+" ship tests") {
			t.Fatalf("status %q row = %q, want icon and name", tc.status, line)
		}
		if strings.Contains(line, tc.text) {
			t.Fatalf("status %q row = %q, want no status text", tc.status, line)
		}
	}
}

func TestSidebarSnapshotOverridesStatusCache(t *testing.T) {
	s := NewSidebar(uitheme.Default())
	for _, state := range []string{"running", "completed"} {
		s.Update([]agent.SubAgentInfo{{InstanceID: "worker", State: state}}, "main", "orchestrator")
		s.UpdateStatus("worker", subAgentStatusError)
		s.Update([]agent.SubAgentInfo{{InstanceID: "worker", State: state}}, "main", "orchestrator")
		if got, _ := s.FindStatus("worker"); got != state {
			t.Fatalf("status=%q", got)
		}
	}
	s.UpdateStatus("worker", subAgentStatusError)
	s.Update([]agent.SubAgentInfo{{InstanceID: "worker"}}, "main", "orchestrator")
	if got, _ := s.FindStatus("worker"); got != subAgentStatusError {
		t.Fatalf("empty snapshot status=%q", got)
	}
}

func TestSidebarWaitingMainRendersSingleRow(t *testing.T) {
	s := NewSidebar(uitheme.Default())
	s.Update([]agent.SubAgentInfo{{
		InstanceID:  "worker",
		State:       string(agent.SubAgentStateWaitingMain),
		TaskDesc:    "Migration",
		LastSummary: "Choose null handling",
	}}, "worker", "orchestrator")
	lines := s.buildInfoPanelRenderedLines(40)
	if len(lines) != 2 || lines[0].AgentID != "main" || lines[1].AgentID != "worker" {
		t.Fatalf("rows=%+v", lines)
	}
	if got := len(s.buildLines(40)); got != 2 {
		t.Fatalf("buildLines count=%d, want 2", got)
	}
	if strings.Join(s.AgentIDs(), ",") != "main,worker" {
		t.Fatalf("focus order=%v", s.AgentIDs())
	}
}

func TestSidebarDefaultPanelPreservesNestedNames(t *testing.T) {
	rowWidth := rightPanelWidth - 2 - 2
	for _, state := range []string{string(agent.SubAgentStateWaitingMain), string(agent.SubAgentStateWaitingDescendant)} {
		for _, depth := range []int{1, 2, 3} {
			entry := SidebarEntry{ID: "worker", TaskDesc: "Implement API", Status: state, TreeDepth: depth}
			line := sidebarEntryText(entry, false, rowWidth)
			if lipgloss.Width(line) > rowWidth {
				t.Fatalf("state=%s depth=%d exceeds row width: %q", state, depth, line)
			}
			prefix := sidebarIndicator(state, false) + " " + sidebarTreePrefix(entry)
			name := strings.TrimPrefix(line, prefix)
			if lipgloss.Width(name) < 4 {
				t.Fatalf("state=%s depth=%d lost task name: %q", state, depth, line)
			}
			if depth > 1 && !strings.Contains(line, entry.TaskDesc) {
				t.Fatalf("state=%s depth=%d should retain the nested task name: %q", state, depth, line)
			}
		}
	}
}

func TestSidebarAgentListOmitsTokenUsage(t *testing.T) {
	s := NewSidebar(uitheme.Default())
	s.Update([]agent.SubAgentInfo{{
		InstanceID: "worker", State: "running", TaskDesc: "Migration",
	}}, "worker", "orchestrator")
	lines := s.buildInfoPanelRenderedLines(40)
	if len(lines) != 2 || lines[0].AgentID != "main" || lines[1].AgentID != "worker" {
		t.Fatalf("rows=%+v", lines)
	}
}
