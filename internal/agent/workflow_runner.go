package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/permission"
	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/workflow"
)

const (
	workflowSaveQuestionHeader  = "Save workflow"
	workflowSaveQuestionPrompt  = "Choose where to save the workflow"
	workflowRerunQuestionHeader = "Rerun workflow"
	workflowRerunQuestionPrompt = "Choose a run to rerun. Nodes whose input, model pool and agent are unchanged keep their results; the rest run again"
)

var errNoWorkflowRerunSource = errors.New("no failed or cancelled workflow run to rerun")

func (a *MainAgent) WorkflowAllowsCaller(ctx context.Context) bool {
	return tools.AgentIDFromContext(ctx) == a.instanceID
}

// RunWorkflow queues run creation on the main event loop. All engine mutation
// happens there, so a terminal event cannot interleave with a dispatch.
func (a *MainAgent) RunWorkflow(ctx context.Context, def *workflow.Definition, inputs map[string]json.RawMessage) (*workflow.RunRecord, error) {
	if err := workflow.Validate(def, workflow.ValidateOptions{AvailableAgents: a.WorkflowAgents(), GlobalMaxParallel: cap(a.sem)}); err != nil {
		return nil, err
	}
	return a.callWorkflow(ctx, &workflowControlPayload{
		Action:     "start",
		Definition: def,
		Inputs:     inputs,
	})
}

func (a *MainAgent) StartSavedWorkflow(name string) (string, error) {
	ctx := a.parentCtx
	session, epoch := a.SessionDir(), a.SessionEpoch()
	def, err := a.LoadSavedWorkflow(ctx, name)
	if err != nil {
		return "", err
	}
	if err := workflow.Validate(def, workflow.ValidateOptions{AvailableAgents: a.WorkflowAgents(), GlobalMaxParallel: cap(a.sem)}); err != nil {
		return "", err
	}
	inputs := map[string]json.RawMessage{}
	for _, k := range slices.Sorted(maps.Keys(def.Inputs)) {
		if session != a.SessionDir() || epoch != a.SessionEpoch() {
			return "", fmt.Errorf("workflow session changed")
		}
		res, err := a.executeQuestion(ctx, tools.QuestionArgs{Questions: []tools.QuestionItem{{Header: k, Question: fmt.Sprintf("%s: %s (%s)", name, k, def.Inputs[k])}}}, false)
		if err != nil {
			return "", err
		}
		if len(res.Answers) != 1 || res.Answers[0].Outcome != tools.QuestionOutcomeAnswered || len(res.Answers[0].Selected) != 1 {
			return "", fmt.Errorf("workflow input %q was not provided", k)
		}
		var schema struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(def.Inputs[k], &schema); err != nil {
			return "", err
		}
		value := res.Answers[0].Selected[0]
		if schema.Type == "string" {
			inputs[k], _ = jsonx.Marshal(value)
		} else if json.Valid([]byte(value)) {
			inputs[k] = json.RawMessage(value)
		} else {
			return "", fmt.Errorf("input %q requires JSON", k)
		}
	}
	if workflowPermissionAction(a.effectiveRuleset()) == permission.ActionAsk {
		data, err := jsonx.Marshal(map[string]any{"action": "start", "workflow_name": name, "inputs": inputs, "plan": def})
		if err != nil {
			return "", err
		}
		if err := a.confirmWorkflowAction(ctx, tools.NameWorkflow, data, name); err != nil {
			return "", err
		}
	}
	r, err := a.callWorkflow(ctx, &workflowControlPayload{
		SessionDir: session, Epoch: epoch, Action: "start", UserStart: true, Definition: def, Inputs: inputs,
	})
	if err != nil {
		return "", err
	}
	return r.RunID, nil
}

// RerunWorkflow queues a rerun of a finished, unsuccessful run on the main
// event loop, where the source state and its unfinished reruns are checked.
func (a *MainAgent) RerunWorkflow(ctx context.Context, runID string) (*workflow.RunRecord, error) {
	return a.callWorkflow(ctx, &workflowControlPayload{
		Action: workflowActionRerun,
		RunID:  strings.TrimSpace(runID),
	})
}

