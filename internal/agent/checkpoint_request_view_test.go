package agent

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/keakon/chord/internal/agent/checkpointfmt"
	"github.com/keakon/chord/internal/agent/requesttrim"
	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

func requestViewFixture() message.Message {
	request := "Fix the parser.\n\n## Requirements\nKeep empty input valid."
	body := "## Current User Request\n" + modelDrivenCurrentUserRequestSection(fallbackAnchor{Kind: "user_request", Label: "Latest user request", Text: request}) +
		"\n\n## Progress\n- parser checked\n\n## Key Decisions\n- preserve empty input\n\n## Open Problems\n- add test\n\n" + message.CompactionTypedStateHeading + "\n" + renderTypedStateJSON(checkpointTypedState{Completed: []string{"parser checked"}, Decisions: []string{"preserve empty input"}, OpenIssues: []string{"add test"}}) + "\n" + typedStateOmittedNote +
		"\n\n" + retainedRecentMessagesHeading + "\nUser:\n> " + strings.ReplaceAll(request, "\n", "\n> ") + "\n\nUser:\n> Also keep whitespace.\n\n[Context Evidence]\nPreserve evidence."
	return message.Message{Role: message.RoleUser, Content: body, IsCompactionSummary: true, CompactionSummaryMode: compactionSummaryModeModelDriven}
}

func TestCheckpointRequestProjectionPreservesDurableCarryAndCorrections(t *testing.T) {
	original := requestViewFixture()
	msgs := []message.Message{original, {Role: message.RoleAssistant, Content: "working", ReasoningContent: "keep reasoning"}}
	before, _ := json.Marshal(msgs)
	projected := projectCheckpointRequests(msgs)
	after, _ := json.Marshal(msgs)
	if string(before) != string(after) {
		t.Fatal("projection mutated durable messages")
	}
	body := projected[0].Content
	for _, want := range []string{"## Current User Request", "Keep empty input valid.", "Also keep whitespace.", typedStateOmittedNote, "Preserve evidence."} {
		if !strings.Contains(body, want) {
			t.Fatalf("lost %q", want)
		}
	}
	if strings.Contains(body, message.CompactionTypedStateHeading) || strings.Count(body, "Keep empty input valid.") != 1 {
		t.Fatal("duplicate request or typed payload retained")
	}
	if !reflect.DeepEqual(projected[1], msgs[1]) {
		t.Fatal("assistant reasoning changed")
	}
	if !reflect.DeepEqual(projectCheckpointRequests(projected), projected) {
		t.Fatal("projection not idempotent")
	}
	// Simulate resume from durable JSON and a later compaction merge.
	var restored []message.Message
	if err := json.Unmarshal(before, &restored); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(projectCheckpointRequests(restored), projected) {
		t.Fatal("resume changes request view")
	}
	req, _, _, _, broken := mergePriorTypedCheckpointState(&modelDrivenCheckpointRequest{}, restored[0].Content)
	if broken || len(req.CarriedDecisions) != 1 || req.CarriedDecisions[0] != "preserve empty input" {
		t.Fatal("durable carry lost")
	}
}

// The original request's evidence row keeps its ID and classification but not a
// second truncated excerpt: the anchors' Original request line is the canonical
// copy. A row from the current request keeps the current-request pointer.
func TestCheckpointRequestProjectionFoldsOriginalRequestEvidenceExcerpt(t *testing.T) {
	original := strings.Repeat("Do not change the existing output contract. ", 30)
	msg := requestDedupFixture("continue the parser work", original, original, "Earlier objective")
	projected := projectCheckpointRequests([]message.Message{msg})[0].Content
	if !strings.Contains(projected, message.CompactionAnchorsRequestLabel+"\n- "+message.CompactionAnchorLine(original, compactAnchorsRequestChars)) {
		t.Fatal("folded the canonical Original request anchor")
	}
	evidence := projected[strings.Index(projected, message.CompactionEvidenceTag):]
	if !strings.Contains(evidence, "Excerpt: "+checkpointOriginalRequestPointer) {
		t.Fatalf("original request evidence excerpt not folded:\n%s", evidence)
	}
	if strings.Contains(evidence, requesttrim.TextSnippet(original, compactUserConstraintExcerptChars)) {
		t.Fatal("kept a second excerpt of the original request")
	}
	if !strings.Contains(evidence, "sample tool error output") {
		t.Fatal("rewrote an independent evidence row")
	}

	// When the current request is the original request, the anchors' request line
	// is folded into Current User Request, so the evidence row must keep pointing
	// there instead of at the removed original-request line.
	short := "Do not change the output contract."
	same := requestDedupFixture(short, short, short, short)
	sameProjected := projectCheckpointRequests([]message.Message{same})[0].Content
	if strings.Contains(sameProjected, checkpointOriginalRequestPointer) {
		t.Fatal("original-request pointer must not shadow the current-request pointer")
	}
	if strings.Count(sameProjected, checkpointSameRequestPointer) != 1 {
		t.Fatalf("want one current-request pointer:\n%s", sameProjected)
	}
}

