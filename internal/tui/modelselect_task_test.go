package tui

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/tui/terminaltext"
)

type taskLocalPoolState struct {
	selected string
	names    []string
}

type taskLocalPoolTestBackend struct {
	*sessionControlAgent
	focusedTaskID string
	pools         map[string]taskLocalPoolState
	setCalls      [][2]string
	mainSetCalls  []string
	setErr        error
}

func (b *taskLocalPoolTestBackend) FocusedTaskID() string { return b.focusedTaskID }

func (b *taskLocalPoolTestBackend) TaskModelPool(taskID string) (string, []string) {
	state := b.pools[taskID]
	return state.selected, append([]string(nil), state.names...)
}

func (b *taskLocalPoolTestBackend) SetSubAgentTaskModelPool(taskID, pool string) error {
	b.setCalls = append(b.setCalls, [2]string{taskID, pool})
	if b.setErr != nil {
		return b.setErr
	}
	state := b.pools[taskID]
	state.selected = pool
	b.pools[taskID] = state
	return nil
}

func (b *taskLocalPoolTestBackend) SetCurrentModelPool(pool string) error {
	b.mainSetCalls = append(b.mainSetCalls, pool)
	return nil
}

func newTaskLocalPoolTestBackend() *taskLocalPoolTestBackend {
	return &taskLocalPoolTestBackend{
		sessionControlAgent: &sessionControlAgent{
			mainModelPool:      "main-base",
			mainModelPoolNames: []string{"main-base", "main-fast"},
			subAgents: []agent.SubAgentInfo{
				{InstanceID: "runtime-a", TaskID: "task-a", AgentDefName: "reviewer"},
				{InstanceID: "runtime-b", TaskID: "task-b", AgentDefName: "reviewer"},
			},
		},
		focusedTaskID: "task-a",
		pools: map[string]taskLocalPoolState{
			"task-a": {selected: "base", names: []string{"base", "fast"}},
			"task-b": {selected: "other", names: []string{"other", "fast"}},
		},
	}
}

func TestModelSelectPinsTaskTargetAcrossFocusChange(t *testing.T) {
	backend := newTaskLocalPoolTestBackend()
	backend.focused = "runtime-a"
	m := NewModelWithSize(backend, 120, 24)
	t.Cleanup(func() { _ = m.Close() })

	m.openModelSelect()
	if m.modelSelect.target.Kind != agent.ModelPoolSelectorTargetSubAgentTask || m.modelSelect.target.TaskID != "task-a" {
		t.Fatalf("selector target = %#v, want task-a", m.modelSelect.target)
	}
	if !reflect.DeepEqual(m.modelSelect.poolNames, []string{"base", "fast"}) || m.modelSelect.poolCursor != 0 {
		t.Fatalf("task-a selector pools/current = %v/%d", m.modelSelect.poolNames, m.modelSelect.poolCursor)
	}

	backend.focusedTaskID = "task-b"
	backend.focused = "runtime-b"
	m.focusedAgentID = "runtime-b"
	if got := terminaltext.StripANSI(m.renderModelSelectDialog()); !strings.Contains(got, "Task task-a Model Pool") {
		t.Fatalf("selector title after focus changed = %q, want captured task-a", got)
	}
	if cmd := m.handleModelSelectKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyDown})); cmd != nil {
		t.Fatalf("moving the task selector cursor returned command %#v", cmd)
	}
	result, ok := findModelSwitchResult(runCmdTree(m.handleModelSelectKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))))
	if !ok {
		t.Fatal("task selection returned no model switch result")
	}
	if result.key != "task:task-a" {
		t.Fatalf("switch result key = %q, want task:task-a", result.key)
	}
	if !reflect.DeepEqual(backend.setCalls, [][2]string{{"task-a", "fast"}}) {
		t.Fatalf("task switch calls = %v, want only task-a/fast", backend.setCalls)
	}
	if got, _ := backend.TaskModelPool("task-b"); got != "other" {
		t.Fatalf("same-role task-b pool = %q, want unchanged other", got)
	}
}

