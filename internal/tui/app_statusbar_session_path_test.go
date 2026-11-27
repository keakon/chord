package tui

import (
	"reflect"
	"strings"
	"testing"

	tea "github.com/keakon/bubbletea/v2"
	"github.com/keakon/x/ansi"

	"github.com/keakon/chord/internal/agent"
)

type sessionDirStatusAgent struct {
	*sessionControlAgent
	dir string
}

func (a *sessionDirStatusAgent) SessionDir() string { return a.dir }

func statusSessionPathModel(dir, sessionID string) (*Model, int, int) {
	backend := &sessionDirStatusAgent{
		sessionControlAgent: &sessionControlAgent{sessionSummary: &agent.SessionSummary{ID: sessionID}},
		dir:                 dir,
	}
	m := NewModelWithSize(backend, 160, 40)
	m.workingDir = "/home/user/projects/myapp"
	m.layout = m.generateLayout(m.width, m.height)
	_ = m.renderStatusBar()
	return &m, m.statusSession.startX + 2, m.layout.status.Min.Y
}

func clipboardCopyResult(t *testing.T, cmd tea.Cmd) clipboardWriteResultMsg {
	t.Helper()
	if cmd == nil {
		t.Fatal("expected a clipboard command")
	}
	msg := cmd()
	v := reflect.ValueOf(msg)
	if v.Kind() != reflect.Slice || v.Len() != 2 {
		t.Fatalf("copy command msg = %T, want 2-command sequence", msg)
	}
	return v.Index(1).Call(nil)[0].Interface().(clipboardWriteResultMsg)
}

func TestRightClickSIDCopiesFullSessionPath(t *testing.T) {
	sessionDir := "/Users/keakon/.local/state/chord/sessions/HOME-Workspace-chord/20261127180644371"
	m, x, y := statusSessionPathModel(sessionDir, "20261127180644371")

	var copied string
	previous := clipboardWriteAll
	clipboardWriteAll = func(text string) error {
		copied = text
		return nil
	}
	t.Cleanup(func() { clipboardWriteAll = previous })

	_, cmd := m.Update(tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseRight})
	result := clipboardCopyResult(t, cmd)
	if result.err != nil || result.success != "Session path copied to clipboard" {
		t.Fatalf("clipboard result = %+v, want successful session path copy", result)
	}
	if copied != sessionDir {
		t.Fatalf("copied %q, want full session path %q", copied, sessionDir)
	}
}

func TestRightClickOutsideSIDDoesNotCopySessionPath(t *testing.T) {
	const sessionDir = "/Users/keakon/.local/state/chord/sessions/HOME-Workspace-chord/20261127180644371"
	m, _, y := statusSessionPathModel(sessionDir, "20261127180644371")
	if m.statusPath.display == "" {
		t.Fatal("expected status path to render")
	}
	pathX := m.statusPath.startX + min(2, ansi.StringWidth(m.statusPath.display)-1)

	_, cmd := m.Update(tea.MouseClickMsg{X: pathX, Y: y, Button: tea.MouseRight})
	if cmd != nil {
		t.Fatal("right click on the working directory should not copy anything")
	}
	_, cmd = m.Update(tea.MouseClickMsg{X: 0, Y: y, Button: tea.MouseRight})
	if cmd != nil {
		t.Fatal("right click outside status copy targets should not copy anything")
	}
}

func TestRightClickSIDWithoutSessionDirDoesNotWriteEmptyClipboard(t *testing.T) {
	m, x, y := statusSessionPathModel("", "20261127180644371")

	writes := 0
	previous := clipboardWriteAll
	clipboardWriteAll = func(string) error {
		writes++
		return nil
	}
	t.Cleanup(func() { clipboardWriteAll = previous })

	_, cmd := m.Update(tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseRight})
	if cmd != nil {
		t.Fatal("right click without a session directory should not copy")
	}
	if writes != 0 {
		t.Fatalf("clipboard writes = %d, want 0", writes)
	}
}

func TestRightClickSIDDoesNotDisturbSessionIDDoubleClick(t *testing.T) {
	const sessionDir = "/Users/keakon/.local/state/chord/sessions/HOME-Workspace-chord/20261127180644371"
	m, x, y := statusSessionPathModel(sessionDir, "20261127180644371")

	updated, cmd := m.Update(tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseRight})
	if cmd == nil {
		t.Fatal("right click should copy the session path")
	}
	m = updated.(*Model)

	updated, cmd = m.Update(tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseLeft})
	if cmd != nil {
		t.Fatal("first left click should not copy the session id")
	}
	m = updated.(*Model)
	_, cmd = m.Update(tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseLeft})
	result := clipboardCopyResult(t, cmd)
	if !strings.HasPrefix(result.success, "Session ID") {
		t.Fatalf("double click copied %q, want the session id", result.success)
	}
}
