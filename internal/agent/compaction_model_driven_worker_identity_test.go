package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
)

func TestCheckpointWorkerUsesCapturedRequestIdentity(t *testing.T) {
	t.Parallel()
	agent := newTestMainAgent(t, t.TempDir())
	agent.newTurn("")
	request := &modelDrivenCheckpointRequest{ToolCallID: "captured-request"}
	agent.modelDrivenProposal.requestID = "different-live-request"
	snapshot := []message.Message{
		{Role: message.RoleUser, Content: "task"},
		{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: request.ToolCallID, Name: tools.NameCompactContext}}},
		{Role: message.RoleTool, ToolCallID: request.ToolCallID, ToolStatus: string(message.ToolStatusSuccess), Content: requestAcceptedToolResult},
	}
	agent.ctxMgr.RestoreMessages(snapshot)
	bundle := agent.captureModelDrivenBarrierSnapshot(agent.ctxMgr.Snapshot())
	agent.startModelDrivenCompactionAsync(bundle, 1, compactionTarget{sessionEpoch: agent.sessionEpoch}, continuationPlan{}, request)
	defer agent.compactionWg.Wait()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case event := <-agent.eventCh:
			if event.Type != EventCompactionReady {
				continue
			}
			draft := event.Payload.(*compactionDraft)
			if draft.ModelDrivenRequestID != request.ToolCallID {
				t.Fatalf("request identity = %q", draft.ModelDrivenRequestID)
			}
			return
		case <-timer.C:
			t.Fatal("checkpoint worker did not finish")
		}
	}
}

func TestModelDrivenDraftFailsWithoutSafeBoundary(t *testing.T) {
	t.Parallel()
	agent := newTestMainAgent(t, t.TempDir())
	request := &modelDrivenCheckpointRequest{ToolCallID: "cc-no-boundary"}
	bundle := agent.captureModelDrivenBarrierSnapshot(nil)
	draft, err := agent.produceModelDrivenDraftAsync(t.Context(), bundle, 1, compactionTarget{}, 0, request)
	if err == nil || !strings.Contains(err.Error(), "no safe compaction boundary") {
		t.Fatalf("draft = %+v err = %v, want a boundary failure instead of an empty checkpoint", draft, err)
	}
}
