package agent

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
)

func newIdleNudgeTestProvider(t *testing.T, sub *SubAgent, rounds int) *blockingStreamProvider {
	t.Helper()
	providerCfg := llm.NewProviderConfig("test", config.ProviderConfig{
		Type: config.ProviderTypeChatCompletions,
		Models: map[string]config.ModelConfig{
			"model": {Limit: config.ModelLimit{Context: 8192, Output: 1024}},
		},
	}, []string{"key"})
	calls := make([]scriptedStreamCall, rounds)
	for i := range calls {
		calls[i] = scriptedStreamCall{resp: &message.Response{Content: "still working"}}
	}
	provider := &blockingStreamProvider{calls: calls}
	sub.llmClient = llm.NewClient(providerCfg, provider, "model", 1024, "sys")
	return provider
}

func TestSubAgentIdleNudgeBudgetExhaustsAsOwnerRiskEvent(t *testing.T) {
	t.Parallel()
	parent, sub := newMixedBatchTestSubAgent(t)
	provider := newIdleNudgeTestProvider(t, sub, maxSubAgentIdleNudges)

	for round := 1; round <= maxSubAgentIdleNudges; round++ {
		sub.handleLLMResponse(&llmResult{turnID: 1, resp: &message.Response{Content: "plain text without a coordination tool"}})
		waitForSubAgentLLMResult(t, sub, time.Second)
		if got := sub.turn.SubAgentIdleNudgeCount; got != round {
			t.Fatalf("idle nudge count after round %d = %d, want %d", round, got, round)
		}
		seen, _ := provider.snapshot()
		if len(seen) != round {
			t.Fatalf("provider request count after round %d = %d, want %d", round, len(seen), round)
		}
		last := seen[round-1][len(seen[round-1])-1]
		wantPrompt := fmt.Sprintf("idle prompt %d of %d", round, maxSubAgentIdleNudges)
		if last.Role != "user" || !strings.Contains(last.Content, wantPrompt) {
			t.Fatalf("request %d last message = %#v, want %q", round, last, wantPrompt)
		}
	}

	// The next text-only stop spends no further request and reports exhaustion
	// instead of failing the task.
	sub.handleLLMResponse(&llmResult{turnID: 1, resp: &message.Response{Content: "still no coordination tool"}})
	if seen, _ := provider.snapshot(); len(seen) != maxSubAgentIdleNudges {
		t.Fatalf("provider request count after exhaustion = %d, want %d", len(seen), maxSubAgentIdleNudges)
	}
	if got := sub.turn.SubAgentIdleNudgeCount; got != maxSubAgentIdleNudges {
		t.Fatalf("idle nudge count after exhaustion = %d, want %d", got, maxSubAgentIdleNudges)
	}

	deadline := time.After(time.Second)
	for {
		select {
		case evt := <-parent.eventCh:
			if evt.Type != EventSubAgentIdleNudgesExhausted {
				continue
			}
			payload, ok := evt.Payload.(*SubAgentIdleNudgesExhaustedPayload)
			if !ok || payload == nil {
				t.Fatalf("exhaustion payload = %#v", evt.Payload)
			}
			if payload.TaskID != sub.taskID || payload.Attempt != sub.Attempt() || payload.InstanceID != sub.instanceID {
				t.Fatalf("exhaustion payload = %#v, want task %q attempt %d instance %q", payload, sub.taskID, sub.Attempt(), sub.instanceID)
			}
			if payload.Count != maxSubAgentIdleNudges {
				t.Fatalf("exhaustion count = %d, want %d", payload.Count, maxSubAgentIdleNudges)
			}
			return
		case <-deadline:
			t.Fatal("timed out waiting for EventSubAgentIdleNudgesExhausted")
		}
	}
}

func TestSubAgentIdleNudgeBudgetResetsOnUserMessage(t *testing.T) {
	t.Parallel()
	_, sub := newMixedBatchTestSubAgent(t)
	sub.turn.SubAgentIdleNudgeCount = maxSubAgentIdleNudges - 1

	sub.appendPendingUserMessage(pendingUserMessage{Content: "new instructions from the owner", FromUser: true})

	if got := sub.turn.SubAgentIdleNudgeCount; got != 0 {
		t.Fatalf("idle nudge count after owner message = %d, want 0", got)
	}
}

func TestSubAgentIdleNudgeSkipsActiveJob(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-idle-job")
	sub.turn = sub.newTurn()
	sub.setState(SubAgentStateRunning, "working")
	jobID := startTaskJobForTest(t, sub, "sleep 60")

	sub.handleLLMResponse(&llmResult{turnID: 1, resp: &message.Response{Content: "waiting for the background job"}})

	if got := sub.turn.SubAgentIdleNudgeCount; got != 0 {
		t.Fatalf("idle nudge count with an active job = %d, want 0", got)
	}
	if got := sub.State(); got != SubAgentStateWaitingJob {
		t.Fatalf("sub.State() = %q, want %q", got, SubAgentStateWaitingJob)
	}
	rec := waitingJobRecordForTest(t, a, sub.taskID)
	if len(rec.PendingJobIDs) != 1 || rec.PendingJobIDs[0] != jobID {
		t.Fatalf("PendingJobIDs = %v, want [%s]", rec.PendingJobIDs, jobID)
	}
}
