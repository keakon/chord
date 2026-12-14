package requesttrim

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tooloutput"
	"github.com/keakon/chord/internal/tools"
)

func skillEnvelopeContent(root, body string) string {
	return "<skill>\n" +
		"<name>simplify-codebase</name>\n" +
		"<path>" + root + "/SKILL.md</path>\n" +
		"<root>" + root + "</root>\n" +
		"<relative_paths_base>" + root + "</relative_paths_base>\n" +
		"<notes>Relative paths from the skill content resolve against &lt;root&gt;.</notes>\n\n" +
		body + "\n</skill>"
}

func skillTestBody() string {
	var b strings.Builder
	b.WriteString("# Simplify Codebase\n\n")
	b.WriteString(strings.Repeat("Reduce accidental complexity in the inspected surface.\n", 40))
	b.WriteString("\n## Select mode and scope\n\nPick the authority mode first.\n")
	b.WriteString("\n## Decide and act\n\nSelect the strongest authorized cut.\n")
	return b.String()
}

// A loaded skill body is instruction state: once it ages out, the summary has
// to keep the envelope anchors the workflow's relative paths resolve against
// (the name alone does not name a copy — several load roots can define it), and
// the outline has to keep the workflow's shape.
func TestSkillResultSummarizesAsInstructionsKeepingAnchors(t *testing.T) {
	policy := DefaultPolicy()
	root := t.TempDir()
	content := skillEnvelopeContent(root, skillTestBody())
	ctx := Context{
		ToolName:    tools.NameSkill,
		Content:     content,
		ToolStatus:  message.ToolStatusSuccess,
		Age:         policy.StaleAgeTurns,
		ToolResults: policy.MinToolResultsPrune,
		Policy:      policy,
	}
	verdict := Classify(ctx)
	if verdict.Class != requestReductionSkill {
		t.Fatalf("skill result classified as %q, want %q", verdict.Class, requestReductionSkill)
	}
	reduced, rule, ok := Render(verdict.Class, ctx)
	if !ok || rule != string(requestReductionSkill) {
		t.Fatalf("reduction = (%q, %q, %v), want rule %q", reduced, rule, ok, requestReductionSkill)
	}
	for _, want := range []string{
		"<name>simplify-codebase</name>",
		"<path>" + root + "/SKILL.md</path>",
		"<root>" + root + "</root>",
		"<relative_paths_base>" + root + "</relative_paths_base>",
		"- Decide and act",
	} {
		if !strings.Contains(reduced, want) {
			t.Fatalf("skill summary lost %q: %q", want, reduced)
		}
	}
	if len(reduced) >= len(content) {
		t.Fatalf("skill summary bytes = %d, want less than original %d", len(reduced), len(content))
	}
}

// A skill body that happens to look like search hits or source listings must
// not take a content-shape summary: those drop the anchors, and the body is
// still the workflow the model is executing.
func TestSkillResultSkipsContentShapeReduction(t *testing.T) {
	policy := DefaultPolicy()
	root := t.TempDir()
	var body strings.Builder
	body.WriteString("# Simplify Codebase\n\n")
	for i := range 200 {
		fmt.Fprintf(&body, "internal/agent/file%d.go:12: match line\n", i)
	}
	content := skillEnvelopeContent(root, body.String())
	if !looksLikeSearchResultContent(content) {
		t.Fatal("test fixture must look like a search result for non-skill content")
	}
	ctx := Context{
		ToolName:    tools.NameSkill,
		Content:     content,
		ToolStatus:  message.ToolStatusSuccess,
		Age:         policy.ReadLikeAgeTurns,
		ToolResults: policy.MinToolResultsPrune + 1,
		Policy:      policy,
	}
	if verdict := Classify(ctx); verdict.Class != None {
		t.Fatalf("skill result reduced at the read-like gate as %q", verdict.Class)
	}
	ctx.Age = policy.StaleAgeTurns
	if verdict := Classify(ctx); verdict.Class != requestReductionSkill {
		t.Fatalf("skill result classified as %q at the stale gate, want %q", verdict.Class, requestReductionSkill)
	}
}

