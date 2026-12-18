package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
	"github.com/keakon/chord/internal/externalsupervisor"
	"github.com/keakon/chord/internal/hook"
	"github.com/keakon/chord/internal/llm"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/permission/rulesuggest"
	"github.com/keakon/chord/internal/recovery"
	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/workflow"
)

func startWorkflowTestLoop(t *testing.T, a *MainAgent) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, ctx.Err()) {
				t.Error(err)
			}
		case <-time.After(2 * time.Second):
			t.Error("MainAgent event loop did not stop")
		}
	})
	return ctx
}

func dispatchWorkflowTestEvent(t *testing.T, a *MainAgent, kind string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	for {
		evt, err := a.nextEvent(ctx)
		if err != nil {
			t.Fatalf("wait for %s: %v", kind, err)
		}
		a.dispatch(evt)
		if evt.Type == kind {
			return
		}
	}
}

func TestStartSavedWorkflowAfterRestoreWakesParentOnChildResult(t *testing.T) {
	a, _ := scenarioAgent(t, scriptedStreamCall{resp: &message.Response{Content: "Result noted", StopReason: "stop"}})
	configureNestedDelegationTestRuntime(a, 2)
	a.agentConfigs["leaf"] = &config.AgentConfig{
		Name: "leaf", Mode: config.AgentModeSubAgent,
		Models: map[string][]string{"default": {"sample/leaf-model"}},
	}
	a.rebuildCachedSubAgents()
	a.ruleset = permission.Ruleset{{Permission: "*", Pattern: "*", Action: permission.ActionAllow}}
	a.tools.Register(tools.NewDelegateTool(a))
	catalog := &workflow.Catalog{GlobalDir: t.TempDir()}
	a.SetWorkflowCatalog(catalog)
	def := &workflow.Definition{Version: 1, Name: "nested-check", Nodes: []workflow.Node{
		{ID: "check", Agent: "worker", Prompt: "Delegate the check and report the result."},
	}}
	if err := catalog.Save("global", def.Name, def, false); err != nil {
		t.Fatal(err)
	}
	parent := &blockingStreamProvider{calls: []scriptedStreamCall{
		{resp: &message.Response{StopReason: "tool_use", ToolCalls: []message.ToolCall{{
			ID: "delegate-leaf", Name: tools.NameDelegate, Args: json.RawMessage(`{"agent_type":"leaf","description":"Check the sample"}`),
		}}}},
		{resp: &message.Response{StopReason: "stop", Content: "Waiting for the child result."}},
		{resp: &message.Response{StopReason: "tool_use", ToolCalls: []message.ToolCall{{
			ID: "complete-check", Name: tools.NameComplete, Args: json.RawMessage(`{"summary":"Check complete"}`),
		}}}},
	}}
	leaf := &blockingStreamProvider{
		streamedCh: make(chan struct{}), releaseCh: make(chan struct{}),
		calls: []scriptedStreamCall{{holdAfterStreams: true, resp: &message.Response{
			StopReason: "tool_use", ToolCalls: []message.ToolCall{{
				ID: "complete-leaf", Name: tools.NameComplete, Args: json.RawMessage(`{"summary":"Sample verified"}`),
			}},
		}}},
	}
	a.SetLLMFactory(func(_ string, refs []string, _ string) (*llm.Client, error) {
		if slices.Contains(refs, "sample/leaf-model") {
			return testLLMClientWithProvider(leaf), nil
		}
		return testLLMClientWithProvider(parent), nil
	})
	persistRestorableSession(t, a.SessionDir())
	if err := a.RestoreSessionAtStartup(); err != nil {
		t.Fatal(err)
	}
	prepareMainRequestDirectoryFixture(t, a)
	ctx := startWorkflowTestLoop(t, a)
	t.Cleanup(a.cancel)
	runID, err := a.StartSavedWorkflow(def.Name)
	if err != nil {
		t.Fatal(err)
	}
	childReleased := false
	for {
		select {
		case evt, ok := <-a.Events():
			if !ok {
				t.Fatal("event loop stopped before workflow completion")
			}
			changed, ok := evt.(WorkflowRunChangedEvent)
			if !ok || changed.Progress.RunID != runID {
				continue
			}
			if !childReleased && changed.Progress.NeedsResume == 1 {
				close(leaf.releaseCh)
				childReleased = true
			}
			if !changed.Progress.Terminal() {
				continue
			}
			if !childReleased || changed.Progress.Status != workflow.RunStatusSucceeded {
				t.Fatalf("workflow did not complete after the child woke its parent: %+v", changed.Progress)
			}
			requests, _ := parent.snapshot()
			if len(requests) != 3 || !slices.ContainsFunc(requests[2], func(m message.Message) bool {
				return m.Mailbox != nil && strings.Contains(m.Content, "Sample verified")
			}) {
				t.Fatalf("parent did not receive child result in its resumed request: %+v", requests)
			}
			return
		case <-ctx.Done():
			t.Fatalf("workflow did not finish: %+v", a.workflowEngine.Snapshot(runID))
		}
	}
}

func TestStartSavedWorkflowFailureKeepsMailboxRestoreHold(t *testing.T) {
	for _, tc := range []struct {
		name, wantError string
		approved        bool
	}{
		{name: "confirmation denied", wantError: "not confirmed"},
		{name: "run write failed", wantError: "persist workflow run", approved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestMainAgent(t, t.TempDir())
			configureNestedDelegationTestRuntime(a, 1)
			a.rebuildCachedSubAgents()
			a.ruleset = permission.Ruleset{
				{Permission: tools.NameDelegate, Pattern: "*", Action: permission.ActionAllow},
				{Permission: tools.NameWorkflow, Pattern: "*", Action: permission.ActionAsk},
			}
			a.confirmFn = func(context.Context, string, string, []string, []string, []permission.Rule, []permission.Rule) (ConfirmResponse, error) {
				return ConfirmResponse{Approved: tc.approved}, nil
			}
			catalog := &workflow.Catalog{GlobalDir: t.TempDir()}
			a.SetWorkflowCatalog(catalog)
			def := &workflow.Definition{Version: 1, Name: "sample-check", Nodes: []workflow.Node{
				{ID: "check", Agent: "worker", Prompt: "Check the sample."},
			}}
			if err := catalog.Save("global", def.Name, def, false); err != nil {
				t.Fatal(err)
			}
			persistRestorableSession(t, a.SessionDir())
			if err := a.RestoreSessionAtStartup(); err != nil {
				t.Fatal(err)
			}
			if tc.approved {
				if err := os.WriteFile(filepath.Join(a.SessionDir(), "workflows"), []byte("blocked"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			startWorkflowTestLoop(t, a)
			if id, err := a.StartSavedWorkflow(def.Name); id != "" || err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("StartSavedWorkflow = %q, %v; want %q error", id, err, tc.wantError)
			}
			if !a.mailboxDeliveryPaused.Load() || a.currentTurn() != nil {
				t.Fatal("failed workflow start released the mailbox restore hold")
			}
		})
	}
}

func TestWorkflowSwitchChangesRunDirectory(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	old, next := a.SessionDir(), t.TempDir()
	for dir, id := range map[string]string{old: "run-A", next: "run-B"} {
		if err := workflow.SaveRun(dir, &workflow.RunRecord{
			RunID: id, Status: workflow.RunStatusFailed,
			Definition: &workflow.Definition{}, Nodes: map[string]*workflow.NodeRun{},
		}); err != nil {
			t.Fatal(err)
		}
	}
	runs, err := workflow.LoadRuns(next)
	if err != nil {
		t.Fatal(err)
	}
	a.activateLoadedSession(&loadedSessionState{SessionPath: next, WorkflowRuns: runs})
	if a.workflowEngine.Snapshot("run-A") != nil || a.workflowEngine.Snapshot("run-B") == nil {
		t.Fatal("wrong restored session")
	}
	a.installSessionTarget(t.TempDir())
	if a.workflowEngine.Snapshot("run-B") != nil {
		t.Fatal("new session inherited the old run")
	}
}

func TestWorkflowNodePoolAdmission(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 1)
	cfg := a.agentConfigs["worker"]
	cfg.Models["deep"] = []string{"sample/deep", "sample/deep-fallback"}
	a.rebuildCachedSubAgents()
	a.ruleset = permission.Ruleset{{Permission: tools.NameDelegate, Pattern: "worker", Action: permission.ActionAllow}}
	a.SetWorkflowCatalog(&workflow.Catalog{GlobalDir: t.TempDir()})
	before := a.effectiveSubAgentModels(cfg)
	var refs []string
	a.llmFactory = func(_ string, models []string, _ string) (*llm.Client, error) {
		refs = slices.Clone(models)
		return newTestLLMClient(), nil
	}
	plan := &workflow.Definition{Name: "review", Nodes: []workflow.Node{
		{ID: "quick", Agent: "worker", Prompt: "read"},
		{ID: "verify", Agent: "worker", ModelPool: "not-allowed", Prompt: "verify"},
	}}
	if id, err := a.workflowEngine.CreateRun(plan, nil); err == nil || refs != nil || id != "" {
		t.Fatalf("invalid pool admitted: %v, %v", err, refs)
	}
	h, err := a.workflowAdapter.StartTask(context.Background(), workflow.StartTaskRequest{AgentType: "worker", Description: "inspect", ModelPool: "deep", SemanticKey: "chordwf:example:inspect:1:worker"})
	if err != nil || h.TaskID == "" {
		t.Fatalf("admission: %+v, %v", h, err)
	}
	if !slices.Equal(refs, cfg.Models["deep"]) || !slices.Equal(before, a.effectiveSubAgentModels(cfg)) {
		t.Fatalf("wrong routing: %v", refs)
	}
	if rec := a.taskRecordByTaskID(h.TaskID); rec == nil || rec.ModelPool != "deep" {
		t.Fatalf("pool not retained: %+v", rec)
	}
}

