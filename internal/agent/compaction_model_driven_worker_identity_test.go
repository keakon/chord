package agent

import (
	"testing"
	"time"
)

func TestCheckpointWorkerUsesCapturedRequestIdentity(t *testing.T) {
	t.Parallel()
	agent := newTestMainAgent(t, t.TempDir())
	agent.newTurn("")
	request := &modelDrivenCheckpointRequest{ToolCallID: "captured-request"}
	agent.modelDrivenProposal.requestID = "different-live-request"
	bundle := agent.captureModelDrivenBarrierSnapshot(nil)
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
