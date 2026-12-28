package tui

import (
	"image"
	"strings"
	"time"

	"github.com/keakon/bubbles/v2/textinput"
	tea "github.com/keakon/bubbletea/v2"
)

// The history layer owns every key and every mouse event while it is open.
// Nothing it receives reaches the live session: no message is sent, no queue
// entry is changed, and no request is answered.

// handleCompactionHistoryKey routes a key to the history layer and redraws the
// snapshot images the key scrolled into view.
func (m *Model) handleCompactionHistoryKey(msg tea.KeyMsg) tea.Cmd {
	before := m.compactionHistoryImageView()
	return m.refreshHistoryImagesIfMoved(before, m.routeCompactionHistoryKey(msg))
}

// routeCompactionHistoryKey handles a history key. Navigation bindings follow
// the live KeyMap so custom bindings and counted jumps behave the same way in
// both views; actions that change live state stay out.
func (m *Model) routeCompactionHistoryKey(msg tea.KeyMsg) tea.Cmd {
	h := &m.compactionHistory
	if !h.active {
		return nil
	}
	key := msg.String()
	if isSuperC(msg) {
		h.count = 0
		return m.copyCompactionHistoryBlock()
	}
	if h.searching {
		h.count = 0
		return m.handleCompactionHistorySearchKey(msg, key)
	}
	if h.sourceListActive {
		// The source list owns every key while it is on screen: it is a
		// read-only browser and must not reach the live session.
		h.count = 0
		return m.handleCompactionHistorySourceKey(msg, key)
	}
	if digit, ok := normalCountDigit(key); ok {
		h.appendCount(digit)
		return nil
	}
	count := h.consumeCount()
	if keyMatches(key, m.keyMap.CompactionHistory) {
		return m.stepCompactionHistorySnapshot(-1)
	}
	if keyMatches(key, m.keyMap.CompactionHistoryNext) {
		return m.stepCompactionHistorySnapshot(1)
	}
	if key == "esc" {
		// The status bar advertises Esc as the way back to the live session,
		// so no binding can take it over.
		return m.closeCompactionHistory()
	}
	// Configured navigation bindings come first; the browser's own keys below
	// apply only when no binding claims the key, so a binding such as
	// next_user_block: [l] navigates instead of switching snapshots.
	switch {
	case keyMatches(key, m.keyMap.PrevBlock):
		m.focusCompactionHistoryBlock(-1, count, focusCompactionHistorySelectable)
	case keyMatches(key, m.keyMap.NextBlock):
		m.focusCompactionHistoryBlock(1, count, focusCompactionHistorySelectable)
	case keyMatches(key, m.keyMap.FullPageDown):
		if h.viewport != nil {
			m.scrollCompactionHistory(max(1, h.viewport.height-3) * count)
		}
	case keyMatches(key, m.keyMap.FullPageUp):
		if h.viewport != nil {
			m.scrollCompactionHistory(-max(1, h.viewport.height-3) * count)
		}
	case keyMatches(key, m.keyMap.ScrollToBottom):
		m.scrollCompactionHistoryToBottom()
	case keyMatches(key, m.keyMap.ScrollToTopSeq):
		m.scrollCompactionHistoryToTop()
	case keyMatches(key, m.keyMap.PrevUserBlock):
		m.focusCompactionHistoryJump(-1, count, userTurnBlockMatch)
	case keyMatches(key, m.keyMap.NextUserBlock):
		m.focusCompactionHistoryJump(1, count, userTurnBlockMatch)
	case keyMatches(key, m.keyMap.PrevAssistantBlock):
		m.focusCompactionHistoryJump(-1, count, blockTypeMatch(BlockAssistant))
	case keyMatches(key, m.keyMap.NextAssistantBlock):
		m.focusCompactionHistoryJump(1, count, blockTypeMatch(BlockAssistant))
	case keyMatches(key, m.keyMap.PrevSameTypeBlock):
		m.focusCompactionHistorySameType(-1, count)
	case keyMatches(key, m.keyMap.NextSameTypeBlock):
		m.focusCompactionHistorySameType(1, count)
	case keyMatches(key, m.keyMap.ToggleCollapse):
		cmd := m.toggleCompactionHistoryBlock()
		m.invalidateDrawCaches()
		return cmd
	case keyMatches(key, m.keyMap.SearchStart):
		return m.beginCompactionHistorySearch()
	case keyMatches(key, m.keyMap.SearchNext):
		m.stepCompactionHistoryMatch(true)
	case keyMatches(key, m.keyMap.SearchPrev):
		m.stepCompactionHistoryMatch(false)
	case key == "q":
		return m.closeCompactionHistory()
	case key == "left", key == "h":
		return m.stepCompactionHistorySnapshot(-1)
	case key == "right", key == "l":
		return m.stepCompactionHistorySnapshot(1)
	case key == "up":
		m.focusCompactionHistoryBlock(-1, count, focusCompactionHistorySelectable)
	case key == "down":
		m.focusCompactionHistoryBlock(1, count, focusCompactionHistorySelectable)
	case key == "end":
		m.scrollCompactionHistoryToBottom()
	case key == "home":
		m.scrollCompactionHistoryToTop()
	case key == "y":
		return m.copyCompactionHistoryBlock()
	}
	m.invalidateDrawCaches()
	return nil
}

