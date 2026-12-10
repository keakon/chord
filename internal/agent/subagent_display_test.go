package agent

import (
	"testing"

	"github.com/keakon/chord/internal/config"
)

func TestParkedSubAgentInfoRetainsConfiguredColor(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.SetAgentConfigs(map[string]*config.AgentConfig{
		"coder":    {Name: "coder", Mode: config.AgentModeSubAgent, Color: "81"},
		"reviewer": {Name: "reviewer", Mode: config.AgentModeSubAgent, Color: "70"},
	})
	a.setTaskRecords(map[string]*DurableTaskRecord{
		"task-coder": {
			TaskID:           "task-coder",
			AgentDefName:     "coder",
			LatestInstanceID: "coder-1",
			State:            string(SubAgentStateCompleted),
			RuntimeParked:    true,
		},
		"task-reviewer": {
			TaskID:           "task-reviewer",
			AgentDefName:     "reviewer",
			LatestInstanceID: "reviewer-1",
			State:            string(SubAgentStateCompleted),
			RuntimeParked:    true,
		},
	})

	colors := make(map[string]string)
	for _, info := range a.GetSubAgents() {
		colors[info.AgentDefName] = info.Color
	}
	for role, want := range map[string]string{"coder": "81", "reviewer": "70"} {
		if got := colors[role]; got != want {
			t.Errorf("parked %s color = %q, want %q", role, got, want)
		}
	}
}

func TestSubAgentDisplayEmptySummaryAndStaleAttempt(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	sub := newControllableTestSubAgent(t, a, "task")
	attempt := a.taskRecordByTaskID(sub.taskID).Attempt
	for _, tc := range []struct {
		attempt uint64
		want    bool
	}{{attempt + 1, false}, {attempt, true}} {
		a.handleSubAgentStateChangedEvent(Event{SourceID: sub.instanceID, Payload: &SubAgentStateChangedPayload{InstanceID: sub.instanceID, TaskID: sub.taskID, Attempt: tc.attempt, State: SubAgentStateWaitingOwner}})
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
