package workflow

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/tools"
)

type fakeRunner struct {
	def       *Definition
	run       *RunRecord
	saved     bool
	overwrote bool
	loaded    bool
	rerunOf   string
}

const testWorkflowCaller = "main-1"

func (*fakeRunner) WorkflowAllowsCaller(ctx context.Context) bool {
	return tools.AgentIDFromContext(ctx) == testWorkflowCaller
}

func (f *fakeRunner) RunWorkflow(_ context.Context, def *Definition, _ map[string]json.RawMessage) (*RunRecord, error) {
	if err := Validate(def, testOptions()); err != nil {
		return nil, err
	}
	f.def = def
	return f.run, nil
}

func (f *fakeRunner) RerunWorkflow(_ context.Context, runID string) (*RunRecord, error) {
	f.rerunOf = runID
	return f.run, nil
}

func (f *fakeRunner) CancelWorkflow(_ context.Context, _ string, _ string) (*RunRecord, error) {
	return f.run, nil
}

func (f *fakeRunner) WorkflowStatus(_ context.Context, _ string) (*RunRecord, error) {
	return f.run, nil
}

func (f *fakeRunner) WorkflowAgents() []tools.AgentInfo {
	return testOptions().AvailableAgents
}

func (f *fakeRunner) LoadSavedWorkflow(_ context.Context, _ string) (*Definition, error) {
	f.loaded = true
	return f.def, nil
}

func (f *fakeRunner) SaveWorkflow(_ context.Context, _, _ string, _ *Definition, overwrite bool) error {
	f.saved = true
	f.overwrote = overwrite
	return nil
}

func testRunRecord() *RunRecord {
	return &RunRecord{
		RunID:  "wf-test",
		Name:   "review",
		Status: RunStatusRunning,
		Nodes: map[string]*NodeRun{
			"inspect": {ID: "inspect", Agent: "reviewer", Status: NodeStatusRunning, TaskID: "task-1"},
		},
	}
}

func TestWorkflowToolStartValidatesAndReturnsHandle(t *testing.T) {
	runner := &fakeRunner{run: testRunRecord()}
	tool := NewWorkflowTool(runner)
	args := map[string]any{
		"action": "start",
		"plan":   json.RawMessage(twoNodeJSON),
		"inputs": map[string]any{"files": []string{"a.go"}},
	}
	raw, _ := json.Marshal(args)
	out, err := tool.Execute(tools.WithAgentID(t.Context(), testWorkflowCaller), raw)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "wf-test") || !strings.Contains(out, "inspect") {
		t.Fatalf("handle missing run/node: %s", out)
	}
	if runner.def == nil {
		t.Fatal("RunWorkflow was not called")
	}
}

func TestWorkflowToolRejectsUnknownAgentPlan(t *testing.T) {
	runner := &fakeRunner{run: testRunRecord()}
	tool := NewWorkflowTool(runner)
	def := validDefinition(t)
	def.Nodes[0].Agent = "unknown"
	plan, _ := EncodeDefinition(def)
	args, _ := json.Marshal(map[string]any{"plan": json.RawMessage(plan)})
	if _, err := tool.Execute(tools.WithAgentID(t.Context(), testWorkflowCaller), args); err == nil || !strings.Contains(err.Error(), "not an available SubAgent") {
		t.Fatalf("Execute error = %v, want agent rejection", err)
	}
}

func TestWorkflowToolSaveRequiresExplicitConfirmation(t *testing.T) {
	runner := &fakeRunner{run: testRunRecord()}
	tool := NewWorkflowTool(runner)
	args, _ := json.Marshal(map[string]any{
		"action":        "save",
		"workflow_name": "review",
		"plan":          json.RawMessage(twoNodeJSON),
	})
	if _, err := tool.Execute(tools.WithAgentID(t.Context(), testWorkflowCaller), args); err == nil || !strings.Contains(err.Error(), "confirm_save") {
		t.Fatalf("Execute error = %v, want confirmation requirement", err)
	}
	if runner.saved {
		t.Fatal("SaveWorkflow called without confirmation")
	}
}

