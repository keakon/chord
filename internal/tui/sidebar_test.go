package tui

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/tui/terminaltext"
	uitheme "github.com/keakon/chord/internal/tui/theme"
)

func TestSidebarAddFileEditUsesExplicitStats(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	sidebar.Update(nil, "main", "builder")

	sidebar.AddFileEdit("", "/tmp/main.go", 2, 1)

	if got := len(sidebar.agents); got != 1 {
		t.Fatalf("sidebar entries = %d, want 1", got)
	}
	edits := sidebar.agents[0].EditedFiles
	if got := len(edits); got != 1 {
		t.Fatalf("edited files = %d, want 1", got)
	}
	if edits[0].Path != "/tmp/main.go" {
		t.Fatalf("path = %q, want /tmp/main.go", edits[0].Path)
	}
	if edits[0].Added != 2 || edits[0].Removed != 1 {
		t.Fatalf("diff stats = +%d -%d, want +2 -1", edits[0].Added, edits[0].Removed)
	}
}

func TestSidebarUpdateIgnoresIncompleteSubAgent(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	sidebar.Update([]agent.SubAgentInfo{{InstanceID: "", TaskID: "task-1", TaskDesc: "pending"}, {InstanceID: "agent-1", TaskID: "task-2", TaskDesc: "complete"}}, "main", "builder")
	if len(sidebar.agents) != 2 || sidebar.agents[1].ID != "agent-1" {
		t.Fatalf("sidebar agents = %+v, want only main and complete SubAgent", sidebar.agents)
	}
}

func TestSidebarAddFileDeleteMarksDeletedWithoutFakeLineCount(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	sidebar.Update(nil, "main", "builder")

	sidebar.AddFileDelete("main", "/tmp/obsolete.go")

	edits := sidebar.agents[0].EditedFiles
	if len(edits) != 1 {
		t.Fatalf("changed files = %d, want 1", len(edits))
	}
	if !edits[0].Deleted {
		t.Fatalf("deleted flag = false, want true: %+v", edits[0])
	}
	if edits[0].Added != 0 || edits[0].Removed != 0 {
		t.Fatalf("deleted file diff stats = +%d -%d, want +0 -0", edits[0].Added, edits[0].Removed)
	}
}

func TestSidebarAddFileEditAfterDeleteClearsDeletedState(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	sidebar.Update(nil, "main", "builder")

	sidebar.AddFileDelete("main", "/tmp/obsolete.go")
	sidebar.AddFileEdit("main", "/tmp/obsolete.go", 3, 0)

	edits := sidebar.agents[0].EditedFiles
	if len(edits) != 1 {
		t.Fatalf("changed files = %d, want 1", len(edits))
	}
	if edits[0].Deleted {
		t.Fatalf("deleted flag should clear after later edit: %+v", edits[0])
	}
	if edits[0].Added != 3 || edits[0].Removed != 0 {
		t.Fatalf("diff stats = +%d -%d, want +3 -0", edits[0].Added, edits[0].Removed)
	}
}

func TestSidebarAddFileMoveKeepsZeroStatTarget(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	sidebar.Update(nil, "main", "builder")

	sidebar.AddFileMove("main", "old.go", "new.go", 0, 0)

	edits := sidebar.agents[0].EditedFiles
	if len(edits) != 2 {
		t.Fatalf("changed files = %d, want 2: %+v", len(edits), edits)
	}
	if edits[0].Path != "old.go" || !edits[0].Deleted {
		t.Fatalf("move source = %+v, want deleted old.go", edits[0])
	}
	if edits[1].Path != "new.go" || edits[1].Deleted || edits[1].Added != 0 || edits[1].Removed != 0 {
		t.Fatalf("move target = %+v, want zero-stat new.go", edits[1])
	}
}

