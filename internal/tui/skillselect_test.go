package tui

import (
	"strings"
	"testing"

	tea "github.com/keakon/bubbletea/v2"
	"github.com/keakon/lipgloss/v2"
	"github.com/keakon/x/ansi"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/skill"
	"github.com/keakon/chord/internal/tui/overlaylist"
	"github.com/keakon/chord/internal/tui/terminaltext"
	uitheme "github.com/keakon/chord/internal/tui/theme"
)

func newSkillSelectTestModel(t *testing.T) (Model, *infoPanelAgent) {
	t.Helper()
	backend := newInfoPanelAgent()
	backend.availableSkills = []*skill.Meta{
		{Name: "go-expert", Description: "Go language development expert", Discovered: true},
		{Name: "py-expert", Description: "Python development expert", Discovered: true},
		{Name: "manual-only", Description: "Manual workflow", Discovered: true, DisableModelInvocation: true},
	}
	return NewModelWithSize(backend, 100, 30), backend
}

func TestSkillSelectIdleHintFitsOneLine(t *testing.T) {
	ApplyTheme(uitheme.Default())
	hint := skillSelectIdleHint()
	width := dialogContentWidth(70)
	if got := ansi.StringWidth(hint); got > width {
		t.Fatalf("idle hint width = %d > dialog content width %d: %q", got, width, ansi.Strip(hint))
	}
	lines := wrapHintLines(hint, width)
	if len(lines) != 1 {
		t.Fatalf("idle hint wrapped into %d lines at width %d: %q", len(lines), width, ansi.Strip(strings.Join(lines, "\n")))
	}
}

func skillSelectRowIDs(list *overlaylist.List) []string {
	ids := make([]string, 0, list.Len())
	for i := range list.Len() {
		item, _ := list.Item(i)
		if item.Header {
			ids = append(ids, "#"+item.Label)
			continue
		}
		ids = append(ids, item.ID)
	}
	return ids
}

func TestOpenSkillSelectGroupsManualBeforeAvailable(t *testing.T) {
	m, _ := newSkillSelectTestModel(t)
	m.mode = ModeNormal

	m.openSkillSelect()

	if m.mode != ModeSkillSelect {
		t.Fatalf("mode after open = %v, want ModeSkillSelect", m.mode)
	}
	list := m.skillSelect.selector.list
	if list == nil {
		t.Fatal("skill overlay list missing")
	}
	got := skillSelectRowIDs(list)
	want := []string{"#MANUAL", "manual-only", "#AVAILABLE", "go-expert", "py-expert"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("rows = %v, want %v", got, want)
	}
	// The cursor must start on a skill, never on a group header.
	selected, ok := list.SelectedItem()
	if !ok || selected.Header || selected.ID != "manual-only" {
		t.Fatalf("initial selection = %#v (ok=%v), want manual-only", selected, ok)
	}
}

func TestSkillSelectRowsUseStateIconsNotText(t *testing.T) {
	backend := newInfoPanelAgent()
	backend.availableSkills = []*skill.Meta{
		{Name: "go-expert", Description: "Go language development expert", Discovered: true},
		{Name: "py-expert", Description: "Python development expert", Discovered: true},
		{Name: "manual-only", Description: "Manual workflow", Discovered: true, DisableModelInvocation: true},
	}
	backend.invokedSkills = []*skill.Meta{
		{Name: "go-expert", Description: "Go language development expert", Discovered: true, Invoked: true},
	}
	m := NewModelWithSize(backend, 100, 30)
	m.mode = ModeNormal

	m.openSkillSelect()
	list := m.skillSelect.selector.list
	if list == nil {
		t.Fatal("skill overlay list missing")
	}
	// Shape carries the state class: the loaded model-visible skill gets ●,
	// the idle one ○, and the manual-only skill ◌. No row needs a status
	// suffix because the icon already says what the text would.
	wantGlyphs := map[string]string{"go-expert": "●", "py-expert": "○", "manual-only": "◌"}
	for i := range list.Len() {
		item, ok := list.Item(i)
		if !ok || item.Header {
			continue
		}
		want, ok := wantGlyphs[item.ID]
		if !ok {
			continue
		}
		plain := terminaltext.StripANSI(item.Label)
		if !strings.HasPrefix(plain, want+" ") {
			t.Fatalf("%s row label = %q, want %q icon prefix", item.ID, plain, want)
		}
		if strings.ContainsAny(plain, "()") {
			t.Fatalf("%s row label = %q, want icon-only status without a text suffix", item.ID, plain)
		}
	}
}

