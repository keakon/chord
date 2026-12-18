package agent

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/tools"
)

func newTaskModelPoolTestRuntime(t *testing.T) (*MainAgent, *config.AgentConfig) {
	t.Helper()
	a := newTestMainAgent(t, t.TempDir())
	cfg := &config.AgentConfig{
		Name: "worker",
		Mode: config.AgentModeSubAgent,
		Models: map[string][]string{
			"base": {"alpha/shared", "alpha/base-only"},
			"fast": {"alpha/shared", "alpha/fast-only"},
		},
	}
	a.agentConfigs = map[string]*config.AgentConfig{"worker": cfg}
	a.modelPoolPolicy = NewRuntimeModelPoolPolicy()
	a.llmFactory = func(_ string, refs []string, variant string) (*llm.Client, error) {
		if len(refs) == 0 {
			return nil, errors.New("no model refs")
		}
		return newRolePoolTestClient(t, refs[0], refs, variant), nil
	}
	a.modelSwitchFactory = func(ref string, refs []string, variant string) (*llm.Client, string, int, error) {
		return newRolePoolTestClient(t, ref, refs, variant), "shared", 8192, nil
	}
	return a, cfg
}

func addTaskModelPoolTestSub(t *testing.T, a *MainAgent, cfg *config.AgentConfig, taskID, instanceID, selectedPool, pinnedPool string) *SubAgent {
	t.Helper()
	refs := cfg.PoolModels(selectedPool)
	if pinnedPool != "" {
		refs = cfg.PoolModels(pinnedPool)
	}
	ctx, cancel := context.WithCancel(a.parentCtx)
	sub := NewSubAgent(SubAgentConfig{
		InstanceID:        instanceID,
		TaskID:            taskID,
		AgentDefName:      cfg.Name,
		TaskDesc:          "sample task",
		ModelPool:         pinnedPool,
		SelectedModelPool: selectedPool,
		LLMClient:         newRolePoolTestClient(t, refs[0], refs, cfg.Variant),
		Recovery:          a.recoveryManager(),
		Parent:            a,
		ParentCtx:         ctx,
		Cancel:            cancel,
		BaseTools:         a.tools,
		WorkDir:           a.contentRoot,
		SessionDir:        a.sessionDir,
		ModelName:         "shared",
	})
	a.subs.mu.Lock()
	a.subs.subAgents[instanceID] = sub
	a.subs.taskRecords[taskID] = &DurableTaskRecord{
		TaskID:            taskID,
		AgentDefName:      cfg.Name,
		TaskDesc:          "sample task",
		ModelPool:         pinnedPool,
		SelectedModelPool: selectedPool,
		State:             string(SubAgentStateIdle),
		LatestInstanceID:  instanceID,
		CreatedAt:         time.Now(),
		UpdatedAt:         time.Now(),
		Attempt:           1,
	}
	a.subs.notifyTaskChangeLocked()
	a.subs.mu.Unlock()
	t.Cleanup(cancel)
	return sub
}

