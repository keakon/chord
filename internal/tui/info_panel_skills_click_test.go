package tui

import (
	"strings"
	"testing"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/skill"
	"github.com/keakon/chord/internal/tui/terminaltext"
)

func clickInfoPanelSkills(t *testing.T, backend *infoPanelAgent) *Model {
	t.Helper()
	model := NewModelWithSize(backend, 140, 24)
	m := &model
	m.layout = m.generateLayout(m.width, m.height)
	m.infoPanelCollapsedSections[infoPanelSectionSkills] = false
	_ = m.renderInfoPanel(m.layout.infoPanel.Dx(), m.layout.infoPanel.Dy())
	return m
}

func TestClickInfoPanelSkillsTitleOpensSelector(t *testing.T) {
	backend := newInfoPanelAgent()
	backend.skillStates = []skill.InvocationState{
		{Meta: &skill.Meta{Name: "go-expert"}, UserLoadable: true, ModelCallable: true},
	}
	m := clickInfoPanelSkills(t, backend)

	var hit infoPanelSectionHitBox
	found := false
	for _, candidate := range m.infoPanelHitBoxes {
		if candidate.clickAction == infoPanelClickOpenSkill && strings.TrimSpace(candidate.skillName) == "" {
			hit = candidate
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected SKILLS title action hitbox")
	}
	header := terminaltext.StripANSI(m.cachedInfoPanelLines[hit.startY])
	titleColumn := strings.Index(header, "SKILLS")
	if titleColumn < 0 {
		t.Fatalf("SKILLS title not visible in header %q", header)
	}
	clickX := hit.startX + titleColumn
	if clickX >= hit.endX {
		t.Fatalf("SKILLS title click column %d outside action range [%d,%d)", clickX, hit.startX, hit.endX)
	}

	updated, _ := m.Update(tea.MouseClickMsg{
		X:      m.layout.infoPanel.Min.X + clickX,
		Y:      m.layout.infoPanel.Min.Y + hit.startY,
		Button: tea.MouseLeft,
	})
	model, ok := updated.(*Model)
	if !ok {
		t.Fatalf("Update returned %T, want *Model", updated)
	}
	if model.mode != ModeSkillSelect {
		t.Fatalf("mode after SKILLS title click = %v, want ModeSkillSelect", model.mode)
	}
}

func TestClickInfoPanelSkillRowOpensSelectorOnThatSkill(t *testing.T) {
	backend := newInfoPanelAgent()
	backend.lspRows = []agent.LSPServerDisplay{{Name: "gopls", OK: true}}
	backend.skillStates = []skill.InvocationState{
		{Meta: &skill.Meta{Name: "alpha"}, UserLoadable: true, ModelCallable: true},
		{Meta: &skill.Meta{Name: "beta"}, UserLoadable: true, ModelCallable: true},
	}
	m := clickInfoPanelSkills(t, backend)
	if m.isInfoPanelSectionCollapsed(infoPanelSectionLSP) {
		t.Fatal("test requires an expanded LSP section above SKILLS")
	}

	rowY := -1
	rowText := ""
	for i, line := range m.cachedInfoPanelLines {
		plain := terminaltext.StripANSI(line)
		if strings.Contains(plain, "beta") {
			rowY = i
			rowText = plain
			break
		}
	}
	if rowY < 0 {
		t.Fatalf("rendered beta row not found in panel lines: %+v", m.cachedInfoPanelLines)
	}
	var hit infoPanelSectionHitBox
	found := false
	for _, candidate := range m.infoPanelHitBoxes {
		if candidate.clickAction == infoPanelClickOpenSkill && candidate.skillName == "beta" {
			hit = candidate
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected skill row hitbox for beta, got %+v", m.infoPanelHitBoxes)
	}
	if hit.startY != rowY {
		t.Fatalf("beta skill row hitbox startY = %d, want rendered row %d", hit.startY, rowY)
	}
	labelColumn := strings.Index(rowText, "beta")
	if labelColumn < 0 {
		t.Fatalf("beta label not visible on rendered row %q", rowText)
	}

	updated, _ := m.Update(tea.MouseClickMsg{
		X:      m.layout.infoPanel.Min.X + infoPanelContentHorizontalPadding + labelColumn,
		Y:      m.layout.infoPanel.Min.Y + rowY,
		Button: tea.MouseLeft,
	})
	model, ok := updated.(*Model)
	if !ok {
		t.Fatalf("Update returned %T, want *Model", updated)
	}
	if model.mode != ModeSkillSelect {
		t.Fatalf("mode after skill row click = %v, want ModeSkillSelect", model.mode)
	}
	item, ok := model.skillSelect.selector.list.SelectedItem()
	if !ok || item.ID != "beta" {
		t.Fatalf("selected skill after row click = %+v, want beta", item)
	}
}

func TestInfoPanelSkillsHeaderTriangleStillTogglesCollapse(t *testing.T) {
	backend := newInfoPanelAgent()
	backend.skillStates = []skill.InvocationState{
		{Meta: &skill.Meta{Name: "alpha"}, UserLoadable: true, ModelCallable: true},
	}
	m := clickInfoPanelSkills(t, backend)

	var header infoPanelSectionHitBox
	found := false
	for _, hit := range m.infoPanelHitBoxes {
		if hit.section == infoPanelSectionSkills {
			header = hit
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected SKILLS section hitbox")
	}
	updated, _ := m.Update(tea.MouseClickMsg{
		X:      m.layout.infoPanel.Min.X + header.startX,
		Y:      m.layout.infoPanel.Min.Y + header.startY,
		Button: tea.MouseLeft,
	})
	model := updated.(*Model)
	if model.mode == ModeSkillSelect {
		t.Fatal("clicking collapse triangle must not open the selector")
	}
	if !model.isInfoPanelSectionCollapsed(infoPanelSectionSkills) {
		t.Fatal("clicking collapse triangle did not toggle the section")
	}
}
