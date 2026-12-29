package tui

import (
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/keakon/lipgloss/v2"
	uv "github.com/keakon/ultraviolet"
	"github.com/keakon/x/ansi"

	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/tui/markdownrender"
	"github.com/keakon/chord/internal/tui/syntax"
	"github.com/keakon/chord/internal/tui/terminaltext"
	uitheme "github.com/keakon/chord/internal/tui/theme"
)

var osc8Regex = regexp.MustCompile(`\x1b\]8;[^\x07\x1b]*(?:\x07|\x1b\\)`)

func stripOSC8(s string) string {
	return osc8Regex.ReplaceAllString(s, "")
}

func TestContainsMarkdownTable(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    bool
	}{
		{name: "plain prose", content: "streaming text without table syntax", want: false},
		{name: "pipe without delimiter", content: "left | right\nplain text", want: false},
		{name: "delimiter without pipe", content: "heading\n---", want: false},
		{name: "table", content: "Name | Value\n--- | ---\nA | B", want: true},
		{name: "fenced code", content: "```md\nName | Value\n--- | ---\n```", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := containsMarkdownTable(tt.content); got != tt.want {
				t.Fatalf("containsMarkdownTable(%q) = %v, want %v", tt.content, got, tt.want)
			}
		})
	}
}

func TestPreprocessThinkingMarkdown_GluedBoldSection(t *testing.T) {
	in := "That works properly too.**Planning image rendering**"
	got := preprocessThinkingMarkdown(in)
	if !strings.Contains(got, "too.\n\n**Planning") {
		t.Fatalf("expected paragraph break before glued ** header, got %q", got)
	}
	if strings.Contains(got, "too.**Planning") {
		t.Fatalf("glue should be split, got %q", got)
	}
}

func TestPreprocessThinkingMarkdown_GluedHeadingAfterHeading(t *testing.T) {
	in := "**First section****Second section**"
	want := "**First section**\n\n**Second section**"
	if got := preprocessThinkingMarkdown(in); got != want {
		t.Fatalf("expected a paragraph break between glued headings, got %q", got)
	}
}

func TestPreprocessThinkingMarkdown_ThreeGluedHeadings(t *testing.T) {
	in := "**First****Second****Third**"
	want := "**First**\n\n**Second**\n\n**Third**"
	if got := preprocessThinkingMarkdown(in); got != want {
		t.Fatalf("expected every glued heading on its own paragraph, got %q", got)
	}
}

func TestPreprocessThinkingMarkdown_PunctuationBeforeBold(t *testing.T) {
	in := "which is great!**Considering placements**"
	got := preprocessThinkingMarkdown(in)
	if strings.Contains(got, "great!**Considering") {
		t.Fatalf("expected break after !, got %q", got)
	}
	if !strings.Contains(got, "great!\n\n**Considering") {
		t.Fatalf("want newline before **, got %q", got)
	}
}

func TestPreprocessThinkingMarkdown_NoSplitInlineLowercaseBold(t *testing.T) {
	in := "use the **bold** emphasis here"
	got := preprocessThinkingMarkdown(in)
	if got != in {
		t.Fatalf("inline lowercase bold should stay intact, got %q", got)
	}
}

func TestPreprocessThinkingMarkdown_CJKHeaderStart(t *testing.T) {
	in := "Done.**Implementation notes**"
	got := preprocessThinkingMarkdown(in)
	if !strings.Contains(got, "\n\n**Implementation") {
		t.Fatalf("expected break before glued bold heading, got %q", got)
	}
}

func TestPreprocessThinkingMarkdown_CJKGluedHeader(t *testing.T) {
	in := "测试**规划任务**"
	got := preprocessThinkingMarkdown(in)
	if !strings.Contains(got, "\n\n**规划") {
		t.Fatalf("expected break before CJK-glued bold heading, got %q", got)
	}
}

func TestPreprocessThinkingMarkdown_NoBoldFastPath(t *testing.T) {
	in := "plain thinking without any emphasis"
	if got := preprocessThinkingMarkdown(in); got != in {
		t.Fatalf("text without ** must be returned unchanged, got %q", got)
	}
}

func TestPreprocessThinkingMarkdown_AlreadySeparated(t *testing.T) {
	in := "**Planning**\n\nBody text."
	got := preprocessThinkingMarkdown(in)
	if got != in {
		t.Fatalf("well-formed markdown should be unchanged, got %q", got)
	}
}

func TestPreprocessThinkingMarkdown_SingleNewlineBeforeBoldSection(t *testing.T) {
	// GPT reasoning summaries often separate a section title from the previous
	// paragraph with a lone newline, which is only a soft break in CommonMark.
	in := "without over-complicating the caller's job.\n**Clarifying job completion handling**\n\nBody."
	got := preprocessThinkingMarkdown(in)
	if !strings.Contains(got, "job.\n\n**Clarifying") {
		t.Fatalf("expected lone newline promoted to a paragraph break, got %q", got)
	}
	if strings.Contains(got, "job.\n**Clarifying") {
		t.Fatalf("soft break should be replaced, got %q", got)
	}
}

func TestPreprocessThinkingMarkdown_DoesNotTouchBlankLineSeparated(t *testing.T) {
	in := "job.\n\n**Clarifying**\n\nBody."
	got := preprocessThinkingMarkdown(in)
	if got != in {
		t.Fatalf("already blank-line separated section should be unchanged, got %q", got)
	}
}

func TestPreprocessThinkingMarkdown_RepeatedCallReturnsSameResult(t *testing.T) {
	in := "**First section****Second section**"
	first := preprocessThinkingMarkdown(in)
	second := preprocessThinkingMarkdown(in)
	if first != second {
		t.Fatalf("repeated calls diverged: %q vs %q", first, second)
	}
	if want := "**First section**\n\n**Second section**"; first != want {
		t.Fatalf("preprocessThinkingMarkdown(%q) = %q, want %q", in, first, want)
	}
}

func TestThinkingContentIsPlaceholder(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    bool
	}{
		{name: "bare heading", content: "**Planning job quiet duration display**", want: true},
		{name: "heading with trailing newlines", content: "**Planning**\n\n", want: true},
		{name: "heading with empty html comment", content: "**Planning configuration reading**\n\n<!-- -->", want: true},
		{name: "heading with multiple empty comments", content: "**Planning**\n<!-- -->\n<!--\n\t -->", want: true},
		{name: "body between comments", content: "**Planning**\n<!-- -->\nI need to check the caller.\n<!-- -->", want: false},
		{name: "nonempty comment", content: "**Planning**\n<!-- additional context -->", want: false},
		{name: "CJK heading at rune limit", content: "**" + strings.Repeat("文", thinkingPlaceholderMaxLen-4) + "**", want: true},
		{name: "CJK heading over rune limit", content: "**" + strings.Repeat("文", thinkingPlaceholderMaxLen-3) + "**", want: false},
		{name: "heading with prose body", content: "**Planning**\n\nI need to check the caller.", want: false},
		{name: "plain prose", content: "I need to check the caller.", want: false},
		{name: "empty", content: "", want: false},
		{name: "bold sentence", content: "**I should check the tests first.**", want: false},
		{name: "note label", content: "**Note:**", want: false},
		{name: "two bold spans", content: "**Planning** **Scope**", want: false},
		{name: "over-long bold line", content: "**" + strings.Repeat("Very Long Section Heading ", 12) + "**", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := thinkingContentIsPlaceholder(tt.content); got != tt.want {
				t.Fatalf("thinkingContentIsPlaceholder(%q) = %v, want %v", tt.content, got, tt.want)
			}
		})
	}
}

func TestRenderThinkingMarkdown_SectionTitlesOwnParagraph(t *testing.T) {
	ApplyTheme(uitheme.Default())
	// The first title is glued to the preceding sentence, the second rides a lone
	// newline; both must end up on their own line instead of merging into the
	// paragraph before them.
	in := "First paragraph.**Planning job wait outcomes**\n\nBody one.\n**Clarifying job completion handling**\n\nBody two."
	lines := contentMarkdown.Render(preprocessThinkingMarkdown(in), 200)
	for _, title := range []string{"Planning job wait outcomes", "Clarifying job completion handling"} {
		found := false
		for _, line := range lines {
			plain := strings.TrimSpace(terminaltext.StripANSI(line))
			if plain == title {
				found = true
				break
			}
			if strings.Contains(plain, title) {
				t.Fatalf("title %q merged into %q", title, plain)
			}
		}
		if !found {
			t.Fatalf("title %q not rendered on its own line:\n%s", title, strings.Join(lines, "\n"))
		}
	}
}

