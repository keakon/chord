package tui

import (
	"fmt"
	"image"
	"strings"
	"time"

	tea "github.com/keakon/bubbletea/v2"
	"github.com/keakon/lipgloss/v2"
	uv "github.com/keakon/ultraviolet"
	"github.com/keakon/ultraviolet/screen"
	"github.com/keakon/x/ansi"

	"github.com/keakon/chord/internal/buildinfo"
)

// Draw draws the TUI onto the given screen using layered rendering: base layer
// first (sidebar, main, infoPanel, input, toast, status), then overlays (session/model
// dialogs, slash completion). Dialogs and completion are drawn last so they float on top.
func (m *Model) Draw(scr uv.Screen, area image.Rectangle) *tea.Cursor {
	return m.drawFrame(scr, area)
}

// renderFrameDiagSignature captures the separator-relevant inputs of a rendered
// frame. drawFrame records a render-frame diagnostic only when this signature
// changes, so identical consecutive frames cost no diagnostic formatting on the
// per-frame render path.
type renderFrameDiagSignature struct {
	w, h   int
	layout tuiLayout
}

func debugViewportOffset(v *Viewport) int {
	if v == nil {
		return -1
	}
	return v.offset
}

func (m *Model) drawFrame(scr uv.Screen, area image.Rectangle) *tea.Cursor {
	if m.beginModelDisplayFrame() {
		defer m.endModelDisplayFrame()
	}
	m.renderFrameGeneration++
	w, h := area.Dx(), area.Dy()
	layout := m.generateLayout(w, h)
	m.layout = layout
	if sig := (renderFrameDiagSignature{
		w:      w,
		h:      h,
		layout: layout,
	}); !m.renderFrameDiagRecorded || sig != m.renderFrameDiag {
		m.renderFrameDiag = sig
		m.renderFrameDiagRecorded = true
		m.recordTUIDiagnostic(
			"render-frame",
			"size=%dx%d layout_main=%s layout_input=%s layout_status=%s separators=%s frame=%d",
			w,
			h,
			debugRectString(layout.main),
			debugRectString(layout.input),
			debugRectString(layout.status),
			debugSeparatorRows(layout),
			m.renderFrameGeneration,
		)
	}

	// The frame rebuild starts from a clean slate: nothing has re-rendered
	// yet, so if every layer blits its cache unchanged the frame is
	// byte-identical to the previous one and View() can skip its comparison.
	// A resize since the last frame reshapes every layer rect, so it starts
	// the frame dirty.
	m.frameContentDirty = m.screenResized
	m.screenResized = false
	m.overlayDrawnThisFrame = false

	m.clearScreenBuffer(scr)

	if m.quitting {
		uv.NewStyledString("Goodbye!\n").Draw(scr, area)
		return nil
	}
	if m.compactionHistoryActive() {
		m.overlayDrawnThisFrame = true
		m.renderToCache(&m.cachedCompactionHistoryRender, m.renderCompactionHistory(layout.main))
		m.drawCachedRenderable(scr, layout.main, &m.cachedCompactionHistoryRender)
		m.drawInfoPanelLayer(scr, layout)
		if layout.input.Dy() > 0 {
			uv.NewStyledString(m.renderCompactionHistorySearch(layout.input.Dx())).Draw(scr, layout.input)
			m.frameContentDirty = true
		}
		m.drawFooterLayers(scr, layout)
		return nil
	}
	if m.cachedCompactionHistoryRender.text != "" {
		m.frameContentDirty = true
		m.cachedCompactionHistoryRender = cachedRenderable{}
	}

	// ---- Base layer ----
	m.drawBaseLayers(scr, layout)

	// ---- Overlay layer (drawn last so they float on top) ----
	m.drawOverlayLayers(scr, area, layout)

	// Cursor for input focus: textarea returns position relative to its content;
	// add layout offset. No border/padding: Y offset is separator line (1), X has no extra padding.
	if m.cachedInputCursorOK {
		cur := m.cachedInputCursor
		cur.Y += layout.input.Min.Y + 1 // separator line(1)
		cur.X += layout.input.Min.X
		return &cur
	}
	return nil
}