func TestWorkflowCancelToolPermissions(t *testing.T) {
	const cancelArgs = `{"action":"cancel","run_id":"wf","reason":"stop"}`
	const statusArgs = `{"action":"status","run_id":"wf"}`
	for _, tc := range []struct {
		name, rules, args, edited string
		yolo, unattended, rewrite bool
		approve, cancelled        bool
		confirms                  int
		wantErr                   error
		askTools                  []string
		askPatterns               []string
	}{
		{name: "explicit deny", rules: "cancel: deny", wantErr: errToolPermissionDenied},
		{name: "delegate disabled", rules: "delegate: deny\ncancel: allow", wantErr: errToolPermissionDenied},
		{name: "allowlist default", rules: "'*': deny\ndelegate: allow", wantErr: errToolPermissionDenied},
		{name: "workflow denied", rules: "workflow: deny\ncancel: allow", wantErr: errToolPermissionDenied},
		{name: "allow", rules: "cancel: allow", cancelled: true},
		{name: "approve", rules: "cancel: ask", approve: true, cancelled: true, confirms: 1, askTools: []string{tools.NameCancel}, askPatterns: []string{tools.NameCancel}},
		{name: "reject", rules: "cancel: ask", confirms: 1, wantErr: errToolRejectedByUser, askTools: []string{tools.NameCancel}, askPatterns: []string{tools.NameCancel}},
		{name: "wildcard cancel ask", rules: "'*': ask", approve: true, cancelled: true, confirms: 1, askTools: []string{tools.NameCancel}, askPatterns: []string{"*"}},
		{name: "overlapping glob asks only for workflow", rules: "'*l*': {state: ask}\ncancel: allow", approve: true, cancelled: true, confirms: 1, askTools: []string{tools.NameWorkflow}, askPatterns: []string{"*l*"}},
		{name: "overlapping glob asks only for cancel", rules: "'*l*': ask\nworkflow: allow", approve: true, cancelled: true, confirms: 1, askTools: []string{tools.NameCancel}, askPatterns: []string{"*l*"}},
		{name: "overlapping glob asks for both", rules: "'*l*': ask", approve: true, cancelled: true, confirms: 1,
			askTools: []string{tools.NameWorkflow, tools.NameCancel}, askPatterns: []string{"*l*", "*l*"}},
		{name: "unattended", rules: "cancel: ask", unattended: true, wantErr: errToolAskPolicyDenied},
		{name: "YOLO relaxes ask", rules: "cancel: ask", yolo: true, cancelled: true},
		{name: "YOLO retains deny", rules: "cancel: deny", yolo: true, wantErr: errToolPermissionDenied},
		{name: "status keeps its own permission", rules: "cancel: deny", args: statusArgs},
		{name: "schema strips unknown action key", rules: "cancel: deny", args: `{"Action":"cancel","action":"status","run_id":"wf"}`},
		{name: "last action matches execution", rules: "cancel: deny", args: `{"action":"status","action":"cancel","run_id":"wf"}`, wantErr: errToolPermissionDenied},
		{name: "edit to denied cancel", rules: "workflow: ask\ncancel: deny", args: statusArgs, edited: cancelArgs, approve: true, confirms: 1, wantErr: errEditedArgsPermissionDeny, askTools: []string{tools.NameWorkflow}, askPatterns: []string{tools.NameWorkflow}},
		{name: "edit to unapproved cancel", rules: "workflow: ask\ncancel: ask", args: statusArgs, edited: cancelArgs, approve: true, confirms: 1, wantErr: errToolRequiresConfirmation, askTools: []string{tools.NameWorkflow}, askPatterns: []string{tools.NameWorkflow}},
		{name: "hook rewrites to cancel", rules: "cancel: deny", args: statusArgs, rewrite: true, wantErr: errToolPermissionDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestMainAgent(t, t.TempDir())
			a.ruleset = permissionRuleset(t, tc.rules)
			a.SetInitialYoloMode(tc.yolo)
			a.tools.Register(workflow.NewWorkflowTool(a))
			s := newControllableTestSubAgent(t, a, "adhoc-2")
			run := &workflow.RunRecord{
				RunID: "wf", Status: workflow.RunStatusRunning,
				Definition: &workflow.Definition{Nodes: []workflow.Node{{ID: "n"}}},
				Nodes:      map[string]*workflow.NodeRun{"n": {ID: "n", TaskID: s.taskID, Status: workflow.NodeStatusRunning}},
			}
			if err := workflow.SaveRun(a.sessionDir, run); err != nil {
				t.Fatal(err)
			}
			if err := a.workflowEngine.RestoreRuns(workflow.LoadRuns(a.sessionDir)); err != nil {
				t.Fatal(err)
			}
			confirms := 0
			a.SetConfirmFunc(func(_ context.Context, name, args string, _, _ []string, matched, _ []permission.Rule) (ConfirmResponse, error) {
				confirms++
				if name != tools.NameWorkflow {
					t.Errorf("confirmation tool = %q, want workflow", name)
				}
				var toolsMatched, patternsMatched []string
				for _, rule := range matched {
					toolsMatched = append(toolsMatched, rule.MatchedTool)
					patternsMatched = append(patternsMatched, rule.Permission)
				}
				if !slices.Equal(toolsMatched, tc.askTools) || !slices.Equal(patternsMatched, tc.askPatterns) {
					t.Errorf("matched rules = %v, want tools %v from patterns %v", matched, tc.askTools, tc.askPatterns)
				}
				var suggested []string
				withSuggestions := slices.Clone(a.ruleset)
				for _, candidate := range rulesuggest.Suggest(name, args, nil, matched, permission.PathScope{}) {
					if !candidate.Default || candidate.Pattern != "*" {
						t.Errorf("unexpected suggestion: %+v", candidate)
					}
					suggested = append(suggested, candidate.Tool)
					withSuggestions = append(withSuggestions, permission.Rule{Permission: candidate.Tool, Pattern: candidate.Pattern, Action: permission.ActionAllow})
				}
				if !slices.Equal(suggested, tc.askTools) {
					t.Errorf("suggested tools = %v, want %v", suggested, tc.askTools)
				}
				if decision := evaluateToolPermissionInDir(withSuggestions, name, json.RawMessage(args), permission.PathScope{}); decision.Action != permission.ActionAllow {
					t.Errorf("same call with suggested permissions = %s, want allow", decision.Action)
				}
				return ConfirmResponse{Approved: tc.approve, FinalArgsJSON: tc.edited}, nil
			})
			ctx := startWorkflowTestLoop(t, a)
			p := a.toolExecutionPipeline()
			p.denyToolAsks = tc.unattended
			if tc.rewrite {
				p.fireHook = func(context.Context, string, uint64, string, map[string]any) (*hook.Result, error) {
					return &hook.Result{Action: hook.ActionModify, Data: map[string]any{"args": json.RawMessage(cancelArgs)}}, nil
				}
			}
			args := tc.args
			if args == "" {
				args = cancelArgs
			}
			result, err := p.execute(ctx, message.ToolCall{ID: "workflow", Name: tools.NameWorkflow, Args: json.RawMessage(args)})
			if !errors.Is(err, tc.wantErr) || confirms != tc.confirms {
				t.Fatalf("tool error = %v, confirmations = %d; want %v, %d", err, confirms, tc.wantErr, tc.confirms)
			}
			wantStatus := workflow.RunStatusRunning
			if tc.cancelled {
				wantStatus = workflow.RunStatusCancelled
			}
			if got := a.workflowEngine.Snapshot("wf").Status; got != wantStatus || (s.State() == SubAgentStateCancelled) != tc.cancelled {
				t.Fatalf("run = %s, worker = %s; want run = %s", got, s.State(), wantStatus)
			}
			if tc.wantErr != nil && result.ExecutionStarted {
				t.Fatal("a refused call reached workflow execution")
			}
		})
	}
}

