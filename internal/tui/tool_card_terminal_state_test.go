package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/keakon/x/ansi"
	"github.com/mattn/go-runewidth"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/tui/terminaltext"
	uitheme "github.com/keakon/chord/internal/tui/theme"
)

func TestToolResultSummaryLineShowsTerminalStates(t *testing.T) {
	tests := []struct {
		name string
		blk  *Block
		want string
	}{
		{
			// The shared ↳ Cancelled envelope owns the cancellation, so the
			// summary line must stay empty instead of printing it twice.
			name: "cancelled generic",
			blk:  &Block{ToolName: "write", ResultDone: true, ResultStatus: message.ToolStatusCancelled, ResultContent: "cancelled"},
			want: "",
		},
		{
			name: "job_kill failed",
			blk:  &Block{ToolName: tools.NameJobKill, ResultDone: true, ResultStatus: message.ToolStatusError, ResultContent: "boom"},
			want: "",
		},
		{
			name: "shell failed",
			blk:  &Block{ToolName: tools.NameShell, ResultDone: true, ResultStatus: message.ToolStatusError, ResultContent: "boom"},
			want: "",
		},
		{
			name: "job_output failed",
			blk:  &Block{ToolName: tools.NameJobOutput, ResultDone: true, ResultStatus: message.ToolStatusError, ResultContent: "boom"},
			want: "",
		},
		{
			name: "delegate failed",
			blk:  &Block{ToolName: "delegate", ResultDone: true, ResultStatus: message.ToolStatusError, ResultContent: "boom"},
			want: "",
		},
		{
			name: "grep failed",
			blk:  &Block{ToolName: "grep", ResultDone: true, ResultStatus: message.ToolStatusError, ResultContent: "boom"},
			want: "",
		},
		{
			name: "glob failed",
			blk:  &Block{ToolName: "glob", ResultDone: true, ResultStatus: message.ToolStatusError, ResultContent: "boom"},
			want: "",
		},
		{
			name: "cancel failed",
			blk:  &Block{ToolName: "cancel", ResultDone: true, ResultStatus: message.ToolStatusError, ResultContent: "boom"},
			want: "",
		},
		{
			name: "notify failed",
			blk:  &Block{ToolName: "notify", ResultDone: true, ResultStatus: message.ToolStatusError, ResultContent: "boom"},
			want: "",
		},
		{
			// The shell card owns its own exit/output surface, and the
			// collapsed card names a background handle instead.
			name: "shell success has no inline summary",
			blk:  &Block{ToolName: tools.NameShell, ResultDone: true, ResultStatus: message.ToolStatusSuccess, ResultContent: "ok"},
			want: "",
		},
		{
			name: "job_output success has no inline summary",
			blk:  &Block{ToolName: tools.NameJobOutput, ResultDone: true, ResultStatus: message.ToolStatusSuccess, ResultContent: "out\n[status: completed]"},
			want: "",
		},
		{
			name: "job_kill success names the requested stop",
			blk:  &Block{ToolName: tools.NameJobKill, ResultDone: true, ResultStatus: message.ToolStatusSuccess, ResultContent: "job job-64 stopping (cancelled by job_kill)\n[status: stopping]"},
			want: "Stop requested",
		},
		{
			name: "delegate done summary",
			blk:  &Block{ToolName: "delegate", ResultDone: true, ResultStatus: message.ToolStatusSuccess, DoneSummary: "done"},
			want: "Done",
		},
		{
			name: "grep count",
			blk:  &Block{ToolName: "grep", ResultDone: true, ResultStatus: message.ToolStatusSuccess, ResultContent: "a.go:1:one\nb.go:2:two"},
			want: "2 matches",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := formatToolResultSummaryLine(tt.blk); got != tt.want {
				t.Fatalf("formatToolResultSummaryLine() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseJobResultID(t *testing.T) {
	tests := []struct {
		name   string
		result string
		want   string
	}{
		{
			name:   "background handle",
			result: "[background job 64] promoted after the foreground budget",
			want:   "64",
		},
		{
			name:   "leading blank lines are skipped",
			result: "\n  [background job 2] promoted  \n",
			want:   "2",
		},
		{
			name:   "empty",
			result: "",
			want:   "",
		},
		{
			name:   "plain output is not a handle",
			result: "hello\nworld",
			want:   "",
		},
		{
			name:   "handle is not the first line",
			result: "output line\n[background job 9] promoted",
			want:   "",
		},
		{
			name:   "empty id",
			result: "[background job ] promoted",
			want:   "",
		},
		{
			name:   "multi-word id",
			result: "[background job 64 extra] promoted",
			want:   "",
		},
		{
			name:   "missing closing bracket",
			result: "[background job 64",
			want:   "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseJobResultID(tt.result); got != tt.want {
				t.Fatalf("parseJobResultID(%q) = %q, want %q", tt.result, got, tt.want)
			}
		})
	}
}

// TestParseJobResultIDTruncatesOversizedID asserts the truncation contract
// rather than a fixed cut point. The cap is a display-width budget and the
// ellipsis is an East Asian ambiguous-width rune: go-runewidth gives it two
// columns under a CJK locale (LANG=zh_CN.UTF-8, RUNEWIDTH_EASTASIAN=1) and one
// otherwise, so the exact number of retained characters is environment
// dependent while the budget it must respect is not.
func TestParseJobResultIDTruncatesOversizedID(t *testing.T) {
	id := strings.Repeat("x", 40)
	got := parseJobResultID("[background job " + id + "] promoted")
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("parseJobResultID(oversized) = %q, want a truncated value ending in an ellipsis", got)
	}
	if width := runewidth.StringWidth(got); width > jobResultIDMaxWidth {
		t.Fatalf("truncated ID %q has display width %d, want at most %d", got, width, jobResultIDMaxWidth)
	}
	if kept := strings.TrimSuffix(got, "…"); kept == "" || !strings.HasPrefix(id, kept) {
		t.Fatalf("truncated ID %q is not a non-empty prefix of %q", got, id)
	}
}

// TestJobListSummaryLine pins the count parser: it counts job-shaped rows,
// two-space separators, and the "no background jobs" sentinel job_list emits,
// while label continuations and the truncation layer's guidance do not inflate
// the count.
func TestJobListSummaryLine(t *testing.T) {
	tests := []struct{ name, result, want string }{
		{"empty", "", "No jobs"},
		{"sentinel", "no background jobs", "No jobs"},
		{"legacy id", "job-1  running  5s  build", "1 job"},
		{"full legacy id", "job-1797357669600254000-732f2426263d39e2-35  running  2m58s  quiet 2m56s  build", "1 job"},
		{"single", "35  running  5s  build", "1 job"},
		{"three", "35  running  5s  no output 1s  build\n36  completed  1s  no output 0s  test\n42  completed  2s  no output 1s  lint", "3 jobs"},
		{"label continuation ignored", "35  running  5s  line one\nline two\nline three", "1 job"},
		{"label continuation with double spaces ignored", "35  running  5s  no output 1s  line one\necho  second", "1 job"},
		{"guidance line ignored", "35  running  5s  build\n\nResult truncated to fit; full output saved to artifact", "1 job"},
		{"non-job rows ignored", "a\nb\nc", "No jobs"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := jobListSummaryLine(tt.result); got != tt.want {
				t.Fatalf("jobListSummaryLine(%q) = %q, want %q", tt.result, got, tt.want)
			}
		})
	}
}

