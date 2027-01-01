package tui

import (
	"fmt"
	"image"
	"sort"
	"strings"

	tea "github.com/keakon/bubbletea/v2"
	"github.com/keakon/x/ansi"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/mcp"
	"github.com/keakon/chord/internal/tui/overlaylist"
)

// ---------------------------------------------------------------------------
// MCP picker state (/mcp)
// ---------------------------------------------------------------------------

type mcpSelectState struct {
	detail      *mcp.ServerRef
	detailAgent string
	selector    overlayListSelectorState
	prevMode    Mode
}

func mcpSelectIdleHint() string {
	return hintLine(
		hint("j/k", "move"),
		hint("g/G", "jump"),
		hint("Enter", "toggle"),
		hint("e", "enable"),
		hint("d", "disable"),
		hint("D", "details"),
		hint("Esc", "close"),
		hintText("(auto servers are read-only)"),
	)
}

func mcpSelectBusyHint() string {
	return hintLine(
		hint("j/k", "move"),
		hint("g/G", "jump"),
		hint("Enter", "toggle next request"),
		hint("e", "enable"),
		hint("d", "disable"),
		hint("D", "details"),
		hint("Esc", "close"),
	)
}

func buildMCPSelectItems(rows []agent.MCPServerDisplay) []overlaylist.Item {
	rowsCopy := append([]agent.MCPServerDisplay(nil), rows...)
	sort.Slice(rowsCopy, func(i, j int) bool { return rowsCopy[i].Name < rowsCopy[j].Name })

	items := make([]overlaylist.Item, 0, len(rowsCopy))
	for _, r := range rowsCopy {
		state := "error"
		switch {
		case r.OK:
			state = "enabled"
		case r.Idle:
			// Released by the runtime (idle unload, parked candidate, dropped
			// connection): still startable, so it is not an error.
			state = "unloaded"
		case r.Disabled:
			state = "disabled"
		case r.Pending && r.Retrying:
			state = "retrying"
		case r.Pending:
			state = "connecting"
		}
		item := overlaylist.Item{ID: r.Name, Label: fmt.Sprintf("%s — %s", r.Name, state)}
		if !r.Manual {
			item.Label = fmt.Sprintf("%s — auto", r.Name)
		}
		items = append(items, item)
	}
	return items
}

func (m *Model) refreshMCPSelectItems() {
	if m.mcpSelect.selector.list == nil || m.agent == nil {
		return
	}
	mp, ok := m.agent.(agent.MCPStateProvider)
	if !ok {
		return
	}
	rows := mp.MCPServerList()
	items := buildMCPSelectItems(rows)
	if len(items) == 0 {
		m.mcpSelect.selector.list.SetItems(nil)
		return
	}
	selectedID, hasSelection := m.mcpSelectCurrent()
	m.mcpSelect.selector.list.SetItems(items)
	if !hasSelection {
		return
	}
	for i, item := range items {
		if item.ID == selectedID {
			m.mcpSelect.selector.list.SetCursor(i)
			return
		}
	}
}

func (m *Model) openMCPSelect() tea.Cmd {
	if m.runtimeStartupBlocked() {
		return m.notifyRuntimeStartupBlocked()
	}
	if m.agent == nil {
		return nil
	}
	mp, ok := m.agent.(agent.MCPStateProvider)
	if !ok {
		return m.enqueueToast("MCP status is not available", "warn")
	}
	rows := mp.MCPServerList()
	if len(rows) == 0 {
		return m.enqueueToast("No MCP servers configured", "info")
	}

	m.clearChordState()
	m.mcpSelect = mcpSelectState{prevMode: m.mode}
	m.mcpSelect.selector.list = overlaylist.New(buildMCPSelectItems(rows), m.mcpSelectMaxVisible())
	m.mode = ModeMCPSelect
	m.recalcViewportSize()
	return nil
}

func (m *Model) mcpSelectMaxVisible() int {
	maxVisible := max(m.height/2-5, 3)
	return maxVisible
}

func (m *Model) renderMCPSelectDialog() string {
	if m.mcpSelect.detail != nil {
		return m.renderMCPDetailDialog()
	}
	if m.mcpSelect.selector.list == nil {
		return ""
	}

	readOnly := m.mcpSelectReadOnly()
	hints := mcpSelectIdleHint()
	if readOnly {
		hints = mcpSelectBusyHint()
	}
	overlayCfg := OverlayConfig{
		Title: "MCP Servers",
		Hint:  hints,

		CompactHint: hintLine(hint("Enter", "toggle"), hint("Esc", "close")),
		MaxWidth:    70,
	}
	if _, ok := m.mcpSelect.selector.list.SelectedItem(); !ok {
		overlayCfg.Hint = hintLine(hint("Esc", "close"))
		overlayCfg.CompactHint = overlayCfg.Hint
	}
	area := image.Rect(0, 0, m.width, m.height)
	overlayCfg = normalizeOverlayConfig(overlayCfg, area)
	contentWidth := max(dialogContentWidth(overlayCfg.MaxWidth), 1)
	prefixText := "Changes apply on the next request"
	if readOnly {
		prefixText = "Changes are allowed while running and apply on the next request"
	}
	prefix := currentStyles.DimStyle.Render(ansi.Truncate(prefixText, contentWidth, "…"))

	maxVisible := m.mcpSelectMaxVisible()
	return m.mcpSelect.selector.Render(
		m,
		overlayCfg,
		prefix,
		0,
		maxVisible,
		prefix+"\x00"+hints,
		nil,
		area,
	)
}

