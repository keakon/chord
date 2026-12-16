package requesttrim

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tooloutput"
	"github.com/keakon/chord/internal/tools"
)

func TestLooksLikeBuildLikeLogIncludesPatch(t *testing.T) {
	ctx := Context{
		ToolName: tools.NameApplyPatch,
		Content:  "Diagnostics:\nwarning: unused variable\n",
	}
	if !looksLikeBuildLikeLog(ctx) {
		t.Fatal("patch diagnostics output should be treated as build-like log")
	}
}

// A tool result is already age 1 at the first request whose response can react
// to it, so size-based summarization must not fire before age 2: the model has
// to see every fresh payload in full exactly once. Age-1 reduction shipped
// summaries of outputs the model had never seen, which it reported to users as
// "output truncated".
func TestFreshToolOutputsAreNeverSummarizedAtFirstSight(t *testing.T) {
	policy := DefaultPolicy()
	bigShellSuccess := strings.Repeat("pipeline case line\n", 300)
	bigSearch := func() string {
		var b strings.Builder
		for i := range 200 {
			b.WriteString("internal/agent/file")
			b.WriteString(strconv.Itoa(i))
			b.WriteString(".go:12: match line\n")
		}
		return b.String()
	}()
	diagnostics := "Replaced 1 occurrence\n\nDiagnostics:\n[E] 10:1 [F821] Undefined name `x`\n[E] 11:1 another diagnostic"
	for _, tc := range []struct {
		name        string
		ctx         Context
		reducibleAt int
	}{
		{name: "shell success", ctx: Context{ToolName: tools.NameShell, Content: bigShellSuccess, Policy: policy}, reducibleAt: policy.ShellSuccessAgeTurns},
		{name: "search result", ctx: Context{ToolName: tools.NameGrep, Content: bigSearch, Policy: policy}, reducibleAt: policy.ReadLikeAgeTurns},
		{name: "edit diagnostics", ctx: Context{ToolName: tools.NameEdit, Content: diagnostics, Policy: policy}, reducibleAt: policy.ErrorAgeTurns},
	} {
		tc.ctx.Age = 1
		if got := Classify(tc.ctx).Class; got != None {
			t.Fatalf("%s at first sight (age 1) classified %q, want none", tc.name, got)
		}
		tc.ctx.Age = tc.reducibleAt
		if got := Classify(tc.ctx).Class; got == None {
			t.Fatalf("%s at age %d should be reducible, got none", tc.name, tc.reducibleAt)
		}
	}
	diagCtx := Context{ToolName: tools.NameEdit, Content: diagnostics, Age: policy.ErrorAgeTurns, Policy: policy}
	if got := Classify(diagCtx).Class; got != Diagnostics {
		t.Fatalf("edit diagnostics at ErrorAgeTurns classified %q, want diagnostics", got)
	}
	// Validity markers are not payload thinning: a stale read renders its
	// marker immediately instead of exposing misleading content for a round.
	staleRead := Context{
		ToolName:        tools.NameRead,
		Content:         "READ_RESULT lines=1-400 total=400\n" + strings.Repeat("stale content line\n", 300),
		Policy:          policy,
		Age:             1,
		ReadInvalidated: true,
	}
	if got := Classify(staleRead).Class; got != ReadLike {
		t.Fatalf("invalidated read at age 1 classified %q, want read_like validity marker", got)
	}
}

// A failing tool result is the strongest signal in its payload: while it is
// younger than the error age it must stay complete (the model is about to act
// on it), and shape-based rules (search, build-log, JSON) must never miscast a
// failure's path:line:col lines as a search hit. Once aged, the error summary
// still keeps the failing paths/lines and the tail.
func TestFailedToolOutputStaysCompleteUntilErrorAge(t *testing.T) {
	policy := DefaultPolicy()
	diagnostics := []string{
		"./internal/agent/main.go:23:5: undefined: foo",
		"./internal/agent/main.go:24:9: undefined: bar",
		"./internal/generated sources/main.go:25:2: undefined: baz",
	}
	content := "go build ./...\n" + strings.Join(diagnostics, "\n") + "\n" +
		strings.Repeat("build log filler line\n", 200)
	ctx := Context{
		ToolName:   tools.NameShell,
		Content:    content,
		ToolStatus: message.ToolStatusError,
		Age:        policy.ErrorAgeTurns - 1,
		Policy:     policy,
	}
	if got := Classify(ctx).Class; got != None {
		t.Fatalf("young failed output classified %q, want none (keep complete)", got)
	}
	ctx.Age = policy.ErrorAgeTurns
	if got := Classify(ctx).Class; got != requestReductionToolError {
		t.Fatalf("aged failed output classified %q, want tool_error", got)
	}
	reduced, rule, ok := Render(requestReductionToolError, ctx)
	if !ok || rule != "error" {
		t.Fatalf("reduction = (%q, %q, %v), want error summary", reduced, rule, ok)
	}
	for _, want := range diagnostics {
		if !strings.Contains(reduced, want) {
			t.Fatalf("error summary lost %q: %q", want, reduced)
		}
	}
}

// A cancelled result is not an error: it must not adopt the tool-error
// semantics, even past the error age, when its payload carries no error.
func TestCancelledToolOutputIsNotTreatedAsFailed(t *testing.T) {
	policy := DefaultPolicy()
	ctx := Context{
		ToolName:   tools.NameShell,
		Content:    strings.Repeat("plain log line\n", 60),
		ToolStatus: message.ToolStatusCancelled,
		Age:        policy.ErrorAgeTurns + 2,
		Policy:     policy,
	}
	if got := Classify(ctx).Class; got == requestReductionToolError {
		t.Fatalf("cancelled output classified as tool_error, want a non-error class")
	}
}

// The diagnostics summary threshold comes from the configured policy
// (ErrorAgeTurns), not a hardcoded constant: raising it keeps edit-diagnostics
// output complete for longer.
func TestDiagnosticsReductionAgeComesFromPolicy(t *testing.T) {
	policy := DefaultPolicy()
	policy.ErrorAgeTurns = 5
	ctx := Context{
		ToolName: tools.NameApplyPatch,
		Content:  "Replaced 1 occurrence\n\nDiagnostics:\n[E] 10:1 [F821] Undefined name `x`",
		Policy:   policy,
		Age:      3,
	}
	if got := Classify(ctx).Class; got != None {
		t.Fatalf("edit diagnostics below the configured age classified %q, want none", got)
	}
	ctx.Age = policy.ErrorAgeTurns
	if got := Classify(ctx).Class; got != Diagnostics {
		t.Fatalf("edit diagnostics at the configured age classified %q, want diagnostics", got)
	}
}