func (m *Model) drawMainLayer(scr uv.Screen, layout tuiLayout) {
	// Main: viewport, directory, or welcome (no dialogs here; those are overlay)
	viewportWidth := layout.main.Dx()
	viewportHeight := layout.main.Dy()
	if m.viewport != nil && (m.viewport.width != viewportWidth || m.viewport.height != viewportHeight) {
		m.recordTUIDiagnostic("viewport-layout-sync", "stale=%dx%d layout=%dx%d offset=%d mode=%s", m.viewport.width, m.viewport.height, viewportWidth, viewportHeight, debugViewportOffset(m.viewport), debugModeString(m.mode))
	}
	m.viewport.SetSize(viewportWidth, viewportHeight)
	var mainContent string
	spinnerFrame := m.activityFrame()
	selection := m.viewportSelectionPtr()
	searchBlockIndex := -1
	if m.search.State.Active {
		searchBlockIndex = m.searchCurrentBlockIndex()
	}
	mainKey := m.mainRenderKey(m.mode, viewportWidth)
	switch m.mode {
	case ModeDirectory:
		mainContent = m.renderDirectory()
	case ModeHelp:
		mainContent = m.renderHelpView()
	case ModeContentViewer:
		mainContent = m.renderContentViewer()
	default:
		needMainRender := m.cachedMainKey != mainKey || m.cachedMainSpinnerFrame != spinnerFrame || m.cachedMainSearchBlockIndex != searchBlockIndex
		if selection == nil {
			needMainRender = needMainRender || m.cachedMainSelActive
		} else {
			needMainRender = needMainRender || !m.cachedMainSelActive || m.cachedMainSel != *selection
		}
		if needMainRender {
			mainContent = m.viewport.Render(spinnerFrame, selection, searchBlockIndex, m.searchCurrentInnerOffset(), m.search.State.Query)
		} else {
			mainContent = m.cachedMainRender.text
		}
		// Show the welcome screen only when nothing has been rendered yet.
		// Do not key off agent message history here because the TUI appends
		// blocks immediately on user input.
		if len(m.viewport.blocks) == 0 {
			// Hints must match the active mode: the TUI starts in Insert mode,
			// where "?" would just type a character instead of opening help.
			welcomeHints := welcomeKeyHints(m.mode, m.keyMap)
			for i := range welcomeHints {
				welcomeHints[i] = currentStyles.DimStyle.Render(welcomeHints[i])
			}
			emptyMessage := currentStyles.DimStyle.Render("No messages yet. Start a conversation!")
			if m.startupRestorePending {
				emptyMessage = currentStyles.DimStyle.Render("Restoring session...")
			}
			splashReveal := splashStepCount(viewportWidth, m.viewport.height)
			if m.splashAnimating {
				splashReveal = m.splashStep
			}
			splashLines, splashSwash := splashFrame(viewportWidth, m.viewport.height, splashReveal)
			welcomeParts := append(splashLines, splashSwash...)
			welcomeParts = append(welcomeParts,
				"",
				currentStyles.DimStyle.Render(buildinfo.Current().Short()),
				"",
			)
			workflowLines := m.renderWelcomeWorkflowLines(max(viewportWidth-2, 1))
			if len(workflowLines) > 0 && !m.startupRestorePending {
				emptyMessage = currentStyles.DimStyle.Render("Workflow running. You can continue chatting.")
				welcomeParts = append(welcomeParts, emptyMessage, "")
				welcomeParts = append(welcomeParts, workflowLines...)
			} else {
				welcomeParts = append(welcomeParts, emptyMessage)
			}
			welcomeParts = append(welcomeParts, "", strings.Join(welcomeHints, "\n"))
			// The hints are wider than a narrow viewport, and lipgloss.Place
			// pads a block to its box rather than truncating it: the overflow
			// is clipped by the screen buffer instead, landing a glyph on the
			// terminal's last physical column. Writing that column makes some
			// hosts emit an extra wrap for the frame, so clamp the block to one
			// column less first and leave the column clear.
			welcomeBody := lipgloss.NewStyle().MaxWidth(max(viewportWidth-1, 1)).
				Render(lipgloss.JoinVertical(lipgloss.Center, welcomeParts...))
			welcome := lipgloss.Place(viewportWidth, m.viewport.height,
				lipgloss.Center, lipgloss.Center,
				welcomeBody,
			)
			mainContent = welcome
		}
	}
	if layout.main.Dx() > 0 && layout.main.Dy() > 0 {
		if m.cachedMainKey != mainKey || m.cachedMainRender.text != mainContent {
			m.cachedMainKey = mainKey
			m.cachedMainSpinnerFrame = spinnerFrame
			m.cachedMainSearchBlockIndex = searchBlockIndex
			if selection == nil {
				m.cachedMainSelActive = false
				m.cachedMainSel = SelectionRange{}
			} else {
				m.cachedMainSelActive = true
				m.cachedMainSel = *selection
			}
			m.cachedMainRender.text = mainContent
			m.cachedMainRender.lines = nil
			m.cachedMainRender.cellsValid = false
			m.frameContentDirty = true
			uv.NewStyledString(mainContent).Draw(scr, layout.main)
			return
		}
		if !m.cachedMainRender.cellsValid {
			m.renderToCache(&m.cachedMainRender, mainContent)
		}
		m.blitCachedRenderable(scr, layout.main, &m.cachedMainRender)
	}
}

