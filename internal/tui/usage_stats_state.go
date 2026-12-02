package tui

import (
	"context"
	"image"
	"slices"
	"strings"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/analytics"
	"github.com/keakon/chord/internal/config"
)

type statsScope int

const (
	statsScopeSession statsScope = iota
	statsScopeProject
	statsScopeGlobal
)

func (s statsScope) label() string {
	switch s {
	case statsScopeProject:
		return "Project"
	case statsScopeGlobal:
		return "Global"
	default:
		return "Session"
	}
}

type statsView int

const (
	statsViewOverview statsView = iota
	statsViewModels
	statsViewAgents
	statsViewTasks
	statsViewDates
)

func (v statsView) label() string {
	switch v {
	case statsViewModels:
		return "Models"
	case statsViewAgents:
		return "Agents"
	case statsViewTasks:
		return "Tasks"
	case statsViewDates:
		return "Dates"
	default:
		return "Overview"
	}
}

type usageStatsState struct {
	scrollOffset   int
	prevMode       Mode
	scope          statsScope
	view           statsView
	rangeFilter    analytics.StatsRange
	projectLoading bool
	projectLoadErr string
	projectReport  *analytics.UsageReport
	projectLoadSeq uint64
	globalLoading  bool
	globalLoadErr  string
	globalReport   *analytics.UsageReport
	globalLoadSeq  uint64

	taskReport        *agent.TaskUsageReport
	taskReportSession string
	taskLoadErr       string
	taskStale         bool
	taskLoading       bool
	taskDirty         bool
	taskSeq           uint64
	taskCancel        context.CancelFunc

	renderVersion     uint64
	linesCacheWidth   int
	linesCacheVer     uint64
	linesCacheLines   []string
	dialogCacheW      int
	dialogCacheH      int
	dialogCacheScroll int
	dialogCacheVer    uint64
	dialogCacheTheme  string
	dialogCacheText   string
}

type projectUsageLoadedMsg struct {
	seq         uint64
	projectRoot string
	rangeFilter analytics.StatsRange
	report      *analytics.UsageReport
	err         error
}

type globalUsageLoadedMsg struct {
	seq         uint64
	rangeFilter analytics.StatsRange
	report      *analytics.UsageReport
	err         error
}

func loadProjectUsageReportCmd(locator *config.PathLocator, projectRoot string, rangeFilter analytics.StatsRange, seq uint64) tea.Cmd {
	projectRoot = strings.TrimSpace(projectRoot)
	return func() tea.Msg {
		report, err := analytics.BuildProjectUsageReport(locator, projectRoot, rangeFilter)
		return projectUsageLoadedMsg{seq: seq, projectRoot: projectRoot, rangeFilter: rangeFilter, report: report, err: err}
	}
}

func loadGlobalUsageReportCmd(locator *config.PathLocator, rangeFilter analytics.StatsRange, seq uint64) tea.Cmd {
	return func() tea.Msg {
		report, err := analytics.BuildGlobalUsageReport(locator, rangeFilter)
		return globalUsageLoadedMsg{seq: seq, rangeFilter: rangeFilter, report: report, err: err}
	}
}

func (m *Model) invalidateUsageStatsCache() {
	m.usageStats.renderVersion++
	m.usageStats.linesCacheWidth = 0
	m.usageStats.linesCacheVer = 0
	m.usageStats.linesCacheLines = nil
	m.usageStats.dialogCacheW = 0
	m.usageStats.dialogCacheH = 0
	m.usageStats.dialogCacheScroll = 0
	m.usageStats.dialogCacheVer = 0
	m.usageStats.dialogCacheTheme = ""
	m.usageStats.dialogCacheText = ""
	if m.mode == ModeUsageStats {
		m.clampUsageStatsScroll()
	}
}

func (m *Model) openUsageStats() {
	if m.mode == ModeUsageStats {
		return
	}
	prevMode := m.mode
	m.clearActiveSearch()
	if prevMode == ModeInsert {
		m.input.Blur()
	}
	m.clearChordState()
	m.usageStats = usageStatsState{
		prevMode:       prevMode,
		scope:          statsScopeSession,
		view:           statsViewOverview,
		rangeFilter:    analytics.StatsRangeAllTime,
		taskSeq:        m.usageStats.taskSeq,
		projectLoadSeq: m.usageStats.projectLoadSeq,
		globalLoadSeq:  m.usageStats.globalLoadSeq,
	}
	m.invalidateUsageStatsCache()
	m.mode = ModeUsageStats
	m.recalcViewportSize()
}

