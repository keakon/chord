package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/tools"
	"github.com/keakon/chord/internal/workflow"
)

const (
	workflowTaskRetryNoticePrefix = "Workflow task status pending retry: "
	workflowDispatchRetryNotice   = "Workflow dispatch pending retry: "
)

var ErrWorkflowUnknownAction = errors.New("unknown workflow action")

const (
	workflowActionRerun        = "rerun"
	eventWorkflowTaskChanged   = "workflow_task_changed"
	eventWorkflowControl       = "workflow_control"
	eventWorkflowApproval      = "workflow_approval"
	eventWorkflowCapacity      = "workflow_capacity"
	eventWorkflowDispatchRetry = "workflow_dispatch_retry"
	workflowRetryDelay         = 250 * time.Millisecond
	workflowMaxRetryDelay      = 30 * time.Second
	// Workflow admission creates a new durable task. Continuing that
	// interrupted attempt is allowed; a subsequent redo is not its outcome.
	workflowTaskAttempt = 1
)

type workflowControlPayload struct {
	SessionDir string
	Epoch      uint64
	Ctx        context.Context
	Action     string
	UserStart  bool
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

type workflowTaskEvent struct {
	ref   workflow.TaskRef
	epoch uint64
	delay time.Duration
}

type WorkflowRunChangedEvent struct {
	Progress workflow.RunProgress
	Epoch    uint64
	Restored bool
}

func (WorkflowRunChangedEvent) agentEvent() {}

func (a *MainAgent) publishWorkflowProgress(restored bool) {
	for _, progress := range a.workflowEngine.TakeProgressChanges() {
		a.emitToTUI(WorkflowRunChangedEvent{Progress: progress, Epoch: a.sessionEpoch, Restored: restored})
	}
}

// workflowTaskChange snapshots the notification before its source record is
// shared or the registry lock is released.
func (a *MainAgent) workflowTaskChange(rec *DurableTaskRecord, epoch uint64) workflowTaskEvent {
	if a.workflowCatalog == nil || rec.SemanticTaskKey == "" || rec.Attempt != workflowTaskAttempt || rec.OwnerAgentID != "" || rec.OwnerTaskID != "" {
		return workflowTaskEvent{}
	}
	return workflowTaskEvent{ref: workflow.TaskRef{TaskID: rec.TaskID, SemanticKey: rec.SemanticTaskKey}, epoch: epoch}
}

func (a *MainAgent) notifyWorkflowTaskChanged(change workflowTaskEvent) {
	if change.ref.TaskID == "" || !a.workflowEngine.TracksTask(change.ref) {
		return
	}
	a.queueLoopEvent(Event{Type: eventWorkflowTaskChanged, Payload: change})
}

func (a *MainAgent) notifyWorkflowCapacity() {
	if a.workflowCatalog != nil {
		a.queueLoopEvent(Event{Type: eventWorkflowCapacity})
	}
}

func (a *MainAgent) handleWorkflowTaskChangedEvent(payload workflowTaskEvent) {
	if payload.epoch != a.sessionEpoch {
		return
	}
	taskID := payload.ref.TaskID
	if payload.delay != 0 {
		if a.workflowAdapter.taskRetries[taskID] != payload.delay {
			return
		}
		delete(a.workflowAdapter.taskRetries, taskID)
	}
	if !a.workflowEngine.TracksTask(payload.ref) {
		return
	}
	state, err := a.workflowTaskState(payload.ref, !a.sessionExecutionPaused())
	if err == nil {
		err = a.workflowEngine.ObserveTask(state)
	}
	if err == nil {
		a.publishWorkflowProgress(false)
		a.dispatchWorkflowRuns()
		return
	}
	if a.workflowAdapter.taskRetries[taskID] == 0 {
		if payload.delay == 0 {
			log.Warnf("reconcile workflow task %v: %v", taskID, err)
			a.emitToTUI(ToastEvent{Level: "warn", Message: workflowTaskRetryNoticePrefix + err.Error()})
		}
		payload.delay = nextWorkflowRetryDelay(payload.delay)
		if a.workflowAdapter.taskRetries == nil {
			a.workflowAdapter.taskRetries = make(map[string]time.Duration)
		}
		a.workflowAdapter.taskRetries[taskID] = payload.delay
		a.queueWorkflowRetry(Event{Type: eventWorkflowTaskChanged, Payload: payload}, payload.delay)
	}
}

func nextWorkflowRetryDelay(previous time.Duration) time.Duration {
	if previous == 0 {
		return workflowRetryDelay
	}
	return min(previous*2, workflowMaxRetryDelay)
}

func (a *MainAgent) queueWorkflowRetry(event Event, delay time.Duration) {
	go func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
			a.queueLoopEvent(event)
		case <-a.parentCtx.Done():
		case <-a.stoppingCh:
		}
	}()
}

