package tui

import (
	"reflect"
	"strings"
	"testing"

	tea "github.com/keakon/bubbletea/v2"
	"github.com/keakon/x/ansi"

	"github.com/keakon/chord/internal/message"
)

func compactionHistoryTextPoint(t *testing.T, m *Model, blockID int, text string) tea.Mouse {
	t.Helper()
	h := &m.compactionHistory
	m.renderCompactionHistory(m.compactionHistoryArea())
	block := h.viewport.GetFocusedBlock(blockID)
	offset, ok := h.viewport.LineOffsetForBlockID(blockID)
	if !ok || block == nil {
		t.Fatalf("block %d is not installed", blockID)
	}
	for line := 0; line < block.LineCount(h.viewport.width); line++ {
		plain, _ := h.viewport.GetLinePlain(blockID, line)
		if before, _, found := strings.Cut(plain, text); found {
			return tea.Mouse{
				X:      h.area.Min.X + ansi.StringWidth(before),
				Y:      h.contentTop() + offset + line - h.viewport.offset,
				Button: tea.MouseLeft,
			}
		}
	}
	t.Fatalf("block %d does not render %q", blockID, text)
	return tea.Mouse{}
}

func TestCompactionHistoryDragSelectsRenderedColumns(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(map[bool]string{false: "forward", true: "reverse"}[reverse], func(t *testing.T) {
			m := installedCompactionHistoryModel(t, []message.Message{{Role: message.RoleUser, Content: "alpha bravo charlie"}})
			t.Cleanup(func() { _ = m.Close() })
			start := compactionHistoryTextPoint(t, m, 0, "bravo")
			end := start
			end.X += len("bravo") - 1
			if reverse {
				start, end = end, start
			}
			m.handleCompactionHistoryMouse(tea.MouseClickMsg(start))
			m.handleCompactionHistoryMouse(tea.MouseMotionMsg(end))
			m.handleCompactionHistoryMouse(tea.MouseReleaseMsg(end))
			selection := m.compactionHistory.selection.rangePtr()
			if selection == nil || m.compactionHistory.viewport.ExtractSelectionText(*selection) != "bravo" {
				t.Fatalf("selection = %#v, want bravo", selection)
			}
			if m.compactionHistory.selection.dragging {
				t.Fatal("mouse release did not end selection")
			}
		})
	}
}

func TestCompactionHistorySelectionCrossesCards(t *testing.T) {
	m := installedCompactionHistoryModel(t, []message.Message{
		{Role: message.RoleUser, Content: "alpha bravo"},
		{Role: message.RoleAssistant, Content: "charlie delta"},
	})
	t.Cleanup(func() { _ = m.Close() })
	start := compactionHistoryTextPoint(t, m, 0, "bravo")
	end := compactionHistoryTextPoint(t, m, 1, "charlie")
	end.X += len("charlie") - 1
	m.handleCompactionHistoryMouse(tea.MouseClickMsg(start))
	m.handleCompactionHistoryMouse(tea.MouseMotionMsg(end))
	m.handleCompactionHistoryMouse(tea.MouseReleaseMsg(end))
	selection := m.compactionHistory.selection.rangePtr()
	if selection == nil {
		t.Fatal("no selection was created")
	}
	if text := m.compactionHistory.viewport.ExtractSelectionText(*selection); text != "bravo\nASSISTANT #2\ncharlie" {
		t.Fatalf("cross-card text = %q", text)
	}
}

func TestCompactionHistorySelectionUsesDisplayWidth(t *testing.T) {
	m := installedCompactionHistoryModel(t, []message.Message{{Role: message.RoleUser, Content: "alpha 中文 beta"}})
	t.Cleanup(func() { _ = m.Close() })
	start := compactionHistoryTextPoint(t, m, 0, "中文")
	end := start
	end.X += 3
	m.handleCompactionHistoryMouse(tea.MouseClickMsg(start))
	m.handleCompactionHistoryMouse(tea.MouseMotionMsg(end))
	m.handleCompactionHistoryMouse(tea.MouseReleaseMsg(end))
	selection := m.compactionHistory.selection.rangePtr()
	if selection == nil || m.compactionHistory.viewport.ExtractSelectionText(*selection) != "中文" {
		t.Fatalf("wide character selection = %#v", selection)
	}
}

