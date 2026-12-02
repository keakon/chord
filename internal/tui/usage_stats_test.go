package tui

import (
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/analytics"
	"github.com/keakon/chord/internal/config"
)

func TestHandleUsageStatsKeyTabResetsScroll(t *testing.T) {
	m := NewModel(&sessionControlAgent{})
	m.openUsageStats()
	m.usageStats.scrollOffset = 5

	_ = m.handleUsageStatsKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyTab}))

	if m.usageStats.view != statsViewModels {
		t.Fatalf("view = %v, want %v", m.usageStats.view, statsViewModels)
	}
	if m.usageStats.scrollOffset != 0 {
		t.Fatalf("scrollOffset = %d, want 0", m.usageStats.scrollOffset)
	}
}

func TestUsageStatsCloseKeysMatchOverlayHelp(t *testing.T) {
	m := NewModel(&sessionControlAgent{})
	m.openUsageStats()
	_ = m.handleUsageStatsKey(tea.KeyPressMsg(tea.Key{Text: "q", Code: 'q'}))
	if m.mode == ModeUsageStats {
		t.Fatal("mode still ModeUsageStats after q, want closed")
	}

	m.openUsageStats()
	_ = m.handleUsageStatsKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEscape}))
	if m.mode == ModeUsageStats {
		t.Fatal("mode still ModeUsageStats after esc, want closed")
	}
}

func newUsageReportTestModel(t *testing.T) Model {
	t.Helper()
	m := NewModel(&sessionControlAgent{})
	m.SetUsageStatsPathLocator(config.PathLocator{SessionsRoot: t.TempDir()})
	return m
}

func TestHandleUsageStatsKeyScopeStartsProjectLoad(t *testing.T) {
	m := newUsageReportTestModel(t)
	m.workingDir = t.TempDir()
	m.openUsageStats()
	m.usageStats.scrollOffset = 7

	cmd := m.handleUsageStatsKey(tea.KeyPressMsg(tea.Key{Text: "s"}))

	if m.usageStats.scope != statsScopeProject {
		t.Fatalf("scope = %v, want %v", m.usageStats.scope, statsScopeProject)
	}
	if m.usageStats.scrollOffset != 0 {
		t.Fatalf("scrollOffset = %d, want 0", m.usageStats.scrollOffset)
	}
	if !m.usageStats.projectLoading {
		t.Fatal("projectLoading = false, want true")
	}
	if cmd == nil {
		t.Fatal("cmd = nil, want project load command")
	}

	msg := cmd()
	if msg == nil {
		t.Fatal("cmd() = nil, want projectUsageLoadedMsg")
	}
	if _, updateCmd := m.Update(msg); updateCmd != nil {
		_ = updateCmd
	}
	if m.usageStats.projectLoading {
		t.Fatal("projectLoading = true after load, want false")
	}
	if m.usageStats.projectLoadErr != "" {
		t.Fatalf("projectLoadErr = %q, want empty", m.usageStats.projectLoadErr)
	}
	if m.usageStats.projectReport == nil {
		t.Fatal("projectReport = nil, want loaded report")
	}
}

func TestHandleUsageStatsKeyCyclesThroughGlobalScope(t *testing.T) {
	m := newUsageReportTestModel(t)
	m.workingDir = t.TempDir()
	m.openUsageStats()
	scopeKey := tea.KeyPressMsg(tea.Key{Text: "s"})

	projectCmd := m.handleUsageStatsKey(scopeKey)
	if projectCmd == nil {
		t.Fatal("project load command = nil")
	}
	if _, cmd := m.Update(projectCmd()); cmd != nil {
		t.Fatalf("project load update command = %v, want nil", cmd)
	}
	if m.usageStats.scope != statsScopeProject || m.usageStats.projectReport == nil {
		t.Fatalf("project scope/report = %v/%v, want loaded project report", m.usageStats.scope, m.usageStats.projectReport)
	}

	globalCmd := m.handleUsageStatsKey(scopeKey)
	if m.usageStats.scope != statsScopeGlobal || !m.usageStats.globalLoading {
		t.Fatalf("global scope/loading = %v/%v, want Global/true", m.usageStats.scope, m.usageStats.globalLoading)
	}
	if globalCmd == nil {
		t.Fatal("global load command = nil")
	}
	if _, cmd := m.Update(globalCmd()); cmd != nil {
		t.Fatalf("global load update command = %v, want nil", cmd)
	}
	if m.usageStats.globalLoading || m.usageStats.globalReport == nil {
		t.Fatalf("global loading/report = %v/%v, want loaded global report", m.usageStats.globalLoading, m.usageStats.globalReport)
	}
	if views := m.currentUsageStatsViews(); len(views) != 4 || views[len(views)-1] != statsViewDates {
		t.Fatalf("global views = %v, want Overview, Models, Agents, Dates", views)
	}

	if cmd := m.handleUsageStatsKey(scopeKey); cmd != nil {
		t.Fatalf("return to session command = %v, want nil", cmd)
	}
	if m.usageStats.scope != statsScopeSession {
		t.Fatalf("scope = %v, want Session", m.usageStats.scope)
	}
}

