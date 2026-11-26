package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/workflow"
)

// RunWorkflow queues run creation on the main event loop. All engine mutation
// happens there, so a terminal event cannot interleave with a dispatch.
func (a *MainAgent) RunWorkflow(ctx context.Context, def *workflow.Definition, inputs map[string]json.RawMessage) (*workflow.RunRecord, error) {
	return a.callWorkflow(ctx, &workflowControlPayload{
		Action:     "start",
		Definition: def,
		Inputs:     inputs,
	})
}

func (a *MainAgent) CancelWorkflow(ctx context.Context, runID, reason string) (*workflow.RunRecord, error) {
	return a.callWorkflow(ctx, &workflowControlPayload{
		Action: "cancel",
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

// SetSavedWorkflowLoader installs the project-trust-gated loader. A nil loader
// means saved workflows are unavailable; the tool reports that clearly rather
// than reading an untrusted checkout file.
func (a *MainAgent) SetSavedWorkflowLoader(loader func(name string) (*workflow.Definition, error)) {
	a.workflowSavedLoader = loader
}

func (a *MainAgent) LoadSavedWorkflow(_ context.Context, name string) (*workflow.Definition, error) {
	if a == nil || a.workflowSavedLoader == nil {
		return nil, fmt.Errorf("saved workflows are unavailable: the project layer is not trusted")
	}
	return a.workflowSavedLoader(name)
}

// SaveWorkflow installs a project-root-bound saver from cmd/chord. Without a
// saver the tool refuses to write a checkout file.
func (a *MainAgent) SetSavedWorkflowSaver(saver func(name string, def *workflow.Definition, overwrite bool) error) {
	a.workflowSavedSaver = saver
}

func (a *MainAgent) SaveWorkflow(_ context.Context, name string, def *workflow.Definition, overwrite bool) error {
	if a == nil || a.workflowSavedSaver == nil {
		return fmt.Errorf("saved workflows are unavailable: the project layer is not trusted")
	}
	return a.workflowSavedSaver(name, def, overwrite)
}

func (a *MainAgent) callWorkflow(ctx context.Context, payload *workflowControlPayload) (*workflow.RunRecord, error) {
	if ctx == nil {
		ctx = a.parentCtx
	}
	reply := make(chan workflowControlResult, 1)
	payload.Ctx = ctx
	payload.Reply = reply
	if !a.sendEvent(Event{Type: EventWorkflowControl, Payload: payload}) {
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