// TestJobOutputSummaryLine pins the count: the tool's own meta lines — the
// dropped-bytes notice, the anti-polling note and the trailing status — are not
// output, while a read that dropped earlier bytes still reports fresh output
// rather than a quiet "no new output".
func TestJobOutputSummaryLine(t *testing.T) {
	tests := []struct{ name, result, want string }{
		{"empty", "", "no new output"},
		{"status only", "[status: completed (exit code 0)]", "completed · no new output"},
		{"single line", "hello\n[status: running]", "running · 1 new line"},
		{"two lines", "hello\nworld\n[status: completed (exit code 0)]", "completed · 2 new lines"},
		{"blank lines ignored", "\nhello\n\nworld\n[status: running]", "running · 2 new lines"},
		{"notice is not output", "[notice] no new output across 2 consecutive non-blocking reads; stop polling.\n[status: running]", "running · no new output"},
		{"dropped bytes are output", "(skipped 4096 bytes of earlier output; recent log: /tmp/job.log)\n[status: running]", "running · new output (earlier skipped)"},
		{"dropped bytes with fresh tail", "(skipped 4096 bytes of earlier output)\nhello\n[status: failed (exit code 1)]", "failed · 1 new line"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := jobOutputSummaryLine(tt.result); got != tt.want {
				t.Fatalf("jobOutputSummaryLine(%q) = %q, want %q", tt.result, got, tt.want)
			}
		})
	}
}