func TestCheckpointRequestProjectionConservativeCases(t *testing.T) {
	for _, kind := range []string{"ordinary", "malformed", "generic", "truncated", "different"} {
		t.Run(kind, func(t *testing.T) {
			msg := requestViewFixture()
			switch kind {
			case "ordinary":
				msg.IsCompactionSummary = false
			case "malformed":
				msg.Content = strings.Replace(msg.Content, `{"completed":`, `broken {"completed":`, 1)
			case "generic":
				msg.CompactionSummaryMode = message.CompactionSummaryModeTruncateOnly
			case "truncated":
				msg.Content = strings.Replace(msg.Content, "\n\nUser:\n> Also", "\n> [truncated]\n\nUser:\n> Also", 1)
			case "different":
				msg.Content = strings.Replace(msg.Content, "> Keep empty input valid.", "> Keep empty input invalid.", 1)
			}
			got := projectCheckpointRequests([]message.Message{msg})[0].Content
			if kind == "ordinary" && got != msg.Content {
				t.Fatal("ordinary user content changed")
			}
			if (kind == "malformed" || kind == "generic") && !strings.Contains(got, message.CompactionTypedStateHeading) {
				t.Fatal("unsafe machine state removed")
			}
			if (kind == "truncated" || kind == "different") && strings.Contains(got, "User: Same request") {
				t.Fatal("nonidentical request removed")
			}
		})
	}
}

func TestCheckpointProjectionBeforeReductionAndFallbackPreparation(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		a := &MainAgent{}
		if disabled {
			cfg := &config.Config{}
			if err := yaml.Unmarshal([]byte("context:\n  reduction: false\n"), cfg); err != nil {
				t.Fatal(err)
			}
			a.projectConfig = cfg
		}
		msgs := []message.Message{requestViewFixture()}
		first := a.prepareMessagesForLLM(msgs)
		again := a.prepareMessagesForLLM(msgs)
		fallback := a.prepareMessagesForLLMWithOptions(msgs, false, requestSource{})
		if strings.Contains(first[0].Content, message.CompactionTypedStateHeading) || first[0].Content != again[0].Content || first[0].Content != fallback[0].Content {
			t.Fatal("unstable request projection")
		}
		if !strings.Contains(msgs[0].Content, message.CompactionTypedStateHeading) {
			t.Fatal("durable checkpoint changed")
		}
	}
}

func TestCheckpointValidationReportsIndependentRepairsTogether(t *testing.T) {
	args := tools.CompactContextArgs{CheckpointKind: checkpointKindCommitted, ClaimKinds: map[string]string{"second": claimKindObserved, "first": claimKindObserved}}
	err := validateModelDrivenCheckpointKind(args)
	if err == nil {
		t.Fatal("invalid checkpoint accepted")
	}
	text := err.Error()
	for _, want := range []string{"stage_status=completed", "at least one evidence_refs", `claim_kinds "first"`, `claim_kinds "second"`} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in %s", want, text)
		}
	}
	if strings.Index(text, `"first"`) > strings.Index(text, `"second"`) {
		t.Fatal("errors not sorted")
	}
	for range 20 {
		if validateModelDrivenCheckpointKind(args).Error() != text {
			t.Fatal("unstable error order")
		}
	}
	explained := (&MainAgent{}).explainCheckpointRejection(err).Error()
	if strings.Count(explained, "no evidence ID is resolvable") != 1 {
		t.Fatal("evidence hint not attached exactly once")
	}
	args = tools.CompactContextArgs{ClaimKinds: map[string]string{}, ClaimEvidence: map[string][]string{}}
	for _, key := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"} {
		args.ClaimKinds[key] = claimKindObserved
	}
	if err := validateModelDrivenCheckpointKind(args); err == nil || !strings.Contains(err.Error(), "2 additional checkpoint validation errors omitted") {
		t.Fatalf("unbounded or accepted errors: %v", err)
	}
}

