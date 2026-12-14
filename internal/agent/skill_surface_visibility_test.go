package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/skill"
	"github.com/keakon/chord/internal/tools"
)

func largeSkillBody() string {
	return "Follow the workflow.\n\n## Inspect\n\n" + strings.Repeat("Inspect each change carefully and record the evidence. ", 40)
}

func newSkillSurfaceTestAgent(t *testing.T, body string) (*MainAgent, *skill.Meta) {
	t.Helper()
	root := t.TempDir()
	a := newTestMainAgent(t, root)
	meta := writeTempSkill(t, root, "surface-skill", body, false)
	a.SetSkills([]*skill.Meta{meta})
	turnCtx, turnCancel := context.WithCancel(context.Background())
	t.Cleanup(turnCancel)
	a.turn = &Turn{ID: 1, Ctx: turnCtx, Cancel: turnCancel}
	return a, meta
}

func skillResultFor(t *testing.T, meta *skill.Meta) string {
	t.Helper()
	return skillResultForArgs(t, meta, "")
}

func skillResultForArgs(t *testing.T, meta *skill.Meta, args string) string {
	t.Helper()
	sk, err := skill.LoadSkill(meta.Location)
	if err != nil {
		t.Fatalf("LoadSkill: %v", err)
	}
	return skillFullResult(t, sk, args)
}

func skillRoundMessages(rounds int) []message.Message {
	msgs := make([]message.Message, 0, rounds*2)
	for i := range rounds {
		id := fmt.Sprintf("read-%d", i)
		msgs = append(msgs,
			message.Message{Role: message.RoleAssistant, RequestBatch: 1, ToolCalls: []message.ToolCall{
				{ID: id, Name: tools.NameRead, Args: fmt.Appendf(nil, `{"path":"sample-%d.go"}`, i)},
			}},
			message.Message{Role: message.RoleTool, ToolCallID: id, ToolStatus: message.ToolStatusSuccess, Content: strings.Repeat("sample output\n", 40)},
		)
	}
	return msgs
}

func appendSkillLoad(t *testing.T, msgs []message.Message, meta *skill.Meta, id string, batch uint64, args, result string) []message.Message {
	t.Helper()
	callArgs, err := tools.SkillCallArguments(meta.Name, args)
	if err != nil {
		t.Fatalf("SkillCallArguments: %v", err)
	}
	return append(msgs,
		message.Message{Role: message.RoleAssistant, RequestBatch: batch, ToolCalls: []message.ToolCall{{ID: id, Name: tools.NameSkill, Args: callArgs}}},
		message.Message{Role: message.RoleTool, ToolCallID: id, ToolStatus: message.ToolStatusSuccess, Content: result},
	)
}

func prepareSkillRequestSurface(a *MainAgent, msgs []message.Message, batch uint64) []message.Message {
	setTestRequestBatch(a, msgs, batch)
	prepared := a.prepareMessagesForLLM(msgs)
	a.updatePreparedLLMRequestSurface(a.currentTurnID(), prepared, requestSource{})
	return prepared
}

func preparedToolContent(messages []message.Message, toolCallID string) string {
	for i := range messages {
		if messages[i].Role == message.RoleTool && messages[i].ToolCallID == toolCallID {
			return messages[i].Content
		}
	}
	return ""
}

func preparedBodyIsComplete(content string) bool {
	_, ok := tools.SkillResultBodyDigest(content)
	return ok
}

