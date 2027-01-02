package tui

import (
	"errors"
	"strings"
	"testing"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/agent"
)

func TestRuntimeStartupDefersSubmitUntilReady(t *testing.T) {
	backend := &sessionControlAgent{}
	m := NewModelWithSize(backend, 80, 24)
	m.mode = ModeInsert
	m.SetRuntimeStartupPending()
	if view := m.View(); !strings.Contains(view.Content, "Starting runtime...") {
		t.Fatalf("pending startup status missing from view:\n%s", view.Content)
	}
	m.input.SetValue("hello")
	m.input.SyncHeight()

	for _, key := range []tea.Key{
		{Code: tea.KeyEnter},
		{Code: tea.KeyEnter, Mod: tea.ModAlt},
	} {
		_ = m.handleInsertKey(tea.KeyPressMsg(key))
		if got := len(backend.submittedInputs); got != 0 {
			t.Fatalf("submitted input count while runtime is pending = %d, want 0", got)
		}
		if got := m.input.Value(); got != "hello" {
			t.Fatalf("composer after pending submit = %q, want preserved draft", got)
		}
	}

	m.Update(RuntimeStartupResultMsg{})
	if view := m.View(); strings.Contains(view.Content, "Starting runtime...") {
		t.Fatalf("runtime startup status remained visible after readiness:\n%s", view.Content)
	}
	_ = m.handleInsertKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))

	if got := len(backend.submittedInputs); got != 1 {
		t.Fatalf("submitted input count after runtime is ready = %d, want 1", got)
	}
	if got := backend.submittedInputs[0].Content; got != "hello" {
		t.Fatalf("submitted input = %q, want %q", got, "hello")
	}
}

func TestRuntimeStartupFailureKeepsDraftUnsent(t *testing.T) {
	backend := &sessionControlAgent{}
	m := NewModelWithSize(backend, 80, 24)
	m.mode = ModeInsert
	m.SetRuntimeStartupPending()
	m.input.SetValue("keep this")
	m.input.SyncHeight()
	m.Update(RuntimeStartupResultMsg{Err: errors.New("startup failed")})

	_ = m.handleInsertKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))

	if got := len(backend.submittedInputs); got != 0 {
		t.Fatalf("submitted input count after startup failure = %d, want 0", got)
	}
	if got := m.input.Value(); got != "keep this" {
		t.Fatalf("composer after startup failure = %q, want preserved draft", got)
	}
	if !m.runtimeStartupBlocked() {
		t.Fatal("runtime failure did not keep input delivery blocked")
	}
	if view := m.View(); !strings.Contains(view.Content, "Runtime startup failed") {
		t.Fatalf("runtime startup failure status missing from view:\n%s", view.Content)
	}
}

func TestRuntimeStartupShortcutsStayBlockedUntilReady(t *testing.T) {
	backend := &sessionControlAgent{}
	m := NewModelWithSize(backend, 80, 24)
	m.SetRuntimeStartupPending()

	handled, cmd := m.maybeYoloShortcut(m.keyMap.Yolo[0])
	if !handled {
		t.Fatal("Yolo shortcut did not consume its binding")
	}
	if cmd == nil {
		t.Fatal("Yolo shortcut did not return the startup-blocked toast command")
	}
	if got := len(backend.submittedInputs); got != 0 {
		t.Fatalf("shortcut submitted input while runtime is pending: %d", got)
	}
}

func TestRuntimeStartupBlocksNormalMCPSelection(t *testing.T) {
	backend := &sessionControlAgent{}
	m := NewModelWithSize(backend, 80, 24)
	m.mode = ModeNormal
	m.SetRuntimeStartupPending()

	cmd := m.handleNormalKey(tea.KeyPressMsg(tea.Key{Text: m.keyMap.MCP[0]}))

	if cmd == nil {
		t.Fatal("MCP shortcut did not return the startup-blocked toast command")
	}
	if m.mode == ModeMCPSelect {
		t.Fatal("MCP selector opened while runtime was pending")
	}
	if len(backend.submittedInputs) != 0 {
		t.Fatalf("MCP selection submitted input while runtime was pending: %d", len(backend.submittedInputs))
	}
}

func TestRuntimeStartupBlocksServiceTierShortcut(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail bool
	}{
		{name: "pending"},
		{name: "failed", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &sessionControlAgent{}
			m := NewModelWithSize(backend, 80, 24)
			m.SetRuntimeStartupPending()
			if tc.fail {
				m.Update(RuntimeStartupResultMsg{Err: errors.New("startup failed")})
			}

			handled, cmd := m.maybeServiceTierShortcut(m.keyMap.ServiceTier[0])
			if !handled {
				t.Fatal("service tier shortcut did not consume its binding")
			}
			if len(backend.sentMessages) != 0 {
				t.Fatalf("service tier shortcut sent input while runtime was blocked: %#v", backend.sentMessages)
			}
			if tc.fail {
				// The startup-failure toast is already active, so the blocked
				// shortcut feedback is queued behind it instead of returning a cmd.
				found := false
				for _, toast := range m.toastQueue {
					if strings.Contains(toast.Message, "the requested action was not applied") {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("blocked service tier shortcut did not queue startup-failure feedback: %#v", m.toastQueue)
				}
			} else if cmd == nil {
				t.Fatal("service tier shortcut did not return the startup-blocked toast command")
			}
		})
	}
}