func TestOpenSkillSelectWithoutSkillsToasts(t *testing.T) {
	backend := newInfoPanelAgent()
	m := NewModelWithSize(backend, 100, 30)
	m.mode = ModeNormal

	m.openSkillSelect()

	if m.mode != ModeNormal {
		t.Fatalf("mode = %v, want unchanged ModeNormal", m.mode)
	}
	if m.activeToast == nil {
		t.Fatal("empty catalog should toast instead of opening an empty overlay")
	}
}

func TestSkillStateIconCoversEveryState(t *testing.T) {
	// Every state the sidebar and the selector can observe maps onto exactly
	// one icon; only two accents exist (success for a live body, warning for
	// a body that needs reloading).
	cases := []struct {
		name      string
		state     skill.InvocationState
		wantGlyph string
		wantStyle lipgloss.Style
	}{
		{
			name:      "idle",
			state:     skill.InvocationState{UserLoadable: true, ModelCallable: true},
			wantGlyph: skillIconIdle,
			wantStyle: currentStyles.InfoPanelDim,
		},
		{
			name:      "waiting for path match reads as idle",
			state:     skill.InvocationState{UserLoadable: true, ModelCallable: true, PathConditional: true},
			wantGlyph: skillIconIdle,
			wantStyle: currentStyles.InfoPanelDim,
		},
		{
			name:      "matched waiting for the notice",
			state:     skill.InvocationState{UserLoadable: true, ModelCallable: true, PathActivated: true},
			wantGlyph: skillIconRelevant,
			wantStyle: currentStyles.InfoPanelDim,
		},
		{
			name:      "notice recorded",
			state:     skill.InvocationState{UserLoadable: true, ModelCallable: true, NoticeRecorded: true},
			wantGlyph: skillIconRelevant,
			wantStyle: currentStyles.InfoPanelDim,
		},
		{
			name:      "loaded",
			state:     skill.InvocationState{UserLoadable: true, ModelCallable: true, BodyPresent: true},
			wantGlyph: skillIconLoaded,
			wantStyle: skillStateLoadedStyle(),
		},
		{
			name:      "loaded then compacted",
			state:     skill.InvocationState{UserLoadable: true, ModelCallable: true, LoadedEarlier: true},
			wantGlyph: skillIconReload,
			wantStyle: currentStyles.InfoPanelValue.Foreground(lipgloss.Color(currentStyles.Palette.InfoPanelWarningFg)),
		},
		{
			name:      "manual only idle",
			state:     skill.InvocationState{UserLoadable: true, ModelCallable: false},
			wantGlyph: skillIconManual,
			wantStyle: currentStyles.InfoPanelDim,
		},
		{
			name:      "manual only loaded",
			state:     skill.InvocationState{UserLoadable: true, ModelCallable: false, BodyPresent: true},
			wantGlyph: skillIconManual,
			wantStyle: skillStateLoadedStyle(),
		},
		{
			name:      "denied by ruleset",
			state:     skill.InvocationState{UserLoadable: false, ModelCallable: false},
			wantGlyph: skillIconDenied,
			wantStyle: currentStyles.InfoPanelDim,
		},
		{
			name:      "loaded outranks the discovery signals",
			state:     skill.InvocationState{UserLoadable: true, ModelCallable: true, BodyPresent: true, NoticeRecorded: true, LoadedEarlier: true},
			wantGlyph: skillIconLoaded,
			wantStyle: skillStateLoadedStyle(),
		},
	}
	for _, tc := range cases {
		glyph, style := skillStateIcon(tc.state)
		if glyph != tc.wantGlyph {
			t.Fatalf("%s: glyph = %q, want %q", tc.name, glyph, tc.wantGlyph)
		}
		if got := style.Render("x"); got != tc.wantStyle.Render("x") {
			t.Fatalf("%s: icon style = %q, want %q", tc.name, got, tc.wantStyle.Render("x"))
		}
	}
}