func TestRenderThinkingHeadingOnlyRendersNothing(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{Type: BlockThinking, Content: "**Planning job quiet duration display**"}
	if lines := block.Render(80, ""); len(lines) != 0 {
		t.Fatalf("heading-only thinking should render nothing, got %q", lines)
	}
}

func TestStyleRenderedThinkingLines_ParagraphTitles(t *testing.T) {
	mdLines := []string{"line-a", "", "line-b"}
	out := styleRenderedThinkingLines(mdLines)
	if len(out) != 3 {
		t.Fatalf("len=%d want 3", len(out))
	}
	if !strings.Contains(out[0], "line-a") {
		t.Fatalf("first line missing: %q", out[0])
	}
	if out[1] != "" {
		t.Fatalf("blank line preserved, got %q", out[1])
	}
	if !strings.Contains(out[2], "line-b") {
		t.Fatalf("second para first line: %q", out[2])
	}
}

func TestStyleRenderedThinkingLinesItalicPreservesCJKWidth(t *testing.T) {
	ApplyTheme(uitheme.Default())
	mdLines := []string{"Thinking...", "Validate the cache next"}
	out := styleRenderedThinkingLines(mdLines)
	if len(out) != len(mdLines) {
		t.Fatalf("len=%d want %d", len(out), len(mdLines))
	}
	for i, line := range out {
		plain := terminaltext.StripANSI(line)
		if !strings.Contains(plain, mdLines[i]) {
			t.Fatalf("plain line %d = %q, want to contain %q", i, plain, mdLines[i])
		}
		if got, want := ansi.StringWidth(plain), ansi.StringWidth("  "+mdLines[i]); got != want {
			t.Fatalf("line %d width = %d, want %d; plain=%q", i, got, want, plain)
		}
	}
}

func TestStyleRenderedThinkingLinesPreservesBodyItalicAcrossInlineMarkdownResets(t *testing.T) {
	ApplyTheme(uitheme.Default())
	bodyLines := contentMarkdown.Render("Body with **bold** and `code` tail", 80)
	if len(bodyLines) != 1 {
		t.Fatalf("markdown line count=%d want 1", len(bodyLines))
	}
	styled := styleRenderedThinkingLines([]string{"Heading", bodyLines[0]})
	if len(styled) != 2 {
		t.Fatalf("len=%d want 2", len(styled))
	}

	buf := newScreenBuffer(ansi.StringWidth(terminaltext.StripANSI(styled[1])), 1)
	uv.NewStyledString(styled[1]).Draw(buf, buf.Bounds())
	line := buf.Line(0)

	var checkedLetters int
	var sawBold bool
	for _, cell := range line {
		if cell.IsZero() || cell.Content == "" || cell.Content == " " {
			continue
		}
		if strings.ContainsRune("Bodywithandtailcode", []rune(cell.Content)[0]) {
			checkedLetters++
			if cell.Style.Attrs&uv.AttrItalic == 0 {
				t.Fatalf("expected italic thinking body cell %q to retain italic attrs=%08b", cell.Content, cell.Style.Attrs)
			}
		}
		if strings.ContainsRune("bold", []rune(cell.Content)[0]) && cell.Style.Attrs&uv.AttrBold != 0 {
			sawBold = true
		}
	}
	if checkedLetters == 0 {
		t.Fatal("expected to inspect body letters")
	}
	if !sawBold {
		t.Fatal("expected inline markdown strong span to remain bold")
	}
}

func TestStyleRenderedThinkingLinesPreservesTitleBoldAcrossInlineMarkdownResets(t *testing.T) {
	ApplyTheme(uitheme.Default())
	titleLines := contentMarkdown.Render("**Planning** `cache`", 80)
	if len(titleLines) != 1 {
		t.Fatalf("markdown line count=%d want 1", len(titleLines))
	}
	styled := styleRenderedThinkingLines(titleLines)
	if len(styled) != 1 {
		t.Fatalf("len=%d want 1", len(styled))
	}

	buf := newScreenBuffer(ansi.StringWidth(terminaltext.StripANSI(styled[0])), 1)
	uv.NewStyledString(styled[0]).Draw(buf, buf.Bounds())
	line := buf.Line(0)

	var sawTail bool
	for _, cell := range line {
		if cell.IsZero() || cell.Content == "" || cell.Content == " " {
			continue
		}
		if strings.ContainsRune("Planningcache", []rune(cell.Content)[0]) {
			sawTail = true
			if cell.Style.Attrs&uv.AttrBold == 0 {
				t.Fatalf("expected title cell %q to retain bold attrs=%08b", cell.Content, cell.Style.Attrs)
			}
		}
	}
	if !sawTail {
		t.Fatal("expected to inspect title cells")
	}
}

func TestSplitAssistantMarkdownSegmentsCapturesFenceLanguage(t *testing.T) {
	segments := splitAssistantMarkdownSegments("before\n```yaml\nkey: value\n```\nafter\n")
	if len(segments) != 3 {
		t.Fatalf("len=%d want 3", len(segments))
	}
	if segments[1].fenceLang != "yaml" {
		t.Fatalf("fenceLang=%q want yaml", segments[1].fenceLang)
	}
	if !segments[1].code {
		t.Fatal("middle segment should be code")
	}
}

func TestRenderAssistantCodeFenceShowsTextBadgeWithoutHighlight(t *testing.T) {
	ApplyTheme(uitheme.Default())
	seg := assistantMarkdownSegment{raw: "```text\nAGENTS.md\n```", code: true, fenceLang: "text"}
	var hl *syntax.Highlighter
	lines, _, _ := renderAssistantCodeFence(seg, "AGENTS.md", 24, 2, &hl)
	joinedANSI := strings.Join(lines, "\n")
	joinedPlain := terminaltext.StripANSI(joinedANSI)
	if !strings.Contains(joinedPlain, "TEXT") {
		t.Fatalf("expected TEXT badge, got %q", joinedPlain)
	}
	if strings.Contains(joinedANSI, "38;2;249;38;2") {
		t.Fatalf("text fence should not include token-level syntax highlight artifacts: %q", joinedANSI)
	}
}

func TestRenderAssistantCodeFenceUsesExplicitLanguageLexer(t *testing.T) {
	ApplyTheme(uitheme.Default())
	// This short prefix does not identify Go through content analysis; the fence
	// language must reach the highlighter even before a complete statement arrives.
	const source = "func"
	seg := assistantMarkdownSegment{raw: "```go\nfunc\n```", code: true, fenceLang: "go"}
	var hl *syntax.Highlighter
	lines, _, _ := renderAssistantCodeFence(seg, source, 32, 2, &hl)
	if hl == nil {
		t.Fatal("expected code highlighter")
	}
	explicit := syntax.New("", source, "go").Line(source, "")
	inferred := syntax.New("", source, "").Line(source, "")
	if explicit == inferred {
		t.Fatal("fixture does not distinguish explicit language from content analysis")
	}
	if got := hl.Line(source, ""); got != explicit {
		t.Fatalf("fence highlighter = %q, want explicit Go %q", got, explicit)
	}
	line := renderedLineContaining(t, lines, source)
	foreground := renderedCellsForText(t, explicit, source)[0].Style.Fg
	assertRenderedTextForeground(t, line, source, foreground)
	joinedPlain := terminaltext.StripANSI(strings.Join(lines, "\n"))
	if !strings.Contains(joinedPlain, "GO") {
		t.Fatalf("expected GO badge, got %q", joinedPlain)
	}
}

func TestRenderAssistantCodeFenceAddsHorizontalPadding(t *testing.T) {
	ApplyTheme(uitheme.Default())
	seg := assistantMarkdownSegment{raw: "```text\nhello\n```", code: true, fenceLang: "text"}
	var hl *syntax.Highlighter
	lines, synthetic, _ := renderAssistantCodeFence(seg, "hello", 16, 2, &hl)
	if len(lines) < 5 {
		t.Fatalf("len=%d want >=5", len(lines))
	}
	if strings.TrimSpace(terminaltext.StripANSI(lines[0])) != "" || strings.TrimSpace(terminaltext.StripANSI(lines[len(lines)-1])) != "" {
		t.Fatalf("top/bottom padding lines should be blank: first=%q last=%q", terminaltext.StripANSI(lines[0]), terminaltext.StripANSI(lines[len(lines)-1]))
	}
	plainLabel := terminaltext.StripANSI(lines[1])
	if !strings.HasPrefix(plainLabel, " ") || !strings.HasSuffix(plainLabel, " ") {
		t.Fatalf("label should have horizontal padding, got %q", plainLabel)
	}
	plainBody := terminaltext.StripANSI(lines[3])
	if !strings.HasPrefix(plainBody, " hello") {
		t.Fatalf("body should have left padding, got %q", plainBody)
	}
	if got := ansi.StringWidth(lines[3]); got != 16 {
		t.Fatalf("body width=%d want 16", got)
	}
	if synthetic[0] != 1 || synthetic[1] != 1 || synthetic[2] != 1 || synthetic[3] < 1 {
		t.Fatalf("synthetic prefix widths=%v, want leading padding tracked", synthetic)
	}
}