func (m *Model) drawInfoPanelLayer(scr uv.Screen, layout tuiLayout) {
	if layout.infoPanel.Dx() > 0 && (m.compactionHistoryActive() || m.mode != ModeStatus) {
		infoView := m.renderInfoPanel(layout.infoPanel.Dx(), layout.infoPanel.Dy())
		if m.cachedInfoPanelRender.text != infoView {
			m.renderToCache(&m.cachedInfoPanelRender, infoView)
		}
		m.blitCachedRenderable(scr, layout.infoPanel, &m.cachedInfoPanelRender)
	} else if m.cachedInfoPanelRender.text != "" {
		// The panel stopped being drawn (narrow window or status mode), so its
		// area now shows the cleared background instead of the cached cells.
		// Clear the cache so only this first frame is dirty.
		m.frameContentDirty = true
		m.cachedInfoPanelRender = cachedRenderable{}
	}
}

func (m *Model) drawBaseLayers(scr uv.Screen, layout tuiLayout) {
	m.drawMainLayer(scr, layout)
	m.drawInfoPanelLayer(scr, layout)

	// Sync textarea height (safety net; primary sync happens in Update paths).
	// Keep render-time height semantics aligned with update/layout logic: use
	// display lines (soft wraps included), not logical \n-split lines.
	if wantInputHeight := m.input.ClampedDisplayLineCount(); m.input.Height() != wantInputHeight {
		m.input.SetHeight(wantInputHeight)
	}

	inputSuppressed := m.interactionSuppressed()
	inputValue := m.input.DisplayValue()
	inputSelection := m.input.SelectionState()
	inputFocused := m.input.Focused()
	inputBangMode := m.input.BangMode()
	inputLine := m.input.Line()
	inputColumn := m.input.Column()
	inputScrollY := m.input.ScrollYOffset()
	inputAnimKey := m.inputAnimationCacheKeyAt(time.Now())
	searchInputArea := ""
	if m.mode == ModeSearch {
		searchWidth := max(m.width-1, 1)
		searchInputArea = " " + m.search.View(searchWidth)
	}
	needInputRender := m.cachedInputKey == "" ||
		m.cachedInputMode != m.mode ||
		m.cachedInputWidth != m.width ||
		m.cachedInputHeight != layout.input.Dy() ||
		m.cachedInputSuppressed != inputSuppressed ||
		m.cachedInputSelectionAlive != m.input.HasSelection() ||
		m.cachedInputFocused != inputFocused ||
		m.cachedInputBangMode != inputBangMode ||
		m.cachedInputValue != inputValue ||
		m.cachedInputLine != inputLine ||
		m.cachedInputColumn != inputColumn ||
		m.cachedInputScrollY != inputScrollY ||
		m.cachedInputAnimKey != inputAnimKey ||
		m.cachedInputSelection != inputSelection ||
		(m.mode == ModeSearch && m.cachedInputRender.text != searchInputArea)
	if needInputRender {
		var inputArea string
		switch m.mode {
		case ModeInsert:
			sep := m.renderAnimatedInputSeparator(m.drawableLineWidth())
			inputArea = sep + "\n" + m.input.ViewWithSelection() + "\n"
		case ModeSearch:
			inputArea = searchInputArea
		default:
			sep := m.renderAnimatedInputSeparator(m.drawableLineWidth())
			inputArea = sep + "\n" + m.input.ViewWithSelection() + "\n"
		}
		if inputSuppressed {
			inputArea = renderDisabledInputArea(inputArea)
		}
		inputKey := fmt.Sprintf("%d|%d|%s|%d", m.mode, m.width, inputArea, layout.input.Dy())
		if m.cachedInputKey != inputKey || m.cachedInputRender.text != inputArea {
			m.cachedInputKey = inputKey
			m.renderToCache(&m.cachedInputRender, inputArea)
		}
		m.cachedInputMode = m.mode
		m.cachedInputWidth = m.width
		m.cachedInputHeight = layout.input.Dy()
		m.cachedInputSuppressed = inputSuppressed
		m.cachedInputSelectionAlive = m.input.HasSelection()
		m.cachedInputFocused = inputFocused
		m.cachedInputBangMode = inputBangMode
		m.cachedInputValue = inputValue
		m.cachedInputLine = inputLine
		m.cachedInputColumn = inputColumn
		m.cachedInputScrollY = inputScrollY
		m.cachedInputSelection = inputSelection
		m.cachedInputAnimKey = inputAnimKey
		m.cachedInputCursorOK = false
		if !inputSuppressed && (m.mode == ModeInsert || m.mode == ModeNormal) && inputFocused {
			if cur := m.input.Cursor(); cur != nil {
				m.cachedInputCursor = *cur
				m.cachedInputCursorOK = true
			}
		}
	}
	m.blitCachedRenderable(scr, layout.input, &m.cachedInputRender)

	// Attachment bar (above input)
	if layout.attachments.Dy() > 0 {
		attachKey := m.attachmentsFingerprint()
		if m.cachedAttachKey != attachKey || !m.cachedAttachmentsPresent {
			m.cachedAttachKey = attachKey
			m.cachedAttachmentsPresent = true
			m.renderToCache(&m.cachedAttachRender, m.renderAttachments())
		}
		m.blitCachedRenderable(scr, layout.attachments, &m.cachedAttachRender)
	} else if m.cachedAttachRender.text != "" || m.cachedAttachmentsPresent {
		// The bar stopped being drawn (its layout height tracks the
		// attachments), so its area now shows the cleared background. Clear the
		// cache so only this first frame is dirty.
		m.frameContentDirty = true
		m.cachedAttachmentsPresent = false
		m.cachedAttachKey = ""
		m.cachedAttachRender = cachedRenderable{}
	}

	// Queued drafts bar (above attachments/input)
	if layout.queue.Dy() > 0 {
		queueKey := m.queuedDraftsFingerprint(layout.queue.Dx(), layout.queue.Dy())
		if m.cachedQueueKey != queueKey || !m.cachedQueuePresent || m.cachedQueueWidth != layout.queue.Dx() || m.cachedQueueHeight != layout.queue.Dy() {
			m.cachedQueuePresent = true
			m.cachedQueueWidth = layout.queue.Dx()
			m.cachedQueueHeight = layout.queue.Dy()
			m.cachedQueueKey = queueKey
			m.renderToCache(&m.cachedQueueRender, m.renderQueuedDrafts(layout.queue.Dx(), layout.queue.Dy()))
		}
		m.blitCachedRenderable(scr, layout.queue, &m.cachedQueueRender)
	} else if m.cachedQueueRender.text != "" || m.cachedQueuePresent {
		// The bar stopped being drawn (its layout height tracks the queued
		// drafts and mailboxes), so its area now shows the cleared background.
		// Clear the cache so only this first frame is dirty.
		m.frameContentDirty = true
		m.cachedQueuePresent = false
		m.cachedQueueWidth = 0
		m.cachedQueueHeight = 0
		m.cachedQueueKey = ""
		m.cachedQueueRender = cachedRenderable{}
	}

	m.drawFooterLayers(scr, layout)
}

