package tui

import (
	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/agent"
)

func (m *Model) yoloEnabled() bool {
	if m == nil || m.agent == nil {
		return false
	}
	reporter, ok := m.agent.(agent.YoloController)
	if !ok {
		return false
	}
	return reporter.YoloEnabled()
}

func (m *Model) maybeYoloShortcut(key string) (bool, tea.Cmd) {
	next := "on"
	if m.yoloEnabled() {
		next = "off"
	}
	return m.sendSlashShortcut(key, m.keyMap.Yolo, "/yolo "+next)
}
