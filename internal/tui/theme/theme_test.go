package theme

import (
	"slices"
	"testing"
)

// Message-card background slots participating in the "no collision" contract.
// (Focus is indicated by the rail, so only resting surfaces matter.)
type cardSlot struct {
	name string
	bg   string
}

func cardSurfaces(theme Palette) []cardSlot {
	return []cardSlot{
		{"UserCardBg", theme.UserCardBg},
		{"AssistantCardBg", theme.AssistantCardBg},
		{"ToolCallBg", theme.ToolCallBg},
		{"ThinkingCardBg", theme.ThinkingCardBg},
	}
}

func assertUnique(t *testing.T, label string, slots []cardSlot) {
	t.Helper()
	seen := make(map[string]string, len(slots))
	for _, s := range slots {
		if s.bg == "" {
			t.Errorf("%s: %s is empty", label, s.name)
			continue
		}
		if other, ok := seen[s.bg]; ok {
			t.Errorf("%s collision: %s and %s both = %q", label, other, s.name, s.bg)
		}
		seen[s.bg] = s.name
	}
}

func TestCardSurfacesDistinct(t *testing.T) {
	theme := Default()
	assertUnique(t, theme.Name+" surfaces", cardSurfaces(theme))
}

// TestCardSurfacesStandOutFromCanvas guards the regression that motivated this
// test file: a near-black UserCardBg (#080808) is indistinguishable from a
// pure-black backdrop and the USER card "disappears". Chord paints CanvasBg
// around every card, so each card surface must keep at least the #000000 →
// #121212 distance from it.
func TestCardSurfacesStandOutFromCanvas(t *testing.T) {
	theme := Default()
	cr, cg, cb := parseThemeHex(t, theme.CanvasBg)
	if cr != cg || cg != cb {
		t.Fatalf("CanvasBg = %q: expected a neutral grey", theme.CanvasBg)
	}
	for _, s := range cardSurfaces(theme) {
		r, _, _ := parseThemeHex(t, s.bg)
		if gap := r - cr; gap < 0x12 && -gap < 0x12 {
			t.Errorf("%s = %q is too close to CanvasBg %q: cards need >= 0x12 RGB steps from the canvas", s.name, s.bg, theme.CanvasBg)
		}
	}
}

func TestCodeSurfacesDistinctFromCardSurfaces(t *testing.T) {
	theme := Default()
	surfaces := cardSurfaces(theme)
	for _, s := range surfaces {
		if theme.InlineCodeBg == s.bg {
			t.Errorf("InlineCodeBg (%q) collides with %s (%q); inline code may become visually indistinct", theme.InlineCodeBg, s.name, s.bg)
		}
		if theme.CodeBlockBg == s.bg {
			t.Errorf("CodeBlockBg (%q) collides with %s (%q); fenced code blocks may become visually indistinct", theme.CodeBlockBg, s.name, s.bg)
		}
	}
}

// TestCanvasForegroundReadable pins the default text colour Chord paints in
// place of the terminal's: it must stay readable on the canvas and on every
// card surface, because a light terminal profile's own default text would not.
func TestCanvasForegroundReadable(t *testing.T) {
	theme := Default()
	surfaces := append(cardSurfaces(theme), cardSlot{"CanvasBg", theme.CanvasBg})
	fg := themeColorLuminance(t, theme.CanvasFg)
	for _, s := range surfaces {
		bg := themeColorLuminance(t, s.bg)
		if contrast := (max(fg, bg) + .05) / (min(fg, bg) + .05); contrast < 4.5 {
			t.Errorf("CanvasFg %q on %s %q contrast=%.2f, want at least 4.5", theme.CanvasFg, s.name, s.bg, contrast)
		}
	}
}

// TestCardSurfaceLadderSteps guards the greyscale surface ladder: adjacent
// card surfaces must keep at least a 0x14 (20) RGB gap. A 0x0a greyscale step
// (~1.15:1 contrast) is invisible on most terminals, which made consecutive
// tool/thinking cards visually merge when the ladder was
// #121212/#262626/#303030/#3a3a3a.
func TestCardSurfaceLadderSteps(t *testing.T) {
	theme := Default()
	greys := make([]int, 0, 4)
	for _, s := range cardSurfaces(theme) {
		r, g, b := parseThemeHex(t, s.bg)
		if r != g || g != b {
			t.Fatalf("%s = %q: card surfaces are expected to be neutral greys", s.name, s.bg)
		}
		greys = append(greys, r)
	}
	slices.Sort(greys)
	for i := 1; i < len(greys); i++ {
		if gap := greys[i] - greys[i-1]; gap < 0x14 {
			t.Errorf("card surface ladder gap %#x-%#x = %#x: adjacent surfaces need >= 0x14 RGB steps to stay distinguishable", greys[i-1], greys[i], gap)
		}
	}
}