// TestCollapsedJobListCardCountsItsJobs covers the folded card: job_list hides
// its rows behind the toggle, so the header carries the count instead of leaving
// the reader with a bare tool name.
func TestCollapsedJobListCardCountsItsJobs(t *testing.T) {
	ApplyTheme(uitheme.Default())
	const three = "35  running  5s  build\n36  completed  3s  test\n42  completed  1s  lint"
	tests := []struct {
		name     string
		result   string
		expanded bool
		want     string
	}{
		{name: "three jobs collapsed", result: three, want: "✓ ▸ job_list · 3 jobs"},
		{name: "one job collapsed", result: "35  running  5s  build", want: "✓ ▸ job_list · 1 job"},
		{name: "no jobs collapsed", result: "no background jobs", want: "✓ ▸ job_list · No jobs"},
		{name: "three jobs expanded", result: three, expanded: true, want: "✓ ▾ job_list · 3 jobs"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block := &Block{
				ID: 1, Type: BlockToolCall, ToolName: tools.NameJobList,
				Content: `{}`, ResultContent: tt.result, ResultDone: true,
				ResultStatus: message.ToolStatusSuccess, ToolCallDetailExpanded: tt.expanded,
			}
			plain := terminaltext.StripANSI(strings.Join(block.Render(100, ""), "\n"))
			if !strings.Contains(plain, tt.want) {
				t.Fatalf("job_list card missing %q:\n%s", tt.want, plain)
			}
		})
	}
}

// TestCollapsedJobOutputCardSummarizesItsRead covers the folded card:
// job_output hides its output behind the toggle, so the header reports what the
// read returned — the fresh line count, or the "no new output" that tells the
// reader (and the model's own next step) there is nothing new to poll for.
func TestCollapsedJobOutputCardSummarizesItsRead(t *testing.T) {
	ApplyTheme(uitheme.Default())
	tests := []struct{ name, result, want string }{
		{"fresh output", "line one\nline two\n[status: completed (exit code 0)]", "✓ ▸ job_output job-8 · completed · 2 new lines"},
		{"empty read", "[status: running]", "✓ ▸ job_output job-8 · running · no new output"},
		{"anti-polling notice", "[notice] no new output across 2 consecutive non-blocking reads; stop polling.\n[status: running]", "✓ ▸ job_output job-8 · running · no new output"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block := &Block{
				ID: 1, Type: BlockToolCall, ToolName: tools.NameJobOutput,
				Content: `{"job_id":"job-8"}`, ResultContent: tt.result, ResultDone: true,
				ResultStatus: message.ToolStatusSuccess,
			}
			plain := terminaltext.StripANSI(strings.Join(block.Render(120, ""), "\n"))
			if !strings.Contains(plain, tt.want) {
				t.Fatalf("job_output card missing %q:\n%s", tt.want, plain)
			}
		})
	}
}