func TestParseAssistantSummaryRequiresSummaryBlockAtStart(t *testing.T) {
	content := "First body paragraph.\n\nSummary: This is a body heading, not an execution summary.\n\nThird body paragraph."
	summary := parseAssistantSummary(content)
	if summary.HasMeta {
		t.Fatalf("expected body paragraph not to be parsed as assistant meta: %+v", summary)
	}
	if got := stripAssistantSummary(content, summary); got != content {
		t.Fatalf("stripAssistantSummary should keep body unchanged, got %q", got)
	}
}

func TestParseAssistantSummaryRequiresLeadingConsecutiveFields(t *testing.T) {
	content := "Tasks completed: fixed body splitting\nBody starts here, not a summary block continuation.\nSummary: This is also body text."
	summary := parseAssistantSummary(content)
	if summary.HasMeta {
		t.Fatalf("expected isolated leading field line not to trigger summary mode: %+v", summary)
	}
}

func TestParseAssistantSummaryRecognizesLeadingSummaryBlock(t *testing.T) {
	content := "Tasks completed: fixed body splitting\nSummary: narrowed assistant summary detection\n\nThis is the actual body."
	summary := parseAssistantSummary(content)
	if !summary.HasMeta {
		t.Fatal("expected leading summary block to be recognized")
	}
	if summary.TasksCompleted != "fixed body splitting" || summary.Summary != "narrowed assistant summary detection" {
		t.Fatalf("unexpected summary parse result: %+v", summary)
	}
	if got := stripAssistantSummary(content, summary); got != "This is the actual body." {
		t.Fatalf("unexpected stripped body: %q", got)
	}
}

func TestRenderAssistantCodeBlockUsesFullWidthCodeSurface(t *testing.T) {
	ApplyTheme(uitheme.Default())
	var hl *syntax.Highlighter
	lines, _, _ := renderAssistantMarkdownContent("```go\nfmt.Println(1)\n```", "fmt.Println(1)", 24, 2, &hl)
	if len(lines) != 5 {
		t.Fatalf("len=%d want 5, lines=%#v", len(lines), lines)
	}
	if got := ansi.StringWidth(lines[3]); got != 24 {
		t.Fatalf("code line width = %d, want 24; line=%q", got, lines[3])
	}
	joinedPlain := terminaltext.StripANSI(strings.Join(lines, "\n"))
	if !strings.Contains(joinedPlain, "GO") || !strings.Contains(joinedPlain, "fmt.Println(1)") {
		t.Fatalf("plain block = %q, want GO badge and code content", joinedPlain)
	}
}

func TestRenderAssistantSanitizesControlCharacters(t *testing.T) {
	ApplyTheme(uitheme.Default())
	content := "before map[s:a\x01b] after\n\n```text\ncase a\x01b\n```"
	block := &Block{Type: BlockAssistant, Content: content}
	plain := strings.Join(stripANSILines(block.Render(120, "")), "\n")
	if strings.ContainsRune(plain, '\x01') {
		t.Fatalf("rendered assistant output leaked raw control character: %q", plain)
	}
	if !strings.Contains(plain, `map[s:a\x01b]`) {
		t.Fatalf("assistant paragraph should show escaped control character, got %q", plain)
	}
	if !strings.Contains(plain, `case a\x01b`) {
		t.Fatalf("assistant code block should show escaped control character, got %q", plain)
	}
}

// TestRenderStreamingAssistantSanitizesControlCharacters covers the streaming
// tail path, which wraps unsettled content directly instead of routing it
// through the markdown renderer. Provider output can carry real terminal
// control sequences (cursor moves like ESC [ 1 ; 1 H, BEL, NUL) that must be
// escaped to literals before they reach the card ANSI surface; the settled
// prefix above the frontier is already sanitized by renderAssistantMarkdownContent.
func TestRenderStreamingAssistantSanitizesControlCharacters(t *testing.T) {
	ApplyTheme(uitheme.Default())
	content := "first paragraph\n\nsecond \x00\x17\x07NWNW\x1b[1;1H tail"
	block := &Block{Type: BlockAssistant, Content: content, Streaming: true}
	raw := strings.Join(block.Render(120, ""), "\n")
	if strings.Contains(raw, "\x1b[1;1H") {
		t.Fatalf("streaming assistant render leaked raw CSI sequence: %q", raw)
	}
	plain := strings.Join(stripANSILines(block.Render(120, "")), "\n")
	if !strings.Contains(plain, `\x00\x17\aNWNW`) {
		t.Fatalf("streaming assistant should escape control characters as literals, got %q", plain)
	}
	if !strings.Contains(plain, `\x1b[1;1H`) {
		t.Fatalf("streaming assistant should show CSI sequences as literal text, got %q", plain)
	}
}

// TestRenderStreamingThinkingSanitizesControlCharacters covers the streaming
// thinking tail, which has no settled frontier until a blank line arrives, so
// the whole part goes through the raw tail path.
func TestRenderStreamingThinkingSanitizesControlCharacters(t *testing.T) {
	ApplyTheme(uitheme.Default())
	content := "thinking \x00\x17\x07\x1b[1;1H tail"
	block := &Block{Type: BlockThinking, Content: content, Streaming: true}
	raw := strings.Join(block.Render(120, ""), "\n")
	if strings.Contains(raw, "\x1b[1;1H") {
		t.Fatalf("streaming thinking render leaked raw CSI sequence: %q", raw)
	}
	plain := strings.Join(stripANSILines(block.Render(120, "")), "\n")
	if !strings.Contains(plain, `\x00\x17\a`) {
		t.Fatalf("streaming thinking should escape control characters as literals, got %q", plain)
	}
	if !strings.Contains(plain, `\x1b[1;1H`) {
		t.Fatalf("streaming thinking should show CSI sequences as literal text, got %q", plain)
	}
}

func TestRenderStreamingAssistantScreenBufferHasNoControlCells(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{
		Type:      BlockAssistant,
		Streaming: true,
		Content:   "reply \x1b[1;1H\x00\x9b31m",
	}
	lines := block.Render(80, "")
	width := 0
	for _, line := range lines {
		width = max(width, ansi.StringWidth(line))
	}
	buf := newScreenBuffer(width, len(lines))
	for y, line := range lines {
		uv.NewStyledString(line).Draw(buf, uv.Rect(0, y, width, y+1))
	}
	for y, line := range buf.Lines {
		for x, cell := range line {
			if strings.ContainsRune(cell.Content, '\x1b') || strings.ContainsRune(cell.Content, '\x00') || strings.ContainsRune(cell.Content, rune(0x9b)) {
				t.Fatalf("screen cell[%d,%d] retained control content %q", x, y, cell.Content)
			}
		}
	}
}

func TestSettledAssistantInvisibleContentRendersNoCard(t *testing.T) {
	for _, content := range []string{"", " \n", "\u200b\u200b", "\ufeff", "\u200d"} {
		block := &Block{ID: 1, Type: BlockAssistant, Content: content}
		if lines := block.Render(120, ""); len(lines) != 0 {
			t.Fatalf("invisible content %q rendered %d lines, want none", content, len(lines))
		}
	}
}