func TestStaleProjectStatsResultReloadsAfterGlobalRangeChange(t *testing.T) {
	m := newUsageReportTestModel(t)
	m.workingDir = t.TempDir()
	m.openUsageStats()
	scopeKey := tea.KeyPressMsg(tea.Key{Text: "s"})
	oldProjectCmd := m.handleUsageStatsKey(scopeKey)
	if oldProjectCmd == nil {
		t.Fatal("initial project load command = nil")
	}
	_ = m.handleUsageStatsKey(scopeKey)
	rangeCmd := m.handleUsageStatsKey(tea.KeyPressMsg(tea.Key{Text: "r"}))
	if rangeCmd == nil {
		t.Fatal("global range load command = nil")
	}
	if _, cmd := m.Update(rangeCmd()); cmd != nil {
		t.Fatalf("global range update command = %v, want nil", cmd)
	}
	if m.usageStats.rangeFilter != analytics.StatsRangeLast30D {
		t.Fatalf("range = %v, want %v", m.usageStats.rangeFilter, analytics.StatsRangeLast30D)
	}

	_ = m.handleUsageStatsKey(scopeKey)
	_ = m.handleUsageStatsKey(scopeKey)
	if m.usageStats.scope != statsScopeProject || !m.usageStats.projectLoading {
		t.Fatalf("project scope/loading = %v/%v, want Project/true while original request is pending", m.usageStats.scope, m.usageStats.projectLoading)
	}
	if _, reloadCmd := m.Update(oldProjectCmd()); reloadCmd == nil {
		t.Fatal("stale project result did not schedule a load for the current range")
	} else {
		if _, cmd := m.Update(reloadCmd()); cmd != nil {
			t.Fatalf("current-range project update command = %v, want nil", cmd)
		}
	}
	if m.usageStats.projectLoading || m.usageStats.projectReport == nil ||
		m.usageStats.projectReport.Range != analytics.StatsRangeLast30D {
		t.Fatalf("project load state = loading:%v report:%+v, want completed Last30D report", m.usageStats.projectLoading, m.usageStats.projectReport)
	}
}

func TestStaleProjectStatsResultFromPreviousRootIsIgnoredAfterReopen(t *testing.T) {
	projectA := t.TempDir()
	projectB := t.TempDir()
	m := newUsageReportTestModel(t)
	m.workingDir = projectA
	m.openUsageStats()
	oldProjectCmd := m.handleUsageStatsKey(tea.KeyPressMsg(tea.Key{Text: "s"}))
	if oldProjectCmd == nil {
		t.Fatal("initial project load command = nil")
	}

	m.closeUsageStats()
	m.workingDir = projectB
	m.openUsageStats()
	if _, cmd := m.Update(oldProjectCmd()); cmd != nil {
		t.Fatalf("stale project result update command = %v, want nil while Session scope is active", cmd)
	}
	if m.usageStats.projectReport != nil {
		t.Fatalf("stale project report = %+v, want no cached report", m.usageStats.projectReport)
	}

	currentProjectCmd := m.handleUsageStatsKey(tea.KeyPressMsg(tea.Key{Text: "s"}))
	if currentProjectCmd == nil {
		t.Fatal("current project load command = nil")
	}
	if _, cmd := m.Update(currentProjectCmd()); cmd != nil {
		t.Fatalf("current project update command = %v, want nil", cmd)
	}
	if m.usageStats.projectReport == nil {
		t.Fatal("current project report = nil")
	}
	if m.usageStats.projectReport.ProjectPath != projectB {
		t.Fatalf("project report path = %q, want current project %q", m.usageStats.projectReport.ProjectPath, projectB)
	}
}

