package tui

import (
	"slices"
	"strings"
	"testing"

	tea "github.com/keakon/bubbletea/v2"
	"github.com/keakon/x/ansi"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/tui/terminaltext"
	"github.com/keakon/chord/internal/workflow"
)

func TestSlashCompletionTabCompletesWithoutSubmitting(t *testing.T) {
	backend := &sessionControlAgent{
		currentRole:    "builder",
		availableRoles: []string{"builder", "planner"},
	}
	m := NewModel(backend)
	m.mode = ModeInsert
	m.input.SetValue("/exp")

	cmd := m.handleInsertKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyTab}))
	if cmd != nil {
		t.Fatal("Tab should not submit while slash completion is visible")
	}
	if got := m.input.Value(); got != "/export " {
		t.Fatalf("input value after Tab = %q, want /export<space>", got)
	}
	if got := len(backend.sentMessages); got != 0 {
		t.Fatalf("SendUserMessage() calls = %d, want 0", got)
	}
	if got := backend.currentRole; got != "builder" {
		t.Fatalf("Tab changed role while completing a slash command, currentRole = %q", got)
	}
}

type workflowTestAgent struct {
	sessionControlAgent
	started       []string
	refreshCalls  int
	snapshotCalls int
	refreshed     []workflow.Candidate
	disabled      bool
	reruns        int
}

func (a *workflowTestAgent) CanRunWorkflow() bool { return !a.disabled }
func (a *workflowTestAgent) RefreshWorkflowNames() error {
	a.refreshCalls++
	return nil
}
func (a *workflowTestAgent) SavedWorkflowCandidates() []workflow.Candidate {
	a.snapshotCalls++
	if a.refreshCalls > 0 && a.refreshed != nil {
		return a.refreshed
	}
	return []workflow.Candidate{{Ref: "global:review"}, {Ref: "project:review", PendingReview: true}}
}
func (*workflowTestAgent) WorkflowFileRef(path string) string {
	if path == "/project/.chord/workflows/review.yaml" {
		return "project:review"
	}
	return ""
}
func (a *workflowTestAgent) RerunWorkflowFromUser() (string, error) {
	a.reruns++
	return "wf-2", nil
}
func (a *workflowTestAgent) StartSavedWorkflow(ref string) (string, error) {
	a.started = append(a.started, ref)
	return "wf-1", nil
}

func TestWorkflowCompletionSelectThenSubmit(t *testing.T) {
	a := &workflowTestAgent{
		currentRole:    "builder",
		availableRoles: []string{"builder", "planner"},
	}
	m := NewModel(a)
	m.mode = ModeInsert
	m.input.SetValue("/workflow")
	key := func(code rune) tea.Cmd { return m.handleInsertKey(tea.KeyPressMsg(tea.Key{Code: code})) }
	if got := m.getSlashCompletions("/workf"); len(got) != 1 || got[0].Desc != "select a saved workflow" {
		t.Fatalf("workflow command: %v", got)
	}
	if got := m.getSlashCompletions("/workflow"); len(got) != 2 || strings.TrimSpace(slashCompletionLine(got[0])) != "/workflow global:review" || strings.TrimSpace(slashCompletionLine(got[1])) != "/workflow project:review  pending review" {
		t.Fatalf("scope choices: %v", got)
	}
	m.input.SetValue("/workflow rev")
	key(tea.KeyDown)
	key(tea.KeyTab)
	if got := m.input.Value(); got != "/workflow project:review " || len(a.started) != 0 {
		t.Fatalf("tab: %q starts=%v", got, a.started)
	}
	if drop, _ := m.slashCompletionOverlay(); drop != "" {
		t.Fatalf("workflow completion remains open after accepting choice:\n%s", drop)
	}
	key(tea.KeyTab)
	if got := a.currentRole; got != "planner" {
		t.Fatalf("Tab after accepting workflow should switch role, currentRole = %q", got)
	}
	cmd := key(tea.KeyEnter)
	if cmd == nil {
		t.Fatal("no execution command")
	}
	execWorkflowTestCmd(cmd)
	if len(a.started) != 1 || a.started[0] != "project:review" {
		t.Fatalf("starts: %v", a.started)
	}
}

func TestWorkflowCatalogRefreshRunsAsynchronously(t *testing.T) {
	a := &workflowTestAgent{}
	m := NewModel(a)
	m.mode = ModeInsert
	m.input.SetValue("/workflo")
	cmd := m.handleInsertKey(tea.KeyPressMsg(tea.Key{Code: 'w', Text: "w"}))
	if a.refreshCalls != 0 {
		t.Fatal("workflow catalog refreshed synchronously in the input update path")
	}
	if cmd == nil {
		t.Fatal("no workflow catalog refresh command returned")
	}
	execWorkflowTestCmd(cmd)
	if a.refreshCalls != 1 {
		t.Fatalf("refresh calls = %d, want 1 after command execution", a.refreshCalls)
	}
}

