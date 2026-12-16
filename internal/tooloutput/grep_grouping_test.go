package tooloutput

import (
	"bytes"
	"strconv"
	"strings"
	"testing"
)

func TestGroupGrepOutputForRequestUsesCanonicalQuotedPathAndPreservesBytes(t *testing.T) {
	path := `dir/with spaces/a@@:12:"quoted".go`
	displayPath := GrepDisplayPath(path)
	raw := strings.Join([]string{
		displayPath + ":12:match includes other.go:7:value",
		displayPath + ":24:第二个命中 with UTF-8",
		displayPath + ":38:last match",
	}, "\n")

	grouped := GroupGrepOutputForRequest(raw)
	if len(grouped) >= len(raw) {
		t.Fatalf("grouped length = %d, want less than raw length %d", len(grouped), len(raw))
	}
	lines := strings.Split(grouped, "\n")
	if want := grepGroupedPathHeaderPrefix + strconv.Quote(path); lines[0] != want {
		t.Fatalf("header = %q, want %q", lines[0], want)
	}
	if lines[1] != ":12:match includes other.go:7:value" {
		t.Fatalf("first grouped match = %q", lines[1])
	}
	gotPath, ok := ParseGrepGroupedPathHeader(lines[0])
	if !ok || gotPath != path {
		t.Fatalf("header path = %q, ok=%v, want %q", gotPath, ok, path)
	}
	lineNo, snippet, isContext, ok := ParseGrepGroupedLine(gotPath, lines[1])
	if !ok || isContext || lineNo != "12" || snippet != "match includes other.go:7:value" {
		t.Fatalf("grouped match = (%q, %q, %v, %v)", lineNo, snippet, isContext, ok)
	}
	if got := GroupGrepOutputForRequest(grouped); got != grouped {
		t.Fatalf("grouping is not idempotent:\nfirst:\n%s\nsecond:\n%s", grouped, got)
	}
}

func TestGroupGrepOutputForRequestPreservesContextAndFooter(t *testing.T) {
	path := "dir/with spaces/result.go"
	displayPath := GrepDisplayPath(path)
	raw := strings.Join([]string{
		GrepContextLinePrefix + displayPath + "-10-context with source.go:8:value",
		displayPath + ":11:first match",
		GrepContextLinePrefix + displayPath + "-12-surrounding line",
		displayPath + ":13:second match",
		"(surrounding lines omitted; later matches have no context)",
	}, "\n")

	grouped := GroupGrepOutputForRequest(raw)
	lines := strings.Split(grouped, "\n")
	if lines[1] != "| -10-context with source.go:8:value" {
		t.Fatalf("grouped context = %q", lines[1])
	}
	if lines[len(lines)-1] != "(surrounding lines omitted; later matches have no context)" {
		t.Fatalf("footer changed: %q", lines[len(lines)-1])
	}
	for i, wantContext := range []bool{true, false, true, false} {
		_, _, isContext, ok := ParseGrepGroupedLine(path, lines[i+1])
		if !ok || isContext != wantContext {
			t.Fatalf("grouped line %d = %q, context=%v, ok=%v", i+1, lines[i+1], isContext, ok)
		}
	}
}

func TestGroupGrepOutputForRequestOnlyShortensStrictContiguousBlocks(t *testing.T) {
	short := "a.go:1:x\na.go:2:y"
	longPath := "a very long directory name/with a very long file name.go"
	longDisplay := GrepDisplayPath(longPath)
	longBlock := strings.Join([]string{
		longDisplay + ":1:first long matching line",
		longDisplay + ":2:second long matching line",
	}, "\n")
	raw := short + "\n" + longBlock
	grouped := GroupGrepOutputForRequest(raw)
	if !strings.HasPrefix(grouped, short+"\n") {
		t.Fatalf("short block changed:\n%s", grouped)
	}
	if !strings.Contains(grouped, grepGroupedPathHeaderPrefix+strconv.Quote(longPath)) {
		t.Fatalf("long block was not grouped:\n%s", grouped)
	}
}