func TestWorkflowToolSaveWithConfirmation(t *testing.T) {
	runner := &fakeRunner{run: testRunRecord()}
	tool := NewWorkflowTool(runner)
	args, _ := json.Marshal(map[string]any{
		"action":        "save",
		"workflow_name": "review",
		"plan":          json.RawMessage(twoNodeJSON),
		"confirm_save":  true,
		"overwrite":     true,
	})
	out, err := tool.Execute(tools.WithAgentID(t.Context(), testWorkflowCaller), args)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "saved") {
		t.Fatalf("save result = %s", out)
	}
	if !runner.saved || !runner.overwrote {
		t.Fatalf("SaveWorkflow called = %v overwrite = %v", runner.saved, runner.overwrote)
	}
}

func TestWorkflowToolLoadsSavedWorkflow(t *testing.T) {
	runner := &fakeRunner{run: testRunRecord(), def: validDefinition(t)}
	tool := NewWorkflowTool(runner)
	args, _ := json.Marshal(map[string]any{
		"action":        "start",
		"workflow_name": "review",
		"inputs":        map[string]any{"files": []string{"a.go"}},
	})
	if _, err := tool.Execute(tools.WithAgentID(t.Context(), testWorkflowCaller), args); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !runner.loaded {
		t.Fatal("LoadSavedWorkflow was not called")
	}
}

func TestWorkflowToolStatusRequiresRunID(t *testing.T) {
	tool := NewWorkflowTool(&fakeRunner{run: testRunRecord()})
	if _, err := tool.Execute(tools.WithAgentID(t.Context(), testWorkflowCaller), json.RawMessage(`{"action":"status"}`)); err == nil || !strings.Contains(err.Error(), "run_id is required") {
		t.Fatal("status without run_id succeeded")
	}
}

func TestWorkflowToolRerun(t *testing.T) {
	record := testRunRecord()
	record.SourceRunID = "wf-source"
	record.Nodes["inspect"].ReusedFrom = &NodeOrigin{RunID: "wf-source", NodeID: "inspect", TaskID: "task-0"}
	runner := &fakeRunner{run: record}
	tool := NewWorkflowTool(runner)
	ctx := tools.WithAgentID(t.Context(), testWorkflowCaller)
	for _, args := range []string{
		`{"action":"rerun"}`,
		`{"action":"rerun","run_id":"wf-source","inputs":{"files":["b.go"]}}`,
		`{"action":"rerun","run_id":"wf-source","workflow_name":"review"}`,
	} {
		if _, err := tool.Execute(ctx, json.RawMessage(args)); err == nil {
			t.Fatalf("Execute(%s) succeeded", args)
		}
	}
	if runner.rerunOf != "" {
		t.Fatalf("invalid arguments reached the runner: %q", runner.rerunOf)
	}
	out, err := tool.Execute(ctx, json.RawMessage(`{"action":"rerun","run_id":"wf-source"}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if runner.rerunOf != "wf-source" {
		t.Fatalf("rerun source = %q", runner.rerunOf)
	}
	var handle WorkflowHandle
	if err := json.Unmarshal([]byte(out), &handle); err != nil {
		t.Fatal(err)
	}
	if handle.SourceRunID != "wf-source" || handle.Nodes["inspect"].ReusedFrom == nil || handle.Nodes["inspect"].ReusedFrom.TaskID != "task-0" {
		t.Fatalf("rerun handle = %s", out)
	}
}

func TestWorkflowToolRejectsWorkerAndUnboundCallers(t *testing.T) {
	tool := NewWorkflowTool(&fakeRunner{run: testRunRecord()})
	for _, caller := range []string{"worker-2", ""} {
		for _, action := range []string{"start", "status", "cancel", "save", "rerun"} {
			args := json.RawMessage(`{"action":"` + action + `","run_id":"wf-test"}`)
			_, err := tool.Execute(tools.WithAgentID(t.Context(), caller), args)
			if err == nil || !strings.Contains(err.Error(), "only available to the main agent") {
				t.Errorf("caller %q action %q: got %v, want caller rejection", caller, action, err)
			}
		}
	}
}
