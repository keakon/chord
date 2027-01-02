package tui

import (
	"fmt"
	"image"
	"strings"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/tui/overlaylist"
)

type modelSwitchResultMsg struct {
	key        string
	generation uint64
	task       bool
	err        error
}

type pendingPoolSwitchState struct {
	from         string
	to           string
	generation   uint64
	show         bool
	requiresBusy bool
}

func (s pendingPoolSwitchState) display(currentPool string, busy bool) string {
	if !s.show || s.generation == 0 || (s.requiresBusy && !busy) ||
		strings.TrimSpace(s.from) == "" || strings.TrimSpace(s.to) == "" ||
		strings.TrimSpace(s.from) == strings.TrimSpace(s.to) {
		return strings.TrimSpace(currentPool)
	}
	return strings.TrimSpace(s.from) + " -> " + strings.TrimSpace(s.to)
}

const mainPoolSwitchKey = "main"

func modelPoolSwitchKey(target agent.ModelPoolSelectorTarget) string {
	switch target.Kind {
	case agent.ModelPoolSelectorTargetSubAgentTask:
		return "task:" + strings.TrimSpace(target.TaskID)
	case agent.ModelPoolSelectorTargetAgentOverride:
		return "agent:" + strings.TrimSpace(target.AgentName)
	default:
		return mainPoolSwitchKey
	}
}

func (m *Model) modelPoolTargetForCurrentView() agent.ModelPoolSelectorTarget {
	target := agent.ModelPoolSelectorTarget{Kind: agent.ModelPoolSelectorTargetCurrentView}
	if m == nil || m.agent == nil {
		return target
	}
	if taskID := strings.TrimSpace(m.agent.FocusedTaskID()); taskID != "" {
		return agent.ModelPoolSelectorTarget{Kind: agent.ModelPoolSelectorTargetSubAgentTask, TaskID: taskID}
	}
	if m.focusedAgentID != "" {
		return target
	}
	return agent.ModelPoolSelectorTarget{Kind: agent.ModelPoolSelectorTargetMainRole}
}

func (m *Model) rememberModelPoolTargetForSlash(command string) {
	if strings.TrimSpace(command) != "/models" {
		return
	}
	m.pendingModelSelectTargets = append(m.pendingModelSelectTargets, m.modelPoolTargetForCurrentView())
}

func (m *Model) takeModelPoolTargetForSlash(fallback agent.ModelPoolSelectorTarget) agent.ModelPoolSelectorTarget {
	if len(m.pendingModelSelectTargets) == 0 {
		return fallback
	}
	target := m.pendingModelSelectTargets[0]
	copy(m.pendingModelSelectTargets, m.pendingModelSelectTargets[1:])
	m.pendingModelSelectTargets = m.pendingModelSelectTargets[:len(m.pendingModelSelectTargets)-1]
	return target
}

type modelSelectState struct {
	target        agent.ModelPoolSelectorTarget
	poolNames     []string
	poolCursor    int
	prevMode      Mode
	filter        string
	filterFocused bool
	currentPool   string

	selector overlayListSelectorState
}

