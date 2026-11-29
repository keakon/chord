package agent

import "testing"

func TestSubAgentDisplayEmptySummaryAndStaleAttempt(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task")
	attempt := a.taskRecordByTaskID(sub.taskID).Attempt
	for _, tc := range []struct {
		attempt uint64
		want    bool
	}{{attempt + 1, false}, {attempt, true}} {
		a.handleSubAgentStateChangedEvent(Event{SourceID: sub.instanceID, Payload: &SubAgentStateChangedPayload{InstanceID: sub.instanceID, TaskID: sub.taskID, Attempt: tc.attempt, State: SubAgentStateWaitingMain}})
		found := false
		for len(a.outputCh) > 0 {
			if _, ok := (<-a.outputCh).(SubAgentDisplayChangedEvent); ok {
				found = true
			}
		}
		if found != tc.want {
			t.Fatalf("attempt=%d invalidation=%v", tc.attempt, found)
		}
	}
}
