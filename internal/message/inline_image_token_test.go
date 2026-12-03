package message

import "testing"

func TestInlineImagePlaceholderIndex(t *testing.T) {
	tests := []struct {
		raw  string
		want int
		ok   bool
	}{
		{raw: "[image1]", want: 1, ok: true},
		{raw: "[image12]", want: 12, ok: true},
		{raw: "[image01]", want: 1, ok: true},
		{raw: "[image0]"},
		{raw: "[image]"},
		{raw: " [image1]"},
		{raw: "[image1] "},
		{raw: "[image1][image2]"},
		{raw: "[image-1]"},
		{raw: "[image99999999999999999999]"},
		{raw: ""},
	}
	for _, tc := range tests {
		got, ok := InlineImagePlaceholderIndex(tc.raw)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("InlineImagePlaceholderIndex(%q) = (%d, %v), want (%d, %v)", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

func TestContentPartIsImageReferenceLabel(t *testing.T) {
	tests := []struct {
		name string
		part ContentPart
		want bool
	}{
		{name: "structural label", part: ContentPart{Type: ContentPartText, Text: "[image2]", InlineToken: InlineImageTokenMarker}, want: true},
		{name: "wrong type", part: ContentPart{Type: ContentPartImage, Text: "[image2]", InlineToken: InlineImageTokenMarker}},
		{name: "missing marker", part: ContentPart{Type: ContentPartText, Text: "[image2]"}},
		{name: "composer display", part: ContentPart{Type: ContentPartText, Text: "[image2]", DisplayText: "[shot.png]", InlineToken: InlineImageTokenMarker}},
		{name: "literal text", part: ContentPart{Type: ContentPartText, Text: "typed [image2] text", InlineToken: InlineImageTokenMarker}},
		{name: "zero ordinal", part: ContentPart{Type: ContentPartText, Text: "[image0]", InlineToken: InlineImageTokenMarker}},
	}
	for _, tc := range tests {
		if got := tc.part.IsImageReferenceLabel(); got != tc.want {
			t.Fatalf("%s: IsImageReferenceLabel() = %v, want %v", tc.name, got, tc.want)
		}
	}
}