func (m *Model) closeUsageStats() tea.Cmd {
	if m.mode != ModeUsageStats {
		return nil
	}
	prevMode := m.usageStats.prevMode
	m.cancelTasksUsageLoad()
	m.usageStats.projectLoadSeq++
	m.usageStats.globalLoadSeq++
	// Completed commands may still be queued when the panel is reopened.
	m.usageStats = usageStatsState{
		taskSeq:        m.usageStats.taskSeq,
		projectLoadSeq: m.usageStats.projectLoadSeq,
		globalLoadSeq:  m.usageStats.globalLoadSeq,
	}
	cmd := m.restoreModeWithIME(prevMode)
	m.recalcViewportSize()
	if prevMode == ModeInsert {
		return tea.Batch(cmd, m.input.Focus())
	}
	return cmd
}

func (m *Model) handleUsageStatsKey(msg tea.KeyMsg) tea.Cmd {
	key := msg.String()
	var cmd tea.Cmd
	switch key {
	case "tab":
		cmd = m.cycleUsageStatsView(1)
	case "shift+tab":
		cmd = m.cycleUsageStatsView(-1)
	case "s":
		return m.toggleUsageStatsScope()
	case "r":
		return m.handleUsageStatsRangeKey()
	case "j", "down":
		m.usageStats.scrollOffset++
	case "k", "up":
		m.usageStats.scrollOffset--
	case "ctrl+f", "pgdown":
		m.usageStats.scrollOffset += m.usageStatsVisibleLines()
	case "ctrl+b", "pgup":
		m.usageStats.scrollOffset -= m.usageStatsVisibleLines()
	case "g":
		m.usageStats.scrollOffset = 0
	case "G":
		m.usageStats.scrollOffset = m.usageStatsMaxScroll()
	default:
		if m.overlayCloseKeyMatches(key, m.keyMap.UsageStats) {
			return m.closeUsageStats()
		}
	}
	m.clampUsageStatsScroll()
	return cmd
}

func (m *Model) toggleUsageStatsScope() tea.Cmd {
	m.cancelTasksUsageLoad()
	switch m.usageStats.scope {
	case statsScopeSession:
		m.usageStats.scope = statsScopeProject
	case statsScopeProject:
		m.usageStats.scope = statsScopeGlobal
	default:
		m.usageStats.scope = statsScopeSession
	}
	m.usageStats.scrollOffset = 0
	m.invalidateUsageStatsCache()
	if !m.currentUsageStatsScopeSupports(m.usageStats.view) {
		m.usageStats.view = statsViewOverview
	}
	switch m.usageStats.scope {
	case statsScopeProject:
		return m.ensureProjectUsageReport()
	case statsScopeGlobal:
		return m.ensureGlobalUsageReport()
	}
	return nil
}

func (m *Model) handleUsageStatsRangeKey() tea.Cmd {
	if m.usageStats.scope == statsScopeSession {
		return nil
	}
	if (m.usageStats.scope == statsScopeProject && m.usageStats.projectLoadErr != "" && m.usageStats.projectReport == nil) ||
		(m.usageStats.scope == statsScopeGlobal && m.usageStats.globalLoadErr != "" && m.usageStats.globalReport == nil) {
		return m.reloadUsageStatsReport()
	}
	m.usageStats.rangeFilter = nextStatsRange(m.usageStats.rangeFilter)
	m.usageStats.scrollOffset = 0
	m.invalidateUsageStatsCache()
	return m.reloadUsageStatsReport()
}

func (m *Model) reloadUsageStatsReport() tea.Cmd {
	switch m.usageStats.scope {
	case statsScopeProject:
		return m.reloadProjectUsageReport()
	case statsScopeGlobal:
		return m.reloadGlobalUsageReport()
	default:
		return nil
	}
}

func (m *Model) reloadProjectUsageReport() tea.Cmd {
	m.usageStats.projectLoadSeq++
	seq := m.usageStats.projectLoadSeq
	m.usageStats.projectReport = nil
	m.usageStats.projectLoadErr = ""
	m.usageStats.projectLoading = true
	m.invalidateUsageStatsCache()
	return loadProjectUsageReportCmd(m.usageStatsPathLocator, m.usageStatsContentRoot(), m.usageStats.rangeFilter, seq)
}

func (m *Model) reloadGlobalUsageReport() tea.Cmd {
	m.usageStats.globalLoadSeq++
	seq := m.usageStats.globalLoadSeq
	m.usageStats.globalReport = nil
	m.usageStats.globalLoadErr = ""
	m.usageStats.globalLoading = true
	m.invalidateUsageStatsCache()
	return loadGlobalUsageReportCmd(m.usageStatsPathLocator, m.usageStats.rangeFilter, seq)
}