func TestSkillSelectEnterBackfillsComposer(t *testing.T) {
	m, _ := newSkillSelectTestModel(t)
	m.mode = ModeInsert

	m.openSkillSelect()
	m.handleSkillSelectKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))

	if m.mode != ModeInsert {
		t.Fatalf("mode after enter = %v, want ModeInsert", m.mode)
	}
	if got := m.input.Value(); got != "/skill manual-only " {
		t.Fatalf("composer value = %q, want %q", got, "/skill manual-only ")
	}
	if m.skillSelect.selector.list != nil {
		t.Fatal("applying a skill should clear the selector state")
	}
}

func TestSkillSelectEscapeClosesOverlay(t *testing.T) {
	m, _ := newSkillSelectTestModel(t)
	m.mode = ModeNormal

	m.openSkillSelect()
	m.handleSkillSelectKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEscape}))

	if m.mode != ModeNormal {
		t.Fatalf("mode after esc = %v, want ModeNormal", m.mode)
	}
	if m.skillSelect.selector.list != nil {
		t.Fatal("esc should clear the selector state")
	}
}

func TestSkillSelectDisabledRowExplainsDenial(t *testing.T) {
	backend := newInfoPanelAgent()
	backend.availableSkills = []*skill.Meta{
		{Name: "open-skill", Discovered: true},
		{Name: "closed-skill", Discovered: true},
	}
	backend.skillRuleset = permission.Ruleset{
		{Permission: "*", Pattern: "*", Action: permission.ActionAllow},
		{Permission: "skill", Pattern: "closed-skill", Action: permission.ActionDeny},
	}
	m := NewModelWithSize(backend, 100, 30)
	m.mode = ModeInsert

	m.openSkillSelect()
	list := m.skillSelect.selector.list
	if list == nil {
		t.Fatal("skill overlay list missing")
	}
	deniedIdx := -1
	for i := range list.Len() {
		item, _ := list.Item(i)
		if item.ID != "closed-skill" {
			continue
		}
		deniedIdx = i
		if !item.Disabled {
			t.Fatalf("ruleset-denied skill should be disabled: %#v", item)
		}
		if !strings.HasPrefix(terminaltext.StripANSI(item.Label), "⊘ closed-skill") {
			t.Fatalf("denied row label = %q, want the ⊘ denied icon", item.Label)
		}
		if !strings.Contains(terminaltext.StripANSI(item.Label), skillReasonText(skill.ReasonDeniedByRuleset)) {
			t.Fatalf("denied row label = %q, want reason %q", item.Label, skillReasonText(skill.ReasonDeniedByRuleset))
		}
	}
	if deniedIdx < 0 {
		t.Fatal("denied skill missing from the selector catalog")
	}

	// The list keeps disabled rows unselectable. Exercise the same application
	// guard directly with the denied catalog item.
	deniedItem, _ := list.Item(deniedIdx)
	m.applySkillSelection(deniedItem)

	if m.mode != ModeSkillSelect {
		t.Fatalf("mode after denied enter = %v, want ModeSkillSelect", m.mode)
	}
	if m.activeToast == nil {
		t.Fatal("a denied row should explain itself with a toast")
	}
	if got := m.input.Value(); got != "" {
		t.Fatalf("composer after denied enter = %q, want empty", got)
	}
}

