package tui

// appendImagePreviewLines appends the block's image previews to finalLines and
// records the card rows they occupy. lineOffset is the number of card rows the
// caller draws above finalLines[0], such as the top padding and a tool card's
// title rows.
func (b *Block) appendImagePreviewLines(finalLines *[]string, contentWidth int, cardBg string, lineOffset int, needsLeadingBlank bool) bool {
	if b == nil || len(b.ImageParts) == 0 || finalLines == nil {
		return false
	}
	if needsLeadingBlank {
		*finalLines = append(*finalLines, "")
	}
	imagesRendered := false
	for i := range b.ImageParts {
		startLine := len(*finalLines)
		caps := currentImageCapabilities()
		label := imageDisplayLabel(b.ImageParts[i])
		if b.Type == BlockUser {
			label = imageReferenceDisplayLabel(b.ImageParts[i], contentWidth)
		}
		imageLines, renderCols, renderRows, err := renderImageBlock(&b.ImageParts[i], contentWidth, cardBg, caps, label)
		if err != nil {
			b.ImageParts[i].RenderStartLine = -1
			b.ImageParts[i].RenderEndLine = -1
			b.ImageParts[i].RenderCols = 0
			b.ImageParts[i].RenderRows = 0
			continue
		}
		*finalLines = append(*finalLines, imageLines...)
		b.ImageParts[i].RenderStartLine = startLine + lineOffset
		b.ImageParts[i].RenderEndLine = len(*finalLines) - 1 + lineOffset
		b.ImageParts[i].RenderStartCol = b.imageBodyLeftColumn()
		b.ImageParts[i].RenderCols = renderCols
		b.ImageParts[i].RenderRows = renderRows
		imagesRendered = true
		if i < len(b.ImageParts)-1 {
			*finalLines = append(*finalLines, "")
		}
	}
	return imagesRendered
}

func blockSupportsImagePreview(block *Block) bool {
	return block != nil && (block.Type == BlockUser || block.Type == BlockToolCall || block.Type == BlockToolResult) && len(block.ImageParts) > 0
}