func TestGroupGrepOutputForRequestDoesNotAllocateWhenGroupingCannotShrink(t *testing.T) {
	raw := "a.go:1:x\na.go:2:y"
	if allocations := testing.AllocsPerRun(100, func() {
		if got := GroupGrepOutputForRequest(raw); got != raw {
			t.Fatalf("short output changed: %q", got)
		}
	}); allocations != 0 {
		t.Fatalf("non-shrinking result allocated %.1f times per call, want 0", allocations)
	}
}

func TestGroupGrepOutputForRequestPreservesNonCanonicalAndAmbiguousLines(t *testing.T) {
	nonCanonical := strings.Join([]string{
		`"ordinary.go":1:first`,
		`"ordinary.go":2:second`,
	}, "\n")
	if got := GroupGrepOutputForRequest(nonCanonical); got != nonCanonical {
		t.Fatalf("noncanonical quoted path changed: %q", got)
	}
	ambiguous := "file.go:1:first\n| file.go-2-before-1-after\nfile.go:3:second"
	if got := GroupGrepOutputForRequest(ambiguous); got != ambiguous {
		t.Fatalf("ambiguous context changed:\n%s", got)
	}
	rawGroupedLine := "file.go:1:first\n| -13-text\nfile.go:2:second"
	if got := GroupGrepOutputForRequest(rawGroupedLine); got != rawGroupedLine {
		t.Fatalf("raw grouped-shaped context was consumed:\n%s", got)
	}
}

func TestGroupGrepOutputForRequestPreservesAmbiguousContextAssociation(t *testing.T) {
	path := "long/path/to/long_filename.go"
	ambiguousContext := "| " + path + "-10-before-2-middle-3-after"
	raw := strings.Join([]string{
		"| " + path + "-8-before first group",
		path + ":9:first match",
		path + ":10:second match",
		ambiguousContext,
		"| " + path + "-11-after second group",
		path + ":12:second match",
		path + ":13:third match",
	}, "\n")

	if _, ok := parseGrepContextLineForGrouping(ambiguousContext); ok {
		t.Fatal("fixture context line unexpectedly had an unambiguous association")
	}
	if got := GroupGrepOutputForRequest(raw); got != raw {
		t.Fatalf("ambiguous context changed the result:\n got: %q\nwant: %q", got, raw)
	}

	wantMatches := []string{"9", "10", "12", "13"}
	matchIndex := 0
	for _, line := range strings.Split(raw, "\n") {
		if strings.HasPrefix(line, GrepContextLinePrefix) {
			if line == ambiguousContext {
				continue
			}
			contextLine, ok := parseGrepContextLineForGrouping(line)
			if !ok || contextLine.pathToken != path {
				t.Fatalf("context association = (%q, %v), want %q", contextLine.pathToken, ok, path)
			}
			continue
		}
		gotPath, lineNo, _, ok := ParseGrepMatchLine(line)
		if !ok || gotPath != path || matchIndex >= len(wantMatches) || lineNo != wantMatches[matchIndex] {
			t.Fatalf("match association = (%q, %q, %v), want (%q, %q)", gotPath, lineNo, ok, path, wantMatches[matchIndex])
		}
		matchIndex++
	}
	if matchIndex != len(wantMatches) {
		t.Fatalf("matches = %d, want %d", matchIndex, len(wantMatches))
	}
}

func TestGroupGrepOutputForRequestPreservesAmbiguousUnquotedSeparators(t *testing.T) {
	for _, path := range []string{
		"src/long_directory:12:file.go",
		"file.go:1:see x",
		"dir:12:with space/result.go",
	} {
		raw := path + ":1:hit\n" + path + ":2:hit"
		if got := GroupGrepOutputForRequest(raw); got != raw {
			t.Fatalf("ambiguous unquoted matches changed:\n got: %q\nwant: %q", got, raw)
		}
	}

	displayPath := GrepDisplayPath("src/long_directory:12:file.go")
	quoted := displayPath + ":1:see x:2:y\n" + displayPath + ":2:second hit"
	want := grepGroupedPathHeaderPrefix + displayPath + "\n:1:see x:2:y\n:2:second hit"
	if got := GroupGrepOutputForRequest(quoted); got != want {
		t.Fatalf("grouped quoted matches = %q, want %q", got, want)
	}
}

