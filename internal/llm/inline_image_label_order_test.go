package llm

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"testing"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/modelcompat"
)

// secondTestPNG is a valid PNG distinct from tinyPNG so a mixed-content test
// can tell which attachment landed in which wire position.
var secondTestPNG = func() []byte {
	img := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	img.SetNRGBA(0, 0, color.NRGBA{R: 200, G: 30, B: 10, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return buf.Bytes()
}()

var secondTestPNGBase64 = base64.StdEncoding.EncodeToString(secondTestPNG)

// inlineImageLabelParts is a user message with inline image labels: body text,
// the [image1] label, image one, more body text, the [image2] label, then image
// two. The labels are ordinary text parts and must stay in the text stream next
// to the attachment they describe.
func inlineImageLabelParts() []message.ContentPart {
	return []message.ContentPart{
		{Type: message.ContentPartText, Text: "before"},
		{Type: message.ContentPartText, Text: "[image1]"},
		{Type: message.ContentPartImage, MimeType: "image/png", Data: tinyPNG, FileName: "first.png"},
		{Type: message.ContentPartText, Text: "after"},
		{Type: message.ContentPartText, Text: "[image2]"},
		{Type: message.ContentPartImage, MimeType: "image/png", Data: secondTestPNG, FileName: "second.png"},
	}
}

func TestInlineImageLabelsKeepTextAndImageOrder(t *testing.T) {
	msgs := []message.Message{{Role: message.RoleUser, Parts: inlineImageLabelParts()}}

	t.Run("chat completions", func(t *testing.T) {
		out := convertMessagesToOpenAIWithOptions("", modelcompat.WireFamilyOpenAIChat, modelcompat.ReasoningContinuityNone, msgs, openAIConvertOptions{})
		if len(out) != 1 {
			t.Fatalf("messages = %d, want 1", len(out))
		}
		blocks, ok := out[0].Content.([]openAIContentBlock)
		if !ok || len(blocks) != 4 {
			t.Fatalf("content blocks = %#v, want 4", out[0].Content)
		}
		if blocks[0].Type != "text" || blocks[0].Text != "before\n[image1]" {
			t.Fatalf("leading block = %#v, want body then [image1] label", blocks[0])
		}
		if blocks[1].Type != "image_url" || blocks[1].ImageURL == nil || blocks[1].ImageURL.URL != "data:image/png;base64,"+tinyPNGBase64 {
			t.Fatalf("first image block = %#v", blocks[1])
		}
		if blocks[2].Type != "text" || blocks[2].Text != "after\n[image2]" {
			t.Fatalf("trailing block = %#v, want body then [image2] label", blocks[2])
		}
		if blocks[3].Type != "image_url" || blocks[3].ImageURL == nil || blocks[3].ImageURL.URL != "data:image/png;base64,"+secondTestPNGBase64 {
			t.Fatalf("second image block = %#v", blocks[3])
		}
	})

	t.Run("responses", func(t *testing.T) {
		items := convertMessagesToResponses("", msgs)
		if len(items) != 1 {
			t.Fatalf("items = %d, want 1", len(items))
		}
		blocks, ok := items[0].Content.([]responsesContentBlock)
		if !ok || len(blocks) != 4 {
			t.Fatalf("content blocks = %#v, want 4", items[0].Content)
		}
		if blocks[0].Type != "input_text" || blocks[0].Text != "before\n[image1]" {
			t.Fatalf("leading block = %#v, want body then [image1] label", blocks[0])
		}
		if blocks[1].Type != "input_image" || blocks[1].ImageURL != "data:image/png;base64,"+tinyPNGBase64 {
			t.Fatalf("first image block = %#v", blocks[1])
		}
		if blocks[2].Type != "input_text" || blocks[2].Text != "after\n[image2]" {
			t.Fatalf("trailing block = %#v, want body then [image2] label", blocks[2])
		}
		if blocks[3].Type != "input_image" || blocks[3].ImageURL != "data:image/png;base64,"+secondTestPNGBase64 {
			t.Fatalf("second image block = %#v", blocks[3])
		}
	})

	t.Run("anthropic", func(t *testing.T) {
		wire, _ := convertMessagesWithMap(msgs)
		if len(wire) != 1 {
			t.Fatalf("messages = %d, want 1", len(wire))
		}
		blocks, ok := wire[0].Content.([]anthropicContent)
		if !ok || len(blocks) != 4 {
			t.Fatalf("content blocks = %#v, want 4", wire[0].Content)
		}
		if blocks[0].Type != "text" || blocks[0].Text != "before\n[image1]" {
			t.Fatalf("leading block = %#v, want body then [image1] label", blocks[0])
		}
		if blocks[1].Type != "image" || blocks[1].Source == nil || blocks[1].Source.MediaType != "image/png" || blocks[1].Source.Data != tinyPNGBase64 {
			t.Fatalf("first image block = %#v", blocks[1])
		}
		if blocks[2].Type != "text" || blocks[2].Text != "after\n[image2]" {
			t.Fatalf("trailing block = %#v, want body then [image2] label", blocks[2])
		}
		if blocks[3].Type != "image" || blocks[3].Source == nil || blocks[3].Source.MediaType != "image/png" || blocks[3].Source.Data != secondTestPNGBase64 {
			t.Fatalf("second image block = %#v", blocks[3])
		}
	})

	t.Run("gemini", func(t *testing.T) {
		contents := convertMessagesToGemini(msgs)
		if len(contents) != 1 {
			t.Fatalf("contents = %d, want 1", len(contents))
		}
		parts := contents[0].Parts
		if len(parts) != 4 {
			t.Fatalf("parts = %#v, want 4", parts)
		}
		if parts[0].Text != "before\n[image1]" || parts[0].InlineData != nil {
			t.Fatalf("leading part = %#v, want body then [image1] label", parts[0])
		}
		if parts[1].InlineData == nil || parts[1].InlineData.MimeType != "image/png" || parts[1].InlineData.Data != tinyPNGBase64 {
			t.Fatalf("first image part = %#v", parts[1])
		}
		if parts[2].Text != "after\n[image2]" || parts[2].InlineData != nil {
			t.Fatalf("trailing part = %#v, want body then [image2] label", parts[2])
		}
		if parts[3].InlineData == nil || parts[3].InlineData.MimeType != "image/png" || parts[3].InlineData.Data != secondTestPNGBase64 {
			t.Fatalf("second image part = %#v", parts[3])
		}
	})
}