func TestRenderCompactionSummaryUsesMarkdownPreviewAndBlankLine(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{
		Type:    BlockCompactionSummary,
		Content: "## Goal\n- keep markdown\n- show preview\n\n## Progress\n- render markdown",
	}
	lines := block.Render(60, "")
	plain := make([]string, len(lines))
	for i, line := range lines {
		cleaned := strings.TrimLeft(terminaltext.StripANSI(line), " ")
		cleaned = strings.TrimPrefix(cleaned, "│")
		plain[i] = cleaned
	}
	idx := -1
	for i, line := range plain {
		if strings.Contains(line, "CONTEXT SUMMARY") {
			idx = i
			break
		}
	}
	if idx < 0 {
		t.Fatalf("missing summary label in %q", strings.Join(plain, "\n"))
	}
	if idx+1 >= len(plain) || strings.TrimSpace(plain[idx+1]) != "" {
		end := min(idx+3, len(plain))
		t.Fatalf("expected blank line after label, got %q", strings.Join(plain[idx:end], " | "))
	}
	joined := strings.Join(plain, "\n")
	if !strings.Contains(joined, "Goal") {
		t.Fatalf("expected markdown heading text, got %q", joined)
	}
	if !strings.Contains(joined, "• keep markdown") {
		t.Fatalf("expected markdown bullet rendering, got %q", joined)
	}
	// Compaction cards are fully expanded and never show a toggle hint.
	if strings.Contains(joined, "[space]") {
		t.Fatalf("expanded compaction summary should not show a toggle hint, got %q", joined)
	}
}

func TestRenderCompactionSummaryHighlightsFencedCode(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{
		Type:    BlockCompactionSummary,
		Content: "## Files\n```go\nfmt.Println(1)\n```",
	}
	lines := block.Render(60, "")
	joinedPlain := terminaltext.StripANSI(strings.Join(lines, "\n"))
	if !strings.Contains(joinedPlain, "GO") {
		t.Fatalf("expected fenced code language label, got %q", joinedPlain)
	}
	if !strings.Contains(joinedPlain, "fmt.Println(1)") {
		t.Fatalf("expected fenced code body, got %q", joinedPlain)
	}
	joinedANSI := strings.Join(lines, "\n")
	if !strings.Contains(joinedANSI, "\x1b[") {
		t.Fatalf("expected ANSI styling for highlighted code fence, got %q", joinedANSI)
	}
}

func TestRenderThinkingPartsStreamingUsesSettledMarkdownAndCheapTail(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{
		Type:      BlockAssistant,
		Streaming: true,
		ThinkingParts: []string{
			"## Plan\n\n- stable item\n\nstill arriving",
		},
	}
	lines := block.renderThinkingParts(70)
	plain := terminaltext.StripANSI(strings.Join(lines, "\n"))
	if !strings.Contains(plain, "Plan") {
		t.Fatalf("expected settled heading text, got %q", plain)
	}
	if !strings.Contains(plain, "• stable item") {
		t.Fatalf("expected settled list markdown rendering, got %q", plain)
	}
	if !strings.Contains(plain, "still arriving") {
		t.Fatalf("expected cheap tail text, got %q", plain)
	}
	if len(block.thinkingStreamSettled) != 1 || block.thinkingStreamSettled[0].frontier == 0 {
		t.Fatalf("expected per-part settled cache, got %#v", block.thinkingStreamSettled)
	}
	if block.streamSettledFrontier != 0 || block.streamSettledRaw != "" || len(block.streamSettledLines) != 0 {
		t.Fatalf("thinking render must not use assistant body stream cache: frontier=%d raw=%q lines=%d", block.streamSettledFrontier, block.streamSettledRaw, len(block.streamSettledLines))
	}
}

func TestRenderThinkingPartsStreamingUnclosedFenceKeepsTailVisible(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{
		Type:      BlockAssistant,
		Streaming: true,
		ThinkingParts: []string{
			"## Stable\n\nsettled paragraph\n\n```go\nfmt.Println(1)\nstill in tail",
		},
	}

	lines := block.renderThinkingParts(70)
	plain := terminaltext.StripANSI(strings.Join(lines, "\n"))
	if !strings.Contains(plain, "Stable") || !strings.Contains(plain, "settled paragraph") {
		t.Fatalf("expected settled prefix to render, got %q", plain)
	}
	if !strings.Contains(plain, "```go") || !strings.Contains(plain, "fmt.Println(1)") || !strings.Contains(plain, "still in tail") {
		t.Fatalf("expected unclosed fence tail to remain visible, got %q", plain)
	}
	if strings.Contains(plain, "GO") {
		t.Fatalf("unclosed streaming fence should stay on cheap tail path, got %q", plain)
	}
	if len(block.thinkingStreamSettled) != 1 || block.thinkingStreamSettled[0].frontier == 0 {
		t.Fatalf("expected settled prefix cache before unclosed fence, got %#v", block.thinkingStreamSettled)
	}
}

func TestRenderThinkingPartsStreamingCachesPartsIndependently(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{
		Type:      BlockAssistant,
		Streaming: true,
		ThinkingParts: []string{
			"## One\n\nsettled one\n\ntail one",
			"## Two\n\n- settled two\n\ntail two",
		},
	}
	_ = block.renderThinkingParts(80)
	if len(block.thinkingStreamSettled) != 2 {
		t.Fatalf("cache parts = %d, want 2", len(block.thinkingStreamSettled))
	}
	if block.thinkingStreamSettled[0].raw == block.thinkingStreamSettled[1].raw {
		t.Fatalf("expected distinct per-part cache entries, got %#v", block.thinkingStreamSettled)
	}
	oldFirst := block.thinkingStreamSettled[0].raw
	block.ThinkingParts = block.ThinkingParts[:1]
	_ = block.renderThinkingParts(80)
	if len(block.thinkingStreamSettled) != 1 {
		t.Fatalf("cache parts after truncation = %d, want 1", len(block.thinkingStreamSettled))
	}
	if block.thinkingStreamSettled[0].raw != oldFirst {
		t.Fatalf("first part cache not preserved across tail part removal: got %q want %q", block.thinkingStreamSettled[0].raw, oldFirst)
	}
}

func TestRenderThinkingPartsStreamingWidthInvalidatesPartCache(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{
		Type:          BlockAssistant,
		Streaming:     true,
		ThinkingParts: []string{"## Width\n\n- settled\n\ntail"},
	}
	_ = block.renderThinkingParts(80)
	if len(block.thinkingStreamSettled) != 1 {
		t.Fatalf("cache parts = %d, want 1", len(block.thinkingStreamSettled))
	}
	oldWidth := block.thinkingStreamSettled[0].width
	_ = block.renderThinkingParts(50)
	if block.thinkingStreamSettled[0].width == oldWidth {
		t.Fatalf("expected width cache update, still %d", oldWidth)
	}
}

func TestRenderThinkingPartsIncludesStructuredTranslationMarkdown(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{
		Type:                 BlockAssistant,
		ThinkingParts:        []string{"## Plan\n\n- inspect"},
		ThinkingTranslations: []ThinkingTranslationView{{TargetLang: "zh-Hans", Content: "## 翻译\n\n```go\nfmt.Println(1)\n```"}},
	}
	lines := block.renderThinkingParts(70)
	plain := terminaltext.StripANSI(strings.Join(lines, "\n"))
	if !strings.Contains(plain, "Translated · zh-Hans") {
		t.Fatalf("expected translated header, got %q", plain)
	}
	if !strings.Contains(plain, "翻译") {
		t.Fatalf("expected translated markdown heading, got %q", plain)
	}
	if !strings.Contains(plain, "fmt.Println(1)") {
		t.Fatalf("expected translated code block content, got %q", plain)
	}
	joinedANSI := strings.Join(lines, "\n")
	if !strings.Contains(joinedANSI, "\x1b[") {
		t.Fatalf("expected ANSI styling for translated markdown, got %q", joinedANSI)
	}
}

func TestRenderThinkingTranslationStripsOpenEnvelopeBeforeMarkdown(t *testing.T) {
	ApplyTheme(uitheme.Default())
	lines := renderThinkingTranslationLines(ThinkingTranslationView{TargetLang: "zh-Hans", Content: "<TRANSLATION>\n**评估代码路径**\n\n正文"}, 70)
	plain := terminaltext.StripANSI(strings.Join(lines, "\n"))
	if strings.Contains(plain, "<TRANSLATION>") {
		t.Fatalf("translation envelope marker should be stripped, got %q", plain)
	}
	if strings.Contains(plain, "**评估代码路径**") {
		t.Fatalf("markdown should render after stripping envelope marker, got %q", plain)
	}
	if !strings.Contains(plain, "评估代码路径") || !strings.Contains(plain, "正文") {
		t.Fatalf("expected translated markdown content, got %q", plain)
	}
}

