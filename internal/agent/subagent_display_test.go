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

func TestHasRunningSubAgentMatchesGetSubAgents(t *testing.T) {
	parked := func(taskID string, state SubAgentState) *DurableTaskRecord {
		return &DurableTaskRecord{
			TaskID:           taskID,
			AgentDefName:     "coder",
			LatestInstanceID: taskID + "-1",
			State:            string(state),
			RuntimeParked:    true,
		}
	}
	live := func(a *MainAgent, instanceID, taskID string, state SubAgentState) {
		sub := &SubAgent{instanceID: instanceID, taskID: taskID, parent: a, cancel: func() {}}
		sub.restoreState(state, "")
		a.subs.subAgents[instanceID] = sub
	}
	tests := []struct {
		name  string
		setup func(*MainAgent)
		want  bool
	}{
		{name: "no subagents", setup: func(*MainAgent) {}},
		{name: "parked completed", setup: func(a *MainAgent) {
			a.setTaskRecords(map[string]*DurableTaskRecord{"task-1": parked("task-1", SubAgentStateCompleted)})
		}},
		{name: "parked running", want: true, setup: func(a *MainAgent) {
			a.setTaskRecords(map[string]*DurableTaskRecord{"task-1": parked("task-1", SubAgentStateRunning)})
		}},
		{name: "running record that is not parked", setup: func(a *MainAgent) {
			rec := parked("task-1", SubAgentStateRunning)
			rec.RuntimeParked = false
			a.setTaskRecords(map[string]*DurableTaskRecord{"task-1": rec})
		}},
		{name: "live runtime shadows running parked record", setup: func(a *MainAgent) {
			a.setTaskRecords(map[string]*DurableTaskRecord{"task-1": parked("task-1", SubAgentStateRunning)})
			live(a, "worker-1", "task-1", SubAgentStateCompleted)
		}},
		{name: "live running runtime", want: true, setup: func(a *MainAgent) {
			live(a, "worker-1", "task-1", SubAgentStateRunning)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newTestMainAgent(t, t.TempDir())
			tt.setup(a)
			listed := false
			for _, info := range a.GetSubAgents() {
				if info.State == string(SubAgentStateRunning) {
					listed = true
				}
			}
			if listed != tt.want {
				t.Fatalf("GetSubAgents running = %v, want %v", listed, tt.want)
			}
			if got := a.HasRunningSubAgent(); got != tt.want {
				t.Fatalf("HasRunningSubAgent() = %v, want %v", got, tt.want)
			}
		})
	}
}