func TestParseGrepGroupedLineAcceptsGroupedMatch(t *testing.T) {
	lineNo, snippet, isContext, ok := ParseGrepGroupedLine("file.go", ":12:hit")
	if !ok || isContext || lineNo != "12" || snippet != "hit" {
		t.Fatalf("grouped match parsed as (%q, %q, %v, %v)", lineNo, snippet, isContext, ok)
	}
}

func TestGroupGrepOutputForRequestPreservesGroupedSyntaxTail(t *testing.T) {
	path := "long/path/to/long_filename.go"
	for _, suffix := range []string{":9:opaque", "| -9-opaque"} {
		raw := path + ":1:a\n" + path + ":2:b\n" + suffix
		if got := GroupGrepOutputForRequest(raw); got != raw {
			t.Errorf("ambiguous suffix %q changed input:\n got: %q\nwant: %q", suffix, got, raw)
		}
	}
}

func TestGroupGrepOutputForRequestRejectsAmbiguousColonNumberPaths(t *testing.T) {
	raw := ":3:long/path/other.go:99:first match\n" +
		":3:long/path/other.go:100:second match"
	if got := GroupGrepOutputForRequest(raw); got != raw {
		t.Fatalf("grouped ambiguous colon-number paths:\n got: %q\nwant: %q", got, raw)
	}

	path := ":name/long_file.go"
	raw = path + ":1:first match\n" + path + ":2:second match"
	projected := GroupGrepOutputForRequest(raw)
	if projected == raw {
		t.Fatal("valid colon-name path was not grouped")
	}
	restored, err := restoreGrepGroupingForRoundTripTest(projected)
	if err != nil {
		t.Fatalf("restore colon-name path result: %v", err)
	}
	if !bytes.Equal([]byte(restored), []byte(raw)) {
		t.Fatalf("colon-name path round trip changed bytes:\n got: %q\nwant: %q", restored, raw)
	}
}

func TestGroupGrepOutputForRequestRoundTripsBytes(t *testing.T) {
	path := "long/path/to/long_filename.go"
	tests := []struct {
		name  string
		input string
	}{
		{
			name: "mixed line endings context and trailing newline",
			input: GrepContextLinePrefix + path + "-10-before\n" +
				path + ":11:" + strings.Repeat("long line ", 512) + "\r\n" +
				GrepContextLinePrefix + path + "-12-after\r\n" +
				path + ":13:final match\n",
		},
		{
			name: "long lines without trailing newline",
			input: path + ":1:" + strings.Repeat("λ", 32*1024) + "\n" +
				path + ":2:" + strings.Repeat("界", 32*1024),
		},
		{
			name:  "final newline",
			input: path + ":1:first\n" + path + ":2:second\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			projected := GroupGrepOutputForRequest(test.input)
			if projected == test.input {
				t.Fatal("fixture was not grouped")
			}
			if len(projected) >= len(test.input) {
				t.Fatalf("projected byte length = %d, want less than %d", len(projected), len(test.input))
			}
			restored, err := restoreGrepGroupingForRoundTripTest(projected)
			if err != nil {
				t.Fatalf("restore projected result: %v", err)
			}
			if !bytes.Equal([]byte(restored), []byte(test.input)) {
				t.Fatalf("round trip changed bytes:\n got: %q\nwant: %q", restored, test.input)
			}
		})
	}
}