func TestWorkflowEnterUsesDrawnChoiceAfterRefresh(t *testing.T) {
	for _, tc := range []struct {
		name   string
		redraw bool
		input  string
		want   string
	}{
		{"before new frame", false, "", "global:review"},
		{"after new frame", true, "", "global:build"},
		{"new query", false, "/workflow b", "global:build"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &workflowTestAgent{refreshed: []workflow.Candidate{{Ref: "global:build"}}}
			m := NewModelWithSize(a, 100, 30)
			m.mode = ModeInsert
			m.input.SetValue("/workflow")
			if view := terminaltext.StripANSI(m.View().Content); !strings.Contains(view, "/workflow global:review") {
				t.Fatalf("workflow menu was not drawn:\n%s", view)
			}
			_, _ = m.Update(m.refreshWorkflowNames()())
			if tc.redraw {
				_ = m.View()
			}
			if tc.input != "" {
				m.input.SetValue(tc.input)
			}
			cmd := m.handleInsertKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))
			if cmd == nil {
				t.Fatal("Enter did not start a workflow")
			}
			execWorkflowTestCmd(cmd)
			if len(a.started) != 1 || a.started[0] != tc.want {
				t.Fatalf("started %v, want %s", a.started, tc.want)
			}
			if a.snapshotCalls != 2 {
				t.Fatalf("candidate snapshots = %d, want one at startup and one at refresh", a.snapshotCalls)
			}
		})
	}
}

func TestWorkflowDisabledKeepsCustomCommand(t *testing.T) {
	a := &workflowTestAgent{disabled: true}
	m := NewModel(a)
	m.mode = ModeInsert
	m.SetCustomCommands([]CustomCommand{{Cmd: "/workflow", Desc: "Custom instructions"}})
	m.input.SetValue("/workf")
	_ = m.handleInsertKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))
	if len(a.started) != 0 || a.refreshCalls != 0 || len(a.submittedInputs) != 1 ||
		len(a.submittedInputs[0].Parts) != 1 || a.submittedInputs[0].Parts[0].Text != "/workflow" {
		t.Fatalf("custom command not submitted: workflow=%v, refreshes=%d, inputs=%+v", a.started, a.refreshCalls, a.submittedInputs)
	}
}

func TestWorkflowEnterRunsHighlightedChoice(t *testing.T) {
	for _, tc := range []struct {
		input    string
		selected int
		want     string
	}{
		{"/workflow", 0, "global:review"},
		{"/workflow", 1, "project:review"},
		{"/workflow rev", 1, "project:review"},
		{"/workflow project:r", 1, "project:review"},
		{"/workflow missing", 0, ""},
	} {
		a := &workflowTestAgent{}
		m := NewModel(a)
		m.mode = ModeInsert
		m.input.SetValue(tc.input)
		m.slashCompleteSelected = tc.selected
		if cmd := m.handleInsertKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter})); cmd != nil && tc.want != "" {
			execWorkflowTestCmd(cmd)
		}
		if tc.want == "" {
			if len(a.started) != 0 || m.activeToast == nil || m.input.Value() != tc.input {
				t.Fatalf("unmatched %q: %v", tc.input, a.started)
			}
		} else if len(a.started) != 1 || a.started[0] != tc.want {
			t.Errorf("%q, selected %d: started %v, want %q", tc.input, tc.selected, a.started, tc.want)
		}
	}
}

func TestWorkflowFileWriteNotice(t *testing.T) {
	const path = "/project/.chord/workflows/review.yaml"
	for _, tc := range []struct {
		name    string
		status  message.ToolResultStatus
		created bool
		writes  []message.TrackedFileState
		want    string
	}{
		{tools.NameWrite, message.ToolStatusSuccess, true, []message.TrackedFileState{{Path: path, Exists: true}}, "Created workflow project:review · not run"},
		{tools.NameEdit, message.ToolStatusSuccess, false, []message.TrackedFileState{{Path: path, Exists: true}}, "Saved workflow project:review · not run"},
		{tools.NameApplyPatch, message.ToolStatusError, false, []message.TrackedFileState{{Path: path, Exists: true}}, "Saved workflow project:review · not run"},
		{tools.NameWrite, message.ToolStatusError, false, nil, ""},
		{tools.NameWrite, message.ToolStatusSuccess, true, []message.TrackedFileState{{Path: "/tmp/review.yaml", Exists: true}}, ""},
	} {
		m := NewModel(&workflowTestAgent{})
		m.handleToolAgentEvent(agent.ToolCallStartEvent{ID: "write", Name: tc.name, ArgsJSON: `{}`})
		m.handleToolAgentEvent(agent.ToolResultEvent{CallID: "write", Name: tc.name, Status: tc.status, FileCreated: tc.created, FileState: &message.ToolFileState{Writes: tc.writes}})
		var got string
		if m.activeToast != nil {
			got = m.activeToast.Message
		}
		if got != tc.want {
			t.Errorf("%s (%s): got %q, want %q", tc.name, tc.status, got, tc.want)
		}
	}
}

