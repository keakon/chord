package composer

import (
	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/message"
)

func (i *Input) DisplayValue() string {
	return i.Value()
}

func (i *Input) HasInlinePastes() bool {
	return len(i.inlinePastes) > 0
}

func (i *Input) InlinePasteRawContents() []string {
	if len(i.inlinePastes) == 0 {
		return nil
	}
	out := make([]string, 0, len(i.inlinePastes))
	for _, paste := range i.inlinePastes {
		out = append(out, paste.RawContent)
	}
	return out
}

func (i *Input) ContentParts() []message.ContentPart {
	return contentPartsWithInlinePastes(i.DisplayValue(), i.inlinePastes)
}

func (i *Input) inlinePastesValid() bool {
	return i.inlinePastesValidFor(i.DisplayValue())
}

// inlinePastesValidFor checks the stored ranges against display. Update passes
// the post-edit textarea value because the memoized Value is not refreshed
// until the interaction version advances at the end of the edit.
func (i *Input) inlinePastesValidFor(display string) bool {
	if len(i.inlinePastes) == 0 {
		return true
	}
	runes := []rune(display)
	prevEnd := 0
	for _, paste := range i.inlinePastes {
		if paste.Start < prevEnd || paste.End < paste.Start || paste.End > len(runes) {
			return false
		}
		if string(runes[paste.Start:paste.End]) != paste.DisplayText {
			return false
		}
		prevEnd = paste.End
	}
	return true
}

func (i *Input) rebuildDisplay(display string, cursor int) {
	i.interactionVersion++
	i.textarea.SetValue(display)
	row, col := rowColFromRuneOffset(display, cursor)

	i.SetCursorPosition(row, col)
}

func (i *Input) RemoveInlinePasteAtCursor() (Token, bool) {
	if len(i.inlinePastes) == 0 {
		return Token{}, false
	}
	cursor := RuneOffsetFromRowCol(i.DisplayValue(), i.Line(), i.Column())
	idx := -1
	for j, paste := range i.inlinePastes {
		if cursor > paste.Start && cursor <= paste.End {
			idx = j
			break
		}
	}
	if idx < 0 {
		return Token{}, false
	}
	return i.removeInlinePaste(idx), true
}

func (i *Input) RemoveInlinePasteForwardAtCursor() (Token, bool) {
	if len(i.inlinePastes) == 0 {
		return Token{}, false
	}
	cursor := RuneOffsetFromRowCol(i.DisplayValue(), i.Line(), i.Column())
	idx := -1
	for j, paste := range i.inlinePastes {
		if cursor >= paste.Start && cursor < paste.End {
			idx = j
			break
		}
	}
	if idx < 0 {
		return Token{}, false
	}
	return i.removeInlinePaste(idx), true
}

func (i *Input) removeInlinePaste(idx int) Token {
	if idx < 0 || idx >= len(i.inlinePastes) {
		return Token{}
	}
	paste := i.inlinePastes[idx]
	runes := []rune(i.DisplayValue())
	runes = append(runes[:paste.Start], runes[paste.End:]...)
	delta := paste.End - paste.Start
	for j := idx + 1; j < len(i.inlinePastes); j++ {
		i.inlinePastes[j].Start -= delta
		i.inlinePastes[j].End -= delta
	}
	i.inlinePastes = append(i.inlinePastes[:idx], i.inlinePastes[idx+1:]...)
	i.rebuildDisplay(string(runes), paste.Start)
	i.ClearSelection()
	return paste
}

func (i *Input) ProtectInlinePastesOnKey(msg tea.KeyMsg) bool {
	if len(i.inlinePastes) == 0 {
		return false
	}
	cursor := RuneOffsetFromRowCol(i.DisplayValue(), i.Line(), i.Column())
	s := msg.String()
	for _, paste := range i.inlinePastes {
		switch s {
		case "left", "ctrl+b":
			if cursor == paste.End {
				i.rebuildDisplay(i.DisplayValue(), paste.Start)
				return true
			}
		case "right", "ctrl+f":
			if cursor == paste.Start {
				i.rebuildDisplay(i.DisplayValue(), paste.End)
				return true
			}
		case "home", "ctrl+a":
			if cursor > paste.Start && cursor < paste.End {
				i.rebuildDisplay(i.DisplayValue(), paste.Start)
				return true
			}
		case "end", "ctrl+e":
			if cursor > paste.Start && cursor < paste.End {
				i.rebuildDisplay(i.DisplayValue(), paste.End)
				return true
			}
		default:
			if msg.Key().Text != "" {
				if cursor > paste.Start && cursor < paste.End {
					i.rebuildDisplay(i.DisplayValue(), paste.Start)
					return true
				}
			}
		}
	}
	return false
}