// A large edit-diagnostics block must not be miscast as a build log by the
// read-like gate while it is younger than the diagnostics summary age; it
// stays complete until the configured ErrorAgeTurns.
func TestEditDiagnosticsLargeOutputStaysCompleteBeforeSummaryAge(t *testing.T) {
	policy := DefaultPolicy()
	content := "Replaced 1 occurrence\n\nDiagnostics:\n" + strings.Repeat("[E] 3:4 [E1] undefined name `x`\n", 200)
	ctx := Context{
		ToolName: tools.NameApplyPatch,
		Content:  content,
		Age:      policy.ErrorAgeTurns - 1,
		Policy:   policy,
	}
	if len(ctx.Content) <= policy.ReadLikeOutputBytes {
		t.Fatalf("test fixture must exceed the read-like size gate (%d bytes)", policy.ReadLikeOutputBytes)
	}
	if got := Classify(ctx).Class; got != None {
		t.Fatalf("young large diagnostics classified %q, want none (keep complete)", got)
	}
	ctx.Age = policy.ErrorAgeTurns
	if got := Classify(ctx).Class; got != Diagnostics {
		t.Fatalf("large diagnostics at the summary age classified %q, want diagnostics", got)
	}
	reduced, rule, ok := Render(Diagnostics, ctx)
	if !ok || rule != "diagnostics" {
		t.Fatalf("reduction = (%q, %q, %v), want diagnostics summary", reduced, rule, ok)
	}
	if !strings.Contains(reduced, "undefined name") {
		t.Fatalf("diagnostics summary lost the location lines: %q", reduced)
	}
}

func TestDiffReductionUsesReviewSummaryInsteadOfLogSummary(t *testing.T) {
	content := "diff --git a/internal/llm/errors.go b/internal/llm/errors.go\n" +
		"--- a/internal/llm/errors.go\n+++ b/internal/llm/errors.go\n" +
		"@@ -10,2 +10,3 @@\n-error: old branch\n+return failedReplayError\n+return nil\n"
	ctx := Context{
		ToolName: tools.NameShell,
		Content:  content,
		Policy: func() Policy {
			p := DefaultPolicy()
			p.ShellSuccessBytes = 1
			p.ReadLikeOutputBytes = 1
			return p
		}(),
	}
	ctx.Age = ctx.Policy.DiffProtectAgeTurns
	if got := Classify(ctx).Class; got != requestReductionDiff {
		t.Fatalf("class = %q, want diff", got)
	}
	reduced, rule, ok := Render(requestReductionDiff, ctx)
	if !ok || rule != "diff" {
		t.Fatalf("reduction = (%q, %q, %v), want diff summary", reduced, rule, ok)
	}
	if strings.Contains(reduced, "errors=") || strings.Contains(reduced, "failed=") {
		t.Fatalf("diff was rendered as a log summary: %q", reduced)
	}
	for _, want := range []string{"git diff summarized", "internal/llm/errors.go", "hunks=1", "failedReplayError"} {
		if !strings.Contains(reduced, want) {
			t.Fatalf("diff summary missing %q: %q", want, reduced)
		}
	}
}

func TestDiffReductionProtectsReviewEvidenceUntilDedicatedAge(t *testing.T) {
	content := strings.Repeat("diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-old\n+new\n", 60)
	policy := DefaultPolicy()
	for _, tc := range []struct {
		age  int
		want Class
	}{
		{age: policy.DiffProtectAgeTurns - 1, want: None},
		{age: policy.DiffProtectAgeTurns, want: requestReductionDiff},
	} {
		ctx := Context{ToolName: tools.NameShell, Content: content, Age: tc.age, Policy: policy}
		if got := Classify(ctx).Class; got != tc.want {
			t.Fatalf("age %d class = %q, want %q", tc.age, got, tc.want)
		}
	}
}

func TestFailedDiffKeepsToolErrorSemantics(t *testing.T) {
	content := strings.Repeat("diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-old\n+new\n", 60)
	policy := DefaultPolicy()
	ctx := Context{
		ToolName:   tools.NameShell,
		Content:    content,
		ToolStatus: message.ToolStatusError,
		Age:        policy.DiffProtectAgeTurns,
		Policy:     policy,
	}
	if got := Classify(ctx).Class; got != requestReductionToolError {
		t.Fatalf("failed diff class = %q, want tool error", got)
	}
}

func TestDiffSummarySupportsApplyPatchAndBoundsChanges(t *testing.T) {
	var content strings.Builder
	content.WriteString("*** Begin Patch\n*** Update File: internal/agent/a.go\n")
	for i := range 100 {
		content.WriteString("@@ -1 +1 @@\n")
		content.WriteString("-old line\n")
		content.WriteString("+new line ")
		content.WriteString(strconv.Itoa(i))
		content.WriteByte('\n')
	}
	content.WriteString("*** End Patch\n")
	reduced := reduceDiffOutputSummary(content.String())
	for _, want := range []string{"internal/agent/a.go", "hunks=100", "changes=200", "changes omitted"} {
		if !strings.Contains(reduced, want) {
			t.Fatalf("ApplyPatch summary missing %q: %q", want, reduced)
		}
	}
	if len(reduced) > 8*1024 {
		t.Fatalf("diff summary is not bounded: %d bytes", len(reduced))
	}
}

func TestDiffSummarySupportsPlainUnifiedDiff(t *testing.T) {
	content := "--- a/old.go\n+++ b/new.go\n@@ -1 +1 @@\n-old\n+new\n" +
		"--- a/second.go\n+++ b/second.go\n@@ -2 +2 @@\n-before\n+after\n"
	reduced := reduceDiffOutputSummary(content)
	if !strings.Contains(reduced, "new.go") || !strings.Contains(reduced, "second.go") || strings.Count(reduced, "hunks=1") != 2 {
		t.Fatalf("unified diff summary lost structure: %q", reduced)
	}
}

func TestDiffSummaryDoesNotDuplicateStandardGitFiles(t *testing.T) {
	var content strings.Builder
	for i := 1; i <= 13; i++ {
		content.WriteString("diff --git a/f")
		content.WriteString(strconv.Itoa(i))
		content.WriteString(".txt b/f")
		content.WriteString(strconv.Itoa(i))
		content.WriteString(".txt\n")
		content.WriteString("index 3367afd..3e75765 100644\n")
		content.WriteString("--- a/f")
		content.WriteString(strconv.Itoa(i))
		content.WriteString(".txt\n")
		content.WriteString("+++ b/f")
		content.WriteString(strconv.Itoa(i))
		content.WriteString(".txt\n")
		content.WriteString("@@ -1 +1 @@\n-old\n+new\n")
	}

	reduced := reduceDiffOutputSummary(content.String())
	for i := 1; i <= 12; i++ {
		name := "f" + strconv.Itoa(i) + ".txt"
		if strings.Count(reduced, name) != 1 {
			t.Fatalf("standard Git diff file %s appears %d times: %q", name, strings.Count(reduced, name), reduced)
		}
	}
	if strings.Contains(reduced, "f13.txt") || !strings.Contains(reduced, "additional files omitted") {
		t.Fatalf("standard Git diff should bound and report omitted files: %q", reduced)
	}
}