func TestSidebarAddFileMoveRevivesPreviouslyDeletedTarget(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	sidebar.Update(nil, "main", "builder")
	sidebar.AddFileDelete("main", "new.go")

	sidebar.AddFileMove("main", "old.go", "new.go", 0, 0)

	edits := sidebar.agents[0].EditedFiles
	if len(edits) != 2 {
		t.Fatalf("changed files = %d, want 2: %+v", len(edits), edits)
	}
	if edits[1].Path != "new.go" || edits[1].Deleted {
		t.Fatalf("move target = %+v, want revived new.go as newest entry", edits[1])
	}
}

func TestSidebarAddFileEditAccumulatesCounts(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	sidebar.Update(nil, "main", "builder")

	sidebar.AddFileEdit("main", "/tmp/main.go", 2, 1)
	sidebar.AddFileEdit("main", "/tmp/main.go", 3, 4)

	edits := sidebar.agents[0].EditedFiles
	if len(edits) != 1 {
		t.Fatalf("edited files = %d, want 1", len(edits))
	}
	if edits[0].Added != 5 || edits[0].Removed != 5 {
		t.Fatalf("accumulated diff stats = +%d -%d, want +5 -5", edits[0].Added, edits[0].Removed)
	}
}

func TestSidebarAddFileEditSkipsEmptyFiles(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	sidebar.Update(nil, "main", "builder")

	sidebar.AddFileEdit("main", "/tmp/empty.go", 0, 0)

	if got := len(sidebar.agents[0].EditedFiles); got != 0 {
		t.Fatalf("edited files = %d, want 0 for empty file", got)
	}
}

func TestSidebarUpdatePreservesEditedFiles(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	subAgents := []agent.SubAgentInfo{{
		InstanceID: "agent-1",
		TaskDesc:   "task",
	}}

	sidebar.Update(subAgents, "main", "builder")
	sidebar.AddFileEdit("main", "/tmp/main.go", 1, 0)
	sidebar.AddFileEdit("agent-1", "/tmp/sub.go", 1, 0)

	sidebar.Update(subAgents, "main", "builder")

	if got := len(sidebar.agents[0].EditedFiles); got != 1 {
		t.Fatalf("main edited files after refresh = %d, want 1", got)
	}
	if got := len(sidebar.agents[1].EditedFiles); got != 1 {
		t.Fatalf("sub-agent edited files after refresh = %d, want 1", got)
	}
}

func TestShouldTrackSidebarFileEdit(t *testing.T) {
	if !shouldTrackSidebarFileEdit(tools.NameWrite) {
		t.Fatal("write should be tracked as a sidebar file edit")
	}
	if !shouldTrackSidebarFileEdit(tools.NameEdit) {
		t.Fatal("edit should be tracked as a sidebar file edit")
	}
	if !shouldTrackSidebarFileEdit(tools.NameDelete) {
		t.Fatal("delete should be tracked as a sidebar file edit")
	}
	if shouldTrackSidebarFileEdit(tools.NameRead) {
		t.Fatal("read should not be tracked as a sidebar file edit")
	}
}

func TestSidebarEntryDisplayName_UsesUnifiedTaskSummaryPolicy(t *testing.T) {
	if got := sidebarEntryDisplayName(SidebarEntry{ID: "main", TaskDesc: "builder", AgentDefName: "should-not-win"}); got != "builder" {
		t.Fatalf("main display name = %q, want %q", got, "builder")
	}
	if got := sidebarEntryDisplayName(SidebarEntry{ID: "agent-1", AgentDefName: "coder", TaskDesc: "update prompt tests"}); got != "update prompt tests" {
		t.Fatalf("subagent display name = %q, want task desc", got)
	}
	if got := sidebarEntryDisplayName(SidebarEntry{ID: "agent-2", AgentDefName: "reviewer"}); got != "reviewer" {
		t.Fatalf("subagent fallback name = %q, want %q", got, "reviewer")
	}
	if got := sidebarEntryDisplayName(SidebarEntry{ID: "agent-3"}); got != "agent-3" {
		t.Fatalf("subagent id fallback = %q, want %q", got, "agent-3")
	}
}

