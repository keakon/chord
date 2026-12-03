package tui

import (
	"os"
	"slices"
	"testing"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tui/composer"
)

func TestAttachmentContentPart_TypeFromMime(t *testing.T) {
	pdf := attachmentContentPart(Attachment{FileName: "a.pdf", MimeType: "application/pdf", Data: []byte("x")})
	if pdf.Type != "pdf" {
		t.Fatalf("pdf attachment part type = %q, want pdf", pdf.Type)
	}
	img := attachmentContentPart(Attachment{FileName: "a.png", MimeType: "image/png", Data: []byte("x")})
	if img.Type != "image" {
		t.Fatalf("image attachment part type = %q, want image", img.Type)
	}
}

func TestAttachmentsFromParts_IncludesPDF(t *testing.T) {
	parts := []message.ContentPart{
		{Type: "text", Text: "hi"},
		{Type: "image", MimeType: "image/png", Data: []byte("png"), FileName: "shot.png"},
		{Type: "pdf", MimeType: "application/pdf", Data: []byte("pdf"), FileName: "report.pdf"},
	}
	atts := attachmentsFromParts(parts)
	if len(atts) != 2 {
		t.Fatalf("attachmentsFromParts len = %d, want 2", len(atts))
	}
	if atts[1].MimeType != "application/pdf" || atts[1].FileName != "report.pdf" {
		t.Fatalf("pdf attachment = %#v", atts[1])
	}
}

func TestPDFNamesFromContentParts(t *testing.T) {
	parts := []message.ContentPart{
		{Type: "image", MimeType: "image/png", Data: []byte("png"), FileName: "shot.png"},
		{Type: "pdf", MimeType: "application/pdf", Data: []byte("pdf"), FileName: "report.pdf"},
		{Type: "pdf", MimeType: "application/pdf", Data: []byte("pdf2"), FileName: "spec.pdf"},
	}
	names := pdfNamesFromContentParts(parts)
	if len(names) != 2 {
		t.Fatalf("pdfNamesFromContentParts len = %d, want 2", len(names))
	}
	if names[0] != "report.pdf" || names[1] != "spec.pdf" {
		t.Fatalf("pdf names = %v", names)
	}
}

func TestInterleaveImageAttachments_AppendsPDF(t *testing.T) {
	parts := []message.ContentPart{{Type: "text", Text: "see attached"}}
	atts := []Attachment{
		{FileName: "report.pdf", MimeType: "application/pdf", Data: []byte("pdf")},
	}
	out := interleaveAttachments(parts, atts)
	if len(out) != 2 {
		t.Fatalf("interleave len = %d, want 2", len(out))
	}
	if out[0].Type != "text" {
		t.Fatalf("out[0] type = %q, want text", out[0].Type)
	}
	if out[1].Type != "pdf" || out[1].FileName != "report.pdf" {
		t.Fatalf("out[1] = %#v, want pdf report.pdf", out[1])
	}
}

func TestInterleaveImageAttachments_MapsInlineImagesAfterPDF(t *testing.T) {
	parts := []message.ContentPart{{Type: "text", Text: composer.ImagePlaceholder(1), DisplayText: composer.InlineImagePlaceholderDisplay, InlineToken: message.InlineImageTokenMarker}}
	atts := []Attachment{
		{FileName: "report.pdf", MimeType: "application/pdf", Data: []byte("pdf")},
		{FileName: "shot.png", MimeType: "image/png", Data: []byte("png"), InlineImagePlaceholder: true},
	}
	out := interleaveAttachments(parts, atts)
	if len(out) != 3 {
		t.Fatalf("interleave len = %d, want 3", len(out))
	}
	if out[0].Type != message.ContentPartText || out[0].Text != "[image1]" {
		t.Fatalf("out[0] = %#v, want image label [image1]", out[0])
	}
	if out[1].Type != message.ContentPartImage || out[1].FileName != "shot.png" {
		t.Fatalf("out[1] = %#v, want image shot.png", out[1])
	}
	if out[2].Type != message.ContentPartPDF || out[2].FileName != "report.pdf" {
		t.Fatalf("out[2] = %#v, want appended pdf report.pdf", out[2])
	}
}

func TestInterleaveImageAttachments_KeepsLiteralImageTextForRegularAttachment(t *testing.T) {
	parts := []message.ContentPart{{Type: "text", Text: "literal [image] text"}}
	atts := []Attachment{
		{FileName: "shot.png", MimeType: "image/png", Data: []byte("png")},
	}
	out := interleaveAttachments(parts, atts)
	if len(out) != 3 {
		t.Fatalf("interleave len = %d, want 3", len(out))
	}
	if out[0].Type != "text" || out[0].Text != "literal [image] text" {
		t.Fatalf("out[0] = %#v, want literal text", out[0])
	}
	if out[1].Type != message.ContentPartText || out[1].Text != "[image1]" {
		t.Fatalf("out[1] = %#v, want appended image label [image1]", out[1])
	}
	if out[2].Type != message.ContentPartImage || out[2].FileName != "shot.png" {
		t.Fatalf("out[2] = %#v, want appended image shot.png", out[2])
	}
}