// TestSecondaryGreysReadable pins the "dim but readable" floor for secondary
// grey foregrounds rendered on the info panel surface (#262626) or the canvas
// background. Values below these floors fall under ~3:1 contrast and were
// effectively unreadable on low-quality displays.
func TestSecondaryGreysReadable(t *testing.T) {
	theme := Default()
	checks := []struct {
		name  string
		color string
		min   int
	}{
		{"InfoPanelPendingFg", theme.InfoPanelPendingFg, 0x76},
		{"InfoPanelDiagHintFg", theme.InfoPanelDiagHintFg, 0x76},
		{"SidebarStatusFg", theme.SidebarStatusFg, 0x76},
		{"SeparatorFg", theme.SeparatorFg, 0x6c},
		{"ParamKeyFg", theme.ParamKeyFg, 0x8a},
	}
	for _, c := range checks {
		r, g, b := parseThemeHex(t, c.color)
		if r != g || g != b {
			t.Errorf("%s = %q: expected a neutral grey", c.name, c.color)
			continue
		}
		if r < c.min {
			t.Errorf("%s = %#x: below readability floor %#x", c.name, r, c.min)
		}
	}
}

// TestRailColorsAllPresent verifies that all rail color slots are populated
// in the default dark theme.
func TestRailColorsAllPresent(t *testing.T) {
	theme := Default()
	type slot struct {
		name  string
		color string
	}
	slots := []slot{
		{"RailUserFg", theme.RailUserFg},
		{"RailAssistantFg", theme.RailAssistantFg},
		{"RailToolFg", theme.RailToolFg},
		{"RailThinkingFg", theme.RailThinkingFg},
		{"RailErrorFg", theme.RailErrorFg},
		{"RailUserFocusedFg", theme.RailUserFocusedFg},
		{"RailAssistantFocusedFg", theme.RailAssistantFocusedFg},
		{"RailToolFocusedFg", theme.RailToolFocusedFg},
		{"RailThinkingFocusedFg", theme.RailThinkingFocusedFg},
		{"RailErrorFocusedFg", theme.RailErrorFocusedFg},
	}
	for _, s := range slots {
		if s.color == "" {
			t.Errorf("%s is empty; rail colors must be set", s.name)
		}
	}
}

// TestRailColorsDistinctFromEachOther ensures rail colors are distinguishable.
func TestRailColorsDistinctFromEachOther(t *testing.T) {
	theme := Default()
	colors := map[string]string{
		"user":            theme.RailUserFg,
		"assistant":       theme.RailAssistantFg,
		"tool":            theme.RailToolFg,
		"thinking":        theme.RailThinkingFg,
		"error":           theme.RailErrorFg,
		"user-focus":      theme.RailUserFocusedFg,
		"assistant-focus": theme.RailAssistantFocusedFg,
		"tool-focus":      theme.RailToolFocusedFg,
		"thinking-focus":  theme.RailThinkingFocusedFg,
		"error-focus":     theme.RailErrorFocusedFg,
	}
	seen := make(map[string]string)
	for kind, c := range colors {
		if prev, ok := seen[c]; ok {
			t.Errorf("rail color %q used for both %q and %q", c, prev, kind)
		}
		seen[c] = kind
	}
}

func TestFocusedRailColorsDifferFromBase(t *testing.T) {
	theme := Default()
	pairs := []struct {
		kind        string
		base, focus string
	}{
		{"user", theme.RailUserFg, theme.RailUserFocusedFg},
		{"assistant", theme.RailAssistantFg, theme.RailAssistantFocusedFg},
		{"tool", theme.RailToolFg, theme.RailToolFocusedFg},
		{"thinking", theme.RailThinkingFg, theme.RailThinkingFocusedFg},
		{"error", theme.RailErrorFg, theme.RailErrorFocusedFg},
	}
	for _, p := range pairs {
		if p.base == p.focus {
			t.Errorf("%s rail focus color should differ from base: %q", p.kind, p.base)
		}
		parseThemeHex(t, p.base)
		parseThemeHex(t, p.focus)
	}
}
