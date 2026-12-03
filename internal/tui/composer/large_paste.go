package composer

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/keakon/chord/internal/message"
)

const largePasteInlineMaxLines = 10

type TokenKind string

const (
	TokenPaste TokenKind = "large_paste"
	TokenImage TokenKind = "image"
)

type Token struct {
	Seq         int
	Kind        TokenKind
	RawContent  string
	DisplayText string
	Start       int // rune index, inclusive
	End         int // rune index, exclusive
}

func TextLineCount(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

func FormatPasteLabel(seq, lines int) string {
	if seq < 1 {
		seq = 1
	}
	if lines < 1 {
		lines = 1
	}
	return fmt.Sprintf("[Pasted text #%d +%d lines]", seq, lines)
}

func newInlineLargePaste(content string, seq int) *Token {
	lines := TextLineCount(content)
	if lines <= largePasteInlineMaxLines {
		return nil
	}
	return &Token{Seq: seq, Kind: TokenPaste, RawContent: content, DisplayText: FormatPasteLabel(seq, lines)}
}

func newInlineImagePlaceholder(index int, displayText string) *Token {
	if index < 1 {
		index = 1
	}
	displayText = strings.TrimSpace(displayText)
	if displayText == "" {
		displayText = InlineImagePlaceholderDisplay
	}
	return &Token{Kind: TokenImage, RawContent: ImagePlaceholder(index), DisplayText: displayText}
}

func binaryPartReferenceText(part message.ContentPart, ordinal int) string {
	name := strings.TrimSpace(part.FileName)
	if name == "" {
		base := filepath.Base(strings.TrimSpace(part.ImagePath))
		if base != "" && base != "." && base != string(filepath.Separator) {
			name = base
		}
	}
	if name == "" {
		switch part.Type {
		case message.ContentPartPDF:
			name = fmt.Sprintf("document%d%s", max(1, ordinal), AttachmentExtForMimeType(part.MimeType))
		default:
			name = ImagePartDisplayName(part.FileName, part.ImagePath, part.MimeType, max(1, ordinal))
		}
	}
	return "[" + name + "]"
}

func copyInlineLargePastes(src []Token) []Token {
	if len(src) == 0 {
		return nil
	}
	out := make([]Token, len(src))
	copy(out, src)
	return out
}

func inlineTokenMarker(kind TokenKind) string {
	switch kind {
	case TokenImage:
		return message.InlineImageTokenMarker
	default:
		return ""
	}
}

func inlineTokenKindFromContentPart(part message.ContentPart) TokenKind {
	switch {
	case part.InlineToken == message.InlineImageTokenMarker:
		return TokenImage
	case part.DisplayText == InlineImagePlaceholderDisplay:
		if _, ok := message.InlineImagePlaceholderIndex(part.Text); ok {
			return TokenImage
		}
	}
	return ""
}

func DisplayTextFromParts(parts []message.ContentPart, fallback string) string {
	text, _ := DisplayTextAndInlinePastes(parts, fallback)
	return text
}

// DisplayTextAndInlinePastes rebuilds composer display text and inline token
// metadata from submitted message parts. A structural [imageN] label is
// consumed together with the image part immediately after it, so the pair is
// represented by exactly one composer image token; literal text that happens to
// look like a reference label is left untouched.
func DisplayTextAndInlinePastes(parts []message.ContentPart, fallback string) (string, []Token) {
	if len(parts) == 0 {
		return fallback, nil
	}
	var (
		b            strings.Builder
		out          []Token
		offset       int
		nextSeq      = 1
		imageOrdinal int
		pdfOrdinal   int
	)
	appendText := func(text string) {
		b.WriteString(text)
		offset += len([]rune(text))
	}
	appendImage := func(part message.ContentPart) {
		imageOrdinal++
		display := binaryPartReferenceText(part, imageOrdinal)
		token := newInlineImagePlaceholder(imageOrdinal, display)
		token.Start = offset
		token.End = offset + len([]rune(display))
		out = append(out, *token)
		appendText(display)
	}
	for i := 0; i < len(parts); i++ {
		part := parts[i]
		if part.IsImageReferenceLabel() {
			if i+1 < len(parts) && parts[i+1].Type == message.ContentPartImage {
				appendImage(parts[i+1])
				i++
				continue
			}
			appendText(part.Text)
			continue
		}
		switch {
		case part.Type == message.ContentPartImage:
			appendImage(part)
		case part.Type == message.ContentPartPDF:
			pdfOrdinal++
			appendText(binaryPartReferenceText(part, pdfOrdinal))
		case part.Type != message.ContentPartText || message.IsFileRefContent(part.Text):
			continue
		case inlineTokenKindFromContentPart(part) == TokenImage:
			display := part.DisplayText
			if display == "" || display == InlineImagePlaceholderDisplay {
				display = part.Text
			}
			raw := part.Text
			if _, ok := message.InlineImagePlaceholderIndex(raw); !ok {
				raw = ImagePlaceholder(imageOrdinal + 1)
			}
			imageOrdinal++
			token := Token{Kind: TokenImage, RawContent: raw, DisplayText: display}
			token.Start = offset
			token.End = offset + len([]rune(display))
			out = append(out, token)
			appendText(display)
		case part.DisplayText == "":
			appendText(part.Text)
		default:
			token := Token{Seq: nextSeq, Kind: TokenPaste, RawContent: part.Text, DisplayText: part.DisplayText}
			token.Start = offset
			token.End = offset + len([]rune(token.DisplayText))
			out = append(out, token)
			appendText(token.DisplayText)
			nextSeq++
		}
	}
	text := b.String()
	if text == "" {
		text = fallback
	}
	return text, out
}

func contentPartsWithInlinePastes(display string, pastes []Token) []message.ContentPart {
	if display == "" && len(pastes) == 0 {
		return nil
	}
	if len(pastes) == 0 {
		return []message.ContentPart{{Type: message.ContentPartText, Text: display}}
	}
	runes := []rune(display)
	var parts []message.ContentPart
	cursor := 0
	for _, paste := range pastes {
		if paste.Start > cursor {
			segment := string(runes[cursor:paste.Start])
			if segment != "" {
				parts = append(parts, message.ContentPart{Type: message.ContentPartText, Text: segment})
			}
		}
		parts = append(parts, message.ContentPart{Type: message.ContentPartText, Text: paste.RawContent, DisplayText: paste.DisplayText, InlineToken: inlineTokenMarker(paste.Kind)})
		cursor = paste.End
	}
	if cursor < len(runes) {
		segment := string(runes[cursor:])
		if segment != "" {
			parts = append(parts, message.ContentPart{Type: message.ContentPartText, Text: segment})
		}
	}
	if len(parts) == 0 {
		return nil
	}
	return parts
}
