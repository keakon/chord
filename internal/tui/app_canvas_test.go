package tui

import (
	"testing"

	"github.com/charmbracelet/colorprofile"
	tea "github.com/keakon/bubbletea/v2"
	"github.com/keakon/lipgloss/v2"
	uv "github.com/keakon/ultraviolet"

	uitheme "github.com/keakon/chord/internal/tui/theme"
)

// countCanvasCells counts the cells left of the last physical column, which
// always stays an EmptyCell.
func countCanvasCells(lines uv.Lines) (unset, canvas int) {
	for _, line := range lines {
		for x := range len(line) - 1 {
			switch bg := line[x].Style.Bg; {
			case bg.IsZero() || line[x].Style.Fg.IsZero():
				unset++
			case bg.Equal(uv.ColorFrom(currentStyles.CanvasBg)):
				canvas++
			}
		}
	}
	return unset, canvas
}

func TestPaintCanvasColorsKeepsExplicitColors(t *testing.T) {
	cardBg := uv.ColorFrom(lipgloss.Color("#262626"))
	accentFg := uv.ColorFrom(lipgloss.Color("#5f87ff"))
	canvasBg := uv.ColorFrom(lipgloss.Color("#000000"))
	canvasFg := uv.ColorFrom(lipgloss.Color("#d0d0d0"))
	lines := uv.Lines{{
		{Content: "a", Width: 1},
		{Content: "b", Width: 1, Style: uv.Style{Fg: accentFg, Bg: cardBg}},
		uv.EmptyCell,
	}}

	paintCanvasColors(lines, canvasBg, canvasFg)

	if got := lines[0][0].Style; !got.Bg.Equal(canvasBg) || !got.Fg.Equal(canvasFg) {
		t.Fatalf("default-colour cell style = %#v, want canvas fg and bg", got)
	}
	if got := lines[0][1].Style; !got.Bg.Equal(cardBg) || !got.Fg.Equal(accentFg) {
		t.Fatalf("explicit-colour cell style = %#v, want its own fg and bg kept", got)
	}
	if !lines[0][2].Equal(&uv.EmptyCell) {
		t.Fatalf("last-column cell = %#v, want EmptyCell", lines[0][2])
	}
}

func TestViewPaintsCanvasBehindCards(t *testing.T) {
	ApplyTheme(uitheme.Default())
	m := NewModelWithSize(nil, 100, 30)
	t.Cleanup(func() { _ = m.Close() })
	m.viewport.AppendBlock(&Block{ID: 1, Type: BlockUser, Content: "hello"})

	_ = m.View()

	unset, canvas := countCanvasCells(m.screenBuf.Lines)
	if unset != 0 {
		t.Fatalf("%d cells still inherit the terminal colours", unset)
	}
	if canvas == 0 {
		t.Fatal("no cell carries the canvas background")
	}
}

func TestColorProfileANSIKeepsTerminalBackground(t *testing.T) {
	ApplyTheme(uitheme.Default())
	m := NewModelWithSize(nil, 100, 30)
	t.Cleanup(func() { _ = m.Close() })
	m.viewport.AppendBlock(&Block{ID: 1, Type: BlockUser, Content: "hello"})
	painted := m.View()

	m.Update(tea.ColorProfileMsg{Profile: colorprofile.ANSI})
	plain := m.View()
	if unset, _ := countCanvasCells(m.screenBuf.Lines); unset == 0 {
		t.Fatal("16-colour profile still paints the canvas background")
	}
	if plain.Content == painted.Content {
		t.Fatal("switching to the 16-colour profile did not re-render the frame")
	}

	m.Update(tea.ColorProfileMsg{Profile: colorprofile.TrueColor})
	_ = m.View()
	if unset, _ := countCanvasCells(m.screenBuf.Lines); unset != 0 {
		t.Fatalf("truecolor profile left %d cells on the terminal background", unset)
	}
}

func TestViewSetsTerminalBackgroundToCanvas(t *testing.T) {
	ApplyTheme(uitheme.Default())
	m := NewModelWithSize(nil, 100, 30)
	t.Cleanup(func() { _ = m.Close() })

	if got := m.View().BackgroundColor; got != currentStyles.CanvasBg {
		t.Fatalf("terminal background = %v, want canvas %v", got, currentStyles.CanvasBg)
	}

	m.Update(tea.ColorProfileMsg{Profile: colorprofile.ANSI})
	if got := m.View().BackgroundColor; got != nil {
		t.Fatalf("16-colour terminal background = %v, want the terminal's own", got)
	}
}