func (m *Model) drawFooterLayers(scr uv.Screen, layout tuiLayout) {
	if layout.statusSeparator.Dy() > 0 {
		separator := currentStyles.InputSeparatorDimmedStyle.Render(
			strings.Repeat(SectionSeparator, max(layout.statusSeparator.Dx()-1, 0)))
		uv.NewStyledString(separator).Draw(scr, layout.statusSeparator)
		m.frameContentDirty = true
	}

	// Toast: transient and short-lived, so keep its frames on the compared
	// path — the toast rect can move with layout and its disappearance clears
	// the area without any renderToCache call.
	if m.activeToast != nil && layout.toast.Dy() > 0 {
		m.frameContentDirty = true
		toastKey := m.toastFingerprint()
		if m.cachedToastKey != toastKey {
			m.cachedToastKey = toastKey
			m.renderToCache(&m.cachedToastRender, m.renderToast())
		}
		m.drawCachedRenderable(scr, layout.toast, &m.cachedToastRender)
	} else if m.cachedToastRender.text != "" || m.cachedToastKey != "" {
		m.frameContentDirty = true
		m.cachedToastKey = ""
		m.cachedToastRender = cachedRenderable{}
	}

	// Status bar always at the bottom row. One sample feeds both the cache key
	// and a miss's render, so the row and the key that guards it describe the
	// same instant. A hit keeps the clickable regions from the frame that drew
	// them; a hidden footer samples nothing.
	if layout.status.Dy() > 0 {
		inputs := m.statusBarInputs(time.Now())
		statusKey := m.statusBarFingerprintFromInputs(inputs)
		if m.cachedStatusKey != statusKey {
			statusView := m.renderStatusBarFromInputs(inputs)
			m.cachedStatusKey = statusKey
			m.renderToCache(&m.cachedStatusRender, statusView)
		}
		m.blitCachedRenderable(scr, layout.status, &m.cachedStatusRender)
	}

}