// The sidebar and the reload short-circuit must describe what requesttrim
// actually left in the request, not a threshold prediction. Requesttrim keeps
// the latest same-turn body complete even after every stale gate is crossed;
// a new real user message or checkpoint ends that protection, and the body
// then takes the ordinary cross-turn rule.
func TestSkillBodyPresentFollowsActualPreparedSurfaceGates(t *testing.T) {
	a, meta := newSkillSurfaceTestAgent(t, largeSkillBody())
	full := skillResultFor(t, meta)
	digest := skillDigest(t, full)
	staleAge := uint64(a.contextReductionPolicy().StaleAgeTurns)

	t.Run("age one before stale keeps a body the other gates cannot summarize", func(t *testing.T) {
		msgs := append([]message.Message{{Role: message.RoleUser, Content: "apply the workflow"}}, skillRoundMessages(1)...)
		msgs = appendSkillLoad(t, msgs, meta, "skill-1", 1, "", full)
		a.ctxMgr.RestoreMessages(msgs)

		prepared := prepareSkillRequestSurface(a, msgs, staleAge)
		if !preparedBodyIsComplete(preparedToolContent(prepared, "skill-1")) {
			t.Fatal("requesttrim summarized the body one batch before the stale age")
		}
		if state := a.FocusedSkillInvocationStates()[0]; !state.BodyPresent {
			t.Fatalf("body present in the prepared surface but sidebar state = %+v", state)
		}
		if !a.HasSkillBodyInContext(digest) {
			t.Fatal("reload must report the prepared body as visible")
		}
	})

	t.Run("result-count gate keeps an aged body complete", func(t *testing.T) {
		msgs := append([]message.Message{{Role: message.RoleUser, Content: "apply the workflow"}}, skillRoundMessages(1)...)
		msgs = appendSkillLoad(t, msgs, meta, "skill-1", 1, "", full)
		a.ctxMgr.RestoreMessages(msgs)

		prepared := prepareSkillRequestSurface(a, msgs, staleAge+2)
		if !preparedBodyIsComplete(preparedToolContent(prepared, "skill-1")) {
			t.Fatal("requesttrim summarized a body below the minimum tool-result count")
		}
		if !a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("sidebar ignored the complete prepared body")
		}
	})

	t.Run("crossing size and result-count gates keeps the current-turn body", func(t *testing.T) {
		msgs := append([]message.Message{{Role: message.RoleUser, Content: "apply the workflow"}}, skillRoundMessages(5)...)
		msgs = appendSkillLoad(t, msgs, meta, "skill-1", 1, "", full)
		a.ctxMgr.RestoreMessages(msgs)

		prepared := prepareSkillRequestSurface(a, msgs, staleAge+1)
		if !preparedBodyIsComplete(preparedToolContent(prepared, "skill-1")) {
			t.Fatal("requesttrim summarized the latest body of the current turn")
		}
		if !a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("sidebar ignored the protected current-turn body")
		}
		if !a.HasSkillBodyInContext(digest) {
			t.Fatal("reload must short-circuit while the current-turn body stays complete")
		}
	})

	t.Run("a new user turn ends protection and summarizes the previous body", func(t *testing.T) {
		msgs := append([]message.Message{{Role: message.RoleUser, Content: "apply the workflow"}}, skillRoundMessages(5)...)
		msgs = appendSkillLoad(t, msgs, meta, "skill-1", 1, "", full)
		a.ctxMgr.RestoreMessages(msgs)
		if first := prepareSkillRequestSurface(a, msgs, staleAge+1); !preparedBodyIsComplete(preparedToolContent(first, "skill-1")) {
			t.Fatal("fixture body was not protected in its own turn")
		}

		msgs = append(msgs,
			message.Message{Role: message.RoleAssistant, Content: "done"},
			message.Message{Role: message.RoleUser, Content: "start the next task"},
		)
		a.ctxMgr.RestoreMessages(msgs)
		prepared := prepareSkillRequestSurface(a, msgs, staleAge+2)
		summarized := preparedToolContent(prepared, "skill-1")
		if preparedBodyIsComplete(summarized) {
			t.Fatalf("previous-turn body kept current-turn protection: %q", summarized)
		}
		for _, anchor := range []string{"<name>" + meta.Name + "</name>", "<root>" + meta.RootDir + "</root>"} {
			if !strings.Contains(summarized, anchor) {
				t.Fatalf("cross-turn skill summary lost anchor %q: %q", anchor, summarized)
			}
		}
		if a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("sidebar still reports the previous-turn body as present")
		}
		if a.HasSkillBodyInContext(digest) {
			t.Fatal("reload must not short-circuit on a previous-turn body")
		}
	})

	t.Run("a synthetic user message does not end protection", func(t *testing.T) {
		msgs := append([]message.Message{{Role: message.RoleUser, Content: "apply the workflow"}}, skillRoundMessages(5)...)
		msgs = appendSkillLoad(t, msgs, meta, "skill-1", 1, "", full)
		a.ctxMgr.RestoreMessages(msgs)
		if first := prepareSkillRequestSurface(a, msgs, staleAge+1); !preparedBodyIsComplete(preparedToolContent(first, "skill-1")) {
			t.Fatal("fixture body was not protected in its own turn")
		}

		msgs = append(msgs, message.Message{Role: message.RoleUser, Kind: message.KindStreamContinue, Content: "continue"})
		a.ctxMgr.RestoreMessages(msgs)
		prepared := prepareSkillRequestSurface(a, msgs, staleAge+2)
		if !preparedBodyIsComplete(preparedToolContent(prepared, "skill-1")) {
			t.Fatal("synthetic user message ended current-turn skill-body protection")
		}
		if !a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("sidebar dropped the body after a synthetic user message")
		}
	})

	t.Run("a checkpoint ends protection and summarizes the previous body", func(t *testing.T) {
		msgs := append([]message.Message{{Role: message.RoleUser, Content: "apply the workflow"}}, skillRoundMessages(5)...)
		msgs = appendSkillLoad(t, msgs, meta, "skill-1", 1, "", full)
		a.ctxMgr.RestoreMessages(msgs)
		if first := prepareSkillRequestSurface(a, msgs, staleAge+1); !preparedBodyIsComplete(preparedToolContent(first, "skill-1")) {
			t.Fatal("fixture body was not protected in its own turn")
		}

		msgs = append(msgs, message.Message{Role: message.RoleUser, IsCompactionSummary: true, Content: "[Context Summary]"})
		a.ctxMgr.RestoreMessages(msgs)
		prepared := prepareSkillRequestSurface(a, msgs, staleAge+2)
		if preparedBodyIsComplete(preparedToolContent(prepared, "skill-1")) {
			t.Fatal("checkpoint left the previous skill body protected")
		}
		if a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("sidebar reported a body from before the checkpoint")
		}
	})
}

