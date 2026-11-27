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
	active      int
	needsResume int
	laneName    string
	laneCount   string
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
	m.cachedStatusKey = ""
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
	if previous, ok := m.workflowProgress.runs[p.RunID]; ok && previous.Terminal() {
		return nil
	}
	if m.workflowProgress.runs == nil {
		m.workflowProgress.runs = make(map[string]workflow.RunProgress)
	}
	m.workflowProgress.runs[p.RunID] = p
	m.workflowProgress.updateLane()
	m.invalidateWorkflowProgress()
	if !p.Terminal() || event.Restored {
		return nil
	}
	level := "info"
	if p.Status == workflow.RunStatusFailed {
		level = "error"
	} else if p.Status == workflow.RunStatusPartialFail || p.Status == workflow.RunStatusUnknown {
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

func (s *workflowProgressState) updateLane() {
	var done, total, cancelling int
	s.active = 0
	s.needsResume = 0
	s.laneName = ""
	for _, p := range s.runs {
		if p.Terminal() {
			continue
		}
		s.active++
		done += p.Done
		total += p.Total
		s.needsResume += p.NeedsResume
		if p.Status == workflow.RunStatusCancelling {
			cancelling++
		}
		if s.active == 1 {
			s.laneName = workflowDisplayName(p)
		}
	}
	if s.active == 0 {
		s.laneCount = ""
		return
	}
	if s.active > 1 {
		s.laneName = strconv.Itoa(s.active) + " runs"
	}
	s.laneCount = fmt.Sprintf("%d/%d done", done, total)
	if s.needsResume > 0 {
		s.laneCount += " · resume"
	} else if cancelling == s.active {
		s.laneCount += " · cancelling"
	}
}

func (m *Model) renderWelcomeWorkflowLines(width int) []string {
	if width <= 0 || m.workflowProgress.active == 0 {
		return nil
	}
	const maxVisibleRuns = 3
	ids := slices.Sorted(maps.Keys(m.workflowProgress.runs))
	lines := []string{currentStyles.InfoPanelTitle.Render(fmt.Sprintf("ACTIVE WORKFLOWS · %d", m.workflowProgress.active))}
	shown := 0
	for _, id := range ids {
		p := m.workflowProgress.runs[id]
		if p.Terminal() {
			continue
		}
		if shown == maxVisibleRuns {
			break
		}
		status := fmt.Sprintf("%d/%d tasks completed", p.Done, p.Total)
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
		shown++
	}
	if m.workflowProgress.active > shown {
		more := fmt.Sprintf("  … and %d more active", m.workflowProgress.active-shown)
		lines = append(lines, currentStyles.DimStyle.Render(terminaltext.TruncateOneLine(more, width)))
	}
	return lines
}

func (m *Model) renderWorkflowActivity(width int) string {
	if width <= 0 {
		return ""
	}
	const label = "Workflow"
	lane := m.workflowProgress
	prefixWidth := len(label) + 1
	suffixWidth := 1 + terminaltext.Width(lane.laneCount)
	if nameWidth := width - prefixWidth - suffixWidth; nameWidth > 0 {
		return currentStyles.DimStyle.Render(label + " " + terminaltext.TruncateOneLine(lane.laneName, nameWidth) + " " + lane.laneCount)
	}
	return currentStyles.DimStyle.Render(terminaltext.TruncateOneLine(label+" "+lane.laneCount, width))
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