func TestSkillSelectFilterNarrowsRows(t *testing.T) {
	m, _ := newSkillSelectTestModel(t)
	m.mode = ModeInsert

	m.openSkillSelect()
	m.handleSkillSelectKey(tea.KeyPressMsg(tea.Key{Code: '/', Text: "/"}))
	if !m.skillSelect.filterFocused {
		t.Fatal("pressing / should focus the filter")
	}
	for _, r := range "py" {
		m.handleSkillSelectKey(tea.KeyPressMsg(tea.Key{Code: r, Text: string(r)}))
	}

	got := skillSelectRowIDs(m.skillSelect.selector.list)
	want := []string{"#AVAILABLE", "py-expert"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("filtered rows = %v, want %v", got, want)
	}

	// The first enter leaves the filter, the second applies the row.
	m.handleSkillSelectKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))
	if m.skillSelect.filterFocused {
		t.Fatal("enter should leave filter focus")
	}
	m.handleSkillSelectKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))
	if m.mode != ModeInsert {
		t.Fatalf("mode after apply = %v, want ModeInsert", m.mode)
	}
	if got := m.input.Value(); got != "/skill py-expert " {
		t.Fatalf("composer = %q, want %q", got, "/skill py-expert ")
	}
}

func TestSkillSelectEventOpensOverlay(t *testing.T) {
	m, _ := newSkillSelectTestModel(t)
	m.mode = ModeNormal
	m.inflightDraft = &queuedDraft{ID: "draft-1", AgentID: "main"}

	handled, _ := m.handleSessionAgentEvent(agent.SkillSelectEvent{})

	if !handled {
		t.Fatal("SkillSelectEvent was not handled")
	}
	if m.mode != ModeSkillSelect {
		t.Fatalf("mode after event = %v, want ModeSkillSelect", m.mode)
	}
	if m.inflightDraft != nil {
		t.Fatal("opening the selector should clear the inflight draft marker")
	}
}

func TestSkillSelectModalMouseClickBackfillsComposer(t *testing.T) {
	m, _ := newSkillSelectTestModel(t)
	m.mode = ModeInsert

	m.openSkillSelect()
	m.layout = m.generateLayout(m.width, m.height)
	_ = m.renderSkillSelectDialog()
	dialogRect := m.overlayRect(m.renderSkillSelectDialog())
	clickX := dialogRect.Min.X + 2
	// Rows: MANUAL header, manual-only, AVAILABLE header, go-expert, py-expert.
	clickY := dialogRect.Min.Y + 1 + m.skillSelect.selector.listBaseRow + 4

	cmd, handled := m.handleModalMouseMsg(tea.MouseClickMsg{X: clickX, Y: clickY, Button: tea.MouseLeft})
	if !handled {
		t.Fatal("skill select click was not handled")
	}
	_ = cmd
	if m.mode != ModeInsert {
		t.Fatalf("mode after click = %v, want ModeInsert", m.mode)
	}
	if got := m.input.Value(); got != "/skill py-expert " {
		t.Fatalf("composer after click = %q, want %q", got, "/skill py-expert ")
	}
}

func TestSkillSelectMouseWheelMovesCursor(t *testing.T) {
	m, _ := newSkillSelectTestModel(t)
	m.mode = ModeInsert

	m.openSkillSelect()
	m.layout = m.generateLayout(m.width, m.height)

	cmd, handled := m.handleModalMouseMsg(tea.MouseWheelMsg{X: 1, Y: 1, Button: tea.MouseWheelDown})
	if !handled {
		t.Fatal("skill select wheel was not handled")
	}
	if cmd != nil {
		t.Fatalf("wheel returned cmd %#v, want nil", cmd)
	}
	if got := m.skillSelect.selector.list.CursorAt(); got != 4 {
		t.Fatalf("cursor after wheel down = %d, want 4 (py-expert, skipping both headers)", got)
	}
}