func (m *Model) switchModelPoolNow(target agent.ModelPoolSelectorTarget, pool string) tea.Cmd {
	if m == nil || m.agent == nil {
		return nil
	}
	if m.runtimeStartupBlocked() {
		return m.notifyRuntimeStartupBlocked()
	}
	ag := m.agent
	key := modelPoolSwitchKey(target)
	currentPool := ""
	showPending := false
	requiresBusy := false
	var setPool func() error
	switch target.Kind {
	case agent.ModelPoolSelectorTargetAgentOverride:
		if current, ok := ag.AgentOverridePoolName(target.AgentName); ok {
			currentPool = current
		} else if len(m.modelSelect.poolNames) > 0 {
			currentPool = m.modelSelect.poolNames[0]
		}
		setPool = func() error {
			return ag.SetAgentModelPool(target.AgentName, pool)
		}
	case agent.ModelPoolSelectorTargetSubAgentTask:
		if strings.TrimSpace(target.TaskID) == "" {
			return nil
		}
		currentPool, _ = ag.TaskModelPool(target.TaskID)
		showPending = true
		setPool = func() error {
			return ag.SetSubAgentTaskModelPool(target.TaskID, pool)
		}
	default:
		if target.Kind != agent.ModelPoolSelectorTargetCurrentView && target.Kind != agent.ModelPoolSelectorTargetMainRole {
			return nil
		}
		if strings.TrimSpace(ag.FocusedAgentID()) != "" || strings.TrimSpace(ag.FocusedTaskID()) != "" {
			return nil
		}
		currentPool = ag.MainModelPoolName()
		showPending = m.mainModelPoolSwitchBusy()
		requiresBusy = true
		setPool = func() error {
			return ag.SetCurrentModelPool(pool)
		}
	}
	if strings.TrimSpace(pool) == strings.TrimSpace(currentPool) {
		if _, pending := m.pendingPoolSwitches[key]; !pending {
			return nil
		}
	}
	if m.pendingPoolSwitches == nil {
		m.pendingPoolSwitches = make(map[string]pendingPoolSwitchState)
	}
	m.poolSwitchGeneration++
	generation := m.poolSwitchGeneration
	state := m.pendingPoolSwitches[key]
	from := currentPool
	if state.show && strings.TrimSpace(state.from) != "" {
		from = state.from
	}
	m.pendingPoolSwitches[key] = pendingPoolSwitchState{
		from:         from,
		to:           pool,
		generation:   generation,
		show:         showPending,
		requiresBusy: requiresBusy,
	}
	m.invalidateDrawCaches()
	return func() tea.Msg {
		return modelSwitchResultMsg{
			key:        key,
			generation: generation,
			task:       target.Kind == agent.ModelPoolSelectorTargetSubAgentTask,
			err:        setPool(),
		}
	}
}

func (m *Model) mainModelPoolSwitchBusy() bool {
	if m == nil {
		return false
	}
	if m.inflightDraftBelongsToAgent(mainPoolSwitchKey) {
		return true
	}
	activity := m.activityForAgent(mainPoolSwitchKey)
	return activity.Type != "" && activity.Type != agent.ActivityIdle
}

func (m *Model) pendingPoolSwitchForTarget(target agent.ModelPoolSelectorTarget) pendingPoolSwitchState {
	if m == nil {
		return pendingPoolSwitchState{}
	}
	return m.pendingPoolSwitches[modelPoolSwitchKey(target)]
}

func (m *Model) focusedModelPoolTarget() agent.ModelPoolSelectorTarget {
	if m == nil || m.agent == nil {
		return agent.ModelPoolSelectorTarget{Kind: agent.ModelPoolSelectorTargetMainRole}
	}
	if taskID := strings.TrimSpace(m.agent.FocusedTaskID()); taskID != "" {
		return agent.ModelPoolSelectorTarget{Kind: agent.ModelPoolSelectorTargetSubAgentTask, TaskID: taskID}
	}
	if m.focusedAgentID != "" {
		return agent.ModelPoolSelectorTarget{
			Kind:      agent.ModelPoolSelectorTargetAgentOverride,
			AgentName: strings.TrimSpace(m.agent.FocusedAgentName()),
		}
	}
	return agent.ModelPoolSelectorTarget{Kind: agent.ModelPoolSelectorTargetMainRole}
}

func (m *Model) clearPendingPoolSwitch(target agent.ModelPoolSelectorTarget, requireApplied bool) {
	if m == nil || m.agent == nil {
		return
	}
	key := modelPoolSwitchKey(target)
	state, ok := m.pendingPoolSwitches[key]
	if !ok {
		return
	}
	if requireApplied {
		currentPool := ""
		switch target.Kind {
		case agent.ModelPoolSelectorTargetSubAgentTask:
			currentPool, _ = m.agent.TaskModelPool(target.TaskID)
		case agent.ModelPoolSelectorTargetAgentOverride:
			currentPool, _ = m.agent.AgentOverridePoolName(target.AgentName)
		default:
			currentPool = m.agent.MainModelPoolName()
		}
		if strings.TrimSpace(currentPool) != strings.TrimSpace(state.to) {
			return
		}
	}
	delete(m.pendingPoolSwitches, key)
}

