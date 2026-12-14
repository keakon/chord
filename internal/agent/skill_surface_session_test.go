package agent

import (
	"strings"
	"testing"

	"github.com/keakon/chord/internal/message"
)

// lateSourceSkillSurface carries a prepared source-session request across a
// real restore boundary into a target session whose current turn loads the same
// call ID in full. A late write from the source request must not replace the
// target's prepared surface or reload judgment.
type lateSourceSkillSurface struct {
	agent      *MainAgent
	input      llmRequestInput
	prepared   []message.Message
	targetFull string
	digest     string
}

func newLateSourceSkillSurface(t *testing.T) *lateSourceSkillSurface {
	t.Helper()
	a, meta := newSkillSurfaceTestAgent(t, largeSkillBody())
	// Replace the helper's manually built turn through the real turn API so the
	// source and target turns get distinct non-zero IDs.
	a.newTurn("")
	full := skillResultFor(t, meta)
	staleAge := uint64(a.contextReductionPolicy().StaleAgeTurns)

	source := append([]message.Message{{Role: message.RoleUser, Content: "apply the workflow"}}, skillRoundMessages(5)...)
	source = appendSkillLoad(t, source, meta, "skill-1", 1, "", full)
	source = append(source,
		message.Message{Role: message.RoleAssistant, Content: "done"},
		message.Message{Role: message.RoleUser, Content: "start the next task"},
		message.Message{Role: message.RoleAssistant, RequestBatch: staleAge + 2, Content: "continue"},
	)
	a.ctxMgr.RestoreMessages(source)

	input := snapshotLLMRequest(a.ctxMgr)
	input.sessionEpoch = a.currentSessionEpoch()
	input.hasSessionEpoch = true
	prepared := a.prepareMessagesForLLMWithOptions(input.Messages, true, input.requestSource())
	summarized := preparedToolContent(prepared, "skill-1")
	if preparedBodyIsComplete(summarized) {
		t.Fatalf("source request body was not summarized: %q", summarized)
	}
	if !strings.Contains(summarized, "<name>"+meta.Name+"</name>") {
		t.Fatalf("source request summary lost its skill anchor: %q", summarized)
	}

	sourceTurnID := a.currentTurnID()
	a.newTurn("")
	a.clearReductionCache(true)
	a.beginSkillBodyHistoryTransition()
	target := []message.Message{{Role: message.RoleUser, Content: "apply the workflow in the target session"}}
	target = appendSkillLoad(t, target, meta, "skill-1", 1, "", full)
	a.ctxMgr.RestoreMessages(target)
	a.advanceSessionIdentity(t.TempDir())

	if input.sessionEpoch == a.currentSessionEpoch() {
		t.Fatal("late request did not carry the source session epoch")
	}
	if targetTurnID := a.currentTurnID(); targetTurnID == 0 || targetTurnID == sourceTurnID {
		t.Fatalf("target turn id = %d, source turn id = %d", targetTurnID, sourceTurnID)
	}
	if state := a.FocusedSkillInvocationStates()[0]; !state.BodyPresent {
		t.Fatalf("target skill body is not visible before the late write: %+v", state)
	}
	digest := skillDigest(t, full)
	if !a.HasSkillBodyInContext(digest) {
		t.Fatal("target reload judgment is not true before the late write")
	}

	return &lateSourceSkillSurface{
		agent:      a,
		input:      input,
		prepared:   prepared,
		targetFull: full,
		digest:     digest,
	}
}

func (c *lateSourceSkillSurface) assertTargetSkillUnchanged(t *testing.T) {
	t.Helper()
	// The session reset cleared the stored surface, and the late write must not
	// publish a replacement before the target's own request runs.
	c.agent.loopReductionMu.Lock()
	prefixLen := len(c.agent.lastPreparedLLMRequestPrefix)
	c.agent.loopReductionMu.Unlock()
	if prefixLen != 0 {
		t.Fatalf("late source write published %d prepared prefix messages, want none before the next request", prefixLen)
	}
	if got := preparedToolContent(c.agent.ctxMgr.Snapshot(), "skill-1"); got != c.targetFull {
		t.Fatalf("late source write changed the target history body: %q", got)
	}
	if state := c.agent.FocusedSkillInvocationStates()[0]; !state.BodyPresent {
		t.Fatalf("late source write hid the target skill body: %+v", state)
	}
	if !c.agent.HasSkillBodyInContext(c.digest) {
		t.Fatal("late source write changed the target reload judgment")
	}
}

// assertCurrentRequestStillPublishes pins the other half of the guard: only a
// stale source is rejected, so the target's own request must still publish its
// surface and keep rendering the complete body.
func (c *lateSourceSkillSurface) assertCurrentRequestStillPublishes(t *testing.T) {
	t.Helper()
	current := snapshotLLMRequest(c.agent.ctxMgr)
	current.sessionEpoch = c.agent.currentSessionEpoch()
	current.hasSessionEpoch = true
	prepared := c.agent.prepareMessagesForLLMWithOptions(current.Messages, true, current.requestSource())
	if got := preparedToolContent(prepared, "skill-1"); got != c.targetFull {
		t.Fatalf("current request lost the target skill body: %q", got)
	}
	if surface, _ := c.agent.preparedSkillSurfaceSnapshot(); !surface.present() {
		t.Fatal("current request published no prepared surface")
	}
	if state := c.agent.FocusedSkillInvocationStates()[0]; !state.BodyPresent {
		t.Fatalf("current request hid the target skill body: %+v", state)
	}
	if !c.agent.HasSkillBodyInContext(c.digest) {
		t.Fatal("current request lost the target reload judgment")
	}
}

// A request prepared in the source session can reach the surface update after
// the target session is live. The write carries the source identity, so the
// summarized call ID must not replace the target's complete body.
func TestLateSourceSessionPreparedSurfaceDoesNotReplaceTargetSkillState(t *testing.T) {
	t.Run("late prepared surface update", func(t *testing.T) {
		c := newLateSourceSkillSurface(t)
		c.agent.updatePreparedLLMRequestSurface(c.agent.currentTurnID(), c.prepared, c.input.requestSource())
		c.assertTargetSkillUnchanged(t)
		c.assertCurrentRequestStillPublishes(t)
	})

	t.Run("late prepare publish", func(t *testing.T) {
		c := newLateSourceSkillSurface(t)
		late := c.agent.prepareMessagesForLLMWithOptions(c.input.Messages, true, c.input.requestSource())
		lateContent := preparedToolContent(late, "skill-1")
		if lateContent == "" {
			t.Fatal("late source preparation lost the skill result")
		}
		if preparedBodyIsComplete(lateContent) {
			t.Fatalf("late source preparation was not summarized: %q", lateContent)
		}
		c.assertTargetSkillUnchanged(t)
		c.assertCurrentRequestStillPublishes(t)
	})
}