func TestWorkflowAuthorization(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 1)
	a.rebuildCachedSubAgents()
	a.ruleset = permission.Ruleset{{Permission: tools.NameDelegate, Pattern: "worker", Action: permission.ActionAsk}}
	dir := t.TempDir()
	a.SetWorkflowCatalog(&workflow.Catalog{GlobalDir: dir})
	d := &workflow.Definition{Version: 1, Name: "check", Nodes: []workflow.Node{{ID: "n", Agent: "worker", Prompt: "inspect"}}}
	asked := make(chan string, 2)
	a.SetConfirmFunc(func(_ context.Context, tool, args string, _, _ []string, _, _ []permission.Rule) (ConfirmResponse, error) {
		asked <- tool
		return ConfirmResponse{}, nil
	})
	if err := a.SaveWorkflow(context.Background(), "global", "check", d, true); err == nil {
		t.Fatal("save allowed after refusal")
	}
	if _, err := os.Stat(filepath.Join(dir, "check.yaml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	select {
	case tool := <-asked:
		if tool != tools.NameWorkflow {
			t.Fatal("wrong save confirmation")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for save confirmation")
	}
	loopCtx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = a.Run(loopCtx) }()
	defer func() { stop(); <-done }()
	ctx, timeout := context.WithTimeout(loopCtx, 3*time.Second)
	defer timeout()
	r, err := a.RunWorkflow(ctx, d, nil)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case tool := <-asked:
		if tool != tools.NameDelegate {
			t.Fatal(tool)
		}
	case <-ctx.Done():
		t.Fatal("no delegation confirmation")
	}
	for r.Status == workflow.RunStatusRunning {
		r, err = a.WorkflowStatus(ctx, r.RunID)
		if err != nil {
			t.Fatal(err)
		}
	}
	if r.Status != workflow.RunStatusFailed || r.Nodes["n"].TaskID != "" {
		t.Fatalf("refused node admitted: %+v", r)
	}
}

func TestWorkflowToolUsesMainRuntimeIdentity(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 1)
	a.rebuildCachedSubAgents()
	a.ruleset = permission.Ruleset{{Permission: tools.NameDelegate, Pattern: "worker", Action: permission.ActionAllow}}
	a.SetWorkflowCatalog(&workflow.Catalog{GlobalDir: t.TempDir()})
	tool := workflow.NewWorkflowTool(a)
	a.tools.Register(tool)
	if err := workflow.SaveRun(a.sessionDir, &workflow.RunRecord{
		RunID: "wf", Status: workflow.RunStatusSucceeded,
		Definition: &workflow.Definition{}, Nodes: map[string]*workflow.NodeRun{},
	}); err != nil {
		t.Fatal(err)
	}
	a.restoreWorkflowRuns(workflow.LoadRuns(a.sessionDir))

	args := json.RawMessage(`{"action":"status","run_id":"wf"}`)
	for _, id := range []string{"", "worker-1"} {
		if _, err := tool.Execute(tools.WithAgentID(t.Context(), id), args); err == nil || !strings.Contains(err.Error(), "only available to the main agent") {
			t.Fatalf("caller %q: got %v, want main-agent-only refusal", id, err)
		}
	}
	ctx := startWorkflowTestLoop(t, a)
	result, err := a.executeToolCall(ctx, message.ToolCall{ID: "workflow-status", Name: tools.NameWorkflow, Args: args})
	if err != nil {
		t.Fatal(err)
	}
	var handle workflow.WorkflowHandle
	if err := json.Unmarshal([]byte(result.Result), &handle); err != nil {
		t.Fatal(err)
	}
	if handle.RunID != "wf" || handle.Status != workflow.RunStatusSucceeded {
		t.Fatalf("status from main tool pipeline: %+v", handle)
	}
}