func TestSidebarBuildLines_UsesTaskDescForSubagents(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	sidebar.Update([]agent.SubAgentInfo{{InstanceID: "agent-1", TaskDesc: "update prompt tests", AgentDefName: "coder"}}, "main", "builder")

	lines := sidebar.buildLines(40)
	plain := strings.Join([]string{terminaltext.StripANSI(lines[0]), terminaltext.StripANSI(lines[1])}, "\n")
	if !strings.Contains(plain, "builder") {
		t.Fatalf("sidebar should show main role, got %q", plain)
	}
	if !strings.Contains(plain, "update prompt tests") {
		t.Fatalf("sidebar should show subagent task description, got %q", plain)
	}
	if strings.Contains(plain, "coder") {
		t.Fatalf("sidebar should prefer task description over agent short name, got %q", plain)
	}
}

func TestSidebarBuildLinesDeletedFileUsesStrikethroughWithoutStats(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	sidebar.Update(nil, "main", "builder")
	sidebar.AddFileDelete("main", "/tmp/obsolete.go")

	lines := sidebar.buildLines(40)
	joined := strings.Join(lines, "\n")
	plain := terminaltext.StripANSI(joined)
	if !strings.Contains(plain, "obsolete.go") {
		t.Fatalf("deleted file missing from sidebar lines: %q", plain)
	}
	if strings.Contains(plain, "-1") || strings.Contains(plain, "+0") {
		t.Fatalf("deleted file should not show fake line stats, got %q", plain)
	}
	if !strings.Contains(joined, "\x1b[9m") && !strings.Contains(joined, ";9m") {
		t.Fatalf("deleted file should render with strikethrough, got %q", joined)
	}
}

func TestSidebarBuildLinesPrioritizesFileStatsWhenNarrow(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	sidebar.Update(nil, "main", "builder")
	sidebar.AddFileEdit("main", "/tmp/README_CN.md", 14, 4)

	const width = 12
	lines := sidebar.buildLines(width)
	if len(lines) < 2 {
		t.Fatalf("sidebar lines = %#v, want main row + file row", lines)
	}
	fileLine := terminaltext.StripANSI(lines[1])
	if !strings.Contains(fileLine, "+14 -4") {
		t.Fatalf("narrow file row should keep full stats, got %q", fileLine)
	}
	if got := terminaltext.Width(fileLine); got > width {
		t.Fatalf("narrow file row width = %d, want <= %d: %q", got, width, fileLine)
	}
	if !strings.HasPrefix(fileLine, "  REA ") {
		t.Fatalf("narrow file row should truncate filename before stats, got %q", fileLine)
	}
}

func TestSidebarCompletedStatusUsesDoneSemantics(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	sidebar.Update([]agent.SubAgentInfo{{InstanceID: "agent-1", TaskDesc: "ship tests"}}, "main", "builder")
	sidebar.UpdateStatus("agent-1", "completed")

	if got := sidebar.AgentsSummary(); got != "2/2" {
		t.Fatalf("AgentsSummary() = %q, want %q", got, "2/2")
	}
	lines := sidebar.buildLines(32)
	joined := terminaltext.StripANSI(strings.Join(lines, "\n"))
	if !strings.Contains(joined, "✓ ship tests") {
		t.Fatalf("sidebar should render completed as done semantics, got:\n%s", joined)
	}
	if strings.Contains(joined, "delivered") {
		t.Fatalf("completed agents should carry no status text, got:\n%s", joined)
	}
}