func (m *Model) drawOverlayLayers(scr uv.Screen, area image.Rectangle, layout tuiLayout) {
	// Dialogs use full-screen bounds (area) so they overlay everything
	// (sidebar, infoPanel, etc.) so they appear on top of all other layers.

	switch m.mode {
	case ModeInputHistorySearch, ModeInputHistoryClearConfirm:
		dialog := m.renderInputHistory()
		m.renderOverlayCached(scr, centeredRect(area, dialog), &m.cachedOverlayRender, dialog)
	case ModeStatus:
		m.drawStatusPanel(scr, layout)
	case ModeMCPSelect:
		dialog := m.renderMCPSelectDialog()
		dialogRect := centeredRect(area, dialog)
		m.renderOverlayCached(scr, dialogRect, &m.cachedOverlayRender, dialog)
	case ModeSkillSelect:
		dialog := m.renderSkillSelectDialog()
		dialogRect := centeredRect(area, dialog)
		m.renderOverlayCached(scr, dialogRect, &m.cachedOverlayRender, dialog)
	case ModeMemoryPanel:
		dialog := m.renderMemoryPanel()
		m.renderOverlayCached(scr, centeredRect(area, dialog), &m.cachedOverlayRender, dialog)
	case ModeSessionSelect:
		dialog := m.renderSessionSelectDialog()
		dialogRect := centeredRect(area, dialog)
		m.renderOverlayCached(scr, dialogRect, &m.cachedOverlayRender, dialog)
	case ModeSessionDeleteConfirm:
		if dialog := m.renderSessionDeleteConfirmDialog(); dialog != "" {
			dialogRect := centeredRect(area, dialog)
			m.renderOverlayCached(scr, dialogRect, &m.cachedOverlayRender, dialog)
		}
	case ModeModelSelect:
		dialog := m.renderModelSelectDialog()
		dialogRect := centeredRect(area, dialog)
		m.renderOverlayCached(scr, dialogRect, &m.cachedOverlayRender, dialog)
	case ModeRoleSelect:
		dialog := m.renderRoleSelectDialog()
		dialogRect := centeredRect(area, dialog)
		m.renderOverlayCached(scr, dialogRect, &m.cachedOverlayRender, dialog)
	case ModeUsageStats:
		if dialog := m.renderUsageStatsDialog(); dialog != "" {
			dialogRect := centeredRect(area, dialog)
			m.renderOverlayCached(scr, dialogRect, &m.cachedOverlayRender, dialog)
		}
	case ModeErrorPanel:
		if dialog := m.renderErrorPanelDialog(); dialog != "" {
			dialogRect := centeredRect(area, dialog)
			m.renderOverlayCached(scr, dialogRect, &m.cachedOverlayRender, dialog)
		}
	case ModeConfirm:
		if dialog := m.renderConfirmDialog(); dialog != "" {
			dialogRect := centeredRect(area, dialog)
			m.renderOverlayCached(scr, dialogRect, &m.cachedOverlayRender, dialog)
		}
	case ModeQuestion:
		if dialog := m.renderQuestionDialog(); dialog != "" {
			dialogRect := centeredRect(area, dialog)
			m.renderOverlayCached(scr, dialogRect, &m.cachedOverlayRender, dialog)
		}
	case ModeFileViewer:
		if dialog := m.renderFileViewerOverlay(); dialog != "" {
			m.renderOverlayCached(scr, centeredRect(area, dialog), &m.cachedOverlayRender, dialog)
		}
	case ModeImageViewer:
		if dialog := m.renderImageViewerOverlay(); dialog != "" {
			dialogRect := centeredRect(area, dialog)
			m.renderOverlayCached(scr, dialogRect, &m.cachedOverlayRender, dialog)
		}
	case ModeInputQueue:
		dialog := m.renderInputQueuePanel()
		m.renderOverlayCached(scr, centeredRect(area, dialog), &m.cachedOverlayRender, dialog)
	case ModeRules:
		if dialog := m.renderRulesList(); dialog != "" {
			dialogRect := centeredRect(area, dialog)
			m.renderOverlayCached(scr, dialogRect, &m.cachedOverlayRender, dialog)
		}
	case ModeStopJobConfirm:
		if dialog := m.renderStopJobConfirmDialog(); dialog != "" {
			dialogRect := centeredRect(area, dialog)
			m.renderOverlayCached(scr, dialogRect, &m.cachedOverlayRender, dialog)
		}
	case ModeContext:
		if dialog := m.renderContextOverlayDialog(); dialog != "" {
			m.renderOverlayCached(scr, centeredRect(area, dialog), &m.cachedOverlayRender, dialog)
		}
	case ModeJobsOverlay:
		if dialog := m.renderJobsOverlayDialog(); dialog != "" {
			dialogRect := centeredRect(area, dialog)
			m.renderOverlayCached(scr, dialogRect, &m.cachedOverlayRender, dialog)
		}
	}
	if m.sessionSwitch.active() {
		if dialog := m.renderSessionSwitchOverlay(area); dialog != "" {
			dialogRect := centeredRect(area, dialog)
			m.renderOverlayCached(scr, dialogRect, &m.cachedHelpRender, dialog)
		}
	}

	// Slash completion: draw absolutely last, above all other dialogs/panels
	popupVisible := false
	m.workflowCompletion.drawn = drawnWorkflowChoice{}
	if m.mode == ModeInsert {
		if drop, dropLines := m.slashCompletionOverlay(); drop != "" && dropLines <= layout.main.Dy() {
			// Slash completion: draw at bottom of main area
			y0 := layout.main.Max.Y - dropLines
			// Keep within main area so it doesn't overlap the info panel/sidebar.
			dropRect := image.Rect(layout.main.Min.X, y0, layout.main.Max.X, layout.main.Max.Y)
			uv.NewStyledString(drop).Draw(scr, dropRect)
			if choice := m.slashCache.choice; choice.Workflow {
				m.workflowCompletion.drawn = drawnWorkflowChoice{
					value: m.slashCache.value, index: m.slashCompleteSelected, cmd: choice,
				}
			}
			popupVisible = true
		}
		// @ mention file completion popup
		if m.atMentionOpen && m.atMentionList != nil && m.atMentionList.Len() > 0 {
			popupWidth := min(50, m.width/2)
			popup := m.atMentionList.Render(popupWidth, currentStyles)
			popupHeight := lipgloss.Height(popup)
			x := layout.input.Min.X
			y := max(layout.input.Min.Y-popupHeight, 0)
			popupRect := image.Rect(x, y, x+popupWidth, y+popupHeight)
			uv.NewStyledString(popup).Draw(scr, popupRect)
			popupVisible = true
		}
	}
	// The popups draw straight into the screen buffer, so both their content
	// changes and their disappearance change the frame without any
	// renderToCache call.
	if popupVisible || m.popupOverlaysVisible {
		m.frameContentDirty = true
	}
	m.popupOverlaysVisible = popupVisible

	// A mode change away from an overlay stops drawing it without any
	// renderToCache call; the exposed cells now show the base layers, so the
	// frame differs from the previous one. Clear the caches so only the first
	// such frame is dirty and later frames can take the clean-frame path.
	if !m.overlayDrawnThisFrame && (m.cachedOverlayRender.text != "" || m.cachedHelpRender.text != "") {
		m.frameContentDirty = true
		m.cachedOverlayRender = cachedRenderable{}
		m.cachedHelpRender = cachedRenderable{}
	}
	if m.mode != ModeStatus && (m.cachedStatusPanelHint.text != "" || m.cachedStatusPanelBody.text != "") {
		m.frameContentDirty = true
		m.cachedStatusPanelHint = cachedRenderable{}
		m.cachedStatusPanelBody = cachedRenderable{}
	}
}

