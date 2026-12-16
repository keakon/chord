package tooloutput

import "testing"

func TestParseGrepOutputLine(t *testing.T) {
	for _, tc := range []struct {
		line      string
		path      string
		isContext bool
		ok        bool
	}{
		{line: "a.go:12:func main() {", path: "a.go", ok: true},
		{line: "| a.go-11-// comment: see 3:4:5", isContext: true, ok: true},
		{line: "notes/2026-09-29-plan.md:3:first item", path: "notes/2026-09-29-plan.md", ok: true},
		{line: "| notes/2026-09-29-plan.md-4-second item", isContext: true, ok: true},
		{line: "| a.go-5-\tx := m[a:1:2]", isContext: true, ok: true},
		{line: `C:\src\a.go:7:x`, path: `C:\src\a.go`, ok: true},
		{line: "(showing first 120 matches within 12 KiB; narrow paths/includes/pattern for more precise results)"},
		{line: "Note: context_lines 50 exceeds the maximum of 20; using 20."},
		{line: "No matches found."},
	} {
		path, isContext, ok := ParseGrepOutputLine(tc.line)
		if path != tc.path || isContext != tc.isContext || ok != tc.ok {
			t.Fatalf("ParseGrepOutputLine(%q) = (%q, %v, %v), want (%q, %v, %v)", tc.line, path, isContext, ok, tc.path, tc.isContext, tc.ok)
		}
	}
}

func TestParseGrepMatchLinePreservesUnquotedSnippetSeparators(t *testing.T) {
	line := "file.go:1:see x:2:y"
	path, lineNo, snippet, ok := ParseGrepMatchLine(line)
	if !ok || path != "file.go" || lineNo != "1" || snippet != "see x:2:y" {
		t.Fatalf("ParseGrepMatchLine(%q) = (%q, %q, %q, %v)", line, path, lineNo, snippet, ok)
	}

	path = "src/long_directory:12:file.go"
	line = GrepDisplayPath(path) + ":1:hit:7:value"
	gotPath, lineNo, snippet, ok := ParseGrepMatchLine(line)
	if !ok || gotPath != path || lineNo != "1" || snippet != "hit:7:value" {
		t.Fatalf("quoted match = (%q, %q, %q, %v), want (%q, %q, %q, true)", gotPath, lineNo, snippet, ok, path, "1", "hit:7:value")
	}
}

func TestGrepDisplayPathPreservesColonNumericRawPath(t *testing.T) {
	const path = ":3:other.go"
	if got := GrepDisplayPath(path); got != path {
		t.Fatalf("GrepDisplayPath(%q) = %q, want original path", path, got)
	}
	gotPath, lineNo, snippet, ok := ParseGrepMatchLine(":1:foo.go:2:hit")
	if !ok || gotPath != ":1:foo.go" || lineNo != "2" || snippet != "hit" {
		t.Fatalf("ParseGrepMatchLine() = (%q, %q, %q, %v), want raw numeric-colon path", gotPath, lineNo, snippet, ok)
	}
}
