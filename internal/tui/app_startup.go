package tui

import (
	"fmt"
	"strings"

	tea "github.com/keakon/bubbletea/v2"
)

// RuntimeStartupResultMsg reports whether local runtime wiring completed.
type RuntimeStartupResultMsg struct {
	Err error
}

type runtimeStartupState struct {
	pending bool
	failed  bool
	err     string
}

// SetRuntimeStartupPending keeps input delivery and agent event subscription
// closed until local runtime wiring has installed its request readiness gates.
func (m *Model) SetRuntimeStartupPending() {
	m.runtimeStartup = runtimeStartupState{pending: true}
}

// SetRuntimeStartupKickoff signals the runtime owner after the first view renders.
func (m *Model) SetRuntimeStartupKickoff(cmd tea.Cmd) {
	m.runtimeStartupKickoff = cmd
}

func (m *Model) runtimeStartupBlocked() bool {
	return m.runtimeStartup.pending || m.runtimeStartup.failed
}

func (m *Model) notifyRuntimeStartupBlocked() tea.Cmd {
	if m.runtimeStartup.failed {
		return m.enqueueToast(fmt.Sprintf("Runtime startup failed: %s; the requested action was not applied", m.runtimeStartup.err), "error")
	}
	return m.enqueueToast("Chord is still starting; try again when ready.", "info")
}

func (m *Model) restoreSelectorWithStartupBlockedToast(prevMode Mode) tea.Cmd {
	cmd := m.restoreModeWithIME(prevMode)
	m.recalcViewportSize()
	cmds := []tea.Cmd{cmd, m.notifyRuntimeStartupBlocked()}
	if prevMode == ModeInsert {
		cmds = append(cmds, m.input.Focus())
	}
	return tea.Batch(cmds...)
}

func (m *Model) handleRuntimeStartupResult(msg RuntimeStartupResultMsg) tea.Cmd {
	if !m.runtimeStartup.pending {
		return nil
	}
	m.runtimeStartup.pending = false
	m.runtimeStartup.failed = msg.Err != nil
	m.runtimeStartup.err = ""
	m.runtimeStartupKickoff = nil
	m.invalidateDrawCaches()
	if msg.Err == nil {
		cmds := []tea.Cmd{waitForConfirmRequest(m.confirmCh)}
		if m.agent != nil {
			cmds = append(cmds, waitForAgentEvent(m.agent.Events()))
		}
		return tea.Batch(cmds...)
	}
	m.runtimeStartup.err = strings.TrimSpace(msg.Err.Error())
	return m.enqueueToast(fmt.Sprintf("Runtime startup failed: %s; the draft remains unsent", m.runtimeStartup.err), "error")
}