func (i *Input) insertInlinePaste(paste *Token) bool {
	if paste == nil {
		return false
	}
	i.ensureCursorOutsideInlinePastes()
	display := i.DisplayValue()
	cursor := RuneOffsetFromRowCol(display, i.Line(), i.Column())
	displayRunes := []rune(display)
	insertRunes := []rune(paste.DisplayText)
	newRunes := make([]rune, 0, len(displayRunes)+len(insertRunes))
	newRunes = append(newRunes, displayRunes[:cursor]...)
	newRunes = append(newRunes, insertRunes...)
	newRunes = append(newRunes, displayRunes[cursor:]...)
	for j := range i.inlinePastes {
		if i.inlinePastes[j].Start >= cursor {
			i.inlinePastes[j].Start += len(insertRunes)
			i.inlinePastes[j].End += len(insertRunes)
		}
	}
	paste.Start = cursor
	paste.End = cursor + len(insertRunes)
	insertAt := len(i.inlinePastes)
	for j, existing := range i.inlinePastes {
		if cursor < existing.Start {
			insertAt = j
			break
		}
	}
	i.inlinePastes = append(i.inlinePastes, Token{})
	copy(i.inlinePastes[insertAt+1:], i.inlinePastes[insertAt:])
	i.inlinePastes[insertAt] = *paste
	i.rebuildDisplay(string(newRunes), paste.End)
	i.ClearSelection()
	return true
}

func (i *Input) InsertLargePaste(content string) bool {
	paste := newInlineLargePaste(content, i.nextPasteSeq+1)
	if paste == nil {
		return false
	}
	i.nextPasteSeq++
	return i.insertInlinePaste(paste)
}

func (i *Input) InsertImagePlaceholder(index int) bool {
	return i.insertInlinePaste(newInlineImagePlaceholder(index, ""))
}

func (i *Input) InsertImagePlaceholderWithDisplay(index int, displayText string) bool {
	return i.insertInlinePaste(newInlineImagePlaceholder(index, displayText))
}

func (i *Input) InsertStringPreserveInlinePastes(s string) bool {
	if len(i.inlinePastes) == 0 {
		i.InsertString(s)
		return true
	}
	cursor := RuneOffsetFromRowCol(i.DisplayValue(), i.Line(), i.Column())
	return i.ReplaceRuneRangePreserveInlinePastes(cursor, cursor, s)
}

func (i *Input) RemoveInlineImagePlaceholderByRaw(raw string) bool {
	if raw == "" || len(i.inlinePastes) == 0 {
		return false
	}
	for idx, paste := range i.inlinePastes {
		if paste.Kind == TokenImage && paste.RawContent == raw {
			i.removeInlinePaste(idx)
			return true
		}
	}
	return false
}

func (i *Input) ReindexInlineImagePlaceholdersAfterRemoval(removedIndex int) {
	if removedIndex < 1 || len(i.inlinePastes) == 0 {
		return
	}
	for idx := range i.inlinePastes {
		if i.inlinePastes[idx].Kind != TokenImage {
			continue
		}
		imageIndex, ok := message.InlineImagePlaceholderIndex(i.inlinePastes[idx].RawContent)
		if !ok || imageIndex <= removedIndex {
			continue
		}
		i.inlinePastes[idx].RawContent = ImagePlaceholder(imageIndex - 1)
	}
}

func (i *Input) ReindexInlineImagePlaceholders(mapping map[int]int) {
	if len(mapping) == 0 || len(i.inlinePastes) == 0 {
		return
	}
	for idx := range i.inlinePastes {
		if i.inlinePastes[idx].Kind != TokenImage {
			continue
		}
		imageIndex, ok := message.InlineImagePlaceholderIndex(i.inlinePastes[idx].RawContent)
		if !ok {
			continue
		}
		newIndex, ok := mapping[imageIndex]
		if !ok {
			continue
		}
		i.inlinePastes[idx].RawContent = ImagePlaceholder(newIndex)
	}
}

func (i *Input) SetDisplayValueAndPastes(display string, pastes []Token, nextSeq int) {
	i.SetValue(display)
	i.inlinePastes = copyInlineLargePastes(pastes)
	if nextSeq < 0 {
		nextSeq = 0
	}
	i.nextPasteSeq = nextSeq
}

func (i *Input) ensureCursorOutsideInlinePastes() {
	if len(i.inlinePastes) == 0 {
		return
	}
	cursor := RuneOffsetFromRowCol(i.DisplayValue(), i.Line(), i.Column())
	for _, paste := range i.inlinePastes {
		if cursor > paste.Start && cursor < paste.End {
			i.rebuildDisplay(i.DisplayValue(), paste.End)
			return
		}
	}
}

func (i *Input) InlinePastes() []Token {
	return copyInlineLargePastes(i.inlinePastes)
}

func (i *Input) NextPasteSeq() int {
	return i.nextPasteSeq
}