func TestDiffRecognitionProtectsBinaryModeAndRenameEvidence(t *testing.T) {
	policy := DefaultPolicy()
	for _, tc := range []struct {
		content string
		name    string
		kind    string
	}{
		{content: "diff --git a/blob.bin b/blob.bin\nindex 0000000..1111111 100644\nGIT binary patch\nliteral 4\n", name: "blob.bin", kind: "binary"},
		{content: "diff --git a/script b/script\nold mode 100644\nnew mode 100755\n", name: "script", kind: "mode"},
		{content: "diff --git a/old.go b/new.go\nsimilarity index 95%\nrename from old.go\nrename to new.go\n", name: "new.go", kind: "rename"},
	} {
		ctx := Context{ToolName: tools.NameShell, Content: tc.content, Age: 1, Policy: policy}
		if got := Classify(ctx).Class; got != None {
			t.Fatalf("diff metadata was not protected: class=%q content=%q", got, tc.content)
		}
		summary := reduceDiffOutputSummary(tc.content)
		if !strings.Contains(summary, tc.name) || !strings.Contains(summary, "kind="+tc.kind) {
			t.Fatalf("diff summary = %q, want name=%q kind=%q", summary, tc.name, tc.kind)
		}
	}
}

// A read output that is both repeated (an identical call appears later) and
// invalidated/superseded must classify as read_like so every reduction path
// renders the same validity-marked summary. Returning the repeated marker here
// while the frozen incremental path force-refreshes the same message to the
// truncated=stale/superseded shape made the two renderings alternate across
// requests, rewriting the cached prefix each time.
func TestRepeatedInvalidatedReadClassifiesAsReadLikeNotRepeated(t *testing.T) {
	content := "READ_RESULT lines=1-40 total=40\n" + strings.Repeat("source line\n", 40)
	base := Context{
		ToolName: tools.NameRead,
		Content:  content,
		Age:      2,
		Repeated: true,
		Policy:   DefaultPolicy(),
	}

	for _, tc := range []struct {
		name        string
		invalidated bool
		superseded  bool
		want        Class
	}{
		{name: "superseded", superseded: true, want: ReadLike},
		{name: "invalidated", invalidated: true, want: ReadLike},
		{name: "still_valid", want: requestReductionRepeated},
	} {
		ctx := base
		ctx.ReadInvalidated = tc.invalidated
		ctx.ReadSuperseded = tc.superseded
		if got := Classify(ctx).Class; got != tc.want {
			t.Fatalf("%s: class = %q, want %q", tc.name, got, tc.want)
		}
	}

	// The read_like rendering must be deterministic and carry the truncated=
	// marker stableReductionSurfaceNeedsReview treats as settled.
	ctx := base
	ctx.ReadSuperseded = true
	first, rule, ok := Render(ReadLike, ctx)
	if !ok || rule != "read_like" {
		t.Fatalf("reduction = (rule=%q, ok=%v), want read_like", rule, ok)
	}
	if !strings.Contains(first, "truncated="+tools.ReadTruncatedSuperseded) {
		t.Fatalf("summary missing superseded marker: %q", first)
	}
	second, _, _ := Render(ReadLike, ctx)
	if first != second {
		t.Fatalf("read_like rendering is not deterministic:\n%q\nvs\n%q", first, second)
	}
}