func (m *Model) updatePendingPoolSwitchForSelection(evt agent.ModelPoolSelectionChangedEvent) {
	if m == nil || m.agent == nil || strings.TrimSpace(evt.TaskID) == "" {
		return
	}
	target := agent.ModelPoolSelectorTarget{
		Kind:   agent.ModelPoolSelectorTargetSubAgentTask,
		TaskID: strings.TrimSpace(evt.TaskID),
	}
	key := modelPoolSwitchKey(target)
	state, exists := m.pendingPoolSwitches[key]
	if exists && strings.TrimSpace(state.to) != strings.TrimSpace(evt.SelectedPool) {
		return
	}
	selectedPool, _ := m.agent.TaskModelPool(target.TaskID)
	if strings.TrimSpace(selectedPool) != strings.TrimSpace(evt.SelectedPool) {
		return
	}
	if evt.Pending {
		if !exists {
			m.poolSwitchGeneration++
			state.generation = m.poolSwitchGeneration
		}
		state.from = strings.TrimSpace(evt.RunningPool)
		state.to = strings.TrimSpace(evt.SelectedPool)
		state.show = true
		state.requiresBusy = false
		m.pendingPoolSwitches[key] = state
	} else if exists {
		delete(m.pendingPoolSwitches, key)
	}
}

func (m *Model) openModelSelect() tea.Cmd {
	return m.openModelSelectFor(agent.ModelPoolSelectorTarget{Kind: agent.ModelPoolSelectorTargetCurrentView})
}

func (m *Model) openModelSelectFor(target agent.ModelPoolSelectorTarget) tea.Cmd {
	if m.runtimeStartupBlocked() {
		return m.notifyRuntimeStartupBlocked()
	}
	if m.agent == nil {
		return nil
	}
	if target.Kind == "" {
		target.Kind = agent.ModelPoolSelectorTargetCurrentView
	}

	var (
		poolNames   []string
		currentPool string
	)
	if target.Kind == agent.ModelPoolSelectorTargetCurrentView {
		taskID := strings.TrimSpace(m.agent.FocusedTaskID())
		if taskID != "" {
			if backend := strings.TrimSpace(m.focusedModelState().Backend); backend != "" {
				return m.enqueueToast(fmt.Sprintf("Model pools do not apply to external agents (%s); set the model in the backend launch args", backend), "warn")
			}
			target.Kind = agent.ModelPoolSelectorTargetSubAgentTask
			target.TaskID = taskID
		} else if m.focusedAgentID != "" {
			if backend := strings.TrimSpace(m.focusedModelState().Backend); backend != "" {
				return m.enqueueToast(fmt.Sprintf("Model pools do not apply to external agents (%s); set the model in the backend launch args", backend), "warn")
			}
			return nil
		} else {
			target.Kind = agent.ModelPoolSelectorTargetMainRole
		}
	}
	if target.Kind == agent.ModelPoolSelectorTargetSubAgentTask {
		if strings.TrimSpace(target.TaskID) == "" {
			return nil
		}
		if strings.TrimSpace(m.agent.FocusedTaskID()) == strings.TrimSpace(target.TaskID) {
			if backend := strings.TrimSpace(m.focusedModelState().Backend); backend != "" {
				return m.enqueueToast(fmt.Sprintf("Model pools do not apply to external agents (%s); set the model in the backend launch args", backend), "warn")
			}
		}
		currentPool, poolNames = m.agent.TaskModelPool(target.TaskID)
	} else if target.Kind == agent.ModelPoolSelectorTargetAgentOverride {
		poolNames = m.agent.PoolNames()
		if current, ok := m.agent.AgentOverridePoolName(target.AgentName); ok {
			currentPool = current
		} else if len(poolNames) > 0 {
			currentPool = poolNames[0]
		}
	} else {
		poolNames = m.agent.MainModelPoolNames()
		currentPool = m.agent.MainModelPoolName()
	}

	poolCursor := 0
	for i, name := range poolNames {
		if name == currentPool {
			poolCursor = i
			break
		}
	}

	prevMode := m.mode
	if prevMode == ModeModelSelect {
		prevMode = m.modelSelect.prevMode
	}

	var list *overlaylist.List
	if len(poolNames) > 0 {
		list = overlaylist.New(buildModelSelectItems(poolNames, currentPool), m.modelSelectMaxVisible())
		list.SetCursor(poolCursor)
	}

	m.modelSelect = modelSelectState{
		target:      target,
		currentPool: currentPool,
		poolNames:   poolNames,
		poolCursor:  poolCursor,
		prevMode:    prevMode,
	}
	m.modelSelect.selector.list = list
	cmd := m.switchModeWithIME(ModeModelSelect)
	m.recalcViewportSize()
	return cmd
}