func TestWorkflowTerminalRequiresDurableSettlement(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	task := "adhoc-2"
	r := &workflow.RunRecord{RunID: "wf", Definition: &workflow.Definition{Nodes: []workflow.Node{{ID: "n"}}}, Status: workflow.RunStatusRunning, Nodes: map[string]*workflow.NodeRun{"n": {ID: "n", TaskID: task, Status: workflow.NodeStatusRunning}}}
	if err := workflow.SaveRun(a.sessionDir, r); err != nil {
		t.Fatal(err)
	}
	if err := a.workflowEngine.RestoreRuns(workflow.LoadRuns(a.sessionDir)); err != nil {
		t.Fatal(err)
	}
	a.subs.taskRecords[task] = &DurableTaskRecord{TaskID: task, Attempt: 1, State: "completed"}
	a.subs.settlements[taskAttemptKey{TaskID: task, Attempt: 1}] = &TaskSettlement{TaskID: task, Attempt: 1, Outcome: "completed"}
	ref := workflow.TaskRef{TaskID: task}
	state, err := a.workflowTaskState(ref, false)
	if err != nil || state.State != "" {
		t.Fatalf("projected volatile outcome: %+v, %v", state, err)
	}
	if err := a.workflowEngine.ObserveTask(state); err != nil {
		t.Fatal(err)
	}
	if a.workflowEngine.Snapshot("wf").Status != workflow.RunStatusRunning {
		t.Fatal("advanced on volatile settlement")
	}
	a.subs.taskRecords[task].SettlementDurable = true
	a.sessionEpoch++
	a.handleWorkflowTaskChangedEvent(workflowTaskEvent{ref: ref, epoch: a.sessionEpoch - 1})
	if a.workflowEngine.Snapshot("wf").Status != workflow.RunStatusRunning {
		t.Fatal("advanced on a task notification from another session")
	}
	a.handleWorkflowTaskChangedEvent(workflowTaskEvent{ref: ref, epoch: a.sessionEpoch})
	if a.workflowEngine.Snapshot("wf").Status != workflow.RunStatusSucceeded {
		t.Fatal("ignored durable settlement")
	}
}

func TestWorkflowResultReadFailureRemainsRetryable(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	task := "adhoc-result"
	ref := workflow.TaskRef{TaskID: task}
	a.subs.mu.Lock()
	a.subs.taskRecords[task] = &DurableTaskRecord{
		TaskID: task, Attempt: workflowTaskAttempt, State: string(SubAgentStateCompleted), SettlementDurable: true,
	}
	a.subs.settlements[taskAttemptKey{TaskID: task, Attempt: workflowTaskAttempt}] = &TaskSettlement{
		TaskID: task, Attempt: workflowTaskAttempt, Outcome: string(SubAgentStateCompleted),
		ResultRef: &tools.ResultRef{ID: "result", ResultType: "json", RelPath: "results/missing.json"},
	}
	a.subs.mu.Unlock()

	state, err := a.workflowTaskState(ref, false)
	if err == nil {
		t.Fatal("missing durable result did not request a retry")
	}
	if state.State != string(SubAgentStateCompleted) {
		t.Fatalf("worker terminal state = %q, want completed", state.State)
	}
}

func TestWorkflowTerminalPersistenceFailureRetries(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	task := "adhoc-2"
	r := &workflow.RunRecord{
		RunID: "wf", Status: workflow.RunStatusRunning,
		Definition: &workflow.Definition{Nodes: []workflow.Node{{ID: "n"}}},
		Nodes:      map[string]*workflow.NodeRun{"n": {ID: "n", TaskID: task, Status: workflow.NodeStatusRunning}},
	}
	if err := workflow.SaveRun(a.sessionDir, r); err != nil {
		t.Fatal(err)
	}
	if err := a.workflowEngine.RestoreRuns(workflow.LoadRuns(a.sessionDir)); err != nil {
		t.Fatal(err)
	}
	a.subs.mu.Lock()
	a.subs.taskRecords[task] = &DurableTaskRecord{TaskID: task, Attempt: 1, State: "completed", SettlementDurable: true}
	a.subs.settlements[taskAttemptKey{TaskID: task, Attempt: 1}] = &TaskSettlement{TaskID: task, Attempt: 1, Outcome: "completed"}
	a.subs.mu.Unlock()

	runsDir := filepath.Join(a.sessionDir, "workflows")
	backupDir := filepath.Join(a.sessionDir, "workflows.backup")
	if err := os.Rename(runsDir, backupDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runsDir, []byte("blocked"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.handleWorkflowTaskChangedEvent(workflowTaskEvent{ref: workflow.TaskRef{TaskID: task}, epoch: a.sessionEpoch})
	if got := a.workflowEngine.Snapshot("wf").Status; got != workflow.RunStatusRunning {
		t.Fatalf("run status after failed persistence = %s, want running", got)
	}
	if err := os.Remove(runsDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(backupDir, runsDir); err != nil {
		t.Fatal(err)
	}

	loopCtx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = a.Run(loopCtx) }()
	defer func() { stop(); <-done }()
	deadline := time.NewTimer(4 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if got := a.workflowEngine.Snapshot("wf").Status; got == workflow.RunStatusSucceeded {
			return
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatalf("workflow did not advance after retry; snapshot: %+v", a.workflowEngine.Snapshot("wf"))
		}
	}
}

func TestWorkflowGlobalRuntimeLimitIsRetryable(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 1)
	a.rebuildCachedSubAgents()
	a.ruleset = permission.Ruleset{{Permission: tools.NameDelegate, Pattern: "worker", Action: permission.ActionAllow}}
	a.SetWorkflowCatalog(&workflow.Catalog{GlobalDir: t.TempDir()})
	for len(a.sem) < cap(a.sem) {
		a.sem <- struct{}{}
	}
	defer func() {
		for len(a.sem) > 0 {
			<-a.sem
		}
	}()
	handle, err := a.workflowAdapter.StartTask(context.Background(), workflow.StartTaskRequest{AgentType: "worker", Description: "read", SemanticKey: "chordwf:test:n:1:worker"})
	if err != nil || handle.Status != "child_limit_reached" {
		t.Fatalf("busy runtime: %+v, %v", handle, err)
	}
}

func TestWorkflowReconcileRetriesJournalFailureWithoutBlockingOtherRuns(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	a.SetWorkflowCatalog(&workflow.Catalog{GlobalDir: t.TempDir()})
	const taskID, key = "task-inspect", "chordwf:run-A:inspect:1:worker"
	for _, run := range []*workflow.RunRecord{
		{
			RunID: "run-A", Status: workflow.RunStatusRunning,
			Definition: &workflow.Definition{Nodes: []workflow.Node{{ID: "inspect"}}},
			Nodes: map[string]*workflow.NodeRun{"inspect": {
				ID: "inspect", TaskID: taskID, SemanticKey: key, Status: workflow.NodeStatusRunning,
			}},
		},
		{
			RunID: "run-B", Status: workflow.RunStatusRunning,
			Definition: &workflow.Definition{Nodes: []workflow.Node{{
				ID: "inspect", When: &workflow.InputSource{From: "inputs", Path: "/enabled"},
			}}},
			Nodes:  map[string]*workflow.NodeRun{"inspect": {ID: "inspect", Status: workflow.NodeStatusPending}},
			Inputs: map[string]json.RawMessage{"enabled": json.RawMessage(`false`)},
		},
	} {
		if err := workflow.SaveRun(a.sessionDir, run); err != nil {
			t.Fatal(err)
		}
	}
	a.restoreWorkflowRuns(workflow.LoadRuns(a.sessionDir))
	a.setTaskRecords(map[string]*DurableTaskRecord{taskID: {
		TaskID: taskID, Attempt: 1, SemanticTaskKey: key, RuntimeParked: true, State: string(SubAgentStateRunning),
	}})
	journal := taskSettlementJournalPath(a.sessionDir)
	if err := os.MkdirAll(journal, 0o700); err != nil {
		t.Fatal(err)
	}
	if outcome := a.settleDetachedTerminalTask(taskID, SubAgentStateCompleted, "done", "done"); outcome != SubAgentStateCompleted {
		t.Fatalf("settled as %q", outcome)
	}
	if rec := a.taskRecordByTaskID(taskID); rec.SettlementDurable || rec.LatestSettlement == nil {
		t.Fatalf("expected only a volatile settlement: %+v", rec)
	}
	ctx := startWorkflowTestLoop(t, a)
	runA, err := a.WorkflowStatus(ctx, "run-A")
	if err != nil {
		t.Fatal(err)
	}
	if got := runA.Nodes["inspect"].Status; got != workflow.NodeStatusRunning {
		t.Fatalf("degraded settlement advanced node to %s", got)
	}
	runB, err := a.WorkflowStatus(ctx, "run-B")
	if err != nil {
		t.Fatal(err)
	}
	if got := runB.Nodes["inspect"].Status; got != workflow.NodeStatusSkipped {
		t.Fatalf("independent run node = %s, want skipped after evaluating condition", got)
	}
	if err := os.Remove(journal); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case evt, ok := <-a.Events():
			if !ok {
				t.Fatal("event loop stopped before repairing the settlement")
			}
			progress, ok := evt.(WorkflowRunChangedEvent)
			if !ok || progress.Progress.RunID != "run-A" || !progress.Progress.Terminal() {
				continue
			}
			if progress.Progress.Status != workflow.RunStatusSucceeded {
				t.Fatalf("run settled as %s", progress.Progress.Status)
			}
			if rec := a.taskRecordByTaskID(taskID); !rec.SettlementDurable || rec.Attempt != 1 {
				t.Fatalf("work did not settle on the original attempt: %+v", rec)
			}
			settlements, err := loadTaskSettlements(a.sessionDir)
			if err != nil || settlements[taskAttemptKey{TaskID: taskID, Attempt: 1}] == nil {
				t.Fatalf("no repaired settlement on disk: %v", err)
			}
			return
		case <-ctx.Done():
			t.Fatalf("run did not settle after journal became writable: %v", ctx.Err())
		}
	}
}