func TestSidebarNormalizesFilePathsForDuplicateDetection(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	sidebar.Update(nil, "main", "builder")

	// Add the same file with different path representations
	sidebar.AddFileEdit("main", "test.go", 5, 2)
	sidebar.AddFileEdit("main", "./test.go", 3, 1)
	sidebar.AddFileEdit("main", "./././test.go", 2, 0)

	edits := sidebar.agents[0].EditedFiles
	if got := len(edits); got != 1 {
		t.Fatalf("edited files = %d, want 1 (paths should be normalized and merged)", got)
	}
	if edits[0].Path != "test.go" {
		t.Fatalf("normalized path = %q, want %q", edits[0].Path, "test.go")
	}
	// Stats should be accumulated
	if edits[0].Added != 10 || edits[0].Removed != 3 {
		t.Fatalf("accumulated diff stats = +%d -%d, want +10 -3", edits[0].Added, edits[0].Removed)
	}
}

func TestSidebarNormalizesDeletePathToMatchEditPath(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	sidebar.Update(nil, "main", "builder")

	// Edit with one path form
	sidebar.AddFileEdit("main", "./src/main.go", 5, 2)
	// Delete with a different but equivalent path form
	sidebar.AddFileDelete("main", "src/main.go")

	edits := sidebar.agents[0].EditedFiles
	if got := len(edits); got != 1 {
		t.Fatalf("edited files = %d, want 1 (paths should be normalized)", got)
	}
	if !edits[0].Deleted {
		t.Fatalf("deleted flag = false, want true")
	}
	// Stats from edit should be preserved
	if edits[0].Added != 5 || edits[0].Removed != 2 {
		t.Fatalf("diff stats = +%d -%d, want +5 -2", edits[0].Added, edits[0].Removed)
	}
}

func TestSidebarNormalizesAbsoluteAndRelativePathsAgainstWorkingDir(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	sidebar.Update(nil, "main", "builder")
	workingDir := t.TempDir()
	relPath := filepath.Join("app", "recall.py")
	absPath := filepath.Join(workingDir, relPath)

	sidebar.AddFileEdit("main", absPath, 6, 4)
	sidebar.AddFileDelete("main", relPath)
	sidebar.AddFileEdit("main", relPath, 3, 2)
	sidebar.SetWorkingDir(workingDir)

	edits := sidebar.agents[0].EditedFiles
	if got := len(edits); got != 1 {
		t.Fatalf("edited files = %d, want 1 after delete and restore: %+v", got, edits)
	}
	if edits[0].Path != relPath {
		t.Fatalf("normalized path = %q, want %q", edits[0].Path, relPath)
	}
	if edits[0].Deleted {
		t.Fatalf("deleted flag should clear after later edit: %+v", edits[0])
	}
	if edits[0].Added != 9 || edits[0].Removed != 6 {
		t.Fatalf("diff stats = +%d -%d, want +9 -6", edits[0].Added, edits[0].Removed)
	}
}

func TestSidebarRenormalizationPreservesLatestStateAcrossPathForms(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	sidebar.Update(nil, "main", "builder")
	workingDir := t.TempDir()
	relPath := filepath.Join("app", "recall.py")
	absPath := filepath.Join(workingDir, relPath)

	sidebar.AddFileEdit("main", absPath, 6, 4)
	sidebar.AddFileDelete("main", relPath)
	sidebar.AddFileEdit("main", absPath, 3, 2)
	sidebar.SetWorkingDir(workingDir)

	edits := sidebar.agents[0].EditedFiles
	if got := len(edits); got != 1 {
		t.Fatalf("edited files = %d, want 1 after delete and restore: %+v", got, edits)
	}
	if edits[0].Deleted {
		t.Fatalf("deleted flag should reflect the latest edit across path forms: %+v", edits[0])
	}
	if edits[0].Added != 9 || edits[0].Removed != 6 {
		t.Fatalf("diff stats = +%d -%d, want +9 -6", edits[0].Added, edits[0].Removed)
	}
}