func (m *Model) scrollCompactionHistoryToBottom() {
	if h := &m.compactionHistory; h.viewport != nil {
		h.viewport.ScrollToBottom()
	}
}

func (m *Model) scrollCompactionHistoryToTop() {
	if h := &m.compactionHistory; h.viewport != nil {
		h.viewport.ScrollToTop()
		m.setCompactionHistoryFocus(-1)
	}
}

// appendCount accumulates a count prefix for history navigation, matching the
// live Normal-mode chord count range.
func (h *compactionHistoryState) appendCount(digit int) {
	if h.count <= 0 {
		if digit == 0 {
			return
		}
		h.count = digit
		return
	}
	if h.count >= normalChordMaxCount {
		return
	}
	h.count = min(normalChordMaxCount, h.count*10+digit)
}

func (h *compactionHistoryState) consumeCount() int {
	count := h.count
	h.count = 0
	if count < 1 {
		return 1
	}
	return count
}

// handleCompactionHistorySearchKey routes a key while the query field has
// focus. In this state q and the arrow keys belong to the query.
func (m *Model) handleCompactionHistorySearchKey(msg tea.KeyMsg, key string) tea.Cmd {
	h := &m.compactionHistory
	switch key {
	case "esc":
		// The first Esc leaves the search, not the history.
		m.cancelCompactionHistorySearch()
		h.searching = false
		h.searchInput.Blur()
		m.invalidateDrawCaches()
		return nil
	case "enter":
		query := strings.TrimSpace(h.searchInput.Value())
		h.searching = false
		h.searchInput.Blur()
		cmd := m.startCompactionHistorySearch(query)
		m.invalidateDrawCaches()
		return cmd
	}
	var cmd tea.Cmd
	h.searchInput, cmd = h.searchInput.Update(msg)
	return cmd
}

// beginCompactionHistorySearch opens the query field of the history layer.
func (m *Model) beginCompactionHistorySearch() tea.Cmd {
	h := &m.compactionHistory
	h.searching = true
	h.searchInput = newCompactionHistorySearchInput()
	h.searchInput.SetWidth(max(m.width-40, 10))
	m.invalidateDrawCaches()
	return textinput.Blink
}

// scrollCompactionHistory scrolls the history viewport by a number of lines.
func (m *Model) scrollCompactionHistory(delta int) {
	h := &m.compactionHistory
	if h.viewport == nil || delta == 0 {
		return
	}
	if delta > 0 {
		h.viewport.ScrollDown(delta)
		return
	}
	h.viewport.ScrollUp(-delta)
}