// Only the latest successful load of a skill decides its state. Loading a
// newer body moves protection to it; the older same-name body keeps the
// ordinary reduction rules instead of holding the skill state green by itself.
func TestSkillBodyPresentFollowsLatestSameNameLoad(t *testing.T) {
	body := largeSkillBody()

	t.Run("older repeated copy leaves the latest complete body present", func(t *testing.T) {
		a, meta := newSkillSurfaceTestAgent(t, body)
		full := skillResultFor(t, meta)
		staleAge := uint64(a.contextReductionPolicy().StaleAgeTurns)

		msgs := append([]message.Message{{Role: message.RoleUser, Content: "apply the workflow"}}, skillRoundMessages(4)...)
		msgs = appendSkillLoad(t, msgs, meta, "skill-1", 1, "", full)
		msgs = appendSkillLoad(t, msgs, meta, "skill-2", 2, "", full)
		a.ctxMgr.RestoreMessages(msgs)

		prepared := prepareSkillRequestSurface(a, msgs, staleAge+1)
		older := preparedToolContent(prepared, "skill-1")
		if !strings.Contains(older, "Repeated skill output omitted") {
			t.Fatalf("older identical load was not reduced as repeated: %q", older)
		}
		if !preparedBodyIsComplete(preparedToolContent(prepared, "skill-2")) {
			t.Fatal("the latest load lost its complete body")
		}
		if !a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("the latest complete body must keep the skill present")
		}
	})

	t.Run("latest new body supersedes an older same-name load", func(t *testing.T) {
		a, meta := newSkillSurfaceTestAgent(t, body)
		staleAge := uint64(a.contextReductionPolicy().StaleAgeTurns)
		olderResult := skillResultForArgs(t, meta, "first")
		latestResult := skillResultForArgs(t, meta, "second")
		msgs := append([]message.Message{{Role: message.RoleUser, Content: "apply the workflow"}}, skillRoundMessages(4)...)
		msgs = appendSkillLoad(t, msgs, meta, "skill-1", 1, "first", olderResult)
		msgs = appendSkillLoad(t, msgs, meta, "skill-2", 2, "second", latestResult)
		a.ctxMgr.RestoreMessages(msgs)

		prepared := prepareSkillRequestSurface(a, msgs, staleAge+2)
		older := preparedToolContent(prepared, "skill-1")
		if preparedBodyIsComplete(older) {
			t.Fatalf("the older same-name body kept protection: %q", older)
		}
		latest := preparedToolContent(prepared, "skill-2")
		if !preparedBodyIsComplete(latest) {
			t.Fatalf("the latest same-name body lost protection: %q", latest)
		}
		if !a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("the latest complete body must keep the skill present")
		}
		if a.HasSkillBodyInContext(skillDigest(t, olderResult)) {
			t.Fatal("reload matched a superseded body")
		}
		if !a.HasSkillBodyInContext(skillDigest(t, latestResult)) {
			t.Fatal("reload did not match the latest body")
		}
	})
}