func TestCompactionHistoryCopyPrefersSelectedText(t *testing.T) {
	m := installedCompactionHistoryModel(t, []message.Message{{Role: message.RoleUser, Content: "alpha bravo charlie"}})
	t.Cleanup(func() { _ = m.Close() })
	oldWrite := clipboardWriteAll
	var copied string
	clipboardWriteAll = func(text string) error {
		copied = text
		return nil
	}
	t.Cleanup(func() { clipboardWriteAll = oldWrite })
	start := compactionHistoryTextPoint(t, m, 0, "bravo")
	end := start
	end.X += len("bravo") - 1
	m.handleCompactionHistoryMouse(tea.MouseClickMsg(start))
	m.handleCompactionHistoryMouse(tea.MouseMotionMsg(end))
	m.handleCompactionHistoryMouse(tea.MouseReleaseMsg(end))
	for _, key := range []tea.KeyMsg{
		tea.KeyPressMsg(tea.Key{Code: 'y', Text: "y"}),
		tea.KeyPressMsg(tea.Key{Code: 'c', Mod: tea.ModSuper}),
	} {
		cmd := m.handleCompactionHistoryKey(key)
		if cmd == nil {
			t.Fatal("copy did not return a clipboard command")
		}
		sequence := reflect.ValueOf(cmd())
		if sequence.Kind() != reflect.Slice || sequence.Len() != 2 {
			t.Fatalf("clipboard command = %v, want a two-command sequence", sequence.Kind())
		}
		result := sequence.Index(1).Call(nil)[0].Interface().(clipboardWriteResultMsg)
		if result.err != nil || copied != "bravo" {
			t.Fatalf("copied = %q, error = %v", copied, result.err)
		}
	}
}

func TestCompactionHistoryMultiClickAndNavigationKeepLiveSelection(t *testing.T) {
	m := installedCompactionHistoryModel(t, []message.Message{
		{Role: message.RoleUser, Content: "alpha bravo charlie"},
		{Role: message.RoleAssistant, Content: "another card"},
	})
	t.Cleanup(func() { _ = m.Close() })
	m.mouseSelection = viewportSelection{active: true, rangeValue: SelectionRange{StartBlockID: 8, EndBlockID: 9}}
	liveSelection := m.mouseSelection
	point := compactionHistoryTextPoint(t, m, 0, "bravo")
	for click := 1; click <= 3; click++ {
		m.handleCompactionHistoryMouse(tea.MouseClickMsg(point))
		m.handleCompactionHistoryMouse(tea.MouseReleaseMsg(point))
		if click >= 2 {
			selection := m.compactionHistory.selection.rangePtr()
			want := "bravo"
			if click == 3 {
				want = "alpha bravo charlie"
			}
			if selection == nil || m.compactionHistory.viewport.ExtractSelectionText(*selection) != want {
				t.Fatalf("click %d selection = %#v, want %q", click, selection, want)
			}
		}
	}
	h := &m.compactionHistory
	if !h.viewport.GetFocusedBlock(0).Focused {
		t.Fatal("clicking a card did not focus it")
	}
	m.handleCompactionHistoryKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyHome}))
	if h.focusedBlockID != -1 || h.viewport.GetFocusedBlock(0).Focused {
		t.Fatal("Home left stale focus on a history card")
	}
	m.closeCompactionHistory()
	if m.mouseSelection != liveSelection {
		t.Fatal("history selection modified the live selection")
	}
}