// bottomLeftOverlayDrawn reports whether an overlay covers the first cell of the
// last main row right now: the slash completion dropdown and the @ mention list
// are the only layers drawn there. The renderer only rewrites cells it believes
// changed, so once such an overlay goes away that cell keeps whatever the host
// still shows until the next full repaint. Callers therefore compare this before
// and after handling a message to detect the dismissal.
//
// It must describe the frame on screen, so it reads the layout the render path
// keeps — via ensureLayout, which computes it when nothing has been drawn yet —
// rather than a freshly derived one, and it asks slashCompletionOverlay for the
// dropdown instead of re-deriving the condition the renderer draws under.
func (m *Model) bottomLeftOverlayDrawn() bool {
	if m.mode != ModeInsert {
		return false
	}
	if _, dropLines := m.slashCompletionOverlay(); dropLines > 0 && dropLines <= m.ensureLayout().main.Dy() {
		return true
	}
	return m.atMentionOpen && m.atMentionList != nil && m.atMentionList.Len() > 0
}

// View renders the entire screen (Bubble Tea v2: returns tea.View with Content from buffer).
func (m *Model) View() tea.View {
	if m.shouldFreezeRender() {
		v := m.cachedFrozenView
		v.WindowTitle = m.terminalTitleView
		v.ProgramStatus = programStatusForView(m)
		return v
	}
	if m.shouldDeferStreamRender() {
		v := m.cachedFullView
		v.WindowTitle = m.terminalTitleView
		v.ProgramStatus = programStatusForView(m)
		return v
	}

	var v tea.View
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	v.ReportFocus = true
	v.BackgroundColor = m.canvasTerminalBackground()

	if m.quitting {
		v.Content = "Goodbye!\n"
		m.cachedFullView = v
		m.cachedFullViewValid = true
		m.setStreamRenderInvalidation(streamRenderInvalidateClear)
		return v
	}

	m.ensureScreenBuffer(m.width, m.height)
	canvas := m.screenBuf
	v.Cursor = m.Draw(canvas, canvas.Bounds())

	if m.cachedFullViewValid && !m.frameContentDirty {
		// No layer re-rendered and none disappeared this frame: the rebuilt
		// canvas is byte-identical to the previous one, so reuse the cached
		// render without the full-screen per-cell comparison.
		v.Content = m.cachedFullView.Content
	} else {
		m.paintCanvas(canvas.Lines)
		if m.cachedFullViewValid && screenLinesEqual(m.cachedScreenLines, canvas.Lines) {
			v.Content = m.cachedFullView.Content
		} else {
			v.Content = canvas.Render()
			m.cachedScreenLines = cloneScreenLines(m.cachedScreenLines, canvas.Lines)
		}
	}
	v.WindowTitle = m.terminalTitleView
	v.ProgramStatus = programStatusForView(m)
	m.cachedFullView = v
	m.cachedFullViewValid = true
	if m.renderFreezeActive {
		m.cachedFrozenView = v
		m.cachedFrozenViewValid = true
	}
	m.streamRenderForceView = false
	m.streamRenderDeferred = m.streamRenderDeferNext
	m.streamRenderDeferNext = false
	return v
}