// Two different skills loaded in one real user turn keep their latest complete
// bodies verbatim in ordinary requests and rebuilt surfaces. Compaction input
// is not a live request, so the same history still summarizes both bodies while
// preserving each skill's own envelope anchors.
func TestCurrentTurnSkillBodiesProtectTwoSkillsAndSummarizeForCompaction(t *testing.T) {
	root := t.TempDir()
	a := newTestMainAgent(t, root)
	first := writeTempSkill(t, root, "first-skill", largeSkillBody(), false)
	second := writeTempSkill(t, root, "second-skill", largeSkillBody()+"\n## Verify\n\nConfirm the second workflow.\n", false)
	a.SetSkills([]*skill.Meta{first, second})
	turnCtx, turnCancel := context.WithCancel(context.Background())
	t.Cleanup(turnCancel)
	a.turn = &Turn{ID: 1, Ctx: turnCtx, Cancel: turnCancel}

	firstFull := skillResultFor(t, first)
	secondFull := skillResultFor(t, second)
	const (
		loadBatch = 10
		// One opaque call ID carries surrounding spaces so the test proves the
		// declaration and result match verbatim instead of only after trimming.
		paddedSkillID = " skill-2 "
	)
	// The history itself carries the age frontier: the compaction scratch reads
	// maxRequestBatch(history), not the live request-batch counter.
	currentBatch := loadBatch + uint64(a.contextReductionPolicy().StaleAgeTurns)
	msgs := []message.Message{{Role: message.RoleUser, Content: "apply both workflows"}}
	msgs = appendSkillLoad(t, msgs, first, "skill-1", loadBatch, "", firstFull)
	msgs = appendSkillLoad(t, msgs, second, paddedSkillID, loadBatch, "", secondFull)
	msgs = append(msgs, skillRoundMessages(5)...)
	msgs = append(msgs, message.Message{Role: message.RoleAssistant, RequestBatch: currentBatch, Content: "continue"})
	a.ctxMgr.RestoreMessages(msgs)

	rebuilt, err := a.rebuildMainLLMRequestMessages(msgs)
	if err != nil {
		t.Fatalf("rebuildMainLLMRequestMessages: %v", err)
	}
	for _, surface := range []struct {
		name     string
		messages []message.Message
	}{
		{"request", a.prepareMessagesForLLM(msgs)},
		{"rebuild", rebuilt},
	} {
		if got := preparedToolContent(surface.messages, "skill-1"); got != firstFull {
			t.Fatalf("%s request rewrote the first skill body: %q", surface.name, got)
		}
		if got := preparedToolContent(surface.messages, paddedSkillID); got != secondFull {
			t.Fatalf("%s request rewrote the second skill body: %q", surface.name, got)
		}
	}

	pruned, _, err := a.prepareCompactionSummaryMessages(msgs)
	if err != nil {
		t.Fatalf("prepareCompactionSummaryMessages: %v", err)
	}
	for _, load := range []struct {
		id   string
		name string
		root string
	}{
		{"skill-1", first.Name, first.RootDir},
		{paddedSkillID, second.Name, second.RootDir},
	} {
		summarized := preparedToolContent(pruned, load.id)
		if summarized == "" {
			t.Fatalf("compaction input lost the %s result", load.name)
		}
		if preparedBodyIsComplete(summarized) {
			t.Fatalf("compaction input kept the %s body complete: %q", load.name, summarized)
		}
		for _, anchor := range []string{"<name>" + load.name + "</name>", "<root>" + load.root + "</root>"} {
			if !strings.Contains(summarized, anchor) {
				t.Fatalf("compaction input lost the %s anchor %q: %q", load.name, anchor, summarized)
			}
		}
	}
}

// A failed load or an already-loaded envelope records the invocation but does
// not supersede the latest complete body: reload must still see that body, and
// requesttrim must keep it complete.
func TestSkillBodyProtectionIgnoresUnsuccessfulSameNameLoads(t *testing.T) {
	a, meta := newSkillSurfaceTestAgent(t, largeSkillBody())
	full := skillResultFor(t, meta)
	digest := skillDigest(t, full)
	staleAge := uint64(a.contextReductionPolicy().StaleAgeTurns)
	sk, err := skill.LoadSkill(meta.Location)
	if err != nil {
		t.Fatalf("LoadSkill: %v", err)
	}
	args, err := tools.SkillCallArguments(meta.Name, "")
	if err != nil {
		t.Fatalf("SkillCallArguments: %v", err)
	}

	msgs := append([]message.Message{{Role: message.RoleUser, Content: "apply the workflow"}}, skillRoundMessages(4)...)
	msgs = appendSkillLoad(t, msgs, meta, "skill-1", 1, "", full)
	msgs = append(msgs,
		message.Message{Role: message.RoleAssistant, RequestBatch: 2, ToolCalls: []message.ToolCall{{ID: "skill-error", Name: tools.NameSkill, Args: args}}},
		message.Message{Role: message.RoleTool, ToolCallID: "skill-error", ToolStatus: message.ToolStatusError, Content: "skill not found"},
		message.Message{Role: message.RoleAssistant, RequestBatch: 3, ToolCalls: []message.ToolCall{{ID: "skill-loaded", Name: tools.NameSkill, Args: args}}},
		message.Message{Role: message.RoleTool, ToolCallID: "skill-loaded", ToolStatus: message.ToolStatusSuccess, Content: tools.FormatSkillAlreadyLoadedResult(sk, "")},
	)
	a.ctxMgr.RestoreMessages(msgs)

	prepared := prepareSkillRequestSurface(a, msgs, staleAge+3)
	if got := preparedToolContent(prepared, "skill-1"); !preparedBodyIsComplete(got) {
		t.Fatalf("a failed or already-loaded reload superseded the full body: %q", got)
	}
	if !a.FocusedSkillInvocationStates()[0].BodyPresent {
		t.Fatal("sidebar lost the body after an unsuccessful reload")
	}
	if !a.HasSkillBodyInContext(digest) {
		t.Fatal("reload did not match the still-protected body")
	}
}