// TestNarrowCollapsedJobOutputCardKeepsItsJobID covers the truncation priority
// behind that summary: the job id is the handle every later job_output /
// job_kill call needs, so it must survive a narrow card the way job_kill's id
// does, while the read summary yields first.
func TestNarrowCollapsedJobOutputCardKeepsItsJobID(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{
		ID: 1, Type: BlockToolCall, ToolName: tools.NameJobOutput,
		Content: `{"job_id":"job-8"}`, ResultContent: "line one\nline two\n[status: completed (exit code 0)]",
		ResultDone: true, ResultStatus: message.ToolStatusSuccess,
		PersistedDuration: int64(30 * time.Second),
	}
	wide := terminaltext.StripANSI(strings.Join(block.Render(120, ""), "\n"))
	if !strings.Contains(wide, "job-8 · completed · 2 new lines") {
		t.Fatalf("wide card should keep the job id and the read summary:\n%s", wide)
	}
	// The summary yields before the id: a card that still shows the read
	// summary shows the id too, and a tighter card drops the summary alone.
	sawIDWithoutSummary := false
	for width := 30; width <= 60; width += 2 {
		plain := terminaltext.StripANSI(strings.Join(block.Render(width, ""), "\n"))
		if strings.Contains(plain, "completed · 2 new lines") && !strings.Contains(plain, "job-8") {
			t.Fatalf("width %d kept the read summary but dropped the job id:\n%s", width, plain)
		}
		sawIDWithoutSummary = sawIDWithoutSummary || strings.Contains(plain, "job-8") && !strings.Contains(plain, "completed · 2 new lines")
	}
	if !strings.Contains(wide, "⏱ 30s") {
		t.Fatalf("wide card should keep the elapsed label when time is present:\n%s", wide)
	}
	if !sawIDWithoutSummary {
		t.Fatal("no width dropped the read summary while keeping the job id")
	}
}

// TestJobOutputHeaderSpendsItsWholeBudget covers the arithmetic behind that
// priority. The fit checks subtract the separator themselves, so the shared
// budget must not reserve it a second time: doing so kept every card inside its
// width but dropped the read summary several columns before it actually stopped
// fitting, defeating the priority order this header exists to implement.
func TestJobOutputHeaderSpendsItsWholeBudget(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{
		ID: 1, Type: BlockToolCall, ToolName: tools.NameJobOutput,
		Content: `{"job_id":"job-8"}`, ResultContent: "line one\nline two\n[status: running]",
		ResultDone: true, ResultStatus: message.ToolStatusSuccess,
		PersistedDuration: int64(30 * time.Second),
		// An ignored argument puts the styled option group on the header too,
		// so the suffix width has to account for the group, the summary and
		// the separator joining them.
		Audit: &message.ToolArgsAudit{
			OriginalArgsJSON:  `{"job_id":"job-8","path":"sub"}`,
			EffectiveArgsJSON: `{"job_id":"job-8"}`,
			IgnoredArgs: []message.IgnoredToolArg{{
				Path:      "args.path",
				ValueJSON: `"sub"`,
				Reason:    message.IgnoredToolArgReasonUnrecognized,
			}},
		},
	}
	for width := 36; width <= 80; width++ {
		header := ""
		for _, line := range block.Render(width, "") {
			plain := strings.TrimRight(terminaltext.StripANSI(line), " ")
			if strings.Contains(plain, "job-8") {
				header = plain
				break
			}
		}
		if header == "" {
			t.Fatalf("width %d rendered no header carrying the job id", width)
		}
		if used := ansi.StringWidth(header); used > width {
			t.Fatalf("width %d overflowed to %d columns: %q", width, used, header)
		}
	}

	// The card keeps a margin the header never sees, so the budget itself is
	// checked against the width the renderer actually passes down.
	headerLine := "    ✓ ▸ job_output"
	grayPart := currentStyles.DimStyle.Render("(path=sub)")
	const summarySegment = " · 2 new lines"
	// Both sides of the arithmetic below use the metric the renderer uses:
	// lipgloss pads the card with ansi.StringWidth, so a runewidth-based
	// expectation would accept a header that drops a fitting suffix.
	segmentWidth := ansi.StringWidth(summarySegment)
	for maxWidth := 24; maxWidth <= 80; maxWidth++ {
		plain := terminaltext.StripANSI(appendJobOutputHeaderDetails(headerLine, "job-8", grayPart, "2 new lines", "30s", maxWidth))
		used := ansi.StringWidth(plain)
		if used > maxWidth {
			t.Fatalf("maxWidth %d overflowed to %d columns: %q", maxWidth, used, plain)
		}
		if strings.Contains(plain, "2 new lines") {
			continue
		}
		if spare := maxWidth - used - segmentWidth; spare >= 0 {
			t.Fatalf("maxWidth %d dropped the read summary with %d columns to spare: %q", maxWidth, spare, plain)
		}
	}
}

