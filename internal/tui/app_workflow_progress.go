package tui

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/tui/terminaltext"
	"github.com/keakon/chord/internal/workflow"
)

type workflowProgressState struct {
	epoch       uint64
	runs        map[string]workflow.RunProgress
	active      map[string]struct{}
	needsResume int
}

func (m *Model) advanceWorkflowEpoch(epoch uint64) {
	if epoch <= m.workflowProgress.epoch {
		return
	}
	hadRuns := len(m.workflowProgress.runs) != 0
	m.workflowProgress = workflowProgressState{epoch: epoch}
	if hadRuns {
		m.invalidateWorkflowProgress()
	}
}

func (m *Model) invalidateWorkflowProgress() {
	m.clearInfoPanelRenderCache()
	if m.viewport != nil && len(m.viewport.blocks) == 0 {
		m.cachedMainKey = ""
	}
}

func (m *Model) applyWorkflowProgress(event agent.WorkflowRunChangedEvent) tea.Cmd {
	if event.Epoch < m.workflowProgress.epoch {
		return nil
	}
	m.advanceWorkflowEpoch(event.Epoch)
	p := event.Progress
	state := &m.workflowProgress
	if previous, ok := state.runs[p.RunID]; ok {
		if previous.Terminal() {
			return nil
		}
		state.needsResume -= previous.NeedsResume
	}
	if state.runs == nil {
		state.runs = make(map[string]workflow.RunProgress)
	}
	state.runs[p.RunID] = p
	if p.Terminal() {
		delete(state.active, p.RunID)
	} else {
		if state.active == nil {
			state.active = make(map[string]struct{})
		}
		state.active[p.RunID] = struct{}{}
		state.needsResume += p.NeedsResume
	}
	m.invalidateWorkflowProgress()
	if !p.Terminal() || event.Restored {
		return nil
	}
	level := "info"
	if p.Status == workflow.RunStatusFailed {
		level = "error"
	} else if p.Status == workflow.RunStatusPartialFail {
		level = "warn"
	}
	return m.enqueueToast(fmt.Sprintf("Workflow %s: %s (%s)", workflowDisplayName(p), workflowProgressStatus(p.Status), p.RunID), level)
}

func workflowDisplayName(p workflow.RunProgress) string {
	name := terminaltext.TruncateOneLine(terminaltext.Sanitize(strings.ReplaceAll(p.Name, "\t", " ")), 64)
	if name == "" {
		return p.RunID
	}
	return name
}

func workflowProgressStatus(status string) string {
	switch status {
	case workflow.RunStatusPartialFail:
		return "partially failed"
	default:
		return status
	}
}

func (m *Model) renderWelcomeWorkflowLines(width int) []string {
	state := m.workflowProgress
	active := len(state.active)
	if width <= 0 || active == 0 {
		return nil
	}
	const maxVisibleRuns = 3
	ids := slices.Sorted(maps.Keys(state.active))
	lines := []string{currentStyles.InfoPanelTitle.Render(fmt.Sprintf("ACTIVE WORKFLOWS · %d", active))}
	shown := min(maxVisibleRuns, active)
	for _, id := range ids[:shown] {
		p := state.runs[id]
		status := fmt.Sprintf("%d/%d nodes finished", p.Done, p.Total)
		if p.Running > 0 {
			status += fmt.Sprintf(" · %d running", p.Running)
		}
		if p.NeedsResume > 0 {
			status += fmt.Sprintf(" · %d need resume", p.NeedsResume)
		}
		if p.Status == workflow.RunStatusCancelling {
			status += " · cancelling"
		}
		line := "  " + workflowDisplayName(p) + " · " + status
		lines = append(lines, currentStyles.DimStyle.Render(terminaltext.TruncateOneLine(line, width)))
	}
	if active > shown {
		more := fmt.Sprintf("  … and %d more active", active-shown)
		lines = append(lines, currentStyles.DimStyle.Render(terminaltext.TruncateOneLine(more, width)))
	}
	return lines
}

func (m *Model) buildInfoPanelWorkflowsBlock(lineW int) string {
	state := m.workflowProgress
	if len(state.runs) == 0 {
		return ""
	}
	expanded := !m.isInfoPanelSectionCollapsed(infoPanelSectionWorkflows)
	lines := []string{renderInfoPanelCollapsibleHeader(lineW, expanded, "WORKFLOWS", strconv.Itoa(len(state.runs)))}
	if expanded {
		appendRow := func(inset int, text string, title bool) {
			style := currentStyles.InfoPanelDim
			if title {
				style = currentStyles.InfoPanelValue
			}
			for _, part := range terminaltext.Wrap(terminaltext.Sanitize(text), max(lineW-inset, 1)) {
				lines = append(lines, renderInfoPanelIndentedLine(lineW, inset, style.Render(part)))
			}
		}
		for _, id := range slices.Sorted(maps.Keys(state.runs)) {
			p := state.runs[id]
			title := fmt.Sprintf("%s  %d/%d", workflowDisplayName(p), p.Done, p.Total)
			if p.Status == workflow.RunStatusSucceeded {
				title = "✓ " + title
			} else {
				title += " · " + workflowProgressStatus(p.Status)
			}
			appendRow(infoPanelCollapsibleContentInset, title, true)
			for _, node := range p.Nodes {
				row := node.ID + " · " + strings.ReplaceAll(node.Status, "_", " ")
				if node.Reused {
					row += " (reused)"
				}
				if len(node.WaitingFor) != 0 {
					row += " · waiting for " + strings.Join(node.WaitingFor, ", ")
				} else if len(node.DependsOn) != 0 {
					row += " · after " + strings.Join(node.DependsOn, ", ")
				}
				appendRow(2*infoPanelCollapsibleContentInset, row, false)
			}
		}
	}
	return currentStyles.InfoPanelBlock.Width(lineW).Render(joinInfoPanelBlockLines(lines))
}
