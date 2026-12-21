package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/toolname"
	"github.com/keakon/chord/internal/tools"
)

// WorkflowHandle is the synchronous tool result. A run continues in the
// background like a Delegate; the handle is the durable identity for status,
// cancel and follow-up.
type WorkflowHandle struct {
	Status      string `json:"status"`
	RunID       string `json:"run_id"`
	SourceRunID string `json:"source_run_id,omitempty"`
	Name        string `json:"name"`
	Message     string `json:"message"`
	// Nodes mirrors the current scheduling projection so the model can see
	// progress without polling a second state surface.
	Nodes map[string]NodeStatusSnapshot `json:"nodes,omitempty"`
}

type NodeStatusSnapshot struct {
	Agent      string      `json:"agent"`
	Status     string      `json:"status"`
	TaskID     string      `json:"task_id,omitempty"`
	Error      string      `json:"error,omitempty"`
	ReusedFrom *NodeOrigin `json:"reused_from,omitzero"`
}

// Runner validates definitions before queuing run mutation on the main loop.
type Runner interface {
	WorkflowAllowsCaller(ctx context.Context) bool
	RunWorkflow(ctx context.Context, def *Definition, inputs map[string]json.RawMessage) (*RunRecord, error)
	// RerunWorkflow starts a new run of a finished, unsuccessful run, reusing
	// its successful results whose input, model pool and agent are unchanged.
	RerunWorkflow(ctx context.Context, runID string) (*RunRecord, error)
	CancelWorkflow(ctx context.Context, runID, reason string) (*RunRecord, error)
	WorkflowStatus(ctx context.Context, runID string) (*RunRecord, error)
	WorkflowAgents() []tools.AgentInfo
	// LoadSavedWorkflow resolves a saved definition. The runtime must return
	// an error when the project layer is not trusted.
	LoadSavedWorkflow(ctx context.Context, name string) (*Definition, error)
	// SaveWorkflow persists a validated definition under the trusted project
	// root. The runtime enforces the project trust decision and rejects a
	// missing explicit confirmation.
	SaveWorkflow(ctx context.Context, scope, name string, def *Definition, overwrite bool) error
}

// WorkflowTool registers the explicit opt-in entry point for declarative
// workflows. It is mounted only when the user enables the feature, so merely
// having SubAgents available never exposes an expensive orchestration surface.
type WorkflowTool struct {
	runner Runner
}

func NewWorkflowTool(runner Runner) *WorkflowTool {
	return &WorkflowTool{runner: runner}
}

func (WorkflowTool) Name() string { return toolname.Workflow }

const (
	actionStart  = "start"
	actionStatus = "status"
	ActionCancel = "cancel"
	actionSave   = "save"
	actionRerun  = "rerun"
)

func (WorkflowTool) Description() string {
	return "Run a validated DAG of SubAgent tasks with explicit dependencies, structured results and resumable state. " +
		"Only use this when the user explicitly asked for a workflow or named a saved workflow; for a single delegation use delegate instead. " +
		"To create or edit a reusable workflow, use write, edit or apply_patch on .chord/workflows/<name>.yaml (project) or <config-home>/workflows/<name>.yaml (global). Ask which scope if unspecified. Writing a definition does not run it. Use start only when explicitly asked to run. " +
		"Start supplies a JSON plan (version, name, inputs, limits, nodes) and the matching inputs. " +
		"Each node names an existing SubAgent and returns a result checked against result_schema. depends_on controls execution order; it does not pass results. Map the fields a worker needs in its input, e.g. input: {findings: {from: inspect, path: /findings}}. " +
		"Optional model_pool selects one of that agent's configured pools. for_each takes {from,path} selecting an array; each worker receives input.item, and the group returns {items:[...]} in input order. when selects a boolean; use from:$item to filter elements without launching workers. Declare upstream sources in depends_on. The expanded work must fit limits.max_nodes. " +
		"The tool returns a durable run_id immediately; background workers report through the normal task/mailbox path. Use status to read progress and cancel to stop outstanding workers. " +
		"Use rerun with the run_id of a failed, partially failed or cancelled run only when the user asks to rerun it: it runs the same definition and inputs as a new run, reuses each successful result whose input, model pool and agent are unchanged, and runs everything else again."
}