func TestSidebarNormalizesPathsAsChangesArrive(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	workingDir := t.TempDir()
	sidebar.SetWorkingDir(workingDir)
	sidebar.Update(nil, "main", "builder")

	filePath := filepath.Join("app", "main.go")
	sidebar.AddFileEdit("main", filepath.Join(workingDir, filePath), 6, 4)
	sidebar.AddFileDelete("main", filePath)
	sidebar.AddFileEdit("main", filePath, 3, 2)

	edits := sidebar.agents[0].EditedFiles
	if got := len(edits); got != 1 {
		t.Fatalf("edited files = %d, want 1 after delete and restore: %+v", got, edits)
	}
	if edits[0].Path != filePath {
		t.Fatalf("normalized path = %q, want %q", edits[0].Path, filePath)
	}
	if edits[0].Deleted {
		t.Fatalf("deleted flag should clear after later edit: %+v", edits[0])
	}
	if edits[0].Added != 9 || edits[0].Removed != 6 {
		t.Fatalf("diff stats = +%d -%d, want +9 -6", edits[0].Added, edits[0].Removed)
	}
}

func TestSidebarRenormalizesPathsWhenWorkingDirChanges(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	workingDir := t.TempDir()
	sidebar.SetWorkingDir(filepath.Join(workingDir, "nested"))
	sidebar.Update(nil, "main", "builder")
	sidebar.AddFileEdit("main", "main.go", 2, 1)

	sidebar.SetWorkingDir(workingDir)

	edits := sidebar.agents[0].EditedFiles
	if got := len(edits); got != 1 {
		t.Fatalf("edited files = %d, want 1: %+v", got, edits)
	}
	want := filepath.Join("nested", "main.go")
	if edits[0].Path != want {
		t.Fatalf("normalized path after working directory change = %q, want %q", edits[0].Path, want)
	}
}

func TestSidebarOrdersAndIndentsTaskTree(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	sidebar.Update([]agent.SubAgentInfo{
		{InstanceID: "agent-grandchild", TaskID: "task-grandchild", OwnerTaskID: "task-child", TaskDesc: "grandchild", State: "running"},
		{InstanceID: "agent-z", TaskID: "task-z", TaskDesc: "independent", State: "running"},
		{InstanceID: "agent-child", TaskID: "task-child", OwnerAgentID: "agent-root", OwnerTaskID: "task-root", TaskDesc: "child", State: "running"},
		{InstanceID: "agent-root", TaskID: "task-root", TaskDesc: "root", State: "running"},
	}, "main", "builder")

	wantIDs := []string{"main", "agent-root", "agent-child", "agent-grandchild", "agent-z"}
	if len(sidebar.agents) != len(wantIDs) {
		t.Fatalf("sidebar agents = %#v, want IDs %#v", sidebar.agents, wantIDs)
	}
	for i, want := range wantIDs {
		if got := sidebar.agents[i].ID; got != want {
			t.Fatalf("sidebar agent[%d] = %q, want %q; entries=%#v", i, got, want, sidebar.agents)
		}
	}
	if sidebar.agents[1].TreeDepth != 0 || sidebar.agents[2].TreeDepth != 1 || sidebar.agents[3].TreeDepth != 2 {
		t.Fatalf("tree depths = root %d child %d grandchild %d", sidebar.agents[1].TreeDepth, sidebar.agents[2].TreeDepth, sidebar.agents[3].TreeDepth)
	}

	plain := terminaltext.StripANSI(strings.Join(sidebar.buildLines(40), "\n"))
	if !strings.Contains(plain, "└ child") || !strings.Contains(plain, "  └ grandchild") {
		t.Fatalf("task tree indentation missing from sidebar:\n%s", plain)
	}
}

