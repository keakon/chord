package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/workflow"
)

var (
	ErrWorkflowRunNotFound   = errors.New("workflow run not found")
	ErrWorkflowUnknownAction = errors.New("unknown workflow action")
)

// EventWorkflowTaskTerminal is queued after a durable settlement commits. It
// carries only a task_id: the engine reads the settlement from the registry so
// there is a single source of truth for terminal outcomes.
const EventWorkflowTaskTerminal = "workflow_task_terminal"
const workflowTaskTerminalRetryDelay = 250 * time.Millisecond
const workflowTaskTerminalMaxRetryDelay = 30 * time.Second

// EventWorkflowControl carries tool-side start/cancel/status requests onto the
// main event loop, which owns all run mutation.
const EventWorkflowControl = "workflow_control"
const eventWorkflowApproval = "workflow_approval"
const eventWorkflowCapacity = "workflow_capacity"

type workflowControlPayload struct {
	SessionDir string
	Epoch      uint64
	Ctx        context.Context
	Action     string
	Definition *workflow.Definition
	Inputs     map[string]json.RawMessage
	RunID      string
	Reason     string
	Reply      chan workflowControlResult
}

type workflowControlResult struct {
	Run *workflow.RunRecord
	Err error
}

type workflowTaskTerminalRetry struct {
	taskID     string
	sessionDir string
	epoch      uint64
	attempt    uint
}

// notifyWorkflowTaskTerminal is called at the durable settlement commit point.
// It never decides an outcome itself; the engine reconciles from the record.
func (a *MainAgent) notifyWorkflowTaskTerminal(taskID string) {
	if a == nil || a.workflowCatalog == nil || strings.TrimSpace(taskID) == "" {
		return
	}
	a.queueLoopEvent(Event{Type: EventWorkflowTaskTerminal, Payload: taskID})
}

func (a *MainAgent) handleWorkflowTaskTerminalEvent(evt Event) {
	taskID, retryAttempt, retrying := "", uint(0), false
	switch payload := evt.Payload.(type) {
	case string:
		taskID = payload
	case workflowTaskTerminalRetry:
		if payload.sessionDir != a.sessionDir || payload.epoch != a.recoverySessionEpoch() {
			return
		}
		taskID, retryAttempt, retrying = payload.taskID, payload.attempt, true
	default:
		return
	}
	if strings.TrimSpace(taskID) == "" {
		return
	}
	a.subs.mu.RLock()
	rec := cloneDurableTaskRecord(a.subs.taskRecords[taskID])
	var settlement *TaskSettlement
	if rec != nil {
		settlement = cloneTaskSettlement(a.subs.settlements[taskAttemptKey{
			TaskID:  rec.TaskID,
			Attempt: rec.Attempt,
		}])
	}
	a.subs.mu.RUnlock()
	if rec == nil || !rec.SettlementDurable || settlement == nil {
		return
	}

	state := workflow.TaskState{
		TaskID:  taskID,
		State:   settlement.Outcome,
		Summary: settlement.Summary,
	}
	if completion := settlement.Completion; completion != nil {
		state.Result = append(json.RawMessage(nil), completion.Result...)
		if completion.ResultRef != nil && len(state.Result) == 0 {
			if resolved, err := tools.LoadResultContent(a.sessionDir, *completion.ResultRef); err == nil {
				state.Result = resolved
			} else {
				state.Summary = strings.TrimSpace(state.Summary + " result_ref unavailable: " + err.Error())
			}
		}
	}
	if err := a.workflowEngine.OnTaskTerminal(a.parentCtx, taskID, state); err != nil {
		log.Warnf("advance workflow for task %v: %v", taskID, err)
		if !retrying {
			a.emitToTUI(ErrorEvent{Err: err})
		}
		a.scheduleWorkflowTaskTerminalRetry(taskID, retryAttempt)
	}
}

func (a *MainAgent) scheduleWorkflowTaskTerminalRetry(taskID string, attempt uint) {
	ctx := a.parentCtx
	if ctx == nil {
		return
	}
	delay := workflowTaskTerminalRetryDelay
	for i := uint(0); i < attempt && delay < workflowTaskTerminalMaxRetryDelay; i++ {
		if delay > workflowTaskTerminalMaxRetryDelay/2 {
			delay = workflowTaskTerminalMaxRetryDelay
			break
		}
		delay *= 2
	}
	if delay > workflowTaskTerminalMaxRetryDelay {
		delay = workflowTaskTerminalMaxRetryDelay
	}
	nextAttempt := attempt
	if nextAttempt < ^uint(0) {
		nextAttempt++
	}
	retry := workflowTaskTerminalRetry{
		taskID:     taskID,
		sessionDir: a.sessionDir,
		epoch:      a.recoverySessionEpoch(),
		attempt:    nextAttempt,
	}
	go func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
			a.queueLoopEvent(Event{Type: EventWorkflowTaskTerminal, Payload: retry})
		case <-ctx.Done():
		case <-a.stoppingCh:
		}
	}()
}