// Re-preparing a growing same-turn history must keep the protected body
// byte-stable across the incremental frozen prefix instead of re-summarizing
// it when the stale gates are crossed.
func TestCurrentTurnSkillBodySurvivesIncrementalReduction(t *testing.T) {
	a, meta := newSkillSurfaceTestAgent(t, largeSkillBody())
	full := skillResultFor(t, meta)
	digest := skillDigest(t, full)
	staleAge := uint64(a.contextReductionPolicy().StaleAgeTurns)
	msgs := []message.Message{{Role: message.RoleUser, Content: "apply the workflow"}}
	msgs = appendSkillLoad(t, msgs, meta, "skill-1", 1, "", full)
	a.ctxMgr.RestoreMessages(msgs)

	first := prepareSkillRequestSurface(a, msgs, 1)
	if !preparedBodyIsComplete(preparedToolContent(first, "skill-1")) {
		t.Fatal("fixture body was not complete before incremental reduction")
	}

	for i := range 5 {
		id := fmt.Sprintf("later-%d", i)
		msgs = append(msgs,
			message.Message{Role: message.RoleAssistant, RequestBatch: uint64(i + 2), ToolCalls: []message.ToolCall{{ID: id, Name: tools.NameRead, Args: fmt.Appendf(nil, `{"path":"sample-%d.go"}`, i)}}},
			message.Message{Role: message.RoleTool, ToolCallID: id, ToolStatus: message.ToolStatusSuccess, Content: strings.Repeat("sample output\n", 40)},
		)
	}
	a.ctxMgr.RestoreMessages(msgs)

	prepared := prepareSkillRequestSurface(a, msgs, staleAge+2)
	if got := preparedToolContent(prepared, "skill-1"); got != full {
		t.Fatalf("incremental reduction rewrote the protected body: %q", got)
	}
	if !a.FocusedSkillInvocationStates()[0].BodyPresent {
		t.Fatal("sidebar lost the body after incremental reduction")
	}
	if !a.HasSkillBodyInContext(digest) {
		t.Fatal("reload did not match the body after incremental reduction")
	}
}

// A newer load of the same skill takes over protection. The next preparation
// must re-scan the prefix so the older body takes the ordinary rules instead of
// remaining complete on a protection it no longer owns.
func TestSupersededSkillBodyDropsProtectionOnIncrementalReduction(t *testing.T) {
	a, meta := newSkillSurfaceTestAgent(t, largeSkillBody())
	firstBody := skillResultForArgs(t, meta, "first")
	secondBody := skillResultForArgs(t, meta, "second")
	staleAge := uint64(a.contextReductionPolicy().StaleAgeTurns)
	shellContent := strings.Repeat("processed item ok\n", 300)
	msgs := append([]message.Message{{Role: message.RoleUser, Content: "apply the workflow"}}, skillRoundMessages(5)...)
	msgs = append(msgs,
		message.Message{Role: message.RoleAssistant, RequestBatch: 1, ToolCalls: []message.ToolCall{{ID: "shell-1", Name: tools.NameShell, Args: []byte(`{"command":"make"}`)}}},
		message.Message{Role: message.RoleTool, ToolCallID: "shell-1", ToolStatus: message.ToolStatusSuccess, Content: shellContent},
	)
	msgs = appendSkillLoad(t, msgs, meta, "skill-1", 1, "first", firstBody)
	a.ctxMgr.RestoreMessages(msgs)

	first := prepareSkillRequestSurface(a, msgs, staleAge+1)
	if got := preparedToolContent(first, "skill-1"); !preparedBodyIsComplete(got) {
		t.Fatalf("fixture body was not protected before the superseding load: %q", got)
	}
	if preparedToolContent(first, "shell-1") == shellContent {
		t.Fatal("fixture did not establish reduction savings for the reusable surface")
	}

	msgs = appendSkillLoad(t, msgs, meta, "skill-2", 2, "second", secondBody)
	a.ctxMgr.RestoreMessages(msgs)
	prepared := prepareSkillRequestSurface(a, msgs, staleAge+2)
	if preparedBodyIsComplete(preparedToolContent(prepared, "skill-1")) {
		t.Fatal("the superseded body kept protection on an incremental surface")
	}
	if !preparedBodyIsComplete(preparedToolContent(prepared, "skill-2")) {
		t.Fatal("the newest same-name body lost protection")
	}
	if !a.HasSkillBodyInContext(skillDigest(t, secondBody)) {
		t.Fatal("reload did not match the superseding body")
	}
	if a.HasSkillBodyInContext(skillDigest(t, firstBody)) {
		t.Fatal("reload matched the superseded body")
	}
}