func (m *Model) handleModelSelectKey(msg tea.KeyMsg) tea.Cmd {
	key := msg.String()
	if m.modelSelect.filterFocused && !keyMatches(key, m.keyMap.SwitchModel) {
		return m.handleModelSelectFilterKey(msg)
	}

	if keyMatches(key, m.keyMap.SwitchModel) || key == "esc" {
		prevMode := m.modelSelect.prevMode
		cmd := m.restoreModeWithIME(prevMode)
		m.recalcViewportSize()
		if prevMode == ModeInsert {
			return tea.Batch(cmd, m.input.Focus())
		}
		return cmd
	}

	itemCount := len(m.modelSelect.poolNames)
	if m.modelSelect.selector.list != nil {
		itemCount = m.modelSelect.selector.list.Len()
	}
	switch key {
	case "/":
		m.modelSelect.filterFocused = true
		return nil
	case "j", "down":
		if itemCount > 0 {
			if m.modelSelect.selector.list != nil {
				m.modelSelect.selector.list.CursorDown()
				m.modelSelect.poolCursor = m.modelSelect.selector.list.CursorAt()
			} else if m.modelSelect.poolCursor < itemCount-1 {
				m.modelSelect.poolCursor++
			}
		}

	case "k", "up":
		if itemCount > 0 {
			if m.modelSelect.selector.list != nil {
				m.modelSelect.selector.list.CursorUp()
				m.modelSelect.poolCursor = m.modelSelect.selector.list.CursorAt()
			} else if m.modelSelect.poolCursor > 0 {
				m.modelSelect.poolCursor--
			}
		}

	case "g":
		if itemCount > 0 {
			if m.modelSelect.selector.list != nil {
				m.modelSelect.selector.list.CursorToTop()
				m.modelSelect.poolCursor = m.modelSelect.selector.list.CursorAt()
			} else {
				m.modelSelect.poolCursor = 0
			}
		}

	case "G":
		if itemCount > 0 {
			if m.modelSelect.selector.list != nil {
				m.modelSelect.selector.list.CursorToBottom()
				m.modelSelect.poolCursor = m.modelSelect.selector.list.CursorAt()
			} else {
				m.modelSelect.poolCursor = itemCount - 1
			}
		}

	case "enter":
		if m.modelSelect.selector.list != nil {
			m.modelSelect.poolCursor = m.modelSelect.selector.list.CursorAt()
		}
		return m.selectPoolAtCursor()
	}

	return nil
}

func (m *Model) selectPoolAtCursor() tea.Cmd {
	if m.runtimeStartupBlocked() {
		return m.restoreSelectorWithStartupBlockedToast(m.modelSelect.prevMode)
	}
	var pool string
	if m.modelSelect.selector.list != nil {
		item, ok := m.modelSelect.selector.list.SelectedItem()
		if !ok {
			return nil
		}
		pool = item.ID
	} else {
		if m.modelSelect.poolCursor < 0 || m.modelSelect.poolCursor >= len(m.modelSelect.poolNames) {
			return nil
		}
		pool = m.modelSelect.poolNames[m.modelSelect.poolCursor]
	}
	ag := m.agent
	var switchCmd tea.Cmd
	if ag != nil {
		target := m.modelSelect.target
		switchCmd = m.switchModelPoolNow(target, pool)
	}
	prevMode := m.modelSelect.prevMode
	cmd := m.restoreModeWithIME(prevMode)
	m.recalcViewportSize()
	if prevMode == ModeInsert {
		if switchCmd != nil {
			return tea.Batch(cmd, m.input.Focus(), switchCmd)
		}
		return tea.Batch(cmd, m.input.Focus())
	}
	if switchCmd != nil {
		return tea.Batch(cmd, switchCmd)
	}
	return cmd
}

