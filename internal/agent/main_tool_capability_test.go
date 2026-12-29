package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/agent/requestshape"
	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/ctxmgr"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/tools"
)

func registerMainSessionCapabilityCandidates(a *MainAgent) {
	a.tools.Register(tools.NewDelegateTool(a))
	a.tools.Register(tools.NewNotifyTool(nil, a, false, true))
	a.tools.Register(tools.NewCancelTool(a))
	a.tools.Register(tools.SaveArtifactTool{})
	a.tools.Register(tools.ReadArtifactTool{})
}

type capabilityHostedBackend struct{}

func (capabilityHostedBackend) Available(string) bool { return true }

func (capabilityHostedBackend) Run(context.Context, string, map[string]any) (*message.HostedObservation, error) {
	return &message.HostedObservation{}, nil
}

func (backend capabilityHostedBackend) ForCaller(string) tools.HostedToolBackend { return backend }

func setMainCapabilityTaskRecord(a *MainAgent, record *DurableTaskRecord) {
	a.subs.mu.Lock()
	if a.subs.taskRecords == nil {
		a.subs.taskRecords = make(map[string]*DurableTaskRecord)
	}
	a.subs.taskRecords[record.TaskID] = record
	a.subs.mu.Unlock()
}

func deleteMainCapabilityTaskRecord(a *MainAgent, taskID string) {
	a.subs.mu.Lock()
	delete(a.subs.taskRecords, taskID)
	a.subs.mu.Unlock()
}

func TestMainSessionCapabilityDefinitionsRefreshWithoutReplacingFrozenSnapshot(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	registerMainSessionCapabilityCandidates(a)
	a.freezeToolSurfaceFromDefinitions([]message.ToolDefinition{
		{Name: "sample_static_tool"},
		{Name: tools.NameDelegate},
		{Name: tools.NameSaveArtifact},
		{Name: tools.NameReadArtifact},
		{Name: tools.NameNotify},
		{Name: tools.NameCancel},
	})
	frozen := a.frozenToolDefs.Load()

	if defs := a.mainLLMToolDefinitions(); len(defs) != 1 || defs[0].Name != "sample_static_tool" {
		t.Fatalf("definitions without task capabilities = %v, want only sample_static_tool", toolDefinitionNamesList(defs))
	}

	record := &DurableTaskRecord{
		TaskID:           "task-1",
		State:            string(SubAgentStateIdle),
		ResumePolicy:     taskResumePolicyNotify,
		RuntimeParked:    true,
		LastArtifactRefs: []tools.ArtifactRef{{ArtifactID: "7", ID: "artifact-1", RelPath: "artifacts/report.md"}},
	}
	a.subs.mu.Lock()
	if a.subs.taskRecords == nil {
		a.subs.taskRecords = make(map[string]*DurableTaskRecord)
	}
	a.subs.taskRecords[record.TaskID] = record
	a.subs.mu.Unlock()

	defs := a.mainLLMToolDefinitions()
	for _, name := range []string{tools.NameSaveArtifact, tools.NameReadArtifact, tools.NameNotify, tools.NameCancel} {
		if !hasToolDefinition(defs, name) {
			t.Errorf("definitions with actionable task omit %q: %v", name, toolDefinitionNamesList(defs))
		}
	}
	if hasToolDefinition(defs, tools.NameDelegate) {
		t.Fatalf("delegate should stay hidden without an eligible configured agent: %v", toolDefinitionNamesList(defs))
	}
	if got := a.frozenToolDefs.Load(); got != frozen {
		t.Fatal("dynamic capability refresh replaced the stable frozen tool snapshot")
	}
	if defs[0].Name != "sample_static_tool" {
		t.Fatalf("dynamic definitions changed the frozen definition order: %v", toolDefinitionNamesList(defs))
	}

	a.subs.mu.Lock()
	delete(a.subs.taskRecords, record.TaskID)
	a.subs.mu.Unlock()
	if defs := a.mainLLMToolDefinitions(); len(defs) != 1 || defs[0].Name != "sample_static_tool" {
		t.Fatalf("definitions after task removal = %v, want only sample_static_tool", toolDefinitionNamesList(defs))
	}
	if got := a.frozenToolDefs.Load(); got != frozen {
		t.Fatal("removing dynamic capabilities replaced the stable frozen tool snapshot")
	}
}

func TestTargetedNotifyAndCancelPermissionsDoNotDependOnDelegate(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	ruleset := permission.Ruleset{
		{Permission: tools.NameDelegate, Pattern: "*", Action: permission.ActionDeny},
		{Permission: tools.NameNotify, Pattern: "*", Action: permission.ActionAllow},
		{Permission: tools.NameCancel, Pattern: "*", Action: permission.ActionAllow},
	}
	notify := tools.NewNotifyTool(nil, a, false, true)
	cancel := tools.NewCancelTool(a)
	if !notify.VisibleWithRuleset(ruleset) {
		t.Fatal("targeted notify should follow its own permission, independent of delegate")
	}
	if !cancel.VisibleWithRuleset(ruleset) {
		t.Fatal("targeted cancel should follow its own permission, independent of delegate")
	}
	if got := cancelPermissionRule(ruleset).Action; got != permission.ActionAllow {
		t.Fatalf("cancel permission = %q, want allow", got)
	}
}