// RerunWorkflowFromUser asks the user which finished, unsuccessful run to
// rerun and starts it. It is the TUI entry; the model uses the workflow tool.
func (a *MainAgent) RerunWorkflowFromUser() (string, error) {
	ctx := a.parentCtx
	session, epoch := a.SessionDir(), a.SessionEpoch()
	if !a.CanRunWorkflow() {
		return "", fmt.Errorf("workflows unavailable for current role")
	}
	question, ok := workflowRerunQuestion(a.workflowEngine.RerunSources())
	if !ok {
		return "", errNoWorkflowRerunSource
	}
	res, err := a.executeQuestion(ctx, question, false)
	if err != nil {
		return "", err
	}
	if len(res.Answers) != 1 || res.Answers[0].Outcome != tools.QuestionOutcomeAnswered || len(res.Answers[0].SelectedIDs) != 1 {
		return "", fmt.Errorf("no workflow run selected")
	}
	return a.startUserWorkflowRerun(ctx, session, epoch, res.Answers[0].SelectedIDs[0])
}

// workflowRerunQuestion offers the newest rerun sources as choices.
func workflowRerunQuestion(sources []workflow.RunProgress) (tools.QuestionArgs, bool) {
	if len(sources) == 0 {
		return tools.QuestionArgs{}, false
	}
	sources = sources[:min(len(sources), tools.MaxQuestionOptions)]
	options := make([]tools.QuestionOption, 0, len(sources))
	for _, p := range sources {
		name := p.Name
		if name == "" {
			name = p.RunID
		}
		options = append(options, tools.QuestionOption{
			ID:          p.RunID,
			Label:       fmt.Sprintf("%s · %s · %d/%d", name, strings.ReplaceAll(p.Status, "_", " "), p.Done, p.Total),
			Description: p.RunID,
		})
	}
	return tools.QuestionArgs{Questions: []tools.QuestionItem{{
		Header: workflowRerunQuestionHeader, Question: workflowRerunQuestionPrompt, Options: options,
	}}}, true
}

// startUserWorkflowRerun starts a rerun the user chose. The session must be
// the one the choice was offered in, and an ask rule still confirms it.
func (a *MainAgent) startUserWorkflowRerun(ctx context.Context, session string, epoch uint64, runID string) (string, error) {
	if session != a.SessionDir() || epoch != a.SessionEpoch() {
		return "", fmt.Errorf("workflow session changed")
	}
	if workflowPermissionAction(a.effectiveRuleset()) == permission.ActionAsk {
		data, err := jsonx.Marshal(map[string]any{"action": workflowActionRerun, "run_id": runID})
		if err != nil {
			return "", err
		}
		if err := a.confirmWorkflowAction(ctx, tools.NameWorkflow, data, runID); err != nil {
			return "", err
		}
	}
	r, err := a.callWorkflow(ctx, &workflowControlPayload{
		SessionDir: session, Epoch: epoch, Action: workflowActionRerun, UserStart: true, RunID: runID,
	})
	if err != nil {
		return "", err
	}
	return r.RunID, nil
}

func (a *MainAgent) CancelWorkflow(ctx context.Context, runID, reason string) (*workflow.RunRecord, error) {
	return a.callWorkflow(ctx, &workflowControlPayload{
		Action: workflow.ActionCancel,
		RunID:  strings.TrimSpace(runID),
		Reason: strings.TrimSpace(reason),
	})
}

func (a *MainAgent) WorkflowStatus(ctx context.Context, runID string) (*workflow.RunRecord, error) {
	return a.callWorkflow(ctx, &workflowControlPayload{
		Action: "status",
		RunID:  strings.TrimSpace(runID),
	})
}

func (a *MainAgent) WorkflowAgents() []tools.AgentInfo {
	return a.AvailableSubAgents()
}

func (a *MainAgent) SetWorkflowCatalog(c *workflow.Catalog) {
	a.workflowCatalog = c
}

func (a *MainAgent) CanRunWorkflow() bool {
	return a.workflowCatalog != nil && workflowPermissionAction(a.effectiveRuleset()) != permission.ActionDeny && len(a.WorkflowAgents()) > 0
}

func (a *MainAgent) SavedWorkflowCandidates() []workflow.Candidate {
	if !a.CanRunWorkflow() {
		return nil
	}
	return a.workflowCatalog.Candidates()
}