// TestNarrowJobOutputCardKeepsIDWhenElapsedIsPresent covers the narrow card
// with a real elapsed time on the header: the read summary yields before the
// elapsed label, and the id is joined last.
func TestNarrowJobOutputCardKeepsIDWhenElapsedIsPresent(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{
		ID: 1, Type: BlockToolCall, ToolName: tools.NameJobOutput,
		Content:           `{"job_id":"job-8"}`,
		ResultContent:     "line one\nline two\n[status: running]",
		ResultDone:        true,
		ResultStatus:      message.ToolStatusSuccess,
		PersistedDuration: int64(30 * time.Second),
	}
	wide := terminaltext.StripANSI(strings.Join(block.Render(120, ""), "\n"))
	if !strings.Contains(wide, "job-8 · running · 2 new lines · ⏱ 30s") {
		t.Fatalf("wide card should carry the id, read summary and elapsed label:\n%s", wide)
	}
	sawIDWithoutSummary := false
	for width := 30; width <= 60; width += 2 {
		plain := terminaltext.StripANSI(strings.Join(block.Render(width, ""), "\n"))
		if strings.Contains(plain, "2 new lines") && !strings.Contains(plain, "job-8") {
			t.Fatalf("width %d kept the read summary but dropped the job id:\n%s", width, plain)
		}
		sawIDWithoutSummary = sawIDWithoutSummary || strings.Contains(plain, "job-8") && !strings.Contains(plain, "2 new lines") && !strings.Contains(plain, "⏱ 30s")
	}
	if !sawIDWithoutSummary {
		t.Fatal("no width dropped the read summary while keeping the job id")
	}
}

// TestCollapsedShellCardNamesItsJobID covers the reason the collapsed shell
// header carries the ID at all: the job handle must be readable without
// expanding, because it is the argument every later job_output / job_kill call
// needs.
func TestCollapsedShellCardNamesItsJobID(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{
		ID:                     1,
		Type:                   BlockToolCall,
		ToolName:               tools.NameShell,
		Collapsed:              true,
		Content:                `{"command":".venv/bin/python -u step1_local_run.py","description":"batch run"}`,
		ResultContent:          "[background job 64] promoted after the foreground budget",
		ResultDone:             true,
		ResultStatus:           message.ToolStatusSuccess,
		ToolCallDetailExpanded: false,
	}
	plain := terminaltext.StripANSI(strings.Join(block.Render(100, ""), "\n"))
	if !strings.Contains(plain, "batch run · 64") {
		t.Fatalf("collapsed shell card should name its job id on the header; got:\n%s", plain)
	}
	// The handle is an argument-level fact on the header line, not a body row
	// that re-labels itself as a status.
	if strings.Contains(plain, "Status") || strings.Contains(plain, "↳ 64") {
		t.Fatalf("collapsed shell card should keep the bare job handle on its header; got:\n%s", plain)
	}
	// The rest of the result body stays behind the disclosure toggle.
	if strings.Contains(plain, "promoted after the foreground budget") {
		t.Fatalf("collapsed shell card should not expand the result body; got:\n%s", plain)
	}
}