// requestDedupFixture builds a model-driven checkpoint whose anchor, user
// constraint, retained, and evidence sections are rendered from the given
// source texts the same way the runtime builders render them. Passing the
// current request for every source makes each copy deduplicable; passing other
// texts makes them independent copies.
func requestDedupFixture(request, original, constraint, retained string) message.Message {
	retained = strings.TrimSpace(retained)
	constraintExcerpt := requesttrim.TextSnippet(constraint, compactUserConstraintExcerptChars)
	item := buildUserCorrectionEvidence("message 1 (user)", constraint)
	evidence := renderEvidenceArtifactContent([]evidenceItem{item, buildEvidenceItem(evidenceToolError, "Latest failing tool result", "Preserve the failure", "message 2 (tool)", "sample tool error output")})
	body := message.CompactionAnchorsOpenTag +
		message.CompactionAnchorsRequestLabel + "\n- " + message.CompactionAnchorLine(original, compactAnchorsRequestChars) + "\n" +
		message.CompactionAnchorsConstraintsLabel + "\n- " + message.CompactionAnchorLine(constraintExcerpt, compactAnchorsOriginalConstraintChars) + "\n" +
		message.CompactionAnchorsSupersededLabel + "\n- Old direction no longer in force.\n" +
		message.CompactionAnchorsCloseTag +
		"\n\n## Current User Request\n" + modelDrivenCurrentUserRequestSection(fallbackAnchor{Kind: "user_request", Label: latestUserRequestLabel, Text: request}) +
		"\n\n## Progress\n- parser checked\n" +
		"\n\n## Key Decisions\n- preserve input\n" +
		"\n\n## Open Problems\n- add test\n" +
		"\n\n" + checkpointfmt.UserConstraintsHeading + "\n- " + strings.ReplaceAll(constraintExcerpt, "\n", " ") +
		"\n\n" + retainedRecentMessagesHeading + "\n" + retainedUserLabel + ":\n> " + strings.ReplaceAll(retained, "\n", "\n> ") +
		"\n\n" + evidence
	return message.Message{Role: message.RoleUser, Content: body, IsCompactionSummary: true, CompactionSummaryMode: compactionSummaryModeModelDriven, CompactionRequestSources: buildCheckpointRequestSources(body, nil, original, []evidenceItem{item})}
}

func TestCheckpointRequestProjectionDeduplicatesSameSourceSections(t *testing.T) {
	request := "Fix the parser.\n\n## Requirements\nKeep empty input valid."
	msg := requestDedupFixture(request, request, request, request)
	before := msg.Content
	projected := projectCheckpointRequests([]message.Message{msg})[0].Content
	if msg.Content != before {
		t.Fatal("projection changed the durable checkpoint")
	}
	if got := strings.Count(projected, checkpointSameRequestPointer); got != 1 {
		t.Fatalf("pointers = %d, want 1:\n%s", got, projected)
	}
	if got := strings.Count(projected, "Keep empty input valid"); got != 1 {
		t.Fatalf("request copies = %d, want only the authoritative section", got)
	}
	for _, want := range []string{
		message.CompactionAnchorsSupersededLabel,
		"Old direction no longer in force.",
		"Evidence ID: " + evidenceItemID(buildUserCorrectionEvidence("message 1 (user)", request)), "Evidence Kind: user_correction",
		"## Progress",
	} {
		if !strings.Contains(projected, want) {
			t.Fatalf("lost %q in\n%s", want, projected)
		}
	}
	again := projectCheckpointRequests([]message.Message{{Role: message.RoleUser, Content: projected, IsCompactionSummary: true, CompactionSummaryMode: compactionSummaryModeModelDriven, CompactionRequestSources: msg.CompactionRequestSources}})[0].Content
	if again != projected {
		t.Fatal("projection not idempotent")
	}
}

func TestCheckpointRequestProjectionKeepsDifferentSourceCopies(t *testing.T) {
	request := "Fix the parser.\n\n## Requirements\nKeep empty input valid."
	msg := requestDedupFixture(request, "Add feature X first.", "Do not touch the docs.", "Earlier instruction kept verbatim.")
	projected := projectCheckpointRequests([]message.Message{msg})[0].Content
	if strings.Contains(projected, checkpointSameRequestPointer) {
		t.Fatalf("unrelated copies collapsed:\n%s", projected)
	}
	for _, want := range []string{"Add feature X first.", "Do not touch the docs.", "Earlier instruction kept verbatim."} {
		if !strings.Contains(projected, want) {
			t.Fatalf("lost %q in\n%s", want, projected)
		}
	}
}

func TestCheckpointRequestProjectionKeepsTruncatedRequestCopies(t *testing.T) {
	request := strings.Repeat("Keep the parser behavior stable. ", 300)
	msg := requestDedupFixture(request, request, request, request)
	projected := projectCheckpointRequests([]message.Message{msg})[0].Content
	if !strings.Contains(projected, "\n"+truncatedRequestNotice) {
		t.Fatal("fixture request was not truncated")
	}
	if strings.Contains(projected, checkpointSameRequestPointer) {
		t.Fatalf("truncated request copies collapsed:\n%s", projected)
	}
}
