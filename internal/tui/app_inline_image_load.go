package tui

import (
	"context"
	"fmt"
	"image"
	"strings"
	"time"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/imageutil"
	"github.com/keakon/chord/internal/tui/imagecache"
	"github.com/keakon/chord/internal/tui/imageprotocol"
)

type inlineImageRequest struct {
	part            BlockImagePart
	cols, rows      int
	row, col        int
	imageID         int
	alreadySent     bool
	metadata        imagePathMetadata
	metadataPresent bool
}

type inlineImagesLoadedMsg struct {
	generation    uint64
	owner         imageViewerOwner
	signature     string
	sequence      string
	imageIDs      []int
	metadata      []imagePathMetadataUpdate
	layoutChanged bool
}

// inlineImageSurface is the transcript whose inline images the terminal shows:
// the compaction history while it is open, otherwise the live viewport.
type inlineImageSurface struct {
	viewport *Viewport
	area     image.Rectangle
	// key separates the history snapshot from the live transcript in request
	// signatures, so a load prepared for one never lands on the other.
	key string
}

// imageTranscriptViewport is the transcript currently on screen, whether or
// not it can show inline images right now.
func (m *Model) imageTranscriptViewport() *Viewport {
	if m.compactionHistoryActive() {
		return m.compactionHistory.viewport
	}
	return m.viewport
}

// Inline protocols draw into the transcript; dialogs must remain the final layer.
func (m *Model) inlineImageSurface() (inlineImageSurface, bool) {
	if m.compactionHistoryActive() {
		return m.compactionHistoryImageSurface()
	}
	if m.viewport == nil || !(m.mode == ModeNormal || m.mode == ModeInsert || m.mode == ModeSearch) || m.bottomLeftOverlayDrawn() {
		return inlineImageSurface{}, false
	}
	return inlineImageSurface{viewport: m.viewport, area: m.ensureLayout().main, key: "live"}, true
}

func (m *Model) inlineImagesAllowed() bool {
	_, ok := m.inlineImageSurface()
	return ok
}

// Capture viewport state on the main loop; commands only use immutable parts.
func (m *Model) inlineImageRequests() ([]inlineImageRequest, string) {
	surface, ok := m.inlineImageSurface()
	if !ok || !m.imageCaps.SupportsInline {
		return nil, ""
	}
	windowStart := surface.viewport.offset
	var requests []inlineImageRequest
	var signature strings.Builder
	fmt.Fprintf(&signature, "%d:%d:%d:%s:%v:%v:", m.imageCaps.Backend, m.width, m.height, surface.key, surface.area, m.imageViewerOwner())
	for start, part := range surface.viewport.visibleInlineImages() {
		if part.RenderCols <= 0 {
			continue
		}
		key, err := imageInlineCacheKey(part)
		if err != nil {
			continue
		}
		r := inlineImageRequest{part: part, cols: part.RenderCols, rows: part.RenderRows}
		if len(part.Data) == 0 {
			r.metadata, r.metadataPresent = imagePathMetadataSnapshot(part)
		}
		if m.imageCaps.Backend == ImageBackendKitty {
			r.imageID, err = kittyRenderImageID(part, r.cols, r.rows)
			if err != nil {
				continue
			}
			r.alreadySent = m.kittyImageTransmitted(r.imageID) && m.kittyPlacementSent(r.imageID)
			if m.kittyImageTransmitted(r.imageID) {
				m.kittyImageCache[r.imageID] = time.Time{}
			}
		} else {
			visibleStart := max(start, windowStart)
			r.rows -= visibleStart - start
			if r.rows <= 0 {
				continue
			}
			r.row = surface.area.Min.Y + visibleStart - windowStart + 1
			r.col = surface.area.Min.X + imagePartBodyLeftColumn() + 1
		}
		fmt.Fprintf(&signature, "%q:%q:%d:%d:%d:%d:%t;", key, part.FileName, r.cols, r.rows, r.row, r.col, r.alreadySent)
		requests = append(requests, r)
	}
	return requests, signature.String()
}

func (m *Model) cancelInlineImages() {
	if m.inlineImageCancel != nil {
		m.inlineImageCancel()
		m.inlineImageCancel = nil
	}
	m.inlineImageGeneration++
	m.inlineImageLoading, m.inlineImageSignature = false, ""
}