func TestRenderThinkingStreamingContentReusesSettledCache(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{
		Type:      BlockThinking,
		Streaming: true,
		Content:   "## Plan\n\n- stable item\n\nstill arriving",
	}
	_ = block.renderThinking(70)
	if len(block.thinkingStreamSettled) != 1 || block.thinkingStreamSettled[0].frontier == 0 {
		t.Fatalf("expected standalone thinking settled cache, got %#v", block.thinkingStreamSettled)
	}
	oldRaw := block.thinkingStreamSettled[0].raw
	oldLines := append([]string(nil), block.thinkingStreamSettled[0].lines...)

	_ = block.renderThinking(70)
	if len(block.thinkingStreamSettled) != 1 {
		t.Fatalf("cache entries after rerender = %d, want 1", len(block.thinkingStreamSettled))
	}
	if block.thinkingStreamSettled[0].raw != oldRaw {
		t.Fatalf("standalone thinking cache was not reused: got %q want %q", block.thinkingStreamSettled[0].raw, oldRaw)
	}
	if !reflect.DeepEqual(block.thinkingStreamSettled[0].lines, oldLines) {
		t.Fatalf("standalone thinking cache lines changed across identical rerender")
	}
}

// TestRenderThinkingStreamingHeadingSettledPrefixNeverRegresses pins the
// streaming heading normalization: a bold run that ends the streamed text so
// far must not be split off as a heading and merged back when the next delta
// continues the sentence, so the settled prefix only ever grows.
func TestRenderThinkingStreamingHeadingSettledPrefixNeverRegresses(t *testing.T) {
	ApplyTheme(uitheme.Default())
	deltas := []string{"检查", "**配置**", "文件", "，继续。", "**下一节**", "\n正文", "\n\n结尾"}
	block := &Block{Type: BlockThinking, Streaming: true}
	settled := ""
	for _, delta := range deltas {
		block.Content += delta
		_ = block.renderThinking(70)
		raw := ""
		if len(block.thinkingStreamSettled) > 0 {
			raw = block.thinkingStreamSettled[0].raw
		}
		if !strings.HasPrefix(raw, settled) {
			t.Fatalf("content %q: settled prefix regressed from %q to %q", block.Content, settled, raw)
		}
		settled = raw
	}
	if !strings.Contains(settled, "检查**配置**文件，继续。") {
		t.Fatalf("settled prefix = %q, want the inline bold kept in its sentence", settled)
	}
}

func TestRenderThinkingStreamingSummaryTailUsesMarkdownBeforeThinkingEnd(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{
		ID:                          1,
		Type:                        BlockThinking,
		Streaming:                   true,
		ThinkingMarkdownProvisional: true,
		Content:                     "**Adjusting commit behavior and updating docs**\n\nThe summary continues here.",
	}
	plain := terminaltext.StripANSI(strings.Join(block.renderThinking(120), "\n"))
	if strings.Contains(plain, "**Adjusting") {
		t.Fatalf("summary tail still exposes markdown markers: %q", plain)
	}
	if !strings.Contains(plain, "Adjusting commit behavior and updating docs") {
		t.Fatalf("summary heading missing from rendered tail: %q", plain)
	}
	if strings.Contains(plain, "THINKING") && !strings.Contains(plain, "Adjusting") {
		t.Fatalf("thinking card did not render summary tail: %q", plain)
	}
}

func TestCloneBlockForDeferredSourceClearsThinkingStreamCache(t *testing.T) {
	block := &Block{
		Type:          BlockAssistant,
		Streaming:     true,
		ThinkingParts: []string{"## Cached\n\nsettled\n\ntail"},
	}
	_ = block.renderThinkingParts(80)
	if len(block.thinkingStreamSettled) == 0 {
		t.Fatal("expected source thinking stream cache to be populated")
	}

	clone := cloneBlockForDeferredSource(block)
	if len(clone.thinkingStreamSettled) != 0 {
		t.Fatalf("deferred source clone should rebuild thinking stream cache independently, got %#v", clone.thinkingStreamSettled)
	}
	clone.ThinkingParts[0] = "## Clone\n\nsettled\n\ntail"
	if block.ThinkingParts[0] == clone.ThinkingParts[0] {
		t.Fatal("clone should not share ThinkingParts slice with source")
	}
}

// The clone used to zero the apply_patch preview memo field by field, which
// silently kept whatever field the memo grew next. It now goes through
// clearApplyPatchPreviewMemo, so every part of the memo key is dropped —
// including the highlighter the lines were rendered with, which the clone must
// not share with the source.
func TestCloneBlockForDeferredSourceClearsApplyPatchPreviewMemo(t *testing.T) {
	ApplyTheme(uitheme.Default())
	patch := "*** Begin Patch\n*** Update File: demo.go\n@@\n+func main() {}\n"
	block := &Block{ID: 1, Type: BlockToolCall, ToolName: tools.NameApplyPatch}
	_ = block.appendApplyPatchPreviewLines(patch, 80, block.applyPatchPreviewHighlighter("demo.go", patch))
	if block.previewRenderedPatch == "" || block.previewRenderedHL == nil || len(block.previewRenderedLines) == 0 {
		t.Fatal("expected the source preview memo to be populated")
	}

	clone := cloneBlockForDeferredSource(block)
	if clone.previewRenderedPatch != "" || clone.previewRenderedWidth != 0 ||
		clone.previewRenderedHL != nil || clone.previewRenderedHLPath != "" ||
		clone.previewRenderedLines != nil || clone.previewRenderedBoundaries != nil {
		t.Fatalf("deferred source clone kept part of the preview memo: %#v", clone)
	}
}

func TestCloneBlockForDeferredSourceDropsDerivedCaches(t *testing.T) {
	block := &Block{
		Type:                          BlockToolCall,
		ToolName:                      tools.NameShell,
		Content:                       `{"command":"echo sample"}`,
		mdCache:                       []string{"markdown"},
		mdCacheWidth:                  80,
		mdCacheContent:                "echo sample",
		mdCacheThemeVersion:           3,
		mdCacheSyntheticPrefixWidths:  []int{1},
		mdCacheSoftWrapContinuations:  []bool{true},
		toolArgsCacheToolName:         tools.NameShell,
		toolArgsCacheContent:          `{"command":"echo sample"}`,
		toolArgsCacheKeys:             []string{"command"},
		toolArgsCacheVals:             map[string]string{"command": "echo sample"},
		toolHeaderCacheToolName:       tools.NameShell,
		toolHeaderCacheContent:        `{"command":"echo sample"}`,
		toolHeaderCacheHeaderParams:   "echo sample",
		toolHeaderCacheHeaderParamsOK: true,
		toolHeaderCacheHeaderMain:     "echo sample",
		toolHeaderCacheHeaderGray:     "(shell)",
		toolHeaderCacheHeaderPartsOK:  true,
		toolHeaderCacheCollapsedMain:  "echo sample",
		toolHeaderCacheCollapsedGray:  "(shell)",
		toolHeaderCacheCollapsedOK:    true,
		toolHeaderCacheCollapsedReady: true,
		toolHeaderCacheParamLines:     []string{"command: echo sample"},
		toolHeaderCacheParamLinesOK:   true,
		streamArgs:                    &streamingToolArguments{raw: `{"command":"echo sample"}`},
		deliveryHits:                  []deliveryCardHit{{fileID: "sample"}},
		compactionEntry:               &compactionCardEntryHit{line: 1},
		searchTextLower:               "echo sample",
		searchTextReady:               true,
		searchMatchQueryLower:         "sample",
		searchMatchWidth:              80,
		searchMatchOffset:             1,
		searchMatchFound:              true,
		searchMatchReady:              true,
		bodyVisibilityKey:             "echo sample",
		bodyVisibilityText:            true,
		bodyVisibilityPlaceholder:     false,
		bodyVisibilityValid:           true,
		hotBytesMemo:                  1024,
		hotBytesMemoValid:             true,
	}

	clone := cloneBlockForDeferredSource(block)
	if clone.mdCache != nil || clone.mdCacheWidth != 0 || clone.mdCacheContent != "" || clone.mdCacheThemeVersion != 0 ||
		clone.mdCacheSyntheticPrefixWidths != nil || clone.mdCacheSoftWrapContinuations != nil {
		t.Fatalf("deferred clone kept Markdown cache: %#v", clone)
	}
	if clone.toolArgsCacheToolName != "" || clone.toolArgsCacheContent != "" || clone.toolArgsCacheKeys != nil || clone.toolArgsCacheVals != nil ||
		clone.toolHeaderCacheToolName != "" || clone.toolHeaderCacheContent != "" || clone.toolHeaderCacheHeaderParams != "" ||
		clone.toolHeaderCacheHeaderParamsOK || clone.toolHeaderCacheHeaderMain != "" || clone.toolHeaderCacheHeaderGray != "" ||
		clone.toolHeaderCacheHeaderPartsOK || clone.toolHeaderCacheCollapsedMain != "" || clone.toolHeaderCacheCollapsedGray != "" ||
		clone.toolHeaderCacheCollapsedOK || clone.toolHeaderCacheCollapsedReady || clone.toolHeaderCacheParamLines != nil ||
		clone.toolHeaderCacheParamLinesOK {
		t.Fatalf("deferred clone kept tool argument cache: %#v", clone)
	}
	if clone.streamArgs != nil || clone.deliveryHits != nil || clone.compactionEntry != nil ||
		clone.searchTextLower != "" || clone.searchTextReady || clone.searchMatchQueryLower != "" ||
		clone.searchMatchWidth != 0 || clone.searchMatchOffset != 0 || clone.searchMatchFound ||
		clone.searchMatchReady || clone.bodyVisibilityKey != "" || clone.bodyVisibilityValid ||
		clone.hotBytesMemo != 0 || clone.hotBytesMemoValid {
		t.Fatalf("deferred clone kept derived block state: %#v", clone)
	}
}