// stepCompactionHistorySnapshot moves along the snapshots and back to the live
// session after the newest one, including while a read is still pending.
func (m *Model) stepCompactionHistorySnapshot(delta int) tea.Cmd {
	h := &m.compactionHistory
	if h.sourceListActive {
		// The source list is not a snapshot yet: stepping through the
		// session's snapshots here would silently open a source the
		// checkpoint never named.
		return nil
	}
	if len(h.snapshots) == 0 {
		if delta > 0 {
			return m.closeCompactionHistory()
		}
		return nil
	}
	position := h.current
	if h.loading && h.pendingIndex >= 0 {
		position = h.pendingIndex
	}
	next := position + delta
	if next < 0 {
		h.notice = compactionHistoryEarliestNotice
		h.noticeGeneration++
		generation := h.noticeGeneration
		m.invalidateDrawCaches()
		return tickCmd(compactionHistoryNoticeDuration, func(time.Time) tea.Msg {
			return compactionHistoryNoticeExpiredMsg{generation: generation}
		})
	}
	if next >= len(h.snapshots) {
		return m.closeCompactionHistory()
	}
	h.notice = ""
	return m.requestCompactionHistorySnapshot(next)
}

// focusCompactionHistorySelectable is the focus predicate of the card-by-card
// navigation: every card the live view can select.
func focusCompactionHistorySelectable(b *Block) bool {
	return b != nil && isSelectableBlockType(b.Type)
}

func (m *Model) focusCompactionHistorySameType(dir, count int) {
	h := &m.compactionHistory
	anchorID := m.compactionHistoryJumpAnchorID()
	if anchorID < 0 {
		return
	}
	block := h.viewport.GetFocusedBlock(anchorID)
	if block == nil {
		return
	}
	m.focusCompactionHistoryBlockFrom(anchorID, dir, count, blockTypeMatch(block.Type))
}

// compactionHistoryJumpAnchorID returns the card a structural jump starts
// from, like the live view's currentBlockID: the focused card, otherwise the
// card at the viewport offset, or -1 when neither resolves. The anchor itself
// is skipped, so a jump never lands on the card it started from.
func (m *Model) compactionHistoryJumpAnchorID() int {
	h := &m.compactionHistory
	if h.viewport == nil {
		return -1
	}
	if h.focusedBlockID >= 0 && indexOfBlockID(m.compactionHistoryBlocks(), h.focusedBlockID) >= 0 {
		return h.focusedBlockID
	}
	if block := h.viewport.GetBlockAtOffset(); block != nil {
		return block.ID
	}
	return -1
}

// focusCompactionHistoryJump runs a structural jump from the jump anchor.
func (m *Model) focusCompactionHistoryJump(dir, count int, match func(*Block) bool) {
	anchorID := m.compactionHistoryJumpAnchorID()
	if anchorID < 0 {
		return
	}
	m.focusCompactionHistoryBlockFrom(anchorID, dir, count, match)
}

// focusCompactionHistoryBlock moves the focus card by card from the focused
// card, or from the first (last) card when nothing is focused.
func (m *Model) focusCompactionHistoryBlock(dir, count int, match func(*Block) bool) {
	m.focusCompactionHistoryBlockFrom(m.compactionHistory.focusedBlockID, dir, count, match)
}

// focusCompactionHistoryBlockFrom moves the focus to the count-th next or
// previous card after currentID that satisfies the predicate, and brings it
// into view. When fewer than count matches remain it stops at the last match
// in that direction, matching live Normal-mode structural jumps.
func (m *Model) focusCompactionHistoryBlockFrom(currentID, dir, count int, match func(*Block) bool) {
	h := &m.compactionHistory
	blocks := m.compactionHistoryBlocks()
	if len(blocks) == 0 {
		return
	}
	if dir == 0 {
		dir = 1
	}
	if count < 1 {
		count = 1
	}
	currentIndex := indexOfBlockID(blocks, currentID)
	startIndex := 0
	if dir < 0 {
		startIndex = len(blocks) - 1
	}
	if currentIndex >= 0 {
		startIndex = currentIndex + dir
	}
	targetIndex := nthMatchingBlockIndex(blocks, startIndex, dir, count, match)
	if targetIndex < 0 {
		return
	}
	block := blocks[targetIndex]
	m.setCompactionHistoryFocus(block.ID)
	h.viewport.scrollToBlock(block.ID)
}