// TestCollapsedShellCardOmitsHandleForForegroundRun guards the other side: a
// foreground result carries no handle, so no "Background job" row may appear.
func TestCollapsedShellCardOmitsHandleForForegroundRun(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{
		ID:            1,
		Type:          BlockToolCall,
		ToolName:      tools.NameShell,
		Collapsed:     true,
		Content:       `{"command":"echo hi","description":"quick"}`,
		ResultContent: "hi",
		ResultDone:    true,
		ResultStatus:  message.ToolStatusSuccess,
	}
	plain := terminaltext.StripANSI(strings.Join(block.Render(100, ""), "\n"))
	if strings.Contains(plain, "Background job") {
		t.Fatalf("foreground shell card must not claim a background job; got:\n%s", plain)
	}
}

// TestCollapsedJobKillCardKeepsOneID guards the asymmetry with shell: the job ID
// is an argument here, so the header already names it and the summary must stay
// a bare "Stop requested" label instead of echoing it a second time.
func TestCollapsedJobKillCardKeepsOneID(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{
		ID:                     1,
		Type:                   BlockToolCall,
		ToolName:               tools.NameJobKill,
		Collapsed:              true,
		Content:                `{"job_id":"job-64"}`,
		ResultContent:          "job job-64 stopping (cancelled by job_kill)\n[status: stopping]",
		ResultDone:             true,
		ResultStatus:           message.ToolStatusSuccess,
		ToolCallDetailExpanded: false,
	}
	plain := terminaltext.StripANSI(strings.Join(block.Render(100, ""), "\n"))
	if !strings.Contains(plain, "✓ ▸ job_kill job-64 · Stop requested") {
		t.Fatalf("collapsed job_kill should inline the stop acknowledgment on its header; got:\n%s", plain)
	}
	if strings.Contains(plain, "↳ Stop requested") {
		t.Fatalf("collapsed job_kill should not repeat the acknowledgment in a body row; got:\n%s", plain)
	}
	if strings.Count(plain, "job-64") != 1 {
		t.Fatalf("job_kill should name the job ID exactly once; got %d:\n%s", strings.Count(plain, "job-64"), plain)
	}
	if !strings.Contains(plain, "Stop requested") {
		t.Fatalf("job_kill lost its state label; got:\n%s", plain)
	}
}

func TestExpandedShellCardShowsFullResultBody(t *testing.T) {
	ApplyTheme(uitheme.Default())
	block := &Block{
		ID:                     1,
		Type:                   BlockToolCall,
		ToolName:               tools.NameShell,
		Collapsed:              false,
		Content:                `{"command":".venv/bin/python -u step1_local_run.py","description":"batch run"}`,
		ResultContent:          "[background job 64] promoted after the foreground budget",
		ResultDone:             true,
		ResultStatus:           message.ToolStatusSuccess,
		ToolCallDetailExpanded: true,
	}
	plain := terminaltext.StripANSI(strings.Join(block.Render(100, ""), "\n"))
	for _, want := range []string{"Command", "step1_local_run.py", "Output", "[background job 64]", "Exit: 0"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("expanded shell card missing %q; got:\n%s", want, plain)
		}
	}
}

func TestExpandedToolResultRendersTerminalStateSummary(t *testing.T) {
	block := &Block{
		Type:                   BlockToolCall,
		ToolName:               tools.NameJobKill,
		Collapsed:              false,
		Content:                `{"job_id":"job-64"}`,
		ResultDone:             true,
		ResultStatus:           message.ToolStatusError,
		ResultContent:          "job not found",
		ToolCallDetailExpanded: true,
	}
	joined := terminaltext.StripANSI(strings.Join(block.Render(100, ""), "\n"))
	for _, want := range []string{tools.NameJobKill, "✗", "Error:", "job not found"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expanded tool card missing %q; got:\n%s", want, joined)
		}
	}
}