func TestSidebarTaskTreeKeepsMalformedOwnerGraphVisible(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	sidebar.Update([]agent.SubAgentInfo{
		{InstanceID: "agent-a", TaskID: "task-a", OwnerTaskID: "task-b", TaskDesc: "cycle a", State: "running"},
		{InstanceID: "agent-b", TaskID: "task-b", OwnerTaskID: "task-a", TaskDesc: "cycle b", State: "running"},
		{InstanceID: "agent-orphan", TaskID: "task-orphan", OwnerAgentID: "missing-agent", OwnerTaskID: "missing-task", TaskDesc: "orphan", State: "running"},
	}, "main", "builder")

	seen := make(map[string]bool)
	for _, entry := range sidebar.agents {
		seen[entry.ID] = true
	}
	for _, want := range []string{"main", "agent-a", "agent-b", "agent-orphan"} {
		if !seen[want] {
			t.Fatalf("malformed owner graph hid %q: %#v", want, sidebar.agents)
		}
	}
	if len(sidebar.agents) != 4 {
		t.Fatalf("sidebar agents = %d, want all 4 visible: %#v", len(sidebar.agents), sidebar.agents)
	}
}

// "running" was missing from sidebarStatusPriority, so a live SubAgent fell to
// the default bucket (below completed) instead of the top. It must sort ahead
// of waiting and completed agents. The main agent stays first regardless.
func TestSidebarOrdersRunningAgentBeforeCompleted(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	sidebar.Update([]agent.SubAgentInfo{
		{InstanceID: "agent-done", State: "completed"},
		{InstanceID: "agent-wait", State: "waiting_owner"},
		{InstanceID: "agent-run", State: "running"},
	}, "main", "builder")

	if sidebar.Agents()[0].ID != "main" {
		t.Fatalf("main must stay first even when idle; got %q", sidebar.Agents()[0].ID)
	}
	order := make([]string, 0, len(sidebar.Agents()))
	for _, e := range sidebar.Agents() {
		if e.ID == "main" {
			continue
		}
		order = append(order, e.ID)
	}
	runIdx, waitIdx, doneIdx := -1, -1, -1
	for i, id := range order {
		switch id {
		case "agent-run":
			runIdx = i
		case "agent-wait":
			waitIdx = i
		case "agent-done":
			doneIdx = i
		}
	}
	if runIdx < 0 || waitIdx < 0 || doneIdx < 0 {
		t.Fatalf("expected agents missing from order %#v", order)
	}
	if runIdx > waitIdx || runIdx > doneIdx {
		t.Fatalf("running agent must sort before waiting/completed; order=%#v", order)
	}
}

func TestSidebarOrdersSameStatusByTaskCreationTime(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	start := time.Unix(100, 0)
	sidebar.Update([]agent.SubAgentInfo{
		{InstanceID: "coder-2", TaskID: "task-new", CreatedAt: start.Add(time.Second), State: "running"},
		{InstanceID: "coder-4", TaskID: "child-a", OwnerTaskID: "task-old", CreatedAt: start.Add(3 * time.Second), State: "running"},
		{InstanceID: "reviewer-3", TaskID: "child-z", OwnerTaskID: "task-old", CreatedAt: start.Add(2 * time.Second), State: "running"},
		{InstanceID: "reviewer-1", TaskID: "task-old", CreatedAt: start, State: "running"},
		{InstanceID: "worker-0", TaskID: "done", CreatedAt: start.Add(-time.Second), State: "completed"},
	}, "main", "builder")

	if got, want := strings.Join(sidebar.AgentIDs(), ","), "main,reviewer-1,reviewer-3,coder-4,coder-2,worker-0"; got != want {
		t.Fatalf("agent order = %q, want %q", got, want)
	}
}

func TestSidebarOrdersTiedAndMissingCreationTimes(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	createdAt := time.Unix(100, 0)
	sidebar.Update([]agent.SubAgentInfo{
		{InstanceID: "worker-d", State: "running"},
		{InstanceID: "worker-b", State: "running"},
		{InstanceID: "worker-a", TaskID: "task-z", CreatedAt: createdAt, State: "running"},
		{InstanceID: "worker-z", TaskID: "task-a", CreatedAt: createdAt, State: "running"},
	}, "main", "builder")

	if got, want := strings.Join(sidebar.AgentIDs(), ","), "main,worker-z,worker-a,worker-b,worker-d"; got != want {
		t.Fatalf("agent order = %q, want %q", got, want)
	}
}