// The latest load of a skill inside the current turn is the workflow the model
// is executing: no age or size gate may replace it with a summary.
func TestCurrentTurnSkillBodyStaysComplete(t *testing.T) {
	policy := DefaultPolicy()
	ctx := Context{
		ToolName:             tools.NameSkill,
		Content:              skillEnvelopeContent(t.TempDir(), skillTestBody()),
		ToolStatus:           message.ToolStatusSuccess,
		Age:                  policy.StaleAgeTurns + 5,
		ToolResults:          policy.MinToolResultsPrune + 5,
		Policy:               policy,
		CurrentTurnSkillBody: true,
	}
	verdict := Classify(ctx)
	if verdict.Class != None || verdict.Reason != retentionReasonCurrentSkillBody {
		t.Fatalf("current-turn skill classified as (%q, %q), want protected by %q", verdict.Class, verdict.Reason, retentionReasonCurrentSkillBody)
	}
	decision := RetentionDecision(ctx, verdict, "", "")
	if decision.Level != RetentionFull || !decision.Complete || decision.Recovery != retentionRecoveryNone {
		t.Fatalf("current-turn skill decision = %+v, want full and complete", decision)
	}
	ctx.Age = 0
	if next := NextReviewAge(ctx); next != 0 {
		t.Fatalf("NextReviewAge() = %d, want 0 while the turn protects the body", next)
	}
	ctx.Age = policy.StaleAgeTurns + 5

	// The same bytes outside the current turn keep the ordinary skill summary.
	ctx.CurrentTurnSkillBody = false
	if verdict := Classify(ctx); verdict.Class != requestReductionSkill {
		t.Fatalf("skill body outside the current turn classified as %q, want %q", verdict.Class, requestReductionSkill)
	}
}

// A repeated copy is replaced by the later identical call even when it is the
// current turn's latest load: that newer copy carries the instructions.
func TestRepeatedSkillBodyOverridesCurrentTurnProtection(t *testing.T) {
	policy := DefaultPolicy()
	ctx := Context{
		ToolName:             tools.NameSkill,
		Content:              skillEnvelopeContent(t.TempDir(), skillTestBody()),
		ToolStatus:           message.ToolStatusSuccess,
		Age:                  1,
		Repeated:             true,
		Policy:               policy,
		CurrentTurnSkillBody: true,
	}
	if verdict := Classify(ctx); verdict.Class != requestReductionRepeated {
		t.Fatalf("repeated current-turn skill classified as %q, want %q", verdict.Class, requestReductionRepeated)
	}
}

// The summary drops the instructions, so the archive address has to stay: the
// envelope text is not rebuildable by re-running anything else.
func TestSkillInstructionSummaryKeepsFullTextRecoverable(t *testing.T) {
	archiveDir := t.TempDir()
	content := skillEnvelopeContent(t.TempDir(), skillTestBody())
	ctx := reductionContextForArchive(t, tools.NameSkill, content, archiveDir)
	reduced, rule, ok := Render(requestReductionSkill, ctx)
	if !ok || rule != string(requestReductionSkill) {
		t.Fatalf("reduction = (%q, %q, %v), want rule %q", reduced, rule, ok, requestReductionSkill)
	}
	refs := tooloutput.ExtractArtifactReferences(reduced)
	if len(refs) == 0 {
		t.Fatalf("skill summary dropped the only copy without an address: %q", reduced)
	}
	path := strings.TrimSuffix(strings.TrimPrefix(refs[0], tooloutput.ArtifactReferencePrefix), ".")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("archived skill text unreadable: %v", err)
	}
	if string(data) != content {
		t.Fatalf("archived skill text differs: got %d bytes want %d", len(data), len(content))
	}
}