type workflowDispatchRetry struct {
	epoch uint64
	delay time.Duration
}

func (a *MainAgent) dispatchWorkflowRuns() {
	if a.workflowCatalog == nil {
		return
	}
	defer a.publishWorkflowProgress(false)
	var blocked map[string]error
	var failures []error
	if a.workflowAdapter.reconcilePending {
		blocked = a.workflowEngine.Reconcile(a.reconcileWorkflowTaskState)
		a.publishWorkflowProgress(a.workflowAdapter.restoringProgress)
		if len(blocked) == 0 {
			a.workflowAdapter.reconcilePending = false
			a.workflowAdapter.restoringProgress = false
		} else {
			for _, err := range blocked {
				failures = append(failures, err)
			}
		}
	}
	if !a.admissionPaused.Load() && !a.sessionExecutionPaused() {
		failures = append(failures, a.workflowEngine.Dispatch(a.parentCtx, blocked))
	}
	if err := errors.Join(failures...); err != nil {
		a.retryWorkflowDispatch(err)
	}
}

func (a *MainAgent) retryWorkflowDispatch(err error) {
	if a.workflowAdapter.dispatchRetryQueued {
		return
	}
	delay := nextWorkflowRetryDelay(a.workflowAdapter.dispatchRetryDelay)
	if delay == workflowRetryDelay && !errors.Is(err, workflow.ErrCancellationPending) {
		log.Warnf("advance workflows: %v", err)
		a.emitToTUI(ToastEvent{Level: "warn", Message: workflowDispatchRetryNotice + err.Error()})
	}
	a.workflowAdapter.dispatchRetryDelay = delay
	a.workflowAdapter.dispatchRetryQueued = true
	a.queueWorkflowRetry(Event{Type: eventWorkflowDispatchRetry, Payload: workflowDispatchRetry{epoch: a.sessionEpoch, delay: delay}}, delay)
}

func (a *MainAgent) handleWorkflowDispatchRetry(retry workflowDispatchRetry) {
	if retry.epoch != a.sessionEpoch || retry.delay != a.workflowAdapter.dispatchRetryDelay {
		return
	}
	a.workflowAdapter.dispatchRetryQueued = false
	a.dispatchWorkflowRuns()
	if !a.workflowAdapter.dispatchRetryQueued {
		a.workflowAdapter.dispatchRetryDelay = 0
	}
}