func TestModelSelectOpenedOnMainDoesNotFollowFocusToTask(t *testing.T) {
	backend := newTaskLocalPoolTestBackend()
	backend.focused = ""
	backend.focusedTaskID = ""
	m := NewModelWithSize(backend, 120, 24)
	t.Cleanup(func() { _ = m.Close() })

	m.openModelSelect()
	if m.modelSelect.target.Kind != agent.ModelPoolSelectorTargetMainRole {
		t.Fatalf("selector target = %#v, want main role", m.modelSelect.target)
	}

	backend.focused = "runtime-a"
	backend.focusedTaskID = "task-a"
	m.focusedAgentID = "runtime-a"
	if cmd := m.handleModelSelectKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyDown})); cmd != nil {
		t.Fatalf("moving the main selector cursor returned command %#v", cmd)
	}
	_ = m.handleModelSelectKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))

	if len(backend.mainSetCalls) != 0 {
		t.Fatalf("main pool switch followed focus change: %v", backend.mainSetCalls)
	}
	if len(backend.setCalls) != 0 {
		t.Fatalf("main selector changed focused task pool: %v", backend.setCalls)
	}
}

func TestSessionSwitchClearsTaskPoolPendingAndSlashTargets(t *testing.T) {
	backend := newTaskLocalPoolTestBackend()
	backend.focused = "runtime-a"
	m := NewModelWithSize(backend, 120, 24)
	t.Cleanup(func() { _ = m.Close() })

	_ = m.switchModelPoolNow(agent.ModelPoolSelectorTarget{
		Kind:   agent.ModelPoolSelectorTargetSubAgentTask,
		TaskID: "task-a",
	}, "fast")
	m.rememberModelPoolTargetForSlash("/models")
	if len(m.pendingPoolSwitches) != 1 || len(m.pendingModelSelectTargets) != 1 {
		t.Fatalf("session-switch setup pending = %v/%v", m.pendingPoolSwitches, m.pendingModelSelectTargets)
	}

	_ = m.handleAgentEvent(agentEventMsg{event: agent.SessionSwitchStartedEvent{
		Kind:      "resume",
		SessionID: "session-2",
	}})
	if len(m.pendingPoolSwitches) != 0 {
		t.Fatalf("task pool pending survived session switch: %v", m.pendingPoolSwitches)
	}
	if len(m.pendingModelSelectTargets) != 0 {
		t.Fatalf("stale /models target survived session switch: %v", m.pendingModelSelectTargets)
	}
}

func TestModelSelectUsesFocusedParkedTaskPool(t *testing.T) {
	backend := newTaskLocalPoolTestBackend()
	backend.focusedTaskID = "task-parked"
	backend.pools["task-parked"] = taskLocalPoolState{selected: "parked-fast", names: []string{"parked-base", "parked-fast"}}
	m := NewModelWithSize(backend, 120, 24)
	t.Cleanup(func() { _ = m.Close() })

	m.openModelSelect()
	if m.modelSelect.target.Kind != agent.ModelPoolSelectorTargetSubAgentTask || m.modelSelect.target.TaskID != "task-parked" {
		t.Fatalf("parked selector target = %#v, want task-parked", m.modelSelect.target)
	}
	if !reflect.DeepEqual(m.modelSelect.poolNames, []string{"parked-base", "parked-fast"}) || m.modelSelect.poolCursor != 1 {
		t.Fatalf("parked task selector pools/current = %v/%d", m.modelSelect.poolNames, m.modelSelect.poolCursor)
	}
}

func TestModelPoolSlashUsesTaskSnapshotAtSubmission(t *testing.T) {
	backend := newTaskLocalPoolTestBackend()
	backend.focused = "runtime-a"
	m := NewModelWithSize(backend, 120, 24)
	t.Cleanup(func() { _ = m.Close() })
	m.mode = ModeInsert
	m.input.SetValue("/models")

	m.handleInsertKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter}))
	if len(m.pendingModelSelectTargets) != 1 {
		t.Fatalf("pending slash targets = %v, want one captured target", m.pendingModelSelectTargets)
	}
	backend.focusedTaskID = "task-b"
	backend.focused = "runtime-b"
	m.focusedAgentID = "runtime-b"

	_ = m.handleAgentEvent(agentEventMsg{event: agent.ModelSelectEvent{
		Target: agent.ModelPoolSelectorTarget{Kind: agent.ModelPoolSelectorTargetCurrentView},
	}})
	if m.modelSelect.target.Kind != agent.ModelPoolSelectorTargetSubAgentTask || m.modelSelect.target.TaskID != "task-a" {
		t.Fatalf("slash selector target = %#v, want captured task-a", m.modelSelect.target)
	}
	if len(m.pendingModelSelectTargets) != 0 {
		t.Fatalf("pending slash targets after event = %v, want empty", m.pendingModelSelectTargets)
	}
}

