package agent

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/agent/checkpointfmt"
	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

// asyncQuestionAnswerMessage builds a recorded question result in the shape
// the runtime persists for an asynchronous answer: a user-role decision whose
// durable fact carries the question item in its updates and the outcome in its
// result.
func asyncQuestionAnswerMessage(questionID, header, question, outcome string, selected ...string) message.Message {
	fact := map[string]any{
		"operation": "answer",
		"updates": []any{map[string]any{
			"request_id": questionID,
			"item": map[string]any{
				"header":   header,
				"question": question,
				"options": []any{
					map[string]any{"id": "defer", "label": "Defer the load benchmark"},
					map[string]any{"id": "run_now", "label": "Run the isolated load benchmark now"},
				},
				"response_policy": tools.QuestionPolicyUserRequired,
			},
			"async":    true,
			"visible":  true,
			"outcome":  outcome,
			"selected": selected,
		}},
		"result": map[string]any{
			"question_id": questionID,
			"result_id":   questionID + "-result",
			"header":      header,
			"selected":    selected,
			"outcome":     outcome,
		},
	}
	return message.Message{
		Role:     message.RoleUser,
		Kind:     message.KindQuestionResult,
		Content:  "Question answered: " + header,
		Question: mustJSONRawForDecisionTest(fact),
	}
}

// syncQuestionExchange builds a synchronous question: the assistant call that
// asks it and the tool result that carries the answer.
func syncQuestionExchange(callID, header, question, outcome string, selected ...string) (message.Message, message.Message) {
	args := mustJSONRawForDecisionTest(map[string]any{"questions": []any{map[string]any{
		"header":   header,
		"question": question,
		"options":  []any{map[string]any{"id": "once", "label": "Retry once"}, map[string]any{"id": "skip", "label": "Skip the retry"}},
	}}})
	answer := map[string]any{"question_id": callID + "-q", "header": header, "outcome": outcome}
	if len(selected) > 0 {
		answer["selected"] = selected
	}
	payload := string(mustJSONRawForDecisionTest(map[string]any{"status": tools.QuestionStatusResolved, "answers": []any{answer}}))
	call := message.Message{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: callID, Name: tools.NameQuestion, Args: args}}}
	result := message.Message{Role: message.RoleTool, ToolCallID: callID, Content: payload, ToolPayload: payload, ToolStatus: message.ToolStatusSuccess}
	return call, result
}

// mustJSONRawForDecisionTest encodes a fixture the way the runtime persists
// question facts and tool payloads.
func mustJSONRawForDecisionTest(v any) []byte {
	data, err := jsonx.Marshal(v)
	if err != nil {
		panic(err)
	}
	return data
}

func userDecisionItems(items []evidenceItem) []string {
	var out []string
	for _, item := range items {
		if item.Kind == evidenceUserDecision {
			out = append(out, item.AnchorText)
		}
	}
	return out
}

func TestQuestionToolResultDecisionsPairWithTheQuestionCall(t *testing.T) {
	call, result := syncQuestionExchange("call-1", "Retry scope", "Retry the isolated run after the failure?", tools.QuestionOutcomeAnswered, "Retry once")
	lookup := questionCallLookupFromMessages([]message.Message{call, result})
	got := questionToolResultDecisions(result, lookup)
	if want := []string{"Retry scope: Retry the isolated run after the failure? → Retry once"}; !slices.Equal(got, want) {
		t.Fatalf("decisions = %q, want %q", got, want)
	}

	// The same payload answering a non-question call is not a user answer.
	echo := message.Message{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: "call-1", Name: tools.NameShell, Args: []byte(`{"command":"cat answers.json"}`)}}}
	if got := questionToolResultDecisions(result, questionCallLookupFromMessages([]message.Message{echo, result})); len(got) != 0 {
		t.Fatalf("a shell result must not become a user decision: %q", got)
	}
	// An unpaired result has no question to attribute.
	if got := questionToolResultDecisions(result, questionCallLookupFromMessages([]message.Message{result})); len(got) != 0 {
		t.Fatalf("an unpaired result must not become a user decision: %q", got)
	}
	for _, outcome := range []string{tools.QuestionOutcomeDefaulted, tools.QuestionOutcomeNoResponse, tools.QuestionOutcomeCancelled, tools.QuestionOutcomeSuperseded} {
		call, result := syncQuestionExchange("call-2", "Retry scope", "Retry?", outcome, "Retry once")
		if got := questionToolResultDecisions(result, questionCallLookupFromMessages([]message.Message{call, result})); len(got) != 0 {
			t.Fatalf("%s outcome must not become a user decision: %q", outcome, got)
		}
	}
	// A wait that reports only the outcome of an earlier decision adds nothing.
	call, result = syncQuestionExchange("call-3", "Retry scope", "Retry?", tools.QuestionOutcomeAnswered)
	if got := questionToolResultDecisions(result, questionCallLookupFromMessages([]message.Message{call, result})); len(got) != 0 {
		t.Fatalf("an outcome-only answer must not become a user decision: %q", got)
	}
}