func execWorkflowTestCmd(cmd tea.Cmd) {
	if batch, ok := cmd().(tea.BatchMsg); ok {
		for _, c := range batch {
			if c != nil {
				execWorkflowTestCmd(c)
			}
		}
	}
}

func TestSlashCompletionEnterCompletesSelectedCommandAndSubmitsIt(t *testing.T) {
	backend := &sessionControlAgent{}
	m := NewModel(backend)
	m.mode = ModeInsert
	m.input.SetValue("/r")

	matches := m.getSlashCompletions(m.input.Value())
	if len(matches) < 3 || matches[0].Cmd != "/resume" || matches[1].Cmd != "/role" || matches[2].Cmd != "/rules" {
		t.Fatalf("matches = %#v, want /resume then /role then /rules", matches)
	}

	_ = m.handleInsertKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))

	if backend.resumeCalls != 1 {
		t.Fatalf("ResumeSession() calls = %d, want 1", backend.resumeCalls)
	}
	if got := m.input.Value(); got != "" {
		t.Fatalf("input value after Enter = %q, want empty", got)
	}
}

func TestSlashCompletionEnterSubmitsHighlightedCommandAfterFilter(t *testing.T) {
	backend := &sessionControlAgent{}
	m := NewModel(backend)
	m.mode = ModeInsert
	m.SetCustomCommands([]CustomCommand{{Cmd: "/review", Desc: "review changes"}})
	m.input.SetValue("/")

	matches := m.getSlashCompletions("/")
	if len(matches) < 2 || matches[len(matches)-1].Cmd != "/review" {
		t.Fatalf("full matches = %#v, want custom /review last", matches)
	}

	_ = m.handleInsertKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyUp}))
	if m.slashCompleteSelected != len(matches)-1 {
		t.Fatalf("selected after Up = %d, want %d", m.slashCompleteSelected, len(matches)-1)
	}

	_ = m.handleInsertKey(tea.KeyPressMsg(tea.Key{Code: 'r', Text: "r"}))
	if got := m.input.Value(); got != "/r" {
		t.Fatalf("input after r = %q, want /r", got)
	}
	filtered := m.getSlashCompletions("/r")
	highlighted := filtered[clampSlashCompleteSelected(m.slashCompleteSelected, len(filtered))]
	if highlighted.Cmd != "/review" {
		t.Fatalf("highlighted = %q, want /review (matches %#v, selected %d)", highlighted.Cmd, filtered, m.slashCompleteSelected)
	}

	_ = m.handleInsertKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))

	if backend.resumeCalls != 0 {
		t.Fatalf("ResumeSession() calls = %d, want 0", backend.resumeCalls)
	}
	if len(backend.sentMessages) != 0 {
		t.Fatalf("sentMessages = %#v, want none", backend.sentMessages)
	}
	if len(backend.submittedInputs) != 1 || len(backend.submittedInputs[0].Parts) != 1 || backend.submittedInputs[0].Parts[0].Text != "/review" {
		t.Fatalf("submitted inputs = %#v, want [/review]", backend.submittedInputs)
	}
	if got := m.input.Value(); got != "" {
		t.Fatalf("input value after Enter = %q, want empty", got)
	}
}

func TestSlashCompletionEnterSubmitsExactCommand(t *testing.T) {
	backend := &sessionControlAgent{}
	m := NewModel(backend)
	m.mode = ModeInsert
	m.input.SetValue("/resume")

	_ = m.handleInsertKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))

	if backend.resumeCalls != 1 {
		t.Fatalf("ResumeSession() calls = %d, want 1", backend.resumeCalls)
	}
	if got := m.input.Value(); got != "" {
		t.Fatalf("input value after submit = %q, want empty", got)
	}
}

func TestSlashCompletionRendersCustomCommandScopeInline(t *testing.T) {
	m := NewModelWithSize(&sessionControlAgent{}, 100, 30)
	m.SetCustomCommands([]CustomCommand{{Cmd: "/commit", Desc: "Verify, document, and commit.", Scope: "project"}})

	plain := terminaltext.StripANSI(m.renderSlashCompletionDropdown("/com"))
	if !strings.Contains(plain, "/commit  [project] Verify, document, and commit.") {
		t.Fatalf("slash completion missing inline custom command scope and description:\n%s", plain)
	}
	if strings.Contains(plain, "scope: project") {
		t.Fatalf("slash completion should not render custom command scope on a separate line:\n%s", plain)
	}
}

