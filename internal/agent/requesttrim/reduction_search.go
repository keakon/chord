package requesttrim

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/keakon/chord/internal/texttruncate"
	"github.com/keakon/chord/internal/tooloutput"
	"github.com/keakon/chord/internal/tools"
)

// LooksLikeSearchResult recognizes search-result shapes in tool output.
func LooksLikeSearchResult(ctx Context) bool {
	switch ctx.ToolName {
	case tools.NameGrep, tools.NameGlob:
		return true
	default:
		return looksLikeSearchResultContent(ctx.Content)
	}
}

func looksLikeSearchResultContent(content string) bool {
	matches := 0
	checked := 0
	forEachLine(content, func(line string) bool {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			return true
		}
		checked++
		if _, _, _, ok := parseSearchResultLine(trimmed); ok {
			matches++
		}
		if matches >= 2 {
			return false
		}
		if checked >= 24 {
			return false
		}
		return true
	})
	return matches >= 2
}

func countSearchResultMatches(content string) int {
	matches := 0
	forEachLine(content, func(line string) bool {
		if _, _, _, ok := parseSearchResultLine(line); ok {
			matches++
		}
		return true
	})
	return matches
}

func parseSearchResultLine(line string) (path, lineNo, snippet string, ok bool) {
	trimmed := strings.TrimSpace(line)
	path, lineNo, snippet, ok = tooloutput.ParseGrepMatchLine(trimmed)
	if !ok || !strings.HasPrefix(trimmed, "\"") && !looksLikeSearchResultPath(path) {
		return "", "", "", false
	}
	return path, lineNo, strings.TrimSpace(snippet), true
}