func TestInterleaveImageAttachments_LabelsInAuthoredOrderAndCardContent(t *testing.T) {
	parts := []message.ContentPart{
		{Type: message.ContentPartText, Text: "first "},
		{Type: message.ContentPartText, Text: composer.ImagePlaceholder(2), DisplayText: composer.InlineImagePlaceholderDisplay, InlineToken: message.InlineImageTokenMarker},
		{Type: message.ContentPartText, Text: " then "},
		{Type: message.ContentPartText, Text: composer.ImagePlaceholder(1), DisplayText: composer.InlineImagePlaceholderDisplay, InlineToken: message.InlineImageTokenMarker},
	}
	attachments := []Attachment{
		{FileName: "image1.png", MimeType: "image/png", Data: []byte("one"), InlineImagePlaceholder: true},
		{FileName: "image2.png", MimeType: "image/png", Data: []byte("two"), InlineImagePlaceholder: true},
	}

	out := interleaveAttachments(parts, attachments)
	var gotTypes []message.ContentPartType
	for _, part := range out {
		gotTypes = append(gotTypes, part.Type)
	}
	wantTypes := []message.ContentPartType{
		message.ContentPartText,
		message.ContentPartText,
		message.ContentPartImage,
		message.ContentPartText,
		message.ContentPartText,
		message.ContentPartImage,
	}
	if !slices.Equal(gotTypes, wantTypes) {
		t.Fatalf("part types = %v, want %v", gotTypes, wantTypes)
	}
	if out[1].Text != "[image1]" || out[1].InlineToken != message.InlineImageTokenMarker || out[2].FileName != "image2.png" ||
		out[4].Text != "[image2]" || out[4].InlineToken != message.InlineImageTokenMarker || out[5].FileName != "image1.png" {
		t.Fatalf("image references do not match authored order: %#v", out)
	}
	if got, want := userBlockTextFromParts(out, ""), "first [image1] then [image2]"; got != want {
		t.Fatalf("user card text = %q, want %q", got, want)
	}
	if got := imageReferenceDisplayLabel(imagePartsFromContentParts(out)[0], 80); got != "📷 image2.png [image1]" {
		t.Fatalf("first image preview label = %q, want %q", got, "📷 image2.png [image1]")
	}
	if got := imageReferenceDisplayLabel(imagePartsFromContentParts(out)[1], 80); got != "📷 image1.png [image2]" {
		t.Fatalf("second image preview label = %q, want %q", got, "📷 image1.png [image2]")
	}
}

func TestInterleaveImageAttachments_DoesNotCountPDFAsInlineImage(t *testing.T) {
	parts := []message.ContentPart{{Type: message.ContentPartText, Text: composer.ImagePlaceholder(1), DisplayText: composer.InlineImagePlaceholderDisplay, InlineToken: message.InlineImageTokenMarker}}
	attachments := []Attachment{
		{FileName: "report.pdf", MimeType: "application/pdf", Data: []byte("pdf"), InlineImagePlaceholder: true},
		{FileName: "photo.png", MimeType: "image/png", Data: []byte("png"), InlineImagePlaceholder: true},
	}

	out := interleaveAttachments(parts, attachments)
	if len(out) != 3 || out[0].Text != "[image1]" || out[1].Type != message.ContentPartImage || out[2].Type != message.ContentPartPDF {
		t.Fatalf("interleaved parts = %#v, want image label, image, then PDF", out)
	}
}

func TestRestoreSameNameImageReferences(t *testing.T) {
	dir := t.TempDir()
	lock, err := recovery.AcquireSessionLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Release() })
	parts := interleaveAttachments(nil, []Attachment{
		{FileName: "shot.png", MimeType: "image/png", Data: []byte("first")},
		{FileName: "shot.png", MimeType: "image/png", Data: []byte("second")},
	})
	writer := recovery.NewRecoveryManager(dir)
	err = writer.PersistMessage("main", message.Message{Role: message.RoleUser, Parts: parts})
	writer.Close()
	if err != nil {
		t.Fatal(err)
	}
	reader := recovery.NewRecoveryManager(dir)
	defer reader.Close()
	msgs, err := reader.LoadMessages("main")
	if err != nil {
		t.Fatal(err)
	}
	blocks := messagesToBlocks(msgs, new(int))
	if len(blocks) != 1 || blocks[0].Content != "[image1][image2]" || len(blocks[0].ImageParts) != 2 {
		t.Fatalf("restored cards = %#v, want both references and previews", blocks)
	}
	for i, preview := range blocks[0].ImageParts {
		data, err := os.ReadFile(preview.ImagePath)
		want := parts[2*i+1]
		if err != nil || !slices.Equal(data, want.Data) || preview.FileName != want.FileName || preview.Index != i {
			t.Fatalf("preview %d: name=%q index=%d data=%q error=%v", i+1, preview.FileName, preview.Index, data, err)
		}
	}
}