func (m *Model) prepareInlineImages(reason string) tea.Cmd {
	requests, signature := m.inlineImageRequests()
	kittyCount := 0
	needsSend := false
	for _, req := range requests {
		if m.imageCaps.Backend == ImageBackendKitty {
			kittyCount++
		}
		needsSend = needsSend || !req.alreadySent || len(req.part.Data) == 0 && (!req.metadataPresent || time.Since(req.metadata.checkedAt) >= imagePathMetadataRefreshInterval)
	}
	m.lastImageProtocolAt, m.lastImageProtocolReason = time.Now(), reason
	m.lastImageProtocolSummary = fmt.Sprintf("backend=%s visible_inline=%t kitty_visible_parts=%d loading=%t", m.imageCaps.Backend.String(), len(requests) > 0, kittyCount, needsSend)
	if m.inlineImageLoading && m.inlineImageSignature == signature {
		return nil
	}
	if m.inlineImageCancel != nil {
		m.inlineImageCancel()
	}
	m.inlineImageGeneration++
	m.inlineImageLoading, m.inlineImageSignature = needsSend, signature
	if !needsSend {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.inlineImageCancel = cancel
	generation, owner, backend := m.inlineImageGeneration, m.imageViewerOwner(), m.imageCaps.Backend
	return func() tea.Msg {
		result := inlineImagesLoadedMsg{generation: generation, owner: owner, signature: signature}
		var seq strings.Builder
		for _, req := range requests {
			if ctx.Err() != nil {
				return result
			}
			if len(req.part.Data) == 0 {
				metadata := loadImagePathMetadata(req.part)
				result.metadata = append(result.metadata, imagePathMetadataUpdate{ref: imagecache.IdentityOf(imageSource(req.part)), metadata: metadata})
				if imagePathMetadataChanged(req.metadata, req.metadataPresent, metadata) {
					result.layoutChanged = true
					continue
				}
				if metadata.err != nil {
					continue
				}
				req.part.cacheKey = metadata.key
			}
			if req.alreadySent {
				continue
			}
			// Admission is cancellable and held through transport construction.
			release, err := imageutil.AcquireDecodeSlot(ctx)
			if err != nil {
				return result
			}
			var part string
			if backend == ImageBackendKitty {
				part, _, err = imageprotocol.KittyInline(imageCache, imageSource(req.part), req.cols, req.rows, false)
			} else {
				part, err = imageprotocol.ITerm2(imageCache, imageSource(req.part), req.part.FileName, req.cols, req.rows, true)
			}
			release()
			if err != nil || ctx.Err() != nil {
				continue
			}
			if backend == ImageBackendKitty {
				seq.WriteString(part)
				result.imageIDs = append(result.imageIDs, req.imageID)
			} else {
				seq.WriteString(deferredCursorSequence(req.row, req.col, part))
			}
		}
		result.sequence = seq.String()
		if backend == ImageBackendITerm2 {
			result.sequence = encodeDeferredTerminalSequence(result.sequence)
		}
		return result
	}
}

func (m *Model) handleInlineImagesLoaded(msg inlineImagesLoadedMsg) tea.Cmd {
	if msg.generation != m.inlineImageGeneration {
		return nil
	}
	m.inlineImageLoading = false
	if m.inlineImageCancel != nil {
		m.inlineImageCancel()
		m.inlineImageCancel = nil
	}
	_, signature := m.inlineImageRequests()
	if msg.owner != m.imageViewerOwner() || msg.signature != signature {
		return m.imageProtocolCmdWithReason("inline-image-stale")
	}
	for _, update := range msg.metadata {
		publishImagePathMetadata(update)
	}
	if msg.layoutChanged {
		viewport := m.imageTranscriptViewport()
		if viewport == nil {
			return nil
		}
		for _, block := range viewport.visibleBlocks() {
			changed := false
			for _, part := range block.ImageParts {
				for _, update := range msg.metadata {
					if imagecache.IdentityOf(imageSource(part)) == update.ref {
						changed = true
						break
					}
				}
			}
			if changed {
				block.InvalidateCache()
				viewport.InvalidateBlock(block.ID)
			}
		}
		return m.imageProtocolCmdWithReason("image-metadata-ready")
	}
	if msg.sequence == "" {
		return nil
	}
	for _, id := range msg.imageIDs {
		m.markKittyImageTransmitted(id)
		m.markKittyPlacementSent(id)
	}
	return tea.Raw(msg.sequence)
}