func TestPendingPoolSwitchesAreKeyedByTaskAndMainIdle(t *testing.T) {
	backend := newTaskLocalPoolTestBackend()
	// SetCurrentModelPool is routed by the agent's current focus. This test
	// explicitly targets the main role, so keep the backend focused on main;
	// task-local switches below carry their own durable TaskID.
	backend.focused = ""
	backend.focusedTaskID = ""
	m := NewModelWithSize(backend, 120, 24)
	t.Cleanup(func() { _ = m.Close() })
	m.activities["main"] = agent.AgentActivityEvent{AgentID: "main", Type: agent.ActivityStreaming}

	mainTarget := agent.ModelPoolSelectorTarget{Kind: agent.ModelPoolSelectorTargetMainRole}
	taskA := agent.ModelPoolSelectorTarget{Kind: agent.ModelPoolSelectorTargetSubAgentTask, TaskID: "task-a"}
	taskB := agent.ModelPoolSelectorTarget{Kind: agent.ModelPoolSelectorTargetSubAgentTask, TaskID: "task-b"}
	_ = m.switchModelPoolNow(mainTarget, "main-fast")
	backend.focused = "runtime-a"
	backend.focusedTaskID = "task-a"
	m.focusedAgentID = "runtime-a"
	_ = m.switchModelPoolNow(taskA, "fast")
	_ = m.switchModelPoolNow(taskB, "fast")
	if len(m.pendingPoolSwitches) != 3 {
		t.Fatalf("pending pool switches = %v, want main and two task targets", m.pendingPoolSwitches)
	}

	_ = m.handleAgentEvent(agentEventMsg{event: agent.IdleEvent{}})
	if _, ok := m.pendingPoolSwitches[mainPoolSwitchKey]; ok {
		t.Fatal("main Idle did not clear main pending")
	}
	if _, ok := m.pendingPoolSwitches["task:task-a"]; !ok {
		t.Fatal("main Idle cleared task-a pending")
	}
	if _, ok := m.pendingPoolSwitches["task:task-b"]; !ok {
		t.Fatal("main Idle cleared task-b pending")
	}
	state := backend.pools["task-a"]
	state.selected = "fast"
	backend.pools["task-a"] = state
	_ = m.handleAgentEvent(agentEventMsg{event: agent.AgentActivityEvent{AgentID: "runtime-a", Type: agent.ActivityIdle}})
	if _, ok := m.pendingPoolSwitches["task:task-a"]; !ok {
		t.Fatal("task ActivityIdle cleared a switch not yet applied")
	}

	m.cachedMainKey = "stale"
	_ = m.handleAgentEvent(agentEventMsg{event: agent.ModelPoolSelectionChangedEvent{
		AgentID: "runtime-a", TaskID: "task-a", SelectedPool: "fast", RunningPool: "base", Pending: true,
	}})
	if got := m.pendingPoolSwitches["task:task-a"]; got.from != "base" || got.to != "fast" {
		t.Fatalf("post-commit selection event pending = %#v, want base -> fast", got)
	}
	if _, ok := m.pendingPoolSwitches["task:task-b"]; !ok {
		t.Fatal("task-a selection event changed task-b pending")
	}
	if m.cachedMainKey != "" {
		t.Fatal("task-a selection event did not refresh draw caches")
	}
	_ = m.handleAgentEvent(agentEventMsg{event: agent.ModelPoolSelectionChangedEvent{
		AgentID: "runtime-a", TaskID: "task-a", SelectedPool: "fast", RunningPool: "fast",
	}})
	if _, ok := m.pendingPoolSwitches["task:task-a"]; ok {
		t.Fatal("task-a selection confirmation did not clear its pending state")
	}
	if _, ok := m.pendingPoolSwitches["task:task-b"]; !ok {
		t.Fatal("task-a selection confirmation cleared task-b pending")
	}

}