func TestCollectEvidenceItemsCapturesAnsweredQuestions(t *testing.T) {
	call, result := syncQuestionExchange("call-1", "Retry scope", "Retry the isolated run?", tools.QuestionOutcomeAnswered, "Retry once")
	defaultedCall, defaulted := syncQuestionExchange("call-2", "Cleanup", "Remove the scratch directory?", tools.QuestionOutcomeDefaulted, "Skip the retry")
	messages := []message.Message{
		{Role: message.RoleUser, Content: "profile the parser memory use"},
		asyncQuestionAnswerMessage("q1", "Load benchmark", "Run the isolated load benchmark now?", tools.QuestionOutcomeAnswered, "Run the isolated load benchmark now"),
		asyncQuestionAnswerMessage("q2", "Report format", "Attach raw samples?", tools.QuestionOutcomeDefaulted, "Defer the load benchmark"),
		call, result,
		defaultedCall, defaulted,
	}
	got := userDecisionItems(collectEvidenceItems(messages))
	want := []string{
		"Retry scope: Retry the isolated run? → Retry once",
		"Load benchmark: Run the isolated load benchmark now? → Run the isolated load benchmark now",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("user decision evidence = %q, want %q", got, want)
	}
	for _, item := range collectEvidenceItems(messages) {
		if item.Kind == evidenceUserDecision && item.Priority != evidencePriority(evidenceUserCorrection) {
			t.Fatalf("user decision priority = %d, want the user-correction priority", item.Priority)
		}
	}
}

func TestRuntimeEvidenceRecordsQuestionAnswers(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	call, result := syncQuestionExchange("call-1", "Retry scope", "Retry the isolated run?", tools.QuestionOutcomeAnswered, "Retry once")
	a.ctxMgr.Append(call)
	a.ctxMgr.Append(result)
	a.recordEvidenceFromMessage(result)
	answer := asyncQuestionAnswerMessage("q1", "Load benchmark", "Run the isolated load benchmark now?", tools.QuestionOutcomeAnswered, "Run the isolated load benchmark now")
	a.ctxMgr.Append(answer)
	a.recordEvidenceFromMessage(answer)
	defaulted := asyncQuestionAnswerMessage("q2", "Report format", "Attach raw samples?", tools.QuestionOutcomeDefaulted, "Defer the load benchmark")
	a.recordEvidenceFromMessage(defaulted)

	want := []string{
		"Retry scope: Retry the isolated run? → Retry once",
		"Load benchmark: Run the isolated load benchmark now? → Run the isolated load benchmark now",
	}
	if got := userDecisionItems(a.evidence.snapshot()); !slices.Equal(got, want) {
		t.Fatalf("runtime user decisions = %q, want %q", got, want)
	}
	// Rebuilding from a message list pairs results with calls from that list,
	// not from the live context.
	a.ctxMgr.RestoreMessages(nil)
	a.resetRuntimeEvidenceFromMessages([]message.Message{call, result, answer, defaulted})
	if got := userDecisionItems(a.evidence.snapshot()); !slices.Equal(got, want) {
		t.Fatalf("rebuilt user decisions = %q, want %q", got, want)
	}
	if got := userDecisionItems(a.evidenceItemsForCompaction(a.ctxMgr.GetMaxTokens())); len(got) != len(want) {
		t.Fatalf("every user decision must reach the compaction evidence, got %q", got)
	}
}