func TestRenderRichMarkdownContentHighlightsFencedCode(t *testing.T) {
	ApplyTheme(uitheme.Default())
	var hl *syntax.Highlighter
	lines := renderRichMarkdownContent("## Example\n\n```go\nfmt.Println(1)\n```", 32, &hl)
	plain := terminaltext.StripANSI(strings.Join(lines, "\n"))
	if !strings.Contains(plain, "Example") {
		t.Fatalf("expected heading text, got %q", plain)
	}
	if !strings.Contains(plain, "GO") || !strings.Contains(plain, "fmt.Println(1)") {
		t.Fatalf("expected assistant-style fenced code, got %q", plain)
	}
	if hl == nil {
		t.Fatal("expected rich markdown helper to reuse fenced code highlighter")
	}
}

func TestRenderStatusUsesRichMarkdownFencedCode(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{Type: BlockStatus, StatusTitle: "LOOP", Content: "## Loop\n```go\nfmt.Println(1)\n```"}
	lines := block.Render(70, "")
	plain := terminaltext.StripANSI(strings.Join(lines, "\n"))
	if !strings.Contains(plain, "GO") || !strings.Contains(plain, "fmt.Println(1)") {
		t.Fatalf("expected status card fenced code to use rich markdown helper, got %q", plain)
	}
}

func TestRenderAssistantCodeBlockWrappedContinuationIndented(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{Type: BlockAssistant, Content: "```go\nfunc TestCancelCurrentTurnRoutesToFocusedSubAgentAndPersistsCancelledToolResult(t *testing.T) {}\n```"}
	lines := block.Render(60, "")
	var codeLines []string
	for _, line := range lines {
		plain := terminaltext.StripANSI(line)
		trimmed := strings.TrimSpace(plain)
		if strings.Contains(trimmed, "CancelCurrentTurnRoutesToFocusedSubAgent") || strings.Contains(trimmed, "sistsCancelledToolResult") || strings.Contains(trimmed, "ersistsCancelledToolResult") {
			codeLines = append(codeLines, plain)
		}
	}
	if len(codeLines) != 2 {
		t.Fatalf("expected 2 wrapped code lines, got %d: %#v", len(codeLines), codeLines)
	}
	firstIndent := terminaltext.CountIndent(codeLines[0])
	secondIndent := terminaltext.CountIndent(codeLines[1])
	if secondIndent <= firstIndent {
		t.Fatalf("wrapped continuation should be more indented: first=%d second=%d lines=%q", firstIndent, secondIndent, codeLines)
	}
	got := strings.TrimSpace(codeLines[1])
	got = strings.TrimLeft(got, "│ ")
	if !strings.HasPrefix(got, "PersistsCancelledToolResult") && !strings.HasPrefix(got, "sistsCancelledToolResult") && !strings.HasPrefix(got, "ersistsCancelledToolResult") && !strings.HasPrefix(got, "dPersistsCancelledToolResult") {
		t.Fatalf("continuation content got %q", got)
	}
}

func TestRenderAssistantCodeBlockLongLineDoesNotLeakBackgroundIntoCardPadding(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{Type: BlockAssistant, Content: "```text\n" + strings.Repeat("x", 120) + "\n```"}
	lines := block.Render(140, "")
	if len(lines) == 0 {
		t.Fatal("expected rendered assistant block")
	}

	var target string
	for _, line := range lines {
		plain := terminaltext.StripANSI(line)
		if strings.Contains(plain, strings.Repeat("x", 40)) {
			target = line
			break
		}
	}
	if target == "" {
		t.Fatalf("failed to locate long code line in render output: %q", strings.Join(lines, "\n"))
	}

	buf := newScreenBuffer(ansi.StringWidth(target), 1)
	uv.NewStyledString(target).Draw(buf, buf.Bounds())
	cells := buf.Line(0)
	if len(cells) == 0 {
		t.Fatal("expected rendered cells")
	}

	cardBg := colorOfTheme(currentStyles.Palette.AssistantCardBg)
	codeBg := colorOfTheme(currentStyles.Palette.CodeBlockBg)
	if colorsEqual(cardBg, codeBg) {
		t.Fatal("test requires assistant and code block backgrounds to differ")
	}

	seenCode := false
	codeBgSpaces := 0
	cardBgSpaces := 0
	for _, cell := range cells {
		if cell.IsZero() || cell.Content == "" {
			continue
		}
		if cell.Content == "x" {
			if !colorsEqual(cell.Style.Bg, codeBg) {
				t.Fatalf("code cell background = %v, want code bg %v", cell.Style.Bg, codeBg)
			}
			seenCode = true
			continue
		}
		if seenCode && cell.Content == " " {
			if colorsEqual(cell.Style.Bg, codeBg) {
				codeBgSpaces++
				continue
			}
			cardBgSpaces++
		}
	}
	if !seenCode {
		t.Fatal("expected to observe code cells")
	}
	if codeBgSpaces > 1 {
		t.Fatalf("padding after long code line kept code-block background for %d spaces, want at most 1 inner pad cell", codeBgSpaces)
	}
	if cardBgSpaces == 0 {
		t.Fatal("expected to observe card-background padding after long code line")
	}
}

func TestRenderAssistantInlineMarkdownKeepsCardBackgroundOnTrailingPadding(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{Type: BlockAssistant, Content: "prefix **bold**"}
	lines := block.Render(120, "")
	if len(lines) == 0 {
		t.Fatal("expected rendered assistant block")
	}

	var target string
	for _, line := range lines {
		plain := terminaltext.StripANSI(line)
		if strings.Contains(plain, "prefix") && strings.Contains(plain, "bold") {
			target = line
			break
		}
	}
	if target == "" {
		t.Fatalf("failed to locate inline markdown line in render output: %q", strings.Join(lines, "\n"))
	}

	plain := terminaltext.StripANSI(target)
	trimmed := strings.TrimRight(plain, " ")
	if trimmed == plain {
		t.Fatalf("target line has no trailing spaces: %q", plain)
	}
	contentEndCol := ansi.StringWidth(trimmed) - 1
	if contentEndCol < 0 {
		t.Fatalf("invalid content end col: %d", contentEndCol)
	}

	buf := newScreenBuffer(ansi.StringWidth(target), 1)
	uv.NewStyledString(target).Draw(buf, buf.Bounds())
	cells := buf.Line(0)
	if len(cells) == 0 {
		t.Fatal("expected rendered cells")
	}

	assistantBg := colorOfTheme(currentStyles.Palette.AssistantCardBg)
	trailingSpaces := 0
	cardEnd := len(cells) - currentStyles.AssistantCardStyle.GetMarginRight()
	for i := contentEndCol + 1; i < cardEnd; i++ {
		cell := cells[i]
		if cell.IsZero() || cell.Content != " " {
			continue
		}
		trailingSpaces++
		if !colorsEqual(cell.Style.Bg, assistantBg) {
			t.Fatalf("trailing space at col %d background = %v, want assistant bg %v", i, cell.Style.Bg, assistantBg)
		}
	}
	if trailingSpaces == 0 {
		t.Fatal("expected trailing padding spaces after inline markdown content")
	}
}

