package tui

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/message"
	uitheme "github.com/keakon/chord/internal/tui/theme"
)

func makeTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	img.Set(1, 0, color.RGBA{G: 255, A: 255})
	img.Set(0, 1, color.RGBA{B: 255, A: 255})
	img.Set(1, 1, color.RGBA{R: 255, G: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestRenderUserPlainImageRenderRangeIncludesCardPadding(t *testing.T) {
	ApplyTheme(uitheme.Default())
	setCurrentTerminalImageCapabilities(TerminalImageCapabilities{Backend: ImageBackendNone})
	pngData := makeTestPNG(t)
	block := &Block{
		ID:         1,
		Type:       BlockUser,
		ImageCount: 1,
		ImageParts: []BlockImagePart{{
			FileName:        "sample.png",
			MimeType:        "image/png",
			Data:            pngData,
			RenderStartLine: -1,
			RenderEndLine:   -1,
		}},
	}

	const renderWidth = 40
	lines := block.Render(renderWidth, "")
	if len(lines) == 0 {
		t.Fatal("expected rendered lines")
	}

	style := currentStyles.UserCardStyle
	boxWidth := renderWidth - style.GetHorizontalMargins()
	innerWidth := boxWidth - style.GetHorizontalPadding() - style.GetHorizontalBorderSize()
	contentWidth := innerWidth - 2
	part := block.ImageParts[0]
	imageLines, _, _, err := renderImageBlock(&block.ImageParts[0], contentWidth, currentStyles.Palette.UserCardBg, currentImageCapabilities(), imageReferenceDisplayLabel(part, contentWidth))
	if err != nil {
		t.Fatalf("renderImageBlock: %v", err)
	}
	if !strings.Contains(strings.Join(imageLines, "\n"), "📷 sample.png [image1]") {
		t.Fatalf("image preview lines = %q, want matching [image1] label and filename", strings.Join(imageLines, "\n"))
	}

	expectedStart := style.GetPaddingTop() + 2 // USER label + spacer line
	expectedEnd := expectedStart + len(imageLines) - 1
	if got := block.ImageParts[0].RenderStartLine; got != expectedStart {
		t.Fatalf("RenderStartLine = %d, want %d", got, expectedStart)
	}
	if got := block.ImageParts[0].RenderEndLine; got != expectedEnd {
		t.Fatalf("RenderEndLine = %d, want %d", got, expectedEnd)
	}
	if _, ok := block.imagePartAtLine(expectedStart-1, renderWidth); ok {
		t.Fatal("unexpected image hit on card padding line")
	}
	if _, ok := block.imagePartAtLine(expectedStart, renderWidth); !ok {
		t.Fatal("expected image hit on render body line")
	}
	if _, ok := block.imagePartAtLine(expectedEnd, renderWidth); !ok {
		t.Fatal("expected fallback image hit on label-only line")
	}
}

func TestImagePartAtLineExcludesLabelRowWhenInlineBodyExists(t *testing.T) {
	part := BlockImagePart{RenderStartLine: 4, RenderRows: 3, RenderEndLine: 7}
	if !imagePartLineHit(part, 4) {
		t.Fatal("expected first body row to hit")
	}
	if !imagePartLineHit(part, 6) {
		t.Fatal("expected last body row to hit")
	}
	if imagePartLineHit(part, 7) {
		t.Fatal("label row should not hit when inline body exists")
	}
}

func TestImagePartAtPointRequiresHorizontalHitWithinImageBody(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{
		Type: BlockUser,
		ImageParts: []BlockImagePart{{
			FileName:        "sample.png",
			RenderStartLine: 3,
			RenderEndLine:   5,
			RenderCols:      12,
			RenderRows:      2,
		}},
	}
	const width = 80
	bodyLeft := block.imageBodyLeftColumn()
	block.ImageParts[0].RenderStartCol = bodyLeft
	if _, ok := block.imagePartAtPoint(3, bodyLeft-1, width); ok {
		t.Fatal("click left of image body should not hit")
	}
	if _, ok := block.imagePartAtPoint(3, bodyLeft, width); !ok {
		t.Fatal("click on first image column should hit")
	}
	if _, ok := block.imagePartAtPoint(4, bodyLeft+11, width); !ok {
		t.Fatal("click on last image column should hit")
	}
	if _, ok := block.imagePartAtPoint(4, bodyLeft+12, width); ok {
		t.Fatal("click right of image body should not hit")
	}
	if _, ok := block.imagePartAtPoint(5, bodyLeft, width); ok {
		t.Fatal("label row should not hit")
	}
}

func TestBlockPlainContentIncludesImagePlaceholderLabels(t *testing.T) {
	block := &Block{
		Type:       BlockUser,
		Content:    "describe this",
		ImageCount: 1,
		ImageParts: []BlockImagePart{{
			FileName: "sample.png",
			MimeType: "image/png",
			Data:     []byte{1, 2, 3},
		}},
	}

	got := blockPlainContent(block)
	if !strings.Contains(got, "describe this") {
		t.Fatalf("blockPlainContent = %q, want original text", got)
	}
	if !strings.Contains(got, "[image: sample.png]") {
		t.Fatalf("blockPlainContent = %q, want image placeholder label", got)
	}
}

func TestUserImagePreviewLabelsFollowMessageImageOrder(t *testing.T) {
	ApplyTheme(uitheme.Default())
	setCurrentTerminalImageCapabilities(TerminalImageCapabilities{Backend: ImageBackendNone})
	parts := []message.ContentPart{
		{Type: message.ContentPartText, Text: "first [image1]"},
		{Type: message.ContentPartImage, FileName: "first.png", MimeType: "image/png"},
		{Type: message.ContentPartPDF, FileName: "report.pdf", MimeType: "application/pdf"},
		{Type: message.ContentPartText, Text: " second [image2]"},
		{Type: message.ContentPartImage, FileName: "second.png", MimeType: "image/png"},
	}
	block := &Block{ID: 1, Type: BlockUser, Content: userBlockTextFromParts(parts, ""), ImageCount: 2, ImageParts: imagePartsFromContentParts(parts)}

	lines := strings.Join(block.Render(80, ""), "\n")
	for _, want := range []string{"📷 first.png [image1]", "📷 second.png [image2]"} {
		if !strings.Contains(lines, want) {
			t.Fatalf("rendered user image labels = %q, want %q", lines, want)
		}
	}
	if strings.Contains(lines, "[image3]") {
		t.Fatalf("PDF attachment advanced the image reference: %q", lines)
	}
	spilled := strings.Join(cloneBlockForDeferredSource(block).Render(80, ""), "\n")
	if spilled != lines {
		t.Fatalf("spilled user image labels = %q, want %q", spilled, lines)
	}
}

func TestImageReferenceDisplayLabelKeepsReferenceOnNarrowWidth(t *testing.T) {
	part := BlockImagePart{FileName: strings.Repeat("a", 80) + ".png", Index: 1}
	label := imageReferenceDisplayLabel(part, 20)
	if !strings.HasSuffix(label, " [image2]") {
		t.Fatalf("narrow user image label = %q, want reserved [image2] reference", label)
	}
	if !strings.Contains(label, "📷") || !strings.Contains(label, "...") {
		t.Fatalf("narrow user image label = %q, want truncated filename preview", label)
	}
}

func TestToolResultImagePreviewRendersAndCopiesPlaceholder(t *testing.T) {
	ApplyTheme(uitheme.Default())
	setCurrentTerminalImageCapabilities(TerminalImageCapabilities{Backend: ImageBackendNone})
	pngData := makeTestPNG(t)
	block := &Block{
		ID:            2,
		Type:          BlockToolResult,
		ToolName:      "view_image",
		Content:       "Loaded image",
		ResultContent: "Loaded image",
		ImageParts: imagePartsFromContentParts([]message.ContentPart{{
			Type:     "image",
			FileName: "sample.png",
			MimeType: "image/png",
			Data:     pngData,
		}}),
	}

	const renderWidth = 80
	lines := block.Render(renderWidth, "")
	if len(lines) == 0 {
		t.Fatal("expected rendered tool result lines")
	}
	if !blockSupportsImagePreview(block) {
		t.Fatal("expected tool result block to support image preview")
	}
	if block.ImageParts[0].RenderStartLine < 0 || block.ImageParts[0].RenderRows <= 0 {
		t.Fatalf("image render metadata not populated: %#v", block.ImageParts[0])
	}
	if rendered := strings.Join(lines, "\n"); !strings.Contains(rendered, "📷 sample.png") || strings.Contains(rendered, "[image") {
		t.Fatalf("tool image preview = %q, want plain filename label", rendered)
	}
	if _, ok := block.imagePartAtLine(block.ImageParts[0].RenderStartLine, renderWidth); !ok {
		t.Fatal("expected image hit on rendered tool result image line")
	}
	if got := blockCopyContent(block); !strings.Contains(got, "[image: sample.png]") {
		t.Fatalf("blockCopyContent = %q, want image placeholder", got)
	}
}

func TestSkillToolCopyContentIncludesNamePathAndBody(t *testing.T) {
	block := &Block{
		Type:          BlockToolCall,
		ToolName:      "skill",
		Content:       `{"name":"skill-creator","result":"<path>/tmp/skills/skill-creator/SKILL.md</path>"}`,
		ResultContent: "<skill>\n<name>skill-creator</name>\n<path>/tmp/skills/skill-creator/SKILL.md</path>\n<root>/tmp/skills/skill-creator</root>\n\n# Skill Creator\n\n- Step one\n</skill>",
	}

	got := blockCopyContent(block)
	for _, want := range []string{"Name: skill-creator", "Path: /tmp/skills/skill-creator/SKILL.md", "# Skill Creator", "Step one"} {
		if !strings.Contains(got, want) {
			t.Fatalf("blockCopyContent = %q, want %q", got, want)
		}
	}
	if strings.Contains(got, "<skill>") || strings.Contains(got, "<root>") || strings.Contains(got, "```json") {
		t.Fatalf("blockCopyContent should use the dedicated skill format, got %q", got)
	}
}

func TestBlockPlainContentAssistantCodeBlockUnaffectedByDisplayWrapIndent(t *testing.T) {
	block := &Block{
		Type:    BlockAssistant,
		Content: "```go\nfunc TestCancelCurrentTurnRoutesToFocusedSubAgentAndPersistsCancelledToolResult(t *testing.T) {}\n```",
	}
	got := blockPlainContent(block)
	if got != strings.TrimSpace(block.Content) {
		t.Fatalf("blockPlainContent = %q, want original content %q", got, strings.TrimSpace(block.Content))
	}
}

func TestSelectionImagePlaceholderReturnsImageLabel(t *testing.T) {
	block := &Block{
		Type: BlockUser,
		ImageParts: []BlockImagePart{{
			FileName:        "sample.png",
			RenderStartLine: 3,
			RenderEndLine:   5,
		}},
	}
	if got := selectionImagePlaceholder(block, 4); got != "[image: sample.png]" {
		t.Fatalf("selectionImagePlaceholder = %q, want %q", got, "[image: sample.png]")
	}
	if got := selectionImagePlaceholder(block, 2); got != "" {
		t.Fatalf("selectionImagePlaceholder outside range = %q, want empty", got)
	}
}
