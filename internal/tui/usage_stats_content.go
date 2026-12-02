package tui

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/keakon/chord/internal/analytics"
	"github.com/keakon/chord/internal/tui/overlaylist"
)

func (m *Model) usageStatsLines(width int) []string {
	width = max(width, 1)
	if m.usageStats.linesCacheLines != nil && m.usageStats.linesCacheWidth == width && m.usageStats.linesCacheVer == m.usageStats.renderVersion {
		return m.usageStats.linesCacheLines
	}

	lines := []string{
		m.renderUsageStatsScopeTabs(),
		m.renderUsageStatsViewTabs(),
	}
	if m.usageStats.scope != statsScopeSession {
		lines = append(lines, m.renderUsageStatsRangeTabs())
	}
	lines = append(lines, "")
	lines = append(lines, m.usageStatsContentLines(width)...)
	lines = wrapDialogLines(lines, width)
	m.usageStats.linesCacheWidth = width
	m.usageStats.linesCacheVer = m.usageStats.renderVersion
	m.usageStats.linesCacheLines = lines
	return lines
}

func (m *Model) usageStatsContentLines(width int) []string {
	switch m.usageStats.scope {
	case statsScopeProject, statsScopeGlobal:
		return m.aggregateUsageStatsLines(width)
	default:
		return m.sessionUsageStatsLines(width)
	}
}

func (m *Model) sessionUsageStatsLines(width int) []string {
	titlePrefix := "Session "
	if m.agent == nil {
		return []string{
			currentStyles.DialogTitleStyle.Render(titlePrefix + m.usageStats.view.label()),
			currentStyles.DimStyle.Render("Usage statistics unavailable."),
		}
	}

	if m.usageStats.view == statsViewTasks {
		return m.sessionTaskUsageLines(width)
	}
	stats := m.agent.GetUsageStats()
	switch m.usageStats.view {
	case statsViewModels:
		lines := []string{currentStyles.DialogTitleStyle.Render(titlePrefix + "Models")}
		lines = append(lines, renderUsageModels(usageModelItems(stats.ByModel), width)...)
		return lines
	case statsViewAgents:
		lines := []string{currentStyles.DialogTitleStyle.Render(titlePrefix + "Agents")}
		lines = append(lines, renderUsageTable(
			[]overlaylist.Column{
				{Title: "Agent", Width: 0, Align: 0},
				{Title: "Calls", Width: 6, Align: 1},
				{Title: "Input", Width: 8, Align: 1},
				{Title: "Output", Width: 8, Align: 1},
				{Title: "Cost", Width: 8, Align: 1},
			},
			usageAgentItems(stats.ByAgent),
			width,
		)...)
		return lines
	default:
		lines := []string{
			currentStyles.DialogTitleStyle.Render(titlePrefix + "Overview"),
			fmt.Sprintf("Calls: %d", stats.LLMCalls),
			fmt.Sprintf("Input: %s    Output: %s", formatUsageTokens(analytics.FullInputTokens(stats.InputTokens, stats.CacheReadTokens, stats.CacheWriteTokens)), formatUsageTokens(stats.OutputTokens)),
			fmt.Sprintf("Cache R: %s    Cache W: %s", formatUsageTokens(stats.CacheReadTokens), formatUsageTokens(stats.CacheWriteTokens)),
			fmt.Sprintf("Reasoning: %s    Cost: %s", formatUsageTokens(stats.ReasoningTokens), formatCost(stats.EstimatedCost)),
		}
		if comp := formatCompactionLifecycleSummary(stats.CompactionLifecycle); comp != "" {
			lines = append(lines, "Compaction: "+comp)
		}
		return lines
	}
}

// formatCompactionLifecycleSummary renders the compaction lifecycle counts as
// a compact "stage/trigger=N" list for the session overview line. It is empty
// when no lifecycle events were recorded.
func formatCompactionLifecycleSummary(lifecycle map[string]int64) string {
	if len(lifecycle) == 0 {
		return ""
	}
	keys := make([]string, 0, len(lifecycle))
	for key := range lifecycle {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", key, lifecycle[key]))
	}
	return strings.Join(parts, ", ")
}