// looksLikeSearchResultPath rejects the `path` half of a `path:line:text`
// candidate when it cannot plausibly be a file path. Without it a timestamped
// log line — `12:34:56 INFO ...`, or `2026-09-06 12:34:56 ...` — parses as a
// hit at line 34 of a file named "12", two such lines make the whole output
// look like a search result, and the summary then asserts a match count and a
// preserved query for output that never was a search.
func looksLikeSearchResultPath(path string) bool {
	if path == "" || strings.ContainsAny(path, " \t") {
		return false
	}
	digitsOnly := true
	for i := 0; i < len(path); i++ {
		if !isASCIIDigit(path[i]) {
			digitsOnly = false
			break
		}
	}
	if digitsOnly {
		return false
	}
	// Real hits name a file: either a directory component or an extension.
	return strings.ContainsAny(path, "/\\.")
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isCanonicalRawGrepPath(line, path string) bool {
	return path != "" && strings.HasPrefix(line, tooloutput.GrepDisplayPath(path)+":")
}

func reduceSearchLikeOutputSummary(ctx Context) string {
	toolName := ToolNameOrUnknown(ctx.ToolName)
	snippetLines, matches := summarizeSearchResultLocations(ctx, searchSummaryByteBudget)
	if len(snippetLines) == 0 && ctx.ToolName != tools.NameGrep {
		snippetLines = summarizeSearchResultLines(ctx.Content, 6)
	}
	if len(snippetLines) == 0 {
		snippetLines = []string{"- (no preserved matches)"}
	}
	scope := reduceSearchScope(ctx)
	return fmt.Sprintf("[Older %s results summarized for this request to save context; %s; matches=%d]\n%s", toolName, scope, matches, strings.Join(snippetLines, "\n"))
}

const (
	// searchSummaryByteBudget bounds the location listing of a reduced search
	// result. Within it every matched file keeps its line numbers: the
	// path:line list — not the snippets — is what a multi-site task acts on,
	// and session data shows >3000B search outputs carry ~75 matches at the
	// median, which fits comfortably as locations but not as snippet groups.
	searchSummaryByteBudget          = 1400
	searchSummaryMaxLinesPerFile     = 8
	searchSummarySnippetGroups       = 3
	searchSummaryMaxGrepWarningBytes = 240
)

func isGrepLiteralFallbackNote(line string) bool {
	return strings.HasPrefix(line, "Note: pattern \"") &&
		strings.HasSuffix(line, " was invalid regex; searched as literal text.") ||
		strings.HasPrefix(line, "Note: patterns \"") &&
			strings.HasSuffix(line, " were invalid regex; searched as literal text.")
}

func boundedGrepLiteralFallbackNote(note string, maxBytes int) string {
	const truncated = "Note: invalid regex; searched as literal text (pattern truncated)."
	if len(note) > searchSummaryMaxGrepWarningBytes || len(note)+2 > maxBytes || !utf8.ValidString(note) {
		note = truncated
	}
	if len(note)+2 > maxBytes {
		return ""
	}
	return "- " + note
}

func compactSearchLocationLine(group searchLocationGroup, maxBytes int) (string, int) {
	path := normalizedSearchSummaryText(group.path)
	basename := path
	hasDirectory := false
	if at := strings.LastIndexAny(path, `/\`); at >= 0 {
		basename = path[at+1:]
		hasDirectory = basename != ""
	}
	appendLine := func(shown int) (string, int) {
		suffix := ": " + strings.Join(group.lines[:shown], ", ")
		if omitted := group.matches - shown; omitted > 0 {
			suffix += fmt.Sprintf(" (+%d more)", omitted)
		}
		pathBytes := maxBytes - len("- ") - len(suffix)
		if pathBytes < 0 {
			return "", 0
		}
		compactPath := compactSearchSummaryPath(path, pathBytes)
		if hasDirectory && len(path) > pathBytes {
			if len(basename)+len("…") > pathBytes || !strings.HasSuffix(compactPath, basename) {
				return "", 0
			}
		}
		line := "- " + compactPath + suffix
		if len(line) <= maxBytes {
			return line, group.matches
		}
		return "", 0
	}
	for shown := len(group.lines); shown > 0; shown-- {
		if line, represented := appendLine(shown); line != "" {
			return line, represented
		}
	}
	return "", 0
}

type searchLocationGroup struct {
	path    string
	lines   []string
	matches int
	snippet string
}

// summarizeSearchResultLocations renders search output as a location-first
// listing: every matched path with its line numbers (capped per file), the
// first few groups keeping one snippet as a content reminder, all within
// byteBudget. Only non-grep listings (glob, rg -l) count plain lines as
// results when no locations were found. Counts include omitted matches.
func summarizeSearchResultLocations(ctx Context, byteBudget int) ([]string, int) {
	if byteBudget <= 0 {
		return nil, 0
	}
	groups := make([]searchLocationGroup, 0)
	groupByPath := make(map[string]int)
	var plain []string
	plainTotal := 0
	totalMatches := 0
	var warning string
	addMatch := func(path, lineNo, snippet string) {
		totalMatches++
		idx, seen := groupByPath[path]
		if !seen {
			idx = len(groups)
			groupByPath[path] = idx
			g := searchLocationGroup{path: path}
			// Only the leading snippet groups ever render their snippet;
			// building one per path is wasted allocation on large outputs.
			if idx < searchSummarySnippetGroups {
				g.snippet = TextSnippet(snippet, 100)
			}
			groups = append(groups, g)
		}
		g := &groups[idx]
		g.matches++
		if len(g.lines) < searchSummaryMaxLinesPerFile && (len(g.lines) == 0 || g.lines[len(g.lines)-1] != lineNo) {
			g.lines = append(g.lines, lineNo)
		}
	}
	var groupPath string
	rejectAmbiguousGroupedRows := false
	forEachLine(ctx.Content, func(line string) bool {
		if ctx.ToolName == tools.NameGrep {
			if path, ok := tooloutput.ParseGrepGroupedPathHeader(line); ok {
				groupPath = path
				rejectAmbiguousGroupedRows = false
				return true
			}
			if groupPath != "" {
				if lineNo, snippet, context, ok := tooloutput.ParseGrepGroupedLine(groupPath, line); ok {
					if !context {
						addMatch(groupPath, lineNo, strings.TrimSpace(snippet))
					}
					return true
				}
				// Even a blank line ends the run. Reconsider this line on its own.
				groupPath = ""
				rejectAmbiguousGroupedRows = true
			}
			if strings.HasPrefix(strings.TrimSpace(line), "@@") {
				rejectAmbiguousGroupedRows = true
			}
			if strings.HasPrefix(line, tooloutput.GrepContextLinePrefix) {
				return true
			}
			path, lineNo, snippet, rawMatch := tooloutput.ParseGrepMatchLine(line)
			canonicalRawMatch := rawMatch && isCanonicalRawGrepPath(line, path)
			// Built-in grep quotes paths with spaces and can return bare names
			// such as Makefile. A pathless grouped match has no file path to
			// recover, so do not reparse its snippet as one.
			if rejectAmbiguousGroupedRows {
				if _, _, _, detached := tooloutput.ParseGrepGroupedLine("requesttrim", line); detached {
					ambiguousColonPath := strings.HasPrefix(path, ":") && strings.Contains(path[1:], ":")
					if !canonicalRawMatch || ambiguousColonPath {
						return true
					}
				}
			}
			if canonicalRawMatch {
				rejectAmbiguousGroupedRows = false
				addMatch(path, lineNo, strings.TrimSpace(snippet))
				return true
			}
		} else if path, lineNo, snippet, ok := parseSearchResultLine(line); ok {
			addMatch(path, lineNo, snippet)
			return true
		}
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			if ctx.ToolName == tools.NameGrep && isGrepLiteralFallbackNote(trimmed) {
				if warning == "" {
					warning = boundedGrepLiteralFallbackNote(trimmed, byteBudget)
					if warning != "" {
						return true
					}
				}
				plainTotal++
				return true
			}
			plainTotal++
			if len(plain) < 64 {
				plain = append(plain, TextSnippet(trimmed, SummaryLineSnippetChars))
			}
		}
		return true
	})
	// Count a separator per line except the first. Keep the warning outside
	// the removable prefix of locations so it never counts as a file.
	out := make([]string, 0, min(len(groups)+len(plain)+2, 32))
	used := -1
	if warning != "" {
		out = append(out, warning)
		used = len(warning)
	}
	start := len(out)
	appendLine := func(line string) bool {
		if used+len(line)+1 > byteBudget {
			return false
		}
		out = append(out, line)
		used += len(line) + 1
		return true
	}
	removeLast := func() {
		used -= len(out[len(out)-1]) + 1
		out = out[:len(out)-1]
	}
	if len(groups) == 0 {
		if ctx.ToolName != tools.NameGrep {
			totalMatches = plainTotal
		}
		for _, line := range plain {
			if !appendLine("- " + strings.ReplaceAll(line, "\n", " ")) {
				break
			}
		}
		for omitted := plainTotal - (len(out) - start); omitted > 0; omitted++ {
			if appendLine(fmt.Sprintf("- ... (+%d lines omitted) ...", omitted)) || len(out) == start {
				break
			}
			removeLast()
		}
		return out, totalMatches
	}
	renderedMatches := 0
	for i := range groups {
		g := &groups[i]
		representedMatches := g.matches
		line := "- " + normalizedSearchSummaryText(g.path) + ": " + strings.Join(g.lines, ", ")
		if extra := g.matches - len(g.lines); extra > 0 {
			line += fmt.Sprintf(" (+%d more)", extra)
		}
		if g.snippet != "" {
			line += " — " + normalizedSearchSummaryText(g.snippet)
		}
		if i == 0 && used+len(line)+1 > byteBudget {
			line, representedMatches = compactSearchLocationLine(*g, byteBudget-used-1)
		}
		if line == "" || !appendLine(line) {
			break
		}
		renderedMatches += representedMatches
	}
	// Account for non-match lines such as a tool-level truncation notice.
	otherLinesNote := ""
	if plainTotal > 0 {
		otherLinesNote = fmt.Sprintf(", %d other lines", plainTotal)
	}
	for {
		renderedGroups := len(out) - start
		omittedFiles := len(groups) - renderedGroups
		if omittedFiles == 0 && plainTotal == 0 {
			return out, totalMatches
		}
		var marker string
		if omittedFiles > 0 {
			marker = fmt.Sprintf("- ... (+%d files, %d matches%s omitted) ...", omittedFiles, totalMatches-renderedMatches, otherLinesNote)
		} else {
			marker = fmt.Sprintf("- ... (+%d other lines omitted) ...", plainTotal)
		}
		if appendLine(marker) || renderedGroups == 0 {
			return out, totalMatches
		}
		removeLast()
		renderedMatches -= groups[renderedGroups-1].matches
	}
}

func reduceSearchScope(ctx Context) string {
	switch ctx.ToolName {
	case tools.NameGrep:
		var parsed struct {
			Pattern  string   `json:"pattern"`
			Paths    []string `json:"paths"`
			Includes []string `json:"includes"`
		}
		_ = json.Unmarshal([]byte(ctx.Meta.Args), &parsed)
		paths := reduceSearchList(parsed.Paths, ".")
		includes := reduceSearchList(parsed.Includes, "")
		return fmt.Sprintf("pattern=%q paths=%q includes=%q", strings.TrimSpace(parsed.Pattern), paths, includes)
	case tools.NameGlob:
		var parsed struct {
			Patterns []string `json:"patterns"`
			Path     string   `json:"path"`
		}
		_ = json.Unmarshal([]byte(ctx.Meta.Args), &parsed)
		path := strings.TrimSpace(parsed.Path)
		if path == "" {
			path = "."
		}
		return fmt.Sprintf("patterns=%q path=%q", reduceSearchList(parsed.Patterns, ""), path)
	default:
		return "query preserved"
	}
}

func reduceSearchList(values []string, fallback string) string {
	parts := make([]string, 0, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			parts = append(parts, value)
		}
	}
	if len(parts) == 0 {
		return fallback
	}
	return strings.Join(parts, ",")
}

type searchSummaryGroup struct {
	Path    string
	Matches []string
}

func boundedSearchSummaryText(value string, maxBytes int) string {
	value = normalizedSearchSummaryText(value)
	if len(value) <= maxBytes {
		return value
	}
	if maxBytes <= len("…") {
		return texttruncate.Bytes(value, maxBytes)
	}
	return texttruncate.Bytes(value, maxBytes-len("…")) + "…"
}

func normalizedSearchSummaryText(value string) string {
	value = strings.ReplaceAll(strings.ReplaceAll(value, "\r", " "), "\n", " ")
	return strings.ToValidUTF8(value, "\uFFFD")
}

func compactSearchSummaryPath(path string, maxBytes int) string {
	path = normalizedSearchSummaryText(path)
	if len(path) <= maxBytes {
		return path
	}
	if maxBytes <= len("…") {
		return texttruncate.Bytes(path, maxBytes)
	}
	base := path
	if at := strings.LastIndexAny(path, `/\`); at >= 0 {
		base = path[at+1:]
	}
	if len(base)+len("…") <= maxBytes {
		prefixBytes := maxBytes - len(base) - len("…")
		return texttruncate.Bytes(path, prefixBytes) + "…" + base
	}
	return boundedSearchSummaryText(path, maxBytes)
}

func renderSearchSummaryGroup(group searchSummaryGroup, maxBytes, omittedFiles int) string {
	omission := ""
	if omittedFiles > 0 {
		omission = fmt.Sprintf("; ... (+%d files)", omittedFiles)
	}
	type matchParts struct {
		lineNo  string
		snippet string
	}
	matches := make([]matchParts, 0, len(group.Matches))
	fixedBytes := len("- ") + len(": ") + len(omission)
	for _, match := range group.Matches {
		lineNo, snippet, ok := strings.Cut(match, ": ")
		if !ok {
			lineNo, snippet = match, ""
		}
		matches = append(matches, matchParts{lineNo: lineNo, snippet: snippet})
		fixedBytes += len(lineNo)
		if snippet != "" {
			fixedBytes += len(": ")
		}
	}
	if len(matches) > 1 {
		fixedBytes += (len(matches) - 1) * len("; ")
	}
	pathAndSnippetsBudget := maxBytes - fixedBytes
	if pathAndSnippetsBudget < 0 {
		pathAndSnippetsBudget = 0
	}
	pathBudget := min(len(group.Path), max(32, pathAndSnippetsBudget/2))
	pathBudget = min(pathBudget, pathAndSnippetsBudget)
	path := compactSearchSummaryPath(group.Path, pathBudget)
	snippetsBudget := max(0, pathAndSnippetsBudget-len(path))
	var renderedMatches strings.Builder
	for i, match := range matches {
		if i > 0 {
			renderedMatches.WriteString("; ")
		}
		renderedMatches.WriteString(match.lineNo)
		if match.snippet == "" || snippetsBudget == 0 {
			continue
		}
		remainingMatches := len(matches) - i
		perSnippet := snippetsBudget / remainingMatches
		snippet := boundedSearchSummaryText(match.snippet, perSnippet)
		if snippet == "" {
			continue
		}
		renderedMatches.WriteString(": ")
		renderedMatches.WriteString(snippet)
		snippetsBudget -= len(snippet) + len(": ")
	}
	line := "- " + path + ": " + renderedMatches.String() + omission
	return boundedSearchSummaryText(line, maxBytes)
}

func summarizeSearchResultLines(content string, limit int) []string {
	if limit <= 0 {
		return nil
	}
	var warning string
	groups := make([]searchSummaryGroup, 0)
	groupByPath := make(map[string]int)
	fallback := make([]string, 0, limit)
	forEachLine(content, func(line string) bool {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			return true
		}
		if isGrepLiteralFallbackNote(trimmed) {
			if warning == "" {
				warning = boundedGrepLiteralFallbackNote(trimmed, searchSummaryByteBudget)
			}
			return true
		}
		path, lineNo, snippet, ok := parseSearchResultLine(trimmed)
		if !ok {
			if len(fallback) < limit {
				fallback = append(fallback, renderSummaryLine(trimmed))
			}
			return true
		}
		idx, ok := groupByPath[path]
		if !ok {
			idx = len(groups)
			groupByPath[path] = idx
			groups = append(groups, searchSummaryGroup{Path: path})
		}
		if len(groups[idx].Matches) < 2 {
			groups[idx].Matches = append(groups[idx].Matches, fmt.Sprintf("%s: %s", lineNo, TextSnippet(snippet, 140)))
		}
		return true
	})
	out := make([]string, 0, min(limit, len(groups)+len(fallback)+1))
	if warning != "" {
		out = append(out, warning)
		limit--
	}
	if len(groups) == 0 {
		if limit <= 0 {
			return out
		}
		count := min(len(fallback), limit)
		remaining := searchSummaryByteBudget - len(strings.Join(out, "\n"))
		if len(out) > 0 {
			remaining--
		}
		for i := 0; i < count; i++ {
			lineBudget := (remaining - (count - i - 1)) / (count - i)
			line := boundedSearchSummaryText(fallback[i], lineBudget)
			if line == "" {
				break
			}
			out = append(out, line)
			remaining -= len(line) + 1
		}
		return out
	}
	count := min(len(groups), limit)
	if count <= 0 {
		return out
	}
	budgetForGroups := searchSummaryByteBudget - len(strings.Join(out, "\n"))
	if len(out) > 0 {
		budgetForGroups--
	}
	groupLineBudget := (budgetForGroups - (count - 1)) / count
	for i := 0; i < count; i++ {
		omitted := 0
		if i == count-1 {
			omitted = len(groups) - count
		}
		out = append(out, renderSearchSummaryGroup(groups[i], groupLineBudget, omitted))
	}
	return out
}
