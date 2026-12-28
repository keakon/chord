package tui

import (
	"bytes"
	"strings"
	"time"

	tea "github.com/keakon/bubbletea/v2"
	uv "github.com/keakon/ultraviolet"
	xansi "github.com/keakon/x/ansi"
	xkitty "github.com/keakon/x/ansi/kitty"
)

const (
	// kittyImageProbeID stays outside the 24-bit range used for rendered image
	// IDs, so a probe reply never matches an image Chord transmitted.
	kittyImageProbeID = 0x7fffffff
	// kittyImageProbeTimeout only bounds terminals that answer neither the
	// graphics query nor DA1; the DA1 reply normally ends the probe first.
	kittyImageProbeTimeout = 500 * time.Millisecond
	// kittyImageProbePixel is one base64-encoded 24-bit RGB pixel.
	kittyImageProbePixel = "AAAA"
	kittyImageProbeOK    = "OK"
)

// imageProtocolProbeState tracks the one-shot Kitty graphics query sent to the
// terminal Chord runs in. It is owned by the Bubble Tea update loop.
type imageProtocolProbeState struct {
	enabled      bool
	started      bool
	finished     bool
	kittyQueryOK bool
	timedOut     bool
}

type imageProtocolProbeTimeoutMsg struct{}

type imageViewportLineAnchor struct {
	blockID     int
	lineInBlock int
	absolute    int
	sticky      bool
	valid       bool
}

// EnableImageProtocolProbe lets Init query the terminal for Kitty graphics
// support. Call it only when the program output is a terminal.
func (m *Model) EnableImageProtocolProbe() {
	m.imageProbe.enabled = true
}

// imageProtocolProbeEligible reports whether the environment leaves the image
// backend to the terminal query: auto backend, no multiplexer, no terminal
// already recognized from its environment, and no terminal known to mishandle
// the query.
func imageProtocolProbeEligible(env map[string]string) bool {
	if !imageBackendAuto(env) || insideTerminalMultiplexer(env) || kittyImageProbeUnsafe(env) {
		return false
	}
	return detectTerminalImageCapabilitiesFromMap(env).Backend == ImageBackendNone
}

// kittyImageProbeUnsafe reports terminals that do not discard the APC string
// carrying the Kitty query. macOS Terminal and the Linux console print its
// payload as text, which can scroll the screen under the renderer; GNU screen
// takes it as the window's hardstatus line, which a Chord repaint cannot clear.
func kittyImageProbeUnsafe(env map[string]string) bool {
	return strings.TrimSpace(env["TERM_PROGRAM"]) == "Apple_Terminal" ||
		strings.TrimSpace(env["TERM"]) == "linux" ||
		strings.TrimSpace(env["STY"]) != ""
}

// kittyImageProtocolProbeSequence is a Kitty graphics query for a valid 1x1
// RGB image followed by a DA1 request. A terminal that supports the protocol
// answers the query before DA1; one that does not answers only DA1.
func kittyImageProtocolProbeSequence() string {
	query := (&xkitty.Options{
		Action:      xkitty.Query,
		ID:          kittyImageProbeID,
		Format:      xkitty.RGB,
		ImageWidth:  1,
		ImageHeight: 1,
	}).Options()
	return xansi.KittyGraphics([]byte(kittyImageProbePixel), query...) + xansi.RequestPrimaryDeviceAttributes
}

func (m *Model) startImageProtocolProbe() tea.Cmd {
	if !m.imageProbe.enabled || m.imageProbe.started {
		return nil
	}
	if m.imageProbeEnv == nil {
		m.imageProbeEnv = processEnvMap()
	}
	if !imageProtocolProbeEligible(m.imageProbeEnv) {
		return nil
	}
	m.imageProbe.started = true
	return tea.Batch(
		tea.Raw(kittyImageProtocolProbeSequence()),
		tea.Tick(kittyImageProbeTimeout, func(time.Time) tea.Msg {
			return imageProtocolProbeTimeoutMsg{}
		}),
	)
}

func (m *Model) handleImageProtocolProbeReply(event uv.KittyGraphicsEvent) {
	if !m.imageProbe.started || m.imageProbe.finished || event.Options.ID != kittyImageProbeID {
		return
	}
	if bytes.Equal(event.Payload, []byte(kittyImageProbeOK)) {
		m.imageProbe.kittyQueryOK = true
	}
}

func (m *Model) finishImageProtocolProbe(timedOut bool) tea.Cmd {
	if !m.imageProbe.started || m.imageProbe.finished {
		return nil
	}
	m.imageProbe.finished = true
	m.imageProbe.timedOut = timedOut
	m.recordTUIDiagnostic("image-protocol-probe", "%s", m.imageProbe.reason())
	apply := m.applyImageEnvironment(m.imageProbeEnv)
	if m.imageProbe.kittyQueryOK {
		return apply
	}
	// A terminal that did not answer the query may have printed it instead,
	// leaving text and a scrolled screen the incremental renderer does not
	// know about. A full repaint restores the frame.
	return tea.Batch(tea.ClearScreen, apply)
}

func (p imageProtocolProbeState) reason() string {
	reason := "kitty graphics query unanswered"
	if p.kittyQueryOK {
		reason = "kitty graphics query ok"
	}
	if p.timedOut {
		reason += "; DA1 timeout"
	}
	return reason
}

