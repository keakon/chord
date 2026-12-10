package tui

import (
	"fmt"

	"github.com/keakon/lipgloss/v2"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/tui/terminaltext"
)

// AgentsSummary reports the number of completed agents and total visible agents.
func (s Sidebar) AgentsSummary() string {
	completed := 0
	for _, entry := range s.agents {
		if entry.ID == "main" {
			if entry.Status == string(agent.SubAgentStateIdle) {
				completed++
			}
			continue
		}
		switch sidebarDisplayStatus(entry) {
		case "done", string(agent.SubAgentStateCompleted):
			completed++
		}
	}
	return fmt.Sprintf("%d/%d", completed, len(s.agents))
}

func sidebarDisplayStatus(entry SidebarEntry) string {
	if entry.CompletedBeforeClarificationCancel {
		return string(agent.SubAgentStateCompleted)
	}
	return entry.Status
}

func sidebarMainStatus(activity agent.ActivityType) string {
	switch activity {
	case "", agent.ActivityIdle:
		return string(agent.SubAgentStateIdle)
	case agent.ActivityWaitingInput:
		return string(agent.SubAgentStateWaitingOwner)
	default:
		return string(agent.SubAgentStateRunning)
	}
}

// sidebarEntryText computes plain text only; containers supply their own styles.
func sidebarEntryText(entry SidebarEntry, focused bool, width int) string {
	if width <= 0 {
		return ""
	}
	indicator := sidebarIndicator(sidebarDisplayStatus(entry), focused)
	iw := lipgloss.Width(indicator)
	if width <= iw {
		return terminaltext.TruncateOneLine(indicator, width)
	}
	nameWidth := width - iw - 1
	line := indicator
	if nameWidth > 0 {
		line += " " + sidebarRenderedName(entry, nameWidth)
	}
	return line
}