// A session switch retires the previous session's body even while ctxmgr still
// holds its history. The target restore admits the new history, and a restore
// that happens before the epoch advance (resume) must admit it too.
func TestSkillBodyStateRetiresSessionHistoryBoundary(t *testing.T) {
	newHistory := func(t *testing.T, a *MainAgent, meta *skill.Meta, id string) ([]message.Message, string) {
		t.Helper()
		full := skillResultForArgs(t, meta, id)
		msgs := append([]message.Message{{Role: message.RoleUser, Content: "apply the workflow " + id}}, skillRoundMessages(5)...)
		msgs = appendSkillLoad(t, msgs, meta, id, 1, id, full)
		return msgs, full
	}

	t.Run("new session admits a body loaded after its cold switch", func(t *testing.T) {
		a, meta := newSkillSurfaceTestAgent(t, largeSkillBody())
		oldHistory, _ := newHistory(t, a, meta, "old")
		a.ctxMgr.RestoreMessages(oldHistory)
		// No snapshot: the cache is cold when the new-session switch runs.

		a.resetSessionRuntimeState()
		a.installSessionTarget(t.TempDir())
		targetHistory, targetBody := newHistory(t, a, meta, "new")
		for _, msg := range targetHistory {
			a.ctxMgr.Append(msg)
		}
		if state := a.FocusedSkillInvocationStates()[0]; !state.BodyPresent {
			t.Fatalf("new session lost the body loaded after its switch: %+v", state)
		}
		if !a.HasSkillBodyInContext(skillDigest(t, targetBody)) {
			t.Fatal("new session reload did not see the body loaded after its switch")
		}
	})

	t.Run("fork admits the restored prefix after a cold switch", func(t *testing.T) {
		a, meta := newSkillSurfaceTestAgent(t, largeSkillBody())
		oldHistory, _ := newHistory(t, a, meta, "old")
		a.ctxMgr.RestoreMessages(oldHistory)
		// No snapshot: the cache is cold when the fork switch runs.

		a.resetSessionRuntimeState()
		a.installSessionTarget(t.TempDir())
		targetHistory, targetBody := newHistory(t, a, meta, "fork")
		a.ctxMgr.RestoreMessages(targetHistory)
		if state := a.FocusedSkillInvocationStates()[0]; !state.BodyPresent {
			t.Fatalf("fork lost the restored target body: %+v", state)
		}
		if !a.HasSkillBodyInContext(skillDigest(t, targetBody)) {
			t.Fatal("fork reload did not see the restored target body")
		}
	})

	t.Run("advance then restore", func(t *testing.T) {
		a, meta := newSkillSurfaceTestAgent(t, largeSkillBody())
		oldHistory, oldBody := newHistory(t, a, meta, "old")
		a.ctxMgr.RestoreMessages(oldHistory)
		prepareSkillRequestSurface(a, oldHistory, uint64(a.contextReductionPolicy().StaleAgeTurns)+1)
		if !a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("fixture body was not visible before the switch")
		}

		a.advanceSessionIdentity("next-session")
		if state := a.FocusedSkillInvocationStates()[0]; state.BodyPresent {
			t.Fatalf("the replaced session's body survived the boundary: %+v", state)
		}
		if !a.FocusedSkillInvocationStates()[0].LoadedEarlier {
			t.Fatal("the session boundary must not discard invocation history")
		}
		if a.HasSkillBodyInContext(skillDigest(t, oldBody)) {
			t.Fatal("reload treated the replaced session's body as visible")
		}
		if surface, _ := a.preparedSkillSurfaceSnapshot(); surface.present() {
			t.Fatal("prepared surface survived the session identity change")
		}

		targetHistory, targetBody := newHistory(t, a, meta, "target")
		a.ctxMgr.RestoreMessages(targetHistory)
		if state := a.FocusedSkillInvocationStates()[0]; !state.BodyPresent {
			t.Fatalf("restored target body was not admitted: %+v", state)
		}
		if !a.HasSkillBodyInContext(skillDigest(t, targetBody)) {
			t.Fatal("reload did not see the restored target body")
		}
	})

	t.Run("restore then advance keeps the target body", func(t *testing.T) {
		a, meta := newSkillSurfaceTestAgent(t, largeSkillBody())
		oldHistory, _ := newHistory(t, a, meta, "old")
		a.ctxMgr.RestoreMessages(oldHistory)
		prepareSkillRequestSurface(a, oldHistory, uint64(a.contextReductionPolicy().StaleAgeTurns)+1)
		if !a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("fixture body was not visible before the switch")
		}

		targetHistory, targetBody := newHistory(t, a, meta, "target")
		a.beginSkillBodyHistoryTransition()
		a.ctxMgr.RestoreMessages(targetHistory)
		a.advanceSessionIdentity("resumed-session")
		if state := a.FocusedSkillInvocationStates()[0]; !state.BodyPresent {
			t.Fatalf("resume lost the target body at the session boundary: %+v", state)
		}
		if !a.HasSkillBodyInContext(skillDigest(t, targetBody)) {
			t.Fatal("reload did not see the resumed target body")
		}
	})

	t.Run("cold resume boundary hides the old history before restore", func(t *testing.T) {
		a, meta := newSkillSurfaceTestAgent(t, largeSkillBody())
		oldHistory, _ := newHistory(t, a, meta, "old")
		a.ctxMgr.RestoreMessages(oldHistory)
		// Deliberately do not snapshot before begin: the cache baseline is cold
		// and must come from the current ctxmgr generation, not c.history.
		a.beginSkillBodyHistoryTransition()
		if state := a.FocusedSkillInvocationStates()[0]; state.BodyPresent {
			t.Fatalf("cold resume admitted the replaced history before restore: %+v", state)
		}

		targetHistory, targetBody := newHistory(t, a, meta, "target")
		a.ctxMgr.RestoreMessages(targetHistory)
		if state := a.FocusedSkillInvocationStates()[0]; !state.BodyPresent {
			t.Fatalf("cold resume did not admit the restored target: %+v", state)
		}
		a.advanceSessionIdentity("resumed-session")
		if state := a.FocusedSkillInvocationStates()[0]; !state.BodyPresent {
			t.Fatalf("advance re-staled the cold-resumed target: %+v", state)
		}
		if !a.HasSkillBodyInContext(skillDigest(t, targetBody)) {
			t.Fatal("reload lost the cold-resumed target body")
		}
	})

	t.Run("snapshot between restore and advance keeps the target admitted", func(t *testing.T) {
		a, meta := newSkillSurfaceTestAgent(t, largeSkillBody())
		oldHistory, _ := newHistory(t, a, meta, "old")
		a.ctxMgr.RestoreMessages(oldHistory)
		prepareSkillRequestSurface(a, oldHistory, uint64(a.contextReductionPolicy().StaleAgeTurns)+1)
		if !a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("fixture body was not visible before the switch")
		}

		targetHistory, targetBody := newHistory(t, a, meta, "target")
		a.beginSkillBodyHistoryTransition()
		a.ctxMgr.RestoreMessages(targetHistory)
		if state := a.FocusedSkillInvocationStates()[0]; !state.BodyPresent {
			t.Fatalf("restored target body was not admitted before advance: %+v", state)
		}
		if state := a.FocusedSkillInvocationStates()[0]; !state.BodyPresent {
			t.Fatalf("repeated snapshot dropped the admitted target before advance: %+v", state)
		}
		a.advanceSessionIdentity("resumed-session")
		if state := a.FocusedSkillInvocationStates()[0]; !state.BodyPresent {
			t.Fatalf("advance re-staled an admitted target history: %+v", state)
		}
		if !a.HasSkillBodyInContext(skillDigest(t, targetBody)) {
			t.Fatal("reload lost the admitted target body after advance")
		}
	})
}