// U+671F encodes as E6 9C 9F; raw bytes in an OSC 8 target truncate the link.
func TestRenderAssistantUnicodeFileLinkKeepsVisibleHrefTargetAndCardBackground(t *testing.T) {
	ApplyTheme(uitheme.Default())
	const (
		width      = 120
		label      = "到期记录.md"
		href       = "file:///sample/期.md#L19"
		wantTarget = "file:///sample/%E6%9C%9F.md#L19"
		tail       = "then continue reading"
	)
	block := &Block{Type: BlockAssistant, Content: "See [" + label + "](" + href + ") " + tail + "."}
	lines := block.Render(width, "")
	var cells uv.Line
	visible := ""
	for _, line := range lines {
		buf := newScreenBuffer(width, 1)
		uv.NewStyledString(line).Draw(buf, buf.Bounds())
		cells = buf.Line(0)
		visible = ""
		for _, cell := range cells {
			visible += cell.Content
		}
		if strings.Contains(visible, tail) {
			break
		}
	}
	if want := "See " + label + " " + href + " " + tail + "."; !strings.Contains(visible, want) {
		t.Fatalf("decoded link line = %q, want visible %q", visible, want)
	}
	var linked strings.Builder
	for _, cell := range cells {
		if target := cell.Link.URL(); target != "" {
			if target != wantTarget {
				t.Fatalf("hyperlink target = %q, want %q", target, wantTarget)
			}
			linked.WriteString(cell.Content)
		}
	}
	if got := linked.String(); got != label+href {
		t.Fatalf("hyperlink covers %q, want %q", got, label+href)
	}
	last := cells[len(cells)-1]
	if !colorsEqual(last.Style.Bg, colorOfTheme(currentStyles.Palette.AssistantCardBg)) {
		t.Fatalf("card right edge background = %v, want assistant bg", last.Style.Bg)
	}
}

func TestRenderAssistantTableKeepsEmailLinksInline(t *testing.T) {
	ApplyTheme(uitheme.Default())
	contentMarkdown = markdownrender.New(currentStyles.Palette)
	block := &Block{Type: BlockAssistant, Content: `The report shows 5 expired account email entries:

| Account ID | Email | Expiration Date |
|------------|-------|-----------------|
| a20158b8-... | gfwgfwgfwgfw@gmail.com | 2026-04-02 |

These accounts need to sign in again before new tokens can be issued.`}
	lines := block.Render(100, "")
	joinedANSI := strings.Join(lines, "\n")
	if strings.Contains(joinedANSI, "[1]:") {
		t.Fatalf("expected assistant table links to stay inline, got footer list:\n%s", joinedANSI)
	}
	joinedPlain := terminaltext.StripANSI(stripOSC8(joinedANSI))
	if !strings.Contains(joinedPlain, "gfwgfwgfwgfw@gmail.com") {
		t.Fatalf("expected assistant card to keep email inside table, got %q", joinedPlain)
	}
	if !strings.Contains(joinedPlain, "These accounts need to sign in again") {
		t.Fatalf("expected trailing paragraph after table, got %q", joinedPlain)
	}
}

func TestAssistantMarkdownRenderWidthUsesWiderLimitForTables(t *testing.T) {
	prose := "This is a long ordinary paragraph without a table."
	if got := markdownRenderWidthWithTable(containsMarkdownTable(prose), 202); got != maxProseWidth {
		t.Fatalf("ordinary markdown width = %d, want %d", got, maxProseWidth)
	}

	table := "| commit | reason | follow-up |\n|---|---|---|\n| abc123 | done | none |"
	if got := markdownRenderWidthWithTable(containsMarkdownTable(table), 202); got != 200 {
		t.Fatalf("table markdown width = %d, want 200", got)
	}

	fencedTable := "```md\n| commit | reason |\n|---|---|\n| abc123 | done |\n```"
	if got := markdownRenderWidthWithTable(containsMarkdownTable(fencedTable), 202); got != maxProseWidth {
		t.Fatalf("fenced table markdown width = %d, want %d", got, maxProseWidth)
	}
}

func TestRenderAssistantWideTableUsesAvailableCardWidth(t *testing.T) {
	ApplyTheme(uitheme.Default())
	contentMarkdown = markdownrender.New(currentStyles.Palette)
	block := &Block{Type: BlockAssistant, Content: `| commit | 分类 | 理由 | 后续 commit 影响 |
|---|---|---|---|
| 85c621e show LSP diagnostics for edit | keep（或并入下条） | 修复带 Diagnostics: 的成功 edit 被整段隐藏 | 其测试与断言被 6c41486 重命名并反转 |
| 89a69dc skip wrap-up guard for queued input | keep | 排队用户输入时跳过保护，依赖既有 hasQueuedUserInputForRecovery，含触发该路径的测试 | 无；changelog 第 15 行已覆盖 wrap-up grace |`}

	joinedPlain := terminaltext.StripANSI(stripOSC8(strings.Join(block.Render(224, ""), "\n")))
	if !strings.Contains(joinedPlain, "其测试与断言") {
		t.Fatalf("expected wide table to keep follow-up text readable, got:\n%s", joinedPlain)
	}
	if strings.Contains(joinedPlain, "其\n测\n试\n与\n断\n言") {
		t.Fatalf("expected wide table not to wrap follow-up text vertically, got:\n%s", joinedPlain)
	}
}

func TestRenderAssistantMarkdownCacheInvalidatesOnContentChange(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{Type: BlockAssistant, Content: "first **bold**"}
	_ = block.Render(100, "")
	block.Content = "second **bold**"
	block.InvalidateCache()

	joined := terminaltext.StripANSI(strings.Join(block.Render(100, ""), "\n"))
	if strings.Contains(joined, "first") {
		t.Fatalf("render reused stale assistant markdown cache: %q", joined)
	}
	if !strings.Contains(joined, "second") {
		t.Fatalf("render did not include updated assistant content: %q", joined)
	}
}

func TestRenderAssistantMarkdownCacheInvalidatesOnThemeChange(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{Type: BlockAssistant, Content: "prefix **bold**"}
	_ = block.Render(100, "")
	version := block.mdCacheThemeVersion

	ApplyTheme(uitheme.Default())
	block.InvalidateCache()
	_ = block.Render(100, "")
	if block.mdCacheThemeVersion == version {
		t.Fatalf("mdCacheThemeVersion did not update after theme change: got %d", block.mdCacheThemeVersion)
	}
}

func colorOfTheme(term string) interface{ RGBA() (r, g, b, a uint32) } {
	return lipgloss.Color(term)
}

func colorsEqual(a, b interface{ RGBA() (r, g, b, a uint32) }) bool {
	if a == nil || b == nil {
		return a == b
	}
	ar, ag, ab, aa := a.RGBA()
	br, bg, bb, ba := b.RGBA()
	return ar == br && ag == bg && ab == bb && aa == ba
}

func TestParseAssistantSummary_FourFields(t *testing.T) {
	content := `Tasks completed: Fixed bug in parser
Files modified: internal/parser.go
Summary: Updated error handling
Issues: None

This is the body content.`

	summary := parseAssistantSummary(content)
	if !summary.HasMeta {
		t.Fatal("expected HasMeta=true")
	}
	if summary.TasksCompleted != "Fixed bug in parser" {
		t.Fatalf("TasksCompleted=%q", summary.TasksCompleted)
	}
	if summary.FilesModified != "internal/parser.go" {
		t.Fatalf("FilesModified=%q", summary.FilesModified)
	}
	if summary.Summary != "Updated error handling" {
		t.Fatalf("Summary=%q", summary.Summary)
	}
	if summary.Issues != "None" {
		t.Fatalf("Issues=%q", summary.Issues)
	}
}

func TestParseAssistantSummary_PartialFields(t *testing.T) {
	content := `Tasks completed: Item 1, Item 2
Summary: Brief overview

Body here.`

	summary := parseAssistantSummary(content)
	if !summary.HasMeta {
		t.Fatal("expected HasMeta=true")
	}
	if summary.TasksCompleted != "Item 1, Item 2" {
		t.Fatalf("TasksCompleted=%q", summary.TasksCompleted)
	}
	if summary.FilesModified != "" {
		t.Fatalf("FilesModified should be empty, got %q", summary.FilesModified)
	}
	if summary.Summary != "Brief overview" {
		t.Fatalf("Summary=%q", summary.Summary)
	}
}