func TestRuntimeStartupBlocksRoleSwitchShortcut(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail bool
	}{
		{name: "pending"},
		{name: "failed", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &sessionControlAgent{availableRoles: []string{"builder", "planner"}, currentRole: "builder"}
			m := NewModelWithSize(backend, 80, 24)
			m.SetRuntimeStartupPending()
			if tc.fail {
				m.Update(RuntimeStartupResultMsg{Err: errors.New("startup failed")})
			}

			cmd := m.handleSwitchRole()
			if backend.currentRole != "builder" {
				t.Fatalf("currentRole = %q, want builder", backend.currentRole)
			}
			if tc.fail {
				found := false
				for _, toast := range m.toastQueue {
					if strings.Contains(toast.Message, "the requested action was not applied") {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("blocked role switch did not queue startup-failure feedback: %#v", m.toastQueue)
				}
			} else if cmd == nil {
				t.Fatal("blocked role switch did not return the startup-blocked toast command")
			}
		})
	}
}

func TestRuntimeStartupBlocksRoleSelectorOpenAndConfirm(t *testing.T) {
	backend := &sessionControlAgent{availableRoles: []string{"builder", "planner"}, currentRole: "builder"}
	m := NewModelWithSize(backend, 80, 24)
	m.openRoleSelect()
	if m.mode != ModeRoleSelect {
		t.Fatalf("mode = %v, want ModeRoleSelect after open", m.mode)
	}
	m.SetRuntimeStartupPending()
	m.roleSelect.cursor = 1

	cmd := m.selectRoleAtCursor()
	if cmd == nil {
		t.Fatal("blocked role selection did not return the startup-blocked toast command")
	}
	if backend.currentRole != "builder" {
		t.Fatalf("currentRole = %q, want builder", backend.currentRole)
	}
	if m.mode == ModeRoleSelect {
		t.Fatal("role selector stayed open after startup-blocked confirm")
	}

	m2 := NewModelWithSize(backend, 80, 24)
	m2.SetRuntimeStartupPending()
	cmd = m2.openRoleSelect()
	if cmd == nil {
		t.Fatal("role selector open did not return the startup-blocked toast command")
	}
	if m2.mode == ModeRoleSelect {
		t.Fatal("role selector opened while runtime startup was pending")
	}
}

func TestRuntimeStartupBlocksModelSelection(t *testing.T) {
	backend := &sessionControlAgent{mainModelPoolNames: []string{"default", "fast"}, mainModelPool: "default"}
	m := NewModelWithSize(backend, 80, 24)
	m.openModelSelect()
	if m.mode != ModeModelSelect {
		t.Fatalf("mode = %v, want ModeModelSelect after open", m.mode)
	}
	m.SetRuntimeStartupPending()
	if m.modelSelect.selector.list != nil {
		m.modelSelect.selector.list.SetCursor(1)
	}
	m.modelSelect.poolCursor = 1

	cmd := m.selectPoolAtCursor()
	if cmd == nil {
		t.Fatal("blocked model selection did not return the startup-blocked toast command")
	}
	if len(m.pendingPoolSwitches) != 0 {
		t.Fatalf("pending pool switches = %#v, want none", m.pendingPoolSwitches)
	}
	if m.mode == ModeModelSelect {
		t.Fatal("model selector stayed open after startup-blocked confirm")
	}

	m2 := NewModelWithSize(backend, 80, 24)
	m2.SetRuntimeStartupPending()
	if cmd := m2.openModelSelect(); cmd == nil {
		t.Fatal("model selector open did not return the startup-blocked toast command")
	}
	if m2.mode == ModeModelSelect {
		t.Fatal("model selector opened while runtime startup was pending")
	}

	m3 := NewModelWithSize(backend, 80, 24)
	m3.SetRuntimeStartupPending()
	if cmd := m3.switchModelPoolNow(agent.ModelPoolSelectorTarget{Kind: agent.ModelPoolSelectorTargetMainRole}, "fast"); cmd == nil {
		t.Fatal("model pool switch did not return the startup-blocked toast command")
	}
	if len(m3.pendingPoolSwitches) != 0 {
		t.Fatalf("pending pool switches after direct switch = %#v, want none", m3.pendingPoolSwitches)
	}
}

func TestRuntimeStartupIgnoresDuplicateResult(t *testing.T) {
	backend := &sessionControlAgent{}
	m := NewModelWithSize(backend, 80, 24)
	m.SetRuntimeStartupPending()
	m.Update(RuntimeStartupResultMsg{})

	if _, cmd := m.Update(RuntimeStartupResultMsg{}); cmd != nil {
		t.Fatalf("duplicate success result returned command %T, want nil", cmd)
	}
	if _, cmd := m.Update(RuntimeStartupResultMsg{Err: errors.New("late startup failure")}); cmd != nil {
		t.Fatalf("late failure result returned command %T, want nil", cmd)
	}
	if m.runtimeStartupBlocked() {
		t.Fatal("late startup result re-blocked a ready model")
	}
	if view := m.View(); strings.Contains(view.Content, "Runtime startup failed") {
		t.Fatalf("late failure was applied after readiness:\n%s", view.Content)
	}
}