func TestSubAgentTaskPoolSwitchIsolatedUntilNextRequest(t *testing.T) {
	t.Parallel()
	a, cfg := newTaskModelPoolTestRuntime(t)
	subA := addTaskModelPoolTestSub(t, a, cfg, "task-a", "worker-a", "base", "")
	subB := addTaskModelPoolTestSub(t, a, cfg, "task-b", "worker-b", "base", "")
	mainClient, _, _, _ := a.llmSnapshot()
	clientA, _ := subA.llmSnapshot()
	clientB, _ := subB.llmSnapshot()
	busyClient, _, err := subA.modelClientForRequest()
	if err != nil {
		t.Fatalf("modelClientForRequest(task-a): %v", err)
	}
	if busyClient != clientA {
		t.Fatal("first task request did not capture its current client")
	}
	subB.llmRequestInFlight.Store(true)

	if err := a.SetSubAgentTaskModelPool("task-a", "fast"); err != nil {
		t.Fatalf("setSubAgentTaskModelPool(task-a): %v", err)
	}
	currentA, _ := subA.llmSnapshot()
	currentB, _ := subB.llmSnapshot()
	if currentA != clientA {
		t.Fatal("task-a client changed while its captured request was in flight")
	}
	if currentB != clientB {
		t.Fatal("task-a selection changed task-b client")
	}
	if selected, _ := subB.modelPoolSnapshot(); selected != "base" {
		t.Fatalf("task-b selected pool = %q, want base", selected)
	}
	if got := a.CurrentPoolName(); got != "" {
		t.Fatalf("main focused pool = %q, want no configured main pool", got)
	}
	if got, _ := a.TaskModelPool("task-b"); got != "base" {
		t.Fatalf("task-b effective pool = %q, want base", got)
	}
	ids, _, _ := poolModelIDs(t, busyClient)
	if !slices.Equal(ids, []string{"alpha/shared", "alpha/base-only"}) {
		t.Fatalf("in-flight task-a pool = %#v, want base fallback chain", ids)
	}

	subA.llmRequestInFlight.Store(false)
	nextClient, _, err := subA.modelClientForRequest()
	if err != nil {
		t.Fatalf("next modelClientForRequest(task-a): %v", err)
	}
	if nextClient == clientA {
		t.Fatal("task-a next request kept the old client")
	}
	ids, _, selectedIdx := poolModelIDs(t, nextClient)
	if !slices.Equal(ids, []string{"alpha/shared", "alpha/fast-only"}) {
		t.Fatalf("task-a next request pool = %#v, want fast fallback chain", ids)
	}
	if selectedIdx != 0 {
		t.Fatalf("task-a selected pool index = %d, want shared primary at index 0", selectedIdx)
	}
	currentB, _ = subB.llmSnapshot()
	if currentB != clientB {
		t.Fatal("task-a request boundary changed task-b client")
	}
	currentMain, _, _, _ := a.llmSnapshot()
	if currentMain != mainClient {
		t.Fatal("task-a request boundary changed the main client")
	}
	subB.llmRequestInFlight.Store(false)
}

// Switching a running task to another pool rebuilds its client at the next
// request boundary; a pool that cannot be built must fail that request with the
// factory's root cause and keep the current client.
func TestSubAgentTaskPoolSwitchReportsModelPoolRootCause(t *testing.T) {
	t.Parallel()
	a, cfg := newTaskModelPoolTestRuntime(t)
	sub := addTaskModelPoolTestSub(t, a, cfg, "task-a", "worker-a", "base", "")
	before, _ := sub.llmSnapshot()
	root := errors.New(modelPoolRootCause)
	a.modelSwitchFactory = func(string, []string, string) (*llm.Client, string, int, error) {
		return nil, "", 0, root
	}
	if err := a.SetSubAgentTaskModelPool("task-a", "fast"); err != nil {
		t.Fatalf("SetSubAgentTaskModelPool(task-a): %v", err)
	}
	client, _, err := sub.modelClientForRequest()
	if client != nil {
		t.Fatal("modelClientForRequest returned a client for an unusable pool")
	}
	requireModelPoolInitError(t, err, root, `cannot initialize model pool "fast" for agent "worker": create LLM client for "alpha/shared": `)
	if current, _ := sub.llmSnapshot(); current != before {
		t.Fatal("a failed pool switch replaced the task's current client")
	}
}