func TestCompactionHistoryNavigationFindsSameCardType(t *testing.T) {
	m := installedCompactionHistoryModel(t, []message.Message{
		{Role: message.RoleUser, Content: "first user card"},
		{Role: message.RoleAssistant, Content: "assistant card"},
		{Role: message.RoleUser, Content: "second user card"},
	})
	t.Cleanup(func() { _ = m.Close() })
	m.setCompactionHistoryFocus(0)
	m.handleCompactionHistoryKey(tea.KeyPressMsg(tea.Key{Code: ']', Text: "]"}))
	h := &m.compactionHistory
	if h.focusedBlockID != 2 || !h.viewport.GetFocusedBlock(2).Focused || h.viewport.GetFocusedBlock(0).Focused {
		t.Fatal("] did not focus the next user card")
	}
	m.handleCompactionHistoryKey(tea.KeyPressMsg(tea.Key{Code: '[', Text: "["}))
	if h.focusedBlockID != 0 || !h.viewport.GetFocusedBlock(0).Focused || h.viewport.GetFocusedBlock(2).Focused {
		t.Fatal("[ did not return focus to the previous user card")
	}
}

func pressCompactionHistoryKey(m *Model, key string) {
	m.handleCompactionHistoryKey(tea.KeyPressMsg(tea.Key{Code: rune(key[0]), Text: key}))
}

func installedCompactionHistoryBlocksModel(t *testing.T, blocks []*Block) *Model {
	t.Helper()
	m := installedCompactionHistoryModel(t, nil)
	t.Cleanup(func() { _ = m.Close() })
	m.compactionHistory.viewport.ReplaceBlocks(blocks)
	return m
}

func TestCompactionHistoryStructuralJumps(t *testing.T) {
	m := installedCompactionHistoryBlocksModel(t, []*Block{
		{ID: 0, Type: BlockUser, Content: "first user", MsgIndex: 0},
		{ID: 1, Type: BlockAssistant, Content: "first assistant", MsgIndex: 1},
		{ID: 2, Type: BlockUser, Content: "!echo local", UserLocalShell: true, MsgIndex: -1},
		{ID: 3, Type: BlockAssistant, Content: "second assistant", MsgIndex: 2},
		{ID: 4, Type: BlockUser, Content: "second user", MsgIndex: 3},
	})
	m.setCompactionHistoryFocus(0)

	pressCompactionHistoryKey(m, "}")
	if got := m.compactionHistory.focusedBlockID; got != 4 {
		t.Fatalf("} landed on %d, want 4 (skipping the local !shell card)", got)
	}
	pressCompactionHistoryKey(m, "{")
	if got := m.compactionHistory.focusedBlockID; got != 0 {
		t.Fatalf("{ landed on %d, want 0", got)
	}

	pressCompactionHistoryKey(m, ")")
	if got := m.compactionHistory.focusedBlockID; got != 1 {
		t.Fatalf(") landed on %d, want 1", got)
	}
	pressCompactionHistoryKey(m, ")")
	if got := m.compactionHistory.focusedBlockID; got != 3 {
		t.Fatalf(") landed on %d, want 3", got)
	}
	pressCompactionHistoryKey(m, ")")
	if got := m.compactionHistory.focusedBlockID; got != 3 {
		t.Fatalf(") past the last assistant moved focus to %d", got)
	}
	pressCompactionHistoryKey(m, "(")
	if got := m.compactionHistory.focusedBlockID; got != 1 {
		t.Fatalf("( landed on %d, want 1", got)
	}

	pressCompactionHistoryKey(m, "]")
	if got := m.compactionHistory.focusedBlockID; got != 3 {
		t.Fatalf("] landed on %d, want 3 (next assistant card)", got)
	}
	pressCompactionHistoryKey(m, "[")
	if got := m.compactionHistory.focusedBlockID; got != 1 {
		t.Fatalf("[ landed on %d, want 1 (previous assistant card)", got)
	}
}

