package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/workflow"
)

func TestWorkflowSwitchChangesRunDirectory(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	old, next := a.SessionDir(), t.TempDir()
	for dir, id := range map[string]string{old: "run-A", next: "run-B"} {
		if err := workflow.SaveRuns(dir, map[string]*workflow.RunRecord{id: {RunID: id, Status: workflow.RunStatusFailed}}); err != nil {
			t.Fatal(err)
		}
	}
	a.activateLoadedSession(&loadedSessionState{SessionPath: next})
	if got := a.WorkflowSnapshots(); len(got) != 1 || got[0].RunID != "run-B" {
		t.Fatalf("wrong restored session: %+v", got)
	}
	a.installSessionTarget(t.TempDir())
	if got := a.WorkflowSnapshots(); len(got) != 0 {
		t.Fatalf("new session inherited %+v", got)
	}
}

func TestWorkflowCancelOnMainLoop(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	s := newControllableTestSubAgent(t, a, "adhoc-2")
	r := &workflow.RunRecord{RunID: "wf", Status: workflow.RunStatusRunning, Nodes: map[string]*workflow.NodeRun{"n": {ID: "n", TaskID: s.taskID, Status: workflow.NodeStatusRunning}}}
	if err := workflow.SaveRuns(a.sessionDir, map[string]*workflow.RunRecord{"wf": r}); err != nil {
		t.Fatal(err)
	}
	if err := a.workflowEngine.LoadRuns(); err != nil {
		t.Fatal(err)
	}
	loopCtx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = a.Run(loopCtx) }()
	defer func() { stop(); <-done }()
	ctx, timeout := context.WithTimeout(loopCtx, 2*time.Second)
	defer timeout()
	got, err := a.CancelWorkflow(ctx, "wf", "stop")
	if err != nil || got.Status != workflow.RunStatusCancelled || s.State() != SubAgentStateCancelled {
		t.Fatalf("cancel: %+v, %v, worker %s", got, err, s.State())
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
	if <-asked != tools.NameWorkflow {
		t.Fatal("wrong save confirmation")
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

func TestWorkflowTerminalRequiresDurableSettlement(t *testing.T) {
	a := newTestMainAgent(t, t.TempDir())
	task := "adhoc-2"
	r := &workflow.RunRecord{RunID: "wf", Definition: &workflow.Definition{Nodes: []workflow.Node{{ID: "n"}}}, Status: workflow.RunStatusRunning, Nodes: map[string]*workflow.NodeRun{"n": {ID: "n", TaskID: task, Status: workflow.NodeStatusRunning}}}
	if err := workflow.SaveRuns(a.sessionDir, map[string]*workflow.RunRecord{"wf": r}); err != nil {
		t.Fatal(err)
	}
	if err := a.workflowEngine.LoadRuns(); err != nil {
		t.Fatal(err)
	}
	a.subs.taskRecords[task] = &DurableTaskRecord{TaskID: task, Attempt: 1, State: "completed"}
	a.subs.settlements[taskAttemptKey{TaskID: task, Attempt: 1}] = &TaskSettlement{TaskID: task, Attempt: 1, Outcome: "completed"}
	evt := Event{Type: EventWorkflowTaskTerminal, Payload: task}
	a.handleWorkflowTaskTerminalEvent(evt)
	if a.workflowEngine.Snapshot("wf").Status != workflow.RunStatusRunning || len(a.workflowTaskStates()) != 0 {
		t.Fatal("advanced on volatile settlement")
	}
	a.subs.taskRecords[task].SettlementDurable = true
	a.handleWorkflowTaskTerminalEvent(evt)
	if a.workflowEngine.Snapshot("wf").Status != workflow.RunStatusSucceeded {
		t.Fatal("ignored durable settlement")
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