func TestBuildCompactionAnchorsFoldsUserDecisionsByHeader(t *testing.T) {
	previous := compactionAnchors{
		OriginalRequest: "profile the parser memory use",
		Constraints:     []string{"do not change the public API"},
		Decisions: []string{
			"Load benchmark: Run the isolated load benchmark now? → Defer the load benchmark",
			"Retry scope: Retry the isolated run? → Retry once",
		},
	}
	items := []evidenceItem{
		withSequence(buildUserDecisionEvidence("message 4", "Retry scope: Retry the isolated run? → Retry once"), 2),
		withSequence(buildUserDecisionEvidence("message 7", "Load benchmark: Run the isolated load benchmark now? → Run the isolated load benchmark now"), 5),
		withSequence(buildUserDecisionEvidence("message 9", "Report format: Attach raw samples? → Yes"), 6),
	}
	next := buildCompactionAnchors(previous, "", items)
	want := []string{
		"Retry scope: Retry the isolated run? → Retry once",
		"Load benchmark: Run the isolated load benchmark now? → Run the isolated load benchmark now",
		"Report format: Attach raw samples? → Yes",
	}
	if !slices.Equal(next.Decisions, want) {
		t.Fatalf("decisions = %q, want %q", next.Decisions, want)
	}
	if !slices.Equal(next.Constraints, previous.Constraints) || len(next.SupersededConstraints) != 0 {
		t.Fatalf("user decisions must not touch the constraint lists: %+v", next)
	}
	rendered := renderCompactionAnchors(next)
	if !strings.Contains(rendered, message.CompactionAnchorsConstraintsLabel+"\n- do not change the public API\n"+message.CompactionAnchorsDecisionsLabel+"\n") {
		t.Fatalf("user decisions must render under their own label after the constraints:\n%s", rendered)
	}
	if parsed := parseCompactionAnchors(rendered); !slices.Equal(parsed.Decisions, want) || !slices.Equal(parsed.Constraints, previous.Constraints) {
		t.Fatalf("anchors did not round-trip: %+v", parsed)
	}

	// An older answer replayed before the newer one cannot win.
	replayed := buildCompactionAnchors(next, "", []evidenceItem{
		withSequence(buildUserDecisionEvidence("message 2", "Load benchmark: Run the isolated load benchmark now? → Defer the load benchmark"), 1),
		withSequence(buildUserDecisionEvidence("message 7", "Load benchmark: Run the isolated load benchmark now? → Run the isolated load benchmark now"), 5),
	})
	if got := replayed.Decisions; !slices.Contains(got, want[1]) || slices.Contains(got, previous.Decisions[0]) {
		t.Fatalf("the latest answer must win the replay: %q", got)
	}
}

func TestBuildCompactionAnchorsBoundsUserDecisions(t *testing.T) {
	var items []evidenceItem
	for i := range compactAnchorsMaxConstraints + 3 {
		items = append(items, withSequence(buildUserDecisionEvidence("message", fmt.Sprintf("Question %02d: Proceed? → Yes", i)), i+1))
	}
	anchors := buildCompactionAnchors(compactionAnchors{}, "", items)
	if len(anchors.Decisions) != compactAnchorsMaxConstraints || anchors.DecisionsOmittedNote == "" {
		t.Fatalf("decisions must share the anchor bound and disclose omissions: %+v", anchors)
	}
	parsed := parseCompactionAnchors(renderCompactionAnchors(anchors))
	if parsed.DecisionsOmittedNote != anchors.DecisionsOmittedNote || parsed.OmittedNote != "" {
		t.Fatalf("the decisions omission note must round-trip in its own list: %+v", parsed)
	}
}

func withSequence(item evidenceItem, sequence int) evidenceItem {
	item.Sequence = sequence
	return item
}

