package tui

import (
	"fmt"

	"github.com/keakon/lipgloss/v2"

	"github.com/keakon/chord/internal/tui/terminaltext"
)

// AgentsSummary reports the child count for the section header. Each agent row
// already carries its own status icon, so the header stays a plain count for
// consistency with the LSP and MCP headers.
func (s Sidebar) AgentsSummary() string {
	count := 0
	for _, entry := range s.agents {
		if entry.ID != "main" {
			count++
		}
	}
	if count == 0 {
		return "0 agents"
	}
	return fmt.Sprint(count)
}

// sidebarEntryText computes plain text only; containers supply their own styles.
func sidebarEntryText(entry SidebarEntry, focused bool, width int) string {
	if width <= 0 {
		return ""
	}
	indicator := sidebarIndicator(entry.Status, focused)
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