func (a *MainAgent) handleWorkflowControlEvent(evt Event) {
	payload, ok := evt.Payload.(*workflowControlPayload)
	if !ok || payload == nil || payload.Reply == nil {
		return
	}
	var result workflowControlResult
	ctx := payload.Ctx
	if ctx == nil {
		ctx = a.parentCtx
	}
	if err := ctx.Err(); err != nil {
		result.Err = err
	} else if payload.SessionDir != a.sessionDir || payload.Epoch != a.recoverySessionEpoch() {
		result.Err = errors.New("workflow session changed")
	} else {
		switch payload.Action {
		case "start":
			if !a.CanRunWorkflow() || a.admissionPaused.Load() || a.sessionExecutionPaused() {
				result.Err = errors.New("workflow cannot start in current session")
			} else if err := workflow.Validate(payload.Definition, workflow.ValidateOptions{AvailableAgents: a.WorkflowAgents(), GlobalMaxParallel: cap(a.sem)}); err != nil {
				result.Err = err
			} else {
				result.Run, result.Err = a.workflowEngine.Start(ctx, payload.Definition, payload.Inputs)
			}
		case "cancel":
			result.Err = a.workflowEngine.Cancel(payload.RunID, payload.Reason)
			a.workflowAdapter.forgetApprovals(payload.RunID)
			if result.Err == nil {
				result.Run = a.workflowEngine.Snapshot(payload.RunID)
			}
		case "status":
			result.Run = a.workflowEngine.Snapshot(payload.RunID)
			if result.Run == nil {
				result.Err = ErrWorkflowRunNotFound
			}
		default:
			result.Err = ErrWorkflowUnknownAction
		}
	}
	select {
	case payload.Reply <- result:
	case <-ctx.Done():
	case <-a.stoppingCh:
	}
}

// workflowTaskStates builds the restore snapshot from durable task records and
// settlements. It is the only input the engine gets about worker outcomes.
func (a *MainAgent) workflowTaskStates() map[string]workflow.TaskState {
	a.subs.mu.RLock()
	defer a.subs.mu.RUnlock()
	states := make(map[string]workflow.TaskState, len(a.subs.taskRecords))
	for taskID, rec := range a.subs.taskRecords {
		if rec == nil || !rec.SettlementDurable {
			continue
		}
		state := workflow.TaskState{TaskID: taskID}
		if settlement := a.subs.settlements[taskAttemptKey{TaskID: taskID, Attempt: rec.Attempt}]; settlement != nil {
			state.State = settlement.Outcome
			state.Summary = settlement.Summary
			if completion := settlement.Completion; completion != nil {
				state.Result = append(json.RawMessage(nil), completion.Result...)
				if completion.ResultRef != nil && len(state.Result) == 0 {
					if resolved, err := tools.LoadResultContent(a.sessionDir, *completion.ResultRef); err == nil {
						state.Result = resolved
					}
				}
			}
		}
		states[taskID] = state
	}
	return states
}

// restoreWorkflowRuns reconciles run records with durable task evidence after
// a session restore. A corrupt or unreadable run index degrades only workflow
// coordination; the transcript and task registry still load.
func (a *MainAgent) restoreWorkflowRuns() {
	if a == nil || a.workflowEngine == nil {
		return
	}
	a.workflowEngine.SetSessionDir(a.sessionDir)
	a.workflowAdapter.forgetApprovals("")
	if err := a.workflowEngine.LoadRuns(); err != nil {
		log.Warnf("failed to load workflow runs session=%v error=%v", a.sessionDir, err)
		return
	}
	if a.workflowCatalog == nil || a.admissionPaused.Load() || !a.started.Load() {
		return
	}
	a.reconcileWorkflowRuns()
}

func (a *MainAgent) reconcileWorkflowRuns() {
	if a.workflowCatalog == nil || a.workflowEngine == nil || a.sessionExecutionPaused() {
		return
	}
	if err := a.workflowEngine.Restore(a.parentCtx, a.workflowTaskStates()); err != nil {
		log.Warnf("failed to reconcile workflow runs session=%v error=%v", a.sessionDir, err)
	}
}

// WorkflowSnapshots exposes run projections for the TUI and headless readers.
func (a *MainAgent) WorkflowSnapshots() []*workflow.RunRecord {
	if a == nil || a.workflowEngine == nil {
		return nil
	}
	return a.workflowEngine.Snapshots()
}
