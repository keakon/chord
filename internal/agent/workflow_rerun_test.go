package agent

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/workflow"
)

func newWorkflowRerunTestAgent(t *testing.T) *MainAgent {
	t.Helper()
	a := newTestMainAgent(t, t.TempDir())
	configureNestedDelegationTestRuntime(a, 1)
	a.rebuildCachedSubAgents()
	a.ruleset = permission.Ruleset{{Permission: tools.NameDelegate, Pattern: "worker", Action: permission.ActionAllow}}
	a.SetWorkflowCatalog(&workflow.Catalog{GlobalDir: t.TempDir()})
	return a
}

func sendWorkflowControl(t *testing.T, a *MainAgent, action, runID string) workflowControlResult {
	t.Helper()
	reply := make(chan workflowControlResult, 1)
	a.handleWorkflowControlEvent(Event{Type: eventWorkflowControl, Payload: &workflowControlPayload{
		SessionDir: a.sessionDir, Epoch: a.recoverySessionEpoch(), Ctx: t.Context(),
		Action: action, RunID: runID, Reply: reply,
	}})
	select {
	case result := <-reply:
		return result
	default:
		t.Fatal("workflow control did not reply")
		return workflowControlResult{}
	}
}

// installWorkflowRerunSource persists and restores a partially failed run
// whose inspect node succeeded and whose verify node failed.
func installWorkflowRerunSource(t *testing.T, a *MainAgent) *workflow.RunRecord {
	t.Helper()
	capture, effectivePool, err := a.workflowAdapter.ResolveAgentSnapshot("worker", "")
	if err != nil {
		t.Fatal(err)
	}
	source := &workflow.RunRecord{
		RunID: "wf-source", Name: "review", Status: workflow.RunStatusPartialFail,
		Definition: &workflow.Definition{Version: workflow.DefinitionVersion, Name: "review", Nodes: []workflow.Node{
			{ID: "inspect", Agent: "worker", Prompt: "inspect"},
			{ID: "verify", Agent: "worker", Prompt: "verify", DependsOn: []string{"inspect"}},
		}},
		Agents: map[string]workflow.AgentCapture{"worker": capture},
		Nodes: map[string]*workflow.NodeRun{
			"inspect": {ID: "inspect", Agent: "worker", ModelPool: effectivePool, Status: workflow.NodeStatusSucceeded, TaskID: "task-old", Input: json.RawMessage(`{}`), Result: json.RawMessage(`{"ok":true}`)},
			"verify":  {ID: "verify", Agent: "worker", ModelPool: effectivePool, Status: workflow.NodeStatusFailed, TaskID: "task-failed", Input: json.RawMessage(`{}`), Error: "worker failed"},
		},
	}
	if err := workflow.SaveRun(a.sessionDir, source); err != nil {
		t.Fatal(err)
	}
	if err := a.workflowEngine.RestoreRuns(workflow.LoadRuns(a.sessionDir)); err != nil {
		t.Fatal(err)
	}
	return source
}

func TestWorkflowRerunStartsDerivedRun(t *testing.T) {
	a := newWorkflowRerunTestAgent(t)
	source := installWorkflowRerunSource(t, a)

	if result := sendWorkflowControl(t, a, workflowActionRerun, "wf-missing"); !errors.Is(result.Err, workflow.ErrRunNotFound) {
		t.Fatalf("rerun of a missing run: %v", result.Err)
	}
	result := sendWorkflowControl(t, a, workflowActionRerun, source.RunID)
	if result.Err != nil {
		t.Fatalf("rerun: %v", result.Err)
	}
	run := result.Run
	if run == nil || run.SourceRunID != source.RunID {
		t.Fatalf("rerun record = %+v", run)
	}
	if inspect := run.Nodes["inspect"]; inspect.ReusedFrom == nil || inspect.ReusedFrom.TaskID != "task-old" || inspect.TaskID != "" {
		t.Fatalf("inspect = %+v, want reused from task-old", inspect)
	}
	verify := run.Nodes["verify"]
	if verify.Status != workflow.NodeStatusRunning || verify.TaskID == "" || verify.TaskID == "task-failed" {
		t.Fatalf("verify = %+v, want a new worker", verify)
	}
	if rec := a.taskRecordByTaskID(verify.TaskID); rec == nil || !strings.HasPrefix(rec.SemanticTaskKey, workflow.SemanticKeyPrefix+run.RunID+":verify:") {
		t.Fatalf("verify task record = %+v", rec)
	}
	if again := sendWorkflowControl(t, a, workflowActionRerun, source.RunID); again.Err == nil || !strings.Contains(again.Err.Error(), run.RunID) {
		t.Fatalf("second rerun while the first is active: %v", again.Err)
	}
}