func TestMainSessionCapabilityGateRejectsStaleRequestsForBothExecutionPaths(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.tools.Register(tools.ReadArtifactTool{})
	a.subs.mu.Lock()
	a.subs.taskRecords["task-ref"] = &DurableTaskRecord{
		TaskID:           "task-ref",
		State:            string(SubAgentStateCompleted),
		ResumePolicy:     taskResumePolicyNotify,
		LastArtifactRefs: []tools.ArtifactRef{{ArtifactID: "7", ID: "artifact-1", RelPath: "artifacts/report.md"}},
	}
	a.subs.mu.Unlock()

	sessionEpoch := a.currentSessionEpoch()
	staleEpoch := sessionEpoch + 1
	turnCtx, turnCancel := context.WithCancel(context.Background())
	turn := &Turn{Ctx: turnCtx, Cancel: turnCancel}
	turn.setToolRequestBinding(toolRequestBinding{
		sessionDir:       a.SessionDir(),
		contentRoot:      a.ContentRoot(),
		sessionEpoch:     staleEpoch,
		visibleToolNames: map[string]struct{}{tools.NameReadArtifact: {}},
	})
	a.turn = turn

	call := message.ToolCall{
		ID:   "read-stale",
		Name: tools.NameReadArtifact,
		Args: json.RawMessage(`{"path":"artifacts/report.md"}`),
	}
	for _, tc := range []struct {
		name string
		run  func(toolExecutionPipeline, message.ToolCall) (ToolExecutionResult, error)
	}{
		{
			name: "ordinary",
			run: func(p toolExecutionPipeline, call message.ToolCall) (ToolExecutionResult, error) {
				return p.execute(context.Background(), call)
			},
		},
		{
			name: "speculative",
			run: func(p toolExecutionPipeline, call message.ToolCall) (ToolExecutionResult, error) {
				return p.executeSpeculative(context.Background(), call)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.run(a.toolExecutionPipeline(), call)
			if err == nil || !strings.Contains(err.Error(), "active session changed") {
				t.Fatalf("execution error = %v, want stale-session capability denial", err)
			}
		})
	}
}

func TestMainSessionCapabilityReadArtifactFromHostedTool(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	registerMainSessionCapabilityCandidates(a)
	a.tools.Register(tools.NewHostedTool(tools.HostedToolSpec{
		Name:        "sample_hosted",
		Description: "Run a hosted lookup.",
		Parameters:  map[string]any{"type": "object"},
	}, capabilityHostedBackend{}))

	if defs := a.mainLLMToolDefinitions(); !hasToolDefinition(defs, tools.NameReadArtifact) {
		t.Fatalf("hosted-only surface omits read_artifact: %v", toolDefinitionNamesList(defs))
	}
}

func TestMainSessionCapabilityReadArtifactRequiresArtifactID(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	registerMainSessionCapabilityCandidates(a)
	record := &DurableTaskRecord{
		TaskID:           "task-ref",
		State:            string(SubAgentStateCancelled),
		LastArtifactRefs: []tools.ArtifactRef{{ID: "artifact-1"}},
	}
	setMainCapabilityTaskRecord(a, record)

	if defs := a.mainLLMToolDefinitions(); hasToolDefinition(defs, tools.NameReadArtifact) {
		t.Fatalf("reference without artifact_id exposed read_artifact: %v", toolDefinitionNamesList(defs))
	}

	a.subs.mu.Lock()
	a.subs.taskRecords[record.TaskID].LastArtifactRefs = []tools.ArtifactRef{{Path: "artifacts/report.md"}}
	a.subs.mu.Unlock()
	if defs := a.mainLLMToolDefinitions(); hasToolDefinition(defs, tools.NameReadArtifact) {
		t.Fatalf("path-only reference without artifact_id exposed read_artifact: %v", toolDefinitionNamesList(defs))
	}

	a.subs.mu.Lock()
	a.subs.taskRecords[record.TaskID].LastArtifactRefs = []tools.ArtifactRef{{ArtifactID: "7"}}
	a.subs.mu.Unlock()
	if defs := a.mainLLMToolDefinitions(); hasToolDefinition(defs, tools.NameReadArtifact) {
		t.Fatalf("pathless reference exposed read_artifact: %v", toolDefinitionNamesList(defs))
	}

	a.subs.mu.Lock()
	a.subs.taskRecords[record.TaskID].LastArtifactRefs = []tools.ArtifactRef{{ArtifactID: "artifact-1", RelPath: "artifacts/report.md"}}
	a.subs.mu.Unlock()
	if defs := a.mainLLMToolDefinitions(); hasToolDefinition(defs, tools.NameReadArtifact) {
		t.Fatalf("non-numeric artifact_id exposed read_artifact: %v", toolDefinitionNamesList(defs))
	}

	a.subs.mu.Lock()
	a.subs.taskRecords[record.TaskID].LastArtifactRefs = []tools.ArtifactRef{{ArtifactID: "7", RelPath: "artifacts/report.md"}}
	a.subs.mu.Unlock()
	if defs := a.mainLLMToolDefinitions(); !hasToolDefinition(defs, tools.NameReadArtifact) {
		t.Fatalf("reference with artifact_id omitted read_artifact: %v", toolDefinitionNamesList(defs))
	}
}