func TestParseAssistantSummary_NoMeta(t *testing.T) {
	content := `Just a regular message without summary fields.

Nothing special here.`

	summary := parseAssistantSummary(content)
	if summary.HasMeta {
		t.Fatal("expected HasMeta=false")
	}
}

func TestStripAssistantSummary_RemovesHeader(t *testing.T) {
	content := `Tasks completed: X
Files modified: Y
Summary: Z
Issues: W

Actual body content here.`

	summary := parseAssistantSummary(content)
	body := stripAssistantSummary(content, summary)
	if strings.Contains(body, "Tasks completed:") {
		t.Fatalf("body should not contain summary header: %q", body)
	}
	if !strings.Contains(body, "Actual body content here") {
		t.Fatalf("body should contain content: %q", body)
	}
}

func TestStripAssistantSummary_NoMetaReturnsOriginal(t *testing.T) {
	content := "Regular message without meta"
	summary := parseAssistantSummary(content)
	body := stripAssistantSummary(content, summary)
	if body != content {
		t.Fatalf("expected original content, got %q", body)
	}
}

func TestRenderAssistantSummaryLines(t *testing.T) {
	ApplyTheme(uitheme.Default())
	summary := assistantSummary{
		TasksCompleted: "Fixed parser",
		FilesModified:  "parser.go",
		Summary:        "Bug fixes",
		Issues:         "None",
		HasMeta:        true,
	}
	lines := renderAssistantSummaryLines(summary, 60)
	if len(lines) != 4 {
		t.Fatalf("expected 4 lines, got %d: %#v", len(lines), lines)
	}
	plain := terminaltext.StripANSI(strings.Join(lines, ""))
	if !strings.Contains(plain, "Tasks completed: Fixed parser") {
		t.Fatalf("missing tasks line: %q", plain)
	}
	if !strings.Contains(plain, "Files modified: parser.go") {
		t.Fatalf("missing files line: %q", plain)
	}
}

func TestRenderAssistantSummaryLines_EmptyFields(t *testing.T) {
	summary := assistantSummary{
		TasksCompleted: "",
		FilesModified:  "",
		Summary:        "",
		Issues:         "",
		HasMeta:        false,
	}
	lines := renderAssistantSummaryLines(summary, 60)
	if lines != nil {
		t.Fatalf("expected nil for empty summary, got %#v", lines)
	}
}

func TestRenderAssistant_WithSummaryMeta(t *testing.T) {
	ApplyTheme(uitheme.Default())
	content := `Tasks completed: Fixed bug
Files modified: fix.go
Summary: One-line fix
Issues: None

Detailed explanation of the fix.`

	block := &Block{
		Type:    BlockAssistant,
		Content: content,
	}
	lines := block.Render(80, "")
	plain := make([]string, len(lines))
	for i, line := range lines {
		plain[i] = terminaltext.StripANSI(line)
	}
	joined := strings.Join(plain, "\n")
	if !strings.Contains(joined, "ASSISTANT") {
		t.Fatalf("missing ASSISTANT label: %q", joined)
	}
	if !strings.Contains(joined, "Tasks completed: Fixed bug") {
		t.Fatalf("missing summary meta: %q", joined)
	}
	if !strings.Contains(joined, "Detailed explanation of the fix") {
		t.Fatalf("missing body: %q", joined)
	}
}

func TestRenderAssistant_SummaryMetaStreaming(t *testing.T) {
	ApplyTheme(uitheme.Default())
	content := `Tasks completed: X
Summary: Y

Body`

	block := &Block{
		Type:      BlockAssistant,
		Content:   content,
		Streaming: true,
	}
	lines := block.Render(80, "")
	plain := make([]string, len(lines))
	for i, line := range lines {
		plain[i] = terminaltext.StripANSI(line)
	}
	joined := strings.Join(plain, "\n")
	// During streaming, the summary meta rendering is skipped, but the raw content
	// (including the summary field text) is still shown as part of the body
	if !strings.Contains(joined, "Body") {
		t.Fatalf("missing body: %q", joined)
	}
	// The raw text of summary fields may appear in the content during streaming
	// (this is expected - the special weakened rendering is just skipped)
}

func TestIsASCIILettersOnly(t *testing.T) {
	tests := []struct {
		input string
		want  bool
	}{
		{"Okay", true},
		{"Sure", true},
		{"Let", true},
		{"Ok!", false},
		{"OK", true},
		{"123", false},
		{"", false},
		{"Hi there", false},
	}
	for _, tt := range tests {
		got := isASCIILettersOnly(tt.input)
		if got != tt.want {
			t.Errorf("isASCIILettersOnly(%q) = %v, want %v", tt.input, got, tt.want)
		}
	}
}

// TestStreamingCardHeadCacheMatchesColdRender guards the settled card-head
// cache: a warm streaming render (head cache populated by previous flushes)
// must produce byte-identical lines to a cold render of the same content.
func TestStreamingCardHeadCacheMatchesColdRender(t *testing.T) {
	ApplyTheme(uitheme.Default())
	content := strings.Repeat("First settled paragraph with prose.\n\nSecond settled paragraph with **bold** text.\n\n", 6) +
		"unsettled streaming tail without trailing newline"

	for _, tc := range []struct {
		name      string
		blockType BlockType
	}{
		{name: "assistant", blockType: BlockAssistant},
		{name: "thinking", blockType: BlockThinking},
	} {
		t.Run(tc.name, func(t *testing.T) {
			warm := &Block{ID: 7, Type: tc.blockType, Streaming: true}
			// Simulate streaming: render at a shorter prefix first so the head
			// cache is populated, then extend the content and re-render.
			warm.Content = content[:len(content)/2]
			_ = warm.Render(100, "")
			warm.Content = content
			warm.InvalidateCache()
			got := warm.Render(100, "")

			cold := &Block{ID: 7, Type: tc.blockType, Streaming: true, Content: content}
			want := cold.Render(100, "")

			if !reflect.DeepEqual(got, want) {
				t.Fatalf("warm streaming render diverged from cold render\nwarm lines=%d cold lines=%d", len(got), len(want))
			}
		})
	}
}

func TestRenderAssistantThinkingPartsStayWithinViewportWidth(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{
		ID:            2,
		Type:          BlockAssistant,
		ThinkingParts: []string{strings.Repeat("thinking content ", 20)},
		Content:       "done",
	}

	const width = 80
	viewport := NewViewport(width, 20)
	viewport.AppendBlock(block)
	for i, line := range strings.Split(viewport.Render("", nil, -1, 0, ""), "\n") {
		if got := ansi.StringWidth(terminaltext.StripANSI(line)); got > width {
			t.Fatalf("rendered line %d width = %d, want <= %d; line=%q", i, got, width, terminaltext.StripANSI(line))
		}
	}
}

func TestRenderThinkingLongLinesKeepRightPadding(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{
		ID:      261,
		Type:    BlockThinking,
		Content: strings.Repeat("x", 200),
	}

	const width = 80
	viewport := NewViewport(width, 20)
	viewport.AppendBlock(block)
	var target string
	for line := range strings.SplitSeq(viewport.Render("", nil, -1, 0, ""), "\n") {
		if strings.Contains(terminaltext.StripANSI(line), "xxx") {
			target = line
			break
		}
	}
	if target == "" {
		t.Fatalf("failed to locate thinking content line")
	}

	buf := newScreenBuffer(width, 1)
	uv.NewStyledString(target).Draw(buf, buf.Bounds())
	cells := buf.Line(0)
	lastContent := -1
	for i, cell := range cells {
		if cell.IsZero() || cell.Content == " " || cell.Content == "│" {
			continue
		}
		lastContent = i
	}
	if lastContent < 0 {
		t.Fatalf("failed to locate non-space thinking content in %q", terminaltext.StripANSI(target))
	}

	thinkingBg := colorOfTheme(currentStyles.Palette.ThinkingCardBg)
	checked := 0
	wantPadding := 2 + currentStyles.ThinkingCardStyle.GetPaddingRight()
	for i := lastContent + 1; i < len(cells) && checked < wantPadding; i++ {
		cell := cells[i]
		if cell.IsZero() || cell.Content != " " {
			continue
		}
		checked++
		if !colorsEqual(cell.Style.Bg, thinkingBg) {
			t.Fatalf("right padding cell at col %d background = %v, want thinking bg %v", i, cell.Style.Bg, thinkingBg)
		}
	}
	if checked < wantPadding {
		t.Fatalf("right padding spaces after content = %d, want at least %d; line=%q", checked, wantPadding, terminaltext.StripANSI(target))
	}
}
