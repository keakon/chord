package tui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/keakon/bubbletea/v2"

	xansi "github.com/keakon/x/ansi"
	xkitty "github.com/keakon/x/ansi/kitty"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/tui/terminaltext"
	uitheme "github.com/keakon/chord/internal/tui/theme"
)

// imagePreviewTestBlocks returns one card of every kind that shows image
// attachments: a user message, a view_image card and a generic tool card.
func imagePreviewTestBlocks(t *testing.T) map[string]*Block {
	t.Helper()
	data := makeTestPNG(t)
	part := func() []BlockImagePart {
		return []BlockImagePart{{FileName: "sample.png", MimeType: "image/png", Data: data, RenderStartLine: -1, RenderEndLine: -1}}
	}
	return map[string]*Block{
		"user": {ID: 1, Type: BlockUser, Content: "look at this", ImageCount: 1, ImageParts: part()},
		"view_image": {ID: 2, Type: BlockToolCall, ToolName: tools.NameViewImage, Content: `{"path":"sample.png","label":"chart"}`,
			RawArgs: `{"path":"sample.png","label":"chart"}`, ResultContent: "Loaded image \"chart\" into context (2x2).",
			ResultStatus: message.ToolStatusSuccess, ResultDone: true, ImageParts: part()},
		"tool call": {ID: 4, Type: BlockToolCall, ToolName: "sample_tool", Content: `{"query":"chart"}`, RawArgs: `{"query":"chart"}`,
			ResultContent: "done", ResultStatus: message.ToolStatusSuccess, ResultDone: true, ImageParts: part()},
		"tool result": {ID: 3, Type: BlockToolResult, ToolName: tools.NameRead, Content: "result text",
			ResultContent: "result text", ResultStatus: message.ToolStatusSuccess, ResultDone: true, ImageParts: part()},
	}
}

func withImageTestCapabilities(t *testing.T, caps TerminalImageCapabilities) {
	t.Helper()
	ApplyTheme(uitheme.Default())
	resetImageRuntimeCache()
	t.Cleanup(resetImageRuntimeCache)
	previous := currentImageCapabilities()
	setCurrentTerminalImageCapabilities(caps)
	t.Cleanup(func() { setCurrentTerminalImageCapabilities(previous) })
}

// The recorded image rows drive click hit-testing, visibility and iTerm2
// placement, so they must be the rows where the card actually draws the image.
func TestImagePartRenderLinesMatchDrawnRows(t *testing.T) {
	for _, tc := range []struct {
		name string
		caps TerminalImageCapabilities
	}{
		{name: "label", caps: TerminalImageCapabilities{}},
		{name: "kitty preview", caps: TerminalImageCapabilities{Backend: ImageBackendKitty, SupportsInline: true, SupportsFullscreen: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withImageTestCapabilities(t, tc.caps)
			for kind, block := range imagePreviewTestBlocks(t) {
				lines := block.Render(80, "")
				labelLine := -1
				for i, line := range lines {
					if strings.Contains(terminaltext.StripANSI(line), "sample.png") {
						labelLine = i
					}
				}
				part := block.ImageParts[0]
				if labelLine < 0 || part.RenderEndLine != labelLine {
					t.Fatalf("%s: image recorded at lines %d-%d, label drawn at line %d:\n%s",
						kind, part.RenderStartLine, part.RenderEndLine, labelLine, terminaltext.StripANSI(strings.Join(lines, "\n")))
				}
				if tc.caps.SupportsInline && part.RenderEndLine-part.RenderStartLine != part.RenderRows {
					t.Fatalf("%s: image spans lines %d-%d for %d preview rows", kind, part.RenderStartLine, part.RenderEndLine, part.RenderRows)
				}
			}
		})
	}
}

// Clicking a card's header or arguments selects text; only the image itself
// opens it.
func TestImagePartHitOnlyCoversImageRows(t *testing.T) {
	withImageTestCapabilities(t, TerminalImageCapabilities{Backend: ImageBackendKitty, SupportsInline: true, SupportsFullscreen: true})
	for kind, block := range imagePreviewTestBlocks(t) {
		lines := block.Render(80, "")
		part := block.ImageParts[0]
		col := part.RenderStartCol
		row := terminaltext.StripANSI(lines[part.RenderStartLine])
		if drawn := xansi.StringWidth(row[:strings.IndexRune(row, xkitty.Placeholder)]); drawn != col {
			t.Fatalf("%s: image drawn from column %d, hit-tested from column %d", kind, drawn, col)
		}
		for line := range lines {
			_, hit := block.imagePartAtPoint(line, col, 80)
			want := line >= part.RenderStartLine && line < part.RenderStartLine+part.RenderRows
			if hit != want {
				t.Fatalf("%s: line %d %q hit=%t, want %t", kind, line, terminaltext.StripANSI(lines[line]), hit, want)
			}
		}
	}
}

// A click on a view_image card's tool name selects text, a double click selects
// the word, and only a click on the preview opens the image.
func TestViewImageCardClickOpensOnlyOnPreview(t *testing.T) {
	caps := TerminalImageCapabilities{Backend: ImageBackendKitty, SupportsInline: true, SupportsFullscreen: true}
	withImageTestCapabilities(t, caps)
	m := NewModelWithSize(nil, 80, 40)
	t.Cleanup(func() { _ = m.Close() })
	// NewModelWithSize publishes the test process's own terminal capabilities.
	// Without fullscreen support the click would launch the system image viewer.
	setCurrentTerminalImageCapabilities(caps)
	m.mode = ModeNormal
	m.imageCaps = caps
	block := imagePreviewTestBlocks(t)["view_image"]
	m.viewport.AppendBlock(block)
	m.viewport.ScrollToTop()
	lines := block.Render(m.viewport.width, "")
	headerLine := -1
	for i, line := range lines {
		if strings.Contains(terminaltext.StripANSI(line), tools.NameViewImage) {
			headerLine = i
			break
		}
	}
	if headerLine < 0 {
		t.Fatal("view_image header not rendered")
	}
	header := terminaltext.StripANSI(lines[headerLine])
	nameCol := xansi.StringWidth(header[:strings.Index(header, tools.NameViewImage)])
	start, _ := m.viewport.LineOffsetForBlockID(block.ID)
	click := func(line, col int) tea.Cmd {
		mouse := tea.Mouse{X: col, Y: start + line - m.viewport.offset, Button: tea.MouseLeft}
		return m.handleViewportMouseClick(mouse, m.mouseHitZones(mouse))
	}
	if cmd := click(headerLine, nameCol); cmd != nil {
		t.Fatal("clicking the tool name opened the image")
	}
	if cmd := click(headerLine, nameCol); cmd != nil {
		t.Fatal("double-clicking the tool name opened the image")
	}
	if sel := m.viewportSelectionPtr(); sel == nil || sel.StartCol != nameCol || sel.EndCol != nameCol+len(tools.NameViewImage) {
		t.Fatalf("double click selected %+v, want the tool name", sel)
	}
	m.mouseSelection.lastClick = time.Time{}
	part := block.ImageParts[0]
	cmd := click(part.RenderStartLine, part.RenderStartCol)
	if cmd == nil {
		t.Fatal("clicking the preview did not open the image")
	}
	if _, ok := cmd().(openImageViewerMsg); !ok {
		t.Fatalf("clicking the preview returned %T, want the image viewer request", cmd())
	}
}