func TestCompactionHistoryCountedNavigation(t *testing.T) {
	m := installedCompactionHistoryBlocksModel(t, []*Block{
		{ID: 0, Type: BlockUser, Content: "user 0", MsgIndex: 0},
		{ID: 1, Type: BlockAssistant, Content: "assistant 0", MsgIndex: 1},
		{ID: 2, Type: BlockUser, Content: "user 1", MsgIndex: 2},
		{ID: 3, Type: BlockAssistant, Content: "assistant 1", MsgIndex: 3},
		{ID: 4, Type: BlockUser, Content: "user 2", MsgIndex: 4},
		{ID: 5, Type: BlockAssistant, Content: "assistant 2", MsgIndex: 5},
	})
	m.setCompactionHistoryFocus(0)

	for _, key := range []string{"2", "}"} {
		pressCompactionHistoryKey(m, key)
	}
	if got := m.compactionHistory.focusedBlockID; got != 4 {
		t.Fatalf("2} landed on %d, want 4", got)
	}
	for _, key := range []string{"2", "{"} {
		pressCompactionHistoryKey(m, key)
	}
	if got := m.compactionHistory.focusedBlockID; got != 0 {
		t.Fatalf("2{ landed on %d, want 0", got)
	}
	for _, key := range []string{"3", ")"} {
		pressCompactionHistoryKey(m, key)
	}
	if got := m.compactionHistory.focusedBlockID; got != 5 {
		t.Fatalf("3) landed on %d, want 5", got)
	}
	for _, key := range []string{"2", "("} {
		pressCompactionHistoryKey(m, key)
	}
	if got := m.compactionHistory.focusedBlockID; got != 1 {
		t.Fatalf("2( landed on %d, want 1", got)
	}
	for _, key := range []string{"2", "j"} {
		pressCompactionHistoryKey(m, key)
	}
	if got := m.compactionHistory.focusedBlockID; got != 3 {
		t.Fatalf("2j landed on %d, want 3", got)
	}
	for _, key := range []string{"2", "k"} {
		pressCompactionHistoryKey(m, key)
	}
	if got := m.compactionHistory.focusedBlockID; got != 1 {
		t.Fatalf("2k landed on %d, want 1", got)
	}
	pressCompactionHistoryKey(m, "}")
	if got := m.compactionHistory.focusedBlockID; got != 2 {
		t.Fatalf("count leaked into the next jump: landed on %d, want 2", got)
	}
}

func TestCompactionHistoryNavigationRespectsKeyMap(t *testing.T) {
	m := installedCompactionHistoryBlocksModel(t, []*Block{
		{ID: 0, Type: BlockUser, Content: "first user", MsgIndex: 0},
		{ID: 1, Type: BlockAssistant, Content: "assistant", MsgIndex: 1},
		{ID: 2, Type: BlockUser, Content: "second user", MsgIndex: 2},
	})
	m.keyMap = KeyMapFromConfig(map[string][]string{
		"next_user_block":      {"U"},
		"next_assistant_block": {"A"},
		"prev_same_type_block": {},
	})
	m.setCompactionHistoryFocus(0)

	pressCompactionHistoryKey(m, "}")
	if got := m.compactionHistory.focusedBlockID; got != 0 {
		t.Fatalf("default next_user_block key still fired in history: %d", got)
	}
	pressCompactionHistoryKey(m, "U")
	if got := m.compactionHistory.focusedBlockID; got != 2 {
		t.Fatalf("custom next_user_block key did not fire in history: %d", got)
	}
	pressCompactionHistoryKey(m, "[")
	if got := m.compactionHistory.focusedBlockID; got != 2 {
		t.Fatalf("disabled prev_same_type_block key still fired in history: %d", got)
	}
	m.setCompactionHistoryFocus(0)
	pressCompactionHistoryKey(m, "A")
	if got := m.compactionHistory.focusedBlockID; got != 1 {
		t.Fatalf("custom next_assistant_block key did not fire in history: %d", got)
	}
}