func TestResolveCheckpointConstraintsSelectsAnsweredQuestions(t *testing.T) {
	call, result := syncQuestionExchange("call-1", "Retry scope", "Retry the isolated run?", tools.QuestionOutcomeAnswered, "Retry once")
	history := []message.Message{
		{Role: message.RoleUser, Content: "profile the parser memory use"},
		asyncQuestionAnswerMessage("q1", "Load benchmark", "Run the isolated load benchmark now?", tools.QuestionOutcomeAnswered, "Defer the load benchmark"),
		asyncQuestionAnswerMessage("q1", "Load benchmark", "Run the isolated load benchmark now?", tools.QuestionOutcomeAnswered, "Run the isolated load benchmark now"),
		call, result,
	}
	selected, err := resolveCheckpointConstraints(history, []string{"Load benchmark"})
	if err != nil {
		t.Fatal(err)
	}
	if len(selected) != 1 || selected[0].Kind != evidenceUserDecision ||
		selected[0].AnchorText != "Load benchmark: Run the isolated load benchmark now? → Run the isolated load benchmark now" {
		t.Fatalf("the latest answer must be selected as a user decision: %+v", selected)
	}
	if _, err := resolveCheckpointConstraints(history, []string{"the isolated"}); err == nil || !strings.Contains(err.Error(), "multiple answered questions") {
		t.Fatalf("a quote matching two questions must be rejected, got %v", err)
	}
	// A user instruction match keeps precedence over answered questions.
	selected, err = resolveCheckpointConstraints(history, []string{"profile the parser"})
	if err != nil || len(selected) != 1 || selected[0].Kind != evidenceStatedConstraint {
		t.Fatalf("user instruction selection changed: %+v, %v", selected, err)
	}

	// Selecting the older answer cannot replace the newer one in the anchors.
	runtime := collectEvidenceItems(history)
	older := buildUserDecisionEvidence("runtime question answer", "Load benchmark: Run the isolated load benchmark now? → Defer the load benchmark")
	merged := checkpointConstraintEvidence(history, runtime, []evidenceItem{older})
	anchors := buildCompactionAnchors(compactionAnchors{}, "", merged)
	if !slices.Contains(anchors.Decisions, "Load benchmark: Run the isolated load benchmark now? → Run the isolated load benchmark now") {
		t.Fatalf("a selected older answer replaced the newer one: %q", anchors.Decisions)
	}
}

func TestLooksLikeStatedConstraintRecognizesStandingAuthorizations(t *testing.T) {
	for _, text := range []string{
		"you're authorized to run the remaining benchmarks",
		"You are authorized to rerun the isolated suite",
		"后续不需要我批准了，继续完成剩余步骤",
		"这一阶段已授权，按计划推进",
		"无需批准，直接执行剩余的验证",
		"不用确认，直接执行剩余的验证",
		"无需确认，直接执行剩余的验证",
		"不用再问，直接执行剩余的验证",
	} {
		if !looksLikeStatedConstraint(text) {
			t.Errorf("standing authorization not recognized: %q", text)
		}
	}
	// Phrases that are already corrections stay corrections.
	for _, text := range []string{"no need to ask before each rerun", "you don't need my approval for reruns"} {
		if !looksLikeUserCorrection(text) {
			t.Errorf("authorization phrased as a correction must stay a correction: %q", text)
		}
	}
}

