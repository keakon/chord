package tui

import (
	"os"
	"path/filepath"
	"testing"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tui/composer"
)

func writeImageFixture(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, makeTestPNG(t), 0o644); err != nil {
		t.Fatalf("write image fixture: %v", err)
	}
	return path
}

func imageReferenceParts(parts []message.ContentPart) (labels []string, images []string) {
	for _, part := range parts {
		switch part.Type {
		case message.ContentPartText:
			if part.InlineToken == message.InlineImageTokenMarker && part.DisplayText == "" {
				labels = append(labels, part.Text)
			}
		case message.ContentPartImage:
			images = append(images, part.FileName)
		}
	}
	return labels, images
}

func TestSubmitManualAtImagesAddNumberedReferences(t *testing.T) {
	wd := t.TempDir()
	writeImageFixture(t, wd, "one.png")
	writeImageFixture(t, wd, "two.png")
	backend := &sessionControlAgent{}
	m := NewModel(backend)
	m.workingDir = wd
	m.mode = ModeInsert
	m.input.SetValue("describe @one.png and @two.png")

	_ = m.handleInsertKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))

	if got := len(backend.submittedInputs); got != 1 {
		t.Fatalf("SubmitUserInput() calls = %d, want 1", got)
	}
	parts := backend.submittedInputs[0].Parts
	labels, images := imageReferenceParts(parts)
	if len(labels) != 2 || labels[0] != composer.ImagePlaceholder(1) || labels[1] != composer.ImagePlaceholder(2) {
		t.Fatalf("image labels = %#v, want [%s] then [%s]", labels, composer.ImagePlaceholder(1), composer.ImagePlaceholder(2))
	}
	if len(images) != 2 || images[0] != "one.png" || images[1] != "two.png" {
		t.Fatalf("image parts = %#v, want one.png then two.png", images)
	}
	if len(parts) != 5 || parts[0].Type != message.ContentPartText || parts[0].Text != "describe @one.png and @two.png" {
		t.Fatalf("parts = %#v, want prompt text followed by the numbered image references", parts)
	}
}

func TestSubmitPastedImageAndManualAtImageNumbersInAuthoredOrder(t *testing.T) {
	wd := t.TempDir()
	writeImageFixture(t, wd, "shot.png")
	backend := &sessionControlAgent{}
	m := NewModel(backend)
	m.workingDir = wd
	m.mode = ModeInsert
	m.input.SetValue("compare ")
	if !m.input.InsertImagePlaceholderWithDisplay(1, "[pasted.png]") {
		t.Fatal("InsertImagePlaceholderWithDisplay() = false, want true")
	}
	m.input.InsertStringPreserveInlinePastes(" with @shot.png")
	m.attachments = []Attachment{{
		FileName:               "pasted.png",
		MimeType:               "image/png",
		Data:                   makeTestPNG(t),
		InlineImagePlaceholder: true,
	}}

	_ = m.handleInsertKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))

	if got := len(backend.submittedInputs); got != 1 {
		t.Fatalf("SubmitUserInput() calls = %d, want 1", got)
	}
	parts := backend.submittedInputs[0].Parts
	labels, images := imageReferenceParts(parts)
	if len(labels) != 2 || labels[0] != composer.ImagePlaceholder(1) || labels[1] != composer.ImagePlaceholder(2) {
		t.Fatalf("image labels = %#v, want [%s] then [%s]", labels, composer.ImagePlaceholder(1), composer.ImagePlaceholder(2))
	}
	if len(images) != 2 || images[0] != "pasted.png" || images[1] != "shot.png" {
		t.Fatalf("image parts = %#v, want pasted.png then shot.png", images)
	}
	if len(parts) != 6 {
		t.Fatalf("parts = %#v, want text, label, image, text, label, image", parts)
	}
}

func TestSubmitWithoutAttachmentsKeepsInlineImageTokenMetadata(t *testing.T) {
	backend := &sessionControlAgent{}
	m := NewModel(backend)
	m.mode = ModeInsert
	m.input.SetValue("look ")
	if !m.input.InsertImagePlaceholderWithDisplay(1, "[missing.png]") {
		t.Fatal("InsertImagePlaceholderWithDisplay() = false, want true")
	}

	_ = m.handleInsertKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))

	if got := len(backend.submittedInputs); got != 1 {
		t.Fatalf("SubmitUserInput() calls = %d, want 1", got)
	}
	parts := backend.submittedInputs[0].Parts
	if len(parts) != 2 {
		t.Fatalf("parts = %#v, want typed text and the image token", parts)
	}
	token := parts[1]
	if token.Type != message.ContentPartText || token.Text != composer.ImagePlaceholder(1) ||
		token.DisplayText != "[missing.png]" || token.InlineToken != message.InlineImageTokenMarker {
		t.Fatalf("image token = %#v, want raw [image1] with its display metadata kept", token)
	}
}

func TestSubmitManualAtImageKeepsPasteDisplayMetadata(t *testing.T) {
	wd := t.TempDir()
	writeImageFixture(t, wd, "shot.png")
	backend := &sessionControlAgent{}
	m := NewModel(backend)
	m.workingDir = wd
	m.mode = ModeInsert
	raw := "line 1\nline 2\nline 3\nline 4\nline 5\nline 6\nline 7\nline 8\nline 9\nline 10\nline 11"
	if !m.input.InsertLargePaste(raw) {
		t.Fatal("InsertLargePaste() = false, want true")
	}
	m.input.InsertStringPreserveInlinePastes(" @shot.png")

	_ = m.handleInsertKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))

	if got := len(backend.submittedInputs); got != 1 {
		t.Fatalf("SubmitUserInput() calls = %d, want 1", got)
	}
	parts := backend.submittedInputs[0].Parts
	if len(parts) != 4 {
		t.Fatalf("parts = %#v, want paste, typed text, label, image", parts)
	}
	var pastePart *message.ContentPart
	for i := range parts {
		if parts[i].Type == message.ContentPartText && parts[i].DisplayText != "" {
			pastePart = &parts[i]
		}
	}
	if pastePart == nil {
		t.Fatalf("parts = %#v, want the large paste part to keep its DisplayText", parts)
	}
	if pastePart.Text != raw {
		t.Fatalf("paste raw text = %q, want %q", pastePart.Text, raw)
	}
	if labels, images := imageReferenceParts(parts); len(labels) != 1 || len(images) != 1 || images[0] != "shot.png" {
		t.Fatalf("labels = %#v, images = %#v, want one numbered shot.png", labels, images)
	}
}
