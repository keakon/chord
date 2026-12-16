package tooloutput

import (
	"strconv"
	"strings"
)

const (
	grepGroupedPathHeaderPrefix = "@@ "
	grepGroupedContextPrefix    = "| -"
)

type grepRequestLine struct {
	pathToken string
	lineNo    string
	snippet   string
	context   bool
}

type grepRequestGroup struct {
	next    int
	path    string
	savings int
}

// GroupGrepOutputForRequest removes repeated path prefixes from a contiguous
// grep result block when that block becomes strictly smaller.
func GroupGrepOutputForRequest(content string) string {
	if content == "" {
		return content
	}

	savings := 0
	for pos := 0; pos < len(content); {
		line, next, _ := grepRequestLineAt(content, pos)
		if _, ok := ParseGrepGroupedPathHeader(line); ok {
			return content
		}
		if strings.HasPrefix(line, GrepContextLinePrefix) {
			if _, ok := parseGrepContextLineForGrouping(line); !ok {
				return content
			}
		}
		group, runNext, ok := findGrepRequestGroup(content, pos)
		if ok {
			savings += group.savings
			pos = group.next
			continue
		}
		if runNext > next {
			pos = runNext
			continue
		}
		pos = next
	}
	if savings <= 0 {
		return content
	}

	var out strings.Builder
	out.Grow(len(content) - savings)
	for pos := 0; pos < len(content); {
		_, next, _ := grepRequestLineAt(content, pos)
		group, runNext, ok := findGrepRequestGroup(content, pos)
		if ok {
			writeGrepRequestGroup(&out, content, pos, group)
			pos = group.next
			continue
		}
		if runNext > next {
			out.WriteString(content[pos:runNext])
			pos = runNext
			continue
		}
		out.WriteString(content[pos:next])
		pos = next
	}
	return out.String()
}

func findGrepRequestGroup(content string, start int) (grepRequestGroup, int, bool) {
	firstText, firstNext, firstHasNewline := grepRequestLineAt(content, start)
	first, ok := parseGrepOutputLineForGrouping(firstText)
	if !ok {
		return grepRequestGroup{}, firstNext, false
	}
	if !firstHasNewline {
		return grepRequestGroup{}, firstNext, false
	}

	next := firstNext
	count := 1
	matches := 0
	if !first.context {
		matches++
	}
	for next < len(content) {
		lineText, lineNext, hasNewline := grepRequestLineAt(content, next)
		line, valid := parseGrepOutputLineForGrouping(lineText)
		if !valid || line.pathToken != first.pathToken {
			break
		}
		count++
		if !line.context {
			matches++
		}
		next = lineNext
		if !hasNewline {
			break
		}
	}
	if count < 2 || matches == 0 {
		return grepRequestGroup{}, next, false
	}

	minimumQuoteLen := len(first.pathToken) + 2
	if strings.HasPrefix(first.pathToken, `"`) {
		minimumQuoteLen = len(first.pathToken)
	}
	headerSeparatorLen := 1
	if strings.HasSuffix(firstText, "\r") {
		headerSeparatorLen = 2
	}
	removedPathBytes := count * len(first.pathToken)
	if removedPathBytes <= len(grepGroupedPathHeaderPrefix)+minimumQuoteLen+headerSeparatorLen {
		return grepRequestGroup{}, next, false
	}

	path, canonical := unquoteGrepPathToken(first.pathToken)
	if !canonical {
		return grepRequestGroup{}, next, false
	}
	if next < len(content) {
		continuation, _, _ := grepRequestLineAt(content, next)
		if _, _, _, ok := ParseGrepGroupedLine(path, continuation); ok {
			return grepRequestGroup{}, next, false
		}
	}
	quotedPath := strconv.Quote(path)
	saving := removedPathBytes - len(grepGroupedPathHeaderPrefix) - len(quotedPath) - headerSeparatorLen
	if saving <= 0 {
		return grepRequestGroup{}, next, false
	}
	return grepRequestGroup{next: next, path: path, savings: saving}, next, true
}

func writeGrepRequestGroup(out *strings.Builder, content string, start int, group grepRequestGroup) {
	firstText, _, _ := grepRequestLineAt(content, start)
	out.WriteString(grepGroupedPathHeaderPrefix)
	out.WriteString(strconv.Quote(group.path))
	if strings.HasSuffix(firstText, "\r") {
		out.WriteString("\r\n")
	} else {
		out.WriteByte('\n')
	}

	for pos := start; pos < group.next; {
		lineText, next, hasNewline := grepRequestLineAt(content, pos)
		line, ok := parseGrepOutputLineForGrouping(lineText)
		if !ok {
			break
		}
		if line.context {
			out.WriteString(grepGroupedContextPrefix)
			out.WriteString(line.lineNo)
			out.WriteByte('-')
		} else {
			out.WriteByte(':')
			out.WriteString(line.lineNo)
			out.WriteByte(':')
		}
		out.WriteString(line.snippet)
		if hasNewline {
			out.WriteByte('\n')
		}
		pos = next
	}
}

func grepRequestLineAt(content string, start int) (line string, next int, hasNewline bool) {
	if end := strings.IndexByte(content[start:], '\n'); end >= 0 {
		end += start
		return content[start:end], end + 1, true
	}
	return content[start:], len(content), false
}