func screenLinesEqual(cached, current uv.Lines) bool {
	if len(cached) != len(current) {
		return false
	}
	for y := range current {
		if len(cached[y]) != len(current[y]) {
			return false
		}
		for x := range current[y] {
			if !cached[y][x].Equal(&current[y][x]) {
				return false
			}
		}
	}
	return true
}

func cloneScreenLines(dst, src uv.Lines) uv.Lines {
	if len(dst) != len(src) {
		dst = make(uv.Lines, len(src))
	}
	for y := range src {
		if len(dst[y]) != len(src[y]) {
			dst[y] = make(uv.Line, len(src[y]))
		}
		copy(dst[y], src[y])
	}
	return dst
}

// ensureScreenBuffer reuses the existing UV screen buffer across View() calls.
// Reallocating the whole buffer every frame was unnecessary churn once higher-
// level layout work had been cached; keeping one buffer and resizing in place
// reduces per-frame allocations and keeps cached draw paths effective.
func (m *Model) ensureScreenBuffer(width, height int) {
	if width <= 0 {
		width = 80
	}
	if height <= 0 {
		height = 24
	}
	if m.screenBuf.RenderBuffer == nil {
		m.screenBuf = newScreenBuffer(width, height)
		m.refreshScreenBlankLine(width)
		return
	}
	if m.screenBuf.Width() != width || m.screenBuf.Height() != height {
		m.screenResized = true
	}
	m.screenBuf.Method = ansi.GraphemeWidth
	m.screenBuf.Resize(width, height)
	m.refreshScreenBlankLine(width)
}

