package composer

import (
	"strings"
	"testing"

	"github.com/keakon/chord/internal/message"
)

func imageReferencePart(index int) message.ContentPart {
	return message.ContentPart{Type: message.ContentPartText, Text: ImagePlaceholder(index), InlineToken: message.InlineImageTokenMarker}
}

func TestDisplayTextAndInlinePastesPairsImageReferenceLabels(t *testing.T) {
	parts := []message.ContentPart{
		{Type: message.ContentPartText, Text: "first "},
		imageReferencePart(1),
		{Type: message.ContentPartImage, MimeType: "image/png", Data: []byte("one"), FileName: "one.png"},
		{Type: message.ContentPartText, Text: " then "},
		imageReferencePart(2),
		{Type: message.ContentPartImage, MimeType: "image/png", Data: []byte("two"), FileName: "two.png"},
	}

	text, tokens := DisplayTextAndInlinePastes(parts, "")
	if text != "first [one.png] then [two.png]" {
		t.Fatalf("display text = %q, want each image reference rendered once", text)
	}
	if len(tokens) != 2 {
		t.Fatalf("inline tokens = %#v, want one image token per labelled image", tokens)
	}
	if tokens[0].Kind != TokenImage || tokens[0].RawContent != "[image1]" || tokens[0].DisplayText != "[one.png]" {
		t.Fatalf("first token = %#v, want [image1] rendered as [one.png]", tokens[0])
	}
	if tokens[1].Kind != TokenImage || tokens[1].RawContent != "[image2]" || tokens[1].DisplayText != "[two.png]" {
		t.Fatalf("second token = %#v, want [image2] rendered as [two.png]", tokens[1])
	}
	if got := text[tokens[0].Start:tokens[0].End]; got != tokens[0].DisplayText {
		t.Fatalf("first token range = %q, want %q", got, tokens[0].DisplayText)
	}
	if got := text[tokens[1].Start:tokens[1].End]; got != tokens[1].DisplayText {
		t.Fatalf("second token range = %q, want %q", got, tokens[1].DisplayText)
	}
}

func TestDisplayTextAndInlinePastesKeepsTypedImageReferenceText(t *testing.T) {
	parts := []message.ContentPart{
		{Type: message.ContentPartText, Text: "typed [image1] stays"},
		imageReferencePart(1),
		{Type: message.ContentPartImage, MimeType: "image/png", Data: []byte("one"), FileName: "one.png"},
	}

	text, tokens := DisplayTextAndInlinePastes(parts, "")
	if text != "typed [image1] stays[one.png]" {
		t.Fatalf("display text = %q, want typed text kept before the image token", text)
	}
	if got := strings.Count(text, "[image1]"); got != 1 {
		t.Fatalf("typed [image1] occurrences = %d, want the literal text kept once", got)
	}
	if len(tokens) != 1 || tokens[0].RawContent != "[image1]" || tokens[0].DisplayText != "[one.png]" {
		t.Fatalf("inline tokens = %#v, want only the structured image reference", tokens)
	}
}

func TestDisplayTextAndInlinePastesKeepsUnsubmittedImageToken(t *testing.T) {
	parts := []message.ContentPart{{
		Type:        message.ContentPartText,
		Text:        "[image2]",
		DisplayText: "[sample.png]",
		InlineToken: message.InlineImageTokenMarker,
	}}

	text, tokens := DisplayTextAndInlinePastes(parts, "")
	if text != "[sample.png]" {
		t.Fatalf("display text = %q, want the composer token display", text)
	}
	if len(tokens) != 1 || tokens[0].RawContent != "[image2]" || tokens[0].DisplayText != "[sample.png]" {
		t.Fatalf("inline tokens = %#v, want the unsubmitted image token preserved", tokens)
	}
}

func TestDisplayTextAndInlinePastesKeepsOrphanImageReferenceAsText(t *testing.T) {
	parts := []message.ContentPart{
		{Type: message.ContentPartText, Text: "note "},
		imageReferencePart(1),
	}

	text, tokens := DisplayTextAndInlinePastes(parts, "")
	if text != "note [image1]" {
		t.Fatalf("display text = %q, want the orphan label kept as literal text", text)
	}
	if len(tokens) != 0 {
		t.Fatalf("inline tokens = %#v, want no image token without an image part", tokens)
	}
}

func TestDisplayTextFromPartsUsesImageReferenceDisplay(t *testing.T) {
	parts := []message.ContentPart{
		{Type: message.ContentPartText, Text: "see "},
		imageReferencePart(1),
		{Type: message.ContentPartImage, MimeType: "image/png", Data: []byte("one"), FileName: "one.png"},
	}

	if got := DisplayTextFromParts(parts, ""); got != "see [one.png]" {
		t.Fatalf("DisplayTextFromParts() = %q, want the image display without the structural label", got)
	}
}
