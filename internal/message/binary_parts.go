package message

import "strings"

// BinaryPartCounts records how many image/PDF content parts were dropped while
// filtering messages for a target that cannot accept them.
type BinaryPartCounts struct {
	Images int
	PDFs   int
}

// Any reports whether any binary part was dropped.
func (c BinaryPartCounts) Any() bool {
	return c.Images > 0 || c.PDFs > 0
}

// WithoutUnsupportedParts filters one message without changing the stored parts.
func (m Message) WithoutUnsupportedParts(supportsImage, supportsPDF bool) (Message, BinaryPartCounts) {
	var counts BinaryPartCounts
	var kept []ContentPart
	labelRemoved := false
	for i, p := range m.Parts {
		switch {
		case p.Type == ContentPartImage && !supportsImage:
			counts.Images++
		case p.Type == ContentPartPDF && !supportsPDF:
			counts.PDFs++
		default:
			if counts.Any() {
				kept = append(kept, p)
			}
			continue
		}
		if counts.Images+counts.PDFs == 1 {
			kept = make([]ContentPart, 0, len(m.Parts)-1)
			kept = append(kept, m.Parts[:i]...)
		}
		if p.Type == ContentPartImage && i > 0 && m.Parts[i-1].IsImageReferenceLabel() {
			kept = kept[:len(kept)-1]
			labelRemoved = true
		}
	}
	if counts.Any() {
		m.Parts = kept
	}
	if labelRemoved {
		// Content may be the composer's display text or a copy of all text
		// parts, including labels. Only the surviving parts describe this input.
		var body strings.Builder
		for _, part := range kept {
			if part.Type == ContentPartText {
				body.WriteString(part.Text)
			}
		}
		m.Content = body.String()
	}
	return m, counts
}

// FilterUnsupportedBinaryParts removes image/PDF content parts that the target
// cannot accept, returning the filtered messages plus a count of what was
// dropped. A message left with no parts and no text content is dropped entirely
// so wire encoders never receive an empty message. When both modalities are
// supported, or nothing is dropped, the original slice is returned unchanged so
// the common no-op path stays allocation-free.
func FilterUnsupportedBinaryParts(messages []Message, supportsImage, supportsPDF bool) ([]Message, BinaryPartCounts) {
	if supportsImage && supportsPDF {
		return messages, BinaryPartCounts{}
	}

	var out []Message
	var counts BinaryPartCounts
	for i, msg := range messages {
		filtered, dropped := msg.WithoutUnsupportedParts(supportsImage, supportsPDF)
		if !dropped.Any() {
			if counts.Any() {
				out = append(out, msg)
			}
			continue
		}
		if !counts.Any() {
			out = make([]Message, 0, len(messages))
			out = append(out, messages[:i]...)
		}
		counts.Images += dropped.Images
		counts.PDFs += dropped.PDFs
		if len(filtered.Parts) != 0 || filtered.Content != "" {
			out = append(out, filtered)
		}
	}
	if !counts.Any() {
		return messages, counts
	}
	return out, counts
}