func TestServiceTierShortcutSendsToggleCommand(t *testing.T) {
	backend := &sessionControlAgent{}
	m := NewModel(backend)
	m.mode = ModeInsert

	_ = m.handleNormalKey(tea.KeyPressMsg(tea.Key{Code: 'r', Mod: tea.ModCtrl}))
	if len(backend.sentMessages) != 1 || backend.sentMessages[0] != "/tier fast" {
		t.Fatalf("sentMessages = %#v, want [/tier fast]", backend.sentMessages)
	}

	backend.serviceTierEnabled = true
	m.mode = ModeNormal
	_ = m.handleNormalKey(tea.KeyPressMsg(tea.Key{Code: 'r', Mod: tea.ModCtrl}))
	if len(backend.sentMessages) != 2 || backend.sentMessages[1] != "/tier slow" {
		t.Fatalf("sentMessages = %#v, want second /tier slow", backend.sentMessages)
	}
}

func TestServiceTierShortcutRotatesOnlySupportedTiers(t *testing.T) {
	t.Run("standard only and already standard", func(t *testing.T) {
		backend := &sessionControlAgent{supportedServiceTiers: []config.ServiceTier{config.ServiceTierStandard}}
		m := NewModel(backend)
		m.mode = ModeInsert

		cmd := m.handleNormalKey(tea.KeyPressMsg(tea.Key{Code: 'r', Mod: tea.ModCtrl}))
		if len(backend.sentMessages) != 0 {
			t.Fatalf("sentMessages = %#v, want none", backend.sentMessages)
		}
		if cmd == nil {
			t.Fatal("single-tier shortcut did not return a feedback command")
		}
	})

	t.Run("standard only with unsupported requested tier", func(t *testing.T) {
		backend := &sessionControlAgent{
			serviceTier:           config.ServiceTierFast,
			effectiveServiceTier:  config.ServiceTierStandard,
			supportedServiceTiers: []config.ServiceTier{config.ServiceTierStandard},
		}
		m := NewModel(backend)
		m.mode = ModeInsert

		_ = m.handleNormalKey(tea.KeyPressMsg(tea.Key{Code: 'r', Mod: tea.ModCtrl}))
		if len(backend.sentMessages) != 1 || backend.sentMessages[0] != "/tier standard" {
			t.Fatalf("sentMessages = %#v, want [/tier standard]", backend.sentMessages)
		}
	})

	t.Run("standard and fast", func(t *testing.T) {
		backend := &sessionControlAgent{supportedServiceTiers: []config.ServiceTier{config.ServiceTierStandard, config.ServiceTierFast}}
		m := NewModel(backend)
		m.mode = ModeInsert

		_ = m.handleNormalKey(tea.KeyPressMsg(tea.Key{Code: 'r', Mod: tea.ModCtrl}))
		if len(backend.sentMessages) != 1 || backend.sentMessages[0] != "/tier fast" {
			t.Fatalf("sentMessages = %#v, want [/tier fast]", backend.sentMessages)
		}

		backend.serviceTier = config.ServiceTierFast
		m.mode = ModeNormal
		_ = m.handleNormalKey(tea.KeyPressMsg(tea.Key{Code: 'r', Mod: tea.ModCtrl}))
		if len(backend.sentMessages) != 2 || backend.sentMessages[1] != "/tier standard" {
			t.Fatalf("sentMessages = %#v, want second /tier standard", backend.sentMessages)
		}
	})

	t.Run("standard and slow skips unsupported fast", func(t *testing.T) {
		backend := &sessionControlAgent{supportedServiceTiers: []config.ServiceTier{config.ServiceTierStandard, config.ServiceTierSlow}}
		m := NewModel(backend)
		m.mode = ModeInsert

		_ = m.handleNormalKey(tea.KeyPressMsg(tea.Key{Code: 'r', Mod: tea.ModCtrl}))
		if len(backend.sentMessages) != 1 || backend.sentMessages[0] != "/tier slow" {
			t.Fatalf("sentMessages = %#v, want [/tier slow]", backend.sentMessages)
		}
	})

	t.Run("standard fast ultrafast slow", func(t *testing.T) {
		backend := &sessionControlAgent{supportedServiceTiers: []config.ServiceTier{config.ServiceTierStandard, config.ServiceTierFast, config.ServiceTierUltrafast, config.ServiceTierSlow}}
		m := NewModel(backend)
		m.mode = ModeInsert

		_ = m.handleNormalKey(tea.KeyPressMsg(tea.Key{Code: 'r', Mod: tea.ModCtrl}))
		if len(backend.sentMessages) != 1 || backend.sentMessages[0] != "/tier fast" {
			t.Fatalf("sentMessages = %#v, want [/tier fast]", backend.sentMessages)
		}

		backend.serviceTier = config.ServiceTierFast
		m.mode = ModeNormal
		_ = m.handleNormalKey(tea.KeyPressMsg(tea.Key{Code: 'r', Mod: tea.ModCtrl}))
		if len(backend.sentMessages) != 2 || backend.sentMessages[1] != "/tier ultrafast" {
			t.Fatalf("sentMessages = %#v, want second /tier ultrafast", backend.sentMessages)
		}

		backend.serviceTier = config.ServiceTierUltrafast
		_ = m.handleNormalKey(tea.KeyPressMsg(tea.Key{Code: 'r', Mod: tea.ModCtrl}))
		if len(backend.sentMessages) != 3 || backend.sentMessages[2] != "/tier slow" {
			t.Fatalf("sentMessages = %#v, want third /tier slow", backend.sentMessages)
		}
	})
}