// An invalidated or superseded read renders its validity marker regardless of
// size. The frozen incremental path force-refreshes such reads unconditionally,
// so gating the full scan on compactReadLikeOutputBytes made the two paths disagree on
// small reads and rewrite the cached prefix on alternating requests.
func TestInvalidatedReadRendersValidityMarkerBelowSizeGate(t *testing.T) {
	base := Context{
		ToolName: tools.NameRead,
		Content:  "READ_RESULT lines=1-2 total=2\npackage agent\n",
		Age:      0,
		Policy:   DefaultPolicy(),
	}
	if len(base.Content) > base.Policy.ReadLikeOutputBytes {
		t.Fatalf("fixture must sit below the size gate: %d bytes", len(base.Content))
	}
	for _, tc := range []struct {
		name        string
		invalidated bool
		superseded  bool
		want        Class
	}{
		{name: "invalidated", invalidated: true, want: ReadLike},
		{name: "superseded", superseded: true, want: ReadLike},
		{name: "valid", want: None},
	} {
		ctx := base
		ctx.ReadInvalidated = tc.invalidated
		ctx.ReadSuperseded = tc.superseded
		if got := Classify(ctx).Class; got != tc.want {
			t.Fatalf("%s: class = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Go and Rust test runners report failures as "--- FAIL: Name" and a bare
// "FAIL\tpkg" line, which match none of the longer "failed"/"failure" markers.
// Such output must stay protected while recent and keep its failing lines once
// summarized, instead of collapsing to "no preserved log lines".
func TestTestRunnerFailureLinesAreRecognizedAsFailureEvidence(t *testing.T) {
	content := "--- FAIL: TestSomething (0.01s)\n    x_test.go:12: mismatch\nFAIL\tgithub.com/keakon/chord/internal/agent\t1.2s\n" +
		strings.Repeat("ok      github.com/keakon/chord/internal/quiet\t0.1s\n", 200)
	ctx := Context{
		ToolName:   tools.NameShell,
		Content:    content,
		ToolStatus: "success",
		Age:        1,
		Policy:     DefaultPolicy(),
	}
	if !isHighRiskToolOutput(ctx) {
		t.Fatal("a failing test run must count as recent high-risk output")
	}
	if got := Classify(ctx).Class; got != None {
		t.Fatalf("class = %q, want the recent high-risk protection", got)
	}
	ctx.Age = ctx.Policy.HighRiskProtectAgeTurns
	if got := Classify(ctx).Class; got != requestReductionLongLog {
		t.Fatalf("aged class = %q, want long_log", got)
	}
	summary := reduceLongLogOutputSummary(ctx)
	if !strings.Contains(summary, "--- FAIL: TestSomething") {
		t.Fatalf("summary dropped the failing case: %q", summary)
	}
}

func TestSummarizeJSONObjectEntriesKeepsScalarValues(t *testing.T) {
	content := `{"error":"permission denied on /etc/hosts","code":403,"retry_after":30,"nested":{"x":1,"y":[2,3]},"ok":true,"nil":null,"arr":[1,2,3]}`
	var decoded any
	if err := json.Unmarshal([]byte(content), &decoded); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	obj, ok := decoded.(map[string]any)
	if !ok {
		t.Fatalf("fixture type: %T", decoded)
	}
	lines := summarizeJSONObjectEntries(obj)
	joined := strings.Join(lines, "\n")
	// Scalar values must survive: the exact fields a model re-reads. Keys are
	// quoted by summarizeJSONKey; assert on the value content plus quoted key.
	if !strings.Contains(joined, `"error": "permission denied on /etc/hosts"`) {
		t.Fatalf("object summary dropped string value: %q", joined)
	}
	if !strings.Contains(joined, `"code": 403`) {
		t.Fatalf("object summary dropped number value: %q", joined)
	}
	if !strings.Contains(joined, `"retry_after": 30`) {
		t.Fatalf("object summary dropped number value: %q", joined)
	}
	if !strings.Contains(joined, `"ok": true`) {
		t.Fatalf("object summary dropped bool value: %q", joined)
	}
	if !strings.Contains(joined, `"nil": null`) {
		t.Fatalf("object summary dropped null value: %q", joined)
	}
	// Nested containers collapse to shape markers, not bare keys.
	if !strings.Contains(joined, `"nested": {"x", "y"}`) {
		t.Fatalf("nested object should collapse to key shape: %q", joined)
	}
	if !strings.Contains(joined, `"arr": [3 items]`) {
		t.Fatalf("nested array should collapse to item count: %q", joined)
	}
}

func TestSummarizeJSONObjectEntriesTruncatesKeyList(t *testing.T) {
	obj := map[string]any{}
	for i := range 20 {
		obj[fmt.Sprintf("k%02d", i)] = i
	}
	lines := summarizeJSONObjectEntries(obj)
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "+12 more keys omitted") {
		t.Fatalf("expected omission tail, got %q", joined)
	}
	if strings.Contains(joined, "k19:") {
		t.Fatalf("overflow keys should be omitted: %q", joined)
	}
}

func TestSummarizeJSONArrayItemsSamplesFirstMiddleLast(t *testing.T) {
	items := make([]any, 7)
	for i := range items {
		items[i] = fmt.Sprintf("item-%d", i)
	}
	lines := summarizeJSONArrayItems(items, 3)
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "[0]") || !strings.Contains(joined, "[3]") || !strings.Contains(joined, "[6]") {
		t.Fatalf("expected first/middle/last sampling, got %q", joined)
	}
	if strings.Contains(joined, "[1]") || strings.Contains(joined, "[5]") {
		t.Fatalf("unexpected interior-only indices in 3-item sample: %q", joined)
	}
}

func TestNumberedSourceStats(t *testing.T) {
	content := "1 package main\n\n3 func main() {\n5\tfmt.Println(\"x\")\n"
	meaningful, note := numberedSourceStats(content)
	if meaningful != 3 {
		t.Fatalf("meaningful lines = %d, want 3", meaningful)
	}
	if note != " range=1-5" {
		t.Fatalf("range note = %q, want range=1-5", note)
	}
	if _, note := numberedSourceStats("no numbers here\nplain text\n"); note != "" {
		t.Fatalf("range note = %q, want empty", note)
	}
	if _, note := numberedSourceStats("42 only line\n"); note != " range=42" {
		t.Fatalf("single line range note = %q, want range=42", note)
	}
}

func TestParseNumberedSourceLine(t *testing.T) {
	for _, tc := range []struct {
		line    string
		wantNum int
		wantOk  bool
	}{
		{line: "12 func main() {", wantNum: 12, wantOk: true},
		{line: "  3\t\timport \"fmt\"", wantNum: 3, wantOk: true},
		{line: "1 package main", wantNum: 1, wantOk: true},
		{line: "123", wantOk: false},    // all digits, no content
		{line: "123abc", wantOk: false}, // no separator after digits
		{line: "func main() {", wantOk: false},
		{line: "", wantOk: false},
	} {
		num, ok := parseNumberedSourceLine(tc.line)
		if ok != tc.wantOk || (ok && num != tc.wantNum) {
			t.Fatalf("parseNumberedSourceLine(%q) = (%d, %v), want num=%d ok=%v", tc.line, num, ok, tc.wantNum, tc.wantOk)
		}
	}
}

// A commit listing is not a build log. `git log --oneline` prints one commit
// per line, and a subject such as "fix(tools): improve match-failure recovery"
// contains "fail"; classifying the listing as a build log routes it through
// the signal-based log summary, which keeps only the marker line and drops
// every other commit. That misread a 30-commit range as a single commit and
// held the wrong conclusion for dozens of requests.
func TestLooksLikeBuildLikeLogIgnoresIncidentalMarkerInListing(t *testing.T) {
	commitLog := strings.Join([]string{
		"cde48810 feat(agent): add the context reduction frontier",
		"58ba8e1d fix(tools): improve edit/apply_patch match-failure recovery",
		"a625b9b8 docs: describe the retained recent messages budget",
		"7f10c2d4 refactor(llm): fold the retry helpers together",
	}, "\n")
	ctx := Context{ToolName: tools.NameShell, Content: commitLog}
	if looksLikeBuildLikeLog(ctx) {
		t.Fatal("a commit listing with one incidental 'failure' subject must not be a build log")
	}
	// A real runner still classifies: it leads a line with the verdict.
	ctx.Content = "ok  \tgithub.com/x/y\t0.2s\n--- FAIL: TestThing (0.00s)\n"
	if !looksLikeBuildLikeLog(ctx) {
		t.Fatal("a failing test run must still be treated as a build log")
	}
	// So does output whose markers span more than one line.
	ctx.Content = "warning: unused import\nerror: undefined name\n"
	if !looksLikeBuildLikeLog(ctx) {
		t.Fatal("multi-marker output must still be treated as a build log")
	}
}

// A timestamp is not a path:line:text hit. Parsing `12:34:56 INFO ...` as line
// 34 of a file named "12" made plain logs look like search results, and the
// search summary then asserts a match count and a preserved query for output
// that never was a search.
func TestSearchResultParsingRejectsTimestampedLogLines(t *testing.T) {
	for _, line := range []string{
		"12:34:56 INFO starting the worker pool",
		"2026-09-06 12:34:56 WARN retrying the upstream call",
		"10:00:03 request completed in 12ms",
	} {
		if _, _, _, ok := parseSearchResultLine(line); ok {
			t.Fatalf("timestamped log line parsed as a search hit: %q", line)
		}
	}
	logOutput := "12:34:56 INFO starting\n12:34:57 INFO listening on :8080\n12:34:58 INFO ready\n"
	if looksLikeSearchResultContent(logOutput) {
		t.Fatal("a timestamped log must not be classified as search output")
	}
	// Real hits still parse.
	path, lineNo, snippet, ok := parseSearchResultLine("internal/agent/main.go:120: func run() error {")
	if !ok || path != "internal/agent/main.go" || lineNo != "120" || snippet == "" {
		t.Fatalf("real search hit failed to parse: path=%q line=%q snippet=%q ok=%v", path, lineNo, snippet, ok)
	}
}

// A grep result with context_lines carries path-line-text surrounding lines,
// notes and footers besides its path:line:text hits; only the hits are
// matches, while a path-only listing still counts one result per line.
func TestSearchSummaryCountsOnlyMatchLines(t *testing.T) {
	content := strings.Join([]string{
		"Note: context_lines 50 exceeds the maximum of 20; using 20.",
		"| internal/a.go-3-	x := 1",
		"internal/a.go:4:func run() error {",
		"| internal/a.go-5-	return nil",
		"internal/b.go:9:func run() {",
		"",
		"(showing first 2 matches within 12 KiB; narrow paths/includes/pattern for more precise results)",
	}, "\n")
	summary := reduceSearchLikeOutputSummary(Context{
		ToolName: tools.NameGrep,
		Content:  content,
		Meta:     ToolCall{Name: tools.NameGrep, Args: `{"pattern":"func run","context_lines":1}`},
	})
	if !strings.Contains(summary, "matches=2]") {
		t.Fatalf("summary should count only the two hits, got %q", summary)
	}
	if _, got := summarizeSearchResultLocations(Context{ToolName: tools.NameGlob, Content: "a.go\nb.go\nc.go\n"}, searchSummaryByteBudget); got != 3 {
		t.Fatalf("path-only listing counted %d results, want 3", got)
	}

	grepSummary := reduceSearchLikeOutputSummary(Context{
		ToolName: tools.NameGrep,
		Content:  "internal/a.go:1:see x:2:y\ninternal/a.go:3:see x:4:y",
	})
	if !strings.Contains(grepSummary, "matches=2]") || !strings.Contains(grepSummary, "internal/a.go: 1, 3") {
		t.Fatalf("colon-number snippets were not preserved as grep hits: %q", grepSummary)
	}
}

func TestGrepSummaryGenericStaleCountsOnlyParsedMatches(t *testing.T) {
	const warning = `Note: pattern "[" was invalid regex; searched as literal text.`
	content := strings.Join([]string{
		warning,
		"| src/a.go-1-context",
		"src/a.go:2:first hit",
		"| src/a.go-3-context",
		"src/b.go:4:second hit",
		"(showing first 2 matches within 12 KiB)",
	}, "\n")
	summary := reduceGenericStaleOutputSummary(Context{ToolName: "custom_tool", Content: content})
	if !strings.Contains(summary, "search-like content for this request; matches=2]") {
		t.Fatalf("generic stale summary counted non-match lines: %q", summary)
	}
	if !strings.Contains(summary, warning) {
		t.Fatalf("generic stale summary lost the literal fallback warning: %q", summary)
	}
}

func TestGrepSummaryPreservesGroupedAndRawMatches(t *testing.T) {
	path := `docs/a "quoted"\file:42:name.go`
	quoted := strconv.Quote(path)
	raw := strings.Join([]string{
		`Note: pattern "a.go:91:[" was invalid regex; searched as literal text.`,
		"| " + quoted + "-6-before.go:92:context",
		quoted + ":7:  first hit  ",
		"| " + quoted + "-8-after.go:93:context",
		quoted + ":9:second hit",
		"README:11:single hit",
		"Makefile:13:build",
		"Makefile:17:check",
		"| single.go-21-other.go:94:context",
		quoted + ":23:last hit",
		"",
		"(showing first 6 matches within 12 KiB; narrow paths/includes/pattern for more precise results)",
	}, "\r\n")
	grouped := tooloutput.GroupGrepOutputForRequest(raw)
	for _, want := range []string{`@@ ` + quoted + "\r\n| -6-", "\r\n:7:", "\r\nREADME:11:", `@@ "Makefile"`} {
		if !strings.Contains(grouped, want) {
			t.Fatalf("missing %q in mixed grep fixture %q", want, grouped)
		}
	}
	ctx := Context{ToolName: tools.NameGrep, Content: raw}
	summary := reduceSearchLikeOutputSummary(ctx)
	ctx.Content = grouped
	if got := reduceSearchLikeOutputSummary(ctx); got != summary {
		t.Fatalf("grouped summary = %q, raw summary = %q", got, summary)
	}
	for _, want := range []string{"matches=6]", path + ": 7, 9, 23", "first hit", "README: 11", "Makefile: 13, 17", "+1 other lines omitted"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("missing %q in %q", want, summary)
		}
	}
}

func TestGrepSummaryPreservesColonPrefixedPath(t *testing.T) {
	raw := ":name/file.go:1:alpha\n:name/file.go:2:beta"
	grouped := tooloutput.GroupGrepOutputForRequest(raw)
	if grouped == raw {
		t.Fatalf("fixture was not grouped: %q", raw)
	}
	rawSummary := reduceSearchLikeOutputSummary(Context{ToolName: tools.NameGrep, Content: raw})
	groupedSummary := reduceSearchLikeOutputSummary(Context{ToolName: tools.NameGrep, Content: grouped})
	if rawSummary != groupedSummary || !strings.Contains(rawSummary, "matches=2]") || !strings.Contains(rawSummary, ":name/file.go: 1, 2") {
		t.Fatalf("raw summary = %q, grouped summary = %q", rawSummary, groupedSummary)
	}
}

func TestGrepSummaryParsesUngroupedColonNumericPathAndRejectsGroupedRows(t *testing.T) {
	locations, matches := summarizeSearchResultLocations(Context{
		ToolName: tools.NameGrep,
		Content:  ":1:5:hit",
	}, searchSummaryByteBudget)
	if matches != 1 || !strings.Contains(strings.Join(locations, "\n"), "- :1: 5") {
		t.Fatalf("ungrouped colon-numeric hit = %d, %q; want path :1 at line 5", matches, locations)
	}

	locations, matches = summarizeSearchResultLocations(Context{
		ToolName: tools.NameGrep,
		Content:  ":5:headerless grouped row",
	}, searchSummaryByteBudget)
	if matches != 0 {
		t.Fatalf("headerless grouped row counted %d matches, want none (locations: %q)", matches, locations)
	}
}

func TestGrepSummaryCompactLocationKeepsBasenameAndMatchCounts(t *testing.T) {
	const minimum = "- …target.go: 11 (+3 more)"
	for _, path := range []string{
		strings.Repeat("segment/", 80) + "target.go",
		strings.Repeat("目录/", 80) + "target.go",
	} {
		content := strings.Join([]string{
			path + ":11:first",
			path + ":22:second",
			path + ":33:third",
			path + ":44:fourth",
		}, "\n")
		ctx := Context{ToolName: tools.NameGrep, Content: content}
		for budget := len(minimum) - 1; budget <= len(minimum)+60; budget++ {
			lines, matches := summarizeSearchResultLocations(ctx, budget)
			joined := strings.Join(lines, "\n")
			if matches != 4 || len(joined) > budget || !utf8.ValidString(joined) {
				t.Fatalf("path %q budget %d produced %d matches and %d bytes: %q", path, budget, matches, len(joined), joined)
			}
			if budget < len(minimum) && strings.Contains(joined, "target.go") {
				t.Fatalf("budget %d rendered a location without room for its basename and omitted-hit marker: %q", budget, joined)
			}
			if budget == len(minimum) && (len(lines) != 1 || lines[0] != minimum) {
				t.Fatalf("minimum budget %d produced %q, want %q", budget, lines, minimum)
			}
			for _, line := range lines {
				path, location, ok := strings.CutLast(line, ": ")
				if !ok || !strings.HasSuffix(path, "target.go") {
					continue
				}
				more := 0
				if at := strings.LastIndex(location, " (+"); at >= 0 {
					marker := location[at+2:]
					if _, err := fmt.Sscanf(marker, "+%d more)", &more); err != nil {
						t.Fatalf("path %q budget %d has malformed omitted-hit marker %q: %q", path, budget, marker, line)
					}
					location = location[:at]
				}
				if shown := len(strings.Split(location, ", ")); shown+more != 4 {
					t.Fatalf("path %q budget %d represented %d of 4 hits: %q", path, budget, shown+more, line)
				}
			}
		}
	}
}

func TestGrepSummaryPreservesNumericColonPath(t *testing.T) {
	for _, tc := range []struct {
		content string
		wants   []string
	}{
		{content: ":1:5:hit\n:1:6:next", wants: []string{"matches=2]", "- :1: 5, 6"}},
		{content: ":1:foo.go:2:hit", wants: []string{"matches=1]", "- :1:foo.go: 2"}},
		{content: ":3:other.go:99:detached", wants: []string{"matches=1]", "- :3:other.go: 99"}},
	} {
		summary := reduceSearchLikeOutputSummary(Context{ToolName: tools.NameGrep, Content: tc.content})
		for _, want := range tc.wants {
			if !strings.Contains(summary, want) {
				t.Fatalf("content %q: grep summary lost %q: %q", tc.content, want, summary)
			}
		}
	}
}

func TestGrepSummaryRawColonNumericPathAfterAmbiguousHeader(t *testing.T) {
	content := "@@ malformed header\n:1:5:hit\n:2:6:next"
	summary := reduceSearchLikeOutputSummary(Context{ToolName: tools.NameGrep, Content: content})
	if !strings.Contains(summary, "matches=2]") || !strings.Contains(summary, ":1: 5") || !strings.Contains(summary, ":2: 6") {
		t.Fatalf("valid raw rows after an ambiguous header were suppressed: %q", summary)
	}

	detached := reduceSearchLikeOutputSummary(Context{
		ToolName: tools.NameGrep,
		Content:  "@@ file.go\n:3:other.go:99:detached",
	})
	if !strings.Contains(detached, "matches=0]") || strings.Contains(detached, "other.go: 99") {
		t.Fatalf("detached grouped row after an orphan header was counted: %q", detached)
	}
}

func TestGrepSummaryPreservesLiteralFallbackNote(t *testing.T) {
	const note = `Note: pattern "a.go:91:[" was invalid regex; searched as literal text.`
	content := note + "\nsrc/a.go:1:first hit\nsrc/a.go:2:second hit"
	summary := reduceSearchLikeOutputSummary(Context{ToolName: tools.NameGrep, Content: content})
	if !strings.Contains(summary, note) || !strings.Contains(summary, "matches=2]") {
		t.Fatalf("direct grep summary lost literal fallback note or matches: %q", summary)
	}

	genericContent := "@@ malformed structured header\n" + content
	genericSummary := reduceGenericStaleOutputSummary(Context{ToolName: "custom_tool", Content: genericContent})
	if !strings.Contains(genericSummary, note) || !strings.Contains(genericSummary, "search-like content") {
		t.Fatalf("generic stale summary lost literal fallback note: %q", genericSummary)
	}
}

func TestGrepSummaryLocationPathsStaySingleLineWithinByteBudget(t *testing.T) {
	path := "src/目录\r\nnested\\line.go"
	const minimum = "- …line.go: 7"
	ctx := Context{
		ToolName: tools.NameGrep,
		Content:  strconv.Quote(path) + ":7:hit",
	}
	for budget := 1; budget <= 100; budget++ {
		lines, matches := summarizeSearchResultLocations(ctx, budget)
		joined := strings.Join(lines, "\n")
		if matches != 1 || len(joined) > budget || !utf8.ValidString(joined) {
			t.Fatalf("budget %d produced %d matches and %d bytes: %q", budget, matches, len(joined), joined)
		}
		if strings.ContainsAny(joined, "\r\n") {
			t.Fatalf("budget %d produced a multiline location: %q", budget, joined)
		}
		if budget < len(minimum) && strings.Contains(joined, "line.go") {
			t.Fatalf("budget %d rendered a location without room for its basename: %q", budget, joined)
		}
		if budget == len(minimum) && (len(lines) != 1 || lines[0] != minimum) {
			t.Fatalf("minimum budget %d produced %q, want %q", budget, lines, minimum)
		}
	}
	summary := reduceSearchLikeOutputSummary(ctx)
	if strings.Count(summary, "\n") != 1 {
		t.Fatalf("direct location summary split a filename across lines: %q", summary)
	}
}

func TestGrepSummaryWarningDoesNotAffectLocationBudgetCounts(t *testing.T) {
	const note = `Note: pattern "a.go:91:[" was invalid regex; searched as literal text.`
	var content strings.Builder
	for i := range 80 {
		fmt.Fprintf(&content, "src/file%d.go:%d:hit\n", i, i+1)
	}
	content.WriteString(note)

	lines, matches := summarizeSearchResultLocations(Context{ToolName: tools.NameGrep, Content: content.String()}, searchSummaryByteBudget)
	joined := strings.Join(lines, "\n")
	if matches != 80 {
		t.Fatalf("matches = %d, want 80: %q", matches, joined)
	}
	if !strings.Contains(joined, note) {
		t.Fatalf("missing literal fallback note: %q", joined)
	}
	if strings.Contains(joined, "other lines omitted") {
		t.Fatalf("warning was counted as a location or spurious omission: %q", joined)
	}
	var renderedFiles int
	for _, line := range lines {
		if strings.HasPrefix(line, "- src/file") {
			renderedFiles++
		}
	}
	wantOmitted := 80 - renderedFiles
	want := fmt.Sprintf("+%d files, %d matches omitted", wantOmitted, wantOmitted)
	if renderedFiles == 0 || wantOmitted == 0 || !strings.Contains(joined, want) {
		t.Fatalf("omission counts should exclude the warning, want %q in %q", want, joined)
	}
	if got := len(joined); got > searchSummaryByteBudget {
		t.Fatalf("summary bytes = %d, budget = %d", got, searchSummaryByteBudget)
	}
}

func TestGrepSummaryLiteralFallbackByteBudget(t *testing.T) {
	const note = `Note: patterns "[", "(" were invalid regex; searched as literal text.`
	const warning = "- " + note
	ctx := Context{ToolName: tools.NameGrep, Content: note + "\n" + strings.Repeat("界", 100) + ".go:42:hit"}
	for budget := 1; budget <= len(warning)+32; budget++ {
		lines, matches := summarizeSearchResultLocations(ctx, budget)
		joined := strings.Join(lines, "\n")
		if matches != 1 || len(joined) > budget || !utf8.ValidString(joined) {
			t.Fatalf("budget %d produced %d matches, %q", budget, matches, joined)
		}
		if budget >= len(warning) && !strings.Contains(joined, note) {
			t.Fatalf("budget %d lost the warning in %q", budget, joined)
		}
		if budget >= len(warning)+16 && !strings.Contains(joined, "…: 42") {
			t.Fatalf("budget %d lost the compact location in %q", budget, joined)
		}
	}
	ctx.Content = note + "\n" + strings.Repeat("plain line\n", 80)
	const marker = "- ... (+80 lines omitted) ..."
	lines, matches := summarizeSearchResultLocations(ctx, len(warning)+1+len(marker))
	if matches != 0 || strings.Join(lines, "\n") != warning+"\n"+marker {
		t.Fatalf("warning with plain lines produced %d matches, %q", matches, lines)
	}
}

func TestGenericStaleSummaryBoundsLiteralFallbackWarning(t *testing.T) {
	pattern := strings.Repeat("x", searchSummaryByteBudget*2)
	note := `Note: pattern "` + pattern + `" was invalid regex; searched as literal text.`
	content := "@@ malformed structured header\n" + note + "\n" + bigSearchOutput(5, 2)
	summary := reduceGenericStaleOutputSummary(Context{ToolName: "custom_tool", Content: content})
	const truncated = "Note: invalid regex; searched as literal text (pattern truncated)."
	if !strings.Contains(summary, truncated) || strings.Contains(summary, pattern) || !strings.Contains(summary, "(+2 files)") || strings.Count(summary, "\n") != 4 {
		t.Fatalf("generic stale summary did not bound the literal fallback warning: %q", summary)
	}
	for _, content := range []string{note, note + "\nsrc/a.go:42:hit"} {
		lines, _ := summarizeSearchResultLocations(Context{ToolName: tools.NameGrep, Content: content}, searchSummaryByteBudget)
		joined := strings.Join(lines, "\n")
		if len(joined) > searchSummaryByteBudget || !strings.Contains(joined, truncated) || strings.Contains(joined, pattern) {
			t.Fatalf("direct grep summary did not bound the literal fallback warning: %q", joined)
		}
	}
}

func TestGenericStaleSummaryBoundsLongSearchPaths(t *testing.T) {
	const warning = `Note: pattern "[" was invalid regex; searched as literal text.`
	paths := []string{
		strings.Repeat("segment/", 220) + "ascii.go",
		strings.Repeat("目录/", 220) + "unicode.go",
		strings.Repeat("part/", 220) + "third.go",
		strings.Repeat("piece/", 220) + "fourth.go",
		strings.Repeat("chunk/", 220) + "fifth.go",
	}
	var content strings.Builder
	content.WriteString(warning + "\n")
	for i, path := range paths {
		fmt.Fprintf(&content, "%s:%d:hit %d\n", path, i+1, i+1)
	}
	summary := reduceGenericStaleOutputSummary(Context{ToolName: "custom_tool", Content: content.String()})
	body := strings.SplitN(summary, "\n", 2)
	if len(body) != 2 {
		t.Fatalf("generic search summary has no body: %q", summary)
	}
	lines := strings.Split(body[1], "\n")
	if len(lines) > 4 {
		t.Fatalf("generic search summary has %d body lines, want at most 4: %q", len(lines), summary)
	}
	if got := len(body[1]); got > searchSummaryByteBudget {
		t.Fatalf("generic search summary body bytes = %d, budget = %d: %q", got, searchSummaryByteBudget, summary)
	}
	if !utf8.ValidString(body[1]) || !strings.Contains(body[1], warning) {
		t.Fatalf("generic search summary lost valid warning: %q", summary)
	}
	for _, suffix := range []string{"ascii.go", "unicode.go"} {
		if !strings.Contains(body[1], suffix) {
			t.Fatalf("generic search summary lost path suffix %q: %q", suffix, summary)
		}
	}
	if !strings.Contains(body[1], "(+2 files)") {
		t.Fatalf("generic search summary lost accurate omission count: %q", summary)
	}
}

func TestGrepSummaryGenericStaleBoundsLongWarningAndPaths(t *testing.T) {
	pattern := strings.Repeat("x", searchSummaryByteBudget*2)
	note := `Note: pattern "` + pattern + `" was invalid regex; searched as literal text.`
	const truncated = "Note: invalid regex; searched as literal text (pattern truncated)."
	paths := []string{
		strings.Repeat("segment/", 400) + "ascii.go",
		strings.Repeat("目录/", 220) + "unicode.go",
		strings.Repeat("part/", 300) + "third.go",
		strings.Repeat("piece/", 300) + "fourth.go",
		strings.Repeat("chunk/", 300) + "fifth.go",
	}
	var content strings.Builder
	content.WriteString(note)
	content.WriteByte('\n')
	for i, path := range paths {
		fmt.Fprintf(&content, "%s:%d:first\n%s:%d:second\n", path, i*2+1, path, i*2+2)
	}
	summary := reduceGenericStaleOutputSummary(Context{ToolName: "custom_tool", Content: content.String()})
	body := strings.SplitN(summary, "\n", 2)
	if len(body) != 2 || len(body[1]) > searchSummaryByteBudget || !utf8.ValidString(body[1]) {
		t.Fatalf("generic summary exceeded its rendered byte budget: %q", summary)
	}
	if !strings.Contains(body[0], "matches=10]") {
		t.Fatalf("generic summary did not count every hit, including omitted paths: %q", summary)
	}
	for _, want := range []string{truncated, "ascii.go", "unicode.go", ": 1", "(+2 files)"} {
		if !strings.Contains(body[1], want) {
			t.Fatalf("generic summary lost %q under its byte budget: %q", want, summary)
		}
	}
	if strings.Contains(body[1], pattern) {
		t.Fatalf("generic summary retained the unbounded pattern: %q", summary)
	}

	warningOnly := summarizeSearchResultLines(note, 4)
	if len(warningOnly) != 1 || warningOnly[0] != "- "+truncated || len(warningOnly[0]) > searchSummaryByteBudget {
		t.Fatalf("warning-only search summary was not bounded: %q", warningOnly)
	}
}

func TestGrepSummaryPreservesRawMatchesOutsideGroups(t *testing.T) {
	for _, tc := range []struct{ content, count string }{
		{"@@ \"file.go\"\n:bad:line\n:1:5:hit", "matches=1]"},
		{"@@file.go:1:hit\n:1:5:hit", "matches=2]"},
	} {
		summary := reduceSearchLikeOutputSummary(Context{ToolName: tools.NameGrep, Content: tc.content})
		if !strings.Contains(summary, tc.count) || !strings.Contains(summary, "- :1: 5") {
			t.Errorf("raw match lost for %q: %q", tc.content, summary)
		}
	}
}

func TestGrepSummaryPreservesRawMatchesAfterGroup(t *testing.T) {
	raw := "longfile.go:1:first\nlongfile.go:2:second\nother.go:3:third\n:1:5:hit"
	grouped := tooloutput.GroupGrepOutputForRequest(raw)
	if grouped == raw {
		t.Fatalf("fixture was not grouped: %q", raw)
	}
	rawSummary := reduceSearchLikeOutputSummary(Context{ToolName: tools.NameGrep, Content: raw})
	groupedSummary := reduceSearchLikeOutputSummary(Context{ToolName: tools.NameGrep, Content: grouped})
	if rawSummary != groupedSummary || !strings.Contains(rawSummary, "matches=4]") || !strings.Contains(rawSummary, "- :1: 5") {
		t.Fatalf("raw summary = %q, grouped summary = %q", rawSummary, groupedSummary)
	}
}

func TestGrepSummaryRejectsDetachedAndInvalidGroups(t *testing.T) {
	const header = `@@ "file.go"` + "\n"
	for _, prefix := range []string{
		"@@ file.go\n", "@@ \"\"\n", `@@ "file\x2ego"` + "\n", " " + header, `@@ "file.go" ` + "\n",
		header + "\n", header + " \t\n", header + "note\n", header + "@@ broken\n",
		header + ":bad:line\n", header + "| -bad-text\n", header + "| other.go-2-context\n",
		header + " :1:indented\n",
	} {
		ctx := Context{ToolName: tools.NameGrep, Content: prefix + ":4:detached"}
		if got := reduceSearchLikeOutputSummary(ctx); !strings.Contains(got, "matches=0]") {
			t.Fatalf("invalid or interrupted group %q produced matches: %q", prefix, got)
		}
	}
	if got := reduceSearchLikeOutputSummary(Context{ToolName: tools.NameGrep, Content: ":4:detached"}); !strings.Contains(got, "matches=0]") {
		t.Fatalf("headerless grouped-shaped row was counted as a raw hit: %q", got)
	}
	ctx := Context{ToolName: tools.NameGrep, Content: header + ":1:first\nother.go:2:raw\n:3:detached\n" + header + ":4:last"}
	summary := reduceSearchLikeOutputSummary(ctx)
	if !strings.Contains(summary, "matches=3]") || !strings.Contains(summary, "file.go: 1, 4") || !strings.Contains(summary, "other.go: 2") {
		t.Fatalf("regular match did not end the group: %q", summary)
	}
}

func TestGrepSummaryExcludesHeadersAndContextFromFallback(t *testing.T) {
	ctx := Context{ToolName: tools.NameGrep, Content: "@@ \"file.go\"\n| -1-foo.go:9:context\n| other.go-2-context\n"}
	for _, note := range []string{"", "Note: pattern was reinterpreted."} {
		ctx.Content += note
		summary := reduceSearchLikeOutputSummary(ctx)
		if !strings.Contains(summary, "matches=0]") || strings.Contains(summary, ".go") || !strings.Contains(summary, note) {
			t.Fatalf("unexpected zero-hit grep summary: %q", summary)
		}
	}
}

func TestGrepSummaryGroupedLocationBudget(t *testing.T) {
	raw := bigSearchOutput(80, 10) + "(showing first 800 matches)\n"
	ctx := Context{ToolName: tools.NameGrep, Content: tooloutput.GroupGrepOutputForRequest(raw)}
	if ctx.Content == raw {
		t.Fatal("fixture did not group")
	}
	lines, count := summarizeSearchResultLocations(ctx, searchSummaryByteBudget)
	if count != 800 || len(lines) < 2 || len(strings.Join(lines, "\n")) > searchSummaryByteBudget {
		t.Fatalf("budgeted summary = %d matches, %q", count, lines)
	}
	omitted := 80 - (len(lines) - 1)
	want := fmt.Sprintf("+%d files, %d matches, 1 other lines omitted", omitted, omitted*10)
	if !strings.Contains(lines[0], "10, 11, 12, 13, 14, 15, 16, 17 (+2 more)") || !strings.Contains(lines[len(lines)-1], want) {
		t.Fatalf("unexpected grouped locations or omission count: %q", lines)
	}
}

func TestSearchResultDetectionKeepsNonGrepWindow(t *testing.T) {
	for _, content := range []string{"@@ \"file.go\"\n:1:first\n:2:next", "Makefile:1:first\nMakefile:2:next"} {
		if LooksLikeSearchResult(Context{ToolName: tools.NameShell, Content: content}) {
			t.Fatalf("grep-only syntax classified as a shell search: %q", content)
		}
	}
	content := strings.Repeat("padding\n\n", 22) + "file.go:1:first\nfile.go:2:next"
	if !looksLikeSearchResultContent(content) || looksLikeSearchResultContent("padding\n"+content) {
		t.Fatal("search detection must inspect exactly the first 24 nonempty lines")
	}
}

// The long-log summary keeps only marker lines, so it must say how many lines
// it dropped. Without a count the model cannot tell "one matching line" from
// "the output only had one line" and may read the summary as the whole result.
func TestLongLogSummaryReportsOmittedLineCount(t *testing.T) {
	var b strings.Builder
	b.WriteString("error: first problem\n")
	for i := range 40 {
		fmt.Fprintf(&b, "step %d completed\n", i)
	}
	ctx := Context{ToolName: tools.NameShell, Content: b.String()}
	summary := reduceLongLogOutputSummary(ctx)
	if !strings.Contains(summary, "lines=41") {
		t.Fatalf("summary should report the total meaningful line count, got %q", summary)
	}
	if !strings.Contains(summary, "40 more lines omitted") {
		t.Fatalf("summary should report how many lines it dropped, got %q", summary)
	}
}

// The restorable invariant: a lossy summary must leave an address the model
// can read back. The tool layer archives anything over its inline budget and
// compaction exports history before rewriting it; request-level reduction
// works in the band between the byte gates and that budget, so without this it
// is the one layer that can destroy a payload outright.
func TestLossySummaryLeavesRecoveryAddress(t *testing.T) {
	dir := t.TempDir()
	content := strings.Repeat("build step ok line\n", 400)
	ctx := Context{
		ToolName:   tools.NameShell,
		Meta:       ToolCall{Name: tools.NameShell},
		Content:    content,
		Age:        3,
		Policy:     DefaultPolicy(),
		ArchiveDir: dir,
	}
	reduced, _, ok := Render(requestReductionShellOK, ctx)
	if !ok {
		t.Fatal("shell success output should reduce")
	}
	refs := tooloutput.ExtractArtifactReferences(reduced)
	if len(refs) == 0 {
		t.Fatalf("lossy summary must carry a recovery address, got %q", reduced)
	}
	path := strings.TrimSuffix(strings.TrimPrefix(refs[0], tooloutput.ArtifactReferencePrefix), ".")
	saved, err := os.ReadFile(strings.TrimSpace(path))
	if err != nil {
		t.Fatalf("archived payload unreadable: %v", err)
	}
	if string(saved) != content {
		t.Fatalf("archived payload differs from the original (%d vs %d bytes)", len(saved), len(content))
	}

	// Identical payloads are content-addressed, so repeated copies converge on
	// one file instead of writing one archive each.
	repeated, _, ok := Render(requestReductionRepeated, ctx)
	if !ok {
		t.Fatal("repeated output should reduce")
	}
	repeatedRefs := tooloutput.ExtractArtifactReferences(repeated)
	if len(repeatedRefs) == 0 || repeatedRefs[0] != refs[0] {
		t.Fatalf("identical payloads should share one archive, got %v want %v", repeatedRefs, refs)
	}

	// A stale read already carries its own recovery route (re-read the file),
	// so it must not spend a disk write on an archive.
	readCtx := Context{
		ToolName:        tools.NameRead,
		Meta:            ToolCall{Name: tools.NameRead},
		Content:         "READ_RESULT lines=1-400 total=400\n" + strings.Repeat("stale line\n", 300),
		Age:             3,
		Policy:          DefaultPolicy(),
		ReadInvalidated: true,
		ArchiveDir:      dir,
	}
	readReduced, _, ok := Render(ReadLike, readCtx)
	if !ok {
		t.Fatal("stale read should reduce")
	}
	if len(tooloutput.ExtractArtifactReferences(readReduced)) > 0 {
		t.Fatalf("a stale read guides a re-read and must not be archived, got %q", readReduced)
	}

	// Small payloads are not worth an archive.
	smallCtx := ctx
	smallCtx.Content = "ok\n"
	small, _, ok := Render(requestReductionShellOK, smallCtx)
	if ok && len(tooloutput.ExtractArtifactReferences(small)) > 0 {
		t.Fatalf("small payload should not be archived, got %q", small)
	}
}

func TestSearchResultParsingSharesUnambiguousGrepFormat(t *testing.T) {
	for _, line := range []string{"| a.go-5-x[1:2:3]", "| docs/my-2026-09-note.md-3-x[1:2:3]"} {
		if _, _, _, ok := parseSearchResultLine(line); ok {
			t.Fatalf("context became evidence: %q", line)
		}
	}
	path, num, text, ok := parseSearchResultLine(`"docs/my file-2026-09-note.md":3:hit`)
	if !ok || path != "docs/my file-2026-09-note.md" || num != "3" || text != "hit" {
		t.Fatalf("quoted match = %q %q %q %v", path, num, text, ok)
	}
}