func (a *MainAgent) WorkflowFileRef(path string) string {
	if a.workflowCatalog == nil {
		return ""
	}
	return a.workflowCatalog.FileRef(path)
}

func (a *MainAgent) RefreshWorkflowNames() error {
	return a.workflowCatalog.Refresh()
}

func (a *MainAgent) LoadSavedWorkflow(_ context.Context, name string) (*workflow.Definition, error) {
	if !a.CanRunWorkflow() {
		return nil, fmt.Errorf("workflows unavailable for current role")
	}
	return a.workflowCatalog.Load(name)
}

func (a *MainAgent) confirmWorkflowAction(ctx context.Context, tool string, args []byte, target string) error {
	confirm := a.confirmCallback()
	if confirm == nil {
		return fmt.Errorf("user confirmation unavailable")
	}
	resp, err := confirm(ctx, tool, string(args), []string{target}, nil, nil, nil)
	if err != nil {
		return err
	}
	if !resp.Approved || (resp.FinalArgsJSON != "" && resp.FinalArgsJSON != string(args)) {
		return fmt.Errorf("workflow action not confirmed as requested")
	}
	return nil
}

func (a *MainAgent) SaveWorkflow(ctx context.Context, scope, name string, def *workflow.Definition, overwrite bool) error {
	if !a.CanRunWorkflow() || a.confirmCallback() == nil {
		return fmt.Errorf("workflow save or user confirmation unavailable")
	}
	if def == nil {
		return fmt.Errorf("workflow definition is required")
	}
	for _, n := range def.Nodes {
		if n.ModelPool == "" {
			continue
		}
		if _, _, err := a.workflowAdapter.ResolveAgentSnapshot(n.Agent, n.ModelPool); err != nil {
			return fmt.Errorf("node %q: %w", n.ID, err)
		}
	}
	session, epoch := a.SessionDir(), a.SessionEpoch()
	if scope == "" {
		options := []tools.QuestionOption{}
		for _, s := range []string{"project", "global"} {
			if s == "project" && a.workflowCatalog.CheckProject == nil {
				continue
			}
			if p, err := a.workflowCatalog.Path(s, name); err == nil {
				options = append(options, tools.QuestionOption{ID: s, Label: s, Description: p})
			}
		}
		if len(options) == 0 {
			return fmt.Errorf("no valid save destination for %q", name)
		}
		res, err := a.executeQuestion(ctx, tools.QuestionArgs{Questions: []tools.QuestionItem{{Header: workflowSaveQuestionHeader, Question: workflowSaveQuestionPrompt, Options: options}}}, false)
		if err != nil {
			return err
		}
		if len(res.Answers) != 1 || res.Answers[0].Outcome != tools.QuestionOutcomeAnswered || len(res.Answers[0].SelectedIDs) != 1 {
			return fmt.Errorf("no workflow destination selected")
		}
		scope = res.Answers[0].SelectedIDs[0]
	}
	path, err := a.workflowCatalog.Path(scope, name)
	if err != nil {
		return err
	}
	args, err := jsonx.Marshal(map[string]any{"action": "save", "path": path, "overwrite": overwrite, "plan": def})
	if err != nil {
		return err
	}
	if err := a.confirmWorkflowAction(ctx, tools.NameWorkflow, args, path); err != nil {
		return err
	}
	if session != a.SessionDir() || epoch != a.SessionEpoch() || !a.CanRunWorkflow() {
		return fmt.Errorf("workflow session or permission changed")
	}
	return a.workflowCatalog.Save(scope, name, def, overwrite)
}

func (a *MainAgent) callWorkflow(ctx context.Context, payload *workflowControlPayload) (*workflow.RunRecord, error) {
	if ctx == nil {
		ctx = a.parentCtx
	}
	reply := make(chan workflowControlResult, 1)
	if payload.SessionDir == "" {
		payload.SessionDir, payload.Epoch = a.SessionDir(), a.SessionEpoch()
	}
	payload.Ctx = ctx
	payload.Reply = reply
	if !a.sendEventUntil(Event{Type: eventWorkflowControl, Payload: payload}, ctx.Done()) {
		return nil, context.Canceled
	}
	select {
	case result := <-reply:
		return result.Run, result.Err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-a.parentCtx.Done():
		return nil, a.parentCtx.Err()
	case <-a.stoppingCh:
		return nil, context.Canceled
	}
}
