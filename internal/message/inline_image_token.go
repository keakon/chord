package message

import (
	"regexp"
	"strconv"
)

// InlineImageTokenMarker is the ContentPart.InlineToken value of an atomic
// composer image token, and of the structural [imageN] label a submitted
// message carries immediately before each image part.
const InlineImageTokenMarker = "image"

var inlineImagePlaceholderRE = regexp.MustCompile(`\[image(\d+)\]`)

// InlineImagePlaceholderIndex reports the 1-based image ordinal encoded in a
// complete [imageN] placeholder. Partial matches and non-positive ordinals are
// rejected so typed text that only contains a placeholder stays literal.
func InlineImagePlaceholderIndex(raw string) (int, bool) {
	m := inlineImagePlaceholderRE.FindStringSubmatch(raw)
	if len(m) != 2 || m[0] != raw {
		return 0, false
	}
	idx, err := strconv.Atoi(m[1])
	if err != nil || idx < 1 {
		return 0, false
	}
	return idx, true
}

// IsImageReferenceLabel reports whether p is the structural label a submitted
// message carries immediately before each image. DisplayText separates it from
// an unsubmitted composer image token, which also uses InlineImageTokenMarker.
func (p ContentPart) IsImageReferenceLabel() bool {
	if p.Type != ContentPartText || p.InlineToken != InlineImageTokenMarker || p.DisplayText != "" {
		return false
	}
	_, ok := InlineImagePlaceholderIndex(p.Text)
	return ok
}