// composeTerminalImageCapabilities merges environment detection with a
// finished probe. Explicit overrides keep their meaning; a Kitty query OK
// enables both inline and fullscreen images.
func composeTerminalImageCapabilities(env map[string]string, probe imageProtocolProbeState) TerminalImageCapabilities {
	caps := detectTerminalImageCapabilitiesFromMap(env)
	if !probe.finished || !imageProtocolProbeEligible(env) {
		return caps
	}
	caps.Reason = probe.reason()
	if probe.kittyQueryOK {
		caps.Backend = ImageBackendKitty
		caps.SupportsInline = true
		caps.SupportsFullscreen = true
	}
	return applyTerminalImageCapabilityOverrides(caps, env)
}

func (m *Model) applyImageEnvironment(env map[string]string) tea.Cmd {
	m.imageProbeEnv = env
	return m.applyTerminalImageCapabilities(composeTerminalImageCapabilities(env, m.imageProbe))
}

func (m *Model) applyTerminalImageCapabilities(caps TerminalImageCapabilities) tea.Cmd {
	previous := m.imageCaps
	var viewerCmd tea.Cmd
	if m.imageViewer.Open && !caps.SupportsFullscreen {
		viewerCmd = m.closeImageViewer()
	}
	m.imageCaps = caps
	setCurrentTerminalImageCapabilities(caps)
	if previous.Backend == caps.Backend &&
		previous.SupportsInline == caps.SupportsInline &&
		previous.SupportsFullscreen == caps.SupportsFullscreen {
		return tea.Batch(viewerCmd, m.imageProtocolCmd())
	}

	m.cancelInlineImages()
	clear(m.kittyImageCache)
	m.resetKittyPlacements()
	m.refreshKittyTerminalMetrics()
	m.invalidateImageRenderingCaches()

	imageCmd := m.imageProtocolCmdWithReason("capabilities-changed")
	if viewerCmd == nil {
		return imageCmd
	}
	if imageCmd == nil {
		return viewerCmd
	}
	return tea.Sequence(viewerCmd, imageCmd)
}

// invalidateImageRenderingCaches drops every cached layout that depends on
// whether image parts render as previews or one-line labels, including
// cold-spilled blocks, pending compaction-history cards, and the startup
// transcript archive, while keeping each reader's position.
func (m *Model) invalidateImageRenderingCaches() {
	invalidateImageViewportRenderingCaches(m.viewport)
	history := &m.compactionHistory
	invalidateImageViewportRenderingCaches(history.viewport, history.pendingBlocks)
	if state := m.startupDeferredTranscript; state != nil {
		for _, block := range state.allBlocks {
			invalidateImageBlockLineCache(block)
		}
		for i := range state.blockMeta {
			meta := &state.blockMeta[i]
			if meta.block != nil && len(meta.block.ImageParts) > 0 {
				meta.LineCounts = nil
			}
		}
	}
}

func invalidateImageViewportRenderingCaches(viewport *Viewport, extraBlocks ...[]*Block) {
	var anchor imageViewportLineAnchor
	if viewport != nil {
		anchor = captureImageViewportLineAnchor(viewport)
		for _, block := range viewport.blocks {
			invalidateImageBlockLineCache(block)
		}
	}
	for _, blocks := range extraBlocks {
		for _, block := range blocks {
			invalidateImageBlockLineCache(block)
		}
	}
	if viewport != nil {
		viewport.invalidateCachesForLineCountChange()
		viewport.bumpRenderVersion()
		viewport.recalcTotalLines()
		restoreImageViewportLineAnchor(viewport, anchor)
	}
}

func invalidateImageBlockLineCache(block *Block) {
	if block == nil || len(block.ImageParts) == 0 {
		return
	}
	block.InvalidateCache()
	block.spillLineCounts = nil
}

func captureImageViewportLineAnchor(viewport *Viewport) imageViewportLineAnchor {
	anchor := imageViewportLineAnchor{
		absolute: viewport.offset,
		sticky:   viewport.sticky,
	}
	if viewport.sticky {
		return anchor
	}
	blocks := viewport.visibleBlocks()
	starts := viewport.blockStarts()
	for i, block := range blocks {
		if block == nil || i >= len(starts) {
			continue
		}
		start := starts[i]
		span := viewport.blockSpanLines(block)
		if viewport.offset >= start && viewport.offset < start+span {
			anchor.blockID = block.ID
			anchor.lineInBlock = viewport.offset - start
			anchor.valid = true
			return anchor
		}
	}
	return anchor
}

func restoreImageViewportLineAnchor(viewport *Viewport, anchor imageViewportLineAnchor) {
	if anchor.sticky {
		viewport.scrollToEnd()
		return
	}
	if anchor.valid {
		if start, ok := viewport.LineOffsetForBlockID(anchor.blockID); ok {
			for _, block := range viewport.visibleBlocks() {
				if block == nil || block.ID != anchor.blockID {
					continue
				}
				lineInBlock := min(anchor.lineInBlock, max(viewport.blockSpanLines(block)-1, 0))
				viewport.offset = start + lineInBlock
				viewport.clampOffset()
				return
			}
		}
	}
	viewport.offset = anchor.absolute
	viewport.clampOffset()
}