func TestMainSessionCapabilityReadArtifactFromDurableResultRef(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	registerMainSessionCapabilityCandidates(a)
	resultRef, _, err := tools.SaveImmutableResult(a.SessionDir(), "type/report", json.RawMessage(`{"value":1}`))
	if err != nil {
		t.Fatalf("SaveImmutableResult: %v", err)
	}
	resultRef.ArtifactID = "8"
	setMainCapabilityTaskRecord(a, &DurableTaskRecord{
		TaskID: "task-result-ref",
		State:  string(SubAgentStateCompleted),
		LastCompletion: &CompletionEnvelope{
			ResultRef: &tools.ResultRef{ArtifactID: "8", ID: "result-1", ResultType: "type/report"},
		},
	})
	if defs := a.mainLLMToolDefinitions(); hasToolDefinition(defs, tools.NameReadArtifact) {
		t.Fatalf("pathless durable ResultRef exposed read_artifact: %v", toolDefinitionNamesList(defs))
	}

	setMainCapabilityTaskRecord(a, &DurableTaskRecord{
		TaskID: "task-result-ref",
		State:  string(SubAgentStateCompleted),
		LastCompletion: &CompletionEnvelope{
			ResultRef: &resultRef,
		},
	})

	if defs := a.mainLLMToolDefinitions(); !hasToolDefinition(defs, tools.NameReadArtifact) {
		t.Fatalf("durable ResultRef omitted read_artifact: %v", toolDefinitionNamesList(defs))
	}

	a.stateMu.Lock()
	a.ruleset = permission.Ruleset{{Permission: tools.NameReadArtifact, Pattern: "*", Action: permission.ActionDeny}}
	a.stateMu.Unlock()
	if defs := a.mainLLMToolDefinitions(); hasToolDefinition(defs, tools.NameReadArtifact) {
		t.Fatalf("ruleset deny exposed read_artifact for durable ResultRef: %v", toolDefinitionNamesList(defs))
	}
}

func TestMainSessionCapabilityDoesNotExposeNestedTaskArtifactRefs(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	registerMainSessionCapabilityCandidates(a)
	setMainCapabilityTaskRecord(a, &DurableTaskRecord{
		TaskID:           "nested-task",
		OwnerAgentID:     "parent-agent",
		OwnerTaskID:      "parent-task",
		State:            string(SubAgentStateCompleted),
		LastArtifactRefs: []tools.ArtifactRef{{RelPath: "artifacts/nested.md"}},
	})

	if defs := a.mainLLMToolDefinitions(); hasToolDefinition(defs, tools.NameReadArtifact) {
		t.Fatalf("unowned nested artifact reference exposed read_artifact: %v", toolDefinitionNamesList(defs))
	}
}

func TestMainSessionCapabilityDefinitionsUpdateCachedHash(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	registerMainSessionCapabilityCandidates(a)
	a.freezeToolSurfaceFromDefinitions([]message.ToolDefinition{
		{Name: "sample_static_tool"},
		{Name: tools.NameDelegate},
		{Name: tools.NameSaveArtifact},
		{Name: tools.NameReadArtifact},
		{Name: tools.NameNotify},
		{Name: tools.NameCancel},
	})
	frozen := a.frozenToolDefs.Load()
	withoutTask := a.computeToolDefinitionHash()
	wantStableHash := requestshape.ToolDefinitionsHash([]message.ToolDefinition{{Name: "sample_static_tool"}})
	if withoutTask != wantStableHash {
		t.Fatal("hash without dynamic capabilities included stale frozen candidate definitions")
	}

	record := &DurableTaskRecord{
		TaskID:           "task-hash",
		State:            string(SubAgentStateIdle),
		ResumePolicy:     taskResumePolicyNotify,
		RuntimeParked:    true,
		LastArtifactRefs: []tools.ArtifactRef{{ArtifactID: "7", RelPath: "artifacts/report.md"}},
	}
	setMainCapabilityTaskRecord(a, record)
	withTask := a.computeToolDefinitionHash()
	if withTask == withoutTask {
		t.Fatal("dynamic capability change did not update tool definition hash")
	}
	deleteMainCapabilityTaskRecord(a, record.TaskID)
	if got := a.computeToolDefinitionHash(); got != withoutTask {
		t.Fatal("tool definition hash did not return to the no-capability surface")
	}
	if got := a.frozenToolDefs.Load(); got != frozen {
		t.Fatal("dynamic hash refresh replaced the frozen tool snapshot")
	}
}

func TestMainGetContextBytesIncludesDynamicCapabilityDefinitions(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	registerMainSessionCapabilityCandidates(a)
	a.freezeToolSurfaceFromDefinitions([]message.ToolDefinition{
		{Name: "sample_static_tool"},
		{Name: tools.NameDelegate},
		{Name: tools.NameSaveArtifact},
		{Name: tools.NameReadArtifact},
		{Name: tools.NameNotify},
		{Name: tools.NameCancel},
	})
	withoutTask := a.GetContextBytes()
	setMainCapabilityTaskRecord(a, &DurableTaskRecord{
		TaskID:           "task-context",
		State:            string(SubAgentStateIdle),
		ResumePolicy:     taskResumePolicyNotify,
		RuntimeParked:    true,
		LastArtifactRefs: []tools.ArtifactRef{{ArtifactID: "7", RelPath: "artifacts/report.md"}},
	})
	if got := a.GetContextBytes(); got <= withoutTask {
		t.Fatalf("context bytes with dynamic definitions = %d, want greater than %d", got, withoutTask)
	}
}