// toggleCompactionHistoryBlock folds or unfolds the focused card.
func (m *Model) toggleCompactionHistoryBlock() tea.Cmd {
	h := &m.compactionHistory
	if h.viewport == nil || h.focusedBlockID < 0 {
		return nil
	}
	block := h.viewport.GetFocusedBlock(h.focusedBlockID)
	if block == nil {
		return nil
	}
	if !block.ToggleAtWidth(h.viewport.width) {
		return nil
	}
	h.selection = viewportSelection{}
	h.viewport.noteBlockLineCountMayChange()
	h.viewport.UpdateBlock(block.ID)
	h.viewport.clampOffset()
	if h.searchQuery != "" {
		return m.startCompactionHistorySearch(h.searchQuery)
	}
	return nil
}

// copyCompactionHistoryBlock copies the focused card to the clipboard.
func (m *Model) copyCompactionHistoryBlock() tea.Cmd {
	h := &m.compactionHistory
	if sel := h.selection.rangePtr(); sel != nil {
		if text := h.viewport.ExtractSelectionText(*sel); text != "" {
			return writeClipboardCmd(text, "Selection copied to clipboard")
		}
	}
	return m.copyViewportBlock(h.viewport, h.focusedBlockID, "History card copied to clipboard")
}

// handleCompactionHistoryMouse routes a mouse event to the history layer and
// redraws the snapshot images it scrolled into view.
func (m *Model) handleCompactionHistoryMouse(msg tea.MouseMsg) tea.Cmd {
	before := m.compactionHistoryImageView()
	return m.refreshHistoryImagesIfMoved(before, m.routeCompactionHistoryMouse(msg))
}

func (m *Model) routeCompactionHistoryMouse(msg tea.MouseMsg) tea.Cmd {
	h := &m.compactionHistory
	if !h.active {
		return nil
	}
	switch msg := msg.(type) {
	case tea.MouseWheelMsg:
		delta := 0
		switch msg.Button {
		case tea.MouseWheelUp:
			delta = -3
		case tea.MouseWheelDown:
			delta = 3
		}
		point := image.Pt(msg.X, msg.Y)
		if point.In(m.layout.infoPanel) {
			m.scrollInfoPanel(delta)
		} else if point.In(h.area) {
			m.scrollCompactionHistory(delta)
		}
		m.invalidateDrawCaches()
		return nil
	case tea.MouseClickMsg:
		return m.handleCompactionHistoryClick(msg)
	case tea.MouseMotionMsg:
		m.updateCompactionHistorySelection(msg.Mouse())
	case tea.MouseReleaseMsg:
		if msg.Button == tea.MouseLeft {
			m.updateCompactionHistorySelection(msg.Mouse())
			h.selection.dragging = false
		}
	}
	m.invalidateDrawCaches()
	return nil
}

// Sidebar clicks may fold sections, but never switch agents or stop jobs.
func (m *Model) handleCompactionHistoryClick(msg tea.MouseClickMsg) tea.Cmd {
	h := &m.compactionHistory
	mouse := msg.Mouse()
	if mouse.Button != tea.MouseLeft {
		return nil
	}
	if section, ok := m.infoPanelSectionAtPoint(mouse.X, mouse.Y); ok {
		m.toggleInfoPanelSection(section)
		m.invalidateDrawCaches()
		return nil
	}
	if !image.Pt(mouse.X, mouse.Y).In(h.area) {
		return nil
	}
	if h.sourceListActive {
		return m.clickCompactionHistorySource(mouse.Y - h.contentTop())
	}
	m.beginCompactionHistorySelection(mouse)
	m.invalidateDrawCaches()
	return nil
}