func TestSubAgentRegistrationPreservesLatestTaskPoolSelection(t *testing.T) {
	t.Parallel()
	a, cfg := newTaskModelPoolTestRuntime(t)
	sub := addTaskModelPoolTestSub(t, a, cfg, "rehydrate-task", "worker-live", "base", "")
	stale := cloneDurableTaskRecord(a.taskRecordByTaskID(sub.taskID))
	stale.SelectedModelPool = "base"
	firstSnapshot := make(chan struct{})
	releaseSetter := make(chan struct{})
	var hookCalls atomic.Int32
	a.taskRegistryPersistHook = func() {
		if hookCalls.Add(1) == 1 {
			close(firstSnapshot)
			<-releaseSetter
		}
	}

	setErr := make(chan error, 1)
	go func() {
		setErr <- a.SetSubAgentTaskModelPool(sub.taskID, "fast")
	}()
	select {
	case <-firstSnapshot:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pool selection snapshot")
	}

	registrationErr := make(chan error, 1)
	go func() {
		registrationErr <- a.persistSubAgentRegistration(a.sessionDir, sub, stale)
	}()
	close(releaseSetter)
	select {
	case err := <-setErr:
		if err != nil {
			t.Fatalf("SetSubAgentTaskModelPool: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pool selection commit")
	}
	select {
	case err := <-registrationErr:
		if err != nil {
			t.Fatalf("persistSubAgentRegistration: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for rehydrate registration")
	}
	persisted, err := loadDurableTaskRecords(a.sessionDir)
	if err != nil {
		t.Fatalf("loadDurableTaskRecords: %v", err)
	}
	if got := persisted[sub.taskID].SelectedModelPool; got != "fast" {
		t.Fatalf("registration rewrote latest selected pool to %q, want fast", got)
	}
}

func TestRehydratedTaskPublicationPreservesLatestTaskPoolSelection(t *testing.T) {
	t.Parallel()
	a, cfg := newTaskModelPoolTestRuntime(t)
	sub := addTaskModelPoolTestSub(t, a, cfg, "publish-task", "worker-publish", "base", "")
	a.subs.mu.Lock()
	delete(a.subs.subAgents, sub.instanceID)
	latest := cloneDurableTaskRecord(a.subs.taskRecords[sub.taskID])
	latest.SelectedModelPool = "fast"
	a.subs.taskRecords[sub.taskID] = latest
	a.subs.mu.Unlock()

	stale := cloneDurableTaskRecord(latest)
	stale.SelectedModelPool = "base"
	if err := a.persistSubAgentRegistration(a.sessionDir, sub, stale); err != nil {
		t.Fatalf("persistSubAgentRegistration: %v", err)
	}

	a.subs.mu.Lock()
	published := a.reconcileRehydratedSubAgentModelPoolLocked(sub, stale)
	a.publishSubAgentLocked(sub, sub.taskID, published)
	a.subs.mu.Unlock()

	if got := published.SelectedModelPool; got != "fast" {
		t.Fatalf("published SelectedModelPool = %q, want fast", got)
	}
	if got := a.taskRecordByTaskID(sub.taskID).SelectedModelPool; got != "fast" {
		t.Fatalf("memory task SelectedModelPool = %q, want fast", got)
	}
	if got := sub.selectedModelPoolSnapshot(); got != "fast" {
		t.Fatalf("runtime selected pool = %q, want fast", got)
	}
}

func TestSetSubAgentTaskModelPoolPersistsForParkedTaskAndRestore(t *testing.T) {
	t.Parallel()
	a, cfg := newTaskModelPoolTestRuntime(t)
	a.modelPoolPolicy.SetAgentOverride("worker", "fast")
	record := &DurableTaskRecord{
		TaskID:           "parked-task",
		AgentDefName:     cfg.Name,
		TaskDesc:         "sample task",
		State:            string(SubAgentStateIdle),
		ResumePolicy:     taskResumePolicyNotify,
		RuntimeParked:    true,
		LatestInstanceID: "worker-old",
		CreatedAt:        time.Now(),
		UpdatedAt:        time.Now(),
		Attempt:          1,
	}
	if got := selectedTaskModelPool(record, cfg); got != "base" {
		t.Fatalf("legacy record fallback pool = %q, want config-first base rather than role override", got)
	}
	a.setTaskRecords(map[string]*DurableTaskRecord{record.TaskID: record})

	if err := a.SetSubAgentTaskModelPool(record.TaskID, "fast"); err != nil {
		t.Fatalf("setSubAgentTaskModelPool(parked task): %v", err)
	}
	persisted, err := loadDurableTaskRecords(a.sessionDir)
	if err != nil {
		t.Fatalf("loadDurableTaskRecords: %v", err)
	}
	if got := persisted[record.TaskID].SelectedModelPool; got != "fast" {
		t.Fatalf("persisted SelectedModelPool = %q, want fast", got)
	}

	restored, previousInstanceID, err := a.rehydrateTask(persisted[record.TaskID])
	if err != nil {
		t.Fatalf("rehydrateTask: %v", err)
	}
	if previousInstanceID != "worker-old" {
		t.Fatalf("previous instance = %q, want worker-old", previousInstanceID)
	}
	if selected, _ := restored.modelPoolSnapshot(); selected != "fast" {
		t.Fatalf("restored selected pool = %q, want fast", selected)
	}
	client, _ := restored.llmSnapshot()
	ids, _, _ := poolModelIDs(t, client)
	if !slices.Equal(ids, []string{"alpha/shared", "alpha/fast-only"}) {
		t.Fatalf("restored client pool = %#v, want fast fallback chain", ids)
	}
}

func TestSubAgentTaskModelPoolRefusesSettledParkedTask(t *testing.T) {
	t.Parallel()
	a, cfg := newTaskModelPoolTestRuntime(t)
	record := &DurableTaskRecord{
		TaskID:            "settled-parked-task",
		AgentDefName:      cfg.Name,
		State:             string(SubAgentStateCompleted),
		RuntimeParked:     true,
		CreatedAt:         time.Now(),
		UpdatedAt:         time.Now(),
		Attempt:           1,
		SelectedModelPool: "base",
	}
	a.setTaskRecords(map[string]*DurableTaskRecord{record.TaskID: record})

	err := a.SetSubAgentTaskModelPool(record.TaskID, "fast")
	if err == nil || !strings.Contains(err.Error(), "has settled and its model pool is read-only") {
		t.Fatalf("SetSubAgentTaskModelPool(settled parked): %v, want settled-task refusal", err)
	}
	if got := a.taskRecordByTaskID(record.TaskID).SelectedModelPool; got != "base" {
		t.Fatalf("settled parked task selected pool = %q, want unchanged base", got)
	}
}

func TestParkedTaskModelPoolSelectionEventIsNotPending(t *testing.T) {
	t.Parallel()
	a, cfg := newTaskModelPoolTestRuntime(t)
	record := &DurableTaskRecord{
		TaskID:        "parked-event-task",
		AgentDefName:  cfg.Name,
		State:         string(SubAgentStateIdle),
		RuntimeParked: true,
		CreatedAt:     time.Now(),
		UpdatedAt:     time.Now(),
		Attempt:       1,
	}
	a.setTaskRecords(map[string]*DurableTaskRecord{record.TaskID: record})

	if err := a.SetSubAgentTaskModelPool(record.TaskID, "fast"); err != nil {
		t.Fatalf("SetSubAgentTaskModelPool: %v", err)
	}
	for {
		select {
		case event := <-a.Events():
			selection, ok := event.(ModelPoolSelectionChangedEvent)
			if !ok || selection.TaskID != record.TaskID {
				continue
			}
			if selection.SelectedPool != "fast" || selection.RunningPool != "fast" || selection.Pending {
				t.Fatalf("parked selection event = %#v, want selected/running fast and pending false", selection)
			}
			return
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for parked model-pool selection event")
		}
	}
}

func TestModelPoolSelectionChangedEventUsesReliableOutput(t *testing.T) {
	for _, pending := range []bool{false, true} {
		evt := ModelPoolSelectionChangedEvent{TaskID: "task-1", Pending: pending}
		if _, _, ok := reliableOutputEventLog(evt); !ok {
			t.Errorf("reliableOutputEventLog(pending=%t) = not reliable, want blocking delivery", pending)
		}
	}
}

func TestSubAgentTaskModelPoolRefusesWorkflowPin(t *testing.T) {
	t.Parallel()
	a, cfg := newTaskModelPoolTestRuntime(t)
	sub := addTaskModelPoolTestSub(t, a, cfg, "pinned-task", "worker-pinned", "fast", "base")

	err := a.SetSubAgentTaskModelPool("pinned-task", "fast")
	if err == nil || !strings.Contains(err.Error(), "pinned to model pool") {
		t.Fatalf("setSubAgentTaskModelPool error = %v, want workflow pin refusal", err)
	}
	if selected, _ := sub.modelPoolSnapshot(); selected != "fast" {
		t.Fatalf("pinned task selected pool = %q, want unchanged fast choice", selected)
	}
	pool, names := a.TaskModelPool("pinned-task")
	if pool != "base" || !slices.Equal(names, []string{"base"}) {
		t.Fatalf("pinned task pool = %q, names = %#v; want base-only", pool, names)
	}
}

func TestSubAgentTasksCaptureNamedRoleDefaultAtCreation(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 2)
	a.agentConfigs["worker"].Models = map[string][]string{
		"base": {"alpha/base-primary", "alpha/base-only"},
		"fast": {"alpha/fast-primary", "alpha/fast-only"},
	}
	a.modelPoolPolicy = NewRuntimeModelPoolPolicy()
	a.modelPoolPolicy.SetAgentOverride("worker", "fast")
	a.llmFactory = func(_ string, refs []string, variant string) (*llm.Client, error) {
		if len(refs) == 0 {
			return nil, errors.New("no model refs")
		}
		return newRolePoolTestClient(t, refs[0], refs, variant), nil
	}

	first, err := a.CreateSubAgent(context.Background(), tools.SubAgentRequest{
		Description: "first task",
		AgentType:   "worker",
	})
	if err != nil || first.Status != "started" {
		t.Fatalf("CreateSubAgent(first) = (%+v, %v), want started", first, err)
	}
	if got := a.taskRecordByTaskID(first.TaskID).SelectedModelPool; got != "fast" {
		t.Fatalf("first task selected pool = %q, want captured fast default", got)
	}
	firstSub := a.subs.subAgentByTaskID(first.TaskID)
	if firstSub == nil {
		t.Fatalf("first task runtime missing")
	}
	firstClient, _ := firstSub.llmSnapshot()
	firstIDs, _, _ := poolModelIDs(t, firstClient)
	if !slices.Equal(firstIDs, []string{"alpha/fast-primary", "alpha/fast-only"}) {
		t.Fatalf("first task initial pool = %#v, want fast fallback chain", firstIDs)
	}

	clientBeforeDefaultChange := firstClient
	if err := a.setAgentModelPool("worker", "base"); err != nil {
		t.Fatalf("setAgentModelPool: %v", err)
	}
	clientAfterDefaultChange, _ := firstSub.llmSnapshot()
	if clientAfterDefaultChange != clientBeforeDefaultChange {
		t.Fatal("changing the named SubAgent pool default replaced an existing task's client")
	}
	firstIDs, _, _ = poolModelIDs(t, clientAfterDefaultChange)
	if !slices.Equal(firstIDs, []string{"alpha/fast-primary", "alpha/fast-only"}) {
		t.Fatalf("existing task pool after role default change = %#v, want unchanged fast chain", firstIDs)
	}
	second, err := a.CreateSubAgent(context.Background(), tools.SubAgentRequest{
		Description: "second task",
		AgentType:   "worker",
	})
	if err != nil || second.Status != "started" {
		t.Fatalf("CreateSubAgent(second) = (%+v, %v), want started", second, err)
	}
	if got := a.taskRecordByTaskID(first.TaskID).SelectedModelPool; got != "fast" {
		t.Fatalf("first task selected pool after default change = %q, want fast", got)
	}
	if got := a.taskRecordByTaskID(second.TaskID).SelectedModelPool; got != "base" {
		t.Fatalf("second task selected pool = %q, want newly captured base default", got)
	}
	secondSub := a.subs.subAgentByTaskID(second.TaskID)
	if secondSub == nil {
		t.Fatalf("second task runtime missing")
	}
	secondClient, _ := secondSub.llmSnapshot()
	secondIDs, _, _ := poolModelIDs(t, secondClient)
	if !slices.Equal(secondIDs, []string{"alpha/base-primary", "alpha/base-only"}) {
		t.Fatalf("second task initial pool = %#v, want base fallback chain", secondIDs)
	}
}