func TestMainSessionCapabilityRulesetDeniesEachDynamicCandidate(t *testing.T) {
	for _, name := range []string{tools.NameSaveArtifact, tools.NameReadArtifact, tools.NameNotify, tools.NameCancel} {
		t.Run(name, func(t *testing.T) {
			a := newTestMainAgent(t, t.TempDir())
			registerMainSessionCapabilityCandidates(a)
			setMainCapabilityTaskRecord(a, &DurableTaskRecord{
				TaskID:           "task-deny",
				State:            string(SubAgentStateIdle),
				ResumePolicy:     taskResumePolicyNotify,
				RuntimeParked:    true,
				LastArtifactRefs: []tools.ArtifactRef{{ArtifactID: "7", RelPath: "artifacts/report.md"}},
			})
			a.stateMu.Lock()
			a.ruleset = permission.Ruleset{{Permission: name, Pattern: "*", Action: permission.ActionDeny}}
			a.stateMu.Unlock()
			if defs := a.mainLLMToolDefinitions(); hasToolDefinition(defs, name) {
				t.Fatalf("explicit %s deny did not hide the candidate: %v", name, toolDefinitionNamesList(defs))
			}
		})
	}
}

func TestMainSessionCancelCapabilityHidesTerminalTasks(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	registerMainSessionCapabilityCandidates(a)
	setMainCapabilityTaskRecord(a, &DurableTaskRecord{
		TaskID:        "completed-task",
		State:         string(SubAgentStateCompleted),
		ResumePolicy:  taskResumePolicyNotify,
		RuntimeParked: true,
	})
	cancelledWorker := &externalWorker{instanceID: "external-1", taskID: "cancelled-external"}
	cancelledWorker.setState(SubAgentStateCancelled, "cancelled")
	a.subs.add(cancelledWorker)
	setMainCapabilityTaskRecord(a, &DurableTaskRecord{
		TaskID:          cancelledWorker.taskID,
		State:           string(SubAgentStateCancelled),
		RuntimeParked:   true,
		ExternalSession: &ExternalTaskSession{Backend: "sample", SessionID: "session-1"},
	})

	if defs := a.mainLLMToolDefinitions(); hasToolDefinition(defs, tools.NameCancel) {
		t.Fatalf("terminal-only task set exposed cancel: %v", toolDefinitionNamesList(defs))
	}
	setMainCapabilityTaskRecord(a, &DurableTaskRecord{
		TaskID:        "running-task",
		State:         string(SubAgentStateRunning),
		RuntimeParked: true,
	})
	if defs := a.mainLLMToolDefinitions(); !hasToolDefinition(defs, tools.NameCancel) {
		t.Fatalf("active task set omitted cancel: %v", toolDefinitionNamesList(defs))
	}
}

func TestMainSessionCapabilityIncludesRehydratableArchivedTask(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	registerMainSessionCapabilityCandidates(a)
	if err := appendTaskArchive(a.SessionDir(), []*DurableTaskRecord{{
		TaskID:           "archived-task",
		State:            string(SubAgentStateCompleted),
		ResumePolicy:     taskResumePolicyNotify,
		LastArtifactRefs: []tools.ArtifactRef{{ArtifactID: "7", RelPath: "artifacts/report.md"}},
	}}); err != nil {
		t.Fatalf("append archived task: %v", err)
	}

	defs := a.mainLLMToolDefinitions()
	for _, name := range []string{tools.NameSaveArtifact, tools.NameReadArtifact, tools.NameNotify} {
		if !hasToolDefinition(defs, name) {
			t.Errorf("rehydratable archived task omitted %q: %v", name, toolDefinitionNamesList(defs))
		}
	}
	if hasToolDefinition(defs, tools.NameCancel) {
		t.Fatalf("terminal archived task exposed cancel: %v", toolDefinitionNamesList(defs))
	}
}

func TestMainSessionCapabilityPrefersCurrentTaskRecordOverArchive(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	registerMainSessionCapabilityCandidates(a)
	taskID := "duplicate-task"
	if err := appendTaskArchive(a.SessionDir(), []*DurableTaskRecord{{
		TaskID:           taskID,
		State:            string(SubAgentStateCompleted),
		ResumePolicy:     taskResumePolicyNotify,
		LastArtifactRefs: []tools.ArtifactRef{{ArtifactID: "7", RelPath: "artifacts/report.md"}},
	}}); err != nil {
		t.Fatalf("append older archived task: %v", err)
	}
	args := json.RawMessage(`{"target_task_id":"duplicate-task"}`)
	if !a.mainTaskCapabilityForCall(args, a.mainTaskFactsAllowNotify) {
		t.Fatal("archived task should accept a follow-up")
	}
	setMainCapabilityTaskRecord(a, &DurableTaskRecord{
		TaskID:       taskID,
		OwnerTaskID:  "parent",
		State:        string(SubAgentStateIdle),
		ResumePolicy: taskResumePolicyNotify,
	})
	assertMainTaskNotifyAndSaveUnavailable(t, a, taskID)
	setMainCapabilityTaskRecord(a, &DurableTaskRecord{
		TaskID:       taskID,
		State:        string(SubAgentStateCancelled),
		ResumePolicy: taskResumePolicyNotify,
	})

	assertMainTaskNotifyAndSaveUnavailable(t, a, taskID)
	if facts, ok := a.currentMainSessionTaskFacts(taskID); !ok || !facts.terminal || facts.rehydratable || facts.readable {
		t.Fatalf("task facts = %+v, found = %t, want current cancelled task", facts, ok)
	}
}