func (m *Model) ensureProjectUsageReport() tea.Cmd {
	if m.usageStats.scope != statsScopeProject {
		return nil
	}
	if m.usageStats.projectLoading {
		return nil
	}
	if m.usageStats.projectReport != nil &&
		m.usageStats.projectReport.ProjectPath == m.usageStatsContentRoot() &&
		m.usageStats.projectReport.Range == m.usageStats.rangeFilter &&
		m.usageStats.projectLoadErr == "" {
		return nil
	}
	return m.reloadProjectUsageReport()
}

func (m *Model) ensureGlobalUsageReport() tea.Cmd {
	if m.usageStats.scope != statsScopeGlobal {
		return nil
	}
	if m.usageStats.globalLoading {
		return nil
	}
	if m.usageStats.globalReport != nil &&
		m.usageStats.globalReport.Range == m.usageStats.rangeFilter &&
		m.usageStats.globalLoadErr == "" {
		return nil
	}
	return m.reloadGlobalUsageReport()
}

func nextStatsRange(current analytics.StatsRange) analytics.StatsRange {
	switch current {
	case analytics.StatsRangeLast30D:
		return analytics.StatsRangeLast7D
	case analytics.StatsRangeLast7D:
		return analytics.StatsRangeAllTime
	default:
		return analytics.StatsRangeLast30D
	}
}

func (m *Model) cycleUsageStatsView(delta int) tea.Cmd {
	views := m.currentUsageStatsViews()
	if len(views) == 0 {
		return nil
	}
	idx := 0
	for i, view := range views {
		if view == m.usageStats.view {
			idx = i
			break
		}
	}
	idx = (idx + delta + len(views)) % len(views)
	previous := m.usageStats.view
	m.usageStats.view = views[idx]
	m.usageStats.scrollOffset = 0
	if previous == statsViewTasks && m.usageStats.view != statsViewTasks {
		m.cancelTasksUsageLoad()
	}
	m.invalidateUsageStatsCache()
	if m.usageStats.view == statsViewTasks {
		return m.enterTasksUsageView()
	}
	return nil
}

func (m *Model) currentUsageStatsViews() []statsView {
	if m.usageStats.scope != statsScopeSession {
		return []statsView{statsViewOverview, statsViewModels, statsViewAgents, statsViewDates}
	}
	return []statsView{statsViewOverview, statsViewModels, statsViewAgents, statsViewTasks}
}

func (m *Model) currentUsageStatsScopeSupports(view statsView) bool {
	return slices.Contains(m.currentUsageStatsViews(), view)
}

// usageStatsContentRoot returns the project key source for usage attribution:
// the content root, so usage of every checkout in a repository is attributed to
// the same project. Falls back to the displayed working directory.
func (m *Model) usageStatsContentRoot() string {
	root := strings.TrimSpace(m.workingDir)
	if m.agent != nil {
		if v := strings.TrimSpace(m.agent.ContentRoot()); v != "" {
			root = v
		}
	}
	return root
}

func (m *Model) SetUsageStatsPathLocator(locator config.PathLocator) {
	m.usageStatsPathLocator = &locator
}

func (m *Model) usageStatsOverlayConfig() OverlayConfig {
	return OverlayConfig{Title: "Stats Panel", Hint: m.usageStatsHint(), CompactHint: hintLine(hint("Tab", "view"), hint("Esc", "close")), MaxWidth: max(min(m.width-12, 110), 60)}
}

func (m *Model) usageStatsVisibleLines() int {
	return overlayScrollContentHeight(m.usageStatsOverlayConfig(), image.Rect(0, 0, m.width, m.height), len(m.usageStatsLines(m.usageStatsInnerWidth())))
}

func (m *Model) usageStatsMaxWidth() int {
	return normalizeOverlayConfig(m.usageStatsOverlayConfig(), image.Rect(0, 0, m.width, m.height)).MaxWidth
}

func (m *Model) usageStatsInnerWidth() int {
	return max(dialogContentWidth(m.usageStatsMaxWidth()), 1)
}

func (m *Model) usageStatsMaxScroll() int {
	lines := m.usageStatsLines(m.usageStatsInnerWidth())
	maxScroll := max(len(lines)-m.usageStatsVisibleLines(), 0)
	return maxScroll
}

func (m *Model) clampUsageStatsScroll() {
	if m.usageStats.scrollOffset < 0 {
		m.usageStats.scrollOffset = 0
	}
	if maxScroll := m.usageStatsMaxScroll(); m.usageStats.scrollOffset > maxScroll {
		m.usageStats.scrollOffset = maxScroll
	}
}