func TestRunningModelChangedDoesNotConfirmTaskSelection(t *testing.T) {
	backend := newTaskLocalPoolTestBackend()
	backend.focused = "runtime-a"
	m := NewModelWithSize(backend, 120, 24)
	t.Cleanup(func() { _ = m.Close() })
	taskA := agent.ModelPoolSelectorTarget{Kind: agent.ModelPoolSelectorTargetSubAgentTask, TaskID: "task-a"}
	taskB := agent.ModelPoolSelectorTarget{Kind: agent.ModelPoolSelectorTargetSubAgentTask, TaskID: "task-b"}
	_ = m.switchModelPoolNow(taskA, "fast")
	_ = m.switchModelPoolNow(taskB, "fast")

	state := backend.pools["task-a"]
	state.selected = "fast"
	backend.pools["task-a"] = state
	_ = m.handleAgentEvent(agentEventMsg{event: agent.ModelPoolSelectionChangedEvent{
		AgentID: "runtime-a", TaskID: "task-a", SelectedPool: "fast", RunningPool: "base", Pending: true,
	}})
	_ = m.handleAgentEvent(agentEventMsg{event: agent.RunningModelChangedEvent{
		AgentID: "runtime-a", ProviderModelRef: "sample/fast", RunningModelRef: "sample/fast",
	}})
	if _, ok := m.pendingPoolSwitches["task:task-a"]; !ok {
		t.Fatal("ordinary RunningModelChanged falsely cleared task-a pending")
	}
	if _, ok := m.pendingPoolSwitches["task:task-b"]; !ok {
		t.Fatal("task-a RunningModelChanged cleared task-b pending")
	}
	_ = m.handleAgentEvent(agentEventMsg{event: agent.ModelPoolSelectionChangedEvent{
		AgentID: "runtime-a", TaskID: "task-a", SelectedPool: "fast", RunningPool: "fast",
	}})
	if _, ok := m.pendingPoolSwitches["task:task-a"]; ok {
		t.Fatal("post-commit task selection event did not clear task-a pending")
	}
	if _, ok := m.pendingPoolSwitches["task:task-b"]; !ok {
		t.Fatal("task-a selection event cleared task-b pending")
	}
}

func TestModelSwitchResultsRespectGenerationAndRefreshOnFailure(t *testing.T) {
	backend := newTaskLocalPoolTestBackend()
	m := NewModelWithSize(backend, 120, 24)
	t.Cleanup(func() { _ = m.Close() })
	target := agent.ModelPoolSelectorTarget{Kind: agent.ModelPoolSelectorTargetSubAgentTask, TaskID: "task-a"}

	first := m.switchModelPoolNow(target, "fast")()
	firstResult, ok := first.(modelSwitchResultMsg)
	if !ok {
		t.Fatalf("first command result = %T, want modelSwitchResultMsg", first)
	}
	if _, ok := m.pendingPoolSwitches["task:task-a"]; !ok {
		t.Fatal("successful task selection cleared pending before application confirmation")
	}
	backend.setErr = errors.New("task pool update failed")
	second := m.switchModelPoolNow(target, "base")()
	secondResult, ok := second.(modelSwitchResultMsg)
	if !ok {
		t.Fatalf("second command result = %T, want modelSwitchResultMsg", second)
	}
	if secondResult.generation == firstResult.generation {
		t.Fatalf("switch generations = %d/%d, want distinct generations", firstResult.generation, secondResult.generation)
	}

	m.cachedMainKey = "stale"
	_ = m.handleModelSwitchResult(firstResult)
	if got := m.pendingPoolSwitches["task:task-a"].generation; got != secondResult.generation {
		t.Fatalf("stale result cleared newer pending generation: got %d, want %d", got, secondResult.generation)
	}
	if m.cachedMainKey != "" {
		t.Fatal("stale async result did not invalidate draw caches")
	}

	m.cachedMainKey = "stale"
	_ = m.handleModelSwitchResult(secondResult)
	if _, ok := m.pendingPoolSwitches["task:task-a"]; ok {
		t.Fatal("failed current result did not clear its own pending state")
	}
	if m.cachedMainKey != "" {
		t.Fatal("failed async result did not invalidate draw caches")
	}
	if !errors.Is(secondResult.err, backend.setErr) {
		t.Fatalf("failed result error = %v, want %v", secondResult.err, backend.setErr)
	}
}
