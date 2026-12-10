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
	if s.AgentsSummary() != "1/1" || s.Visible() {
		t.Fatal("empty child list")
	}
	for _, state := range []string{
		"running", "waiting_owner", "waiting_descendant", "completed", "done",
		"failed", "error", "cancelled", "idle", "", "unexpected",
	} {
		s.agents = append(s.agents, SidebarEntry{ID: state, Status: state})
	}
	want := "3/12"
	if got := s.AgentsSummary(); got != want {
		t.Fatalf("summary=%q want=%q", got, want)
	}
	s.agents[0].Status = string(agent.SubAgentStateRunning)
	if got := s.AgentsSummary(); got != "2/12" {
		t.Fatalf("summary with running main=%q want=%q", got, "2/12")
	}
	if statusIndicator("") != "◇" {
		t.Fatal("unknown indicator")
	}
}

func TestSidebarMainStatusTracksActivity(t *testing.T) {
	for _, tc := range []struct {
		activity agent.ActivityType
		want     string
	}{
		{activity: agent.ActivityIdle, want: string(agent.SubAgentStateIdle)},
		{activity: agent.ActivityWaitingInput, want: string(agent.SubAgentStateWaitingOwner)},
		{activity: agent.ActivityExecuting, want: string(agent.SubAgentStateRunning)},
		{activity: agent.ActivityCompacting, want: string(agent.SubAgentStateRunning)},
	} {
		if got := sidebarMainStatus(tc.activity); got != tc.want {
			t.Errorf("sidebarMainStatus(%q) = %q, want %q", tc.activity, got, tc.want)
		}
	}
}

func TestSidebarRowsRenderStateAsIconOnly(t *testing.T) {
	for _, tc := range []struct {
		status string
		text   string
	}{
		{"running", "running"},
		{"waiting_owner", "awaiting owner"},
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

func TestSidebarCompletedBeforeClarificationCancelUsesDisplayStatus(t *testing.T) {
	s := NewSidebar(uitheme.Default())
	info := agent.SubAgentInfo{
		InstanceID:                         "worker",
		State:                              string(agent.SubAgentStateCancelled),
		CompletedBeforeClarificationCancel: true,
	}
	s.Update([]agent.SubAgentInfo{info}, "main", "orchestrator")

	entry := s.Agents()[1]
	if entry.Status != string(agent.SubAgentStateCancelled) {
		t.Fatalf("cached status = %q, want underlying cancelled status", entry.Status)
	}
	if got := sidebarEntryText(entry, false, 40); !strings.HasPrefix(got, "  ✓ ") {
		t.Fatalf("sidebar row = %q, want completed indicator", got)
	}
	if got := s.AgentsSummary(); got != "2/2" {
		t.Fatalf("summary = %q, want completed task counted", got)
	}

	info.CompletedBeforeClarificationCancel = false
	s.Update([]agent.SubAgentInfo{info}, "main", "orchestrator")
	entry = s.Agents()[1]
	if got := sidebarEntryText(entry, false, 40); !strings.HasPrefix(got, "  ⊘ ") {
		t.Fatalf("ordinary cancellation row = %q, want cancelled indicator", got)
	}
	if got := s.AgentsSummary(); got != "1/2" {
		t.Fatalf("summary after snapshot update = %q, want cancelled task excluded", got)
	}
}

func TestSidebarWaitingOwnerRendersSingleRow(t *testing.T) {
	s := NewSidebar(uitheme.Default())
	s.Update([]agent.SubAgentInfo{{
		InstanceID:  "worker",
		State:       string(agent.SubAgentStateWaitingOwner),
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
	for _, state := range []string{string(agent.SubAgentStateWaitingOwner), string(agent.SubAgentStateWaitingDescendant)} {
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