// A prepared-surface update that leaves the durable history, view, and request
// batch untouched must still invalidate the cached per-skill state.
func TestSkillStateCacheInvalidatesOnPreparedSurfaceUpdate(t *testing.T) {
	a, meta := newSkillSurfaceTestAgent(t, largeSkillBody())
	full := skillResultFor(t, meta)
	msgs := append([]message.Message{{Role: message.RoleUser, Content: "apply the workflow"}}, skillRoundMessages(5)...)
	msgs = appendSkillLoad(t, msgs, meta, "skill-1", 1, "", full)
	a.ctxMgr.RestoreMessages(msgs)

	prepared := prepareSkillRequestSurface(a, msgs, uint64(a.contextReductionPolicy().StaleAgeTurns))
	if !a.FocusedSkillInvocationStates()[0].BodyPresent {
		t.Fatal("freshly prepared full body not reported")
	}
	if !a.FocusedSkillInvocationStates()[0].BodyPresent {
		t.Fatal("cached state changed without a surface update")
	}

	reduced := append([]message.Message(nil), prepared...)
	for i := range reduced {
		if reduced[i].Role == message.RoleTool && reduced[i].ToolCallID == "skill-1" {
			reduced[i].Content = "[Older skill output summarized for this request]"
		}
	}
	a.updatePreparedLLMRequestSurface(a.currentTurnID(), reduced, requestSource{})
	if a.FocusedSkillInvocationStates()[0].BodyPresent {
		t.Fatal("cached state survived a prepared-surface update")
	}
}

