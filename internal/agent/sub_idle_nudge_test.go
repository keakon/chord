package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/tools"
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
			if payload.TurnID == 0 || payload.TurnID != sub.currentTurn().ID {
				t.Fatalf("exhaustion turn id = %d, want %d", payload.TurnID, sub.currentTurn().ID)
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

// An exhaustion event that reaches the loop for a turn that is no longer the
// live one (or while a request is already in flight) must not park the worker or
// raise an owner alert: the old budget no longer describes live work.
func TestSubAgentStaleIdleNudgeExhaustionCannotParkNewTurn(t *testing.T) {
	t.Parallel()

	t.Run("stale turn", func(t *testing.T) {
		parent, sub := newMixedBatchTestSubAgent(t)
		if !sub.setState(SubAgentStateRunning, "working") {
			t.Fatal("failed to set runtime running")
		}
		payload := &SubAgentIdleNudgesExhaustedPayload{
			TaskID:     sub.taskID,
			InstanceID: sub.instanceID,
			Attempt:    sub.Attempt(),
			TurnID:     sub.currentTurn().ID + 1,
			Count:      maxSubAgentIdleNudges,
			Reason:     "stopped after the bounded idle prompts",
		}
		parent.handleSubAgentIdleNudgesExhaustedEvent(Event{SourceID: sub.instanceID, Payload: payload})

		if got := sub.State(); got != SubAgentStateRunning {
			t.Fatalf("sub.State() after a stale exhaustion = %q, want running", got)
		}
		rows, err := loadSubAgentMailboxMessages(parent.SessionDir())
		if err != nil {
			t.Fatalf("loadSubAgentMailboxMessages: %v", err)
		}
		if len(rows) != 0 {
			t.Fatalf("stale exhaustion raised owner-visible rows: %#v", rows)
		}
	})

	t.Run("request in flight", func(t *testing.T) {
		parent, sub := newMixedBatchTestSubAgent(t)
		if !sub.setState(SubAgentStateRunning, "working") {
			t.Fatal("failed to set runtime running")
		}
		sub.turn.SubAgentIdleNudgeCount = maxSubAgentIdleNudges
		sub.llmRequestInFlight.Store(true)
		payload := &SubAgentIdleNudgesExhaustedPayload{
			TaskID:     sub.taskID,
			InstanceID: sub.instanceID,
			Attempt:    sub.Attempt(),
			TurnID:     sub.currentTurn().ID,
			Count:      maxSubAgentIdleNudges,
			Reason:     "stopped after the bounded idle prompts",
		}
		parent.handleSubAgentIdleNudgesExhaustedEvent(Event{SourceID: sub.instanceID, Payload: payload})
		sub.llmRequestInFlight.Store(false)

		if got := sub.State(); got != SubAgentStateRunning {
			t.Fatalf("sub.State() with a request in flight = %q, want running", got)
		}
	})
}

// A terminal job result that has not been delivered yet is not idle work: the
// worker must wait for the durable handshake instead of spending an idle prompt
// (or exhausting the budget) while the result is already on its way.
func TestSubAgentIdleNudgeDefersToPendingJobResult(t *testing.T) {
	stopAllJobsForTest(t)
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task-pending-result")
	sub.turn = sub.newTurn()
	if !sub.setState(SubAgentStateRunning, "working") {
		t.Fatal("failed to set runtime running")
	}
	sender := &capturingJobEventSender{ch: make(chan *tools.JobFinishedPayload, 1)}
	ctx := tools.WithAgentID(context.Background(), sub.instanceID)
	ctx = tools.WithTaskID(ctx, sub.taskID)
	ctx = tools.WithTaskAttempt(ctx, sub.Attempt())
	ctx = tools.WithSessionDir(ctx, a.SessionDir())
	ctx = tools.WithEventSender(ctx, sender)
	jobID, err := tools.ExecuteJobForTest(ctx, "printf done", "quick job", nil)
	if err != nil {
		t.Fatalf("ExecuteJobForTest: %v", err)
	}
	select {
	case <-sender.ch:
	case <-time.After(5 * time.Second):
		t.Fatal("quick job did not report its completion")
	}
	state, ok := tools.JobStateByID(a.SessionDir(), jobID)
	if !ok || !state.NotificationPending {
		t.Fatalf("job state = %+v (known=%v), want the completion notification still queued", state, ok)
	}

	sub.handleLLMResponse(&llmResult{turnID: sub.turn.ID, resp: &message.Response{Content: "waiting for the background result"}})

	if got := sub.turn.SubAgentIdleNudgeCount; got != 0 {
		t.Fatalf("idle nudge count with a pending result = %d, want 0", got)
	}
	if got := sub.State(); got != SubAgentStateWaitingJob {
		t.Fatalf("sub.State() = %q, want %q", got, SubAgentStateWaitingJob)
	}
	rec := waitingJobRecordForTest(t, a, sub.taskID)
	if len(rec.PendingJobIDs) != 1 || rec.PendingJobIDs[0] != jobID {
		t.Fatalf("PendingJobIDs = %v, want [%s]", rec.PendingJobIDs, jobID)
	}
}