func (m *Model) renderModelSelectDialog() string {
	if len(m.modelSelect.poolNames) == 0 {
		dialog, _ := RenderOverlay(OverlayConfig{
			Title: modelSelectTitle(m.modelSelect.target),
			Hint:  hintLine(hint("Esc", "cancel")),

			MaxWidth: 60,
		}, currentStyles.DimStyle.Render("(no pools configured)"), image.Rect(0, 0, m.width, m.height))
		return dialog
	}

	currentPool := ""
	if m.agent != nil {
		if m.modelSelect.target.Kind == agent.ModelPoolSelectorTargetSubAgentTask {
			currentPool = m.modelSelect.currentPool
		} else if m.modelSelect.target.Kind == agent.ModelPoolSelectorTargetAgentOverride {
			if current, ok := m.agent.AgentOverridePoolName(m.modelSelect.target.AgentName); ok {
				currentPool = current
			} else if len(m.modelSelect.poolNames) > 0 {
				currentPool = m.modelSelect.poolNames[0]
			}
		} else {
			currentPool = m.agent.MainModelPoolName()
		}
	}

	m.modelSelect.currentPool = currentPool
	hints := modelSelectIdleHint()
	if m.modelSelect.filterFocused {
		hints = modelSelectFilterHint()
	}
	prefix := renderFilterLine(m.modelSelect.filter, m.modelSelect.filterFocused, "", max(dialogContentWidth(min(m.width-1, 60)), 1))
	if len(m.modelSelect.filteredItems()) == 0 {
		prefix += "\nNo matching pools"
	}
	overlayCfg := OverlayConfig{
		Title:       modelSelectTitle(m.modelSelect.target),
		Hint:        hints,
		CompactHint: hintLine(hint("Enter", "select"), hint("Esc", "close")),
		MaxWidth:    60,
	}

	if m.modelSelect.filterFocused {
		overlayCfg.CompactHint = modelSelectFilterHint()
	}
	if len(m.modelSelect.filteredItems()) == 0 {
		overlayCfg.Hint = hintLine(hint("/", "filter"), hint("Esc", "close"))
		if m.modelSelect.filterFocused {
			overlayCfg.Hint = hintLine(hint("type", "filter"), hint("Esc", "clear"))
		}
		overlayCfg.CompactHint = overlayCfg.Hint
	}

	extraKey := strings.Join(m.modelSelect.poolNames, ",") + "|" + currentPool + "|" + string(m.modelSelect.target.Kind) + "|" + strings.TrimSpace(m.modelSelect.target.AgentName) + "|" + strings.TrimSpace(m.modelSelect.target.TaskID) + "|" + m.modelSelect.filter + "|" + hints
	maxVisible := m.modelSelectMaxVisible()

	return m.modelSelect.selector.Render(
		m,
		overlayCfg,
		prefix,
		1,
		maxVisible,
		extraKey,
		func(list *overlaylist.List) {
			list.SetItems(m.modelSelect.filteredItems())
			list.SetCursor(m.modelSelect.poolCursor)
		},
		image.Rect(0, 0, m.width, m.height),
	)
}

func (m *Model) modelSelectMaxVisible() int {
	maxVisible := max(m.height/2-5, 3)
	return maxVisible
}

func buildModelSelectItems(poolNames []string, currentPool string) []overlaylist.Item {
	items := make([]overlaylist.Item, 0, len(poolNames))
	for _, name := range poolNames {
		items = append(items, overlaylist.Item{ID: name, Label: name, Selected: name == currentPool})
	}
	return items
}

func modelSelectTitle(target agent.ModelPoolSelectorTarget) string {
	if target.Kind == agent.ModelPoolSelectorTargetSubAgentTask {
		return fmt.Sprintf("Task %s Model Pool", strings.TrimSpace(target.TaskID))
	}
	if target.Kind == agent.ModelPoolSelectorTargetAgentOverride {
		if strings.TrimSpace(target.AgentName) == "" {
			return "Agent Model Pool"
		}
		return fmt.Sprintf("%s Model Pool", target.AgentName)
	}
	return "Main Role Model Pool"
}