func TestServiceTierShortcutKeepsUnsupportedRequestedTierVisibleUntilSwitched(t *testing.T) {
	backend := &sessionControlAgent{
		serviceTier:           config.ServiceTierFast,
		effectiveServiceTier:  config.ServiceTierStandard,
		supportedServiceTiers: []config.ServiceTier{config.ServiceTierStandard},
	}
	m := NewModel(backend)
	plain := terminaltext.StripANSI(m.renderInfoPanelServiceTierLine(80))
	if !strings.Contains(plain, "tier: fast") {
		t.Fatalf("service tier line = %q, want unsupported requested fast visible", plain)
	}

	_ = m.handleNormalKey(tea.KeyPressMsg(tea.Key{Code: 'r', Mod: tea.ModCtrl}))
	if len(backend.sentMessages) != 1 || backend.sentMessages[0] != "/tier standard" {
		t.Fatalf("sentMessages = %#v, want [/tier standard]", backend.sentMessages)
	}
}

func TestServiceTierStatusRendersUltrafast(t *testing.T) {
	backend := &sessionControlAgent{
		serviceTier:           config.ServiceTierUltrafast,
		effectiveServiceTier:  config.ServiceTierUltrafast,
		supportedServiceTiers: []config.ServiceTier{config.ServiceTierStandard, config.ServiceTierUltrafast},
	}
	m := NewModel(backend)
	line := m.renderInfoPanelServiceTierLine(80)
	if plain := terminaltext.StripANSI(line); !strings.Contains(plain, "tier: ultrafast") {
		t.Fatalf("service tier line = %q, want ultrafast", plain)
	}
	if strings.Contains(line, ";9m") {
		t.Fatalf("service tier line = %q, supported ultrafast must not be struck through", line)
	}
}

func TestYoloShortcutSendsToggleCommand(t *testing.T) {
	backend := &sessionControlAgent{}
	m := NewModel(backend)
	m.mode = ModeInsert
	m.programStatusLoopWaiting = true
	m.programStatusNotifyWaiting = true

	_ = m.handleInsertKey(tea.KeyPressMsg(tea.Key{Code: 'y', Mod: tea.ModCtrl}))
	if len(backend.sentMessages) != 1 || backend.sentMessages[0] != "/yolo on" {
		t.Fatalf("sentMessages = %#v, want [/yolo on]", backend.sentMessages)
	}
	if !m.programStatusLoopWaiting || !m.programStatusNotifyWaiting {
		t.Fatal("Yolo toggle cleared unrelated main-agent input waits")
	}

	backend.yoloEnabled = true
	m.mode = ModeNormal
	_ = m.handleNormalKey(tea.KeyPressMsg(tea.Key{Code: 'y', Mod: tea.ModCtrl}))
	if len(backend.sentMessages) != 2 || backend.sentMessages[1] != "/yolo off" {
		t.Fatalf("sentMessages = %#v, want second /yolo off", backend.sentMessages)
	}
	if !m.programStatusLoopWaiting || !m.programStatusNotifyWaiting {
		t.Fatal("Yolo disable cleared unrelated main-agent input waits")
	}
}

func TestLocalSlashCommandPreservesMainInputWait(t *testing.T) {
	backend := &sessionControlAgent{}
	m := NewModel(backend)
	m.mode = ModeInsert
	m.programStatusLoopWaiting = true
	m.programStatusNotifyWaiting = true
	m.input.SetValue("/yolo on")

	_ = m.handleInsertKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))
	if len(backend.sentMessages) != 1 || backend.sentMessages[0] != "/yolo on" {
		t.Fatalf("sentMessages = %#v, want [/yolo on]", backend.sentMessages)
	}
	if !m.programStatusLoopWaiting || !m.programStatusNotifyWaiting {
		t.Fatal("local command cleared unrelated main-agent input waits")
	}
}