// startWorkflowRun creates a run on the event loop and advances it at once.
// A fresh start and a rerun share admission gating and post-start effects.
func (a *MainAgent) startWorkflowRun(payload *workflowControlPayload, create func() (string, error)) workflowControlResult {
	var result workflowControlResult
	if !a.CanRunWorkflow() || a.admissionPaused.Load() || a.sessionExecutionPaused() {
		result.Err = errors.New("workflow cannot start in current session")
		return result
	}
	if err := payload.Definition.Limits.CheckRuntimeCapacity(cap(a.sem)); err != nil {
		result.Err = err
		return result
	}
	runID, err := create()
	if err != nil {
		result.Err = err
		return result
	}
	if payload.UserStart {
		a.releaseMailboxRestoreHold()
	}
	a.setInitialWorkflowSessionTitle(payload.Definition.Name)
	a.publishWorkflowProgress(false)
	a.dispatchWorkflowRuns()
	result.Run = a.workflowEngine.Snapshot(runID)
	return result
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
			result = a.startWorkflowRun(payload, func() (string, error) {
				return a.workflowEngine.CreateRun(payload.Definition, payload.Inputs)
			})
		case workflowActionRerun:
			source := a.workflowEngine.Snapshot(payload.RunID)
			if source == nil {
				result.Err = fmt.Errorf("%w: %q", workflow.ErrRunNotFound, payload.RunID)
				break
			}
			// The frozen definition is validated again against the agents
			// that are available now; CreateRerun checks the source state.
			if err := workflow.Validate(source.Definition, workflow.ValidateOptions{AvailableAgents: a.WorkflowAgents(), GlobalMaxParallel: cap(a.sem)}); err != nil {
				result.Err = err
				break
			}
			payload.Definition = source.Definition
			result = a.startWorkflowRun(payload, func() (string, error) {
				return a.workflowEngine.CreateRerun(payload.RunID)
			})
		case workflow.ActionCancel:
			result.Err = a.workflowEngine.Cancel(payload.RunID, payload.Reason)
			a.publishWorkflowProgress(false)
			if errors.Is(result.Err, workflow.ErrCancellationPending) {
				result.Err = nil
			}
			if result.Err == nil {
				result.Run = a.workflowEngine.Snapshot(payload.RunID)
				a.workflowAdapter.forgetApprovals(payload.RunID)
				if result.Run != nil && result.Run.Status == workflow.RunStatusCancelling {
					a.retryWorkflowDispatch(workflow.ErrCancellationPending)
				}
			} else if run := a.workflowEngine.Snapshot(payload.RunID); run != nil && run.Status == workflow.RunStatusCancelling {
				a.workflowAdapter.forgetApprovals(payload.RunID)
				a.retryWorkflowDispatch(result.Err)
			}
		case "status":
			result.Run = a.workflowEngine.Snapshot(payload.RunID)
			if result.Run == nil {
				result.Err = workflow.ErrRunNotFound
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

// workflowTaskState copies only the fields used by the scheduler. Result
// files and journal repair must not hold the task registry lock.
func (a *MainAgent) workflowTaskState(ref workflow.TaskRef, repair bool) (workflow.TaskState, error) {
	return a.workflowTaskStateForAttempt(ref, workflowTaskAttempt, repair)
}

func (a *MainAgent) workflowTaskStateForAttempt(ref workflow.TaskRef, attempt uint64, repair bool) (workflow.TaskState, error) {
	state := workflow.TaskState{TaskID: ref.TaskID, SemanticKey: ref.SemanticKey, NeedsResume: true}
	key := taskAttemptKey{TaskID: ref.TaskID, Attempt: attempt}
	a.subs.mu.RLock()
	rec := a.subs.taskRecords[ref.TaskID]
	current := rec != nil && rec.Attempt == attempt
	settlement := a.subs.settlements[key]
	var durable, terminal bool
	var externalRecord *DurableTaskRecord
	if current {
		workerState := SubAgentState(rec.State)
		terminal = isTerminalSubAgentState(workerState)
		if terminal && rec.ExternalSession != nil && !rec.ExternalSession.ProcessEnded {
			externalRecord = cloneDurableTaskRecord(rec)
		}
		// Rehydration registers a quiescent runtime before the caller
		// activates it. Registration alone does not resume the node.
		state.NeedsResume = rec.RuntimeParked || !terminal && workerState != SubAgentStateRunning
		durable = rec.SettlementDurable
	}
	a.subs.mu.RUnlock()
	if current && terminal && !durable && repair {
		if _, err := a.retryTaskSettlementDurability(key); err != nil {
			return state, err
		}
		return a.workflowTaskStateForAttempt(ref, attempt, false)
	}
	if externalRecord != nil && a.workflowExternalTerminationPending(externalRecord) {
		state.Summary = "external process termination is not proven"
		state.NeedsResume = true
		return state, nil
	}
	if !current && settlement != nil {
		// The worker may have advanced to another attempt before the event
		// was consumed. Only the journal can attest to that older outcome.
		a.settlementJournalMu.Lock()
		journal, err := loadTaskSettlements(a.sessionDir)
		a.settlementJournalMu.Unlock()
		if err != nil {
			return state, err
		}
		settlement, durable = journal[key], true
	}
	if durable && settlement != nil {
		state.State, state.Summary = settlement.Outcome, settlement.Summary
		resultRef := settlement.ResultRef
		if completion := settlement.Completion; completion != nil {
			state.Result = completion.Result
			if resultRef == nil {
				resultRef = completion.ResultRef
			}
		}
		if resultRef != nil && len(state.Result) == 0 && state.State == string(SubAgentStateCompleted) {
			resolved, err := tools.LoadResultContent(a.sessionDir, *resultRef)
			if err != nil {
				return state, fmt.Errorf("load workflow task result %q: %w", ref.TaskID, err)
			}
			state.Result = resolved
		}
	}
	return state, nil
}

func (a *MainAgent) workflowExternalTerminationPending(record *DurableTaskRecord) bool {
	return record.ExternalSession != nil && !record.ExternalSession.ProcessEnded && !a.externalSessionReceiptProvesEnded(record)
}

// settledWorkflowTaskFollowupError rejects a follow-up that would start a new
// attempt on a settled workflow task. The run consumed that settlement and
// observes only the first attempt, so a new attempt's result would be dropped
// while the run stays unchanged. Ending a workflow node is final; a rerun is
// the way to run it again.
func (a *MainAgent) settledWorkflowTaskFollowupError(record *DurableTaskRecord, sub *SubAgent) error {
	if record == nil || record.OwnerAgentID != "" || record.OwnerTaskID != "" || !taskAlreadySettled(record, sub) {
		return nil
	}
	if a == nil || a.workflowEngine == nil {
		return nil
	}
	runID, bound, err := a.workflowEngine.WorkflowTaskRunID(workflow.TaskRef{
		TaskID:      record.TaskID,
		SemanticKey: record.SemanticTaskKey,
	})
	if err != nil {
		return fmt.Errorf("cannot verify workflow task identity: %w", err)
	}
	if !bound {
		return nil
	}
	return fmt.Errorf("task %s is a finished node of workflow run %s; a follow-up would not change the run. Rerun workflow run %s to run its unfinished part again", record.TaskID, runID, runID)
}

func (a *MainAgent) validateWorkflowTaskRole(record *DurableTaskRecord) error {
	if record.OwnerTaskID != "" || record.OwnerAgentID != "" ||
		!strings.HasPrefix(record.SemanticTaskKey, workflow.SemanticKeyPrefix) {
		return nil
	}
	captured, bound, err := a.workflowEngine.AgentCaptureForTask(workflow.TaskRef{
		TaskID:      record.TaskID,
		SemanticKey: record.SemanticTaskKey,
	})
	if err != nil || !bound {
		return err
	}
	if captured.Fingerprint == "" {
		return fmt.Errorf("workflow task %q has no saved role snapshot", record.TaskID)
	}
	current, _, err := a.workflowAdapter.ResolveAgentSnapshot(record.AgentDefName, record.ModelPool)
	if err != nil {
		return fmt.Errorf("resolve workflow task role %q: %w", record.AgentDefName, err)
	}
	if current != captured {
		return fmt.Errorf("workflow task role %q changed since the run started", record.AgentDefName)
	}
	return nil
}

func (a *MainAgent) restoreWorkflowRuns(runs map[string]*workflow.RunRecord, loadErr error) {
	a.resetWorkflowSession(a.sessionDir)
	if err := a.workflowEngine.RestoreRuns(runs, loadErr); err != nil {
		log.Warnf("failed to load workflow runs session=%v error=%v", a.sessionDir, err)
		return
	}
	a.workflowAdapter.restoringProgress = true
	a.workflowAdapter.reconcilePending = true
}

func (a *MainAgent) resetWorkflowSession(dir string) {
	a.workflowAdapter.forgetApprovals("")
	clear(a.workflowAdapter.taskRetries)
	a.workflowAdapter.dispatchRetryDelay = 0
	a.workflowAdapter.dispatchRetryQueued = false
	a.workflowAdapter.reconcilePending = false
	a.workflowAdapter.restoringProgress = false
	a.workflowEngine.SetSessionDir(dir)
}

func (a *MainAgent) reconcileWorkflowRuns() {
	if a.workflowCatalog == nil {
		return
	}
	a.workflowAdapter.reconcilePending = true
	a.dispatchWorkflowRuns()
}

func (a *MainAgent) reconcileWorkflowTaskState(ref workflow.TaskRef) (workflow.TaskState, error) {
	if ref.TaskID == "" {
		ref.TaskID, _ = a.workflowAdapter.FindTaskBySemanticKey(ref.SemanticKey)
		if ref.TaskID == "" {
			return workflow.TaskState{}, nil
		}
	}
	return a.workflowTaskState(ref, !a.sessionExecutionPaused())
}