func TestSettledWorkflowTaskRejectsFollowup(t *testing.T) {
	a, record := newRevivalRaceTestMainAgent(t)
	record.TaskID = "task-old"
	capture, effectivePool, err := a.workflowAdapter.ResolveAgentSnapshot("restorer", "")
	if err != nil {
		t.Fatal(err)
	}
	const key = workflow.SemanticKeyPrefix + "wf-1:inspect:1:restorer"
	source := &workflow.RunRecord{
		RunID: "wf-1", Name: "review", Status: workflow.RunStatusPartialFail,
		Definition: &workflow.Definition{Version: workflow.DefinitionVersion, Name: "review", Nodes: []workflow.Node{
			{ID: "inspect", Agent: "restorer", Prompt: "inspect"},
		}},
		Agents: map[string]workflow.AgentCapture{"restorer": capture},
		Nodes: map[string]*workflow.NodeRun{
			"inspect": {
				ID: "inspect", Agent: "restorer", ModelPool: effectivePool,
				Status: workflow.NodeStatusSucceeded, TaskID: record.TaskID,
				SemanticKey: key, Input: json.RawMessage(`{}`), Result: json.RawMessage(`{"ok":true}`),
			},
		},
	}
	if err := workflow.SaveRun(a.sessionDir, source); err != nil {
		t.Fatal(err)
	}
	if err := a.workflowEngine.RestoreRuns(workflow.LoadRuns(a.sessionDir)); err != nil {
		t.Fatal(err)
	}
	record.State = string(SubAgentStateFailed)
	record.Attempt = workflowTaskAttempt
	record.ResumePolicy = taskResumePolicyExplicitOnly
	record.SettlementDurable = true
	record.SemanticTaskKey = key
	a.setTaskRecords(map[string]*DurableTaskRecord{record.TaskID: cloneDurableTaskRecord(record)})

	_, err = a.sendMessageToSubAgentWithTrigger("", "", record.TaskID, "try again", "follow_up", taskResumeByTargetedNotify)
	if err == nil || !strings.Contains(err.Error(), "Rerun workflow run wf-1") {
		t.Fatalf("follow-up to a finished workflow node: %v", err)
	}
	if current := a.taskRecordByTaskID(record.TaskID); current.Attempt != workflowTaskAttempt || current.State != string(SubAgentStateFailed) {
		t.Fatalf("task changed after a rejected follow-up: %+v", current)
	}
	if facts := a.mainSessionTaskFactsFromRecord(record); facts.rehydratable {
		t.Fatal("a finished workflow node is offered for notify")
	}

	for name, mutate := range map[string]func(*DurableTaskRecord){
		"ordinary task": func(r *DurableTaskRecord) {
			r.TaskID = "ordinary-task"
			r.SemanticTaskKey = workflow.SemanticKeyPrefix + "wf-fake:inspect:1:restorer"
		},
		"ordinary task reusing the node key": func(r *DurableTaskRecord) { r.TaskID = "ordinary-task" },
		"nested task":                        func(r *DurableTaskRecord) { r.OwnerTaskID = "parent" },
		"unfinished run":                     func(r *DurableTaskRecord) { r.State = string(SubAgentStateIdle) },
	} {
		other := cloneDurableTaskRecord(record)
		mutate(other)
		if err := a.settledWorkflowTaskFollowupError(other, nil); err != nil {
			t.Fatalf("%s rejected: %v", name, err)
		}
	}
}

