package tui

import (
	"strings"
	"testing"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
)

// historyImageTestModel opens a snapshot whose image card sits below enough
// text to need scrolling, using the given image backend.
func historyImageTestModel(t *testing.T, backend ImageBackend) *Model {
	t.Helper()
	fixture := inlineImageTestModel(t, backend)
	t.Cleanup(func() { _ = fixture.Close() })
	data := fixture.viewport.blocks[0].ImageParts[0].Data
	m, _ := newCompactionHistoryIsolationModel(t)
	t.Cleanup(func() { _ = m.Close() })
	m.mode = ModeNormal
	m.imageCaps = fixture.imageCaps
	setCurrentTerminalImageCapabilities(fixture.imageCaps)
	m.openCompactionHistory()
	m.compactionHistory.loading = false
	m.compactionHistory.snapshots = []recovery.CompactionHistorySnapshot{{Index: 3}}
	msgs := []message.Message{
		{Role: message.RoleAssistant, Content: strings.Repeat("paragraph\n\n", 60)},
		{Role: message.RoleUser, Parts: []message.ContentPart{{
			Type: message.ContentPartImage, FileName: "sample.jpg", MimeType: "image/jpeg", Data: data,
		}}},
	}
	install, _ := m.handleCompactionHistoryMessage(compactionHistoryLoadedMsg{
		generation: m.compactionHistory.generation, index: 3, messages: msgs,
	})
	driveCompactionHistoryCmd(t, m, install)
	// Draw publishes the area that mouse events are routed against.
	m.compactionHistory.area = m.compactionHistoryArea()
	m.cancelInlineImages()
	return m
}

func historyImageBlock(t *testing.T, m *Model) *Block {
	t.Helper()
	for _, block := range m.compactionHistoryBlocks() {
		if len(block.ImageParts) > 0 {
			return block
		}
	}
	t.Fatal("snapshot has no image card")
	return nil
}

func collectInlineImageLoads(cmd tea.Cmd) []inlineImagesLoadedMsg {
	var loads []inlineImagesLoadedMsg
	pending := []tea.Cmd{cmd}
	for len(pending) > 0 {
		next := pending[0]
		pending = pending[1:]
		if next == nil {
			continue
		}
		switch msg := next().(type) {
		case tea.BatchMsg:
			pending = append(pending, msg...)
		case inlineImagesLoadedMsg:
			loads = append(loads, msg)
		}
	}
	return loads
}

func TestCompactionHistoryScrollLoadsImagesBroughtIntoView(t *testing.T) {
	m := historyImageTestModel(t, ImageBackendKitty)
	if m.compactionHistory.viewport.HasVisibleInlineImage() {
		t.Fatal("fixture image is already visible before scrolling")
	}
	cmd := m.handleCompactionHistoryMouse(tea.MouseWheelMsg{Button: tea.MouseWheelDown, X: 1, Y: 1})
	for range 40 {
		if m.compactionHistory.viewport.HasVisibleInlineImage() {
			break
		}
		cmd = tea.Batch(cmd, m.handleCompactionHistoryMouse(tea.MouseWheelMsg{Button: tea.MouseWheelDown, X: 1, Y: 1}))
	}
	if !m.compactionHistory.viewport.HasVisibleInlineImage() {
		t.Fatal("scrolling did not bring the image card into view")
	}
	loads := collectInlineImageLoads(cmd)
	if len(loads) == 0 || !strings.Contains(loads[len(loads)-1].sequence, "\x1b_G") {
		t.Fatalf("scrolling history did not transmit the visible image: %#v", loads)
	}
	if m.handleCompactionHistoryMouse(tea.MouseMotionMsg{X: 1, Y: 1}) != nil {
		t.Fatal("a history event that did not move the cards refreshed the images")
	}
}

func TestCompactionHistoryITerm2ImagesUseHistoryArea(t *testing.T) {
	m := historyImageTestModel(t, ImageBackendITerm2)
	h := &m.compactionHistory
	block := historyImageBlock(t, m)
	start, ok := h.viewport.LineOffsetForBlockID(block.ID)
	if !ok {
		t.Fatal("missing image card offset")
	}
	h.viewport.offset = start + block.ImageParts[0].RenderStartLine
	h.viewport.clampOffset()
	requests, signature := m.inlineImageRequests()
	if len(requests) != 1 {
		t.Fatalf("history image requests = %d, want 1", len(requests))
	}
	imageLine := start + block.ImageParts[0].RenderStartLine
	area := m.compactionHistoryArea()
	wantRow := area.Min.Y + max(imageLine, h.viewport.offset) - h.viewport.offset + 1
	if requests[0].row != wantRow || requests[0].col != area.Min.X+imagePartBodyLeftColumn()+1 {
		t.Fatalf("iTerm2 image at row %d col %d, want row %d col %d", requests[0].row, requests[0].col, wantRow, area.Min.X+imagePartBodyLeftColumn()+1)
	}
	if !strings.Contains(signature, "history:") {
		t.Fatalf("history request signature %q does not identify the history surface", signature)
	}
}

func TestCompactionHistoryKeepsVisibleKittyImagesResident(t *testing.T) {
	m := historyImageTestModel(t, ImageBackendKitty)
	h := &m.compactionHistory
	block := historyImageBlock(t, m)
	h.viewport.scrollToBlock(block.ID)
	if !h.viewport.HasVisibleInlineImage() {
		t.Fatal("image card is not visible")
	}
	_ = h.viewport.Render("", nil, -1, 0, "")
	id := block.ImageParts[0].RenderImageID
	if _, ok := m.visibleKittyImageIDs()[id]; !ok {
		t.Fatalf("visible history image %d is not retained by the memory sweep", id)
	}
}

func TestCompactionHistoryLoadingShowsNoImages(t *testing.T) {
	m := historyImageTestModel(t, ImageBackendKitty)
	m.compactionHistory.loading = true
	if m.inlineImagesAllowed() {
		t.Fatal("loading history still allows inline images")
	}
	m.compactionHistory.loading = false
	m.compactionHistory.sourceListActive = true
	if m.inlineImagesAllowed() {
		t.Fatal("the history source list still allows inline images")
	}
}