// A body small enough that the anchors alone rival it stays complete instead of
// trading the instructions for a same-size marker.
func TestSkillInstructionSummaryRejectedWhenNotSmaller(t *testing.T) {
	// An envelope that is little more than its own anchors: the summary has to
	// restate them plus a marker line, so it cannot come out shorter.
	content := "<skill>\n<name>tiny</name>\n<path>/s/SKILL.md</path>\n<root>/s</root>\n" +
		"<relative_paths_base>/s</relative_paths_base>\n</skill>"
	ctx := Context{ToolName: tools.NameSkill, Content: content}
	if reduced, rule, ok := Render(requestReductionSkill, ctx); ok {
		t.Fatalf("tiny skill result reduced to (%q, %q)", reduced, rule)
	}
}

// A failed load carries no envelope, so it keeps the ordinary error handling
// instead of being summarized as a workflow.
func TestFailedSkillLoadIsNotInstructionState(t *testing.T) {
	if isSkillInstructionResult(Context{ToolName: tools.NameSkill, Content: "skill not found"}) {
		t.Fatal("a skill result without an envelope must not classify as instructions")
	}
	if isSkillInstructionResult(Context{ToolName: tools.NameRead, Content: "<root>/tmp</root>"}) {
		t.Fatal("only skill results classify as instructions")
	}
}

// A repeated marker replaces an older duplicate, and the surviving copy is the
// newer one. For a skill the workflow identity must survive in the marker too:
// "an identical skill output" would leave the model unable to tell which
// workflow the later copy belongs to when several were loaded.
func TestRepeatedSkillOutputMarkerNamesTheSkill(t *testing.T) {
	policy := DefaultPolicy()
	root := t.TempDir()
	content := skillEnvelopeContent(root, skillTestBody())
	ctx := Context{
		ToolName:   tools.NameSkill,
		Content:    content,
		ToolStatus: message.ToolStatusSuccess,
		Age:        1,
		Repeated:   true,
		Policy:     policy,
	}
	verdict := Classify(ctx)
	if verdict.Class != requestReductionRepeated {
		t.Fatalf("repeated skill classified as %q, want %q", verdict.Class, requestReductionRepeated)
	}
	reduced, rule, ok := Render(verdict.Class, ctx)
	if !ok || rule != "repeated" {
		t.Fatalf("reduction = (%q, %q, %v), want the repeated rule", reduced, rule, ok)
	}
	for _, want := range []string{"Repeated skill output omitted", "simplify-codebase"} {
		if !strings.Contains(reduced, want) {
			t.Fatalf("repeated skill marker lost %q: %q", want, reduced)
		}
	}

	plain := Context{ToolName: tools.NameRead, Content: "file contents", ToolStatus: message.ToolStatusSuccess, Age: 1, Repeated: true, Policy: policy}
	reduced, _, ok = Render(requestReductionRepeated, plain)
	if !ok || !strings.Contains(reduced, "Repeated read output omitted") {
		t.Fatalf("ordinary repeated marker changed: %q", reduced)
	}
}

func TestSkillWorkflowHeadingsSkipFencedCode(t *testing.T) {
	body := "# Title\n\n```bash\n# not a heading\nnpm run build\n```\n\n" +
		"## Phase one\n### Nested\n####### seven hashes\n#hashtag\n\n~~~\n# also not a heading\n~~~\n"
	want := []string{"Title", "Phase one", "Nested"}
	if got := skillWorkflowHeadings(body); !slices.Equal(got, want) {
		t.Fatalf("skillWorkflowHeadings() = %q, want %q", got, want)
	}
}

func TestMarkdownHeadingTextRejectsNonHeadings(t *testing.T) {
	for _, tc := range []struct {
		line string
		want string
		ok   bool
	}{
		{line: "# Title", want: "Title", ok: true},
		{line: "  ##   Spaced  ", want: "Spaced", ok: true},
		{line: "#hashtag"},
		{line: "###### six", want: "six", ok: true},
		{line: "####### seven"},
		{line: "#"},
		{line: "not a heading"},
	} {
		got, ok := markdownHeadingText(strings.TrimSpace(tc.line))
		if ok != tc.ok || got != tc.want {
			t.Fatalf("markdownHeadingText(%q) = (%q, %v), want (%q, %v)", tc.line, got, ok, tc.want, tc.ok)
		}
	}
}
