package agent

import (
	"io"
	"testing"

	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
)

func TestResponsesSteerOutcomeUnknownPreservesPartialWithoutResuming(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.newTurn("")
	turnID := a.turn.ID
	a.turn.appendPartialText("known partial output")

	err := &llm.ResponsesSteerOutcomeUnknownError{Cause: io.EOF}
	if !llm.IsPreservableStreamInterruption(err) {
		t.Fatal("unknown steer EOF should exercise the preserved-interruption path")
	}
	a.handleAgentError(Event{
		Type:    EventAgentError,
		TurnID:  turnID,
		Payload: err,
	})

	if a.turn != nil || a.mainLLMRequestInFlight.Load() {
		t.Fatal("unknown steer outcome restarted the main LLM request")
	}
	messages := a.ctxMgr.Snapshot()
	for _, msg := range messages {
		if msg.Role == message.RoleAssistant && msg.Content == "known partial output" && msg.StopReason == "interrupted" {
			return
		}
	}
	t.Fatalf("partial assistant output was not preserved: %+v", messages)
}