func TestMainSessionCapabilityPrefersLatestArchivedTaskRecord(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	registerMainSessionCapabilityCandidates(a)
	taskID := "archived-duplicate-task"
	for _, record := range []*DurableTaskRecord{
		{
			TaskID:           taskID,
			State:            string(SubAgentStateCompleted),
			ResumePolicy:     taskResumePolicyNotify,
			LastArtifactRefs: []tools.ArtifactRef{{ArtifactID: "7", RelPath: "artifacts/report.md"}},
		},
		{
			TaskID:       taskID,
			State:        string(SubAgentStateCancelled),
			ResumePolicy: taskResumePolicyNotify,
		},
	} {
		if err := appendTaskArchive(a.SessionDir(), []*DurableTaskRecord{record}); err != nil {
			t.Fatalf("append archived task snapshot: %v", err)
		}
		args := json.RawMessage(`{"target_task_id":"archived-duplicate-task"}`)
		if got := a.mainTaskCapabilityForCall(args, a.mainTaskFactsAllowNotify); got != (record.State == string(SubAgentStateCompleted)) {
			t.Fatalf("notify availability after archiving %s = %t", record.State, got)
		}
	}

	assertMainTaskNotifyAndSaveUnavailable(t, a, taskID)
	if facts, ok := a.currentMainSessionTaskFacts(taskID); !ok || !facts.terminal || facts.rehydratable || facts.readable {
		t.Fatalf("task facts = %+v, found = %t, want latest cancelled archive snapshot", facts, ok)
	}
}

func TestMainSessionCapabilityArchivedTaskFollowsLiveRuntime(t *testing.T) {
	t.Parallel()
	a := newTestMainAgent(t, t.TempDir())
	registerMainSessionCapabilityCandidates(a)
	worker := &externalWorker{instanceID: "external-1", taskID: "archived-task"}
	worker.setState(SubAgentStateRunning, "running")
	if err := appendTaskArchive(a.SessionDir(), []*DurableTaskRecord{{
		TaskID:          worker.taskID,
		State:           string(SubAgentStateCompleted),
		ExternalSession: &ExternalTaskSession{Backend: "sample", ProcessEnded: true},
	}}); err != nil {
		t.Fatal(err)
	}
	args := json.RawMessage(`{"target_task_id":"archived-task"}`)
	check := func(want bool) {
		t.Helper()
		defs := a.mainLLMToolDefinitions()
		if hasToolDefinition(defs, tools.NameCancel) != want || a.mainTaskCapabilityForCall(args, a.mainTaskFactsRunning) != want {
			t.Fatalf("cancel visibility and execution should both be %t", want)
		}
		if hasToolDefinition(defs, tools.NameNotify) != want || a.mainTaskCapabilityForCall(args, a.mainTaskFactsAllowNotify) != want {
			t.Fatalf("notify visibility and execution should both be %t", want)
		}
	}
	check(false)
	a.subs.add(worker)
	check(true)
	worker.setState(SubAgentStateCancelled, "cancelled")
	check(false)
}