func TestSlashCompletionListsAllSupportedServiceTiers(t *testing.T) {
	tierCommands := func(matches []slashCommand) []string {
		var got []string
		for _, match := range matches {
			if strings.HasPrefix(match.Cmd, "/tier ") {
				got = append(got, match.Cmd)
			}
		}
		return got
	}
	cases := []struct {
		name      string
		supported []config.ServiceTier
		input     string
		want      []string
	}{
		{
			name:      "standard only",
			supported: []config.ServiceTier{config.ServiceTierStandard},
			input:     "/tier",
			want:      []string{"/tier standard"},
		},
		{
			name:      "all four tiers",
			supported: []config.ServiceTier{config.ServiceTierStandard, config.ServiceTierFast, config.ServiceTierUltrafast, config.ServiceTierSlow},
			input:     "/t",
			want:      []string{"/tier standard", "/tier fast", "/tier ultrafast", "/tier slow"},
		},
		{
			name:      "partial support",
			supported: []config.ServiceTier{config.ServiceTierStandard, config.ServiceTierSlow},
			input:     "/t",
			want:      []string{"/tier standard", "/tier slow"},
		},
		{
			name:      "prefix narrows to fast",
			supported: []config.ServiceTier{config.ServiceTierStandard, config.ServiceTierFast, config.ServiceTierSlow},
			input:     "/tier f",
			want:      []string{"/tier fast"},
		},
		{
			name:      "prefix matches standard and slow",
			supported: []config.ServiceTier{config.ServiceTierStandard, config.ServiceTierFast, config.ServiceTierUltrafast, config.ServiceTierSlow},
			input:     "/tier s",
			want:      []string{"/tier standard", "/tier slow"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := NewModel(&sessionControlAgent{supportedServiceTiers: tc.supported})
			got := tierCommands(m.getSlashCompletions(tc.input))
			if !slices.Equal(got, tc.want) {
				t.Fatalf("tier completions = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestSlashCompletionShowsTierCommandsWhenSubAgentFocused(t *testing.T) {
	m := NewModelWithSize(&sessionControlAgent{supportedServiceTiers: []config.ServiceTier{config.ServiceTierStandard, config.ServiceTierFast}}, 100, 30)
	m.focusedAgentID = "sub-1"
	matches := m.getSlashCompletions("/t")
	var got []string
	for _, match := range matches {
		if strings.HasPrefix(match.Cmd, "/tier ") {
			got = append(got, match.Cmd)
		}
	}
	want := []string{"/tier standard", "/tier fast"}
	if !slices.Equal(got, want) {
		t.Fatalf("matches = %#v, want %#v when subagent is focused", got, want)
	}
}

func TestSlashCompletionHidesYoloCommandsWhenSubAgentFocused(t *testing.T) {
	m := NewModelWithSize(&sessionControlAgent{}, 100, 30)
	m.focusedAgentID = "sub-1"
	matches := m.getSlashCompletions("/y")
	joined := make([]string, 0, len(matches))
	for _, item := range matches {
		joined = append(joined, item.Cmd)
	}
	got := strings.Join(joined, "\n")
	if strings.Contains(got, "/yolo on") || strings.Contains(got, "/yolo off") {
		t.Fatalf("slash completions = %q, should not show /yolo commands when subagent is focused", got)
	}
}

func TestSlashCompletionShowsYoloCommandForCurrentState(t *testing.T) {
	backend := &sessionControlAgent{}
	m := NewModelWithSize(backend, 100, 30)
	matches := m.getSlashCompletions("/y")
	if len(matches) != 1 || matches[0].Cmd != "/yolo on" {
		t.Fatalf("matches = %#v, want only /yolo on", matches)
	}

	backend.yoloEnabled = true
	matches = m.getSlashCompletions("/y")
	if len(matches) != 1 || matches[0].Cmd != "/yolo off" {
		t.Fatalf("matches = %#v, want only /yolo off", matches)
	}
}

func TestSlashCompletionHidesLoopCommandsWhenSubAgentFocused(t *testing.T) {
	m := NewModelWithSize(&sessionControlAgent{}, 100, 30)
	m.focusedAgentID = "sub-1"
	matches := m.getSlashCompletions("/l")
	joined := make([]string, 0, len(matches))
	for _, item := range matches {
		joined = append(joined, item.Cmd)
	}
	got := strings.Join(joined, "\n")
	if strings.Contains(got, "/loop on") || strings.Contains(got, "/loop off") {
		t.Fatalf("slash completions = %q, should not show /loop commands when subagent is focused", got)
	}
}

func TestSlashCompletionHidesLoopCommandsWhenLoopUnavailable(t *testing.T) {
	backend := &sessionControlAgent{canUseLoopSet: true, canUseLoop: false}
	m := NewModel(backend)
	matches := m.getSlashCompletions("/l")
	joined := make([]string, 0, len(matches))
	for _, item := range matches {
		joined = append(joined, item.Cmd)
	}
	got := strings.Join(joined, "\n")
	if strings.Contains(got, "/loop on") || strings.Contains(got, "/loop off") {
		t.Fatalf("slash completions = %q, should hide /loop commands when Done is unavailable", got)
	}
}

func TestSlashCompletionShowsLoopCommandsForPrefixL(t *testing.T) {
	m := NewModel(nil)
	matches := m.getSlashCompletions("/l")
	joined := make([]string, 0, len(matches))
	for _, item := range matches {
		joined = append(joined, item.Cmd)
	}
	got := strings.Join(joined, "\n")
	if !strings.Contains(got, "/loop on") {
		t.Fatalf("slash completions = %q, want /loop on", got)
	}
	if strings.Contains(got, "/loop off") {
		t.Fatalf("slash completions = %q, should not show /loop off when loop is disabled", got)
	}
}

func TestSlashCompletionShowsLoopOffWhenLoopEnabled(t *testing.T) {
	backend := &sessionControlAgent{loopState: agent.LoopStateExecuting}
	m := NewModel(backend)
	matches := m.getSlashCompletions("/l")
	joined := make([]string, 0, len(matches))
	for _, item := range matches {
		joined = append(joined, item.Cmd)
	}
	got := strings.Join(joined, "\n")
	if !strings.Contains(got, "/loop off") {
		t.Fatalf("slash completions = %q, want /loop off", got)
	}
	if strings.Contains(got, "/loop on") {
		t.Fatalf("slash completions = %q, should not show /loop on when loop is enabled", got)
	}
}

func TestSlashCompletionShowsLoopOnAfterLoopStops(t *testing.T) {
	m := NewModel(&sessionControlAgent{})
	matches := m.getSlashCompletions("/l")
	joined := make([]string, 0, len(matches))
	for _, item := range matches {
		joined = append(joined, item.Cmd)
	}
	got := strings.Join(joined, "\n")
	if !strings.Contains(got, "/loop on") {
		t.Fatalf("slash completions = %q, want /loop on after loop stops", got)
	}
	if strings.Contains(got, "/loop off") {
		t.Fatalf("slash completions = %q, should not show /loop off after loop stops", got)
	}
}

func TestSlashCompletionHelpUsesKeyChips(t *testing.T) {
	m := NewModelWithSize(&sessionControlAgent{}, 100, 30)
	plain := terminaltext.StripANSI(m.renderSlashCompletionDropdown("/"))
	if !strings.Contains(plain, "[Tab/Enter] complete") || !strings.Contains(plain, "[↑/↓] select") || !strings.Contains(plain, "[Esc] close") {
		t.Fatalf("slash completion help should render key chips:\n%s", plain)
	}
}

func TestSlashCompletionHelpWrapsChipsOnNarrowWidth(t *testing.T) {
	m := NewModelWithSize(&sessionControlAgent{}, 50, 30)
	plain := terminaltext.StripANSI(m.renderSlashCompletionDropdown("/"))
	for _, want := range []string{"[Tab/Enter] complete", "[Esc] close"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("narrow dropdown lost chip %q:\n%s", want, plain)
		}
	}
	lines := strings.Split(plain, "\n")
	boxWidth := ansi.StringWidth(lines[0])
	for _, line := range lines {
		if width := ansi.StringWidth(line); width != boxWidth {
			t.Fatalf("dropdown line width = %d, want the box width %d: %q", width, boxWidth, line)
		}
	}
}

type mcpCompletionAgent struct {
	sessionControlAgent
}

func (a *mcpCompletionAgent) MCPServerList() []agent.MCPServerDisplay {
	return []agent.MCPServerDisplay{{Name: "sample"}}
}

func TestSlashCompletionMCPArgRowsMatchRealSyntax(t *testing.T) {
	m := NewModel(&mcpCompletionAgent{})
	m.SetCustomCommands([]CustomCommand{{Cmd: "/mcp-pinned", Desc: "custom pin"}})

	got := make([]string, 0, 12)
	for _, c := range m.getSlashCompletions("/mcp") {
		got = append(got, c.Cmd)
	}
	want := strings.Join([]string{
		"/mcp",
		"/mcp status",
		"/mcp enable",
		"/mcp disable",
		"/mcp login",
		"/mcp reauth",
		"/mcp logout",
		"/mcp reconnect",
		"/mcp cancel",
		"/mcp-pinned",
	}, "\n")
	if strings.Join(got, "\n") != want {
		t.Fatalf("matches = %v, want %s", got, want)
	}
}

func TestSlashCompletionMCPBareRowStaysHighlightedAndEnterOpensSelector(t *testing.T) {
	backend := &mcpCompletionAgent{}
	m := NewModelWithSize(backend, 100, 30)
	m.mode = ModeInsert
	m.input.SetValue("/mcp")

	matches := m.getSlashCompletions("/mcp")
	if len(matches) == 0 || matches[0].Cmd != "/mcp" {
		t.Fatalf("first match = %#v, want the bare /mcp command row", matches)
	}
	if m.slashCompleteSelected != 0 {
		t.Fatalf("selected = %d, want the default first-row highlight", m.slashCompleteSelected)
	}

	_ = m.handleInsertKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))
	if len(backend.sentMessages) != 1 || backend.sentMessages[0] != "/mcp" {
		t.Fatalf("sentMessages = %#v, want [/mcp] without any subcommand", backend.sentMessages)
	}
	if got := m.input.Value(); got != "" {
		t.Fatalf("input value after Enter = %q, want empty", got)
	}

	_ = m.handleAgentEvent(agentEventMsg{event: agent.MCPSelectEvent{}})
	if m.mode != ModeMCPSelect {
		t.Fatalf("mode = %v, want the MCP selector to open", m.mode)
	}
}

func TestSlashCompletionMCPTabCompletesWithoutSubmitting(t *testing.T) {
	backend := &sessionControlAgent{}
	m := NewModel(backend)
	m.mode = ModeInsert
	m.input.SetValue("/mcp en")

	cmd := m.handleInsertKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyTab}))
	if cmd != nil {
		t.Fatal("Tab should not submit while slash completion is visible")
	}
	if got := m.input.Value(); got != "/mcp enable " {
		t.Fatalf("input value after Tab = %q, want /mcp enable<space>", got)
	}
	if len(backend.sentMessages) != 0 {
		t.Fatalf("SendUserMessage() calls = %d, want 0", len(backend.sentMessages))
	}
}