func (t *WorkflowTool) Parameters() map[string]any {
	agents := []string{}
	source := "unknown"
	if t != nil && t.runner != nil {
		for _, a := range t.runner.WorkflowAgents() {
			agents = append(agents, a.Name)
		}
		source = "the currently available SubAgent types"
	}
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type":        "string",
				"enum":        []string{actionStart, actionStatus, ActionCancel, actionSave, actionRerun},
				"description": "start creates and advances a run; status reads a run projection; cancel stops outstanding workers; save writes a definition to the selected scope after user confirmation; rerun starts a new run of a finished, unsuccessful run. Defaults to start.",
			},
			"plan": map[string]any{
				"type":        "object",
				"description": "Inline workflow definition for action=start. Must declare version 1, name, nodes and any inputs. Agents listed in nodes must come from " + source + ": " + strings.Join(agents, ", "),
			},
			"workflow_name": map[string]any{
				"type":        "string",
				"description": "Saved workflow name, or project:name/global:name to select its source. Project definitions require trust.",
			},
			"inputs": map[string]any{
				"type":        "object",
				"description": "Values for the workflow's declared inputs, keyed by input name. Required for action=start when the plan declares inputs.",
			},
			"run_id": map[string]any{
				"type":        "string",
				"description": "Durable run identity returned by start or rerun; required for status, cancel and rerun.",
			},
			"reason": map[string]any{
				"type":        "string",
				"description": "Optional reason recorded when action=cancel.",
			},
			"confirm_save": map[string]any{
				"type":        "boolean",
				"description": "Required true for action=save. Only set this when the user explicitly asked to save or reuse the workflow; a model default or inferred intent is not consent.",
			},
			"scope": map[string]any{"type": "string", "enum": []string{"project", "global"}, "description": "Save destination. Omit to let the user choose; never infer global scope."},
			"overwrite": map[string]any{
				"type":        "boolean",
				"description": "Allow action=save to replace an existing saved workflow. Requires confirm_save=true and an explicit user decision to overwrite.",
			},
		},
		"additionalProperties": false,
	}
}

func (WorkflowTool) IsReadOnly() bool { return false }

// IsAvailable hides the tool when no SubAgent can be delegated at all.
func (t *WorkflowTool) IsAvailable() bool {
	return t != nil && t.runner != nil && len(t.runner.WorkflowAgents()) > 0
}

type workflowArgs struct {
	Plan         json.RawMessage            `json:"plan,omitzero"`
	WorkflowName string                     `json:"workflow_name,omitempty"`
	Inputs       map[string]json.RawMessage `json:"inputs,omitempty"`
	RunID        string                     `json:"run_id,omitempty"`
	Reason       string                     `json:"reason,omitempty"`
	ConfirmSave  bool                       `json:"confirm_save,omitzero"`
	Scope        string                     `json:"scope,omitempty"`
	Overwrite    bool                       `json:"overwrite,omitzero"`
}

// ToolAction reads the same case-sensitive key as schema validation. A
// different spelling may be stripped between the permission check and execution.
func ToolAction(raw json.RawMessage) (string, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return "", err
	}
	if value, ok := fields["action"]; ok {
		var action string
		if err := json.Unmarshal(value, &action); err != nil {
			return "", err
		}
		if action = strings.TrimSpace(action); action != "" {
			return action, nil
		}
	}
	return actionStart, nil
}