func TestStaleGlobalStatsResultIsIgnoredAfterReopen(t *testing.T) {
	m := newUsageReportTestModel(t)
	m.openUsageStats()
	scopeKey := tea.KeyPressMsg(tea.Key{Text: "s"})
	_ = m.handleUsageStatsKey(scopeKey)
	oldGlobalCmd := m.handleUsageStatsKey(scopeKey)
	if oldGlobalCmd == nil {
		t.Fatal("initial global load command = nil")
	}
	oldResult := oldGlobalCmd()
	oldSeq := m.usageStats.globalLoadSeq

	m.closeUsageStats()
	m.openUsageStats()
	if m.usageStats.globalLoadSeq == oldSeq {
		t.Fatalf("global load sequence = %d after reopen, want invalidated sequence", m.usageStats.globalLoadSeq)
	}
	if _, cmd := m.Update(oldResult); cmd != nil {
		t.Fatalf("stale global result update command = %v, want nil", cmd)
	}
	if m.usageStats.globalReport != nil || m.usageStats.globalLoadErr != "" {
		t.Fatalf("stale global report/error = %+v/%q, want no cached result", m.usageStats.globalReport, m.usageStats.globalLoadErr)
	}
}

func TestUsageStatsLoadsAndDisplaysCapturedSource(t *testing.T) {
	otherRoot := t.TempDir()
	t.Setenv("CHORD_SESSIONS_DIR", otherRoot)
	projectRoot := t.TempDir()
	startup := config.PathLocator{SessionsRoot: t.TempDir()}
	project, err := startup.LocateProject(projectRoot)
	if err != nil {
		t.Fatal(err)
	}
	ledger := analytics.NewUsageLedger(filepath.Join(project.ProjectSessionsDir, "session"), projectRoot)
	if err := ledger.AppendEvent(analytics.UsageEvent{SelectedModelRef: "sample/test-model", UsageRaw: analytics.UsageSnapshot{InputTokens: 10}}); err != nil {
		t.Fatal(err)
	}
	if err := ledger.Close(); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []statsScope{statsScopeProject, statsScopeGlobal} {
		t.Run(scope.label(), func(t *testing.T) {
			m := NewModel(&sessionControlAgent{contentRoot: projectRoot})
			m.SetUsageStatsPathLocator(startup)
			m.openUsageStats()
			m.usageStats.scope = scope
			cmd := m.reloadUsageStatsReport()
			m.SetUsageStatsPathLocator(config.PathLocator{SessionsRoot: otherRoot})
			m.Update(cmd())
			want := startup.SessionsRoot
			if scope == statsScopeProject {
				want = project.ProjectSessionsDir
			}
			lines := strings.Join(m.aggregateUsageStatsLines(100), "\n")
			if !strings.Contains(lines, "Calls: 1") || !strings.Contains(lines, "Source: "+want) || strings.Contains(lines, otherRoot) {
				t.Fatalf("overview = %s, want one call from %q", lines, want)
			}
		})
	}
}

func TestUsageStatsGlobalPanesShowPartialResults(t *testing.T) {
	m := NewModel(&sessionControlAgent{})
	m.openUsageStats()
	m.usageStats.scope = statsScopeGlobal
	report := &analytics.UsageReport{SkippedSessionCount: 2, SkippedProjectCount: 1}
	m.usageStats.globalReport = report
	for _, count := range []int{0, 1} {
		report.SessionCount = count
		for _, view := range m.currentUsageStatsViews() {
			m.usageStats.view = view
			lines := strings.Join(m.aggregateUsageStatsLines(100), "\n")
			if !strings.Contains(lines, "Partial results. Skipped sessions: 2; skipped projects: 1.") {
				t.Errorf("view %s, sessions %d: missing partial result warning in %s", view.label(), count, lines)
			}
			if view == statsViewOverview && count == 0 && strings.Contains(lines, "No global usage") {
				t.Errorf("overview claims no global usage despite skipped sessions: %s", lines)
			}
		}
	}
}

func TestUsageStatsTabUsesActiveStyle(t *testing.T) {
	m := NewModel(&sessionControlAgent{})
	if got := m.renderUsageStatsTab("Project", true); got != currentStyles.TabActiveStyle.Render("Project") {
		t.Fatalf("active tab render = %q, want active style %q", got, currentStyles.TabActiveStyle.Render("Project"))
	}
	if got := m.renderUsageStatsTab("Project", false); got != currentStyles.TabStyle.Render("Project") {
		t.Fatalf("inactive tab render = %q, want base style %q", got, currentStyles.TabStyle.Render("Project"))
	}
}