func TestSlashCompletionMCPArgRowsFilterAcrossTokens(t *testing.T) {
	m := NewModel(&sessionControlAgent{})

	if matches := m.getSlashCompletions("/mcp enable a"); len(matches) != 1 || matches[0].Cmd != "/mcp enable all" {
		t.Fatalf("matches = %#v, want only /mcp enable all", matches)
	}
	if matches := m.getSlashCompletions("/mcp disable al"); len(matches) != 1 || matches[0].Cmd != "/mcp disable all" {
		t.Fatalf("matches = %#v, want only /mcp disable all", matches)
	}
	if matches := m.getSlashCompletions("/mcp enable zzz"); len(matches) != 0 {
		t.Fatalf("matches = %#v, want no parameter rows for an unmatched argument", matches)
	}
	if matches := m.getSlashCompletions("/mcp s"); len(matches) != 1 || matches[0].Cmd != "/mcp status" {
		t.Fatalf("matches = %#v, want only /mcp status", matches)
	}
	for _, action := range []string{"enable", "disable"} {
		if matches := m.getSlashCompletions("/mcp " + action + " "); len(matches) != 0 {
			t.Fatalf("matches for empty %s target = %#v, want none", action, matches)
		}
	}

	matches := m.getSlashCompletions("/mcp ")
	if len(matches) != 8 || matches[0].Cmd != "/mcp status" {
		t.Fatalf("matches = %#v, want the eight subcommands starting with status", matches)
	}
	for _, c := range matches {
		if c.Cmd == "/mcp" {
			t.Fatalf("matches = %#v, the bare /mcp row should drop once the argument token starts", matches)
		}
	}
}