func (t *WorkflowTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	if t == nil || t.runner == nil {
		return "", fmt.Errorf("workflow runner is not configured")
	}
	if !t.runner.WorkflowAllowsCaller(ctx) {
		return "", fmt.Errorf("workflow is only available to the main agent")
	}
	action, err := ToolAction(raw)
	if err != nil {
		return "", fmt.Errorf("invalid arguments: %w", err)
	}
	var args workflowArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("invalid arguments: %w", err)
	}

	var run *RunRecord
	switch action {
	case actionStart:
		if len(args.Plan) == 0 && strings.TrimSpace(args.WorkflowName) == "" {
			return "", fmt.Errorf("plan or workflow_name is required for action=start")
		}
		if len(args.Plan) > 0 && strings.TrimSpace(args.WorkflowName) != "" {
			return "", fmt.Errorf("plan and workflow_name are mutually exclusive")
		}
		var def *Definition
		if len(args.Plan) > 0 {
			var parseErr error
			def, parseErr = ParseJSON(args.Plan)
			if parseErr != nil {
				return "", parseErr
			}
		} else {
			var loadErr error
			def, loadErr = t.runner.LoadSavedWorkflow(ctx, args.WorkflowName)
			if loadErr != nil {
				return "", loadErr
			}
		}
		run, err = t.runner.RunWorkflow(ctx, def, args.Inputs)
	case actionRerun:
		if strings.TrimSpace(args.RunID) == "" {
			return "", fmt.Errorf("run_id is required for action=rerun")
		}
		if len(args.Plan) > 0 || strings.TrimSpace(args.WorkflowName) != "" || len(args.Inputs) > 0 {
			return "", fmt.Errorf("action=rerun reuses the source run's definition and inputs; plan, workflow_name and inputs are not accepted")
		}
		run, err = t.runner.RerunWorkflow(ctx, args.RunID)
	case actionStatus:
		if strings.TrimSpace(args.RunID) == "" {
			return "", fmt.Errorf("run_id is required for action=status")
		}
		run, err = t.runner.WorkflowStatus(ctx, args.RunID)
	case ActionCancel:
		if strings.TrimSpace(args.RunID) == "" {
			return "", fmt.Errorf("run_id is required for action=cancel")
		}
		run, err = t.runner.CancelWorkflow(ctx, args.RunID, args.Reason)
	case actionSave:
		if !args.ConfirmSave {
			return "", fmt.Errorf("confirm_save=true is required for action=save; only set it when the user explicitly asked to save the workflow")
		}
		if strings.TrimSpace(args.WorkflowName) == "" {
			return "", fmt.Errorf("workflow_name is required for action=save")
		}
		if len(args.Plan) == 0 {
			return "", fmt.Errorf("plan is required for action=save")
		}
		def, parseErr := ParseJSON(args.Plan)
		if parseErr != nil {
			return "", parseErr
		}
		opts := ValidateOptions{
			AvailableAgents:   t.runner.WorkflowAgents(),
			GlobalMaxParallel: MaxParallelCap,
		}
		if err := Validate(def, opts); err != nil {
			return "", err
		}
		if err := t.runner.SaveWorkflow(ctx, args.Scope, args.WorkflowName, def, args.Overwrite); err != nil {
			return "", err
		}
		result, marshalErr := jsonx.Marshal(map[string]any{
			"status":  "saved",
			"name":    strings.TrimSpace(args.WorkflowName),
			"message": "workflow saved; project definitions require a new startup trust decision before loading",
		})
		if marshalErr != nil {
			return "", fmt.Errorf("marshal save result: %w", marshalErr)
		}
		return string(result), nil
	default:
		return "", fmt.Errorf("unknown action %q; use start, status, cancel, save or rerun", action)
	}
	if err != nil {
		return "", err
	}
	if run == nil {
		return "", fmt.Errorf("workflow returned no run record")
	}
	handle := WorkflowHandle{
		Status:      run.Status,
		RunID:       run.RunID,
		SourceRunID: run.SourceRunID,
		Name:        run.Name,
		Message:     workflowHandleMessage(run),
		Nodes:       make(map[string]NodeStatusSnapshot, len(run.Nodes)),
	}
	for id, node := range run.Nodes {
		if node == nil {
			continue
		}
		handle.Nodes[id] = NodeStatusSnapshot{
			Agent: node.Agent, Status: node.Status, TaskID: node.TaskID, Error: node.Error, ReusedFrom: node.ReusedFrom,
		}
	}
	out, err := jsonx.Marshal(handle)
	if err != nil {
		return "", fmt.Errorf("marshal workflow handle: %w", err)
	}
	return string(out), nil
}

func workflowHandleMessage(run *RunRecord) string {
	switch run.Status {
	case RunStatusSucceeded:
		return "workflow completed successfully"
	case RunStatusPartialFail:
		return "workflow finished with failed branches; inspect node statuses"
	case RunStatusFailed:
		return "workflow failed"
	case RunStatusCancelling:
		return "workflow cancellation requested; waiting for workers to stop"
	case RunStatusCancelled:
		return "workflow cancelled: " + run.Reason
	default:
		return "workflow is running in the background; results arrive through the normal task path"
	}
}