func TestUsageOverviewShowsCompactionLifecycle(t *testing.T) {
	agent := &sessionControlAgent{usageStats: analytics.SessionStats{
		LLMCalls:            5,
		CompactionLifecycle: map[string]int64{"applied": 1, "skipped/model_driven": 2},
	}}
	m := NewModel(agent)
	m.openUsageStats()
	lines := m.sessionUsageStatsLines(80)
	var got string
	for _, l := range lines {
		if strings.Contains(l, "Compaction:") {
			got = l
			break
		}
	}
	if got == "" {
		t.Fatalf("session overview lines = %#v, want a Compaction line when lifecycle events exist", lines)
	}
	if !strings.Contains(got, "applied=1") || !strings.Contains(got, "skipped/model_driven=2") {
		t.Fatalf("compaction line = %q, want sorted stage/trigger counts", got)
	}

	empty := NewModel(&sessionControlAgent{})
	empty.openUsageStats()
	for _, l := range empty.sessionUsageStatsLines(80) {
		if strings.Contains(l, "Compaction:") {
			t.Fatalf("overview line = %q, want no Compaction line without lifecycle events", l)
		}
	}
}

func TestFormatCompactionLifecycleSummarySortsKeys(t *testing.T) {
	got := formatCompactionLifecycleSummary(map[string]int64{"failed": 3, "applied/model_driven": 1})
	if got != "applied/model_driven=1, failed=3" {
		t.Fatalf("summary = %q, want sorted stage/trigger counts", got)
	}
	if formatCompactionLifecycleSummary(nil) != "" {
		t.Fatal("empty lifecycle must render an empty summary")
	}
}

func TestUsageModelItemsSortedByCostThenCalls(t *testing.T) {
	models := map[string]*analytics.ModelStats{
		"cheap":  {Calls: 100, InputTokens: 1, OutputTokens: 1, EstimatedCost: 0.01},
		"mid":    {Calls: 50, InputTokens: 999, OutputTokens: 1, EstimatedCost: 0.05},
		"top":    {Calls: 1, InputTokens: 1, OutputTokens: 999, EstimatedCost: 0.10},
		"tieB":   {Calls: 5, InputTokens: 100, OutputTokens: 1, EstimatedCost: 0.02},
		"tieA":   {Calls: 5, InputTokens: 200, OutputTokens: 1, EstimatedCost: 0.02},
		"tieOut": {Calls: 5, InputTokens: 200, OutputTokens: 2, EstimatedCost: 0.02},
	}
	items := usageModelItems(models)
	var got []string
	for _, it := range items {
		got = append(got, it.Label)
	}
	want := []string{"top", "mid", "tieOut", "tieA", "tieB", "cheap"}
	for i := range want {
		if i >= len(got) || got[i] != want[i] {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}
}

func TestUsageRefAggregateItemsByUsageSortedLikeSessionModels(t *testing.T) {
	groups := map[string]*analytics.UsageAggregate{
		"x": {LLMCalls: 1, InputTokens: 1, OutputTokens: 1, TotalCost: 0.01},
		"y": {LLMCalls: 10, InputTokens: 1, OutputTokens: 1, TotalCost: 0.02},
	}
	items := usageRefAggregateItemsByUsage(groups, func(k string) string { return k }, false)
	if len(items) != 2 || items[0].Label != "y" || items[1].Label != "x" {
		t.Fatalf("items = %#v, want y before x", items)
	}
}

func TestUsageAgentItemsSortedLikeModels(t *testing.T) {
	agents := map[string]*analytics.AgentStats{
		"a": {LLMCalls: 1, InputTokens: 1, OutputTokens: 1, EstimatedCost: 0.01},
		"b": {LLMCalls: 10, InputTokens: 1, OutputTokens: 1, EstimatedCost: 0.02},
	}
	items := usageAgentItems(agents)
	if len(items) != 2 || items[0].Label != "b" || items[1].Label != "a" {
		t.Fatalf("items = %#v, want b before a", items)
	}
}

func TestUsageDateAggregateItemsNewestFirst(t *testing.T) {
	groups := map[string]*analytics.UsageAggregate{
		"2026-03-19": {LLMCalls: 1, TotalCost: 0.01},
		"2026-03-23": {LLMCalls: 1, TotalCost: 0.01},
		"2026-03-21": {LLMCalls: 1, TotalCost: 0.01},
	}
	items := usageDateAggregateItems(groups, func(k string) string { return k })
	if len(items) != 3 {
		t.Fatalf("len = %d", len(items))
	}
	if items[0].Label != "2026-03-23" || items[1].Label != "2026-03-21" || items[2].Label != "2026-03-19" {
		t.Fatalf("order = %v %v %v", items[0].Label, items[1].Label, items[2].Label)
	}
}
