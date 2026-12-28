package tui

import (
	"image/color"

	"github.com/charmbracelet/colorprofile"
	tea "github.com/keakon/bubbletea/v2"
	uv "github.com/keakon/ultraviolet"
)

// Chord paints its own canvas colours instead of inheriting the terminal's
// defaults. The card surfaces are a fixed greyscale ladder, so a terminal theme
// whose default background lands near one of them would swallow that card;
// filling every default-background cell with the theme's CanvasBg gives every
// terminal the same backdrop. The default foreground follows: a light terminal
// profile's default black text would be invisible on the dark canvas and
// cards.
//
// The cell painting cannot reach two edges: the last physical column, which
// must stay an EmptyCell, and the terminal's own window padding. The frame
// therefore also sets the terminal's default background to CanvasBg (OSC 11);
// Bubble Tea restores the terminal's colour (OSC 111) whenever it releases the
// terminal, and re-applies it on resume. Terminals that ignore OSC 11 still get
// the painted cells.
//
// 16-colour terminals keep their own colours: every card surface downsamples
// to ANSI black there, so a canvas painted with the same black would remove the
// only contrast left between cards and the screen.

// handleColorProfile records whether the detected colour profile can carry
// the canvas background and forces the next frame to re-render when that
// changes.
func (m *Model) handleColorProfile(msg tea.ColorProfileMsg) {
	disabled := msg.Profile == colorprofile.ANSI
	if disabled == m.canvasBgDisabled {
		return
	}
	m.canvasBgDisabled = disabled
	m.cachedFullViewValid = false
}

// canvasTerminalBackground is the default background the frame asks the
// terminal to use, or nil to leave the terminal's own.
func (m *Model) canvasTerminalBackground() color.Color {
	if m.canvasBgDisabled {
		return nil
	}
	return currentStyles.CanvasBg
}

// paintCanvas applies the canvas colours to the composed frame, unless the
// colour profile keeps the terminal's own colours.
func (m *Model) paintCanvas(lines uv.Lines) {
	if m.canvasBgDisabled {
		return
	}
	paintCanvasColors(lines, uv.ColorFrom(currentStyles.CanvasBg), uv.ColorFrom(currentStyles.CanvasFg))
}

// paintCanvasColors fills every cell that leaves its background or foreground
// to the terminal with bg or fg. Cells with explicit colours, including card
// surfaces and overlays, keep theirs. Running on the composed frame covers
// layer gaps, line tails and inline ANSI resets without each renderer having to
// restore the canvas itself.
//
// The last physical column stays an EmptyCell: writing it, even with a styled
// blank, makes some hosts emit an extra wrap for the frame. That column shows
// the terminal background next to the terminal's own window padding.
func paintCanvasColors(lines uv.Lines, bg, fg uv.Color) {
	if bg.IsZero() && fg.IsZero() {
		return
	}
	for y := range lines {
		line := lines[y]
		for x := range len(line) - 1 {
			style := &line[x].Style
			if style.Bg.IsZero() {
				style.Bg = bg
			}
			if style.Fg.IsZero() {
				style.Fg = fg
			}
		}
	}
}