func TestWorkflowRunLoadErrorOnlyBlocksWorkflowTaskFollowups(t *testing.T) {
	a, record := newRevivalRaceTestMainAgent(t)
	record.TaskID = "ordinary-task"
	record.State = string(SubAgentStateFailed)
	record.SettlementDurable = true
	record.ResumePolicy = taskResumePolicyExplicitOnly
	record.SemanticTaskKey = ""
	a.setTaskRecords(map[string]*DurableTaskRecord{record.TaskID: cloneDurableTaskRecord(record)})
	before := a.mainSessionTaskFactsFromRecord(record)
	if !before.rehydratable {
		t.Fatal("ordinary task fixture is not offered for notify")
	}
	if err := a.workflowEngine.RestoreRuns(nil, errors.New("decode workflow run \"wf-1\": sample")); err == nil {
		t.Fatal("RestoreRuns accepted a load error")
	}

	if err := a.settledWorkflowTaskFollowupError(record, nil); err != nil {
		t.Fatalf("ordinary task rejected after a workflow load error: %v", err)
	}
	if after := a.mainSessionTaskFactsFromRecord(record); after.rehydratable != before.rehydratable {
		t.Fatalf("ordinary task notify availability changed after a workflow load error: before %v, after %v", before.rehydratable, after.rehydratable)
	}
	workflowTask := cloneDurableTaskRecord(record)
	workflowTask.TaskID = "workflow-task"
	workflowTask.SemanticTaskKey = workflow.SemanticKeyPrefix + "wf-1:inspect:1:restorer"
	if err := a.settledWorkflowTaskFollowupError(workflowTask, nil); err == nil || !strings.Contains(err.Error(), "cannot verify workflow task identity") {
		t.Fatalf("workflow task follow-up while runs cannot load: %v", err)
	}
}

func TestWorkflowRerunQuestionListsSources(t *testing.T) {
	if _, ok := workflowRerunQuestion(nil); ok {
		t.Fatal("a question without sources")
	}
	question, ok := workflowRerunQuestion([]workflow.RunProgress{
		{RunID: "wf-2", Name: "review", Status: workflow.RunStatusPartialFail, Done: 2, Total: 3},
		{RunID: "wf-1", Status: workflow.RunStatusCancelled, Done: 0, Total: 1},
	})
	if !ok || len(question.Questions) != 1 {
		t.Fatalf("question = %+v", question)
	}
	options := question.Questions[0].Options
	if len(options) != 2 || options[0].ID != "wf-2" || options[0].Label != "review · partial failure · 2/3" || options[1].Label != "wf-1 · cancelled · 0/1" {
		t.Fatalf("options = %+v", options)
	}
}

func TestUserWorkflowRerunStartsChosenRun(t *testing.T) {
	a := newWorkflowRerunTestAgent(t)
	source := installWorkflowRerunSource(t, a)
	ctx := startWorkflowTestLoop(t, a)
	// Stop the admitted worker before the loop's own cleanup waits for it.
	t.Cleanup(a.cancel)
	session, epoch := a.SessionDir(), a.SessionEpoch()
	if _, err := a.startUserWorkflowRerun(ctx, session, epoch+1, source.RunID); err == nil || !strings.Contains(err.Error(), "session changed") {
		t.Fatalf("rerun offered in another session: %v", err)
	}
	id, err := a.startUserWorkflowRerun(ctx, session, epoch, source.RunID)
	if err != nil {
		t.Fatalf("startUserWorkflowRerun: %v", err)
	}
	run := a.workflowEngine.Snapshot(id)
	if run == nil || run.SourceRunID != source.RunID || run.Nodes["inspect"].ReusedFrom == nil {
		t.Fatalf("user rerun = %+v", run)
	}
	if sources := a.workflowEngine.RerunSources(); len(sources) != 0 {
		t.Fatalf("source with an unfinished rerun is still offered: %+v", sources)
	}
}
