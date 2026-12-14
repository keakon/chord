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
	a.updatePreparedLLMRequestSurface(a.currentTurnID(), prepared)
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
// actually left in the request, not a threshold prediction: the age gate alone
// is not enough when the byte or tool-count gate keeps the body complete, and
// crossing all gates must flip the state to stale.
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

	t.Run("crossing size and result-count gates summarizes and clears BodyPresent", func(t *testing.T) {
		msgs := append([]message.Message{{Role: message.RoleUser, Content: "apply the workflow"}}, skillRoundMessages(5)...)
		msgs = appendSkillLoad(t, msgs, meta, "skill-1", 1, "", full)
		a.ctxMgr.RestoreMessages(msgs)

		prepared := prepareSkillRequestSurface(a, msgs, staleAge+1)
		summarized := preparedToolContent(prepared, "skill-1")
		if preparedBodyIsComplete(summarized) {
			t.Fatalf("requesttrim kept the full body past every gate: %q", summarized)
		}
		for _, anchor := range []string{"<name>" + meta.Name + "</name>", "<root>" + meta.RootDir + "</root>"} {
			if !strings.Contains(summarized, anchor) {
				t.Fatalf("skill summary lost anchor %q: %q", anchor, summarized)
			}
		}
		if a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("sidebar still reports the summarized body as present")
		}
		if a.HasSkillBodyInContext(digest) {
			t.Fatal("reload must not short-circuit once the prepared request carries the summary")
		}
	})
}

// Only the latest successful load of a skill decides its state. An older body
// that reduction collapsed, or that remains complete because it is small, must
// not keep a newer summarized body green.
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

	t.Run("latest summarized body wins over an older complete body", func(t *testing.T) {
		a, meta := newSkillSurfaceTestAgent(t, body)
		staleAge := uint64(a.contextReductionPolicy().StaleAgeTurns)
		small := writeTempSkill(t, t.TempDir(), "surface-skill", "Review the diff.", false)
		smallResult := skillResultForArgs(t, small, "first")
		latestResult := skillResultForArgs(t, meta, "second")
		msgs := append([]message.Message{{Role: message.RoleUser, Content: "apply the workflow"}}, skillRoundMessages(4)...)
		msgs = appendSkillLoad(t, msgs, small, "skill-1", 1, "first", smallResult)
		msgs = appendSkillLoad(t, msgs, meta, "skill-2", 2, "second", latestResult)
		a.ctxMgr.RestoreMessages(msgs)

		prepared := prepareSkillRequestSurface(a, msgs, staleAge+2)
		if older := preparedToolContent(prepared, "skill-1"); !preparedBodyIsComplete(older) {
			t.Fatalf("the small older body should survive the stale byte gate: %q", older)
		}
		latest := preparedToolContent(prepared, "skill-2")
		if preparedBodyIsComplete(latest) {
			t.Fatalf("the latest large body should be summarized: %q", latest)
		}
		if a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("an older complete body kept the newer summarized load present")
		}
		if a.HasSkillBodyInContext(skillDigest(t, latestResult)) || a.HasSkillBodyInContext(skillDigest(t, smallResult)) {
			t.Fatal("reload matched a superseded or summarized body")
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
	a.updatePreparedLLMRequestSurface(a.currentTurnID(), reduced)
	if a.FocusedSkillInvocationStates()[0].BodyPresent {
		t.Fatal("cached state survived a prepared-surface update")
	}
}

// A body from a previous turn, a checkpointed head, or a retired surface must
// not carry into the later context the sidebar renders.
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
		// The tool-count gate keeps the body complete even past the stale age,
		// so only the exact prepared surface can report it.
		prepareSkillRequestSurface(a, msgs, uint64(a.contextReductionPolicy().StaleAgeTurns)+2)
		if !a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("fixture body not present after preparation")
		}
		a.clearPreparedReductionCache()
		if a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("cleared prepared surface still reported its body")
		}
	})

	t.Run("model switch", func(t *testing.T) {
		a, _, msgs, _ := fullFixture(t, 1)
		prepareSkillRequestSurface(a, msgs, uint64(a.contextReductionPolicy().StaleAgeTurns)+2)
		if !a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("fixture body not present after preparation")
		}
		a.noteContextSurfaceIdentityChanged()
		if a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("model switch kept the previous surface's body")
		}
	})

	t.Run("history rewrite", func(t *testing.T) {
		a, _, msgs, _ := fullFixture(t, 1)
		prepareSkillRequestSurface(a, msgs, uint64(a.contextReductionPolicy().StaleAgeTurns)+2)
		if !a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("fixture body not present after preparation")
		}
		a.ctxMgr.RestoreMessages(append([]message.Message(nil), msgs...))
		if a.FocusedSkillInvocationStates()[0].BodyPresent {
			t.Fatal("rewritten history kept a body attributed to the retired surface")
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