// drawableLineWidth is the widest row content that still leaves the terminal's
// last physical column unwritten. A character in that column makes some hosts
// emit an extra wrap for the frame, and the diff renderer only rewrites cells it
// believes changed, so the stale row would survive until a full repaint.
func (m *Model) drawableLineWidth() int {
	return max(m.width-1, 1)
}

func (m *Model) refreshScreenBlankLine(width int) {
	if width < 0 {
		width = 0
	}
	if len(m.screenBlankLine) == width {
		return
	}
	m.screenBlankLine = make(uv.Line, width)
	for i := range m.screenBlankLine {
		m.screenBlankLine[i] = uv.EmptyCell
	}
}

func (m *Model) clearScreenBuffer(scr uv.Screen) {
	type lineAccessor interface {
		Line(y int) uv.Line
	}
	lines, ok := scr.(lineAccessor)
	if !ok {
		screen.Clear(scr)
		return
	}
	bounds := scr.Bounds()
	width := bounds.Dx()
	if len(m.screenBlankLine) != width {
		m.refreshScreenBlankLine(width)
	}
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		line := lines.Line(y)
		if line == nil {
			continue
		}
		copy(line, m.screenBlankLine)
	}
}

// newScreenBuffer creates a screen buffer whose width accounting matches the
// rest of the TUI rendering pipeline. GraphemeWidth correctly handles emoji
// clusters and odd sequences like "\u200d♀️" without collapsing them to one cell.
func newScreenBuffer(width, height int) uv.ScreenBuffer {
	canvas := uv.NewScreenBuffer(width, height)
	canvas.Method = ansi.GraphemeWidth
	return canvas
}