func (m *Model) aggregateUsageStatsLines(width int) []string {
	title := currentStyles.DialogTitleStyle.Render(m.usageStats.scope.label() + " " + m.usageStats.view.label())
	var loading bool
	var loadErr string
	var report *analytics.UsageReport
	if m.usageStats.scope == statsScopeGlobal {
		loading = m.usageStats.globalLoading
		loadErr = m.usageStats.globalLoadErr
		report = m.usageStats.globalReport
	} else {
		loading = m.usageStats.projectLoading
		loadErr = m.usageStats.projectLoadErr
		report = m.usageStats.projectReport
	}
	switch {
	case loading:
		return []string{
			title,
			currentStyles.DimStyle.Render(fmt.Sprintf("Loading %s statistics...", strings.ToLower(m.usageStats.scope.label()))),
		}
	case loadErr != "":
		return []string{
			title,
			currentStyles.ErrorStyle.Render(fmt.Sprintf("Failed to load %s statistics: %s", strings.ToLower(m.usageStats.scope.label()), loadErr)),
			currentStyles.DimStyle.Render("Press r to retry."),
		}
	case report == nil:
		return []string{
			title,
			currentStyles.DimStyle.Render(fmt.Sprintf("%s statistics unavailable.", m.usageStats.scope.label())),
		}
	}

	lines := []string{title}
	partial := report.SkippedSessionCount > 0 || report.SkippedProjectCount > 0
	if partial {
		lines = append(lines, currentStyles.DimStyle.Render(fmt.Sprintf("Partial results. Skipped sessions: %d; skipped projects: %d.", report.SkippedSessionCount, report.SkippedProjectCount)))
	}
	switch m.usageStats.view {
	case statsViewModels:
		return append(lines, renderUsageModels(
			usageRefAggregateItemsByUsage(report.ByModelRef, func(key string) string { return key }, true),
			width,
		)...)
	case statsViewAgents:
		return append(lines, renderUsageTable(
			[]overlaylist.Column{
				{Title: "Agent", Width: 0, Align: 0},
				{Title: "Calls", Width: 6, Align: 1},
				{Title: "Input", Width: 8, Align: 1},
				{Title: "Output", Width: 8, Align: 1},
				{Title: "Cost", Width: 8, Align: 1},
			},
			usageRefAggregateItemsByUsage(report.ByAgent, func(key string) string {
				if key == "main" {
					return "main"
				}
				return key
			}, false),
			width,
		)...)
	case statsViewDates:
		return append(lines, renderUsageTable(
			[]overlaylist.Column{
				{Title: "Date", Width: 10, Align: 0},
				{Title: "Calls", Width: 6, Align: 1},
				{Title: "Input", Width: 8, Align: 1},
				{Title: "Output", Width: 8, Align: 1},
				{Title: "Cost", Width: 8, Align: 1},
			},
			usageDateAggregateItems(report.ByDate, func(key string) string { return key }),
			width,
		)...)
	default:
		if report.SessionCount == 0 {
			message := fmt.Sprintf("No %s usage found for %s.", strings.ToLower(m.usageStats.scope.label()), report.Range.Label())
			if partial {
				message = fmt.Sprintf("No usage found in readable sessions for %s.", report.Range.Label())
			}
			lines = append(lines, currentStyles.DimStyle.Render(message))
		} else {
			lines = append(lines,
				fmt.Sprintf("Range: %s", report.Range.Label()),
				fmt.Sprintf("Sessions: %d    Active days: %d", report.SessionCount, report.ActiveDays),
				fmt.Sprintf("Calls: %d", report.UsageTotal.LLMCalls),
				fmt.Sprintf("Input: %s    Output: %s", formatUsageTokens(analytics.FullInputTokens(report.UsageTotal.InputTokens, report.UsageTotal.CacheReadTokens, report.UsageTotal.CacheWriteTokens)), formatUsageTokens(report.UsageTotal.OutputTokens)),
				fmt.Sprintf("Cache R: %s    Cache W: %s", formatUsageTokens(report.UsageTotal.CacheReadTokens), formatUsageTokens(report.UsageTotal.CacheWriteTokens)),
				fmt.Sprintf("Reasoning: %s    Cost: %s", formatUsageTokens(report.UsageTotal.ReasoningTokens), formatCost(report.UsageTotal.TotalCost)),
				fmt.Sprintf("First active: %s", formatUsageTime(report.FirstEventAt)),
				fmt.Sprintf("Last active: %s", formatUsageTime(report.LastEventAt)),
			)
		}
		if report.SourceDir != "" {
			lines = append(lines, currentStyles.DimStyle.Render("Source: "+report.SourceDir))
		}
		return lines
	}
}

func formatUsageTime(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	if t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 && t.Nanosecond() == 0 {
		return t.Format("2006-01-02")
	}
	return t.Format("2006-01-02 15:04")
}

func formatUsageTokens(n int64) string {
	if n >= 1_000_000 {
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	}
	if n >= 1000 {
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprintf("%d", n)
}