func (m *Model) closeMCPSelect() tea.Cmd {
	prevMode := m.mcpSelect.prevMode
	m.mcpSelect = mcpSelectState{}
	cmd := m.restoreModeWithIME(prevMode)
	m.recalcViewportSize()
	if prevMode == ModeInsert {
		return tea.Batch(cmd, m.input.Focus())
	}
	return cmd
}

func (m *Model) mcpSelectCurrent() (string, bool) {
	if m.mcpSelect.selector.list == nil {
		return "", false
	}
	item, ok := m.mcpSelect.selector.list.SelectedItem()
	if !ok {
		return "", false
	}
	name := strings.TrimSpace(item.ID)
	if name == "" {
		return "", false
	}
	return name, true
}

func (m *Model) handleMCPSelectKey(msg tea.KeyMsg) tea.Cmd {
	if m.mcpSelect.detail != nil {
		return m.handleMCPDetailKey(msg)
	}
	if msg.String() == "D" {
		m.openSelectedMCPDetail()
		return nil
	}
	key := msg.String()
	if keyMatches(key, m.keyMap.InsertEscape) || key == "esc" {
		return m.closeMCPSelect()
	}

	switch key {
	case "j", "down":
		if m.mcpSelect.selector.list != nil {
			m.mcpSelect.selector.list.CursorDown()
		}
		return nil
	case "k", "up":
		if m.mcpSelect.selector.list != nil {
			m.mcpSelect.selector.list.CursorUp()
		}
		return nil
	case "g":
		if m.mcpSelect.selector.list != nil {
			m.mcpSelect.selector.list.CursorToTop()
		}
		return nil
	case "G":
		if m.mcpSelect.selector.list != nil {
			m.mcpSelect.selector.list.CursorToBottom()
		}
		return nil
	case "enter":
		return m.mcpSelectToggleFocused()
	case "e":
		return m.mcpSelectDispatch(agent.MCPControlEnable)
	case "d":
		return m.mcpSelectDispatch(agent.MCPControlDisable)
	}
	return nil
}

func (m *Model) mcpSelectReadOnly() bool {
	return m.isAgentBusy()
}

func (m *Model) mcpSelectDispatch(action agent.MCPControlAction) tea.Cmd {
	if m.agent == nil {
		return nil
	}
	if m.mcpSelect.selector.list == nil {
		return nil
	}
	item, ok := m.mcpSelect.selector.list.SelectedItem()
	if !ok {
		return nil
	}
	if item.Disabled {
		return m.enqueueToast("Auto-start MCP servers are read-only", "info")
	}
	name := strings.TrimSpace(item.ID)
	if name == "" {
		return nil
	}
	mp, ok := m.agent.(agent.MCPStateProvider)
	if !ok {
		return nil
	}
	found := false
	for _, row := range mp.MCPServerList() {
		if row.Name == name {
			if !row.Manual {
				return m.enqueueToast("Auto-start MCP servers are read-only", "info")
			}
			found = true
			break
		}
	}
	if !found {
		return nil
	}
	m.clearProgramStatusResult()
	m.agent.SendUserMessage(fmt.Sprintf("/mcp %s %s", string(action), name))
	return nil
}

// mcpSelectToggleFocused determines the current state of the focused MCP server
// and dispatches the appropriate enable/disable action.
func (m *Model) mcpSelectToggleFocused() tea.Cmd {
	if m.mcpSelect.selector.list == nil {
		return nil
	}
	return m.mcpSelectToggleAtIndex(m.mcpSelect.selector.list.CursorAt())
}

// mcpSelectToggleAtIndex determines the current state of the MCP server at the
// given list index and dispatches the appropriate enable/disable action.
func (m *Model) mcpSelectToggleAtIndex(idx int) tea.Cmd {
	mp, ok := m.agent.(agent.MCPStateProvider)
	if !ok || m.mcpSelect.selector.list == nil {
		return nil
	}
	item, found := m.mcpSelect.selector.list.Item(idx)
	if !found {
		return nil
	}
	if item.Disabled {
		return m.enqueueToast("Auto-start MCP servers are read-only", "info")
	}
	name := strings.TrimSpace(item.ID)
	if name == "" {
		return nil
	}
	m.mcpSelect.selector.list.SetCursor(idx)
	// Look up current state: enable if not connected/pending, disable otherwise.
	action := agent.MCPControlEnable
	for _, r := range mp.MCPServerList() {
		if r.Name == name {
			if r.OK || r.Pending {
				action = agent.MCPControlDisable
			}
			break
		}
	}
	return m.mcpSelectDispatch(action)
}
