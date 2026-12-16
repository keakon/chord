package tooloutput

import (
	"strconv"
	"strings"
)

// GrepContextLinePrefix distinguishes excerpts from hits even when file text
// contains a path:line:text fragment. Paths that begin with it are quoted.
const GrepContextLinePrefix = "| "

// ParseGrepOutputLine classifies the output without guessing from file text.
func ParseGrepOutputLine(line string) (path string, isContext, ok bool) {
	if strings.HasPrefix(line, GrepContextLinePrefix) {
		return "", true, true
	}
	path, _, _, ok = ParseGrepMatchLine(line)
	return path, false, ok
}

// ParseGrepMatchLine parses a match for both display and request reduction.
// Quoted paths escape ambiguous separators and whitespace; surrounding lines
// are never evidence of a match.
func ParseGrepMatchLine(line string) (path, lineNo, snippet string, ok bool) {
	if strings.HasPrefix(line, GrepContextLinePrefix) {
		return "", "", "", false
	}
	rest := line
	if strings.HasPrefix(line, "\"") {
		quoted, err := strconv.QuotedPrefix(line)
		if err != nil {
			return "", "", "", false
		}
		path, err = strconv.Unquote(quoted)
		if err != nil || path == "" {
			return "", "", "", false
		}
		rest = line[len(quoted):]
	} else {
		at := grepSeparatorPairIndex(line, ':')
		if at < 1 {
			return "", "", "", false
		}
		path, rest = line[:at], line[at:]
	}
	if len(rest) < 3 || rest[0] != ':' {
		return "", "", "", false
	}
	end := 1
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 1 || end >= len(rest) || rest[end] != ':' {
		return "", "", "", false
	}
	return path, rest[1:end], rest[end+1:], true
}

// GrepDisplayPath quotes paths when their contents could be confused with
// the grep result separators.
func GrepDisplayPath(path string) string {
	if strings.HasPrefix(path, GrepContextLinePrefix) || strings.HasPrefix(path, "\"") ||
		strings.ContainsAny(path, " \t\n\r") || grepSeparatorPairIndex(path, ':') >= 0 {
		return strconv.Quote(path)
	}
	return path
}

// grepSeparatorPairIndex returns the index of the first sep that follows a
// non-empty prefix and encloses a run of digits (sep digits sep), or -1.
func grepSeparatorPairIndex(line string, sep byte) int {
	for i := 1; i < len(line); i++ {
		if line[i] != sep {
			continue
		}
		j := i + 1
		for j < len(line) && line[j] >= '0' && line[j] <= '9' {
			j++
		}
		if j > i+1 && j < len(line) && line[j] == sep {
			return i
		}
	}
	return -1
}