// TestUserDecisionsSurviveRecursiveModelDrivenCheckpoints pins the failure the
// user decision anchors exist for: an authorization granted through a question
// early in a long task must still be in the session anchors after the answer
// itself, and several later checkpoints, have been archived.
func TestUserDecisionsSurviveRecursiveModelDrivenCheckpoints(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	a.requestBatches.reserve(a.sessionEpoch, 0)
	appendRecorded := func(msg message.Message) {
		a.ctxMgr.Append(msg)
		a.recordEvidenceFromMessage(msg)
	}
	appendRecorded(message.Message{Role: message.RoleUser, Content: "reduce the parser memory use and verify it with the load benchmark"})
	appendRecorded(message.Message{Role: message.RoleAssistant, Content: "asking whether the load benchmark may run now"})
	appendRecorded(asyncQuestionAnswerMessage("q1", "Load benchmark", "The load benchmark may slow this machine down. Run the isolated load benchmark now?", tools.QuestionOutcomeAnswered, "Run the isolated load benchmark now"))
	appendRecorded(asyncQuestionAnswerMessage("q2", "Report format", "Attach raw samples to the report?", tools.QuestionOutcomeDefaulted, "Defer the load benchmark"))
	const decision = "Load benchmark: The load benchmark may slow this machine down. Run the isolated load benchmark now? → Run the isolated load benchmark now"

	for round := 1; round <= 4; round++ {
		appendRecorded(message.Message{Role: message.RoleAssistant, Content: fmt.Sprintf("round %d: benchmark iteration", round)})
		if round == 3 {
			call, result := syncQuestionExchange("call-retry", "Retry scope", "Retry the failed benchmark shard?", tools.QuestionOutcomeAnswered, "Retry once")
			appendRecorded(call)
			appendRecorded(result)
			appendRecorded(message.Message{Role: message.RoleAssistant, Content: "retrying the shard"})
		}
		snapshot := a.ctxMgr.Snapshot()
		headSplit := len(snapshot) - 1
		bundle := modelDrivenBarrierSnapshot{snapshot: snapshot, evidenceItems: a.evidenceItemsForCompaction(a.ctxMgr.GetMaxTokens())}
		req := &modelDrivenCheckpointRequest{Args: tools.CompactContextArgs{
			ActiveObjective: "reduce the parser memory use",
			NextStep:        "run the next benchmark iteration",
			Decisions:       []string{fmt.Sprintf("round %d: keep the arena allocator", round)},
		}}
		summary := a.buildModelDrivenCheckpointSummary(bundle, snapshot, headSplit, req)
		draft := &compactionDraft{
			NewMessages:    []message.Message{{Role: message.RoleUser, Content: buildCompactionCheckpointMessage(summary, nil, compactionSummaryModeModelDriven, nil), IsCompactionSummary: true}},
			HeadSplit:      headSplit,
			Index:          round,
			AbsHistoryPath: filepath.Join(a.sessionDir, fmt.Sprintf("history-%d.md", round)),
			SummaryMode:    compactionSummaryModeModelDriven,
			PlanID:         uint64(round),
			Target:         compactionTarget{sessionEpoch: a.sessionEpoch},
		}
		if err := a.applyCompactionDraft(draft); err != nil {
			t.Fatalf("apply round %d: %v", round, err)
		}
		checkpoint := e2eCheckpointAt(t, a)
		anchors := parseCompactionAnchors(message.CompactionAnchorsSection(checkpoint.Content))
		if !slices.Contains(anchors.Decisions, decision) {
			t.Fatalf("round %d lost the answered authorization:\n%s", round, checkpoint.Content)
		}
		for _, line := range anchors.Decisions {
			if strings.HasPrefix(line, "Report format:") {
				t.Fatalf("round %d carried a defaulted question as a user decision: %q", round, anchors.Decisions)
			}
		}
		if round >= 3 && !slices.Contains(anchors.Decisions, "Retry scope: Retry the failed benchmark shard? → Retry once") {
			t.Fatalf("round %d lost the synchronous answer: %q", round, anchors.Decisions)
		}
		if round > 1 {
			state := e2eTypedStateOf(t, checkpoint)
			if !slices.Equal(state.Decisions, req.Args.Decisions) || !slices.Contains(state.CarriedDecisions, "round 1: keep the arena allocator") {
				t.Fatalf("round %d decisions must split into stated and carried: %+v", round, state)
			}
			keyDecisions, ok := checkpointfmt.Section(compactionSummaryBody(checkpoint.Content), checkpointfmt.KeyDecisionsHeading)
			if !ok || !strings.Contains(keyDecisions, typedStateCarriedDecisionsLabel) {
				t.Fatalf("round %d must label carried decisions:\n%s", round, keyDecisions)
			}
		}
	}
}

func TestEvidenceTrackerSparesUserDecisionsOnOverflow(t *testing.T) {
	var tracker evidenceCandidateTracker
	tracker.add(buildUserDecisionEvidence("message 1", "Load benchmark: Run it now? → Yes"))
	for i := range maxEvidenceCandidates + 5 {
		tracker.add(buildEvidenceItem(evidenceToolDiff, "Recent code diff", "", "tool diff", fmt.Sprintf("diff %d", i)))
	}
	items := tracker.snapshot()
	if len(items) != maxEvidenceCandidates {
		t.Fatalf("tracker len = %d, want %d", len(items), maxEvidenceCandidates)
	}
	if got := userDecisionItems(items); !slices.Equal(got, []string{"Load benchmark: Run it now? → Yes"}) {
		t.Fatalf("overflow evicted the user decision: %q", got)
	}
	if items[1].Excerpt != "diff 6" || items[len(items)-1].Excerpt != fmt.Sprintf("diff %d", maxEvidenceCandidates+4) {
		t.Fatalf("overflow must evict the oldest other items: first=%q last=%q", items[1].Excerpt, items[len(items)-1].Excerpt)
	}

	// With nothing else left to drop, decisions go oldest-first.
	var decisions evidenceCandidateTracker
	for i := range maxEvidenceCandidates + 2 {
		decisions.add(buildUserDecisionEvidence("message", fmt.Sprintf("Question %02d: Proceed? → Yes", i)))
	}
	if got := userDecisionItems(decisions.snapshot()); len(got) != maxEvidenceCandidates || got[0] != "Question 02: Proceed? → Yes" {
		t.Fatalf("decision overflow must drop the oldest decisions: %q", got[:2])
	}
}