func TestSidebarOrdersClarificationCancelAsCompleted(t *testing.T) {
	sidebar := NewSidebar(uitheme.Default())
	sidebar.Update([]agent.SubAgentInfo{
		{InstanceID: "agent-cancelled", State: string(agent.SubAgentStateCancelled)},
		{
			InstanceID:                         "agent-clarification",
			State:                              string(agent.SubAgentStateCancelled),
			CompletedBeforeClarificationCancel: true,
		},
		{InstanceID: "agent-waiting", State: string(agent.SubAgentStateWaitingOwner)},
	}, "main", "builder")

	ids := sidebar.AgentIDs()
	if got, want := strings.Join(ids, ","), "main,agent-waiting,agent-clarification,agent-cancelled"; got != want {
		t.Fatalf("agent order = %q, want %q", got, want)
	}
}

func TestStatusIndicatorCoversEveryProducibleStatus(t *testing.T) {
	// Statuses reaching the sidebar are the sub-agent states plus the
	// "done"/"error" names AgentStatusEvent carries for them.
	cases := []struct {
		status string
		want   string
	}{
		{string(agent.SubAgentStateRunning), "○"},
		{string(agent.SubAgentStateWaitingOwner), "?"},
		{string(agent.SubAgentStateWaitingDescendant), "⇣"},
		{string(agent.SubAgentStateWaitingJob), "⌛︎"},
		{subAgentStatusDone, "✓"},
		{string(agent.SubAgentStateCompleted), "✓"},
		{string(agent.SubAgentStateCancelled), "⊘"},
		{subAgentStatusError, "✗"},
		{string(agent.SubAgentStateFailed), "✗"},
		{string(agent.SubAgentStateIdle), "…"},
	}
	for _, tc := range cases {
		if got := statusIndicator(tc.status); got != tc.want {
			t.Errorf("statusIndicator(%q) = %q, want %q", tc.status, got, tc.want)
		}
	}
	if got := sidebarIndicator(string(agent.SubAgentStateRunning), true); got != "▸ ○" {
		t.Errorf("focused statusIndicator = %q, want the focused marker", got)
	}
}

func TestSidebarStatusPriorityOrdersEveryProducibleStatus(t *testing.T) {
	// Listed from most to least active. A failed worker must sink with the
	// other terminal states instead of floating above running workers.
	ascending := []string{
		string(agent.SubAgentStateRunning),
		string(agent.SubAgentStateWaitingOwner),
		string(agent.SubAgentStateWaitingDescendant),
		string(agent.SubAgentStateIdle),
		string(agent.SubAgentStateCompleted),
		subAgentStatusDone,
		string(agent.SubAgentStateCancelled),
		subAgentStatusError,
		string(agent.SubAgentStateFailed),
	}
	for i := 1; i < len(ascending); i++ {
		prev, cur := sidebarStatusPriority(ascending[i-1]), sidebarStatusPriority(ascending[i])
		if cur < prev {
			t.Errorf("sidebarStatusPriority(%q) = %d must not sort above %q = %d", ascending[i], cur, ascending[i-1], prev)
		}
	}
	if got, want := sidebarStatusPriority(string(agent.SubAgentStateFailed)), sidebarStatusPriority(subAgentStatusError); got != want {
		t.Errorf("failed priority = %d, want the same rank as error (%d)", got, want)
	}
	if got, want := sidebarStatusPriority("unrecognized"), sidebarStatusPriority(string(agent.SubAgentStateFailed)); got <= want {
		t.Errorf("unrecognized priority = %d, want it below every known status (%d)", got, want)
	}
}