func TestMainSessionCapabilityExternalACPNotifyFollowsResumeSupport(t *testing.T) {
	t.Parallel()
	t.Run("live terminal worker without resume", func(t *testing.T) {
		a := newTestMainAgent(t, t.TempDir())
		registerMainSessionCapabilityCandidates(a)
		taskID := "live-acp-task"
		worker := &externalWorker{
			instanceID: "external-live",
			taskID:     taskID,
			backend:    config.BackendConfig{Kind: config.BackendKindAntigravity},
		}
		worker.setState(SubAgentStateCompleted, "completed")
		worker.finished.Store(true)
		worker.promptMu.Lock()
		worker.inputClosed = true
		worker.promptMu.Unlock()
		worker.sessionMu.Lock()
		worker.sessionEstablished = true
		worker.acpResumeSupported = false
		worker.sessionMu.Unlock()
		a.subs.add(worker)
		setMainCapabilityTaskRecord(a, &DurableTaskRecord{
			TaskID:       taskID,
			State:        string(SubAgentStateCompleted),
			ResumePolicy: taskResumePolicyNotify,
			ExternalSession: &ExternalTaskSession{
				Backend:            config.BackendKindAntigravity,
				SessionID:          "acp-session",
				SessionEstablished: true,
			},
		})

		if worker.canAcceptInput() {
			t.Fatal("terminal ACP worker without resume support accepted deferred input")
		}
		assertMainTaskNotifyAndSaveUnavailable(t, a, taskID)

		worker.sessionMu.Lock()
		worker.acpResumeSupported = true
		worker.sessionMu.Unlock()
		a.subs.mu.Lock()
		a.subs.taskRecords[taskID].ExternalSession.ResumeSupported = true
		a.subs.mu.Unlock()
		defs := a.mainLLMToolDefinitions()
		if !hasToolDefinition(defs, tools.NameNotify) || !hasToolDefinition(defs, tools.NameSaveArtifact) {
			t.Fatalf("resumable live ACP task omitted notify/save_artifact: %v", toolDefinitionNamesList(defs))
		}
	})

	for _, resumeSupported := range []bool{false, true} {
		name := "without resume"
		if resumeSupported {
			name = "with resume"
		}
		t.Run("archived terminal task "+name, func(t *testing.T) {
			a := newTestMainAgent(t, t.TempDir())
			registerMainSessionCapabilityCandidates(a)
			taskID := "archived-acp-task"
			record := &DurableTaskRecord{
				TaskID:       taskID,
				State:        string(SubAgentStateCompleted),
				ResumePolicy: taskResumePolicyNotify,
				ExternalSession: &ExternalTaskSession{
					Backend:            config.BackendKindAntigravity,
					SessionID:          "acp-session",
					SessionEstablished: true,
					ResumeSupported:    resumeSupported,
					ProcessEnded:       true,
				},
			}
			if err := appendTaskArchive(a.SessionDir(), []*DurableTaskRecord{record}); err != nil {
				t.Fatalf("append archived ACP task: %v", err)
			}

			defs := a.mainLLMToolDefinitions()
			if resumeSupported {
				if !hasToolDefinition(defs, tools.NameNotify) || !hasToolDefinition(defs, tools.NameSaveArtifact) {
					t.Fatalf("resumable archived ACP task omitted notify/save_artifact: %v", toolDefinitionNamesList(defs))
				}
				if !a.mainTaskCapabilityForCall(json.RawMessage(`{"target_task_id":"archived-acp-task"}`), a.mainTaskFactsAllowNotify) {
					t.Fatal("resumable archived ACP task failed execution target lookup")
				}
			} else {
				assertMainTaskNotifyAndSaveUnavailable(t, a, taskID)
			}
		})
	}
}

func assertMainTaskNotifyAndSaveUnavailable(t *testing.T, a *MainAgent, taskID string) {
	t.Helper()
	defs := a.mainLLMToolDefinitions()
	for _, name := range []string{tools.NameNotify, tools.NameSaveArtifact} {
		if hasToolDefinition(defs, name) {
			t.Errorf("non-actionable task exposed %q: %v", name, toolDefinitionNamesList(defs))
		}
	}
	if a.mainTaskCapabilityForCall(json.RawMessage(`{"target_task_id":"`+taskID+`"}`), a.mainTaskFactsAllowNotify) {
		t.Errorf("non-actionable task %q passed execution target lookup", taskID)
	}
}