// TestCompactionHistoryKeyMapOutranksBrowserKeys guards the precedence: a
// navigation binding on one of the browser's own keys navigates, and the
// browser keys it does not claim keep working.
func TestCompactionHistoryKeyMapOutranksBrowserKeys(t *testing.T) {
	m := installedCompactionHistoryBlocksModel(t, []*Block{
		{ID: 0, Type: BlockUser, Content: "first user", MsgIndex: 0},
		{ID: 1, Type: BlockAssistant, Content: "first assistant", MsgIndex: 1},
		{ID: 2, Type: BlockUser, Content: "second user", MsgIndex: 2},
		{ID: 3, Type: BlockAssistant, Content: "second assistant", MsgIndex: 3},
	})
	m.keyMap = KeyMapFromConfig(map[string][]string{
		"next_user_block":      {"l"},
		"prev_user_block":      {"h"},
		"next_assistant_block": {"q"},
		"prev_assistant_block": {"y"},
	})
	m.input.SetValue("unfinished draft")
	liveOffset := m.viewport.offset
	h := &m.compactionHistory
	current := h.current
	m.setCompactionHistoryFocus(0)

	for _, step := range []struct {
		key  string
		want int
	}{
		{key: "l", want: 2},
		{key: "h", want: 0},
		{key: "q", want: 1},
		{key: "q", want: 3},
		{key: "y", want: 1},
	} {
		pressCompactionHistoryKey(m, step.key)
		if !h.active || h.current != current {
			t.Fatalf("%s left the snapshot: active=%v current=%d, want %d", step.key, h.active, h.current, current)
		}
		if got := h.focusedBlockID; got != step.want {
			t.Fatalf("%s landed on %d, want %d", step.key, got, step.want)
		}
	}
	if got := m.input.Value(); got != "unfinished draft" || m.viewport.offset != liveOffset {
		t.Fatalf("history keys changed the live session: draft=%q offset=%d, want offset %d", got, m.viewport.offset, liveOffset)
	}

	m.handleCompactionHistoryKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyRight}))
	if h.active {
		t.Fatal("right past the newest snapshot must still return to the live session")
	}
}

// TestCompactionHistoryUnfocusedJumpsStartAtViewportCard guards the live-view
// anchor: with nothing focused, structural jumps start from the card at the
// viewport offset and skip it, instead of scanning from the transcript top.
func TestCompactionHistoryUnfocusedJumpsStartAtViewportCard(t *testing.T) {
	for _, tc := range []struct {
		key  string
		want int
	}{
		{key: "]", want: 4},
		{key: "[", want: 0},
		{key: "}", want: 4},
		{key: "{", want: 0},
		{key: ")", want: 3},
		{key: "(", want: 1},
	} {
		t.Run(tc.key, func(t *testing.T) {
			m := installedCompactionHistoryBlocksModel(t, []*Block{
				{ID: 0, Type: BlockUser, Content: "user 0", MsgIndex: 0},
				{ID: 1, Type: BlockAssistant, Content: "assistant 0", MsgIndex: 1},
				{ID: 2, Type: BlockUser, Content: "user 1", MsgIndex: 2},
				{ID: 3, Type: BlockAssistant, Content: "assistant 1", MsgIndex: 3},
				{ID: 4, Type: BlockUser, Content: "user 2", MsgIndex: 4},
			})
			h := &m.compactionHistory
			m.renderCompactionHistory(m.compactionHistoryArea())
			offset, ok := h.viewport.LineOffsetForBlockID(2)
			if !ok {
				t.Fatal("block 2 is not installed")
			}
			h.viewport.offset = offset
			m.setCompactionHistoryFocus(-1)
			if got := h.viewport.GetBlockAtOffset(); got == nil || got.ID != 2 {
				t.Fatalf("viewport offset card = %+v, want block 2", got)
			}

			pressCompactionHistoryKey(m, tc.key)
			if got := h.focusedBlockID; got != tc.want {
				t.Fatalf("%s from the viewport card landed on %d, want %d", tc.key, got, tc.want)
			}
		})
	}
}