func TestWorkflowRestoredParkedTaskResumesOriginalAttempt(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 1)
	a.rebuildCachedSubAgents()
	a.SetWorkflowCatalog(&workflow.Catalog{GlobalDir: t.TempDir()})
	capture, captureErr := a.workflowAdapter.ResolveAgentSnapshot("worker", "")
	if captureErr != nil {
		t.Fatal(captureErr)
	}
	const taskID, key = "task-inspect", "chordwf:wf:inspect:1:worker"
	if err := workflow.SaveRun(a.sessionDir, &workflow.RunRecord{
		RunID: "wf", Status: workflow.RunStatusRunning,
		Definition: &workflow.Definition{Nodes: []workflow.Node{{ID: "inspect", Agent: "worker"}}},
		Agents:     map[string]workflow.AgentCapture{"worker": capture},
		Nodes: map[string]*workflow.NodeRun{"inspect": {
			ID: "inspect", Agent: "worker", TaskID: taskID, SemanticKey: key, Status: workflow.NodeStatusRunning,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	record := &DurableTaskRecord{
		TaskID: taskID, Attempt: 1, AgentDefName: "worker", TaskDesc: "Inspect the sample",
		SemanticTaskKey: key, RuntimeParked: true, State: string(SubAgentStateRunning),
	}
	a.setTaskRecords(map[string]*DurableTaskRecord{taskID: record})
	a.restoreWorkflowRuns(workflow.LoadRuns(a.sessionDir))
	a.reconcileWorkflowRuns()
	if got := a.workflowEngine.Snapshot("wf").Nodes["inspect"]; got.Status != workflow.NodeStatusNeedsResume || got.TaskID != taskID || a.subAgentByTaskID(taskID) != nil {
		t.Fatalf("restore did not leave the original task parked: %+v", got)
	}
	sub, _, resumed, err := a.getOrRehydrateTask(record)
	if err != nil || !resumed || sub.taskID != taskID {
		t.Fatalf("resume original task: %+v, %v", sub, err)
	}
	for evt, ok := a.popQueuedEvent(); ok; evt, ok = a.popQueuedEvent() {
		if evt.Type == eventWorkflowTaskChanged {
			t.Errorf("registering an idle worker queued %s", evt.Type)
		}
	}
	a.reconcileWorkflowRuns()
	if got := a.workflowEngine.Snapshot("wf").Nodes["inspect"]; got.Status != workflow.NodeStatusNeedsResume {
		t.Fatalf("registered but inactive worker changed the node: %+v", got)
	}
	if restarted, err := a.reactivateFocusedSubAgentForManualInput(sub, "Resuming the sample"); err != nil || !restarted {
		t.Fatalf("could not reactivate the resumed worker: %v", err)
	}
	dispatchWorkflowTestEvent(t, a, eventWorkflowTaskChanged)
	if got := a.workflowEngine.Snapshot("wf").Nodes["inspect"]; got.Status != workflow.NodeStatusRunning || got.TaskID != taskID {
		t.Fatalf("resume did not update original binding: %+v", got)
	}
	if got := a.taskRecordByTaskID(taskID); got.Attempt != 1 || got.RuntimeParked {
		t.Fatalf("resume replaced the interrupted attempt: %+v", got)
	}
	if !sub.setState(SubAgentStateWaitingOwner, "Waiting for a reply") || !a.parkSubAgent(sub.instanceID) {
		t.Fatal("could not park the waiting worker")
	}
	dispatchWorkflowTestEvent(t, a, eventWorkflowTaskChanged)
	if got := a.workflowEngine.Snapshot("wf").Nodes["inspect"]; got.Status != workflow.NodeStatusNeedsResume || got.TaskID != taskID {
		t.Fatalf("park did not return the original task to needs resume: %+v", got)
	}
	if _, err := a.reactivateFocusedSubAgentForManualInput(sub, "Resuming the sample"); err == nil {
		t.Error("reactivation accepted a worker removed by parking")
	}
	if got := a.taskRecordByTaskID(taskID); got.Attempt != 1 || !got.RuntimeParked || got.State != string(SubAgentStateWaitingOwner) {
		t.Fatalf("stale runtime overwrote the parked attempt: %+v", got)
	}
	if got := a.runtimeGovernorSnapshot(); got.RuntimeInUse != 0 {
		t.Fatalf("stale runtime acquired a slot: %+v", got)
	}
}

func TestWorkflowRestoredParkedTaskRejectsChangedAgentRole(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 1)
	a.rebuildCachedSubAgents()
	a.SetWorkflowCatalog(&workflow.Catalog{GlobalDir: t.TempDir()})
	capture, captureErr := a.workflowAdapter.ResolveAgentSnapshot("worker", "")
	if captureErr != nil {
		t.Fatal(captureErr)
	}
	const taskID, key = "task-inspect", "chordwf:wf:inspect:1:worker"
	if err := workflow.SaveRun(a.sessionDir, &workflow.RunRecord{
		RunID: "wf", Status: workflow.RunStatusRunning,
		Definition: &workflow.Definition{Nodes: []workflow.Node{{ID: "inspect", Agent: "worker"}}},
		Agents:     map[string]workflow.AgentCapture{"worker": capture},
		Nodes: map[string]*workflow.NodeRun{"inspect": {
			ID: "inspect", Agent: "worker", TaskID: taskID, SemanticKey: key, Status: workflow.NodeStatusRunning,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	record := &DurableTaskRecord{
		TaskID: taskID, Attempt: 1, AgentDefName: "worker", TaskDesc: "Inspect the sample",
		SemanticTaskKey: key, RuntimeParked: true, State: string(SubAgentStateRunning),
	}
	a.setTaskRecords(map[string]*DurableTaskRecord{taskID: record})
	a.restoreWorkflowRuns(workflow.LoadRuns(a.sessionDir))
	a.agentConfigs["worker"].Description = "A changed worker role"

	if _, _, err := a.rehydrateTask(record); err == nil ||
		!strings.Contains(err.Error(), "changed since the run started") {
		t.Fatalf("role validation error = %v, want changed-role rejection", err)
	}
	if got := a.subAgentByTaskID(taskID); got != nil {
		t.Fatalf("changed-role task activated as %q", got.instanceID)
	}
}

func TestWorkflowTaskStateWaitsForExternalProcessTermination(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	record := &DurableTaskRecord{
		TaskID:            "external-task",
		Attempt:           1,
		State:             string(SubAgentStateCancelled),
		SettlementDurable: true,
		ExternalSession:   &ExternalTaskSession{Backend: "sample", SessionID: "session", ProcessEnded: false},
	}
	a.setTaskRecords(map[string]*DurableTaskRecord{record.TaskID: record})
	key := taskAttemptKey{TaskID: record.TaskID, Attempt: record.Attempt}
	a.subs.mu.Lock()
	if a.subs.settlements == nil {
		a.subs.settlements = make(map[taskAttemptKey]*TaskSettlement)
	}
	a.subs.settlements[key] = &TaskSettlement{
		TaskID: record.TaskID, Attempt: record.Attempt, Outcome: string(SubAgentStateCancelled),
	}
	a.subs.mu.Unlock()

	state, err := a.workflowTaskState(workflow.TaskRef{TaskID: record.TaskID}, true)
	if err != nil {
		t.Fatal(err)
	}
	if state.State != "" || !state.NeedsResume {
		t.Fatalf("unproven external termination state = %+v, want pending", state)
	}

	record.ExternalSession.ProcessEnded = true
	a.setTaskRecords(map[string]*DurableTaskRecord{record.TaskID: record})
	state, err = a.workflowTaskState(workflow.TaskRef{TaskID: record.TaskID}, true)
	if err != nil || state.State != string(SubAgentStateCancelled) {
		t.Fatalf("proven external termination state = %+v, err=%v", state, err)
	}
}

func TestWorkflowCancellationAfterRestoreWaitsForDetachedChild(t *testing.T) {
	root := t.TempDir()
	dir := testProjectSessionDir(t, root, "workflow-cancellation")
	a := newTestMainAgentForRestore(t, root, dir)
	a.SetWorkflowCatalog(&workflow.Catalog{GlobalDir: t.TempDir()})
	if err := a.recoveryManager().PersistMessage("main", message.Message{Role: "user", Content: "Cancel the workflow."}); err != nil {
		t.Fatal(err)
	}
	processRunID, err := externalsupervisor.NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	const parent, child, key = "task-parent", "task-child", "chordwf:wf:inspect:1:worker"
	a.setTaskRecords(map[string]*DurableTaskRecord{
		parent: {
			TaskID: parent, Attempt: workflowTaskAttempt, State: string(SubAgentStateCancelled),
			SemanticTaskKey: key, RuntimeParked: true,
		},
		child: {
			TaskID: child, Attempt: 1, State: string(SubAgentStateRunning),
			OwnerTaskID: parent, OwnerAgentID: "worker-parent", Depth: 2,
			ExternalSession: &ExternalTaskSession{Backend: config.BackendKindClaudeCode, RunID: processRunID, WorkDir: root},
		},
		"ordinary-parent": {TaskID: "ordinary-parent", Attempt: 1, State: string(SubAgentStateCancelled)},
		"ordinary-child": {
			TaskID: "ordinary-child", Attempt: 1, State: string(SubAgentStateWaitingOwner),
			OwnerTaskID: "ordinary-parent", OwnerAgentID: "worker-ordinary", Depth: 2, RuntimeParked: true,
		},
	})
	if err := a.persistTaskRegistry(); err != nil {
		t.Fatal(err)
	}
	if err := workflow.SaveRun(dir, &workflow.RunRecord{
		RunID: "wf", Status: workflow.RunStatusCancelling, Reason: "stop",
		Definition: &workflow.Definition{Nodes: []workflow.Node{{ID: "inspect"}}},
		Nodes: map[string]*workflow.NodeRun{
			"inspect": {ID: "inspect", TaskID: parent, SemanticKey: key, Status: workflow.NodeStatusRunning},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.restoreSessionState(dir); err != nil {
		t.Fatal(err)
	}
	if err := a.workflowEngine.Dispatch(t.Context(), nil); !errors.Is(err, workflow.ErrCancellationPending) {
		t.Fatalf("dispatch with unproven child exit = %v, want pending cancellation", err)
	}
	if got := a.taskRecordByTaskID(child); got.OwnerTaskID != parent {
		t.Fatalf("restored workflow child owner = %q, want %q", got.OwnerTaskID, parent)
	}
	if got := a.taskRecordByTaskID("ordinary-child"); got.OwnerTaskID != "" {
		t.Fatalf("restored ordinary child owner = %q, want main", got.OwnerTaskID)
	}
	writeSupervisorReceipt(t, a.externalSupervisorReceiptDir(), externalsupervisor.Receipt{
		Version: 2, RunID: processRunID, Dir: root,
		ProcessStarted: true, PID: 123, PGID: 123, StartToken: "process-start",
		Cleanup: externalsupervisor.Cleanup{Proven: true},
	})
	if err := a.workflowEngine.Dispatch(t.Context(), nil); err != nil {
		t.Fatalf("dispatch after proven child exit: %v", err)
	}
	runs, err := workflow.LoadRuns(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := runs["wf"].Status; got != workflow.RunStatusCancelled {
		t.Fatalf("persisted workflow status = %q, want cancelled", got)
	}
	if got := a.taskRecordByTaskID(child); !got.SettlementDurable {
		t.Fatalf("workflow settled before the child outcome became durable: %+v", got)
	}
}

func TestWorkflowCancelStopsTargetedNotifyRehydrateFromStaleEligibility(t *testing.T) {
	a, record := newRevivalRaceTestMainAgent(t)
	record.Attempt = workflowTaskAttempt
	record.SemanticTaskKey = "chordwf:cancel-race:inspect:1:restorer"
	a.setTaskRecords(map[string]*DurableTaskRecord{record.TaskID: cloneDurableTaskRecord(record)})
	restoreWorkflowCancelRun(t, a, record)

	factoryStarted := make(chan struct{})
	releaseFactoryCh := make(chan struct{})
	var releaseFactoryOnce sync.Once
	releaseFactory := func() { releaseFactoryOnce.Do(func() { close(releaseFactoryCh) }) }
	a.SetLLMFactory(func(string, []string, string) (*llm.Client, error) {
		close(factoryStarted)
		<-releaseFactoryCh
		return newTestLLMClient(), nil
	})

	notificationResult := make(chan error, 1)
	notificationDone := make(chan struct{})
	go func() {
		_, err := a.sendMessageToSubAgentWithTrigger("", "", record.TaskID, "continue the work", "follow_up", taskResumeByTargetedNotify)
		notificationResult <- err
		close(notificationDone)
	}()
	t.Cleanup(func() {
		releaseFactory()
		select {
		case <-notificationDone:
		case <-time.After(2 * time.Second):
			t.Error("targeted notification did not finish after releasing the rehydrate barrier")
		}
	})

	select {
	case <-factoryStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("targeted notification did not reach the rehydrate barrier")
	}

	if err := a.workflowEngine.Cancel("cancel-race", "stop workflow"); err != nil {
		t.Fatalf("workflow Cancel: %v", err)
	}
	if run := a.workflowEngine.Snapshot("cancel-race"); run == nil || run.Status != workflow.RunStatusCancelled {
		t.Fatalf("workflow run after cancellation = %+v, want cancelled", run)
	}
	releaseFactory()
	select {
	case <-notificationDone:
	case <-time.After(2 * time.Second):
		t.Fatal("targeted notification did not finish after cancellation")
	}
	if err := <-notificationResult; err == nil {
		t.Fatal("targeted notification rehydrated a workflow task after root cancellation")
	}

	current := a.taskRecordByTaskID(record.TaskID)
	if current == nil || current.State != string(SubAgentStateCancelled) || current.Attempt != workflowTaskAttempt ||
		!current.SettlementDurable || current.LatestSettlement == nil ||
		current.LatestSettlement.Outcome != string(SubAgentStateCancelled) {
		t.Fatalf("workflow task after cancellation race = %+v, want durable cancelled attempt %d", current, workflowTaskAttempt)
	}
	if live := a.subAgentByTaskID(record.TaskID); live != nil {
		t.Fatalf("workflow task retained live runtime %q after cancellation", live.instanceID)
	}
	if snapshot := a.runtimeGovernorSnapshot(); snapshot.RuntimeInUse != 0 {
		t.Fatalf("runtime slots after cancellation race = %+v, want none", snapshot)
	}
}

func TestWorkflowCancelStopsPublishedNotifyRehydrateBeforeActivationCleanup(t *testing.T) {
	a, record := newRevivalRaceTestMainAgent(t)
	record.Attempt = workflowTaskAttempt
	record.SemanticTaskKey = "chordwf:cancel-race:published:1:restorer"
	a.setTaskRecords(map[string]*DurableTaskRecord{record.TaskID: cloneDurableTaskRecord(record)})
	restoreWorkflowCancelRun(t, a, record)

	published := make(chan struct{})
	releasePublish := make(chan struct{})
	a.rehydratePublishedHook = func() {
		close(published)
		<-releasePublish
	}
	type notifyResult struct {
		handle tools.TaskHandle
		err    error
	}
	notificationResult := make(chan notifyResult, 1)
	notificationDone := make(chan struct{})
	go func() {
		handle, err := a.sendMessageToSubAgentWithTrigger("", "", record.TaskID, "continue the work", "follow_up", taskResumeByTargetedNotify)
		notificationResult <- notifyResult{handle: handle, err: err}
		close(notificationDone)
	}()
	t.Cleanup(func() {
		select {
		case <-releasePublish:
		default:
			close(releasePublish)
		}
		select {
		case <-notificationDone:
		case <-time.After(2 * time.Second):
			t.Error("targeted notification did not finish after releasing publication barrier")
		}
	})

	select {
	case <-published:
	case <-time.After(2 * time.Second):
		t.Fatal("targeted notification did not reach the post-publication barrier")
	}
	if err := a.workflowEngine.Cancel("cancel-race", "stop workflow"); err != nil {
		t.Fatalf("workflow Cancel: %v", err)
	}
	if run := a.workflowEngine.Snapshot("cancel-race"); run == nil || run.Status != workflow.RunStatusCancelled {
		t.Fatalf("workflow run after cancellation = %+v, want cancelled", run)
	}
	close(releasePublish)
	select {
	case <-notificationDone:
	case <-time.After(2 * time.Second):
		t.Fatal("targeted notification did not finish after cancellation")
	}
	result := <-notificationResult
	if result.err == nil {
		t.Fatalf("targeted notification unexpectedly succeeded after cancellation: %+v", result.handle)
	}
	current := a.taskRecordByTaskID(record.TaskID)
	if current == nil || current.State != string(SubAgentStateCancelled) ||
		current.Attempt != workflowTaskAttempt || !current.SettlementDurable ||
		current.LatestSettlement == nil || current.LatestSettlement.Outcome != string(SubAgentStateCancelled) {
		t.Fatalf("workflow task after publication race = %+v, want durable cancelled attempt %d", current, workflowTaskAttempt)
	}
	if live := a.subAgentByTaskID(record.TaskID); live != nil {
		t.Fatalf("workflow task retained live runtime %q after cancellation", live.instanceID)
	}
	if snapshot := a.runtimeGovernorSnapshot(); snapshot.RuntimeInUse != 0 {
		t.Fatalf("runtime slots after publication race = %+v, want none", snapshot)
	}
}

func TestWorkflowCancelStopsCurrentAttemptAfterRehydrate(t *testing.T) {
	a, record := newRevivalRaceTestMainAgent(t)
	record.Attempt = workflowTaskAttempt
	record.SemanticTaskKey = "chordwf:cancel-race:inspect:1:restorer"
	record.State = string(SubAgentStateCompleted)
	record.LastSummary = "earlier attempt completed"
	record.RuntimeParked = true
	record.ResumePolicy = taskResumePolicyNotify
	settlement := &TaskSettlement{
		TaskID: record.TaskID, Attempt: workflowTaskAttempt, Outcome: string(SubAgentStateCompleted),
		Summary: record.LastSummary, TerminalRevision: 1, SettledAt: time.Now(),
	}
	record.LatestSettlement = cloneTaskSettlement(settlement)
	record.SettlementDurable = true
	a.setTaskRecords(map[string]*DurableTaskRecord{record.TaskID: cloneDurableTaskRecord(record)})
	if _, err := appendTaskSettlementWithRollbackOffset(a.sessionDir, settlement); err != nil {
		t.Fatalf("persist previous attempt settlement: %v", err)
	}
	a.subs.mu.Lock()
	a.subs.settlements[taskAttemptKey{TaskID: record.TaskID, Attempt: workflowTaskAttempt}] = settlement
	a.subs.mu.Unlock()
	restoreWorkflowCancelRun(t, a, record)

	cancelSnapshot := make(chan struct{})
	releaseCancel := make(chan struct{})
	a.workflowAdapter.cancelTaskSnapshotHook = func() {
		close(cancelSnapshot)
		<-releaseCancel
	}
	providerStarted := make(chan struct{})
	a.SetLLMFactory(func(string, []string, string) (*llm.Client, error) {
		providerCfg := llm.NewProviderConfig("test", config.ProviderConfig{
			Type: config.ProviderTypeMessages,
			Models: map[string]config.ModelConfig{
				"test-model": {Limit: config.ModelLimit{Context: 8192, Output: 1024}},
			},
		}, []string{"test-key"})
		return llm.NewClient(providerCfg, &workflowCancelBlockingProvider{started: providerStarted}, "test-model", 1024, ""), nil
	})
	cancelResult := make(chan error, 1)
	cancelDone := make(chan struct{})
	go func() {
		cancelResult <- a.workflowEngine.Cancel("cancel-race", "stop workflow")
		close(cancelDone)
	}()
	t.Cleanup(func() {
		select {
		case <-releaseCancel:
		default:
			close(releaseCancel)
		}
		select {
		case <-cancelDone:
		case <-time.After(2 * time.Second):
			t.Error("workflow cancellation did not finish after releasing snapshot barrier")
		}
	})
	select {
	case <-cancelSnapshot:
	case <-time.After(2 * time.Second):
		t.Fatal("workflow cancellation did not read the initial task snapshot")
	}

	handle, err := a.sendMessageToSubAgentWithTrigger("", "", record.TaskID, "continue the work", "follow_up", taskResumeByTargetedNotify)
	if err != nil || !handle.Rehydrated {
		t.Fatalf("targeted notification did not rehydrate a new attempt: handle=%+v err=%v", handle, err)
	}
	current := a.taskRecordByTaskID(record.TaskID)
	if current == nil || current.Attempt != workflowTaskAttempt+1 {
		t.Fatalf("targeted notification attempt = %+v, want attempt %d", current, workflowTaskAttempt+1)
	}
	select {
	case <-providerStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("rehydrated task did not start its blocked LLM request")
	}
	close(releaseCancel)
	select {
	case <-cancelDone:
	case <-time.After(2 * time.Second):
		t.Fatal("workflow cancellation did not finish")
	}
	if err := <-cancelResult; err != nil {
		t.Fatalf("workflow Cancel: %v", err)
	}
	run := a.workflowEngine.Snapshot("cancel-race")
	if run == nil || run.Status != workflow.RunStatusCancelled {
		t.Fatalf("workflow run after repeated cancellation = %+v, want cancelled", run)
	}
	if node := run.Nodes["inspect"]; node == nil || node.Status != workflow.NodeStatusCancelled {
		t.Fatalf("workflow node after cancellation = %+v, want cancelled from the current attempt", node)
	}
	current = a.taskRecordByTaskID(record.TaskID)
	if current == nil || current.State != string(SubAgentStateCancelled) ||
		current.Attempt != workflowTaskAttempt+1 || !current.SettlementDurable ||
		current.LatestSettlement == nil || current.LatestSettlement.Attempt != workflowTaskAttempt+1 ||
		current.LatestSettlement.Outcome != string(SubAgentStateCancelled) {
		t.Fatalf("current workflow task attempt after cancellation = %+v, want durable cancelled attempt %d", current, workflowTaskAttempt+1)
	}
	if live := a.subAgentByTaskID(record.TaskID); live != nil {
		t.Fatalf("workflow cancellation retained live runtime %q", live.instanceID)
	}
}

func restoreWorkflowCancelRun(t *testing.T, a *MainAgent, record *DurableTaskRecord) {
	t.Helper()
	capture, err := a.workflowAdapter.ResolveAgentSnapshot(record.AgentDefName, "")
	if err != nil {
		t.Fatalf("ResolveAgentSnapshot: %v", err)
	}
	if err := a.workflowEngine.RestoreRuns(map[string]*workflow.RunRecord{"cancel-race": {
		RunID: "cancel-race", Status: workflow.RunStatusRunning,
		Definition: &workflow.Definition{Nodes: []workflow.Node{{ID: "inspect", Agent: record.AgentDefName}}},
		Agents:     map[string]workflow.AgentCapture{record.AgentDefName: capture},
		Nodes: map[string]*workflow.NodeRun{"inspect": {
			ID: "inspect", Agent: record.AgentDefName, TaskID: record.TaskID,
			SemanticKey: record.SemanticTaskKey, Status: workflow.NodeStatusRunning,
		}},
	}}, nil); err != nil {
		t.Fatalf("RestoreRuns: %v", err)
	}
}

type workflowCancelBlockingProvider struct {
	started chan struct{}
	once    sync.Once
}

func (p *workflowCancelBlockingProvider) CompleteStream(
	ctx context.Context,
	_ string,
	_ string,
	_ string,
	_ []message.Message,
	_ []message.ToolDefinition,
	_ int,
	_ llm.RequestTuning,
	_ llm.StreamCallback,
) (*message.Response, error) {
	p.once.Do(func() { close(p.started) })
	<-ctx.Done()
	return nil, ctx.Err()
}

func (p *workflowCancelBlockingProvider) Complete(
	ctx context.Context,
	apiKey string,
	model string,
	systemPrompt string,
	messages []message.Message,
	tools []message.ToolDefinition,
	maxTokens int,
	tuning llm.RequestTuning,
) (*message.Response, error) {
	return p.CompleteStream(ctx, apiKey, model, systemPrompt, messages, tools, maxTokens, tuning, nil)
}

func TestWorkflowDispatchesAfterSessionThaw(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 1)
	a.rebuildCachedSubAgents()
	a.ruleset = permission.Ruleset{{Permission: tools.NameDelegate, Pattern: "worker", Action: permission.ActionAllow}}
	a.SetWorkflowCatalog(&workflow.Catalog{GlobalDir: t.TempDir()})
	checkpoint := &recovery.SessionPauseCheckpoint{Paused: true}
	a.installPausedSession(&loadedSessionState{Pause: checkpoint})
	runID, err := a.workflowEngine.CreateRun(&workflow.Definition{
		Name: "sample", Nodes: []workflow.Node{{ID: "inspect", Agent: "worker", Prompt: "Inspect the sample"}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	a.reconcileWorkflowRuns()
	a.finishPausedSessionResume(sessionPauseResult{err: errors.New("checkpoint write failed")})
	if node := a.workflowEngine.Snapshot(runID).Nodes["inspect"]; node.Status != workflow.NodeStatusPending || node.TaskID != "" {
		t.Fatalf("admitted while paused: %+v", node)
	}
	resumed := checkpoint.Clone()
	resumed.Paused = false
	a.finishPausedSessionResume(sessionPauseResult{checkpoint: resumed})
	if node := a.workflowEngine.Snapshot(runID).Nodes["inspect"]; node.Status != workflow.NodeStatusRunning || node.TaskID == "" {
		t.Fatalf("thaw did not admit ready worker: %+v", node)
	}
}

func TestWorkflowAdmissionRollbackWakesPendingRun(t *testing.T) {
	cfg := &config.Config{}
	cfg.Orchestration.MaxLiveRuntimes = 1
	a := newTestMainAgentWithConfig(t, t.TempDir(), cfg, nil)
	configureNestedDelegationTestRuntime(a, 1)
	a.rebuildCachedSubAgents()
	a.ruleset = permission.Ruleset{{Permission: tools.NameDelegate, Pattern: "worker", Action: permission.ActionAllow}}
	a.SetWorkflowCatalog(&workflow.Catalog{GlobalDir: t.TempDir()})
	if !a.governor.tryAcquireRuntime() {
		t.Fatal("could not reserve runtime for ordinary delegate")
	}
	admission := &subAgentAdmission{taskID: "task-other", slotHeld: true}
	a.subs.mu.Lock()
	a.subs.addAdmissionLocked(admission)
	a.subs.mu.Unlock()
	runID, err := a.workflowEngine.CreateRun(&workflow.Definition{
		Name: "sample", Limits: workflow.Limits{MaxParallel: 1},
		Nodes: []workflow.Node{{ID: "inspect", Agent: "worker", Prompt: "Inspect the sample"}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	a.dispatchWorkflowRuns()
	first := a.workflowEngine.Snapshot(runID).Nodes["inspect"]
	if first.Status != workflow.NodeStatusDispatching || first.TaskID != "" {
		t.Fatalf("expected intent to wait for capacity: %+v", first)
	}
	a.releaseSubAgentAdmission(admission)
	dispatchWorkflowTestEvent(t, a, eventWorkflowCapacity)
	next := a.workflowEngine.Snapshot(runID).Nodes["inspect"]
	if next.Status != workflow.NodeStatusRunning || next.TaskID == "" || next.SemanticKey != first.SemanticKey {
		t.Fatalf("rollback did not wake the original intent: before %+v, after %+v", first, next)
	}
	if snap := a.runtimeGovernorSnapshot(); snap.RuntimeInUse != 1 || snap.RuntimeHolders != 1 || snap.RuntimeSlotDrift != 0 {
		t.Fatalf("unexpected runtime usage after rollback and dispatch: %+v", snap)
	}
}
