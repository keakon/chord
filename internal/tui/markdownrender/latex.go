package markdownrender

import (
	"sort"
	"strings"

	"github.com/keakon/chord/internal/tui/markdownutil"
)

const markdownEscapablePunctuation = "!#*+-?@[\\]^_`{|}~"

func preserveLatexSource(markdown string) string {
	var out strings.Builder
	out.Grow(len(markdown))

	// Unmatched openers must not rescan the remaining transcript.
	delimiters := indexLatexDelimiters(markdown)
	var fence markdownutil.Fence
	inFence := false
	inlineCodeLength := 0

	for i := 0; i < len(markdown); {
		if inlineCodeLength == 0 && (i == 0 || markdown[i-1] == '\n') {
			end := markdownLineEnd(markdown, i)
			line := markdown[i:end]
			if inFence {
				out.WriteString(line)
				if markdownutil.IsFenceClose(line, fence) {
					inFence = false
					fence = markdownutil.Fence{}
				}
				i = end
				continue
			}
			if parsed, ok := markdownutil.ParseFenceLine(line); ok {
				fence = parsed
				inFence = true
				out.WriteString(line)
				i = end
				continue
			}
			if isIndentedMarkdownCode(line) {
				out.WriteString(line)
				i = end
				continue
			}
		}

		if markdown[i] == '`' {
			end := i
			for end < len(markdown) && markdown[end] == '`' {
				end++
			}
			runLength := end - i
			if inlineCodeLength == 0 && !isEscapedMarkdownDelimiter(markdown, i) {
				if delimiters.hasMatchingBacktick(i, runLength) {
					inlineCodeLength = runLength
				}
			} else if runLength == inlineCodeLength {
				inlineCodeLength = 0
			}
			out.WriteString(markdown[i:end])
			i = end
			continue
		}

		if inlineCodeLength == 0 {
			if opener, closer, inline, ok := latexMathOpener(markdown, i); ok {
				closeAt := delimiters.find(i+len(opener), closer, inline)
				if closeAt >= 0 {
					end := closeAt + len(closer)
					out.WriteString(escapeMarkdownMath(markdown[i:end]))
					i = end
					continue
				}
			}
		}

		out.WriteByte(markdown[i])
		i++
	}

	return out.String()
}

type latexDelimiterIndex struct {
	dollars      []int
	doubleDollar []int
	parentheses  []int
	brackets     []int
	backticks    map[int][]int
	newlines     []int
}

func indexLatexDelimiters(markdown string) latexDelimiterIndex {
	var index latexDelimiterIndex

	backslashes := 0
	for i := 0; i < len(markdown); {
		escaped := backslashes%2 == 1
		switch markdown[i] {
		case '`':
			end := i + 1
			for end < len(markdown) && markdown[end] == '`' {
				end++
			}
			length := end - i
			if index.backticks == nil {
				index.backticks = make(map[int][]int)
			}
			index.backticks[length] = append(index.backticks[length], i)
			i = end
			backslashes = 0
			continue
		case '$':
			if !escaped {
				if i == 0 || !isMarkdownSpace(markdown[i-1]) {
					index.dollars = append(index.dollars, i)
				}
				if strings.HasPrefix(markdown[i:], "$$") {
					index.doubleDollar = append(index.doubleDollar, i)
				}
			}
		case '\\':
			if !escaped && i+1 < len(markdown) {
				switch markdown[i+1] {
				case ')':
					index.parentheses = append(index.parentheses, i)
				case ']':
					index.brackets = append(index.brackets, i)
				}
			}
		case '\n':
			index.newlines = append(index.newlines, i)
		}

		if markdown[i] == '\\' {
			backslashes++
		} else {
			backslashes = 0
		}
		i++
	}
	return index
}

func (index latexDelimiterIndex) hasMatchingBacktick(start, length int) bool {
	runs := index.backticks[length]
	position := sort.SearchInts(runs, start+1)
	return position < len(runs)
}

func (index latexDelimiterIndex) find(start int, delimiter string, inline bool) int {
	var positions []int
	switch delimiter {
	case "$":
		positions = index.dollars
	case "$$":
		positions = index.doubleDollar
	case `\)`:
		positions = index.parentheses
	case `\]`:
		positions = index.brackets
	default:
		return -1
	}
	position := sort.SearchInts(positions, start)
	if position == len(positions) {
		return -1
	}
	found := positions[position]
	if inline {
		lineEnd := sort.SearchInts(index.newlines, start)
		if lineEnd < len(index.newlines) && found >= index.newlines[lineEnd] {
			return -1
		}
	}
	return found
}

func latexMathOpener(markdown string, at int) (opener, closer string, inline, ok bool) {
	if isEscapedMarkdownDelimiter(markdown, at) {
		return "", "", false, false
	}
	switch {
	case strings.HasPrefix(markdown[at:], `\[`):
		return `\[`, `\]`, false, true
	case strings.HasPrefix(markdown[at:], `\(`):
		return `\(`, `\)`, true, true
	case strings.HasPrefix(markdown[at:], "$$"):
		return "$$", "$$", false, true
	case markdown[at] == '$':
		if at+1 < len(markdown) && isMarkdownSpace(markdown[at+1]) {
			return "", "", false, false
		}
		return "$", "$", true, true
	default:
		return "", "", false, false
	}
}

func escapeMarkdownMath(source string) string {
	var out strings.Builder
	out.Grow(len(source) * 2)
	for i := 0; i < len(source); i++ {
		if strings.ContainsRune(markdownEscapablePunctuation, rune(source[i])) {
			out.WriteByte('\\')
		}
		out.WriteByte(source[i])
	}
	return out.String()
}

func markdownLineEnd(markdown string, start int) int {
	if newline := strings.IndexByte(markdown[start:], '\n'); newline >= 0 {
		return start + newline + 1
	}
	return len(markdown)
}

func isIndentedMarkdownCode(line string) bool {
	if strings.TrimSpace(line) == "" {
		return false
	}
	spaces := 0
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case ' ':
			spaces++
			if spaces == 4 {
				return true
			}
		case '\t':
			return true
		default:
			return false
		}
	}
	return false
}

func isEscapedMarkdownDelimiter(markdown string, at int) bool {
	backslashes := 0
	for i := at - 1; i >= 0 && markdown[i] == '\\'; i-- {
		backslashes++
	}
	return backslashes%2 == 1
}

func isMarkdownSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}