func TestGroupGrepOutputForRequestRoundTripsAtAtPathWithoutChangingDisplay(t *testing.T) {
	path := "long/path/to/file@@name.go"
	if got := GrepDisplayPath(path); got != path {
		t.Fatalf("raw display path = %q, want unchanged %q", got, path)
	}
	input := path + ":1:first match\n" + path + ":2:second match"
	projected := GroupGrepOutputForRequest(input)
	if !strings.HasPrefix(projected, grepGroupedPathHeaderPrefix+strconv.Quote(path)+"\n") {
		t.Fatalf("group header did not quote the path exactly once: %q", projected)
	}
	restored, err := restoreGrepGroupingForRoundTripTest(projected)
	if err != nil {
		t.Fatalf("restore projected result: %v", err)
	}
	if !bytes.Equal([]byte(restored), []byte(input)) {
		t.Fatalf("round trip changed bytes:\n got: %q\nwant: %q", restored, input)
	}
}

type grepGroupingTestLine struct {
	text string
	eol  string
}

func restoreGrepGroupingForRoundTripTest(content string) (string, error) {
	lines := splitGrepGroupingTestLines(content)
	var restored strings.Builder
	restored.Grow(len(content))
	for i := 0; i < len(lines); {
		path, isHeader := ParseGrepGroupedPathHeader(lines[i].text)
		if !isHeader {
			restored.WriteString(lines[i].text)
			restored.WriteString(lines[i].eol)
			i++
			continue
		}

		start := i + 1
		hits := 0
		for i = start; i < len(lines); i++ {
			_, _, isContext, ok := ParseGrepGroupedLine(path, lines[i].text)
			if !ok {
				break
			}
			if !isContext {
				hits++
			}
		}
		if i-start < 2 || hits == 0 {
			return "", strconv.ErrSyntax
		}
		displayPath := GrepDisplayPath(path)
		for _, line := range lines[start:i] {
			lineNo, snippet, isContext, _ := ParseGrepGroupedLine(path, line.text)
			if isContext {
				restored.WriteString(GrepContextLinePrefix)
				restored.WriteString(displayPath)
				restored.WriteByte('-')
			} else {
				restored.WriteString(displayPath)
				restored.WriteByte(':')
			}
			restored.WriteString(lineNo)
			if isContext {
				restored.WriteByte('-')
			} else {
				restored.WriteByte(':')
			}
			restored.WriteString(snippet)
			restored.WriteString(line.eol)
		}
	}
	return restored.String(), nil
}

func splitGrepGroupingTestLines(content string) []grepGroupingTestLine {
	lines := make([]grepGroupingTestLine, 0, strings.Count(content, "\n")+1)
	for start := 0; start < len(content); {
		offset := strings.IndexByte(content[start:], '\n')
		if offset < 0 {
			lines = append(lines, grepGroupingTestLine{text: content[start:]})
			break
		}
		end := start + offset
		lines = append(lines, grepGroupingTestLine{text: content[start:end], eol: "\n"})
		start = end + 1
	}
	return lines
}

func TestGroupGrepOutputForRequestPreservesCRLFAndInvalidInput(t *testing.T) {
	path := "目录/long result.go"
	displayPath := GrepDisplayPath(path)
	raw := displayPath + ":1:α\r\n" + displayPath + ":2:β\r\n"
	grouped := GroupGrepOutputForRequest(raw)
	if !strings.HasSuffix(grouped, "\r\n") {
		t.Fatalf("CRLF ending was not preserved: %q", grouped)
	}
	if strings.Contains(grouped, "\n\n") {
		t.Fatalf("grouped CRLF output contains an extra blank line: %q", grouped)
	}
	if got := GroupGrepOutputForRequest("@@ not a valid quoted path\nnot grep output"); got != "@@ not a valid quoted path\nnot grep output" {
		t.Fatalf("invalid input changed: %q", got)
	}
}

func TestParseGrepGroupedLineRejectsMalformedLines(t *testing.T) {
	for _, line := range []string{"", "12:text", "| -text", "| -1:text", ":-1:text"} {
		if _, _, _, ok := ParseGrepGroupedLine("file.go", line); ok {
			t.Fatalf("malformed grouped line %q parsed successfully", line)
		}
	}
	if _, ok := ParseGrepGroupedPathHeader(`@@ "file.go" trailing`); ok {
		t.Fatal("header with trailing bytes parsed successfully")
	}
}
