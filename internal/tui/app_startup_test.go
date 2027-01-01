package tui

import (
	"errors"
	"strings"
	"testing"

	tea "github.com/keakon/bubbletea/v2"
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
					if strings.Contains(toast.Message, "no request was sent") {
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