// ParseGrepGroupedPathHeader parses the quoted path header emitted by
// GroupGrepOutputForRequest.
func ParseGrepGroupedPathHeader(line string) (path string, ok bool) {
	if !strings.HasPrefix(line, grepGroupedPathHeaderPrefix) {
		return "", false
	}
	quoted := strings.TrimPrefix(line, grepGroupedPathHeaderPrefix)
	quoted = strings.TrimSuffix(quoted, "\r")
	path, err := strconv.Unquote(quoted)
	if err != nil || path == "" || strconv.Quote(path) != quoted {
		return "", false
	}
	return path, true
}

// ParseGrepGroupedLine parses a match or context line under a grouped path
// header. Context lines are not matches.
func ParseGrepGroupedLine(path, line string) (lineNo, snippet string, isContext, ok bool) {
	if path == "" {
		return "", "", false, false
	}
	if strings.HasPrefix(line, grepGroupedContextPrefix) {
		rest, _ := strings.CutPrefix(line, grepGroupedContextPrefix)
		lineNo, snippet, ok = parseGrepRequestLineNumber(rest, '-')
		return lineNo, snippet, true, ok
	}
	if !strings.HasPrefix(line, ":") {
		return "", "", false, false
	}
	lineNo, snippet, ok = parseGrepRequestLineNumber(strings.TrimPrefix(line, ":"), ':')
	return lineNo, snippet, false, ok
}

func parseGrepOutputLineForGrouping(line string) (grepRequestLine, bool) {
	if strings.HasPrefix(line, GrepContextLinePrefix) {
		return parseGrepContextLineForGrouping(line)
	}
	return parseGrepMatchLineForGrouping(line)
}

func parseGrepMatchLineForGrouping(line string) (grepRequestLine, bool) {
	if rest, hasColonPrefix := strings.CutPrefix(line, ":"); hasColonPrefix {
		if _, _, grouped := parseGrepRequestLineNumber(rest, ':'); grouped {
			return grepRequestLine{}, false
		}
	}
	rest := line
	var pathToken string
	if strings.HasPrefix(line, `"`) {
		quoted, err := strconv.QuotedPrefix(line)
		if err != nil {
			return grepRequestLine{}, false
		}
		pathToken = quoted
		rest = line[len(quoted):]
	} else {
		if hasMultipleUnquotedGrepMatchSeparators(line) {
			return grepRequestLine{}, false
		}
		at := grepSeparatorPairIndex(line, ':')
		if at < 1 {
			return grepRequestLine{}, false
		}
		pathToken = line[:at]
		if !isCanonicalUnquotedGrepPath(pathToken) {
			return grepRequestLine{}, false
		}
		rest = line[at:]
	}
	if len(rest) < 3 || rest[0] != ':' {
		return grepRequestLine{}, false
	}
	lineNo, snippet, ok := parseGrepRequestLineNumber(rest[1:], ':')
	if !ok {
		return grepRequestLine{}, false
	}
	return grepRequestLine{pathToken: pathToken, lineNo: lineNo, snippet: snippet}, true
}

func hasMultipleUnquotedGrepMatchSeparators(line string) bool {
	first := grepSeparatorPairIndex(line, ':')
	return first >= 0 && grepSeparatorPairIndex(line[first+1:], ':') >= 0
}

func parseGrepContextLineForGrouping(line string) (grepRequestLine, bool) {
	rest := strings.TrimPrefix(line, GrepContextLinePrefix)
	if strings.HasPrefix(rest, `"`) {
		quoted, err := strconv.QuotedPrefix(rest)
		if err != nil {
			return grepRequestLine{}, false
		}
		rest = rest[len(quoted):]
		if !strings.HasPrefix(rest, "-") {
			return grepRequestLine{}, false
		}
		lineNo, snippet, ok := parseGrepRequestLineNumber(rest[1:], '-')
		if !ok {
			return grepRequestLine{}, false
		}
		return grepRequestLine{pathToken: quoted, lineNo: lineNo, snippet: snippet, context: true}, true
	}

	candidate := -1
	var lineNo, snippet string
	for i := 1; i < len(rest); i++ {
		if rest[i] != '-' {
			continue
		}
		parsedLineNo, parsedSnippet, ok := parseGrepRequestLineNumber(rest[i+1:], '-')
		if !ok {
			continue
		}
		if candidate >= 0 {
			return grepRequestLine{}, false
		}
		candidate = i
		lineNo, snippet = parsedLineNo, parsedSnippet
	}
	if candidate <= 0 {
		return grepRequestLine{}, false
	}
	pathToken := rest[:candidate]
	if !isCanonicalUnquotedGrepPath(pathToken) {
		return grepRequestLine{}, false
	}
	return grepRequestLine{pathToken: pathToken, lineNo: lineNo, snippet: snippet, context: true}, true
}

func isCanonicalUnquotedGrepPath(path string) bool {
	return path != "" &&
		!strings.HasPrefix(path, GrepContextLinePrefix) &&
		!strings.HasPrefix(path, `"`) &&
		!strings.ContainsAny(path, " \t\n\r") &&
		grepSeparatorPairIndex(path, ':') < 0
}

func unquoteGrepPathToken(pathToken string) (path string, ok bool) {
	if strings.HasPrefix(pathToken, `"`) {
		path, err := strconv.Unquote(pathToken)
		if err != nil || path == "" || GrepDisplayPath(path) != pathToken {
			return "", false
		}
		return path, true
	}
	if !isCanonicalUnquotedGrepPath(pathToken) {
		return "", false
	}
	return pathToken, true
}

func parseGrepRequestLineNumber(rest string, separator byte) (lineNo, snippet string, ok bool) {
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 0 || end >= len(rest) || rest[end] != separator {
		return "", "", false
	}
	return rest[:end], rest[end+1:], true
}