func TestMainSessionCapabilityGateRejectsUnownedNotifyAndCancelTargets(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	registerMainSessionCapabilityCandidates(a)
	setMainCapabilityTaskRecord(a, &DurableTaskRecord{
		TaskID:        "main-task",
		State:         string(SubAgentStateIdle),
		ResumePolicy:  taskResumePolicyNotify,
		RuntimeParked: true,
	})
	setMainCapabilityTaskRecord(a, &DurableTaskRecord{
		TaskID:        "nested-task",
		OwnerAgentID:  "parent-agent",
		OwnerTaskID:   "parent-task",
		State:         string(SubAgentStateRunning),
		RuntimeParked: true,
	})

	for _, tc := range []struct {
		name string
		args json.RawMessage
	}{
		{name: tools.NameNotify, args: json.RawMessage(`{"target_task_id":"main-task","message":"Continue"}`)},
		{name: tools.NameCancel, args: json.RawMessage(`{"target_task_id":"main-task"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := a.validateMainSessionCapability(message.ToolCall{Name: tc.name, Args: tc.args}, a.SessionDir(), a.currentSessionEpoch(), map[string]struct{}{tc.name: {}}); err != nil {
				t.Fatalf("valid MainAgent-owned target rejected: %v", err)
			}
			var nestedArgs json.RawMessage
			if tc.name == tools.NameNotify {
				nestedArgs = json.RawMessage(`{"target_task_id":"nested-task","message":"Continue"}`)
			} else {
				nestedArgs = json.RawMessage(`{"target_task_id":"nested-task"}`)
			}
			err := a.validateMainSessionCapability(message.ToolCall{Name: tc.name, Args: nestedArgs}, a.SessionDir(), a.currentSessionEpoch(), map[string]struct{}{tc.name: {}})
			if err == nil || !strings.Contains(err.Error(), "target task") {
				t.Fatalf("nested target error = %v, want ownership denial", err)
			}
		})
	}
}

func TestMainSessionCapabilityGateRejectsCandidateAbsentFromOriginatingRequest(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.tools.Register(tools.ReadArtifactTool{})
	setMainCapabilityTaskRecord(a, &DurableTaskRecord{
		TaskID:           "task-ref",
		State:            string(SubAgentStateCompleted),
		ResumePolicy:     taskResumePolicyNotify,
		LastArtifactRefs: []tools.ArtifactRef{{ArtifactID: "7", RelPath: "artifacts/report.md"}},
	})
	turnCtx, turnCancel := context.WithCancel(context.Background())
	defer turnCancel()
	turn := &Turn{Ctx: turnCtx, Cancel: turnCancel}
	turn.setToolRequestBinding(toolRequestBinding{
		sessionDir:       a.SessionDir(),
		contentRoot:      a.ContentRoot(),
		sessionEpoch:     a.currentSessionEpoch(),
		visibleToolNames: map[string]struct{}{},
	})
	a.turn = turn

	_, err := a.toolExecutionPipeline().execute(context.Background(), message.ToolCall{
		ID:   "read-not-requested",
		Name: tools.NameReadArtifact,
		Args: json.RawMessage(`{"path":"artifacts/report.md"}`),
	})
	if err == nil || !strings.Contains(err.Error(), "originating request") {
		t.Fatalf("execution error = %v, want request-surface denial", err)
	}
}

func TestMainSessionLiveGateRejectsReadAfterSameSessionCapabilityDisappears(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.tools.Register(tools.ReadArtifactTool{})
	record := &DurableTaskRecord{
		TaskID:           "task-ref",
		State:            string(SubAgentStateIdle),
		ResumePolicy:     taskResumePolicyNotify,
		RuntimeParked:    true,
		LastArtifactRefs: []tools.ArtifactRef{{ArtifactID: "7", RelPath: "artifacts/report.md"}},
	}
	setMainCapabilityTaskRecord(a, record)
	turnCtx, turnCancel := context.WithCancel(context.Background())
	turn := &Turn{Ctx: turnCtx, Cancel: turnCancel}
	turn.setToolRequestBinding(toolRequestBinding{
		sessionDir:       a.SessionDir(),
		contentRoot:      a.ContentRoot(),
		sessionEpoch:     a.currentSessionEpoch(),
		visibleToolNames: map[string]struct{}{tools.NameReadArtifact: {}},
	})
	a.turn = turn
	pipeline := a.toolExecutionPipeline()
	deleteMainCapabilityTaskRecord(a, record.TaskID)

	call := message.ToolCall{ID: "read-expired", Name: tools.NameReadArtifact, Args: json.RawMessage(`{"path":"artifacts/report.md"}`)}
	for _, tc := range []struct {
		name string
		run  func(toolExecutionPipeline, message.ToolCall) (ToolExecutionResult, error)
	}{
		{
			name: "ordinary",
			run: func(p toolExecutionPipeline, call message.ToolCall) (ToolExecutionResult, error) {
				return p.execute(context.Background(), call)
			},
		},
		{
			name: "speculative",
			run: func(p toolExecutionPipeline, call message.ToolCall) (ToolExecutionResult, error) {
				return p.executeSpeculative(context.Background(), call)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.run(pipeline, call)
			if err == nil || !strings.Contains(err.Error(), "unavailable in the active session") {
				t.Fatalf("execution error = %v, want vanished-capability denial", err)
			}
		})
	}
}

func TestArtifactRefsFromSaveArtifactResultsRequireSuccessfulExactPair(t *testing.T) {
	const payload = `{"artifact_id":"3","id":"report","type":"research_report","rel_path":"artifacts/subagents/worker/task/report.md","path":"artifacts/subagents/worker/task/report.md","size_bytes":17,"sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`
	call := message.Message{
		Role: message.RoleAssistant,
		ToolCalls: []message.ToolCall{
			{ID: "call-1", Name: tools.NameSaveArtifact},
		},
	}
	success := message.Message{
		Role:        message.RoleTool,
		ToolCallID:  "call-1",
		ToolStatus:  string(message.ToolStatusSuccess),
		ToolPayload: payload,
	}
	for _, tc := range []struct {
		name     string
		messages []message.Message
		want     int
	}{
		{name: "matching successful SaveArtifact", messages: []message.Message{call, success}, want: 1},
		{name: "mismatched call ID", messages: []message.Message{call, {Role: message.RoleTool, ToolCallID: "call-2", ToolStatus: string(message.ToolStatusSuccess), ToolPayload: payload}}},
		{name: "call ID with surrounding whitespace", messages: []message.Message{call, {Role: message.RoleTool, ToolCallID: " call-1 ", ToolStatus: string(message.ToolStatusSuccess), ToolPayload: payload}}},
		{name: "non-exact assistant tool name", messages: []message.Message{{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: "call-1", Name: " SaveArtifact "}}}, success}},
		{name: "failed result", messages: []message.Message{call, {Role: message.RoleTool, ToolCallID: "call-1", ToolStatus: string(message.ToolStatusError), ToolPayload: payload}}},
		{name: "malformed JSON", messages: []message.Message{call, {Role: message.RoleTool, ToolCallID: "call-1", ToolStatus: string(message.ToolStatusSuccess), ToolPayload: `{"id":`}}},
		{name: "other tool with similar JSON", messages: []message.Message{{Role: message.RoleAssistant, ToolCalls: []message.ToolCall{{ID: "call-1", Name: tools.NameQuestion}}}, success}},
		{name: "duplicate call ID", messages: []message.Message{call, call, success}},
		{name: "duplicate result ID", messages: []message.Message{call, success, success}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := len(artifactIDsForRequest(tc.messages, map[string]struct{}{tools.NameReadArtifact: {}}, nil)); got != tc.want {
				t.Fatalf("artifactIDsForRequest() returned %d refs, want %d", got, tc.want)
			}
		})
	}
}

// A render asks for the session capabilities on every frame. The transcript
// scan must run once per history version: after an append, after a rewrite
// that keeps the message count, and for another manager.
func TestHistoryFlagMemoRecomputesOnlyWhenHistoryChanges(t *testing.T) {
	manager := ctxmgr.NewManager(8192, 0)
	var memo historyFlagMemo
	scans := 0
	derive := func(*ctxmgr.Manager) bool {
		scans++
		return scans%2 == 1
	}
	if !memo.get(manager, derive) || scans != 1 {
		t.Fatalf("first read: scans=%d, want one scan and the derived value", scans)
	}
	if !memo.get(manager, derive) || scans != 1 {
		t.Fatalf("unchanged history: scans=%d, want the memoized value", scans)
	}
	manager.Append(message.Message{Role: message.RoleUser, Content: "sample"})
	if memo.get(manager, derive) || scans != 2 {
		t.Fatalf("append: scans=%d, want a rescan", scans)
	}
	manager.DropLastMessages(1)
	manager.Append(message.Message{Role: message.RoleUser, Content: "other"})
	if !memo.get(manager, derive) || scans != 3 {
		t.Fatalf("rewrite that keeps the message count: scans=%d, want a rescan", scans)
	}
	manager.RestoreMessages([]message.Message{{Role: message.RoleUser, Content: "restored"}})
	if memo.get(manager, derive) || scans != 4 {
		t.Fatalf("restore: scans=%d, want a rescan", scans)
	}
	other := ctxmgr.NewManager(8192, 0)
	other.RestoreMessages([]message.Message{{Role: message.RoleUser, Content: "restored"}})
	if !memo.get(other, derive) || scans != 5 {
		t.Fatalf("other manager with the same version: scans=%d, want a rescan", scans)
	}
}

func TestMainSessionCapabilityReadArtifactFollowsTranscriptHistory(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	registerMainSessionCapabilityCandidates(a)
	assertReadArtifact := func(want bool) {
		t.Helper()
		if got := hasToolDefinition(a.mainLLMToolDefinitions(), tools.NameReadArtifact); got != want {
			t.Fatalf("read_artifact visible = %t, want %t", got, want)
		}
	}
	mailbox := message.Message{
		Role:    message.RoleUser,
		Mailbox: &message.MailboxMetadata{ArtifactRefs: json.RawMessage(`[{"artifact_id":"9","rel_path":"artifacts/report.md"}]`)},
	}

	assertReadArtifact(false)
	a.ctxMgr.Append(mailbox)
	assertReadArtifact(true)
	a.ctxMgr.DropLastMessages(1)
	a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "sample"})
	assertReadArtifact(false)
	a.ctxMgr.RestoreMessages([]message.Message{mailbox})
	assertReadArtifact(true)
}