// A body from a previous turn or a checkpoint must not carry into the later
// context the sidebar renders. A retired surface alone does not hide a body
// the current turn still holds: requesttrim keeps that body complete.
func TestSkillBodyStateBoundariesRetirePreparedSurface(t *testing.T) {
	fullFixture := func(t *testing.T, rounds int) (*MainAgent, *skill.Meta, []message.Message, string) {
		t.Helper()
		a, meta := newSkillSurfaceTestAgent(t, largeSkillBody())
		full := skillResultFor(t, meta)
		msgs := append([]message.Message{{Role: message.RoleUser, Content: "apply the workflow"}}, skillRoundMessages(rounds)...)
		msgs = appendSkillLoad(t, msgs, meta, "skill-1", 1, "", full)
		a.ctxMgr.RestoreMessages(msgs)
		return a, meta, msgs, full
	}

	t.Run("new user turn", func(t *testing.T) {
		a, _, msgs, full := fullFixture(t, 5)
		prepareSkillRequestSurface(a, msgs, uint64(a.contextReductionPolicy().StaleAgeTurns))
		if !a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("fixture body not present after preparation")
		}
		a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "start the next task"})
		if a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("body from the previous turn leaked into the new turn")
		}
		if a.HasSkillBodyInContext(skillDigest(t, full)) {
			t.Fatal("reload treated a previous-turn body as visible")
		}
	})

	t.Run("compaction checkpoint", func(t *testing.T) {
		a, _, msgs, _ := fullFixture(t, 5)
		prepareSkillRequestSurface(a, msgs, uint64(a.contextReductionPolicy().StaleAgeTurns))
		a.ctxMgr.Append(message.Message{Role: message.RoleUser, IsCompactionSummary: true, Content: "[Context Summary]"})
		if a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("body from before the checkpoint leaked past it")
		}
	})

	t.Run("reduction cache reset", func(t *testing.T) {
		a, _, msgs, _ := fullFixture(t, 1)
		prepareSkillRequestSurface(a, msgs, uint64(a.contextReductionPolicy().StaleAgeTurns)+2)
		if !a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("fixture body not present after preparation")
		}
		a.clearPreparedReductionCache()
		if !a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("clearing the surface hid a current-turn body requesttrim keeps complete")
		}
	})

	t.Run("model switch", func(t *testing.T) {
		a, _, msgs, _ := fullFixture(t, 1)
		prepareSkillRequestSurface(a, msgs, uint64(a.contextReductionPolicy().StaleAgeTurns)+2)
		if !a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("fixture body not present after preparation")
		}
		a.noteContextSurfaceIdentityChanged()
		if !a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("model switch hid a current-turn body requesttrim keeps complete")
		}
	})

	t.Run("history rewrite removes the body", func(t *testing.T) {
		a, _, msgs, _ := fullFixture(t, 1)
		prepareSkillRequestSurface(a, msgs, uint64(a.contextReductionPolicy().StaleAgeTurns)+2)
		if !a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("fixture body not present after preparation")
		}
		rewritten := append([]message.Message(nil), msgs...)
		for i := range rewritten {
			if rewritten[i].Role == message.RoleTool && rewritten[i].ToolCallID == "skill-1" {
				rewritten[i].Content = "[Older skill output summarized for this request]"
			}
		}
		a.ctxMgr.RestoreMessages(rewritten)
		if a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("rewritten history kept a body that no longer exists")
		}
	})
}

// SubAgent histories have no request-level reduction; the same turn and
// checkpoint boundaries still apply, and a large body never ages out.
func TestSubAgentSkillStateIgnoresRequestReduction(t *testing.T) {
	a, meta := newSkillSurfaceTestAgent(t, largeSkillBody())
	full := skillResultFor(t, meta)
	msgs := append([]message.Message{{Role: message.RoleUser, Content: "apply the workflow"}}, skillRoundMessages(5)...)
	msgs = appendSkillLoad(t, msgs, meta, "skill-1", 1, "", full)
	a.ctxMgr.RestoreMessages(msgs)
	a.ctxMgr.Append(message.Message{Role: message.RoleAssistant, RequestBatch: 100, Content: "working"})

	s := &SubAgent{ctxMgr: a.ctxMgr, loadedSkills: a.loadedSkills}
	if state := s.skillInvocationStates()[0]; !state.BodyPresent {
		t.Fatalf("worker body aged under request reduction: %+v", state)
	}
	s.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "start the next task"})
	if state := s.skillInvocationStates()[0]; state.BodyPresent {
		t.Fatalf("worker turn boundary lost: %+v", state)
	}
}
