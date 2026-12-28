package tui

import (
	"fmt"
	"strings"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/tui/imageprotocol"
)

// Terminal images outlive a text repaint. Remove our placements while keeping
// the live viewer's items and prepared layout owned by that viewer.
func (m *Model) suspendHistoryImages() tea.Cmd {
	m.cancelInlineImages()
	v := &m.imageViewer
	if v.cancel != nil {
		v.cancel()
		v.cancel = nil
	}
	m.imageViewerGeneration++
	v.Loading = false
	v.NeedsRetransmit = true
	switch m.imageCaps.Backend {
	case ImageBackendKitty:
		var seq strings.Builder
		for id := range m.kittyImageCache {
			seq.WriteString(imageprotocol.KittyDeleteImage(id))
		}
		if v.ImageID > 0 && !m.kittyImageTransmitted(v.ImageID) {
			seq.WriteString(imageprotocol.KittyDeleteImage(v.ImageID))
		}
		clear(m.kittyImageCache)
		m.resetKittyPlacements()
		if v.Prepared != nil {
			v.Prepared.Sequence = ""
		}
		if seq.Len() > 0 {
			return tea.Raw(seq.String())
		}
	case ImageBackendITerm2:
		return tea.ClearScreen
	}
	return nil
}

func (m *Model) restoreHistoryImages() tea.Cmd {
	// History pictures drawn with iTerm2 outlive the text repaint.
	var clearScreen tea.Cmd
	if m.imageCaps.Backend == ImageBackendITerm2 {
		clearScreen = tea.ClearScreen
	}
	if m.imageViewer.Open && m.mode == ModeImageViewer && m.imageViewer.Prepared == nil && m.imageViewer.Error == "" {
		return tea.Sequence(clearScreen, m.prepareImageViewer())
	}
	return tea.Sequence(clearScreen, m.imageProtocolCmdWithReason("history-closed"))
}

// compactionHistoryImageSurface reports the snapshot cards as the inline image
// surface once they are on screen. Loading, progress and the source list show
// no cards, so they show no images either.
func (m *Model) compactionHistoryImageSurface() (inlineImageSurface, bool) {
	h := &m.compactionHistory
	if h.viewport == nil || h.loading || h.sourceListActive || len(h.snapshots) == 0 ||
		h.current < 0 || h.progress != "" && h.installedCount == 0 {
		return inlineImageSurface{}, false
	}
	return inlineImageSurface{
		viewport: h.viewport,
		area:     m.compactionHistoryArea(),
		key:      fmt.Sprintf("history:%d:%d", h.generation, h.current),
	}, true
}

// compactionHistoryImageView captures what decides which history images are on
// screen and where.
type compactionHistoryImageView struct {
	viewport      *Viewport
	offset        int
	width         int
	height        int
	renderVersion uint64
	current       int
	installed     int
	loading       bool
	sourceList    bool
	progress      string
}

func (m *Model) compactionHistoryImageView() compactionHistoryImageView {
	h := &m.compactionHistory
	view := compactionHistoryImageView{
		viewport:   h.viewport,
		current:    h.current,
		installed:  h.installedCount,
		loading:    h.loading,
		sourceList: h.sourceListActive,
		progress:   h.progress,
	}
	if h.viewport != nil {
		view.offset = h.viewport.offset
		view.width = h.viewport.width
		view.height = h.viewport.height
		view.renderVersion = h.viewport.RenderVersion()
	}
	return view
}

// refreshHistoryImagesIfMoved appends an image refresh when a history update
// scrolled, re-laid out or replaced the displayed cards.
func (m *Model) refreshHistoryImagesIfMoved(before compactionHistoryImageView, cmd tea.Cmd) tea.Cmd {
	if !m.compactionHistoryActive() || m.imageCaps.Backend == ImageBackendNone || !m.imageCaps.SupportsInline {
		return cmd
	}
	after := m.compactionHistoryImageView()
	if after == before {
		return cmd
	}
	refresh := m.imageProtocolCmdWithReason("history-moved")
	// iTerm2 bitmaps stay on screen until their cells are rewritten; another
	// snapshot must not inherit the previous one's pictures.
	if m.imageCaps.Backend == ImageBackendITerm2 && (after.current != before.current || after.viewport != before.viewport) {
		refresh = tea.Sequence(tea.ClearScreen, refresh)
	}
	return tea.Batch(cmd, refresh)
}