// Repeated renders must not copy the transcript or the task records: with a
// long transcript, many tasks and an archive, one decision allocates a
// constant amount.
func TestMainSessionToolCapabilitiesStayCheapOnRepeatedRenders(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	registerMainSessionCapabilityCandidates(a)
	for range 500 {
		a.ctxMgr.Append(message.Message{Role: message.RoleUser, Content: "sample message body"})
	}
	for i := range 8 {
		setMainCapabilityTaskRecord(a, &DurableTaskRecord{
			TaskID:           fmt.Sprintf("task-live-%d", i),
			State:            string(SubAgentStateIdle),
			ResumePolicy:     taskResumePolicyNotify,
			RuntimeParked:    true,
			LastArtifactRefs: []tools.ArtifactRef{{ArtifactID: "7", ID: "artifact-1", RelPath: "artifacts/report.md"}},
		})
	}
	archived := make([]*DurableTaskRecord, 0, 64)
	for i := range 64 {
		archived = append(archived, &DurableTaskRecord{
			TaskID:           fmt.Sprintf("task-archived-%d", i),
			State:            string(SubAgentStateCompleted),
			ResumePolicy:     taskResumePolicyNotify,
			LastArtifactRefs: []tools.ArtifactRef{{ArtifactID: "7", ID: "artifact-1", RelPath: "artifacts/report.md"}},
		})
	}
	if err := appendTaskArchive(a.SessionDir(), archived); err != nil {
		t.Fatalf("append archived tasks: %v", err)
	}
	visible := a.mainVisibleCatalogTools()
	a.mainSessionToolCapabilities(visible)

	allocs := testing.AllocsPerRun(20, func() { a.mainSessionToolCapabilities(visible) })
	if allocs > 8 {
		t.Fatalf("one decision allocates %.0f times, want at most 8", allocs)
	}
	for _, taskID := range []string{"task-live-0", "task-archived-63"} {
		args := json.RawMessage(`{"target_task_id":"` + taskID + `"}`)
		allocs := testing.AllocsPerRun(20, func() {
			if !a.mainTaskCapabilityForCall(args, a.mainTaskFactsAllowNotify) {
				t.Fatalf("notify rejected for %s", taskID)
			}
		})
		if allocs > 20 {
			t.Errorf("target check for %s allocates %.0f times, want at most 20", taskID, allocs)
		}
	}
}

func toolDefinitionNamesList(defs []message.ToolDefinition) []string {
	names := make([]string, len(defs))
	for i, def := range defs {
		names[i] = def.Name
	}
	return names
}