func TestMCPBulkTargetRequiresExplicitCompletion(t *testing.T) {
	for _, action := range []string{"enable", "disable"} {
		base := "/mcp " + action
		for _, tc := range []struct {
			name   string
			input  string
			keys   []rune
			target string
		}{
			{"complete subcommand then submit", "/mcp " + action[:2], []rune{tea.KeyTab, tea.KeyEnter}, ""},
			{"missing target", base + " ", []rune{tea.KeyEnter}, ""},
			{"short name", base + " a", []rune{tea.KeyEnter}, " a"},
			{"longer prefix", base + " al", []rune{tea.KeyEnter}, " al"},
			{"continue typing", base + " a", []rune{'k', tea.KeyEnter}, " ak"},
			{"explicit completion", base + " a", []rune{tea.KeyTab, tea.KeyEnter}, " all"},
			{"typed all", base + " all", []rune{tea.KeyEnter}, " all"},
		} {
			t.Run(action+"/"+tc.name, func(t *testing.T) {
				backend := &sessionControlAgent{}
				m := NewModel(backend)
				m.mode = ModeInsert
				m.input.SetValue(tc.input)
				m.input.CursorEnd()
				for _, code := range tc.keys {
					key := tea.Key{Code: code}
					if code == 'k' {
						key.Text = "k"
					}
					_ = m.handleInsertKey(tea.KeyPressMsg(key))
				}
				if len(backend.sentMessages) != 1 || backend.sentMessages[0] != base+tc.target {
					t.Fatalf("sent %q, want only %q", backend.sentMessages, base+tc.target)
				}
			})
		}
	}
}

func TestSlashCompletionMCPArgumentCJKPrefixMatchesNothing(t *testing.T) {
	m := NewModel(&sessionControlAgent{})

	if matches := m.getSlashCompletions("/mcp 登录"); len(matches) != 0 {
		t.Fatalf("matches = %#v, want no rows for a CJK argument", matches)
	}
	if drop := m.renderSlashCompletionDropdown("/mcp 登录"); drop != "" {
		t.Fatalf("dropdown = %q, want empty", drop)
	}
}
